package main

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// TestRaftTimingSettings: the three Raft timers of ADR-0060 have raftmeta's
// defaults, are read from their variables and flags, and are refused at
// start out of their bounds with every variable the broken rule involves
// named.
func TestRaftTimingSettings(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	const (
		heartbeat = envRaftHeartbeat
		election  = envRaftElection
		lease     = envRaftLease
	)
	tests := []struct {
		name string
		args []string
		env  map[string]string
		// want is heartbeat, election and lease when accepted.
		want    [3]time.Duration
		sources [3]cluster.SettingSource
		// refused names what the error must say, all of it.
		refused []string
	}{
		{
			name: "defaults", want: [3]time.Duration{time.Second, time.Second, 500 * ms},
			sources: [3]cluster.SettingSource{cluster.SourceDefault, cluster.SourceDefault, cluster.SourceDefault},
		},
		{
			name: "empty variables keep the defaults", env: map[string]string{heartbeat: "", election: "", lease: ""},
			want:    [3]time.Duration{time.Second, time.Second, 500 * ms},
			sources: [3]cluster.SettingSource{cluster.SourceDefault, cluster.SourceDefault, cluster.SourceDefault},
		},
		{
			name: "the environment: the guidance for loaded hosts", env: map[string]string{heartbeat: "2s", election: "2s", lease: "1s"},
			want:    [3]time.Duration{2 * time.Second, 2 * time.Second, time.Second},
			sources: [3]cluster.SettingSource{cluster.SourceEnvironment, cluster.SourceEnvironment, cluster.SourceEnvironment},
		},
		{
			name:    "a flag over the environment",
			args:    []string{"--raft-heartbeat-timeout", "1500ms", "--raft-election-timeout=1700ms"},
			env:     map[string]string{heartbeat: "2s", election: "2s", lease: "1s"},
			want:    [3]time.Duration{1500 * ms, 1700 * ms, time.Second},
			sources: [3]cluster.SettingSource{cluster.SourceFlag, cluster.SourceFlag, cluster.SourceEnvironment},
		},
		{
			name: "every bound at its edge, low", env: map[string]string{heartbeat: "100ms", election: "100ms", lease: "50ms"},
			want:    [3]time.Duration{100 * ms, 100 * ms, 50 * ms},
			sources: [3]cluster.SettingSource{cluster.SourceEnvironment, cluster.SourceEnvironment, cluster.SourceEnvironment},
		},
		{
			name: "every bound at its edge, high", env: map[string]string{heartbeat: "2s", election: "2s", lease: "2s"},
			want:    [3]time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second},
			sources: [3]cluster.SettingSource{cluster.SourceEnvironment, cluster.SourceEnvironment, cluster.SourceEnvironment},
		},
		{
			name: "the lease at half the heartbeat", env: map[string]string{heartbeat: "2s", election: "2s", lease: "1s"},
			want:    [3]time.Duration{2 * time.Second, 2 * time.Second, time.Second},
			sources: [3]cluster.SettingSource{cluster.SourceEnvironment, cluster.SourceEnvironment, cluster.SourceEnvironment},
		},
		{name: "heartbeat below its floor", env: map[string]string{heartbeat: "99ms", election: "1s", lease: "60ms"}, refused: []string{heartbeat, "100ms", "2s"}},
		{name: "heartbeat above its cap", env: map[string]string{heartbeat: "2001ms", election: "2s", lease: "1s"}, refused: []string{heartbeat, "100ms", "2s"}},
		{name: "the former cap of 3s", env: map[string]string{heartbeat: "3s", election: "3s", lease: "1500ms"}, refused: []string{heartbeat, "2s"}},
		{name: "heartbeat zero", env: map[string]string{heartbeat: "0s"}, refused: []string{heartbeat}},
		{name: "election above its cap", env: map[string]string{heartbeat: "2s", election: "2001ms", lease: "1s"}, refused: []string{election, "2s"}},
		{name: "election below the heartbeat", env: map[string]string{heartbeat: "1s", election: "999ms"}, refused: []string{election, heartbeat}},
		{name: "heartbeat alone above 1 s", env: map[string]string{heartbeat: "2s"}, refused: []string{election, heartbeat}},
		{
			name: "heartbeat and election raised, the lease left at its default", env: map[string]string{heartbeat: "2s", election: "2s"},
			refused: []string{lease, heartbeat, "1s"},
		},
		{name: "lease longer than the heartbeat", env: map[string]string{lease: "1001ms"}, refused: []string{lease, heartbeat}},
		{
			name: "lease longer than a raised heartbeat", env: map[string]string{heartbeat: "1500ms", election: "1500ms", lease: "1600ms"},
			refused: []string{lease, heartbeat},
		},
		{name: "lease below half the heartbeat", env: map[string]string{lease: "499ms"}, refused: []string{lease, heartbeat, "500ms"}},
		{
			name: "lease below 50 ms with a short heartbeat", env: map[string]string{heartbeat: "100ms", election: "100ms", lease: "49ms"},
			refused: []string{lease, heartbeat, "50ms"},
		},
		{name: "a malformed duration", env: map[string]string{lease: "half a second"}, refused: []string{lease, "duration"}},
		{name: "a malformed flag", args: []string{"--raft-election-timeout", "soon"}, refused: []string{"invalid command line"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{envKMSPhrase: "unit test passphrase"}
			for k, v := range tt.env {
				env[k] = v
			}
			args := append([]string{"--dev-plaintext", "--data", t.TempDir(), "--kms", "local"}, tt.args...)
			cfg, sources, err := parseServerSettings(args, envMap(env), io.Discard)
			if tt.refused != nil {
				if err == nil {
					t.Fatalf("accepted %v %v; want it refused", tt.env, tt.args)
				}
				for _, part := range tt.refused {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("error %q does not say %q", err, part)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := [3]time.Duration{cfg.RaftHeartbeatTimeout, cfg.RaftElectionTimeout, cfg.RaftLeaderLeaseTimeout}
			if got != tt.want {
				t.Errorf("timing = %v, want %v", got, tt.want)
			}
			gotSources := [3]cluster.SettingSource{
				sources["raft-heartbeat-timeout"], sources["raft-election-timeout"], sources["raft-leader-lease-timeout"],
			}
			if gotSources != tt.sources {
				t.Errorf("sources = %v, want %v", gotSources, tt.sources)
			}
		})
	}
}

// TestRaftTimingDefaultsAreRaftmetas: the defaults the settings print are
// raftmeta's, which a test of its own pins to hashicorp/raft's.
func TestRaftTimingDefaultsAreRaftmetas(t *testing.T) {
	t.Parallel()
	defaults := raftmeta.DefaultTiming()
	want := map[string]string{
		"raft-heartbeat-timeout": durationText(defaults.Heartbeat), "raft-election-timeout": durationText(defaults.Election),
		"raft-leader-lease-timeout": durationText(defaults.LeaderLease),
	}
	found := 0
	for _, spec := range serverSettings() {
		if text, ok := want[spec.Name]; ok {
			found++
			if spec.Default != text || spec.Group != groupCluster || spec.Scope != cluster.ScopeCluster || spec.Kind != cluster.SettingPlain || !spec.Flag {
				t.Errorf("%s: default %q, group %q, scope %q, kind %q, flag %v; want %q, cluster, cluster, plain, a flag",
					spec.Name, spec.Default, spec.Group, spec.Scope, spec.Kind, spec.Flag, text)
			}
		}
	}
	if found != len(want) {
		t.Errorf("%d of the %d Raft timing settings declared", found, len(want))
	}
}

// TestRaftTimingReachesTheStore: what the metadata store is opened with is
// the settings, each field of the tests' raftTiming that is not zero over its
// setting, and zero where both are - which raftmeta fills with its default.
func TestRaftTimingReachesTheStore(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	tests := []struct {
		name     string
		settings [3]time.Duration
		override raftmeta.Timing
		want     raftmeta.Timing
	}{
		{name: "nothing: raftmeta's defaults", want: raftmeta.Timing{}},
		{
			name: "the settings", settings: [3]time.Duration{1500 * ms, 2 * time.Second, time.Second},
			want: raftmeta.Timing{Heartbeat: 1500 * ms, Election: 2 * time.Second, LeaderLease: time.Second},
		},
		{
			name: "the tests' timing over the settings", settings: [3]time.Duration{time.Second, time.Second, 500 * ms},
			override: raftmeta.Timing{Heartbeat: 50 * ms, Election: 50 * ms, LeaderLease: 50 * ms, Commit: 5 * ms, LeaderWait: 20 * time.Second},
			want:     raftmeta.Timing{Heartbeat: 50 * ms, Election: 50 * ms, LeaderLease: 50 * ms, Commit: 5 * ms, LeaderWait: 20 * time.Second},
		},
		{
			name: "field by field", settings: [3]time.Duration{2 * time.Second, 2 * time.Second, time.Second},
			override: raftmeta.Timing{LeaderLease: 1500 * ms, TrailingLogs: 8},
			want:     raftmeta.Timing{Heartbeat: 2 * time.Second, Election: 2 * time.Second, LeaderLease: 1500 * ms, TrailingLogs: 8},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := serverConfig{
				RaftHeartbeatTimeout: tt.settings[0], RaftElectionTimeout: tt.settings[1], RaftLeaderLeaseTimeout: tt.settings[2],
				raftTiming: tt.override,
			}
			if got := cfg.metaTiming(); got != tt.want {
				t.Errorf("metaTiming() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestRaftTimingReachesTheDeployments: compose passes the three Raft timers
// through to every node as ${VAR:-} - empty when unset, which keeps the
// default - its example lists them, and the chart's README shows how
// extraEnv sets them (ADR-0060 item 10).
func TestRaftTimingReachesTheDeployments(t *testing.T) {
	t.Parallel()
	compose := readRepository(t, "deploy/compose/compose.yaml")
	anchor := strings.Index(compose, "x-environment: &environment")
	end := strings.Index(compose, "\nservices:")
	if anchor < 0 || end < anchor {
		t.Fatal("compose.yaml has no x-environment block before its services")
	}
	block := compose[anchor:end]
	example := readRepository(t, "deploy/compose/.env.example")
	chart := readRepository(t, "deploy/helm/cactusfs/README.md")
	for _, name := range []string{envRaftHeartbeat, envRaftElection, envRaftLease} {
		if want := "  " + name + ": ${" + name + ":-}\n"; !strings.Contains(block, want) {
			t.Errorf("compose.yaml's x-environment does not pass %s as %q", name, strings.TrimSpace(want))
		}
		if !strings.Contains(example, "#"+name+"=") {
			t.Errorf("deploy/compose/.env.example does not list %s", name)
		}
		if !strings.Contains(chart, "{name: "+name+", value: ") {
			t.Errorf("the chart's README does not show %s in extraEnv", name)
		}
	}
}
