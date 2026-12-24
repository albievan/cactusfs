package throttle

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

func TestScopeNames(t *testing.T) {
	tests := []struct {
		scope Scope
		name  string
	}{
		{ScopeUser, "user"},
		{ScopeAccessKey, "access_key"},
		{ScopeAddress, "address"},
		{ScopeBucket, "bucket"},
		{ScopeSubBucket, "sub_bucket"},
		{ScopeNode, "node"},
		{Scope(0), "scope(0)"},
		{Scope(99), "scope(99)"},
	}
	for _, tt := range tests {
		if got := tt.scope.String(); got != tt.name {
			t.Errorf("Scope(%d).String() = %q, want %q", tt.scope, got, tt.name)
		}
		parsed, err := ParseScope(tt.name)
		configurable := tt.scope >= ScopeUser && tt.scope <= ScopeSubBucket
		if configurable && (err != nil || parsed != tt.scope) {
			t.Errorf("ParseScope(%q) = %v, %v; want %v", tt.name, parsed, err, tt.scope)
		}
		if !configurable && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("ParseScope(%q) error = %v, want ErrInvalidArgument", tt.name, err)
		}
		text, err := tt.scope.MarshalText()
		if configurable != (err == nil) {
			t.Errorf("Scope(%d).MarshalText() error = %v", tt.scope, err)
		}
		if configurable {
			var back Scope
			if err := back.UnmarshalText(text); err != nil || back != tt.scope {
				t.Errorf("UnmarshalText(%q) = %v, %v", text, back, err)
			}
		}
	}
	var s Scope
	if err := s.UnmarshalText([]byte("node")); err == nil {
		t.Error("UnmarshalText(node) = nil, want an error: node is not configurable")
	}
}

func TestRateString(t *testing.T) {
	tests := []struct {
		rate Rate
		want string
	}{
		{0, "0"},
		{1, "0.001"},
		{10, "0.01"},
		{500, "0.5"},
		{1000, "1"},
		{12_345, "12.345"},
		{12_340, "12.34"},
		{MaxRate, "100000"},
		{-500, "-0.5"},
		{-1500, "-1.5"},
	}
	for _, tt := range tests {
		if got := tt.rate.String(); got != tt.want {
			t.Errorf("Rate(%d).String() = %q, want %q", tt.rate, got, tt.want)
		}
	}
}

