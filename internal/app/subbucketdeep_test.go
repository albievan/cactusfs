package app_test

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Sub-buckets without a limit of depth in the authorizer (PLAN AP.5,
// ADR-0047): the chain is followed to its end, the part of it a request
// scope does not know read in one consistent read.

// deepLevels is the path of n levels of one-byte segments.
func deepLevels(n int) string { return strings.TrimSuffix(strings.Repeat("a/", n), "/") }

// deepSite is a sub-bucket fixture whose deployment has no limit of depth,
// with the chain of levels registered in the bucket site, the policies
// given by level.
func deepSite(t testing.TB, levels int, policies map[int]string) *porttest.MemMetadata {
	t.Helper()
	ctx := t.Context()
	meta := porttest.NewMemMetadata()
	if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := meta.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	for level := 1; level <= levels; level++ {
		sub := bucket.SubBucket{Name: deepLevels(level), Policy: []byte(policies[level]), CreatedAt: testNow}
		if err := meta.PutSubBucket(ctx, "site", sub, audit.Record{}); err != nil {
			t.Fatalf("level %d: %v", level, err)
		}
	}
	return meta
}

// carolMayNothing is a user whom no policy of her own allows anything.
var carolMayNothing = iam.Principal{AccessKeyID: "C", User: "carol"}

// getIn is a GET of a key in the sub-bucket of n levels.
func getIn(p iam.Principal, levels int) iam.Request {
	return iam.Request{Principal: p, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: deepLevels(levels) + "/k"}}
}

// TestADeepChainIsDecided: a chain deeper than 15 levels is followed to its
// end - a Deny at level 300 holds for every key under it, an Allow there
// grants what the levels above are silent about - and stops at the first
// level that is not registered; a chain of 15 is decided as before. A scope
// that knows nothing reads the whole chain once.
func TestADeepChainIsDecided(t *testing.T) {
	t.Parallel()
	meta := deepSite(t, 400, map[int]string{
		300: subPolicy(deepLevels(300), "Deny", "bob", "s3:GetObject"),
		310: subPolicy(deepLevels(310), "Allow", "carol", "s3:GetObject"),
		15:  subPolicy(deepLevels(15), "Deny", "bob", "s3:PutObject"),
	})
	tests := []struct {
		name  string
		req   iam.Request
		want  error
		reads int64
	}{
		{"a Deny at level 300 holds at 300", getIn(bobMayAll, 300), domain.ErrAccessDenied, 1},
		{"a Deny at level 300 holds at 400", getIn(bobMayAll, 400), domain.ErrAccessDenied, 1},
		{"above the Deny, allowed", getIn(bobMayAll, 299), nil, 1},
		{"an Allow at 310 grants carol", getIn(carolMayNothing, 310), nil, 1},
		{"and under it", getIn(carolMayNothing, 350), nil, 1},
		{"above it, carol has nothing", getIn(carolMayNothing, 309), domain.ErrAccessDenied, 1},
		{"a key of a level past the last registered", getIn(bobMayAll, 450), domain.ErrAccessDenied, 1},
		{"a chain of 15 is decided as before", iam.Request{Principal: bobMayAll, Action: iam.ActionPutObject, Resource: iam.Resource{Bucket: "site", Key: deepLevels(15) + "/k"}}, domain.ErrAccessDenied, 1},
		{"a chain of 14, allowed", iam.Request{Principal: bobMayAll, Action: iam.ActionPutObject, Resource: iam.Resource{Bucket: "site", Key: deepLevels(14) + "/k"}}, nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reads := &countingReads{meta: meta}
			authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(reads)
			scope := app.WithRequestScope(t.Context())
			err := authz.Authorize(scope, tt.req)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("= %v, want %v", err, tt.want)
			}
			if got := reads.reads.Load(); got != tt.reads {
				t.Errorf("a cold scope read the store %d times, want %d", got, tt.reads)
			}
			// The scope knows the chain now: the same request again reads
			// nothing.
			if err := authz.Authorize(scope, tt.req); tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("again = %v", err)
			}
			if got := reads.reads.Load(); got != tt.reads {
				t.Errorf("the same request again read the store %d times in all", got)
			}
		})
	}
}

