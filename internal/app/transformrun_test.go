package app_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// runNowService is an ActivityService over the transformation fixture,
// which applies rules with applier: the fixture's executor when nil.
func runNowService(t *testing.T, f *transformFixture, applier app.TransformApplier) *app.ActivityService {
	t.Helper()
	if applier == nil {
		applier = f.exec
	}
	svc := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: "n1", Objects: f.objects, Authz: f.authz, IAM: f.users, Sessions: f.sessions, Governor: app.NewGovernor(8),
		Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Refresh: 10 * time.Millisecond,
		Transforms: applier, TransformRules: f.meta,
	})
	t.Cleanup(func() {
		if err := svc.Close(10 * time.Second); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return svc
}

// settleRun waits for an activity of svc to end, and returns it.
func settleRun(t *testing.T, svc *app.ActivityService, id string) activity.Activity {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		view, err := svc.Get(t.Context(), porttest.Root(), id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if view.State.Final() {
			return view.Activity
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("activity %s did not end", id)
	return activity.Activity{}
}

// TestRunNow: Run now copies the objects already there as the owner of the
// rules, counted in its activity; run again, every copy is found made.
func TestRunNow(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		in         func(rules []string) app.TransformRunInput
		wantCopied int64
		wantDealt  int64
	}{
		"every enabled rule": {
			in:         func([]string) app.TransformRunInput { return app.TransformRunInput{Bucket: "uploads"} },
			wantCopied: 3, wantDealt: 4,
		},
		"the rule named": {
			in: func(ids []string) app.TransformRunInput {
				return app.TransformRunInput{Bucket: "uploads", RuleID: ids[0]}
			},
			wantCopied: 3, wantDealt: 4,
		},
		"under a prefix": {
			in:         func([]string) app.TransformRunInput { return app.TransformRunInput{Bucket: "uploads", Prefix: "a/"} },
			wantCopied: 2, wantDealt: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			for _, key := range []string{"a/0231231.jpg", "a/0231232.jpg", "b/4455661.png", "notes.txt"} {
				f.putObject(t, app.PutInput{Key: key})
			}
			stored := f.set(t, alice(), albiesRule())
			svc := runNowService(t, f, nil)
			in := tt.in([]string{stored.Rules[0].ID})

			first, err := svc.StartTransformRun(t.Context(), alice(), in)
			if err != nil || first.Kind != activity.KindTransformRun || first.Bucket != "uploads" || !first.MayCancel {
				t.Fatalf("StartTransformRun = %+v, %v", first, err)
			}
			ended := settleRun(t, svc, first.ID)
			if ended.State != activity.StateDone || ended.Copied != tt.wantCopied || ended.Already != 0 ||
				ended.Deleted != tt.wantDealt || ended.Failed != 0 || ended.Listed != tt.wantDealt {
				t.Errorf("first run = %+v", ended)
			}
			if copies := f.listAll(t, "catalogue"); int64(len(copies)) != tt.wantCopied {
				t.Errorf("%d copies, want %d", len(copies), tt.wantCopied)
			}

			second, err := svc.StartTransformRun(t.Context(), alice(), in)
			if err != nil {
				t.Fatal(err)
			}
			again := settleRun(t, svc, second.ID)
			if again.State != activity.StateDone || again.Copied != 0 || again.Already != tt.wantCopied || again.Deleted != tt.wantDealt {
				t.Errorf("second run = %+v", again)
			}
			if copies := f.listAll(t, "catalogue"); int64(len(copies)) != tt.wantCopied {
				t.Errorf("a second run made more copies: %d", len(copies))
			}
			starts, ends := 0, 0
			for _, r := range f.trail(t) {
				switch r.Details["operation"] {
				case "StartTransformRun":
					starts++
				case "EndTransformRun":
					ends++
				}
			}
			if starts != 2 || ends != 2 {
				t.Errorf("%d starts and %d ends audited", starts, ends)
			}
		})
	}
}

// TestRunNowIsRefused: a caller who may not set the rules, a bucket
// without them, a rule that is not the bucket's or not enabled, and a
// second run while one is under way are refused before anything runs.
func TestRunNowIsRefused(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	stored := f.set(t, alice(), albiesRule())
	applier := &fakeApplier{hold: true}
	svc := runNowService(t, f, applier)
	readOnly := iam.Principal{
		User: "carol", UserCreatedAt: transformUserCreated, Session: session("10.0.0.9"),
		Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleReadOnly]},
	}
	for _, tt := range []struct {
		name    string
		p       iam.Principal
		in      app.TransformRunInput
		wantErr error
	}{
		{"without s3:PutBucketTransformation", readOnly, app.TransformRunInput{Bucket: "uploads"}, domain.ErrAccessDenied},
		{"a bucket without rules", alice(), app.TransformRunInput{Bucket: "catalogue"}, domain.ErrInvalidArgument},
		{"a rule that is not the bucket's", alice(), app.TransformRunInput{Bucket: "uploads", RuleID: "nope"}, domain.ErrEntityNotFound},
		{"a node's service", iam.Principal{Service: "lifecycle", User: "x", Policies: alice().Policies}, app.TransformRunInput{Bucket: "uploads"}, domain.ErrAccessDenied},
	} {
		if _, err := svc.StartTransformRun(t.Context(), tt.p, tt.in); !errors.Is(err, tt.wantErr) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.wantErr)
		}
	}
	denied := false
	for _, r := range f.trail(t) {
		if r.Outcome == audit.Denied && r.Action == string(iam.ActionPutBucketTransformation) {
			denied = true
		}
	}
	if !denied {
		t.Error("the refusal was not audited")
	}

	f.putObject(t, app.PutInput{Key: "0231231.jpg"})
	running, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads", RuleID: stored.Rules[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads"}); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("a second run at once = %v", err)
	}
	if _, err := svc.Cancel(t.Context(), alice(), running.ID); err != nil {
		t.Fatal(err)
	}
	settleRun(t, svc, running.ID)
}

