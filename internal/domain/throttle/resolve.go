package throttle

import (
	"net/netip"
	"slices"
	"time"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// Limiter keys of the address scope: each IPv4 address is its own key,
// each IPv6 /64 is one.
const (
	ipv4KeyBits = 32
	ipv6KeyBits = 64
)

// maxGateways bounds the G a rate is divided by, so that intervals stay
// far from overflow.
const maxGateways = 1 << 20

// nanosPerMilliRate is how many nanoseconds one request takes at a rate of
// one thousandth of a request per second: 1000 s.
const nanosPerMilliRate = int64(1000 * time.Second)

// Effective is a limit as one gateway enforces it.
type Effective struct {
	// Interval is the GCRA emission interval: one request every Interval
	// on average. Never 0 in an Applied (0 is unlimited, no limiter).
	Interval time.Duration
	// Burst is how many requests may come at once.
	Burst int
	// Queue is whether requests this limit holds back may wait; it is
	// false whenever the global switch is off.
	Queue bool
	// MaxWait is the longest such a request may wait.
	MaxWait time.Duration
	// Depth is how many requests may wait for one key.
	Depth int
}

// Divide returns the emission interval and burst one gateway enforces of
// a rate and burst shared by gateways gateways (mode divided): rate/G,
// rounded so that G gateways together never pass the rate, and a burst of
// max(1, ceil(burst/G)). A burst of 0 is the default, max(1, ceil(rate)).
// A rate of 0 (or below) is unlimited: interval 0. gateways below 1 is 1.
func Divide(rate Rate, burst, gateways int) (time.Duration, int) {
	if rate <= 0 {
		return 0, 0
	}
	g := int64(min(max(gateways, 1), maxGateways))
	if burst <= 0 {
		burst = defaultBurst(rate)
	}
	interval := ceilDiv(g*nanosPerMilliRate, int64(rate))
	share := max(1, int(ceilDiv(int64(burst), g)))
	return time.Duration(interval), share
}

// defaultBurst is max(1, ceil(rate)).
func defaultBurst(rate Rate) int {
	return max(1, int(ceilDiv(int64(rate), 1000)))
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// Facts are what a request is limited by. Empty fields name nothing.
type Facts struct {
	// User is the user's name, RootKey or AnonymousKey.
	User string
	// AccessKey is the access key ID the request was signed with.
	AccessKey string
	// Address is the client's address.
	Address netip.Addr
	// Bucket is the bucket the request names.
	Bucket string
	// Key is the object key the request names.
	Key string
	// ListPrefix is the prefix of a listing; read only when Key is empty.
	ListPrefix string
}

// Applied is one limit that applies to a request.
type Applied struct {
	// Scope is the limit's scope.
	Scope Scope
	// Key is the limiter key: the user, the access key ID, the address's
	// /32 or /64, the bucket, or bucket/path. A limiter's identity is the
	// pair (Scope, Key): Key is unique only within its Scope, since a user
	// may be named like another user's access key ID, so whoever keeps
	// limiters keys them by both and never by Key alone.
	Key string
	// Entry is the key of the entry that set the limit; "" for the
	// scope's default.
	Entry string
	// Limit is the limit as this gateway enforces it.
	Limit Effective
}

// Compiled are settings made ready to resolve requests against. It is
// read-only once made, and safe for concurrent use.
type Compiled struct {
	settings Settings
	gateways int
	defaults [ScopeBucket + 1]Effective
	users    map[string]compiledEntry
	keys     map[string]compiledEntry
	buckets  map[string]compiledEntry
	subs     map[string]*subTree
	v4, v6   addressTable
}

// compiledEntry is an entry's limit with the key it was written with.
type compiledEntry struct {
	entry string
	limit Effective
}

// subTree holds the sub-bucket entries of one bucket.
type subTree struct {
	depths   []bool // depths[d] is whether an entry of depth d exists
	maxDepth int
	paths    map[string]compiledEntry
}

// addressTable holds the address entries of one family.
type addressTable struct {
	bits    []int // the prefix lengths entries have, longest first
	entries map[netip.Prefix]compiledEntry
}

// Compile validates s and makes it ready to resolve requests on a
// deployment of gateways gateway nodes (1 standalone). In mode divided
// each limit is divided by gateways (Divide).
func Compile(s Settings, gateways int) (*Compiled, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	c := &Compiled{
		settings: s,
		gateways: min(max(gateways, 1), maxGateways),
		users:    map[string]compiledEntry{},
		keys:     map[string]compiledEntry{},
		buckets:  map[string]compiledEntry{},
		subs:     map[string]*subTree{},
		v4:       addressTable{entries: map[netip.Prefix]compiledEntry{}},
		v6:       addressTable{entries: map[netip.Prefix]compiledEntry{}},
	}
	none := Limit{}
	c.defaults[ScopeUser] = c.effective(s.Defaults.User, none)
	c.defaults[ScopeAccessKey] = c.effective(s.Defaults.AccessKey, none)
	c.defaults[ScopeAddress] = c.effective(s.Defaults.Address, none)
	c.defaults[ScopeBucket] = c.effective(s.Defaults.Bucket, none)
	for _, e := range s.Entries {
		c.add(e)
	}
	slices.SortFunc(c.v4.bits, func(a, b int) int { return b - a })
	slices.SortFunc(c.v6.bits, func(a, b int) int { return b - a })
	return c, nil
}

// OverflowLimit returns the limit of a scope's overflow limiter, which
// the keys a scope's default limits share once a node keeps as many
// limiters of the scope as it may: that default. A key an entry limits
// never shares it - it keeps a limiter of its own, or, for an address,
// shares its entry's overflow held to the entry's limit - so an entry made
// to hold one key back never becomes everybody's limit. Its interval is 0
// for a scope without a default (sub-buckets have none), and for
// ScopeNode.
func (c *Compiled) OverflowLimit(scope Scope) Effective {
	if scope < ScopeUser || scope > ScopeBucket {
		return Effective{}
	}
	return c.defaults[scope]
}

// add files one validated entry.
func (c *Compiled) add(e Entry) {
	switch e.Scope {
	case ScopeUser:
		c.users[e.Key] = compiledEntry{e.Key, c.effective(e.Limit, c.settings.Defaults.User)}
	case ScopeAccessKey:
		c.keys[e.Key] = compiledEntry{e.Key, c.effective(e.Limit, c.settings.Defaults.AccessKey)}
	case ScopeAddress:
		prefix, _ := ParseAddressKey(e.Key)
		table := &c.v4
		if prefix.Addr().Is6() {
			table = &c.v6
		}
		if !slices.Contains(table.bits, prefix.Bits()) {
			table.bits = append(table.bits, prefix.Bits())
		}
		table.entries[prefix] = compiledEntry{e.Key, c.effective(e.Limit, c.settings.Defaults.Address)}
	case ScopeBucket:
		c.buckets[e.Key] = compiledEntry{e.Key, c.effective(e.Limit, c.settings.Defaults.Bucket)}
	case ScopeSubBucket:
		name, path, _ := ParseSubBucketKey(e.Key)
		tree := c.subs[name]
		if tree == nil {
			tree = &subTree{paths: map[string]compiledEntry{}}
			c.subs[name] = tree
		}
		depth := bucket.Depth(path)
		if depth >= len(tree.depths) {
			tree.depths = append(tree.depths, make([]bool, depth+1-len(tree.depths))...)
		}
		tree.depths[depth] = true
		tree.maxDepth = max(tree.maxDepth, depth)
		tree.paths[path] = compiledEntry{e.Key, c.effective(e.Limit, Limit{})}
	}
}

// effective makes a limit what this gateway enforces: queue settings
// inherited from parent (the scope's default) and then the global ones;
// the rate divided in mode divided.
func (c *Compiled) effective(l, parent Limit) Effective {
	q := c.settings.Queue
	mode := l.Queue
	if mode == "" || mode == QueueInherit {
		mode = parent.Queue
	}
	maxWait := firstSet(l.MaxWaitMS, parent.MaxWaitMS, q.MaxWaitMS)
	depth := firstSet(l.QueueDepth, parent.QueueDepth, q.Depth)
	gateways := 1
	if c.settings.Mode == ModeDivided {
		gateways = c.gateways
	}
	interval, burst := Divide(l.Rate, l.Burst, gateways)
	return Effective{
		Interval: interval,
		Burst:    burst,
		Queue:    q.Enabled && mode != QueueOff,
		MaxWait:  time.Duration(maxWait) * time.Millisecond,
		Depth:    depth,
	}
}

func firstSet(values ...int) int {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

// Settings returns the settings c was compiled from.
func (c *Compiled) Settings() Settings { return c.settings }

// Enabled reports whether the settings enforce anything. Resolve answers
// whether or not they do, so that a request can be explained.
func (c *Compiled) Enabled() bool { return c.settings.Enabled }

// Revision is the revision of the settings.
func (c *Compiled) Revision() uint64 { return c.settings.Revision }

// Gateways is the G rates were divided by in mode divided.
func (c *Compiled) Gateways() int { return c.gateways }

// NodeCapacity is how many requests may wait on one node in all.
func (c *Compiled) NodeCapacity() int { return c.settings.Queue.NodeCapacity }

// Resolve returns the limits that apply to a request with facts f, in
// scope order - user, access key, address, bucket, then the sub-buckets
// outermost first. A key named by an entry takes the entry's limit, any
// other its scope's default; a limit of rate 0 is no limiter and is left
// out. The address takes the entry of the longest prefix that holds it,
// and is limited per /32 (IPv4) or /64 (IPv6). Sub-buckets apply at every
// level of the key (or of ListPrefix when Key is empty) an entry names,
// as bucket.SubBucketChain finds them. nil means no limit applies.
func (c *Compiled) Resolve(f Facts) []Applied {
	return c.AppendResolved(nil, f)
}

// AppendResolved appends what Resolve returns to dst, so that a caller can
// reuse one slice: a request no limit applies to then allocates nothing.
func (c *Compiled) AppendResolved(dst []Applied, f Facts) []Applied {
	if f.User != "" {
		dst = c.appendKeyed(dst, ScopeUser, f.User, c.users)
	}
	if f.AccessKey != "" {
		dst = c.appendKeyed(dst, ScopeAccessKey, f.AccessKey, c.keys)
	}
	if f.Address.IsValid() {
		dst = c.appendAddress(dst, f.Address)
	}
	if f.Bucket != "" {
		dst = c.appendKeyed(dst, ScopeBucket, f.Bucket, c.buckets)
		if tree := c.subs[f.Bucket]; tree != nil {
			key := f.Key
			if key == "" {
				key = f.ListPrefix
			}
			dst = tree.appendMatches(dst, f.Bucket, key)
		}
	}
	return dst
}

func (c *Compiled) appendKeyed(dst []Applied, s Scope, key string, entries map[string]compiledEntry) []Applied {
	if e, ok := entries[key]; ok {
		if e.limit.Interval > 0 {
			dst = append(dst, Applied{Scope: s, Key: key, Entry: e.entry, Limit: e.limit})
		}
		return dst
	}
	if d := c.defaults[s]; d.Interval > 0 {
		dst = append(dst, Applied{Scope: s, Key: key, Limit: d})
	}
	return dst
}

func (c *Compiled) appendAddress(dst []Applied, addr netip.Addr) []Applied {
	// An IPv4 address mapped into IPv6 is the IPv4 address: its limiter
	// and its entries are the IPv4 ones, whoever calls.
	addr = addr.Unmap().WithZone("")
	table, bits := &c.v4, ipv4KeyBits
	if addr.Is6() {
		table, bits = &c.v6, ipv6KeyBits
	}
	limit, entry := c.defaults[ScopeAddress], ""
	for _, b := range table.bits {
		prefix, err := addr.Prefix(b)
		if err != nil {
			continue
		}
		if e, ok := table.entries[prefix]; ok {
			limit, entry = e.limit, e.entry
			break
		}
	}
	if limit.Interval <= 0 {
		return dst
	}
	key, _ := addr.Prefix(bits)
	return append(dst, Applied{Scope: ScopeAddress, Key: key.String(), Entry: entry, Limit: limit})
}

// appendMatches appends the entries of the sub-buckets key is in, walking
// the chain bucket.SubBucketChain names no deeper than the deepest entry.
func (t *subTree) appendMatches(dst []Applied, bucketName, key string) []Applied {
	depth, start := 0, 0
	for i := 0; i < len(key) && i <= bucket.MaxSubBucketPathBytes; i++ {
		if key[i] != '/' {
			continue
		}
		if bucket.ValidateSubBucketName(key[start:i]) != nil {
			break
		}
		depth++
		if depth > t.maxDepth {
			break
		}
		start = i + 1
		if !t.depths[depth] {
			continue
		}
		if e, ok := t.paths[key[:i]]; ok && e.limit.Interval > 0 {
			dst = append(dst, Applied{Scope: ScopeSubBucket, Key: bucketName + "/" + key[:i], Entry: e.entry, Limit: e.limit})
		}
	}
	return dst
}
