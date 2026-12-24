// Package throttle is the domain model of request throttling and request
// queues (PLAN Goal BR, ADR-0059): the replicated settings and their rules,
// how the limits that apply to one request are found, the GCRA limiter
// that enforces each of them, and the atomic admission of a request
// against all of them at once.
//
// Nothing here reads a clock, takes a lock or does I/O: every function is
// given the time, and the caller (the admission service of internal/app)
// holds the locks of the limiters it passes.
package throttle

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// ErrInvalidSettings reports throttle settings that cannot be kept. It is
// an ErrInvalidArgument, so both APIs answer it 400.
var ErrInvalidSettings = fmt.Errorf("%w: throttle settings", domain.ErrInvalidArgument)

// Bounds of the settings (ADR-0059, "Storage").
const (
	// MaxRate is the highest rate, in thousandths of a request per second:
	// 100 000 requests per second.
	MaxRate Rate = 100_000_000
	// MaxBurst is the largest burst of a limit.
	MaxBurst = 100_000
	// MaxEntries is how many scoped entries one document holds.
	MaxEntries = 1000
	// MaxEncodedBytes bounds the JSON encoding of a document.
	MaxEncodedBytes = 512 << 10

	// DefaultMaxWaitMS is the longest a request is queued, in
	// milliseconds, when no limit names another; MinMaxWaitMS and
	// MaxMaxWaitMS bound every max_wait_ms.
	DefaultMaxWaitMS = 5000
	MinMaxWaitMS     = 100
	MaxMaxWaitMS     = 60_000

	// DefaultQueueDepth is how many requests may wait for one limiter
	// key when no limit names another; MaxQueueDepth bounds every
	// queue_depth (1 is the least).
	DefaultQueueDepth = 100
	MaxQueueDepth     = 10_000

	// DefaultNodeCapacity is how many requests may wait on one node in
	// all; MinNodeCapacity and MaxNodeCapacity bound node_capacity.
	DefaultNodeCapacity = 1000
	MinNodeCapacity     = 10
	MaxNodeCapacity     = 50_000
)

// Reserved keys of the user scope. Neither can name a user: user names are
// letters, digits and "+=,.@_-" (iam.ValidateName).
const (
	// RootKey is the user key of the root credentials.
	RootKey = "*root"
	// AnonymousKey is the user key every anonymous request a bucket policy
	// admits shares.
	AnonymousKey = "*anonymous"
)

// maxSubBucketKeyBytes is how long a sub-bucket entry's key can be: a
// bucket name, a slash and the longest path of a sub-bucket.
const maxSubBucketKeyBytes = bucket.MaxNameLength + 1 + bucket.MaxSubBucketPathBytes

// Scope is what a limit is counted by.
type Scope uint8

// The scopes, in the order a tie between equal waits is reported in.
const (
	// ScopeUser is counted by the user's name: a user's console sessions
	// and API keys share it; RootKey and AnonymousKey are users too.
	ScopeUser Scope = iota + 1
	// ScopeAccessKey is counted by the access key ID: the S3 client.
	ScopeAccessKey
	// ScopeAddress is counted by the client's address: IPv4 per /32,
	// IPv6 per /64 (the connection).
	ScopeAddress
	// ScopeBucket is counted by the bucket a request names.
	ScopeBucket
	// ScopeSubBucket is counted by a sub-bucket the key or listing prefix
	// is in, written bucket/path.
	ScopeSubBucket
	// ScopeNode is no limit: it is the scope a refusal reports when the
	// node's queue is full.
	ScopeNode
)

// String returns the scope's name in the API: user, access_key, address,
// bucket, sub_bucket or node.
func (s Scope) String() string {
	switch s {
	case ScopeUser:
		return "user"
	case ScopeAccessKey:
		return "access_key"
	case ScopeAddress:
		return "address"
	case ScopeBucket:
		return "bucket"
	case ScopeSubBucket:
		return "sub_bucket"
	case ScopeNode:
		return "node"
	}
	return "scope(" + strconv.Itoa(int(s)) + ")"
}

// ParseScope returns the configurable scope named name. ScopeNode is not
// one.
func ParseScope(name string) (Scope, error) {
	for s := ScopeUser; s <= ScopeSubBucket; s++ {
		if s.String() == name {
			return s, nil
		}
	}
	return 0, fmt.Errorf("%w: scope %q: want user, access_key, address, bucket or sub_bucket", ErrInvalidSettings, name)
}

