package porttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema11 is everything the contract of entry schema 11 exercises: the
// metadata ports and what ADR-0043 and ADR-0044 added to them.
type Schema11 interface {
	Metadata
	ports.SubBucketStore
	ports.BucketAccessReader
	ports.Outbox
	Leveled
}

// SampleTransformations returns transformations of a bucket that can be
// kept: Albie's example (an item of 6 digits, a sequence of 1, an
// extension), copying into the bucket target.
func SampleTransformations(target string) bucket.Transformations {
	return bucket.Transformations{
		Version: bucket.TransformationsVersion,
		Owner: activity.Initiator{
			User: "alice", UserCreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), AccessKeyID: "AKIAALICE", Via: activity.ViaAPIKey,
		},
		SetAt: time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC),
		Rules: []bucket.TransformRule{{
			ID: "0123456789abcdef0123456789abcdef", Label: "Items by number", Enabled: true, Prefix: "incoming/",
			Pattern: bucket.NamePattern{
				ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired,
			},
			TargetBucket: target,
		}},
	}
}

// mustDocument is the canonical document of SampleTransformations.
func mustDocument(t *testing.T, target string) []byte {
	t.Helper()
	document, err := SampleTransformations(target).Document()
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// Schema11Contract is the behaviour every store of entry schema 11 must
// have. open returns a new, empty store every member of whose cluster knows
// entry schema 11.
func Schema11Contract(t *testing.T, open func(t *testing.T) Schema11) {
	t.Helper()
	ctx := context.Background()
	noAudit := audit.Record{}

	withBucket := func(t *testing.T, names ...string) Schema11 {
		t.Helper()
		s := open(t)
		for _, name := range names {
			if err := s.CreateBucket(ctx, bucket.Bucket{Name: name, CreatedAt: contractTime}); err != nil {
				t.Fatalf("CreateBucket %s: %v", name, err)
			}
		}
		return s
	}
	names := func(subs []bucket.SubBucket) []string {
		out := make([]string, len(subs))
		for i, sub := range subs {
			out[i] = sub.Name
		}
		return out
	}

	t.Run("a bucket has any number of sub-buckets", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b")
		const many = 3 * bucket.MaxSubBuckets
		for i := range many {
			if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: fmt.Sprintf("sub-%03d", i), CreatedAt: contractTime}, noAudit); err != nil {
				t.Fatalf("sub-bucket %d: %v", i+1, err)
			}
		}
		// It exists, and that is said: the creation is decided where it
		// is applied, against what is there.
		if err := s.CreateSubBucket(ctx, "b", bucket.SubBucket{Name: "sub-000", CreatedAt: contractTime}, noAudit); !errors.Is(err, domain.ErrSubBucketExists) {
			t.Errorf("a second creation of sub-000 = %v, want %v", err, domain.ErrSubBucketExists)
		}
		if listed, err := s.ListSubBuckets(ctx, "b"); err != nil || len(listed) != many {
			t.Errorf("ListSubBuckets holds %d, %v; want %d", len(listed), err, many)
		}
	})

	t.Run("sub-buckets are listed in pages", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b", "empty")
		var all []string
		for i := range 25 {
			all = append(all, fmt.Sprintf("sub-%02d", i))
		}
		all = append([]string{"another"}, all...)
		for _, name := range all {
			if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: name, CreatedAt: contractTime}, noAudit); err != nil {
				t.Fatal(err)
			}
		}
		// Every page of 7, one after the other, is the whole list.
		var walked []string
		after := ""
		for pages := 0; ; pages++ {
			if pages > len(all) {
				t.Fatal("the pages do not end")
			}
			page, next, err := s.ListSubBucketsPage(ctx, "b", "", after, "", 7)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) > 7 {
				t.Fatalf("a page of 7 holds %d", len(page))
			}
			walked = append(walked, names(page)...)
			if next == "" {
				break
			}
			if next != page[len(page)-1].Name {
				t.Fatalf("next = %q, the last of the page is %q", next, page[len(page)-1].Name)
			}
			after = next
		}
		if !reflect.DeepEqual(walked, all) {
			t.Errorf("the pages hold %v, want %v", walked, all)
		}
		listed, err := s.ListSubBuckets(ctx, "b")
		if err != nil || !reflect.DeepEqual(names(listed), all) {
			t.Errorf("ListSubBuckets = %v, %v", names(listed), err)
		}
		tests := map[string]struct {
			after, prefix string
			limit         int
			want          []string
			next          string
		}{
			"a page of 1":                 {limit: 1, want: []string{"another"}, next: "another"},
			"a page of everything":        {limit: ports.MaxSubBucketPage, want: all},
			"a page exactly as long":      {after: "sub-19", limit: 5, want: all[21:]},
			"after the last":              {after: "sub-24", limit: 10},
			"after every name":            {after: "zzz", limit: 10},
			"after a name that is none":   {after: "sub-055", limit: 2, want: []string{"sub-06", "sub-07"}, next: "sub-07"},
			"by a prefix":                 {prefix: "sub-1", limit: 1000, want: all[11:21]},
			"by a prefix, in pages":       {prefix: "sub-1", limit: 4, want: all[11:15], next: "sub-13"},
			"by a prefix, after a name":   {after: "sub-13", prefix: "sub-1", limit: 4, want: all[15:19], next: "sub-17"},
			"by a prefix, to its end":     {after: "sub-17", prefix: "sub-1", limit: 4, want: all[19:21]},
			"by a prefix nothing has":     {prefix: "zz", limit: 10},
			"by a prefix that is a name":  {prefix: "another", limit: 10, want: []string{"another"}},
			"by a prefix, after its last": {after: "sub-19", prefix: "sub-1", limit: 10},
		}
		for name, tt := range tests {
			page, next, err := s.ListSubBucketsPage(ctx, "b", "", tt.after, tt.prefix, tt.limit)
			if err != nil || !reflect.DeepEqual(names(page), append([]string{}, tt.want...)) || next != tt.next {
				t.Errorf("%s: ListSubBucketsPage = %v, %q, %v; want %v, %q", name, names(page), next, err, tt.want, tt.next)
			}
		}
		if page, next, err := s.ListSubBucketsPage(ctx, "empty", "", "", "", 10); err != nil || len(page) != 0 || next != "" {
			t.Errorf("a page of a bucket without sub-buckets = %v, %q, %v", page, next, err)
		}
		for _, limit := range []int{0, -1, ports.MaxSubBucketPage + 1} {
			if _, _, err := s.ListSubBucketsPage(ctx, "b", "", "", "", limit); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a page of %d = %v, want %v", limit, err, domain.ErrInvalidArgument)
			}
		}
		if _, _, err := s.ListSubBucketsPage(ctx, "missing", "", "", "", 10); !errors.Is(err, domain.ErrBucketNotFound) {
			t.Errorf("a page of a bucket that is not = %v, want %v", err, domain.ErrBucketNotFound)
		}
		// What a page holds is the caller's.
		if err := s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: "another", Policy: []byte("{}")}, noAudit); err != nil {
			t.Fatal(err)
		}
		page, _, err := s.ListSubBucketsPage(ctx, "b", "", "", "", 1)
		if err != nil || len(page) != 1 || string(page[0].Policy) != "{}" {
			t.Fatalf("the first page = %+v, %v", page, err)
		}
		page[0].Policy[0] = 'x'
		if again, _, err := s.ListSubBucketsPage(ctx, "b", "", "", "", 1); err != nil || string(again[0].Policy) != "{}" {
			t.Errorf("the policy after the caller changed its copy = %+v, %v", again, err)
		}
	})

	t.Run("the access of one sub-bucket is read with its bucket's policy", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "b", "plain")
		policy := []byte(`{"Version":"2012-10-17"}`)
		if err := s.SetBucketConfig(ctx, "b", bucket.ConfigPolicy, policy); err != nil {
			t.Fatal(err)
		}
		for i := range 2 * bucket.MaxSubBuckets {
			sub := bucket.SubBucket{Name: fmt.Sprintf("sub-%02d", i), CreatedAt: contractTime}
			if i == 15 {
				sub.Policy = []byte(`{"deny":"15"}`)
			}
			if err := s.PutSubBucket(ctx, "b", sub, noAudit); err != nil {
				t.Fatal(err)
			}
		}
		access, err := s.GetSubBucketAccess(ctx, "b", "sub-15")
		if err != nil || !bytes.Equal(access.Policy, policy) || len(access.SubBuckets) != 1 ||
			access.SubBuckets[0].Name != "sub-15" || string(access.SubBuckets[0].Policy) != `{"deny":"15"}` ||
			!access.SubBuckets[0].CreatedAt.Equal(contractTime) {
			t.Fatalf("GetSubBucketAccess(sub-15) = %+v, %v", access, err)
		}
		// What was read is the caller's.
		access.Policy[0], access.SubBuckets[0].Policy[0] = 'x', 'x'
		if again, err := s.GetSubBucketAccess(ctx, "b", "sub-15"); err != nil || !bytes.Equal(again.Policy, policy) ||
			string(again.SubBuckets[0].Policy) != `{"deny":"15"}` {
			t.Errorf("after the caller changed its copy = %+v, %v", again, err)
		}
		for _, sub := range []string{"", "absent", "sub-1"} {
			if access, err := s.GetSubBucketAccess(ctx, "b", sub); err != nil || !bytes.Equal(access.Policy, policy) || len(access.SubBuckets) != 0 {
				t.Errorf("GetSubBucketAccess(%q) = %+v, %v; want the bucket's policy and no sub-bucket", sub, access, err)
			}
		}
		if access, err := s.GetSubBucketAccess(ctx, "plain", "sub-15"); err != nil || len(access.Policy) != 0 || len(access.SubBuckets) != 0 {
			t.Errorf("GetSubBucketAccess of a bucket of neither = %+v, %v", access, err)
		}
		if _, err := s.GetSubBucketAccess(ctx, "missing", "sub-15"); !errors.Is(err, domain.ErrBucketNotFound) {
			t.Errorf("GetSubBucketAccess of a bucket that is not = %v, want %v", err, domain.ErrBucketNotFound)
		}
		// GetBucketAccess still reads them all.
		if all, err := s.GetBucketAccess(ctx, "b"); err != nil || len(all.SubBuckets) != 2*bucket.MaxSubBuckets {
			t.Errorf("GetBucketAccess reads %d sub-buckets, %v", len(all.SubBuckets), err)
		}
	})

	t.Run("a put if absent is made only where the key holds no live object", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "plain", "kept")
		if err := s.SetBucketVersioning(ctx, "kept", bucket.VersioningEnabled); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"plain", "kept"} {
			first := SampleVersion(name, "item/a.jpg", 1)
			first.IfAbsent = true
			put, err := s.PutVersion(ctx, first)
			if err != nil {
				t.Fatalf("%s: the first put if absent = %v", name, err)
			}
			if put.Stored.IfAbsent {
				t.Errorf("%s: the condition is kept with the version", name)
			}
			second := SampleVersion(name, "item/a.jpg", 2)
			second.IfAbsent = true
			if _, err := s.PutVersion(ctx, second); !errors.Is(err, domain.ErrPreconditionFailed) {
				t.Errorf("%s: a put if absent over an object = %v, want %v", name, err, domain.ErrPreconditionFailed)
			}
			if current, err := s.GetObject(ctx, name, "item/a.jpg"); err != nil || current.VersionID != first.VersionID {
				t.Errorf("%s: after the refusal the object is %v, %v", name, current.VersionID, err)
			}
			// Without the condition a put replaces it, as always.
			second.IfAbsent = false
			if _, err := s.PutVersion(ctx, second); err != nil {
				t.Errorf("%s: a put = %v", name, err)
			}
			// Another key is another key.
			other := SampleVersion(name, "item/b.jpg", 3)
			other.IfAbsent = true
			if _, err := s.PutVersion(ctx, other); err != nil {
				t.Errorf("%s: a put if absent of another key = %v", name, err)
			}
		}
		// Under a delete marker the key holds no live object.
		if _, err := s.DeleteObject(ctx, "kept", "item/a.jpg", ports.DeleteOptions{MarkerID: sampleVersionID(9), At: contractTime}); err != nil {
			t.Fatal(err)
		}
		again := SampleVersion("kept", "item/a.jpg", 4)
		again.IfAbsent = true
		if _, err := s.PutVersion(ctx, again); err != nil {
			t.Errorf("a put if absent under a delete marker = %v", err)
		}
		// Where versions are suspended: a current null version is a live
		// object; a null delete marker newest over an older version is not.
		if err := s.SetBucketVersioning(ctx, "plain", bucket.VersioningEnabled); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBucketVersioning(ctx, "plain", bucket.VersioningSuspended); err != nil {
			t.Fatal(err)
		}
		null := SampleVersion("plain", "null/a.jpg", 10)
		if _, err := s.PutVersion(ctx, null); err != nil {
			t.Fatal(err)
		}
		overNull := SampleVersion("plain", "null/a.jpg", 11)
		overNull.IfAbsent = true
		if _, err := s.PutVersion(ctx, overNull); !errors.Is(err, domain.ErrPreconditionFailed) {
			t.Errorf("a put if absent over a current null version = %v, want %v", err, domain.ErrPreconditionFailed)
		}
		if err := s.SetBucketVersioning(ctx, "kept", bucket.VersioningSuspended); err != nil {
			t.Fatal(err)
		}
		// item/b.jpg of "kept" has a version of its own; a delete now
		// leaves a null delete marker newest over it.
		if _, err := s.DeleteObject(ctx, "kept", "item/b.jpg", ports.DeleteOptions{MarkerID: sampleVersionID(12), At: contractTime}); err != nil {
			t.Fatal(err)
		}
		underNullMarker := SampleVersion("kept", "item/b.jpg", 13)
		underNullMarker.IfAbsent = true
		if _, err := s.PutVersion(ctx, underNullMarker); err != nil {
			t.Errorf("a put if absent under a null delete marker = %v", err)
		}
		if _, err := s.PutVersion(ctx, func() object.Version {
			v := SampleVersion("missing", "item/a.jpg", 5)
			v.IfAbsent = true
			return v
		}()); !errors.Is(err, domain.ErrBucketNotFound) {
			t.Errorf("a put if absent into a bucket that is not = %v, want %v", err, domain.ErrBucketNotFound)
		}
	})

	t.Run("the transformations of a bucket are read from the outbox", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "photos", "items")
		if err := s.SetBucketVersioning(ctx, "photos", bucket.VersioningEnabled); err != nil {
			t.Fatal(err)
		}
		cursor := "t:photos"
		if _, _, err := s.ReadOutbox(ctx, cursor, delivery.Seq{}, 10); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("ReadOutbox of transformations that are not = %v, want %v", err, domain.ErrEntityNotFound)
		}
		// Before the document a put is for nobody.
		if _, err := s.PutVersion(ctx, SampleVersion("photos", "incoming/0231201.jpg", 1)); err != nil {
			t.Fatal(err)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, mustDocument(t, "items")); err != nil {
			t.Fatal(err)
		}
		cursorOf := func(name string) (delivery.Cursor, bool) {
			t.Helper()
			state, err := s.OutboxCursors(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range state.Cursors {
				if c.Target == name {
					return c, true
				}
			}
			return delivery.Cursor{}, false
		}
		if _, ok := cursorOf(cursor); !ok {
			t.Fatal("OutboxCursors does not hold the cursor of the transformations")
		}
		read := func() []delivery.Item {
			t.Helper()
			items, _, err := s.ReadOutbox(ctx, cursor, delivery.Seq{}, delivery.MaxOutboxRead)
			if err != nil {
				t.Fatal(err)
			}
			return items
		}
		if items := read(); len(items) != 0 {
			t.Errorf("the transformations are given what was put before them: %+v", items)
		}
		// A put, and the completion of an upload, of the bucket.
		if _, err := s.PutVersion(ctx, SampleVersion("photos", "incoming/0231231.jpg", 2)); err != nil {
			t.Fatal(err)
		}
		u := SampleUpload("photos", "incoming/0231241.jpg", 3)
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
		part := SamplePart(u, 1, 10, 1)
		if _, err := s.PutPart(ctx, u.Bucket, u.Key, u.ID, part); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteUpload(ctx, completionOf(u, 4, part)); err != nil {
			t.Fatal(err)
		}
		// Neither a delete marker, nor a change of tags, nor a put into
		// another bucket.
		if _, err := s.DeleteObject(ctx, "photos", "incoming/0231231.jpg", ports.DeleteOptions{MarkerID: sampleVersionID(5), At: contractTime}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetTags(ctx, "photos", "incoming/0231241.jpg", object.VersionRef{ID: sampleVersionID(4)}, map[string]string{"a": "b"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutVersion(ctx, SampleVersion("items", "023123/x.jpg", 6)); err != nil {
			t.Fatal(err)
		}
		items := read()
		if len(items) != 2 || items[0].Event != delivery.EventPut || items[0].Key != "incoming/0231231.jpg" ||
			items[1].Event != delivery.EventComplete || items[1].Key != "incoming/0231241.jpg" {
			t.Fatalf("the transformations are given %+v", items)
		}
		for _, item := range items {
			if !item.Transformed() || !reflect.DeepEqual(item.To, []delivery.Consumer{{Kind: delivery.ConsumerTransform, Target: "photos"}}) {
				t.Errorf("a row for the transformations is %+v", item)
			}
		}
		// Acknowledged as a target is, without results.
		if _, err := s.AckOutbox(ctx, cursor, items[1].Seq, 0, []delivery.Result{{Seq: items[1].Seq, Status: object.ReplicationCompleted}}, nil); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("an acknowledgement with results = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if _, err := s.AckOutbox(ctx, "t:items", items[1].Seq, 0, nil, nil); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("an acknowledgement of a bucket without transformations = %v, want %v", err, domain.ErrEntityNotFound)
		}
		if _, err := s.AckOutbox(ctx, cursor, delivery.Seq{Index: items[1].Seq.Index + 1000}, 0, nil, nil); err != nil {
			t.Fatal(err)
		}
		if c, _ := cursorOf(cursor); c.Acked != items[1].Seq {
			t.Errorf("an acknowledgement beyond the last row leaves the cursor at %v, want %v", c.Acked, items[1].Seq)
		}
		if state, err := s.OutboxCursors(ctx); err != nil || state.Rows != 0 {
			t.Errorf("after the only cursor passed every row the outbox holds %d, %v", state.Rows, err)
		}
		// Removed, the transformations take their cursor with them.
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := cursorOf(cursor); ok {
			t.Error("the cursor outlives the transformations")
		}
		if _, _, err := s.ReadOutbox(ctx, cursor, delivery.Seq{}, 10); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("ReadOutbox after the removal = %v, want %v", err, domain.ErrEntityNotFound)
		}
		// And so does a bucket that is deleted.
		if err := s.SetBucketConfig(ctx, "items", bucket.ConfigTransformations, mustDocument(t, "photos")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeleteObject(ctx, "items", "023123/x.jpg", ports.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteBucket(ctx, "items"); err != nil {
			t.Fatal(err)
		}
		if _, ok := cursorOf("t:items"); ok {
			t.Error("the cursor outlives its bucket")
		}
	})

	t.Run("a bucket has transformations in their canonical form", func(t *testing.T) {
		t.Parallel()
		s := withBucket(t, "photos", "items")
		document, err := SampleTransformations("items").Document()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, document); err != nil {
			t.Fatalf("SetBucketConfig(transformations) = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, document) {
			t.Errorf("GetBucketConfig(transformations) = %s, %v", got, err)
		}
		spaced := append([]byte(" "), document...)
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, spaced); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a document not in its canonical form = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, []byte(`{"version":5}`)); !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Errorf("a document of a version not known = %v, want %v", err, domain.ErrUnsupportedFormat)
		}
		// A rule into a sub-bucket is a document of version 2 (ADR-0045),
		// entry schema 12's: kept from level 12, and below it refused as
		// unavailable, the document there kept (Schema12Contract,
		// SubBucketsBelowLevel12Contract).
		v2 := sampleTransformationsInto(t, "items", "catalogue")
		if levelOf(t, s) >= ports.Level12 {
			if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v2); err != nil {
				t.Errorf("a document of version 2 at level 12 = %v", err)
			}
			if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, document); err != nil {
				t.Fatal(err)
			}
		} else if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, v2); !definitelyUnavailable(err) {
			t.Errorf("a document of version 2 below level 12 = %v, want a definite %v", err, domain.ErrUnavailable)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, document) {
			t.Errorf("after a document of version 2: %s, %v", got, err)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, []byte(`{"version":1}`)); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a document of no rules = %v, want %v", err, domain.ErrInvalidArgument)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || !bytes.Equal(got, document) {
			t.Errorf("after the refusals = %s, %v", got, err)
		}
		if err := s.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, nil); err != nil {
			t.Fatalf("removing the transformations = %v", err)
		}
		if got, err := s.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations); err != nil || len(got) != 0 {
			t.Errorf("after the removal = %s, %v", got, err)
		}
	})
}
