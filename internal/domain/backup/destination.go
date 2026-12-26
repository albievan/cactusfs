// Package backup describes the backups of a deployment and their restores
// (PLAN Goal BQ, ADR-0058): where backups go (Destination), what is backed up
// and when (Plan, Schedule), which backups are kept (Retention), and how a
// backup or a restore moves from one state to the next under a claim, an
// epoch, a lease and a fence (Run, Restore), as stored deletions do
// (ADR-0041). The format of what is written at a destination is package
// repo. Nothing here does I/O.
package backup

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// DestinationKind is where a destination keeps its repository.
type DestinationKind string

// The kinds of destination.
const (
	// KindS3 is a bucket, and a prefix in it, of any S3-compatible
	// endpoint, reached over https.
	KindS3 DestinationKind = "s3"
	// KindFilesystem is a directory declared on nodes by a name
	// (`--backup-dir name=/path`). The API never names a path.
	KindFilesystem DestinationKind = "filesystem"
)

// Valid reports whether k is a kind of destination.
func (k DestinationKind) Valid() bool {
	return k == KindS3 || k == KindFilesystem
}

// Purpose is what a destination's repository holds. A repository holds one
// or the other, never both: configuration goes to a separate destination
// with keys of its own (Albie, 2026-12-24, ADR-0058 item 2).
type Purpose string

// The purposes of a destination.
const (
	// PurposeData holds objects, their versions and the configuration of
	// their buckets.
	PurposeData Purpose = "data"
	// PurposeConfig holds the deployment's configuration: buckets, IAM,
	// targets without their secrets, cluster settings.
	PurposeConfig Purpose = "config"
)

// Valid reports whether p is a purpose.
func (p Purpose) Valid() bool {
	return p == PurposeData || p == PurposeConfig
}

// LockMode is the S3 Object Lock retention a destination puts on what it
// writes; empty is none.
type LockMode string

// The lock modes of an S3 destination.
const (
	LockNone       LockMode = ""
	LockGovernance LockMode = "GOVERNANCE"
	LockCompliance LockMode = "COMPLIANCE"
)

// The bounds of destinations.
const (
	// MaxDestinations is how many destinations a deployment may define.
	MaxDestinations = 16
	// MaxNameBytes bounds the name of a destination, a plan and a
	// directory.
	MaxNameBytes = 63
	// MaxEndpointBytes bounds the endpoint of an S3 destination.
	MaxEndpointBytes = 2048
	// MaxPrefixBytes bounds the prefix of an S3 destination.
	MaxPrefixBytes = 512
	// MaxRegionBytes bounds the region of an S3 destination.
	MaxRegionBytes = 32
	// MaxAccessKeyIDBytes bounds the access key ID of an S3 destination.
	MaxAccessKeyIDBytes = 128
	// MaxLockDays bounds the retention a destination puts on what it
	// writes: 100 years.
	MaxLockDays = 36500
	// MaxSealedBytes bounds each part of a sealed secret.
	MaxSealedBytes = 8 << 10
	// RepoIDBytes is the size of a repository ID: 16 random bytes, shown
	// in hex.
	RepoIDBytes = 16
)

