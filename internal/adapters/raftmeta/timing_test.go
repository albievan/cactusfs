package raftmeta

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/albievan/cactusfs/internal/domain"
)

// TestDefaultTimingIsRaftsDefault pins the defaults of ADR-0060: they are the
// literals 1 s, 1 s and 500 ms, and hashicorp/raft's own defaults are still
// those (and a commit timeout of 50 ms alone). A Raft upgrade that moves its
// defaults fails here instead of changing what an unconfigured node does.
func TestDefaultTimingIsRaftsDefault(t *testing.T) {
	t.Parallel()
	want := Timing{Heartbeat: time.Second, Election: time.Second, LeaderLease: 500 * time.Millisecond}
	if got := DefaultTiming(); got != want {
		t.Errorf("DefaultTiming() = %+v, want %+v", got, want)
	}
	conf := raft.DefaultConfig()
	if conf.HeartbeatTimeout != want.Heartbeat || conf.ElectionTimeout != want.Election ||
		conf.LeaderLeaseTimeout != want.LeaderLease || conf.CommitTimeout != standaloneCommitTimeout {
		t.Errorf("raft.DefaultConfig() timing = heartbeat %s, election %s, lease %s, commit %s; want %s, %s, %s, %s - "+
			"hashicorp/raft moved its defaults: revisit ADR-0060",
			conf.HeartbeatTimeout, conf.ElectionTimeout, conf.LeaderLeaseTimeout, conf.CommitTimeout,
			want.Heartbeat, want.Election, want.LeaderLease, standaloneCommitTimeout)
	}
}

// TestTimingReachesRaftConfig: each field of a Timing overrides only itself,
// and what it leaves at zero keeps its default - the commit timeout by mode.
func TestTimingReachesRaftConfig(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	trailing := raft.DefaultConfig().TrailingLogs
	tests := []struct {
		name      string
		timing    Timing
		clustered bool
		// heartbeat, election, lease, commit
		want     [4]time.Duration
		trailing uint64
	}{
		{name: "zero alone", want: [4]time.Duration{time.Second, time.Second, 500 * ms, 50 * ms}, trailing: trailing},
		{name: "zero in a cluster", clustered: true, want: [4]time.Duration{time.Second, time.Second, 500 * ms, 10 * ms}, trailing: trailing},
		{
			name: "lease only", timing: Timing{LeaderLease: 800 * ms}, clustered: true,
			want: [4]time.Duration{time.Second, time.Second, 800 * ms, 10 * ms}, trailing: trailing,
		},
		{
			name: "heartbeat and lease", timing: Timing{Heartbeat: 800 * ms, LeaderLease: 600 * ms},
			want: [4]time.Duration{800 * ms, time.Second, 600 * ms, 50 * ms}, trailing: trailing,
		},
		{
			name: "heartbeat, election and lease raised together", timing: Timing{Heartbeat: 2 * time.Second, Election: 2 * time.Second, LeaderLease: time.Second},
			clustered: true, want: [4]time.Duration{2 * time.Second, 2 * time.Second, time.Second, 10 * ms}, trailing: trailing,
		},
		{
			name: "all four", timing: Timing{Heartbeat: 1500 * ms, Election: 2 * time.Second, LeaderLease: time.Second, Commit: 20 * ms},
			clustered: true, want: [4]time.Duration{1500 * ms, 2 * time.Second, time.Second, 20 * ms}, trailing: trailing,
		},
		{
			name: "trailing logs", timing: Timing{TrailingLogs: 8}, clustered: true,
			want: [4]time.Duration{time.Second, time.Second, 500 * ms, 10 * ms}, trailing: 8,
		},
		{
			name: "the tests' fast timing", timing: Timing{Heartbeat: 50 * ms, Election: 50 * ms, LeaderLease: 50 * ms, Commit: 5 * ms},
			want: [4]time.Duration{50 * ms, 50 * ms, 50 * ms, 5 * ms}, trailing: trailing,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Timing: tc.timing}
			if tc.clustered {
				cfg.Cluster = &Cluster{}
			}
			conf, err := raftConfig("n1", cfg, nil)
			if err != nil {
				t.Fatalf("raftConfig(%+v): %v", tc.timing, err)
			}
			got := [4]time.Duration{conf.HeartbeatTimeout, conf.ElectionTimeout, conf.LeaderLeaseTimeout, conf.CommitTimeout}
			if got != tc.want {
				t.Errorf("raftConfig(%+v) timing = %v, want %v", tc.timing, got, tc.want)
			}
			if conf.TrailingLogs != tc.trailing {
				t.Errorf("TrailingLogs = %d, want %d", conf.TrailingLogs, tc.trailing)
			}
			if conf.LocalID != "n1" || !conf.NoSnapshotRestoreOnStart {
				t.Errorf("LocalID %q, NoSnapshotRestoreOnStart %v; want n1, true", conf.LocalID, conf.NoSnapshotRestoreOnStart)
			}
			if err := raft.ValidateConfig(conf); err != nil {
				t.Errorf("raft.ValidateConfig: %v", err)
			}
		})
	}
}