// MarshalText writes a configurable scope by name.
func (s Scope) MarshalText() ([]byte, error) {
	if s < ScopeUser || s > ScopeSubBucket {
		return nil, fmt.Errorf("%w: scope %d", ErrInvalidSettings, s)
	}
	return []byte(s.String()), nil
}

// UnmarshalText reads a configurable scope by name.
func (s *Scope) UnmarshalText(text []byte) error {
	parsed, err := ParseScope(string(text))
	if err != nil {
		return err
	}
	*s = parsed
	return nil
}

// Rate is a rate of requests in thousandths of a request per second: 1000
// is one request a second, 500 one every two seconds. 0 is unlimited.
type Rate int64

// String writes the rate in requests per second with at most three
// decimals: "0.5", "1", "12.345".
func (r Rate) String() string {
	whole, milli := int64(r)/1000, int64(r)%1000
	if milli < 0 {
		milli = -milli
	}
	if milli == 0 {
		return strconv.FormatInt(whole, 10)
	}
	frac := strings.TrimRight(fmt.Sprintf("%03d", milli), "0")
	sign := ""
	if r < 0 && whole == 0 {
		sign = "-"
	}
	return sign + strconv.FormatInt(whole, 10) + "." + frac
}

// Mode is how a cluster's gateways share a configured rate.
type Mode string

// The modes of a cluster.
const (
	// ModeDivided makes each gateway enforce rate/G and a burst of
	// max(1, ceil(burst/G)) for G gateways, so the configured rate is a
	// cluster-wide maximum (the default).
	ModeDivided Mode = "divided"
	// ModePerNode makes each gateway enforce the configured limit as it
	// is.
	ModePerNode Mode = "per_node"
)

// QueueMode says whether requests a limit holds back may be queued.
type QueueMode string

// The queue modes of a limit.
const (
	// QueueInherit takes the mode of the scope's default, and that of the
	// global switch when the default inherits too. "" is QueueInherit.
	QueueInherit QueueMode = "inherit"
	// QueueOn queues requests the limit holds back, while the global
	// switch is on.
	QueueOn QueueMode = "on"
	// QueueOff refuses requests the limit holds back at once.
	QueueOff QueueMode = "off"
)

// Limit is a limit of one scope: the default of the scope or one entry's.
type Limit struct {
	// Rate is the most requests a second; 0 is unlimited (no limiter).
	Rate Rate `json:"rate_milli"`
	// Burst is how many requests may come at once after a quiet spell: 1
	// to MaxBurst, or 0 for max(1, ceil(rate)).
	Burst int `json:"burst,omitempty"`
	// Queue says whether requests this limit holds back may wait.
	Queue QueueMode `json:"queue,omitempty"`
	// MaxWaitMS is the longest such a request may wait, in milliseconds:
	// MinMaxWaitMS to MaxMaxWaitMS, or 0 to inherit.
	MaxWaitMS int `json:"max_wait_ms,omitempty"`
	// QueueDepth is how many requests may wait for one key of this limit:
	// 1 to MaxQueueDepth, or 0 to inherit.
	QueueDepth int `json:"queue_depth,omitempty"`
}

// Defaults are the limits applied where no entry names the key. There is
// none for sub-buckets: a sub-bucket is limited only by an entry.
type Defaults struct {
	// User is the default of the user scope.
	User Limit `json:"user"`
	// AccessKey is the default of the access-key scope.
	AccessKey Limit `json:"access_key"`
	// Address is the default of the address scope.
	Address Limit `json:"address"`
	// Bucket is the default of the bucket scope.
	Bucket Limit `json:"bucket"`
}

// QueueSettings are the global settings of request queues.
type QueueSettings struct {
	// Enabled is the global switch: while it is off no request is ever
	// queued, whatever a limit says.
	Enabled bool `json:"enabled"`
	// MaxWaitMS is the longest a request waits where no limit says:
	// MinMaxWaitMS to MaxMaxWaitMS.
	MaxWaitMS int `json:"max_wait_ms"`
	// Depth is how many requests may wait for one key where no limit
	// says: 1 to MaxQueueDepth.
	Depth int `json:"depth"`
	// NodeCapacity is how many requests may wait on one node in all:
	// MinNodeCapacity to MaxNodeCapacity.
	NodeCapacity int `json:"node_capacity"`
}

