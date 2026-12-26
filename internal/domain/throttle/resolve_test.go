package throttle

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

func TestDivide(t *testing.T) {
	tests := []struct {
		name         string
		rate         Rate
		burst, g     int
		wantInterval time.Duration
		wantBurst    int
	}{
		{"unlimited", 0, 5, 3, 0, 0},
		{"negative is unlimited", -1, 5, 3, 0, 0},
		{"one a second", 1000, 1, 1, time.Second, 1},
		{"half a second", 500, 0, 1, 2 * time.Second, 1},
		{"default burst is ceil(rate)", 2500, 0, 1, 400 * time.Millisecond, 3},
		{"least rate", 1, 0, 1, 1000 * time.Second, 1},
		{"most rate", MaxRate, 0, 1, 10 * time.Microsecond, MaxBurst},
		{"divided by 4", 4000, 8, 4, time.Second, 2},
		{"burst share rounds up", 4000, 9, 4, time.Second, 3},
		{"burst share at least 1", 4000, 1, 4, time.Second, 1},
		{"interval rounds up", 3000, 3, 1, 333_333_334 * time.Nanosecond, 3},
		{"gateways below 1", 1000, 1, 0, time.Second, 1},
		{"tiny rate over many gateways", 1, 1, 5, 5000 * time.Second, 1},
		{"gateways bounded", 1, 1, 1 << 30, time.Duration(maxGateways) * 1000 * time.Second, 1},
	}
	for _, tt := range tests {
		interval, burst := Divide(tt.rate, tt.burst, tt.g)
		if interval != tt.wantInterval || burst != tt.wantBurst {
			t.Errorf("%s: Divide(%d, %d, %d) = %v, %d; want %v, %d", tt.name, tt.rate, tt.burst, tt.g, interval, burst, tt.wantInterval, tt.wantBurst)
		}
	}
}

// TestDivideNeverExceedsTheRate: G gateways each enforcing their share
// never let through more than the configured rate (one request every
// 1/rate seconds) - the interval rounds up.
func TestDivideNeverExceedsTheRate(t *testing.T) {
	s := &sampler{state: 3}
	for range 2000 {
		rate := Rate(1 + s.Uint64()%uint64(MaxRate))
		g := 1 + s.IntN(64)
		interval, burst := Divide(rate, 0, g)
		// G requests per interval: G * 1e12 / interval <= rate (milli).
		if int64(interval)*int64(rate) < int64(g)*nanosPerMilliRate {
			t.Fatalf("Divide(%d, 0, %d) = %v: %d gateways pass the rate", rate, g, interval, g)
		}
		if burst < 1 {
			t.Fatalf("burst %d", burst)
		}
	}
}