// Destination is where backups of one purpose are written: a repository
// (package repo) at an S3 endpoint or in a named directory.
type Destination struct {
	// Name names it in plans and in the API.
	Name string
	// Kind is where its repository is.
	Kind DestinationKind
	// Purpose is what its repository holds.
	Purpose Purpose

	// Endpoint is the https origin of an S3 destination, normalised by
	// CheckEndpoint; Region, Bucket and Prefix say where in it.
	Endpoint string
	Region   string
	Bucket   string
	Prefix   string
	// AccessKeyID is the public half of the credential; Secret its secret,
	// sealed through the KMS with SecretAAD(Name). Never shown.
	AccessKeyID string
	Secret      iam.SealedSecret
	// Lock and LockDays are the Object Lock retention put on every object
	// written, and extended on chunks a later backup reuses.
	Lock     LockMode
	LockDays int
	// CAPEM, of an s3 destination, is the certificates the endpoint's own
	// must chain to, in PEM; empty is the system's roots. Certificates are
	// public: no key is ever part of a destination.
	CAPEM []byte

	// Dir is the name of a directory declared on nodes, of a filesystem
	// destination.
	Dir string

	// RepoID names the repository once it is created or connected: 32 hex
	// digits. Empty until then.
	RepoID string
	// Slot is the fingerprint of the deployment slot this deployment wrote
	// into the repository when it created or connected it
	// (repo.Slot.Fingerprint, 64 hex digits). The deployment writes to the
	// repository - backs up into it, sweeps it - only while the header's
	// deployment slot still has it: a deployment that connected since with
	// the recovery key holds the repository, and this one only restores
	// from it until it connects again (ADR-0058 item 9).
	Slot string
	// Sweep is the fence of a sweep of the repository: while it is held,
	// no backup into the repository starts, and the epoch names the
	// generation of what nodes remember the repository holds.
	Sweep Sweep
	// CreatedAt and UpdatedAt are the leader's times of the entries.
	CreatedAt, UpdatedAt time.Time
}

// DestinationResource is the admin resource of a destination, as policies
// name it.
func DestinationResource(name string) string {
	return "backup-destination/" + name
}

// SecretAAD is the associated data of a destination's sealed secret: the
// secret cannot be moved to another destination.
func SecretAAD(name string) []byte {
	return []byte("cactusfs-backup-destination:" + name)
}

// ValidName reports whether s can name a destination, a plan or a
// directory: 1 to 63 lowercase letters, digits and hyphens, beginning and
// ending with a letter or digit.
func ValidName(s string) bool {
	if s == "" || len(s) > MaxNameBytes {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !lowerAlnum(c) && (c != '-' || i == 0 || i == len(s)-1) {
			return false
		}
	}
	return true
}

// ValidRepoID reports whether s has the form of a repository ID.
func ValidRepoID(s string) bool {
	return validHex(s, RepoIDBytes)
}

// Validate checks a destination against its rules. The error wraps
// ErrInvalid; it never repeats the endpoint, which may hold what a user
// typed by mistake.
func (d Destination) Validate() error {
	switch {
	case !ValidName(d.Name):
		return invalid("a destination's name is 1 to 63 lowercase letters, digits and hyphens")
	case !d.Kind.Valid():
		return invalid("a destination is of kind s3 or filesystem")
	case !d.Purpose.Valid():
		return invalid("a destination holds data or config")
	case d.RepoID != "" && !ValidRepoID(d.RepoID):
		return invalid("the repository ID is 32 hex digits")
	case d.Slot != "" && (d.RepoID == "" || !validHex(d.Slot, 32)):
		return invalid("the slot of a repository is 64 hex digits, of a destination with a repository")
	}
	if d.Kind == KindFilesystem {
		switch {
		case !ValidName(d.Dir):
			return invalid("a filesystem destination names a directory declared on the nodes")
		case d.Endpoint != "" || d.Region != "" || d.Bucket != "" || d.Prefix != "" || d.AccessKeyID != "" || sealed(d.Secret):
			return invalid("a filesystem destination has no endpoint, bucket or credential")
		case d.Lock != LockNone || d.LockDays != 0:
			return invalid("only an s3 destination puts Object Lock on what it writes")
		case len(d.CAPEM) > 0:
			return invalid("only an s3 destination names certificates")
		}
		return nil
	}
	if d.Dir != "" {
		return invalid("an s3 destination names no directory")
	}
	if normal, err := CheckEndpoint(d.Endpoint); err != nil {
		return err
	} else if normal != d.Endpoint {
		return invalid("the endpoint is not in its normal form")
	}
	switch {
	case !validRegion(d.Region):
		return invalid("a region is at most 32 lowercase letters, digits and hyphens")
	case !ValidBucketName(d.Bucket):
		return invalid("the bucket is not a valid bucket name")
	case !validPrefix(d.Prefix):
		return invalid("a prefix is at most 512 bytes of segments of letters, digits, dots, hyphens and underscores")
	case d.AccessKeyID == "" || len(d.AccessKeyID) > MaxAccessKeyIDBytes || !printable(d.AccessKeyID):
		return invalid("an s3 destination has an access key ID of 1 to 128 printable characters")
	case !sealed(d.Secret) || !sealedFits(d.Secret):
		return invalid("an s3 destination has a secret, sealed")
	case delivery.CheckCAFraming(d.CAPEM) != nil:
		// The framing only, a rule of bytes: the use case parses them
		// (delivery.CheckCA), as it does a target's.
		return invalid(fmt.Sprintf("the certificates are at most %d bytes of PEM blocks of certificates, and nothing else", delivery.MaxCAPEMBytes))
	}
	switch d.Lock {
	case LockNone:
		if d.LockDays != 0 {
			return invalid("a lock period needs a lock mode")
		}
	case LockGovernance, LockCompliance:
		if d.LockDays < 1 || d.LockDays > MaxLockDays {
			return invalid(fmt.Sprintf("a lock period is 1 to %d days", MaxLockDays))
		}
	default:
		return invalid("a lock mode is GOVERNANCE or COMPLIANCE")
	}
	return nil
}