func TestDefaultSettingsAreValidAndUnlimited(t *testing.T) {
	s := DefaultSettings()
	if err := s.Validate(); err != nil {
		t.Fatalf("DefaultSettings().Validate() = %v", err)
	}
	if s.Enabled || s.Queue.Enabled || s.Mode != ModeDivided {
		t.Errorf("DefaultSettings() = %+v, want disabled, queues off, divided", s)
	}
	c, err := Compile(s, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Resolve(Facts{User: "alice", AccessKey: "AKIAAAAAAAAAAAAAAAAA", Bucket: "photos", Key: "a/b"}); got != nil {
		t.Errorf("Resolve on the defaults = %v, want nil (every default unlimited)", got)
	}
}

func TestValidate(t *testing.T) {
	valid := func(change func(*Settings)) Settings {
		s := DefaultSettings()
		change(&s)
		return s
	}
	entry := func(scope Scope, key string) func(*Settings) {
		return func(s *Settings) { s.Entries = []Entry{{Scope: scope, Key: key, Limit: Limit{Rate: 1000}}} }
	}
	longPath := strings.Repeat(strings.Repeat("a", 63)+"/", bucket.MaxSubBucketDepth-1) + strings.Repeat("a", 63)
	tests := []struct {
		name   string
		s      Settings
		wantOK bool
	}{
		{"defaults", DefaultSettings(), true},
		{"per node", valid(func(s *Settings) { s.Mode = ModePerNode }), true},
		{"no mode", valid(func(s *Settings) { s.Mode = "" }), false},
		{"unknown mode", valid(func(s *Settings) { s.Mode = "exact" }), false},
		{"max wait low", valid(func(s *Settings) { s.Queue.MaxWaitMS = MinMaxWaitMS - 1 }), false},
		{"max wait high", valid(func(s *Settings) { s.Queue.MaxWaitMS = MaxMaxWaitMS + 1 }), false},
		{"max wait bounds", valid(func(s *Settings) { s.Queue.MaxWaitMS = MaxMaxWaitMS }), true},
		{"depth 0", valid(func(s *Settings) { s.Queue.Depth = 0 }), false},
		{"depth high", valid(func(s *Settings) { s.Queue.Depth = MaxQueueDepth + 1 }), false},
		{"node capacity low", valid(func(s *Settings) { s.Queue.NodeCapacity = MinNodeCapacity - 1 }), false},
		{"node capacity high", valid(func(s *Settings) { s.Queue.NodeCapacity = MaxNodeCapacity + 1 }), false},
		{"node capacity bounds", valid(func(s *Settings) { s.Queue.NodeCapacity = MaxNodeCapacity }), true},
		{"rate max", valid(func(s *Settings) { s.Defaults.User.Rate = MaxRate }), true},
		{"rate least", valid(func(s *Settings) { s.Defaults.Bucket.Rate = 1 }), true},
		{"rate above", valid(func(s *Settings) { s.Defaults.User.Rate = MaxRate + 1 }), false},
		{"rate negative", valid(func(s *Settings) { s.Defaults.AccessKey.Rate = -1 }), false},
		{"burst max", valid(func(s *Settings) { s.Defaults.Address.Burst = MaxBurst }), true},
		{"burst above", valid(func(s *Settings) { s.Defaults.Address.Burst = MaxBurst + 1 }), false},
		{"burst negative", valid(func(s *Settings) { s.Defaults.Address.Burst = -1 }), false},
		{"queue mode", valid(func(s *Settings) { s.Defaults.User.Queue = "sometimes" }), false},
		{"queue modes", valid(func(s *Settings) {
			s.Defaults.User.Queue, s.Defaults.Bucket.Queue, s.Defaults.Address.Queue = QueueOn, QueueOff, QueueInherit
		}), true},
		{"limit max wait", valid(func(s *Settings) { s.Defaults.User.MaxWaitMS = 50 }), false},
		{"limit max wait high", valid(func(s *Settings) { s.Defaults.User.MaxWaitMS = MaxMaxWaitMS + 1 }), false},
		{"limit depth", valid(func(s *Settings) { s.Defaults.User.QueueDepth = MaxQueueDepth + 1 }), false},
		{"limit depth negative", valid(func(s *Settings) { s.Defaults.User.QueueDepth = -1 }), false},
		{"user", valid(entry(ScopeUser, "alice@example.com")), true},
		{"root", valid(entry(ScopeUser, RootKey)), true},
		{"anonymous", valid(entry(ScopeUser, AnonymousKey)), true},
		{"other reserved", valid(entry(ScopeUser, "*admin")), false},
		{"user empty", valid(entry(ScopeUser, "")), false},
		{"access key", valid(entry(ScopeAccessKey, "AKIAAAAAAAAAAAAAAAAA")), true},
		{"access key short", valid(entry(ScopeAccessKey, "AK")), false},
		{"ipv4 prefix", valid(entry(ScopeAddress, "10.0.0.0/8")), true},
		{"ipv4 host", valid(entry(ScopeAddress, "10.1.2.3/32")), true},
		{"ipv4 everything", valid(entry(ScopeAddress, "0.0.0.0/0")), true},
		{"ipv4 not masked", valid(entry(ScopeAddress, "10.1.0.0/8")), false},
		{"bare address", valid(entry(ScopeAddress, "10.1.2.3")), false},
		{"ipv6 prefix", valid(entry(ScopeAddress, "2001:db8::/32")), true},
		{"ipv6 /64", valid(entry(ScopeAddress, "2001:db8:1:2::/64")), true},
		{"ipv6 longer than /64", valid(entry(ScopeAddress, "2001:db8::1/128")), false},
		{"ipv6 not canonical", valid(entry(ScopeAddress, "2001:DB8::/32")), false},
		{"ipv6 written long", valid(entry(ScopeAddress, "2001:0db8::/32")), false},
		{"ipv4 in ipv6", valid(entry(ScopeAddress, "::ffff:10.0.0.0/104")), false},
		{"zone", valid(entry(ScopeAddress, "fe80::%eth0/64")), false},
		{"bucket", valid(entry(ScopeBucket, "photos")), true},
		{"bucket upper", valid(entry(ScopeBucket, "Photos")), false},
		{"sub-bucket", valid(entry(ScopeSubBucket, "photos/a/b")), true},
		{"sub-bucket deepest", valid(entry(ScopeSubBucket, "photos/"+longPath)), true},
		{"sub-bucket too long", valid(entry(ScopeSubBucket, "photos/"+longPath+"/a")), false},
		{"sub-bucket no path", valid(entry(ScopeSubBucket, "photos")), false},
		{"sub-bucket empty path", valid(entry(ScopeSubBucket, "photos/")), false},
		{"sub-bucket trailing slash", valid(entry(ScopeSubBucket, "photos/a/")), false},
		{"sub-bucket bad bucket", valid(entry(ScopeSubBucket, "PH/a")), false},
		{"sub-bucket bad segment", valid(entry(ScopeSubBucket, "photos/A")), false},
		{"no scope", valid(entry(0, "x")), false},
		{"node scope", valid(entry(ScopeNode, "x")), false},
		{"entry limit", valid(func(s *Settings) {
			s.Entries = []Entry{{Scope: ScopeUser, Key: "alice", Limit: Limit{Rate: -5}}}
		}), false},
		{"exempting entry", valid(func(s *Settings) {
			s.Defaults.User.Rate = 1000
			s.Entries = []Entry{{Scope: ScopeUser, Key: "alice"}}
		}), true},
		{"duplicate", valid(func(s *Settings) {
			s.Entries = []Entry{{Scope: ScopeUser, Key: "alice"}, {Scope: ScopeUser, Key: "alice", Limit: Limit{Rate: 5}}}
		}), false},
		{"same key, two scopes", valid(func(s *Settings) {
			s.Entries = []Entry{{Scope: ScopeUser, Key: "photos"}, {Scope: ScopeBucket, Key: "photos"}}
		}), true},
		{"most entries", valid(func(s *Settings) { s.Entries = users(MaxEntries) }), true},
		{"too many entries", valid(func(s *Settings) { s.Entries = users(MaxEntries + 1) }), false},
		{"too large", valid(func(s *Settings) {
			for i := range 600 {
				s.Entries = append(s.Entries, Entry{Scope: ScopeSubBucket, Key: "photos/" + longPath[:900] + "-" + itoa(i)})
			}
		}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.s.Validate()
			if tt.wantOK && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tt.wantOK {
				if !errors.Is(err, ErrInvalidSettings) || !errors.Is(err, domain.ErrInvalidArgument) {
					t.Fatalf("Validate() = %v, want ErrInvalidSettings and ErrInvalidArgument", err)
				}
				for _, e := range tt.s.Entries {
					if len(e.Key) > 3 && strings.Contains(err.Error(), e.Key) {
						t.Errorf("Validate() = %q repeats the key %q", err, e.Key)
					}
				}
			}
			_, cerr := Compile(tt.s, 1)
			if (cerr == nil) != tt.wantOK {
				t.Errorf("Compile() error = %v, want ok %v", cerr, tt.wantOK)
			}
		})
	}
}

func users(n int) []Entry {
	entries := make([]Entry, n)
	for i := range entries {
		entries[i] = Entry{Scope: ScopeUser, Key: "user-" + itoa(i), Limit: Limit{Rate: 1000}}
	}
	return entries
}

func itoa(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return digits[i : i+1]
	}
	return itoa(i/10) + digits[i%10:i%10+1]
}