// Entry is a limit of one key of a scope, which replaces the scope's
// default for that key; an entry of rate 0 exempts the key.
type Entry struct {
	// Scope is what the key names.
	Scope Scope `json:"scope"`
	// Key names a user (or RootKey, AnonymousKey), an access key ID, a
	// CIDR prefix written from its first address (IPv6 at most /64), a
	// bucket, or bucket/path of a sub-bucket.
	Key string `json:"key"`
	Limit
}

// Settings are the deployment's throttle document, replicated through
// Raft (entry schema 20).
type Settings struct {
	// Revision is the document's revision, kept by the store; a change
	// names the revision it was based on.
	Revision uint64 `json:"revision"`
	// Enabled is whether anything is enforced.
	Enabled bool `json:"enabled"`
	// Mode is how gateways share the configured rates.
	Mode Mode `json:"mode"`
	// Defaults are the scopes' defaults.
	Defaults Defaults `json:"defaults"`
	// Queue are the global queue settings.
	Queue QueueSettings `json:"queue"`
	// Entries are the scoped limits, at most MaxEntries.
	Entries []Entry `json:"entries"`
}

// DefaultSettings returns the settings of a deployment that stored none:
// disabled, divided, every default unlimited, queues off.
func DefaultSettings() Settings {
	return Settings{
		Mode: ModeDivided,
		Queue: QueueSettings{
			MaxWaitMS:    DefaultMaxWaitMS,
			Depth:        DefaultQueueDepth,
			NodeCapacity: DefaultNodeCapacity,
		},
		Entries: []Entry{},
	}
}

// Validate reports whether the settings can be kept: every bound above, a
// known mode, entries with valid, distinct keys, at most MaxEntries of
// them and MaxEncodedBytes in all. The error wraps ErrInvalidSettings and
// names an entry by its index, never by its key.
func (s Settings) Validate() error {
	if s.Mode != ModeDivided && s.Mode != ModePerNode {
		return fmt.Errorf("%w: mode: want divided or per_node", ErrInvalidSettings)
	}
	if err := s.Queue.validate(); err != nil {
		return err
	}
	for _, d := range []struct {
		name  string
		limit Limit
	}{
		{"user", s.Defaults.User},
		{"access_key", s.Defaults.AccessKey},
		{"address", s.Defaults.Address},
		{"bucket", s.Defaults.Bucket},
	} {
		if err := d.limit.validate(); err != nil {
			return fmt.Errorf("%w: default of %s: %w", ErrInvalidSettings, d.name, err)
		}
	}
	if len(s.Entries) > MaxEntries {
		return fmt.Errorf("%w: %d entries, at most %d", ErrInvalidSettings, len(s.Entries), MaxEntries)
	}
	seen := make(map[entryID]struct{}, len(s.Entries))
	for i, e := range s.Entries {
		if err := validateKey(e.Scope, e.Key); err != nil {
			return fmt.Errorf("%w: entry %d: %w", ErrInvalidSettings, i, err)
		}
		if err := e.validate(); err != nil {
			return fmt.Errorf("%w: entry %d: %w", ErrInvalidSettings, i, err)
		}
		id := entryID{e.Scope, e.Key}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: entry %d: the %s is named twice", ErrInvalidSettings, i, e.Scope)
		}
		seen[id] = struct{}{}
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSettings, err)
	}
	if len(encoded) > MaxEncodedBytes {
		return fmt.Errorf("%w: %d bytes encoded, at most %d", ErrInvalidSettings, len(encoded), MaxEncodedBytes)
	}
	return nil
}

// entryID names an entry for the duplicate check.
type entryID struct {
	scope Scope
	key   string
}

// errLimit is the base of the reasons validate gives.
type errLimit string

func (e errLimit) Error() string { return string(e) }