func TestResolve(t *testing.T) {
	st := DefaultSettings()
	st.Enabled = true
	st.Mode = ModePerNode
	st.Queue.Enabled = true
	st.Defaults = Defaults{
		User:      Limit{Rate: 10_000, MaxWaitMS: 2000},
		AccessKey: Limit{Rate: 5000, Queue: QueueOff},
		Address:   Limit{Rate: 20_000},
		Bucket:    Limit{Rate: 50_000, QueueDepth: 7},
	}
	st.Entries = []Entry{
		{Scope: ScopeUser, Key: "alice", Limit: Limit{Rate: 1000, Burst: 2}},
		{Scope: ScopeUser, Key: "svc"}, // exempt
		{Scope: ScopeUser, Key: RootKey, Limit: Limit{Rate: 100_000}},
		{Scope: ScopeAccessKey, Key: "AKIAAAAAAAAAAAAAAAAA", Limit: Limit{Rate: 2000, Queue: QueueOn}},
		{Scope: ScopeAddress, Key: "10.0.0.0/8", Limit: Limit{Rate: 3000}},
		{Scope: ScopeAddress, Key: "10.1.0.0/16", Limit: Limit{Rate: 4000}},
		{Scope: ScopeAddress, Key: "192.0.2.0/24"}, // exempt
		{Scope: ScopeAddress, Key: "2001:db8::/32", Limit: Limit{Rate: 6000}},
		{Scope: ScopeBucket, Key: "logs"}, // exempt
		{Scope: ScopeSubBucket, Key: "photos/a", Limit: Limit{Rate: 7000}},
		{Scope: ScopeSubBucket, Key: "photos/a/b/c", Limit: Limit{Rate: 8000, MaxWaitMS: 300}},
		{Scope: ScopeSubBucket, Key: "logs/a"}, // exempt, rate 0
	}
	c, err := Compile(st, 4)
	if err != nil {
		t.Fatal(err)
	}
	q := func(interval time.Duration, burst int, queue bool, wait time.Duration, depth int) Effective {
		return Effective{Interval: interval, Burst: burst, Queue: queue, MaxWait: wait, Depth: depth}
	}
	ms := time.Millisecond
	tests := []struct {
		name string
		f    Facts
		want []Applied
	}{
		{"nothing", Facts{}, nil},
		{"default user", Facts{User: "bob"}, []Applied{{ScopeUser, "bob", "", q(100*ms, 10, true, 2000*ms, 100)}}},
		{"user entry inherits the default's wait", Facts{User: "alice"}, []Applied{{ScopeUser, "alice", "alice", q(time.Second, 2, true, 2000*ms, 100)}}},
		{"exempt user", Facts{User: "svc"}, nil},
		{"root", Facts{User: RootKey}, []Applied{{ScopeUser, RootKey, RootKey, q(10*ms, 100, true, 2000*ms, 100)}}},
		{"access key default queue off", Facts{AccessKey: "AKIAZZZZZZZZZZZZZZZZ"}, []Applied{{ScopeAccessKey, "AKIAZZZZZZZZZZZZZZZZ", "", q(200*ms, 5, false, 5000*ms, 100)}}},
		{"access key entry queue on", Facts{AccessKey: "AKIAAAAAAAAAAAAAAAAA"}, []Applied{{ScopeAccessKey, "AKIAAAAAAAAAAAAAAAAA", "AKIAAAAAAAAAAAAAAAAA", q(500*ms, 2, true, 5000*ms, 100)}}},
		{"address most specific", Facts{Address: netip.MustParseAddr("10.1.2.3")}, []Applied{{ScopeAddress, "10.1.2.3/32", "10.1.0.0/16", q(250*ms, 4, true, 5000*ms, 100)}}},
		{"address /8", Facts{Address: netip.MustParseAddr("10.2.2.3")}, []Applied{{ScopeAddress, "10.2.2.3/32", "10.0.0.0/8", q(333_333_334, 3, true, 5000*ms, 100)}}},
		{"address mapped", Facts{Address: netip.MustParseAddr("::ffff:10.2.2.3")}, []Applied{{ScopeAddress, "10.2.2.3/32", "10.0.0.0/8", q(333_333_334, 3, true, 5000*ms, 100)}}},
		{"address mapped, default", Facts{Address: netip.MustParseAddr("::ffff:198.51.100.1")}, []Applied{{ScopeAddress, "198.51.100.1/32", "", q(50*ms, 20, true, 5000*ms, 100)}}},
		{"address default", Facts{Address: netip.MustParseAddr("198.51.100.1")}, []Applied{{ScopeAddress, "198.51.100.1/32", "", q(50*ms, 20, true, 5000*ms, 100)}}},
		{"address exempt", Facts{Address: netip.MustParseAddr("192.0.2.9")}, nil},
		{"ipv6 per /64", Facts{Address: netip.MustParseAddr("2001:db8:1:2:3:4:5:6")}, []Applied{{ScopeAddress, "2001:db8:1:2::/64", "2001:db8::/32", q(166_666_667, 6, true, 5000*ms, 100)}}},
		{"ipv6 default", Facts{Address: netip.MustParseAddr("2001:db9::1")}, []Applied{{ScopeAddress, "2001:db9::/64", "", q(50*ms, 20, true, 5000*ms, 100)}}},
		{"ipv6 zone dropped", Facts{Address: netip.MustParseAddr("fe80::1%eth0")}, []Applied{{ScopeAddress, "fe80::/64", "", q(50*ms, 20, true, 5000*ms, 100)}}},
		{"bucket default", Facts{Bucket: "media"}, []Applied{{ScopeBucket, "media", "", q(20*ms, 50, true, 5000*ms, 7)}}},
		{"bucket exempt and its exempt sub-bucket", Facts{Bucket: "logs", Key: "a/k"}, nil},
		{"sub-buckets at configured depths", Facts{Bucket: "photos", Key: "a/b/c/d/k"}, []Applied{
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
			{ScopeSubBucket, "photos/a", "photos/a", q(142_857_143, 7, true, 5000*ms, 100)},
			{ScopeSubBucket, "photos/a/b/c", "photos/a/b/c", q(125*ms, 8, true, 300*ms, 100)},
		}},
		{"key at the sub-bucket's name is not in it", Facts{Bucket: "photos", Key: "a"}, []Applied{
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
		}},
		{"chain ends at a segment no sub-bucket has", Facts{Bucket: "photos", Key: "a/B/c/k"}, []Applied{
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
			{ScopeSubBucket, "photos/a", "photos/a", q(142_857_143, 7, true, 5000*ms, 100)},
		}},
		{"listing prefix", Facts{Bucket: "photos", ListPrefix: "a/b/c/"}, []Applied{
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
			{ScopeSubBucket, "photos/a", "photos/a", q(142_857_143, 7, true, 5000*ms, 100)},
			{ScopeSubBucket, "photos/a/b/c", "photos/a/b/c", q(125*ms, 8, true, 300*ms, 100)},
		}},
		{"key wins over listing prefix", Facts{Bucket: "photos", Key: "x/k", ListPrefix: "a/"}, []Applied{
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
		}},
		{"sub-bucket without bucket", Facts{Key: "a/b/c/k"}, nil},
		{"every scope in order", Facts{User: "alice", AccessKey: "AKIAAAAAAAAAAAAAAAAA", Address: netip.MustParseAddr("10.1.0.1"), Bucket: "photos", Key: "a/k"}, []Applied{
			{ScopeUser, "alice", "alice", q(time.Second, 2, true, 2000*ms, 100)},
			{ScopeAccessKey, "AKIAAAAAAAAAAAAAAAAA", "AKIAAAAAAAAAAAAAAAAA", q(500*ms, 2, true, 5000*ms, 100)},
			{ScopeAddress, "10.1.0.1/32", "10.1.0.0/16", q(250*ms, 4, true, 5000*ms, 100)},
			{ScopeBucket, "photos", "", q(20*ms, 50, true, 5000*ms, 7)},
			{ScopeSubBucket, "photos/a", "photos/a", q(142_857_143, 7, true, 5000*ms, 100)},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := c.Resolve(tt.f)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Resolve(%+v) =\n%+v\nwant\n%+v", tt.f, got, tt.want)
			}
		})
	}
	if !c.Enabled() || c.Revision() != 0 || c.Gateways() != 4 || c.NodeCapacity() != DefaultNodeCapacity || !reflect.DeepEqual(c.Settings(), st) {
		t.Errorf("accessors of %+v", c)
	}
}