// TestRunNowStops: the kill switch stops a run at once, the copies in
// flight cut short and not counted, nothing more begun.
func TestRunNowStops(t *testing.T) {
	t.Parallel()
	f := newTransformFixture(t, 0)
	f.set(t, alice(), albiesRule())
	for i := range 40 {
		f.putObject(t, app.PutInput{Key: fmt.Sprintf("%06d1.jpg", i)})
	}
	applier := &fakeApplier{hold: true}
	svc := runNowService(t, f, applier)
	started, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if calls, _, _ := applier.seen(); len(calls) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	stopping, err := svc.Cancel(t.Context(), alice(), started.ID)
	if err != nil {
		t.Fatalf("Cancel = %+v, %v", stopping, err)
	}
	ended := settleRun(t, svc, started.ID)
	calls, _, _ := applier.seen()
	if ended.State != activity.StateCancelled || ended.Copied != 0 || ended.Deleted != 0 || ended.Failed != 0 ||
		ended.Skipped != ended.Listed || len(calls) >= 40 {
		t.Errorf("ended = %+v after %d calls", ended, len(calls))
	}
}

// TestRunNowCountsRefusals: an object a rule refuses is counted under its
// reason; an owner who is gone stops the run.
func TestRunNowCountsRefusals(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		answer    func(in app.TransformApply, call int) (app.TransformResult, error)
		wantState activity.State
		wantWhy   string
	}{
		"a quota": {
			answer: func(app.TransformApply, int) (app.TransformResult, error) {
				return app.TransformResult{Outcome: app.TransformSkipped, Reason: app.ReasonQuota}, nil
			},
			wantState: activity.StateDone, wantWhy: string(app.ReasonQuota),
		},
		"an error": {
			answer: func(app.TransformApply, int) (app.TransformResult, error) {
				return app.TransformResult{}, fmt.Errorf("fake: %w", domain.ErrUnavailable)
			},
			wantState: activity.StateDone, wantWhy: "unavailable",
		},
		"the owner gone": {
			answer: func(app.TransformApply, int) (app.TransformResult, error) {
				return app.TransformResult{Outcome: app.TransformSkipped, Reason: app.ReasonOwnerGone}, nil
			},
			wantState: activity.StateFailed, wantWhy: string(app.ReasonOwnerGone),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			f.set(t, alice(), albiesRule())
			for i := range 3 {
				f.putObject(t, app.PutInput{Key: fmt.Sprintf("%06d1.jpg", i)})
			}
			svc := runNowService(t, f, &fakeApplier{answer: tt.answer})
			started, err := svc.StartTransformRun(t.Context(), alice(), app.TransformRunInput{Bucket: "uploads"})
			if err != nil {
				t.Fatal(err)
			}
			ended := settleRun(t, svc, started.ID)
			if ended.State != tt.wantState || ended.Failed == 0 || len(ended.Refusals) != 1 || ended.Refusals[0].Reason != tt.wantWhy {
				t.Errorf("ended = %+v", ended)
			}
			if ended.Deleted+ended.Failed+ended.Skipped != ended.Listed {
				t.Errorf("counts do not add up: %+v", ended)
			}
		})
	}
}

