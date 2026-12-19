package porttest

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 14 adds (ADR-0047): sub-buckets without a limit of
// depth, read a chain at a time, and the last sign-in of a user. A real
// store is both a Schema12 and a Schema13; the fakes are two, and each
// contract takes an opener of each.

// SignIns is what the contract of entry schema 14 asks of the identities:
// those of schema 13, and the sessions a sign-in opens.
type SignIns interface {
	Schema13
	ports.SessionStore
}

// levels is the path of n levels made of one-byte segments: "a/a/.../a".
func levels(n int) string {
	return strings.TrimSuffix(strings.Repeat("a/", n), "/")
}

// sampleTransformationsAround returns SampleTransformations whose rule
// copies into target with a target prefix and a target suffix (PLAN Goal
// AQ): a document of version 3.
func sampleTransformationsAround(t *testing.T, target, prefix, suffix string) []byte {
	t.Helper()
	around := SampleTransformations(target)
	around.Version, around.Rules[0].TargetPrefix, around.Rules[0].TargetSuffix = bucket.TransformationsVersion3, prefix, suffix
	document, err := around.Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// chainOf is every path of levels(n), outermost first.
func chainOf(n int) []string {
	chain := make([]string, n)
	for i := range chain {
		chain[i] = levels(i + 1)
	}
	return chain
}

// Schema14Contract is the behaviour every store of entry schema 14 must
// have. openMeta and openIAM return a new, empty store every member of whose
// cluster knows entry schema 14 - for a real store, the same one.
func Schema14Contract(t *testing.T, openMeta func(t *testing.T) Schema12, openIAM func(t *testing.T) SignIns) {
	t.Helper()
	ctx := context.Background()
	noAudit := audit.Record{}
	withBucket := func(t *testing.T) Schema12 {
		t.Helper()
		s := openMeta(t)
		if level := levelOf(t, s); level < ports.Level14 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level14)
		}
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	create := func(t *testing.T, s Schema12, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: path, CreatedAt: contractTime}, noAudit); err != nil {
				t.Fatalf("CreateSubBucket of %d levels: %v", bucket.Depth(path), err)
			}
		}
	}

	t.Run("no limit of depth", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t)
		record := audit.Record{
			Time: contractTime, Actor: "root", Action: "admin:PutSubBucketSettings", Resource: "sub-bucket-settings",
			Outcome: audit.Succeeded, Details: map[string]string{"max_depth": "0"},
		}
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, record); err != nil {
			t.Fatalf("settings without a limit = %v", err)
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || !got.Unlimited() {
			t.Fatalf("GetSubBucketSettings = %+v, %v; want no limit", got, err)
		}
		create(t, s, chainOf(40)...)
		if got, err := s.GetSubBucket(ctx, "b", levels(40)); err != nil || got.Name != levels(40) {
			t.Errorf("GetSubBucket of 40 levels = %+v, %v", got, err)
		}
		longest := levels(bucket.MaxUnlimitedSubBucketDepth)
		for name, step := range map[string]struct {
			path string
			want error
		}{
			"959 bytes without its parent": {longest, domain.ErrNoSuchParentSubBucket},
			"960 bytes":                    {longest + "b", domain.ErrSubBucketTooDeep},
			"481 levels":                   {longest + "/a", domain.ErrSubBucketTooDeep},
			"a bad segment deep down":      {levels(40) + "/B", domain.ErrInvalidArgument},
		} {
			err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: step.path, CreatedAt: contractTime}, noAudit)
			if !errors.Is(err, step.want) {
				t.Errorf("%s: CreateSubBucket = %v, want %v", name, err, step.want)
			}
		}
		// A page of a parent deeper than 15 levels.
		page, next, err := s.ListSubBucketsPage(ctx, "b", levels(39), "", "", 10)
		if err != nil || !slices.Equal(pathsIn(page), []string{levels(40)}) || next != "" {
			t.Errorf("the page inside 39 levels = %q, %q, %v", pathsIn(page), next, err)
		}
		if _, _, err := s.ListSubBucketsPage(ctx, "b", longest, "", "", 10); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a page inside a parent of 959 bytes = %v, want %v", err, domain.ErrInvalidArgument)
		}
		// Lowered, the deeper ones stay and keep their place; none is made
		// deeper than the setting.
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: 5}, noAudit); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: levels(41), CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrSubBucketTooDeep) {
			t.Errorf("41 levels at a setting of 5 = %v, want %v", err, domain.ErrSubBucketTooDeep)
		}
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: levels(5) + "/b", CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrSubBucketTooDeep) {
			t.Errorf("6 levels at a setting of 5 = %v, want %v", err, domain.ErrSubBucketTooDeep)
		}
		if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: levels(40), Policy: []byte("{}"), CreatedAt: contractTime.Add(time.Hour)}, noAudit); err != nil {
			t.Errorf("a policy given to a sub-bucket of 40 levels at a setting of 5 = %v", err)
		}
		if got, err := s.GetSubBucket(ctx, "b", levels(40)); err != nil || string(got.Policy) != "{}" || !got.CreatedAt.Equal(contractTime) {
			t.Errorf("after its policy was replaced: %+v, %v", got, err)
		}
		// Out of range is refused, at every level.
		for _, depth := range []int{-1, bucket.MaxSubBucketDepth + 1} {
			if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: depth}, noAudit); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a depth of %d = %v, want %v", depth, err, domain.ErrInvalidArgument)
			}
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got.MaxDepth != 5 {
			t.Errorf("after the refusals GetSubBucketSettings = %+v, %v", got, err)
		}
	})

	t.Run("a chain is read at once", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t)
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, noAudit); err != nil {
			t.Fatal(err)
		}
		create(t, s, chainOf(20)...)
		if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: levels(17), Policy: []byte("deny-17"), CreatedAt: contractTime}, noAudit); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBucketConfig(ctx, "b", bucket.ConfigPolicy, []byte("bucket-policy")); err != nil {
			t.Fatal(err)
		}
		access, err := s.GetSubBucketChainAccess(ctx, "b", chainOf(25))
		if err != nil || string(access.Policy) != "bucket-policy" || !slices.Equal(pathsIn(access.SubBuckets), chainOf(20)) {
			t.Fatalf("the chain of 25 with 20 registered = %q, %q, %v", access.Policy, pathsIn(access.SubBuckets), err)
		}
		if string(access.SubBuckets[16].Policy) != "deny-17" {
			t.Errorf("level 17 read with %q", access.SubBuckets[16].Policy)
		}
		// From the first level the reader does not know.
		access, err = s.GetSubBucketChainAccess(ctx, "b", chainOf(25)[15:])
		if err != nil || !slices.Equal(pathsIn(access.SubBuckets), chainOf(20)[15:]) {
			t.Errorf("the chain from level 16 = %q, %v", pathsIn(access.SubBuckets), err)
		}
		// It stops at the first that is missing, whatever is after it.
		gap := append(chainOf(3), levels(3)+"/x", levels(3)+"/x/y")
		if access, err := s.GetSubBucketChainAccess(ctx, "b", gap); err != nil || !slices.Equal(pathsIn(access.SubBuckets), chainOf(3)) {
			t.Errorf("a chain with a gap = %q, %v", pathsIn(access.SubBuckets), err)
		}
		if access, err := s.GetSubBucketChainAccess(ctx, "b", nil); err != nil || len(access.SubBuckets) != 0 || string(access.Policy) != "bucket-policy" {
			t.Errorf("no chain = %+v, %v", access, err)
		}
		for name, chain := range map[string][]string{
			"481 paths":         chainOf(bucket.MaxUnlimitedSubBucketDepth + 1),
			"paths not nested":  {"a", "b/c"},
			"an empty path":     {""},
			"a path out of its": {"a", "a/a", "a"},
		} {
			if _, err := s.GetSubBucketChainAccess(ctx, "b", chain); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s: %v, want %v", name, err, domain.ErrInvalidArgument)
			}
		}
		if _, err := s.GetSubBucketChainAccess(ctx, "missing", chainOf(2)); !errors.Is(err, domain.ErrBucketNotFound) {
			t.Errorf("a bucket that is not there = %v, want %v", err, domain.ErrBucketNotFound)
		}
	})

	t.Run("a sign-in is recorded", func(t *testing.T) {
		t.Parallel()
		s := openIAM(t)
		if level := levelOf(t, s); level < ports.Level14 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level14)
		}
		alice := iam.User{Name: "alice", CreatedAt: contractTime}
		if err := s.PutUser(ctx, alice, true, noAudit); err != nil {
			t.Fatal(err)
		}
		at := contractTime.Add(time.Hour)
		session := ports.Session{TokenHash: "signed-in", User: "alice", CreatedAt: at, ExpiresAt: at.Add(time.Hour)}
		if err := s.PutSignIn(ctx, session, at, noAudit); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetUser(ctx, "alice"); err != nil || !got.LastSignInAt.Equal(at) || got.Version() != alice.Version() {
			t.Errorf("GetUser after a sign-in = %+v, %v", got, err)
		}
	})

	t.Run("a rule with sub-buckets around its item is kept", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t)
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "photos", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "items", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		document := sampleTransformationsAround(t, "items", "north/aisle-2", "photos")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, document); err != nil {
			t.Fatalf("a document of version 3 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, document) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
		// And back to version 1.
		back := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, back); err != nil {
			t.Fatalf("a document of version 1 after one of 3 = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, back) {
			t.Errorf("GetBucketConfig = %s, %v", got, err)
		}
	})
}