func TestResolveQueueInheritance(t *testing.T) {
	tests := []struct {
		name          string
		global        bool
		def, entry    QueueMode
		want          bool
		entryWaitMS   int
		defaultWaitMS int
		wantWait      time.Duration
	}{
		{"switch off wins over on", false, QueueOn, QueueOn, false, 0, 0, 5 * time.Second},
		{"inherit everything", true, "", "", true, 0, 0, 5 * time.Second},
		{"default off", true, QueueOff, QueueInherit, false, 0, 1000, time.Second},
		{"entry on over default off", true, QueueOff, QueueOn, true, 200, 1000, 200 * time.Millisecond},
		{"entry off", true, QueueOn, QueueOff, false, 0, 0, 5 * time.Second},
	}
	for _, tt := range tests {
		st := DefaultSettings()
		st.Queue.Enabled = tt.global
		st.Defaults.Bucket = Limit{Rate: 1000, Queue: tt.def, MaxWaitMS: tt.defaultWaitMS}
		st.Entries = []Entry{{Scope: ScopeBucket, Key: "photos", Limit: Limit{Rate: 1000, Queue: tt.entry, MaxWaitMS: tt.entryWaitMS}}}
		c, err := Compile(st, 1)
		if err != nil {
			t.Fatal(err)
		}
		got := c.Resolve(Facts{Bucket: "photos"})
		if len(got) != 1 || got[0].Limit.Queue != tt.want || got[0].Limit.MaxWait != tt.wantWait {
			t.Errorf("%s: Resolve = %+v, want queue %v, wait %v", tt.name, got, tt.want, tt.wantWait)
		}
	}
}

