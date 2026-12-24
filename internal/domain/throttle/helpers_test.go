package throttle

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"time"
)

// t0 is the time the tests begin at.
var t0 = time.Unix(1_800_000_000, 0)

// sampler is SplitMix64: numbers that are the same on every run, for a
// sample of tests (gosec G404 refuses math/rand). It is no source of
// secrets.
type sampler struct{ state uint64 }

// Uint64 returns the next number.
func (s *sampler) Uint64() uint64 {
	s.state += 0x9E3779B97F4A7C15
	z := s.state
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	return z ^ z>>31
}

// IntN returns a number in [0, n), for n of at most 65536.
func (s *sampler) IntN(n int) int {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], s.Uint64())
	return int(binary.BigEndian.Uint16(b[:2])) % n
}

// Bool returns a coin toss.
func (s *sampler) Bool() bool { return s.Uint64()&1 == 1 }

// pick returns one of values.
func pick[T any](s *sampler, values ...T) T { return values[s.IntN(len(values))] }

// The few names random settings and facts draw from, so that facts often
// meet entries.
var (
	sampleUsers    = []string{"alice", "bob", "carol", RootKey, AnonymousKey}
	sampleKeys     = []string{"AKIAAAAAAAAAAAAAAAAA", "AKIABBBBBBBBBBBBBBBB", "AKIACCCCCCCCCCCCCCCC"}
	sampleBuckets  = []string{"photos", "logs", "media.example"}
	samplePaths    = []string{"a", "a/b", "a/b/c", "x", "x/y", "a/z"}
	samplePrefixes = []string{"10.0.0.0/8", "10.1.0.0/16", "10.1.2.0/24", "10.1.2.3/32", "0.0.0.0/0", "2001:db8::/32", "2001:db8:1::/48", "2001:db8:1:2::/64", "::/0"}
	sampleAddrs    = []string{"10.1.2.3", "10.1.2.4", "10.2.0.1", "192.0.2.1", "2001:db8:1:2::5", "2001:db8:1:3::5", "2001:db9::1", "::ffff:10.1.2.3"}
)

// randomLimit draws a limit within the bounds.
func randomLimit(s *sampler) Limit {
	return Limit{
		Rate:       pick[Rate](s, 0, 0, 1, 500, 1000, 2500, 100_000, MaxRate),
		Burst:      pick(s, 0, 1, 2, 10, MaxBurst),
		Queue:      pick(s, QueueMode(""), QueueInherit, QueueOn, QueueOff),
		MaxWaitMS:  pick(s, 0, MinMaxWaitMS, 2000, MaxMaxWaitMS),
		QueueDepth: pick(s, 0, 1, 5, MaxQueueDepth),
	}
}

// randomSettings draws valid settings with entries on the sample names.
func randomSettings(s *sampler) Settings {
	st := DefaultSettings()
	st.Enabled = s.Bool()
	st.Mode = pick(s, ModeDivided, ModePerNode)
	st.Queue.Enabled = s.Bool()
	st.Queue.MaxWaitMS = pick(s, MinMaxWaitMS, DefaultMaxWaitMS, MaxMaxWaitMS)
	st.Queue.Depth = pick(s, 1, DefaultQueueDepth, MaxQueueDepth)
	st.Defaults = Defaults{User: randomLimit(s), AccessKey: randomLimit(s), Address: randomLimit(s), Bucket: randomLimit(s)}
	seen := map[entryID]bool{}
	for range s.IntN(20) {
		var e Entry
		switch s.IntN(5) {
		case 0:
			e = Entry{Scope: ScopeUser, Key: pick(s, sampleUsers...)}
		case 1:
			e = Entry{Scope: ScopeAccessKey, Key: pick(s, sampleKeys...)}
		case 2:
			e = Entry{Scope: ScopeAddress, Key: pick(s, samplePrefixes...)}
		case 3:
			e = Entry{Scope: ScopeBucket, Key: pick(s, sampleBuckets...)}
		default:
			e = Entry{Scope: ScopeSubBucket, Key: pick(s, sampleBuckets...) + "/" + pick(s, samplePaths...)}
		}
		if seen[entryID{e.Scope, e.Key}] {
			continue
		}
		seen[entryID{e.Scope, e.Key}] = true
		e.Limit = randomLimit(s)
		st.Entries = append(st.Entries, e)
	}
	return st
}

// randomFacts draws facts on the sample names.
func randomFacts(s *sampler) Facts {
	f := Facts{}
	if s.Bool() {
		f.User = pick(s, append(sampleUsers, "dave")...)
	}
	if s.Bool() {
		f.AccessKey = pick(s, append(sampleKeys, "AKIADDDDDDDDDDDDDDDD")...)
	}
	if s.Bool() {
		f.Address = netip.MustParseAddr(pick(s, sampleAddrs...))
	}
	if s.Bool() {
		f.Bucket = pick(s, append(sampleBuckets, "other")...)
	}
	key := pick(s, "", "k", "a/k", "a/b/k", "a/b/c/k", "a/b/c", "a/B/c/k", "x/y/", "a//b/k", "a/z/"+strconv.Itoa(s.IntN(10)))
	if s.Bool() {
		f.Key = key
	} else {
		f.ListPrefix = key
	}
	return f
}