func (q QueueSettings) validate() error {
	if q.MaxWaitMS < MinMaxWaitMS || q.MaxWaitMS > MaxMaxWaitMS {
		return fmt.Errorf("%w: queue max_wait_ms: %d to %d", ErrInvalidSettings, MinMaxWaitMS, MaxMaxWaitMS)
	}
	if q.Depth < 1 || q.Depth > MaxQueueDepth {
		return fmt.Errorf("%w: queue depth: 1 to %d", ErrInvalidSettings, MaxQueueDepth)
	}
	if q.NodeCapacity < MinNodeCapacity || q.NodeCapacity > MaxNodeCapacity {
		return fmt.Errorf("%w: queue node_capacity: %d to %d", ErrInvalidSettings, MinNodeCapacity, MaxNodeCapacity)
	}
	return nil
}

func (l Limit) validate() error {
	if l.Rate < 0 || l.Rate > MaxRate {
		return errLimit(fmt.Sprintf("rate_milli: 0 to %d", MaxRate))
	}
	if l.Burst < 0 || l.Burst > MaxBurst {
		return errLimit(fmt.Sprintf("burst: 1 to %d, or 0 for the default", MaxBurst))
	}
	switch l.Queue {
	case "", QueueInherit, QueueOn, QueueOff:
	default:
		return errLimit("queue: want inherit, on or off")
	}
	if l.MaxWaitMS != 0 && (l.MaxWaitMS < MinMaxWaitMS || l.MaxWaitMS > MaxMaxWaitMS) {
		return errLimit(fmt.Sprintf("max_wait_ms: %d to %d, or 0 to inherit", MinMaxWaitMS, MaxMaxWaitMS))
	}
	if l.QueueDepth < 0 || l.QueueDepth > MaxQueueDepth {
		return errLimit(fmt.Sprintf("queue_depth: 1 to %d, or 0 to inherit", MaxQueueDepth))
	}
	return nil
}

// validateKey reports whether key can be an entry's key of scope s.
func validateKey(s Scope, key string) error {
	switch s {
	case ScopeUser:
		if key == RootKey || key == AnonymousKey || iam.ValidateName(key) == nil {
			return nil
		}
		return errLimit("not a user name, " + RootKey + " or " + AnonymousKey)
	case ScopeAccessKey:
		if iam.ValidateAccessKeyID(key) == nil {
			return nil
		}
		return errLimit("not an access key ID")
	case ScopeAddress:
		if _, err := ParseAddressKey(key); err != nil {
			return err
		}
		return nil
	case ScopeBucket:
		if bucket.ValidateName(key) == nil {
			return nil
		}
		return errLimit("not a bucket name")
	case ScopeSubBucket:
		if _, _, err := ParseSubBucketKey(key); err != nil {
			return err
		}
		return nil
	}
	return errLimit("unknown scope")
}

// ParseAddressKey reads the key of an address entry: a CIDR prefix
// written in its canonical form from its first address ("10.0.0.0/8",
// "2001:db8::/48"), an IPv6 prefix of at most 64 bits (an address is
// limited per /64), and no IPv4 written as IPv6.
func ParseAddressKey(key string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(key)
	if err != nil {
		return netip.Prefix{}, errLimit("not a CIDR prefix")
	}
	addr := prefix.Addr()
	switch {
	case addr.Is4In6():
		return netip.Prefix{}, errLimit("an IPv4 prefix is written as IPv4")
	case prefix != prefix.Masked() || prefix.String() != key:
		return netip.Prefix{}, errLimit("a prefix is written from its first address, in canonical form")
	case addr.Is6() && prefix.Bits() > ipv6KeyBits:
		return netip.Prefix{}, errLimit("an IPv6 prefix is at most /64: addresses are limited per /64")
	}
	return prefix, nil
}

// ParseSubBucketKey reads the key of a sub-bucket entry, bucket/path: a
// bucket name, a slash, and a path bucket.ValidateDeepSubBucketPath
// accepts.
func ParseSubBucketKey(key string) (bucketName, path string, err error) {
	if len(key) > maxSubBucketKeyBytes {
		return "", "", errLimit("a sub-bucket is named by at most " + strconv.Itoa(maxSubBucketKeyBytes) + " bytes")
	}
	bucketName, path, found := strings.Cut(key, "/")
	if !found {
		return "", "", errLimit("a sub-bucket is named bucket/path")
	}
	if bucket.ValidateName(bucketName) != nil {
		return "", "", errLimit("not a bucket name before the slash")
	}
	if bucket.ValidateDeepSubBucketPath(path) != nil {
		return "", "", errLimit("not the path of a sub-bucket after the slash")
	}
	return bucketName, path, nil
}