func TestDividedModeDividesEveryLimit(t *testing.T) {
	st := DefaultSettings()
	st.Defaults.User = Limit{Rate: 4000, Burst: 8}
	st.Entries = []Entry{{Scope: ScopeSubBucket, Key: "photos/a", Limit: Limit{Rate: 4000}}}
	c, err := Compile(st, 4)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Resolve(Facts{User: "alice", Bucket: "photos", Key: "a/k"})
	if len(got) != 2 || got[0].Limit.Interval != time.Second || got[0].Limit.Burst != 2 ||
		got[1].Limit.Interval != time.Second || got[1].Limit.Burst != 1 {
		t.Errorf("Resolve = %+v, want one a second each, bursts 2 and 1", got)
	}
}

// TestResolveAllocatesNothingWhenNothingApplies: the unlimited path.
func TestResolveAllocatesNothingWhenNothingApplies(t *testing.T) {
	st := DefaultSettings()
	st.Entries = []Entry{{Scope: ScopeSubBucket, Key: "photos/a", Limit: Limit{Rate: 1000}}}
	c, err := Compile(st, 1)
	if err != nil {
		t.Fatal(err)
	}
	f := Facts{User: "alice", AccessKey: "AKIAAAAAAAAAAAAAAAAA", Address: netip.MustParseAddr("10.0.0.1"), Bucket: "photos", Key: "b/c/d/k"}
	dst := make([]Applied, 0, 8)
	if n := testing.AllocsPerRun(100, func() { dst = c.AppendResolved(dst[:0], f) }); n != 0 {
		t.Errorf("AppendResolved allocates %v times, want 0", n)
	}
}

// oracleResolve restates Resolve slowly, from the settings alone.
func oracleResolve(st Settings, gateways int, f Facts) []Applied {
	g := 1
	if st.Mode == ModeDivided {
		g = min(max(gateways, 1), maxGateways)
	}
	eff := func(l, parent Limit) Effective {
		if l.Rate == 0 {
			return Effective{}
		}
		burst := l.Burst
		if burst == 0 {
			burst = max(1, int((l.Rate+999)/1000))
		}
		mode := l.Queue
		if mode == "" || mode == QueueInherit {
			mode = parent.Queue
		}
		wait, depth := l.MaxWaitMS, l.QueueDepth
		if wait == 0 {
			wait = parent.MaxWaitMS
		}
		if wait == 0 {
			wait = st.Queue.MaxWaitMS
		}
		if depth == 0 {
			depth = parent.QueueDepth
		}
		if depth == 0 {
			depth = st.Queue.Depth
		}
		return Effective{
			Interval: time.Duration((int64(g)*int64(1000*time.Second) + int64(l.Rate) - 1) / int64(l.Rate)),
			Burst:    max(1, (burst+g-1)/g),
			Queue:    st.Queue.Enabled && mode != QueueOff,
			MaxWait:  time.Duration(wait) * time.Millisecond,
			Depth:    depth,
		}
	}
	var out []Applied
	add := func(s Scope, key, entry string, e Effective) {
		if e.Interval > 0 {
			out = append(out, Applied{s, key, entry, e})
		}
	}
	keyed := func(s Scope, key string, def Limit) {
		for _, e := range st.Entries {
			if e.Scope == s && e.Key == key {
				add(s, key, key, eff(e.Limit, def))
				return
			}
		}
		add(s, key, "", eff(def, Limit{}))
	}
	if f.User != "" {
		keyed(ScopeUser, f.User, st.Defaults.User)
	}
	if f.AccessKey != "" {
		keyed(ScopeAccessKey, f.AccessKey, st.Defaults.AccessKey)
	}
	if f.Address.IsValid() {
		addr := f.Address.Unmap().WithZone("")
		best, bestBits := -1, -1
		for i, e := range st.Entries {
			if e.Scope != ScopeAddress {
				continue
			}
			p := netip.MustParsePrefix(e.Key)
			if p.Contains(addr) && p.Bits() > bestBits {
				best, bestBits = i, p.Bits()
			}
		}
		bits := 32
		if addr.Is6() {
			bits = 64
		}
		key := netip.PrefixFrom(addr, bits).Masked().String()
		if best >= 0 {
			add(ScopeAddress, key, st.Entries[best].Key, eff(st.Entries[best].Limit, st.Defaults.Address))
		} else {
			add(ScopeAddress, key, "", eff(st.Defaults.Address, Limit{}))
		}
	}
	if f.Bucket != "" {
		keyed(ScopeBucket, f.Bucket, st.Defaults.Bucket)
		key := f.Key
		if key == "" {
			key = f.ListPrefix
		}
		for _, path := range bucket.SubBucketChain(key) {
			for _, e := range st.Entries {
				if e.Scope == ScopeSubBucket && e.Key == f.Bucket+"/"+path {
					add(ScopeSubBucket, e.Key, e.Key, eff(e.Limit, Limit{}))
				}
			}
		}
	}
	return out
}

