package app_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// throttleFixture is the settings service over a store in memory, with the
// user alice and her key AKIAALICE0000000, root's key ROOTACCESSKEY, the
// buckets "site" and "other" and the sub-bucket "site/2026".
type throttleFixture struct {
	*subBucketFixture
	store    *porttest.MemThrottleSettings
	settings *app.ThrottleSettingsService
	nodes    *nodeList
}

// nodeList is a ports.ClusterView of a list of nodes.
type nodeList struct {
	nodes []cluster.Node
	err   error
}

func (n *nodeList) Topology(context.Context) (cluster.Topology, error) {
	return cluster.Topology{}, domain.ErrNoTopology
}

func (n *nodeList) Nodes(context.Context) ([]cluster.Node, error) { return n.nodes, n.err }

// gateways returns n nodes that serve the APIs and one that stores only.
func gateways(n int) *nodeList {
	list := &nodeList{nodes: []cluster.Node{{ID: "storage", Roles: cluster.Roles{cluster.RoleStorage}}}}
	for i := range n {
		list.nodes = append(list.nodes, cluster.Node{ID: "node" + string(rune('1'+i)), Roles: cluster.AllRoles()})
	}
	return list
}

var _ ports.ClusterView = (*nodeList)(nil)

func newThrottleFixture(t *testing.T) *throttleFixture {
	t.Helper()
	ctx := t.Context()
	f := newSubBucketFixture(t)
	f.register(t, "site", map[string]string{"2026": ""})
	if err := f.trail.PutUser(ctx, iam.User{Name: "alice", CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := f.trail.CreateAPIKey(ctx, iam.APIKey{AccessKeyID: "AKIAALICE0000000", Owner: "alice", CreatedAt: testNow}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := f.meta.SetRootCredential(ctx, iam.RootCredential{AccessKeyID: "ROOTACCESSKEY", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	store := &porttest.MemThrottleSettings{}
	nodes := gateways(1)
	return &throttleFixture{
		subBucketFixture: f, store: store, nodes: nodes,
		settings: app.NewThrottleSettingsService(app.ThrottleSettingsConfig{
			Store: store, Authz: f.authz, Auditor: f.auditor, Cluster: nodes,
			Directory: app.ThrottleDirectory{Users: f.trail, Root: f.meta, Buckets: f.meta, SubBuckets: f.meta},
		}),
	}
}

// throttleAdmin, throttleAuditor and throttleBucketAdmin hold the built-in
// roles.
var (
	throttleAdmin       = iam.Principal{AccessKeyID: "C", User: "cat", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleClusterAdmin]}}
	throttleAuditor     = iam.Principal{AccessKeyID: "G", User: "gus", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	throttleBucketAdmin = iam.Principal{AccessKeyID: "B", User: "bea", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleBucketAdmin]}}
)

// entry is an entry of a scope and key at a rate in milli-requests.
func entry(scope throttle.Scope, key string, rate throttle.Rate) throttle.Entry {
	return throttle.Entry{Scope: scope, Key: key, Limit: throttle.Limit{Rate: rate}}
}

// TestThrottleSettingsPut (PLAN BR.7): the document is changed only by
// whoever holds admin:PutThrottleSettings, asked before it is looked at;
// it must validate, name the revision stored, and name in each new or
// changed entry something that is there; a change is audited with what
// changed, and a refusal changes nothing.
func TestThrottleSettingsPut(t *testing.T) {
	t.Parallel()
	doc := func(entries ...throttle.Entry) throttle.Settings {
		s := throttle.DefaultSettings()
		s.Enabled = true
		s.Entries = entries
		return s
	}
	tests := []struct {
		name      string
		principal iam.Principal
		put       throttle.Settings
		below     bool
		wantErr   error
		wantWords string
		wantRev   uint64
	}{
		{name: "every kind of key that is there", principal: throttleAdmin, wantRev: 1, put: doc(
			entry(throttle.ScopeUser, "alice", 1000), entry(throttle.ScopeUser, throttle.RootKey, 0), entry(throttle.ScopeUser, throttle.AnonymousKey, 500),
			entry(throttle.ScopeAccessKey, "AKIAALICE0000000", 1000), entry(throttle.ScopeAccessKey, "ROOTACCESSKEY", 1000),
			entry(throttle.ScopeAddress, "10.0.0.0/8", 1000), entry(throttle.ScopeBucket, "site", 1000), entry(throttle.ScopeSubBucket, "site/2026", 1000),
		)},
		{name: "no entries", principal: throttleAdmin, put: doc(), wantRev: 1},
		{name: "a user that is not there", principal: throttleAdmin, put: doc(entry(throttle.ScopeBucket, "site", 1000), entry(throttle.ScopeUser, "mallory", 1000)), wantErr: domain.ErrInvalidArgument, wantWords: "entry 1: its user is not there"},
		{name: "an access key that is not there", principal: throttleAdmin, put: doc(entry(throttle.ScopeAccessKey, "AKIANOBODY000000", 1000)), wantErr: domain.ErrInvalidArgument, wantWords: "entry 0: its access key is not there"},
		{name: "a bucket that is not there", principal: throttleAdmin, put: doc(entry(throttle.ScopeBucket, "gone", 1000)), wantErr: domain.ErrInvalidArgument, wantWords: "its bucket is not there"},
		{name: "a sub-bucket that is not there", principal: throttleAdmin, put: doc(entry(throttle.ScopeSubBucket, "site/2025", 1000)), wantErr: domain.ErrInvalidArgument, wantWords: "its sub-bucket is not there"},
		{name: "a sub-bucket of a bucket that is not there", principal: throttleAdmin, put: doc(entry(throttle.ScopeSubBucket, "gone/2026", 1000)), wantErr: domain.ErrInvalidArgument},
		{name: "a document that does not validate", principal: throttleAdmin, put: doc(entry(throttle.ScopeAddress, "10.0.0.1/8", 1000)), wantErr: throttle.ErrInvalidSettings},
		{name: "based on a revision not stored", principal: throttleAdmin, put: func() throttle.Settings { s := doc(); s.Revision = 3; return s }(), wantErr: domain.ErrConflict},
		{name: "the auditor may not change it", principal: throttleAuditor, put: doc(), wantErr: domain.ErrAccessDenied},
		{name: "nor a bucket admin, before the document is looked at", principal: throttleBucketAdmin, put: doc(entry(throttle.ScopeUser, "mallory", 1)), wantErr: domain.ErrAccessDenied},
		{name: "below metadata level 20", principal: throttleAdmin, put: doc(), below: true, wantErr: domain.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newThrottleFixture(t)
			f.store.Below = tt.below
			view, err := f.settings.Put(t.Context(), tt.principal, tt.put)
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil) != (err == nil) {
				t.Fatalf("Put = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				if !strings.Contains(err.Error(), tt.wantWords) {
					t.Errorf("Put = %v, want it to say %q", err, tt.wantWords)
				}
				if len(f.store.Audited()) != 0 {
					t.Errorf("a refusal was stored: %+v", f.store.Audited())
				}
				return
			}
			if view.Settings.Revision != tt.wantRev || len(view.Exists) != len(tt.put.Entries) {
				t.Errorf("Put = %+v", view)
			}
			for i, there := range view.Exists {
				if !there {
					t.Errorf("entry %d is said not to be there", i)
				}
			}
			records := f.store.Audited()
			if len(records) != 1 || records[0].Action != string(iam.ActionPutThrottleSettings) || records[0].Resource != "arn:cactusfs:admin:::throttling" || records[0].Actor != "user/cat" {
				t.Fatalf("the change was recorded as %+v", records)
			}
		})
	}
}

