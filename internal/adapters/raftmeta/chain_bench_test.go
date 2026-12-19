package raftmeta

import (
	"bytes"
	"context"
	"crypto/rand"
	"log/slog"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// BenchmarkGetSubBucketChainAccessAt480 is the worst case of the chain read
// of ADR-0047 (open question 92): a bucket whose policy is of
// iam.MaxPolicyBytes, and a chain of bucket.MaxUnlimitedSubBucketDepth
// registered sub-buckets, each with a policy of iam.MaxPolicyBytes, read
// whole through a store of one node - the barrier and the one read
// transaction, without the policies' parse (the authorizer's).
func BenchmarkGetSubBucketChainAccessAt480(b *testing.B) {
	ctx := b.Context()
	open, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	store, err := Open(open, Config{
		Dir: b.TempDir(), Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader,
		Timing: Timing{Heartbeat: 50 * time.Millisecond, Election: 50 * time.Millisecond, LeaderLease: 50 * time.Millisecond, Commit: 5 * time.Millisecond},
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })
	store.fsm.db.NoSync = true
	policy := bytes.Repeat([]byte("p"), iam.MaxPolicyBytes)
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: schema14At}); err != nil {
		b.Fatal(err)
	}
	if err := store.SetBucketConfig(ctx, "b", bucket.ConfigPolicy, policy); err != nil {
		b.Fatal(err)
	}
	if err := store.PutSubBucketSettings(ctx, bucket.SubBucketSettings{MaxDepth: bucket.UnlimitedSubBucketDepth}, audit.Record{}); err != nil {
		b.Fatal(err)
	}
	chain := make([]string, bucket.MaxUnlimitedSubBucketDepth)
	for i := range chain {
		chain[i] = pathOf(i + 1)
		sub := bucket.SubBucket{Name: chain[i], Policy: policy, CreatedAt: schema14At}
		if err := store.CreateSubBucket(ctx, "b", sub, audit.Record{}); err != nil {
			b.Fatalf("level %d: %v", i+1, err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		access, err := store.GetSubBucketChainAccess(ctx, "b", chain)
		if err != nil || len(access.SubBuckets) != len(chain) || len(access.Policy) != len(policy) {
			b.Fatalf("the chain = %d sub-buckets, a policy of %d bytes, %v", len(access.SubBuckets), len(access.Policy), err)
		}
	}
}