// TestAChainStopsAtTheFirstUnregisteredLevel: a key under a gap in the
// chain is judged by the levels above the gap only - a sub-bucket is made
// only inside one that is - and the read asks for nothing past the key's
// own chain.
func TestAChainStopsAtTheFirstUnregisteredLevel(t *testing.T) {
	t.Parallel()
	meta := deepSite(t, 20, map[int]string{20: subPolicy(deepLevels(20), "Deny", "bob", "s3:GetObject")})
	reads := newAccessReads(meta)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(reads)
	key := deepLevels(10) + "/x/" + deepLevels(15) + "/k"
	req := iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: key}}
	if err := authz.Authorize(app.WithRequestScope(t.Context()), req); err != nil {
		t.Errorf("a key under a gap = %v", err)
	}
	if got := reads.one.Load(); got != 1 {
		t.Errorf("read %d times, want once", got)
	}
	if len(reads.asked) != 26 || reads.asked[10] != deepLevels(10)+"/x" {
		t.Errorf("asked %d paths, the eleventh %q", len(reads.asked), reads.asked[min(10, len(reads.asked)-1)])
	}
}

// TestADeepChainKnownInPartIsReadFromItsFirstUnknownLevel: a scope that
// read the first levels of a chain reads the rest in one read, then the part
// it knew again - one read - to decide both as one state; a Deny moved up
// the chain between the two is not missed.
func TestADeepChainKnownInPartIsReadFromItsFirstUnknownLevel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	meta := deepSite(t, 40, map[int]string{40: subPolicy(deepLevels(40), "Deny", "bob", "s3:GetObject")})
	reads := &countingReads{meta: meta}
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(reads)
	scope := app.WithRequestScope(ctx)
	if err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: deepLevels(20) + "/k"}}); err != nil {
		t.Fatal(err)
	}
	before := reads.reads.Load()
	if err := authz.Authorize(scope, getIn(bobMayAll, 40)); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("level 40 = %v, want its Deny", err)
	}
	if got := reads.reads.Load() - before; got != 2 {
		t.Errorf("the rest of the chain read with %d reads, want 2 (the rest, and the known part again)", got)
	}
	// The Deny moves from level 40 to level 10 between two reads of one
	// scope: the chain is no one state, and the request is not decided.
	scope = app.WithRequestScope(ctx)
	if err := authz.Authorize(scope, iam.Request{Principal: bobMayAll, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: "site", Key: deepLevels(20) + "/k"}}); err != nil {
		t.Fatal(err)
	}
	for level, policy := range map[int]string{10: subPolicy(deepLevels(10), "Deny", "bob", "s3:GetObject"), 40: ""} {
		if err := meta.PutSubBucket(ctx, "site", bucket.SubBucket{Name: deepLevels(level), Policy: []byte(policy), CreatedAt: testNow}, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := authz.Authorize(scope, getIn(bobMayAll, 40)); !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("level 40 after the Deny moved to level 10 = %v, want refused", err)
	}
}

// BenchmarkAuthorizeAtDepth480: a GET of a key in the deepest sub-bucket
// there can be, its chain read and its 480 policies parsed, in a new scope
// each time; the parsed policies are remembered between scopes.
func BenchmarkAuthorizeAtDepth480(b *testing.B) {
	policies := map[int]string{}
	for level := 1; level <= bucket.MaxUnlimitedSubBucketDepth; level++ {
		policies[level] = subPolicy(deepLevels(level), "Allow", "carol", "s3:GetObject")
	}
	meta := deepSite(b, bucket.MaxUnlimitedSubBucketDepth, policies)
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), porttest.NewClock(testNow), nil).WithSubBuckets(meta)
	req := getIn(carolMayNothing, bucket.MaxUnlimitedSubBucketDepth)
	b.ReportAllocs()
	for b.Loop() {
		if err := authz.Authorize(app.WithRequestScope(b.Context()), req); err != nil {
			b.Fatal(err)
		}
	}
}