// TestThrottleSettingsKeepsEntriesOfWhatIsGone: an entry whose user was
// deleted after it was stored is kept by a change that leaves it as it
// was, and shown as not there; changing it needs the user again.
func TestThrottleSettingsKeepsEntriesOfWhatIsGone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newThrottleFixture(t)
	s := throttle.DefaultSettings()
	s.Entries = []throttle.Entry{entry(throttle.ScopeUser, "alice", 1000), entry(throttle.ScopeBucket, "site", 2000)}
	stored, err := f.settings.Put(ctx, throttleAdmin, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.trail.DeleteUser(ctx, "alice", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	view, err := f.settings.Get(ctx, throttleAuditor)
	if err != nil || len(view.Exists) != 2 || view.Exists[0] || !view.Exists[1] {
		t.Fatalf("Get after alice was deleted = %+v, %v", view, err)
	}
	next := stored.Settings
	next.Entries[1].Rate = 3000
	again, err := f.settings.Put(ctx, throttleAdmin, next)
	if err != nil || again.Settings.Revision != 2 || again.Exists[0] {
		t.Fatalf("a change that keeps alice's entry = %+v, %v", again, err)
	}
	next = again.Settings
	next.Entries[0].Rate = 500
	if _, err := f.settings.Put(ctx, throttleAdmin, next); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("a change of alice's entry after she was deleted = %v, want %v", err, domain.ErrInvalidArgument)
	}
	records := f.store.Audited()
	if len(records) != 2 || records[1].Details["changed"] != "1: bucket:site=3" || records[1].Details["revision"] != "2" {
		t.Errorf("the second change was recorded as %+v", records[len(records)-1].Details)
	}
}

