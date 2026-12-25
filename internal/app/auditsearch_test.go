package app_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// auditTrailOf appends n records to the fixture's trail, the action of the
// i-th (from 1) told by action(i), and returns the fixture.
func auditTrailOf(t *testing.T, n int, action func(i int) string) *iamFixture {
	t.Helper()
	f := newIAMFixture(t)
	// The trail is numbered from 1 without a gap: the records there are
	// the last number.
	held, err := f.store.ListAudit(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	before := len(held)
	for i := before + 1; i <= before+n; i++ {
		record := audit.Record{
			Time: testNow, Actor: "system", Action: action(i), Resource: fmt.Sprintf("arn:cactusfs:admin:::target/t%d", i%3),
			Outcome: audit.Succeeded,
		}
		if err := f.store.AppendAudit(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func auditSeqs(records []audit.Record) []uint64 {
	out := make([]uint64, len(records))
	for i, r := range records {
		out[i] = r.Sequence
	}
	return out
}

// TestAuditSearch: a filtered reading returns the records chosen in the
// order asked, one more than the limit when more follow, and says how far
// it came when it stopped at audit.MaxScan; it verifies what it read.
func TestAuditSearch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Every 7th record is a notification of t1 or another.
	every := func(i int) string {
		if i%7 == 0 {
			return "notification:Delivered"
		}
		return "admin:PutTarget"
	}
	f := auditTrailOf(t, 60, every)
	end, err := f.store.LatestAuditSequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Made before the trail is counted: making a user is audited.
	outsider := f.as(t, f.user(t, "reader-user", iam.RoleReadOnly))
	latest, err := f.store.LatestAuditSequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	notifications := audit.Filter{Actions: []string{"notification:*"}}
	var all []uint64
	for i := uint64(1); i <= end; i++ {
		if i%7 == 0 {
			all = append(all, i)
		}
	}
	for name, tt := range map[string]struct {
		filter  audit.Filter
		desc    bool
		from    uint64
		limit   int
		want    []uint64
		latest  uint64
		scanned uint64
	}{
		"oldest first":                  {filter: notifications, limit: 100, want: all},
		"oldest first, a page and more": {filter: notifications, limit: 2, want: all[:3]},
		"from after":                    {filter: notifications, from: all[2], limit: 100, want: all[3:]},
		"newest first":                  {filter: notifications, desc: true, limit: 100, want: reversed(all), latest: latest},
		"newest first, below before":    {filter: notifications, desc: true, from: all[2] + 1, limit: 100, want: reversed(all[:3]), latest: latest},
		"newest first, a page and more": {filter: notifications, desc: true, limit: 1, want: reversed(all)[:2], latest: latest},
		"by resource and action": {
			filter: audit.Filter{Actions: []string{"notification:Delivered"}, Resource: "arn:cactusfs:admin:::target/t1"}, limit: 100,
			want: filterSeq(all, func(s uint64) bool { return s%3 == 1 }),
		},
		"nothing chosen": {filter: audit.Filter{Actions: []string{"admin:Nothing"}}, limit: 10, want: []uint64{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := f.iam.AuditSearch(ctx, f.root, tt.filter, tt.desc, tt.from, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(auditSeqs(got.Records)) != fmt.Sprint(tt.want) || got.Latest != tt.latest || got.ScannedTo != tt.scanned {
				t.Errorf("AuditSearch = %v latest %d scanned %d; want %v latest %d scanned %d",
					auditSeqs(got.Records), got.Latest, got.ScannedTo, tt.want, tt.latest, tt.scanned)
			}
		})
	}
	for name, tt := range map[string]struct {
		filter audit.Filter
		limit  int
	}{
		"a star inside": {audit.Filter{Actions: []string{"a*b"}}, 10},
		"no limit":      {notifications, 0},
		"a limit over":  {notifications, 1001},
	} {
		if _, err := f.iam.AuditSearch(ctx, f.root, tt.filter, false, 0, tt.limit); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.iam.AuditSearch(ctx, outsider, notifications, false, 0, 10); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("a reader: %v", err)
	}
	tampered := auditTrailOf(t, 60, every)
	tampered.store.Tamper(all[1], func(r *audit.Record) { r.Resource = "arn:cactusfs:admin:::target/other" })
	for _, desc := range []bool{false, true} {
		if _, err := tampered.iam.AuditSearch(ctx, tampered.root, notifications, desc, 0, 10); !errors.Is(err, domain.ErrIntegrity) {
			t.Errorf("a tampered trail read with desc %v: %v", desc, err)
		}
	}
}

// TestAuditSearchIsBounded: a reading looks at no more than audit.MaxScan
// records and says where it stopped, from which the next goes on; at the
// end of the trail it says nothing.
func TestAuditSearchIsBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := audit.MaxScan + 500
	f := auditTrailOf(t, n, func(i int) string {
		if i == n || i == 3 {
			return "notification:Failed"
		}
		return "admin:PutTarget"
	})
	latest, err := f.store.LatestAuditSequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	filter := audit.Filter{Actions: []string{"notification:Failed"}}
	first, err := f.iam.AuditSearch(ctx, f.root, filter, false, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(auditSeqs(first.Records)) != "[3]" || first.ScannedTo != audit.MaxScan {
		t.Fatalf("the first reading = %v, scanned to %d", auditSeqs(first.Records), first.ScannedTo)
	}
	next, err := f.iam.AuditSearch(ctx, f.root, filter, false, first.ScannedTo, 10)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(auditSeqs(next.Records)) != fmt.Sprint([]uint64{uint64(n)}) || next.ScannedTo != 0 {
		t.Errorf("the reading on = %v, scanned to %d", auditSeqs(next.Records), next.ScannedTo)
	}
	newest, err := f.iam.AuditSearch(ctx, f.root, filter, true, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(auditSeqs(newest.Records)) != fmt.Sprint([]uint64{uint64(n)}) || newest.ScannedTo != latest-audit.MaxScan+1 {
		t.Fatalf("the newest reading = %v, scanned to %d (latest %d)", auditSeqs(newest.Records), newest.ScannedTo, latest)
	}
	older, err := f.iam.AuditSearch(ctx, f.root, filter, true, newest.ScannedTo, 10)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(auditSeqs(older.Records)) != "[3]" || older.ScannedTo != 0 {
		t.Errorf("the reading below = %v, scanned to %d", auditSeqs(older.Records), older.ScannedTo)
	}
	// An empty filter is a reading of every record all the same.
	if got, err := f.iam.AuditSearch(ctx, f.root, audit.Filter{}, false, 0, 5); err != nil || len(got.Records) != 6 {
		t.Errorf("an empty filter = %d records, %v", len(got.Records), err)
	}
}

func reversed(s []uint64) []uint64 {
	out := make([]uint64, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}

func filterSeq(s []uint64, keep func(uint64) bool) []uint64 {
	out := []uint64{}
	for _, v := range s {
		if keep(v) {
			out = append(out, v)
		}
	}
	return out
}