// SameRepository reports whether two destinations would write into one
// repository: the same directory, or the same endpoint and bucket with one
// prefix within the other. A data and a configuration destination must not
// (ADR-0058 item 2).
func SameRepository(a, b Destination) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == KindFilesystem {
		return a.Dir == b.Dir
	}
	if a.Endpoint != b.Endpoint || a.Bucket != b.Bucket {
		return false
	}
	return within(a.Prefix, b.Prefix) || within(b.Prefix, a.Prefix)
}

// within reports whether prefix inner lies within outer, segment by segment.
func within(inner, outer string) bool {
	return outer == "" || inner == outer || strings.HasPrefix(inner, outer+"/")
}

// AdmitDestination checks that a destination may be stored among those
// already defined: within the bound, and not writing into another's
// repository. A destination of a name already stored replaces it; its kind
// and purpose may change only while no plan names it.
func AdmitDestination(stored []Destination, plans []Plan, d Destination) error {
	if err := d.Validate(); err != nil {
		return err
	}
	count := 0
	for _, other := range stored {
		if other.Name == d.Name {
			if (other.Kind != d.Kind || other.Purpose != d.Purpose) && namedByPlan(plans, d.Name) {
				return fmt.Errorf("%w: a plan names the destination; its kind and purpose stay", ErrInUse)
			}
			continue
		}
		count++
		if SameRepository(other, d) {
			return invalid("another destination writes into the same place")
		}
	}
	if count >= MaxDestinations {
		return ErrTooMany
	}
	return nil
}

// RemoveDestination checks that a destination may be removed: no plan names
// it.
func RemoveDestination(plans []Plan, name string) error {
	if namedByPlan(plans, name) {
		return fmt.Errorf("%w: a plan names the destination", ErrInUse)
	}
	return nil
}

func namedByPlan(plans []Plan, name string) bool {
	for _, p := range plans {
		if p.DataDestination == name || p.ConfigDestination == name {
			return true
		}
	}
	return false
}