// TestThrottleSettingsGet: read by whoever holds admin:GetThrottleSettings,
// the auditor among them; the built-in document while none was stored.
func TestThrottleSettingsGet(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		principal iam.Principal
		wantErr   error
	}{
		{"a cluster admin", throttleAdmin, nil},
		{"the auditor", throttleAuditor, nil},
		{"a bucket admin", throttleBucketAdmin, domain.ErrAccessDenied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newThrottleFixture(t)
			view, err := f.settings.Get(t.Context(), tt.principal)
			if !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
				t.Fatalf("Get = %v, want %v", err, tt.wantErr)
			}
			if err == nil && (view.Settings.Enabled || view.Settings.Revision != 0 || len(view.Exists) != 0) {
				t.Errorf("Get before any document = %+v", view)
			}
		})
	}
}

// TestThrottleSettingsExplain: which limits apply to a request, divided by
// the gateways of the deployment in mode divided and not in mode per_node,
// and whether the key of each entry is there.
func TestThrottleSettingsExplain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newThrottleFixture(t)
	f.nodes.nodes = gateways(4).nodes
	s := throttle.DefaultSettings()
	s.Enabled = true
	s.Defaults.Bucket = throttle.Limit{Rate: 100_000}
	s.Entries = []throttle.Entry{entry(throttle.ScopeUser, "alice", 4000), entry(throttle.ScopeAddress, "10.0.0.0/8", 2000), entry(throttle.ScopeSubBucket, "site/2026", 1000)}
	if _, err := f.settings.Put(ctx, throttleAdmin, s); err != nil {
		t.Fatal(err)
	}
	facts := throttle.Facts{User: "alice", AccessKey: "AKIAALICE0000000", Address: netip.MustParseAddr("10.1.2.3"), Bucket: "site", Key: "2026/a.jpg"}
	got, err := f.settings.Explain(ctx, throttleAuditor, facts)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Gateways != 4 || got.Revision != 1 || len(got.Limits) != 4 {
		t.Fatalf("Explain = %+v", got)
	}
	want := []struct {
		scope    throttle.Scope
		key      string
		interval time.Duration
	}{
		{throttle.ScopeUser, "alice", time.Second},
		{throttle.ScopeAddress, "10.1.2.3/32", 2 * time.Second},
		{throttle.ScopeBucket, "site", 40 * time.Millisecond},
		{throttle.ScopeSubBucket, "site/2026", 4 * time.Second},
	}
	for i, w := range want {
		l := got.Limits[i]
		if l.Scope != w.scope || l.Key != w.key || l.Limit.Interval != w.interval || !l.Exists {
			t.Errorf("limit %d = %+v, want %v %s every %v", i, l, w.scope, w.key, w.interval)
		}
	}
	if err := f.trail.DeleteUser(ctx, "alice", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := f.settings.Explain(ctx, throttleAuditor, facts); err != nil || got.Limits[0].Exists {
		t.Errorf("Explain after alice was deleted = %+v, %v", got, err)
	}
	if _, err := f.settings.Explain(ctx, throttleBucketAdmin, facts); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Explain by a bucket admin = %v", err)
	}
	if got, err := f.settings.Explain(ctx, throttleAdmin, throttle.Facts{User: "bob"}); err != nil || len(got.Limits) != 0 {
		t.Errorf("Explain of a request no limit applies to = %+v, %v", got, err)
	}
}

// TestTheAuditOfAChangeIsBounded (review of BR.7, minor b): each list of
// the audit record of a change - added, changed, removed - names at most 20
// keys, in order, then how many more there are; its count stays whole.
func TestTheAuditOfAChangeIsBounded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newThrottleFixture(t)
	s := throttle.DefaultSettings()
	s.Enabled = true
	for i := range 30 {
		s.Entries = append(s.Entries, throttle.Entry{Scope: throttle.ScopeAddress, Key: fmt.Sprintf("10.0.%d.0/24", i), Limit: throttle.Limit{Rate: 1000}})
	}
	if _, err := f.settings.Put(ctx, throttleAdmin, s); err != nil {
		t.Fatal(err)
	}
	s.Revision, s.Entries = 1, s.Entries[:5]
	if _, err := f.settings.Put(ctx, throttleAdmin, s); err != nil {
		t.Fatal(err)
	}
	records := f.store.Audited()
	if len(records) != 2 {
		t.Fatalf("%d records", len(records))
	}
	tests := []struct {
		record     int
		list       string
		count, all int
	}{
		{0, "added", 20, 30},
		{1, "removed", 20, 25},
	}
	for _, tt := range tests {
		got := records[tt.record].Details[tt.list]
		prefix := fmt.Sprintf("%d: ", tt.all)
		suffix := fmt.Sprintf(" and %d more", tt.all-tt.count)
		if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, suffix) || strings.Count(got, "address:") != tt.count {
			t.Errorf("record %d %s = %q, want %d keys of %d", tt.record, tt.list, got, tt.count, tt.all)
		}
	}
	if small := f.store.Audited()[0].Details["entries"]; small != "30" {
		t.Errorf("entries = %q, want 30", small)
	}
}