func TestResolveAgreesWithTheOracle(t *testing.T) {
	s := &sampler{state: 4}
	for range 300 {
		st := randomSettings(s)
		g := 1 + s.IntN(6)
		c, err := Compile(st, g)
		if err != nil {
			t.Fatal(err)
		}
		for range 50 {
			f := randomFacts(s)
			if got, want := c.Resolve(f), oracleResolve(st, g, f); !reflect.DeepEqual(got, want) {
				t.Fatalf("settings %+v, facts %+v:\nResolve = %+v\noracle  = %+v", st, f, got, want)
			}
		}
	}
}

// TestDeepSubBucketEntries: an entry at the deepest path a sub-bucket can
// have applies, one level beyond is never reached.
func TestDeepSubBucketEntries(t *testing.T) {
	path := strings.TrimSuffix(strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth), "/")
	if bucket.ValidateDeepSubBucketPath(path) != nil {
		t.Fatalf("test path of %d bytes is not a sub-bucket", len(path))
	}
	st := DefaultSettings()
	st.Entries = []Entry{{Scope: ScopeSubBucket, Key: "photos/" + path, Limit: Limit{Rate: 1000}}}
	c, err := Compile(st, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Resolve(Facts{Bucket: "photos", Key: path + "/k"}); len(got) != 1 || got[0].Key != "photos/"+path {
		t.Errorf("Resolve at the deepest level = %+v", got)
	}
	if got := c.Resolve(Facts{Bucket: "photos", Key: path}); got != nil {
		t.Errorf("Resolve of the path itself = %+v, want nil", got)
	}
}

// FuzzResolve compares Resolve with the oracle on settings drawn from a
// seed and facts the fuzzer writes.
func FuzzResolve(f *testing.F) {
	f.Add(uint64(1), "alice", "AKIAAAAAAAAAAAAAAAAA", []byte{10, 1, 2, 3}, "photos", "a/b/c/k", "")
	f.Add(uint64(2), RootKey, "", []byte{0x20, 0x01, 0x0d, 0xb8, 0, 1, 0, 2, 0, 0, 0, 0, 0, 0, 0, 5}, "logs", "", "x/y/")
	f.Add(uint64(3), "", "", []byte{}, "media.example", "a//b/k", "a/")
	f.Fuzz(func(t *testing.T, seed uint64, user, accessKey string, addr []byte, bucketName, key, listPrefix string) {
		s := &sampler{state: seed}
		st := randomSettings(s)
		g := 1 + s.IntN(6)
		c, err := Compile(st, g)
		if err != nil {
			t.Fatal(err)
		}
		facts := Facts{User: user, AccessKey: accessKey, Bucket: bucketName, Key: key, ListPrefix: listPrefix}
		if a, ok := netip.AddrFromSlice(addr); ok {
			facts.Address = a
		}
		got, want := c.Resolve(facts), oracleResolve(st, g, facts)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("facts %+v:\nResolve = %+v\noracle  = %+v", facts, got, want)
		}
		seen := map[[2]string]bool{}
		for i, a := range got {
			if a.Limit.Interval <= 0 || a.Limit.Burst < 1 || a.Limit.Depth < 1 || a.Limit.MaxWait <= 0 {
				t.Fatalf("applied %+v", a)
			}
			if i > 0 && a.Scope < got[i-1].Scope {
				t.Fatalf("out of scope order: %+v", got)
			}
			id := [2]string{a.Scope.String(), a.Key}
			if seen[id] {
				t.Fatalf("limiter %v twice", id)
			}
			seen[id] = true
		}
	})
}