// TestRunNowAsksWhatTheCallerMayRead: the copies are made as the owner of
// the rules, so the caller must be allowed to read the objects themselves -
// under the prefix asked for - or nothing runs, and the refusal is audited.
// A caller the authorizer lets through who is no user is refused, and that
// is audited too.
func TestRunNowAsksWhatTheCallerMayRead(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		p       func(t *testing.T) iam.Principal
		prefix  string
		wantErr error
		// wantDenied is the action a denied record names, or empty.
		wantDenied iam.Action
		wantOp     string
		allowAll   bool
	}{
		"a Deny on reading the bucket": {
			p: func(t *testing.T) iam.Principal {
				return alice(mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::uploads/*"}]}`))
			},
			wantErr: domain.ErrAccessDenied, wantDenied: iam.ActionGetObject,
		},
		"a Deny on reading under the prefix": {
			p: func(t *testing.T) iam.Principal {
				return alice(mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::uploads/a/*"}]}`))
			},
			prefix: "a/", wantErr: domain.ErrAccessDenied, wantDenied: iam.ActionGetObject,
		},
		"a Deny elsewhere does not refuse": {
			p: func(t *testing.T) iam.Principal {
				return alice(mustPolicyDoc(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::uploads/b/*"}]}`))
			},
			prefix: "a/",
		},
		// The authorizer refuses such a caller itself; behind one that
		// would not, the run is still refused, and recorded.
		"no user, behind an authorizer that allows it": {
			p: func(*testing.T) iam.Principal {
				return iam.Principal{Service: "lifecycle", User: "x", Policies: alice().Policies}
			},
			allowAll: true, wantErr: domain.ErrAccessDenied, wantDenied: iam.ActionPutBucketTransformation, wantOp: "StartTransformRun",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			f.set(t, alice(), albiesRule())
			svc := runNowService(t, f, &fakeApplier{})
			if tt.allowAll {
				svc = app.NewActivityService(app.ActivityServiceConfig{
					NodeID: "n1", Objects: f.objects, Authz: allowAll{}, IAM: f.users, Sessions: f.sessions, Governor: app.NewGovernor(8),
					Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Transforms: &fakeApplier{}, TransformRules: f.meta,
				})
			}
			started, err := svc.StartTransformRun(t.Context(), tt.p(t), app.TransformRunInput{Bucket: "uploads", Prefix: tt.prefix})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("StartTransformRun = %v, want %v", err, tt.wantErr)
			}
			if err == nil {
				settleRun(t, svc, started.ID)
				return
			}
			denied := false
			for _, r := range f.trail(t) {
				if r.Outcome == audit.Denied && r.Action == string(tt.wantDenied) && (tt.wantOp == "" || r.Details["operation"] == tt.wantOp) {
					denied = true
				}
			}
			if !denied {
				t.Errorf("no denied record of %s", tt.wantDenied)
			}
		})
	}
}

// claimWatch is a store of activities that also lists a record of a kind
// that is not a deletion, and records what is claimed.
type claimWatch struct {
	*porttest.MemActivities
	stray   activity.Record
	mu      sync.Mutex
	claimed []string
}

func (c *claimWatch) ListActivities(ctx context.Context) ([]activity.Record, error) {
	records, err := c.MemActivities.ListActivities(ctx)
	return append(records, c.stray), err
}

func (c *claimWatch) ClaimActivity(ctx context.Context, id, node string, fromEpoch uint64) (activity.Record, error) {
	c.mu.Lock()
	c.claimed = append(c.claimed, id)
	c.mu.Unlock()
	return c.MemActivities.ClaimActivity(ctx, id, node, fromEpoch)
}

// TestOnlyDeletionsAreResumed: a stored record that is no deletion is never
// claimed or run, whatever the store says.
func TestOnlyDeletionsAreResumed(t *testing.T) {
	t.Parallel()
	clock := porttest.NewClock(activityEpoch)
	store := &claimWatch{MemActivities: porttest.NewMemActivities(clock.Now), stray: activity.Record{
		Activity: activity.Activity{
			ID: "abcdefabcdefabcdefabcdefabcdefab", Kind: activity.KindTransformRun, Bucket: "b", State: activity.StateQueued,
			CreatedAt: activityEpoch, Total: -1, Initiator: activity.Initiator{User: "alice", Via: activity.ViaConsole},
		},
		Owner: "gone",
	}}
	clock.Advance(activity.Lease + time.Second)
	ids := &activityIdentities{users: map[string]iam.Identity{}, keys: map[string]iam.Identity{}}
	svc := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: "n2", Objects: newActivityObjects(10, "k"), Authz: &porttest.Authorizer{}, IAM: ids,
		Sessions: &activitySessions{marks: map[string]ports.Session{}}, Governor: app.NewGovernor(8), Clock: clock,
		Entropy: porttest.Entropy(), Refresh: 10 * time.Millisecond, Store: store,
		RootKey: func(context.Context) (string, error) { return porttest.Root().AccessKeyID, nil },
	})
	t.Cleanup(func() { _ = svc.Close(10 * time.Second) })
	sweep(t, svc)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.claimed) != 0 {
		t.Errorf("claimed %v", store.claimed)
	}
}