// TestAnInvalidTimingIsRefusedAtOpen: a Timing that breaks the rules of
// ADR-0060 item 3, once merged with the defaults, is refused by Open with a
// wrapped error before anything is opened or made - and the listener it was
// handed is closed.
func TestAnInvalidTimingIsRefusedAtOpen(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	tests := []struct {
		name   string
		timing Timing
	}{
		{name: "lease longer than heartbeat", timing: Timing{Heartbeat: time.Second, Election: time.Second, LeaderLease: 1500 * ms}},
		{name: "lease alone longer than the default heartbeat", timing: Timing{LeaderLease: 1500 * ms}},
		{name: "lease below half the heartbeat", timing: Timing{LeaderLease: 400 * ms}},
		{name: "election shorter than heartbeat", timing: Timing{Heartbeat: time.Second, Election: 900 * ms, LeaderLease: 500 * ms}},
		{name: "heartbeat and election raised, the default lease below half", timing: Timing{Heartbeat: 2 * time.Second, Election: 2 * time.Second}},
		{name: "heartbeat alone above the default election", timing: Timing{Heartbeat: 2 * time.Second, LeaderLease: time.Second}},
		{name: "heartbeat above the cap", timing: Timing{Heartbeat: 2*time.Second + ms, Election: 3 * time.Second, LeaderLease: 2 * time.Second}},
		{name: "election above the cap", timing: Timing{Election: 2*time.Second + ms}},
		{name: "all three above the cap", timing: Timing{Heartbeat: 3 * time.Second, Election: 3 * time.Second, LeaderLease: 3 * time.Second}},
		{name: "negative", timing: Timing{Commit: -ms}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = inner.Close() }()
			listener := &countingListener{Listener: inner}
			dir := filepath.Join(t.TempDir(), "meta")
			_, err = Open(t.Context(), Config{
				Dir: dir, Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader, Timing: tc.timing,
				Cluster: &Cluster{Listener: listener, Advertise: inner.Addr().String()},
			})
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Open(%+v) = %v, want ErrInvalidArgument", tc.timing, err)
			}
			if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("Open made %s (%v); nothing should be made", dir, statErr)
			}
			if n := listener.count(); n == 0 {
				t.Error("the listener Open was handed was not closed")
			}
		})
	}
}

// countingListener counts how often it was closed.
type countingListener struct {
	net.Listener
	mu     sync.Mutex
	closed int
}

func (l *countingListener) Close() error {
	l.mu.Lock()
	l.closed++
	l.mu.Unlock()
	return l.Listener.Close()
}

func (l *countingListener) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// recordingHandler keeps the records logged through it.
type recordingHandler struct {
	mu      *sync.Mutex
	records *[]slog.Record
}

func (h recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, r.Clone())
	return nil
}

func (h recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordingHandler) WithGroup(string) slog.Handler      { return h }

// TestTheEffectiveTimingIsLoggedAtStart: Open logs the timing Raft was
// started with, read from its configuration, once.
func TestTheEffectiveTimingIsLoggedAtStart(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		records []slog.Record
	)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	timing := Timing{Heartbeat: 100 * time.Millisecond, Election: 150 * time.Millisecond, LeaderLease: 60 * time.Millisecond}
	store, err := Open(ctx, Config{
		Dir: t.TempDir(), Logger: slog.New(recordingHandler{mu: &mu, records: &records}), Entropy: rand.Reader, Timing: timing,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	mu.Lock()
	defer mu.Unlock()
	var found []map[string]time.Duration
	for _, r := range records {
		if r.Message != "raft timing" {
			continue
		}
		attrs := map[string]time.Duration{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.Duration()
			return true
		})
		if r.Level != slog.LevelInfo {
			t.Errorf("level %v, want info", r.Level)
		}
		found = append(found, attrs)
	}
	if len(found) != 1 {
		t.Fatalf("%d records of the raft timing, want 1", len(found))
	}
	want := map[string]time.Duration{
		"heartbeat_timeout": 100 * time.Millisecond, "election_timeout": 150 * time.Millisecond,
		"leader_lease_timeout": 60 * time.Millisecond, "commit_timeout": standaloneCommitTimeout,
	}
	for key, value := range want {
		if found[0][key] != value {
			t.Errorf("%s = %s, want %s", key, found[0][key], value)
		}
	}
}