// CheckEndpoint checks the endpoint of an S3 destination and returns it in
// its normal form, "https://host[:port]":
//
//   - https only: nothing is sent in the clear;
//   - no user, query, fragment or path: the credential is the sealed
//     secret, and the bucket is addressed path-style from the root;
//   - a host that is a DNS name or an IP address.
//
// Whether an address may be connected to is decided by the egress client
// when it is, of the address the name resolves to (`--egress-allow` for
// private addresses, ADR-0058 item 7). The error wraps ErrInvalid and never
// repeats the endpoint.
func CheckEndpoint(endpoint string) (string, error) {
	if endpoint == "" || len(endpoint) > MaxEndpointBytes || !printable(endpoint) || strings.Contains(endpoint, "\\") {
		return "", invalid("an endpoint is 1 to 2048 printable characters")
	}
	if !strings.HasPrefix(endpoint, "https://") {
		return "", invalid("an endpoint begins with https://")
	}
	// The parser's error repeats its input and is not passed on.
	u, err := url.Parse(endpoint)
	switch {
	case err != nil || u.Opaque != "":
		return "", invalid("the endpoint is not a URL")
	case u.User != nil || strings.Contains(endpoint, "@"):
		return "", invalid("no user and no password in an endpoint: the credential is the secret")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(endpoint, "?#"):
		return "", invalid("no query and no fragment in an endpoint")
	case u.Path != "" && u.Path != "/":
		return "", invalid("an endpoint has no path: the bucket is addressed from its root")
	case strings.Contains(u.Host, "%"):
		return "", invalid("no zone and nothing escaped in the host")
	}
	host, port := u.Hostname(), 443
	if text := u.Port(); text != "" {
		n, err := strconv.ParseUint(text, 10, 16)
		if err != nil || n == 0 || n > math.MaxUint16 {
			return "", invalid("a port is 1 to 65535")
		}
		port = int(n)
	} else if strings.HasSuffix(u.Host, ":") {
		return "", invalid("a port is 1 to 65535")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsUnspecified() || addr.IsMulticast() {
			return "", invalid("an address the deployment never connects to")
		}
		host = addr.String()
		if addr.Is6() {
			host = "[" + host + "]"
		}
	} else if !hostName(host) {
		return "", invalid("the host is a DNS name or an IP address")
	} else {
		host = strings.ToLower(host)
	}
	if port != 443 {
		host += ":" + strconv.Itoa(port)
	}
	return "https://" + host, nil
}

// ValidBucketName reports whether s has the form of an S3 bucket name: 3 to
// 63 lowercase letters, digits, dots and hyphens, labels beginning and
// ending with a letter or digit. The app also holds names to the bucket
// package's rules (bucket.ValidateName), which add reserved prefixes and
// suffixes.
func ValidBucketName(s string) bool {
	if len(s) < 3 || len(s) > 63 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if label == "" || !lowerAlnum(label[0]) || !lowerAlnum(label[len(label)-1]) {
			return false
		}
		for i := range len(label) {
			if c := label[i]; !lowerAlnum(c) && c != '-' {
				return false
			}
		}
	}
	_, err := netip.ParseAddr(s)
	return err != nil
}

// hostName reports whether host can be a DNS name: labels of letters,
// digits, hyphens and underscores, at most 253 bytes, the last not a number.
func hostName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	last := ""
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !lowerAlnum(c) && !upper(c) && c != '-' && c != '_' {
				return false
			}
		}
		last = label
	}
	_, err := strconv.ParseUint(last, 0, 64)
	return err != nil
}

func validRegion(s string) bool {
	if len(s) > MaxRegionBytes {
		return false
	}
	for i := range len(s) {
		if c := s[i]; !lowerAlnum(c) && c != '-' {
			return false
		}
	}
	return true
}

// validPrefix reports whether s can be the prefix of an S3 destination:
// empty, or segments of [A-Za-z0-9._-] joined by "/", none "." or "..", no
// leading or trailing slash.
func validPrefix(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > MaxPrefixBytes {
		return false
	}
	for segment := range strings.SplitSeq(s, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for i := range len(segment) {
			c := segment[i]
			if !lowerAlnum(c) && !upper(c) && c != '.' && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}

func sealed(s iam.SealedSecret) bool {
	return s.KMSKeyID != "" || len(s.WrappedKey) > 0 || len(s.Nonce) > 0 || len(s.Ciphertext) > 0
}

func sealedFits(s iam.SealedSecret) bool {
	return s.KMSKeyID != "" && len(s.WrappedKey) > 0 && len(s.Nonce) > 0 && len(s.Ciphertext) > 0 &&
		len(s.KMSKeyID) <= MaxSealedBytes && len(s.WrappedKey) <= MaxSealedBytes &&
		len(s.Nonce) <= MaxSealedBytes && len(s.Ciphertext) <= MaxSealedBytes
}

func upper(c byte) bool {
	return c >= 'A' && c <= 'Z'
}

func lowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func printable(s string) bool {
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

func validHex(s string, size int) bool {
	if len(s) != 2*size {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func invalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, reason)
}