// TestSubBucketKeysAreTheRuleOfSubBuckets ties the path of a sub-bucket
// entry to bucket.ValidateDeepSubBucketPath.
func TestSubBucketKeysAreTheRuleOfSubBuckets(t *testing.T) {
	paths := []string{
		"a", "a/b", "a-b/c-d", "0/1/2", "a/", "/a", "a//b", "A", "a b", "a.b", "a_b",
		strings.Repeat("a", 63), strings.Repeat("a", 64), "a/" + strings.Repeat("b", 64),
		strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth-1) + "a",
		strings.Repeat("a/", bucket.MaxUnlimitedSubBucketDepth) + "a",
	}
	for _, path := range paths {
		for _, name := range []string{"photos", "media.example"} {
			_, gotPath, err := ParseSubBucketKey(name + "/" + path)
			want := bucket.ValidateDeepSubBucketPath(path) == nil
			if (err == nil) != want {
				t.Errorf("ParseSubBucketKey(%q/%q) error = %v, want ok %v", name, path, err, want)
			}
			if err == nil && gotPath != path {
				t.Errorf("ParseSubBucketKey path = %q, want %q", gotPath, path)
			}
		}
	}
}

// TestSettingsJSON pins the document's encoding: field names of the API
// and of the replicated entry.
func TestSettingsJSON(t *testing.T) {
	s := DefaultSettings()
	s.Revision = 7
	s.Enabled = true
	s.Defaults.User = Limit{Rate: 500, Burst: 2, Queue: QueueOn, MaxWaitMS: 1000, QueueDepth: 3}
	s.Entries = []Entry{{Scope: ScopeSubBucket, Key: "photos/a", Limit: Limit{Rate: 1}}}
	encoded, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"revision":7,"enabled":true,"mode":"divided","defaults":{"user":{"rate_milli":500,"burst":2,"queue":"on","max_wait_ms":1000,"queue_depth":3},"access_key":{"rate_milli":0},"address":{"rate_milli":0},"bucket":{"rate_milli":0}},"queue":{"enabled":false,"max_wait_ms":5000,"depth":100,"node_capacity":1000},"entries":[{"scope":"sub_bucket","key":"photos/a","rate_milli":1}]}`
	if string(encoded) != want {
		t.Errorf("json =\n%s\nwant\n%s", encoded, want)
	}
	var back Settings
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, s) {
		t.Errorf("round trip = %+v, want %+v", back, s)
	}
	if err := json.Unmarshal([]byte(`{"entries":[{"scope":"node","key":"x"}]}`), &back); err == nil {
		t.Error("an entry of scope node was read")
	}
}

func TestRandomSettingsAreValid(t *testing.T) {
	s := &sampler{state: 1}
	for range 500 {
		st := randomSettings(s)
		if err := st.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v", st, err)
		}
	}
}

// FuzzValidate checks that whatever Validate accepts is within every
// bound, compiles, and survives a round trip through JSON.
func FuzzValidate(f *testing.F) {
	s := &sampler{state: 2}
	for range 10 {
		encoded, err := json.Marshal(randomSettings(s))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(encoded)
	}
	f.Add([]byte(`{"mode":"per_node","queue":{"max_wait_ms":100,"depth":1,"node_capacity":10},"entries":[{"scope":"address","key":"10.0.0.0/8","rate_milli":1}]}`))
	f.Add([]byte(`{"mode":"divided","queue":{"max_wait_ms":100,"depth":1,"node_capacity":10},"entries":[{"scope":"sub_bucket","key":"b/a/b"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var st Settings
		if json.Unmarshal(data, &st) != nil {
			return
		}
		err := st.Validate()
		if err != nil {
			if !errors.Is(err, ErrInvalidSettings) || !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate() = %v, want ErrInvalidSettings", err)
			}
			return
		}
		if st.Mode != ModeDivided && st.Mode != ModePerNode {
			t.Fatalf("mode %q accepted", st.Mode)
		}
		if len(st.Entries) > MaxEntries {
			t.Fatalf("%d entries accepted", len(st.Entries))
		}
		limits := []Limit{st.Defaults.User, st.Defaults.AccessKey, st.Defaults.Address, st.Defaults.Bucket}
		seen := map[entryID]bool{}
		for _, e := range st.Entries {
			limits = append(limits, e.Limit)
			if e.Scope < ScopeUser || e.Scope > ScopeSubBucket || seen[entryID{e.Scope, e.Key}] {
				t.Fatalf("entry %+v accepted", e)
			}
			seen[entryID{e.Scope, e.Key}] = true
			if e.Scope == ScopeSubBucket {
				name, path, _ := strings.Cut(e.Key, "/")
				if bucket.ValidateName(name) != nil || bucket.ValidateDeepSubBucketPath(path) != nil {
					t.Fatalf("sub-bucket %q accepted", e.Key)
				}
			}
		}
		for _, l := range limits {
			if l.Rate < 0 || l.Rate > MaxRate || l.Burst < 0 || l.Burst > MaxBurst ||
				l.QueueDepth < 0 || l.QueueDepth > MaxQueueDepth ||
				(l.MaxWaitMS != 0 && (l.MaxWaitMS < MinMaxWaitMS || l.MaxWaitMS > MaxMaxWaitMS)) {
				t.Fatalf("limit %+v accepted", l)
			}
		}
		encoded, err := json.Marshal(st)
		if err != nil || len(encoded) > MaxEncodedBytes {
			t.Fatalf("encoded %d bytes, %v", len(encoded), err)
		}
		var back Settings
		if err := json.Unmarshal(encoded, &back); err != nil {
			t.Fatal(err)
		}
		if err := back.Validate(); err != nil {
			t.Fatalf("round trip refused: %v", err)
		}
		c, err := Compile(st, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range c.Resolve(Facts{User: "alice", Bucket: "b", Key: "a/b/c/k"}) {
			if a.Limit.Interval <= 0 || a.Limit.Burst < 1 {
				t.Fatalf("applied %+v", a)
			}
		}
	})
}