// BelowLevel14Contract is what a store answers while a member of its
// cluster does not know entry schema 14 (ADR-0047): settings without a limit
// of depth are domain.ErrUnavailable, definitely, and change nothing; a
// sub-bucket deeper than 15 levels is domain.ErrSubBucketTooDeep, and is not
// made; a page's parent is at most 14 levels; a transformations document of
// version 3 (PLAN Goal AQ) is domain.ErrUnavailable, definitely, and changes
// nothing; and a sign-in opens its session and records no time. openMeta and openIAM return a new, empty
// store of a cluster at metadata level 13.
func BelowLevel14Contract(t *testing.T, openMeta func(t *testing.T) Schema12, openIAM func(t *testing.T) SignIns) {
	t.Helper()
	ctx := context.Background()
	noAudit := audit.Record{}
	t.Run("no sub-buckets of schema 14 below level 14", func(t *testing.T) {
		t.Parallel()
		s := openMeta(t)
		if level := levelOf(t, s); level != ports.Level13 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level13)
		}
		if err := s.CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: contractTime}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, noAudit); !definitelyUnavailable(err) {
			t.Errorf("settings without a limit = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if got, err := s.GetSubBucketSettings(ctx); err != nil || got != bucket.DefaultSubBucketSettings() {
			t.Errorf("after the refusal the settings are %+v, %v", got, err)
		}
		for _, path := range chainOf(bucket.MaxSubBucketDepth) {
			if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: path, CreatedAt: contractTime}, noAudit); err != nil {
				t.Fatalf("CreateSubBucket of %d levels: %v", bucket.Depth(path), err)
			}
		}
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: levels(16), CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrSubBucketTooDeep) {
			t.Errorf("16 levels below level 14 = %v, want %v", err, domain.ErrSubBucketTooDeep)
		}
		if _, err := s.GetSubBucket(ctx, "b", levels(16)); !errors.Is(err, domain.ErrSubBucketNotFound) {
			t.Errorf("the refused sub-bucket was made: %v", err)
		}
		if _, _, err := s.ListSubBucketsPage(ctx, "b", levels(15), "", "", 10); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a page inside 15 levels below level 14 = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if access, err := s.GetSubBucketChainAccess(ctx, "b", chainOf(16)); err != nil || len(access.SubBuckets) != 15 {
			t.Errorf("the chain below level 14 = %d sub-buckets, %v", len(access.SubBuckets), err)
		}
		if level := levelOf(t, s); level != ports.Level13 {
			t.Errorf("after the refusals the store is at metadata level %d", level)
		}
	})
	t.Run("no rule with sub-buckets around its item below level 14", func(t *testing.T) {
		t.Parallel()
		s := openMeta(t)
		if level := levelOf(t, s); level != ports.Level13 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level13)
		}
		for _, name := range []string{"photos", "items"} {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatal(err)
			}
		}
		before := mustDocument(t, "items")
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, before); err != nil {
			t.Fatalf("a document of version 1 at level 13 = %v", err)
		}
		for _, document := range [][]byte{
			sampleTransformationsAround(t, "items", "north", ""),
			sampleTransformationsAround(t, "items", "", "photos"),
		} {
			if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, document); !definitelyUnavailable(err) {
				t.Errorf("a document of version 3 below level 14 = %v, want a definite %v", err, domain.ErrUnavailable)
			}
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, before) {
			t.Errorf("after the refusals: %s, %v", got, err)
		}
		if level := levelOf(t, s); level != ports.Level13 {
			t.Errorf("after the refusals the store is at metadata level %d", level)
		}
	})
	t.Run("a sign-in records no time below level 14", func(t *testing.T) {
		t.Parallel()
		s := openIAM(t)
		if level := levelOf(t, s); level != ports.Level13 {
			t.Fatalf("the store is at metadata level %d, want %d", level, ports.Level13)
		}
		if err := s.PutUser(ctx, iam.User{Name: "alice", CreatedAt: contractTime}, true, noAudit); err != nil {
			t.Fatal(err)
		}
		at := contractTime.Add(time.Hour)
		if err := s.PutSignIn(ctx, ports.Session{TokenHash: "signed-in", User: "alice", ExpiresAt: at.Add(time.Hour)}, at, noAudit); err != nil {
			t.Fatalf("a sign-in below level 14 = %v", err)
		}
		if _, err := s.GetSession(ctx, "signed-in"); err != nil {
			t.Errorf("the session of a sign-in below level 14 is not there: %v", err)
		}
		if got, err := s.GetUser(ctx, "alice"); err != nil || !got.LastSignInAt.IsZero() {
			t.Errorf("below level 14 a sign-in was recorded: %+v, %v", got, err)
		}
	})
}