// TestAppendAddressUnmaps: the address resolver takes an IPv4 address
// mapped into IPv6 as the IPv4 address itself, whoever calls it - its
// entries and its /32 limiter, never an IPv6 /64.
func TestAppendAddressUnmaps(t *testing.T) {
	st := DefaultSettings()
	st.Enabled = true
	st.Defaults.Address = Limit{Rate: 1000}
	st.Entries = []Entry{{Scope: ScopeAddress, Key: "10.0.0.0/8", Limit: Limit{Rate: 2000}}}
	c, err := Compile(st, 1)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		addr, key, entry string
	}{
		{"10.1.2.3", "10.1.2.3/32", "10.0.0.0/8"},
		{"::ffff:10.1.2.3", "10.1.2.3/32", "10.0.0.0/8"},
		{"::ffff:198.51.100.7", "198.51.100.7/32", ""},
		{"2001:db8::1", "2001:db8::/64", ""},
	}
	for _, tt := range tests {
		got := c.appendAddress(nil, netip.MustParseAddr(tt.addr))
		if len(got) != 1 || got[0].Key != tt.key || got[0].Entry != tt.entry {
			t.Errorf("appendAddress(%s) = %+v, want key %s of entry %q", tt.addr, got, tt.key, tt.entry)
		}
	}
}

// TestOverflowLimitIsTheDefault (reviews of BR.8): the overflow limiter
// of a scope, which only keys its default limits share, is held to that
// default; an entry - a stricter one, a ban - never becomes everybody's
// limit, and a scope without a default has none.
func TestOverflowLimitIsTheDefault(t *testing.T) {
	st := DefaultSettings()
	st.Enabled = true
	st.Mode = ModePerNode
	st.Defaults.User = Limit{Rate: 10_000}
	st.Defaults.Address = Limit{Rate: 1000, Burst: 5}
	st.Entries = []Entry{
		{Scope: ScopeUser, Key: "slow", Limit: Limit{Rate: 500, Burst: 3}},
		{Scope: ScopeUser, Key: "fast", Limit: Limit{Rate: 50_000}},
		{Scope: ScopeUser, Key: "exempt"},
		{Scope: ScopeAddress, Key: "10.0.0.0/8", Limit: Limit{Rate: 1000, Burst: 2}},
		{Scope: ScopeAddress, Key: "203.0.113.0/24", Limit: Limit{Rate: 1, Burst: 1}},
		{Scope: ScopeBucket, Key: "media", Limit: Limit{Rate: 1, Burst: 1}},
		{Scope: ScopeBucket, Key: "logs", Limit: Limit{Rate: 2000}},
		{Scope: ScopeSubBucket, Key: "photos/a", Limit: Limit{Rate: 4000}},
	}
	c, err := Compile(st, 1)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		scope    Scope
		interval time.Duration
		burst    int
	}{
		// The default, never an entry - a stricter one or a ban.
		{ScopeUser, 100 * time.Millisecond, 10},
		{ScopeAccessKey, 0, 0},
		{ScopeAddress, time.Second, 5},
		// No default: no overflow limit, whatever the entries say - a
		// bucket an entry limits keeps its own limiter.
		{ScopeBucket, 0, 0},
		{ScopeSubBucket, 0, 0},
		{ScopeNode, 0, 0},
	}
	for _, tt := range tests {
		got := c.OverflowLimit(tt.scope)
		if got.Interval != tt.interval || (tt.interval > 0 && got.Burst != tt.burst) {
			t.Errorf("OverflowLimit(%s) = %+v, want interval %v burst %d", tt.scope, got, tt.interval, tt.burst)
		}
	}
}
