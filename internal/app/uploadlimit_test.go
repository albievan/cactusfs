package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Upload limits (PLAN AM.5, ADR-0046): what bounds the size of one object a
// principal uploads is decided by ObjectService alone, on every path that
// stores bytes.

// limitFixture is the object use cases over two buckets, "b" and "dst", with
// the identities that say who is held to what: ann of a limit of her own,
// ben of none - the default.
type limitFixture struct {
	*fixture
	limits *porttest.MemIAM
	// auditor writes to the trail of limits.
	auditor *app.Auditor
}

// The limits of the tests: the default, and ann's above it. Both lie
// between two and three parts of object.MinPartSize.
const (
	limitDefault = 2*object.MinPartSize + 1000
	limitAnn     = 3*object.MinPartSize - 1000
)

func newLimitFixture(t *testing.T) *limitFixture {
	t.Helper()
	f := newFixture(t)
	f.createBucket(t, "b")
	f.createBucket(t, "dst")
	limits := porttest.NewMemIAM()
	ctx := t.Context()
	for _, u := range []iam.User{
		{Name: "ann", MaxUploadBytes: limitAnn, CreatedAt: testNow},
		{Name: "ben", CreatedAt: testNow},
	} {
		if err := limits.PutUser(ctx, u, true, audit.Record{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := limits.PutUploadSettings(ctx, object.UploadSettings{DefaultMaxBytes: limitDefault}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	auditor := app.NewAuditor(limits, f.clock, slog.New(slog.NewJSONHandler(f.logs, nil)))
	f.objects = f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) {
		cfg.UploadLimits, cfg.Authz, cfg.Auditor = limits, allowEverything{}, auditor
	})
	return &limitFixture{fixture: f, limits: limits, auditor: auditor}
}

// withAuthorizer gives the fixture's object service the authorizer of a
// node, over the fixture's trail: a principal without a policy is refused,
// and the refusal audited.
func (f *limitFixture) withAuthorizer(t *testing.T) {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(f.logs, nil))
	authz := app.NewAuthorizer(logger, f.clock, f.auditor)
	f.objects = f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) {
		cfg.UploadLimits, cfg.Authz, cfg.Auditor = f.limits, authz, f.auditor
	})
}

// denied returns the denials of action in the trail, everything queued
// written first.
func (f *limitFixture) denied(t *testing.T, action iam.Action) []audit.Record {
	t.Helper()
	f.auditor.Flush(t.Context())
	records, err := f.limits.ListAudit(t.Context(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Record
	for _, r := range records {
		if r.Action == string(action) && r.Outcome == audit.Denied {
			out = append(out, r)
		}
	}
	return out
}

// deniedAsNotCurrent fails the test unless the trail holds exactly one
// denial of action for a user who is gone or was made again.
func (f *limitFixture) deniedAsNotCurrent(t *testing.T, action iam.Action, user string) {
	t.Helper()
	records := f.denied(t, action)
	if len(records) != 1 || records[0].Details["reason"] != "UserNotCurrent" || records[0].Actor != "user/"+user {
		t.Errorf("the denials of %s in the trail: %+v; want one of user/%s, UserNotCurrent", action, records, user)
	}
}

// allowEverything is an authorizer that allows every request, of whoever:
// the limits are what is tested, not who may write.
type allowEverything struct{}

func (allowEverything) Authorize(context.Context, iam.Request) error       { return nil }
func (allowEverything) Allowed(context.Context, iam.Request) (bool, error) { return true, nil }

// Principals of the tests of limits; the authorizer of a limitFixture
// allows them everything.
var (
	limitedAnn     = iam.Principal{AccessKeyID: "AK", User: "ann", UserCreatedAt: testNow}
	limitedBen     = iam.Principal{AccessKeyID: "BK", User: "ben", UserCreatedAt: testNow}
	limitedGone    = iam.Principal{AccessKeyID: "GK", User: "gone", UserCreatedAt: testNow}
	limitedReborn  = iam.Principal{AccessKeyID: "AK", User: "ann", UserCreatedAt: testNow.Add(-time.Hour)}
	limitedNode    = iam.Principal{NodeID: "node-2"}
	limitedService = iam.Principal{Service: iam.ServiceReplication}
)

// unreadBody is a body that fails the test when it is read: a refusal of a
// declared size comes before any byte.
type unreadBody struct{ t *testing.T }

func (u unreadBody) Read([]byte) (int, error) {
	u.t.Error("the body of an upload refused for its declared size was read")
	return 0, io.ErrUnexpectedEOF
}

// putAs stores data at b/key as principal, with the size declared or not
// (-1).
func (f *limitFixture) putAs(p iam.Principal, key string, data []byte, declared bool) (object.Version, error) {
	size := int64(-1)
	if declared {
		size = int64(len(data))
	}
	return f.objects.Put(context.Background(), p, app.PutInput{
		Bucket: "b", Key: key, Body: bytes.NewReader(data), Size: size,
		Verify: func() (string, error) { return partTag(data), nil },
	})
}

// partAs uploads part number of u as principal.
func (f *limitFixture) partAs(p iam.Principal, u object.Upload, number int, data []byte, declared bool) (object.Part, error) {
	size := int64(-1)
	if declared {
		size = int64(len(data))
	}
	return f.objects.UploadPart(context.Background(), p, app.UploadPartInput{
		Bucket: u.Bucket, Key: u.Key, UploadID: u.ID, Number: number, Body: bytes.NewReader(data), Size: size,
		Verify: func() (string, error) { return partTag(data), nil },
	})
}

// uploadAs begins an upload of b/key as principal.
func (f *limitFixture) uploadAs(t *testing.T, p iam.Principal, key string) object.Upload {
	t.Helper()
	u, err := f.objects.CreateUpload(context.Background(), p, app.CreateUploadInput{Bucket: "b", Key: key})
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	return u
}

// completeAs completes u with parts as principal.
func (f *limitFixture) completeAs(p iam.Principal, u object.Upload, parts ...object.Part) (object.Version, error) {
	return f.objects.CompleteUpload(context.Background(), p, app.CompleteUploadInput{
		Bucket: u.Bucket, Key: u.Key, UploadID: u.ID, Parts: listed(parts...), ETag: "etag-of-the-parts",
	})
}

// committed reports whether b/key has a version.
func (f *limitFixture) committed(t *testing.T, bucketName, key string) bool {
	t.Helper()
	_, err := f.meta.GetObject(context.Background(), bucketName, key)
	if err != nil && !errors.Is(err, domain.ErrObjectNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// tooLarge reports whether err is the refusal of an upload for its size,
// with the limit given.
func tooLarge(err error, limit int64) bool {
	var refused *object.TooLargeError
	return errors.As(err, &refused) && refused.Limit == limit && errors.Is(err, domain.ErrEntityTooLarge)
}

// TestUploadLimitOnEveryPath: each path that stores bytes holds the
// principal to their limit - their own, or the default - refusing a
// declared size before a byte is read, cutting a stream of no declared size
// at the limit, and committing nothing over it.
func TestUploadLimitOnEveryPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(t *testing.T, f *limitFixture) error
		// limit is the limit the refusal names; 0 when it succeeds.
		limit int64
		// key is what must not be committed in b when it is refused, or
		// must be when it is not.
		key string
	}{
		{name: "a put at the default", key: "k", run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedBen, "k", randomBytes(t, limitDefault), true)
			return err
		}},
		{name: "a put over the default, declared", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.objects.Put(t.Context(), limitedBen, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitDefault + 1})
			return err
		}},
		{name: "a put over the default, streamed", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedBen, "k", randomBytes(t, limitDefault+1), false)
			return err
		}},
		{name: "a put at the default, streamed", key: "k", run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedBen, "k", randomBytes(t, limitDefault), false)
			return err
		}},
		{name: "a limit above the default", key: "k", run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedAnn, "k", randomBytes(t, limitDefault+1), true)
			return err
		}},
		{name: "over a limit above the default", key: "k", limit: limitAnn, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.objects.Put(t.Context(), limitedAnn, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitAnn + 1})
			return err
		}},
		{name: "a limit below the default", key: "k", limit: 10, run: func(t *testing.T, f *limitFixture) error {
			f.setLimit(t, "ben", 10)
			_, err := f.putAs(limitedBen, "k", randomBytes(t, 11), false)
			return err
		}},
		{name: "an API key acts as its owner", key: "k", limit: limitAnn, run: func(t *testing.T, f *limitFixture) error {
			key := limitedAnn
			key.Boundary = &iam.Document{Version: iam.PolicyVersion}
			_, err := f.objects.Put(t.Context(), key, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitAnn + 1})
			return err
		}},
		{name: "root is held to the default", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(porttest.Root(), "k", randomBytes(t, limitDefault+1), true)
			return err
		}},
		{name: "a node is held to the default", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.objects.Put(t.Context(), limitedNode, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitDefault + 1})
			return err
		}},
		{name: "a service is held to the default", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.objects.Put(t.Context(), limitedService, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitDefault + 1})
			return err
		}},
		{name: "a user who is gone", key: "k", limit: -1, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedGone, "k", []byte("x"), true)
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a put of a user who is gone = %v, want %v", err, domain.ErrAccessDenied)
			}
			// A denial: audited as one.
			f.deniedAsNotCurrent(t, iam.ActionPutObject, "gone")
			return err
		}},
		{name: "a user of another time of creation", key: "k", limit: -1, run: func(t *testing.T, f *limitFixture) error {
			_, err := f.putAs(limitedReborn, "k", []byte("x"), true)
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a put of another ann = %v, want %v", err, domain.ErrAccessDenied)
			}
			f.deniedAsNotCurrent(t, iam.ActionPutObject, "ann")
			return err
		}},
		{name: "a part of a user who is gone", key: "k", limit: -1, run: func(t *testing.T, f *limitFixture) error {
			u := f.uploadAs(t, limitedBen, "k")
			_, err := f.partAs(limitedGone, u, 1, []byte("x"), true)
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a part of a user who is gone = %v, want %v", err, domain.ErrAccessDenied)
			}
			f.deniedAsNotCurrent(t, iam.ActionPutObject, "gone")
			return err
		}},
		{name: "authorized first: a put over the limit by whom may not", key: "k", limit: -1, run: func(t *testing.T, f *limitFixture) error {
			f.withAuthorizer(t)
			_, err := f.objects.Put(t.Context(), limitedBen, app.PutInput{Bucket: "b", Key: "k", Body: unreadBody{t}, Size: limitDefault + 1})
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a put over the limit by ben without a policy = %v, want %v before the size", err, domain.ErrAccessDenied)
			}
			if records := f.denied(t, iam.ActionPutObject); len(records) != 1 || records[0].Actor != "user/ben" {
				t.Errorf("the denials of s3:PutObject: %+v; want ben's", records)
			}
			return err
		}},
		{name: "authorized first: a part over the limit by whom may not", key: "k", limit: -1, run: func(t *testing.T, f *limitFixture) error {
			u := f.uploadAs(t, limitedBen, "k")
			f.withAuthorizer(t)
			_, err := f.objects.UploadPart(t.Context(), limitedBen, app.UploadPartInput{Bucket: "b", Key: "k", UploadID: u.ID, Number: 1, Body: unreadBody{t}, Size: limitDefault + 1})
			if !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("a part over the limit by ben without a policy = %v, want %v before the size", err, domain.ErrAccessDenied)
			}
			if records := f.denied(t, iam.ActionPutObject); len(records) != 1 || records[0].Actor != "user/ben" {
				t.Errorf("the denials of s3:PutObject: %+v; want ben's", records)
			}
			return err
		}},
		{name: "a part over the limit", key: "k", limit: 10, run: func(t *testing.T, f *limitFixture) error {
			f.setLimit(t, "ben", 10)
			u := f.uploadAs(t, limitedBen, "k")
			if _, err := f.partAs(limitedBen, u, 1, randomBytes(t, 11), false); !tooLarge(err, 10) {
				t.Errorf("a streamed part over the limit = %v", err)
			}
			_, err := f.objects.UploadPart(t.Context(), limitedBen, app.UploadPartInput{Bucket: "b", Key: "k", UploadID: u.ID, Number: 1, Body: unreadBody{t}, Size: 11})
			return err
		}},
		{name: "the running total of an upload", key: "k", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			u := f.uploadAs(t, limitedBen, "k")
			for n := 1; n <= 2; n++ {
				if _, err := f.partAs(limitedBen, u, n, randomBytes(t, object.MinPartSize), true); err != nil {
					t.Fatal(err)
				}
			}
			// A part that replaces one counts what it adds, less the one it
			// replaces.
			if _, err := f.partAs(limitedBen, u, 2, randomBytes(t, object.MinPartSize+1000), true); err != nil {
				t.Errorf("a part replaced within the limit = %v", err)
			}
			if _, err := f.partAs(limitedBen, u, 3, randomBytes(t, 1), false); !tooLarge(err, limitDefault) {
				t.Errorf("a streamed part past the running total = %v", err)
			}
			if total, err := f.meta.PartsSize(t.Context(), "b", "k", u.ID); err != nil || total != limitDefault {
				t.Errorf("the parts hold %d bytes, %v", total, err)
			}
			_, err := f.objects.UploadPart(t.Context(), limitedBen, app.UploadPartInput{Bucket: "b", Key: "k", UploadID: u.ID, Number: 3, Body: unreadBody{t}, Size: 1})
			return err
		}},
		{name: "a completion over the limit of now", key: "k", limit: object.MinPartSize, run: func(t *testing.T, f *limitFixture) error {
			u := f.uploadAs(t, limitedBen, "k")
			first, err := f.partAs(limitedBen, u, 1, randomBytes(t, object.MinPartSize), true)
			if err != nil {
				t.Fatal(err)
			}
			second, err := f.partAs(limitedBen, u, 2, []byte("tail"), true)
			if err != nil {
				t.Fatal(err)
			}
			f.setDefault(t, object.MinPartSize)
			_, err = f.completeAs(limitedBen, u, first, second)
			// The upload is kept, for the client to abort.
			if _, getErr := f.meta.GetUpload(t.Context(), "b", "k", u.ID); getErr != nil {
				t.Errorf("the upload refused at completion is gone: %v", getErr)
			}
			return err
		}},
		{name: "a completion within the limit", key: "k", run: func(t *testing.T, f *limitFixture) error {
			u := f.uploadAs(t, limitedAnn, "k")
			var parts []object.Part
			for n, size := range []int{object.MinPartSize, object.MinPartSize, 2000} {
				part, err := f.partAs(limitedAnn, u, n+1, randomBytes(t, size), true)
				if err != nil {
					t.Fatal(err)
				}
				parts = append(parts, part)
			}
			_, err := f.completeAs(limitedAnn, u, parts...)
			return err
		}},
		{name: "a copy over the limit", key: "copy", limit: limitDefault, run: func(t *testing.T, f *limitFixture) error {
			f.sourceOf(t, limitDefault+1)
			_, err := f.objects.Copy(t.Context(), limitedBen, app.CopyInput{
				Source: app.GetInput{Bucket: "b", Key: "src"}, Destination: app.PutInput{Bucket: "b", Key: "copy"}, Digest: tagged,
			})
			return err
		}},
		{name: "a copy within the limit", key: "copy", run: func(t *testing.T, f *limitFixture) error {
			f.sourceOf(t, limitDefault+1)
			_, err := f.objects.Copy(t.Context(), limitedAnn, app.CopyInput{
				Source: app.GetInput{Bucket: "b", Key: "src"}, Destination: app.PutInput{Bucket: "b", Key: "copy"}, Digest: tagged,
			})
			return err
		}},
		{name: "a part copied over the limit", key: "k", limit: 10, run: func(t *testing.T, f *limitFixture) error {
			f.sourceOf(t, 11)
			f.setLimit(t, "ben", 10)
			u := f.uploadAs(t, limitedBen, "k")
			_, err := f.objects.CopyPart(t.Context(), limitedBen, app.CopyPartInput{
				Source: app.GetInput{Bucket: "b", Key: "src"}, Part: app.UploadPartInput{Bucket: "b", Key: "k", UploadID: u.ID, Number: 1}, Digest: tagged,
			})
			if total, sizeErr := f.meta.PartsSize(t.Context(), "b", "k", u.ID); sizeErr != nil || total != 0 {
				t.Errorf("the refused copy left %d bytes of parts, %v", total, sizeErr)
			}
			return err
		}},
		{name: "below level 13 the limits of S3 hold", key: "k", run: func(t *testing.T, f *limitFixture) error {
			below := porttest.NewMemIAM()
			below.IAMLevel = ports.Level12
			if err := below.PutUser(t.Context(), iam.User{Name: "ben", CreatedAt: testNow}, true, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			f.objects = f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.UploadLimits, cfg.Authz = below, allowEverything{} })
			_, err := f.putAs(limitedBen, "k", randomBytes(t, limitDefault+1), false)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newLimitFixture(t)
			err := tt.run(t, f)
			switch {
			case tt.limit == 0 && err != nil:
				t.Fatalf("= %v, want it stored", err)
			case tt.limit > 0 && !tooLarge(err, tt.limit):
				t.Fatalf("= %v, want a refusal for size at %d", err, tt.limit)
			}
			if got := f.committed(t, "b", tt.key); got != (tt.limit == 0) {
				t.Errorf("b/%s committed: %v", tt.key, got)
			}
			if tt.limit != 0 {
				f.noOrphans(t)
			}
		})
	}
}

// setLimit gives a user a limit of their own.
func (f *limitFixture) setLimit(t *testing.T, name string, limit int64) {
	t.Helper()
	u, err := f.limits.GetUser(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	u.MaxUploadBytes = limit
	if err := f.limits.PutUser(t.Context(), u, false, audit.Record{}); err != nil {
		t.Fatal(err)
	}
}

// setDefault changes the default.
func (f *limitFixture) setDefault(t *testing.T, limit int64) {
	t.Helper()
	if err := f.limits.PutUploadSettings(t.Context(), object.UploadSettings{DefaultMaxBytes: limit}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
}

// sourceOf puts b/src of size bytes, as root under the built-in default.
func (f *limitFixture) sourceOf(t *testing.T, size int) {
	t.Helper()
	f.setDefault(t, object.MaxMultipartSize)
	if _, err := f.putAs(porttest.Root(), "src", randomBytes(t, size), true); err != nil {
		t.Fatal(err)
	}
	f.setDefault(t, limitDefault)
}

// noOrphans fails the test when data that is neither referenced nor being
// written is left pinned: what a refused write wrote is the collector's.
func (f *limitFixture) noOrphans(t *testing.T) {
	t.Helper()
	for _, d := range f.drives {
		for _, id := range d.IDs() {
			referenced, err := f.meta.IsDataReferenced(t.Context(), id.DataID)
			if err != nil {
				t.Fatal(err)
			}
			if !referenced && f.objects.InFlight(id.DataID) {
				t.Errorf("data %s of a refused write is still pinned: the collector would never take it", id.DataID)
			}
		}
	}
}

// TestNoObjectOverTheLimitIsCommitted is a property: for random sizes
// around a random limit, a put - declared or streamed - and a multipart
// upload commit an object only when its size is within the limit.
func TestNoObjectOverTheLimitIsCommitted(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	r := &draws{seed: 46}
	for i := range 40 {
		limit := 1 + int64(r.IntN(4096))
		f.setLimit(t, "ben", limit)
		size := max(limit+int64(r.IntN(9))-4, 0)
		key := "k" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		declared := r.IntN(2) == 0
		v, err := f.putAs(limitedBen, key, randomBytes(t, int(size)), declared)
		switch {
		case size <= limit && (err != nil || v.Size != size):
			t.Errorf("limit %d, size %d (declared %v): %+v, %v", limit, size, declared, v, err)
		case size > limit && !tooLarge(err, limit):
			t.Errorf("limit %d, size %d (declared %v): %v, want a refusal", limit, size, declared, err)
		}
		if got := f.committed(t, "b", key); got != (size <= limit) {
			t.Errorf("limit %d, size %d: committed %v", limit, size, got)
		}
	}
	// A multipart upload: a first part of the least size a part may have
	// and a last of a random size, the limit around their sum. Whether a
	// part or the completion refuses it, an object is committed only when
	// it is within the limit.
	for i := range 6 {
		limit := object.MinPartSize + 1 + int64(r.IntN(2000))
		f.setLimit(t, "ben", limit)
		last := int64(r.IntN(2000))
		key := "m" + string(rune('a'+i))
		u := f.uploadAs(t, limitedBen, key)
		var parts []object.Part
		for n, size := range []int64{object.MinPartSize, last} {
			part, err := f.partAs(limitedBen, u, n+1, randomBytes(t, int(size)), r.IntN(2) == 0)
			if err != nil {
				if !tooLarge(err, limit) {
					t.Errorf("limit %d, part %d of %d bytes: %v", limit, n+1, size, err)
				}
				break
			}
			parts = append(parts, part)
		}
		// The parts that were stored are listed: the first alone, when
		// the last was refused, makes an object within the limit.
		var total int64
		for _, part := range parts {
			total += part.Size
		}
		if len(parts) == 1 && object.MinPartSize+last <= limit {
			t.Errorf("limit %d: a last part of %d bytes within it was refused", limit, last)
		}
		// Within the limit of the parts, the completion is judged by the
		// limit of now: lowered by a byte under the total, it refuses.
		if i%2 == 1 && total <= limit {
			f.setLimit(t, "ben", total-1)
			limit = total - 1
		}
		_, err := f.completeAs(limitedBen, u, parts...)
		switch {
		case total <= limit && err != nil:
			t.Errorf("limit %d, %d bytes in parts: %v", limit, total, err)
		case total > limit && !tooLarge(err, limit):
			t.Errorf("limit %d, %d bytes in parts: %v, want a refusal for size", limit, total, err)
		}
		if got := f.committed(t, "b", key); got != (total <= limit) {
			t.Errorf("limit %d, %d bytes in parts: committed %v", limit, total, got)
		}
	}
}

// TestAReplicaIsHeldToItsUsersLimit: a copy sent by another deployment is
// written by the user whose key it was sent with - the replication user -
// and held to that user's limit, as any upload of theirs (ADR-0046, open
// question 86): over it the copy is refused before a byte is read, and
// nothing is committed; within it the copy is made.
func TestAReplicaIsHeldToItsUsersLimit(t *testing.T) {
	t.Parallel()
	f := newReplicaFixture(t)
	limits := porttest.NewMemIAM()
	p := replicator()
	if err := limits.PutUser(t.Context(), iam.User{Name: p.User, MaxUploadBytes: 10}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	f.objects = f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.Auditor, cfg.UploadLimits = f.auditor, limits })
	over := randomBytes(t, 11)
	if _, err := f.putCopy(p, "b", "over", over, copyOf(t, 1, partTag(over)), nil); !tooLarge(err, 10) {
		t.Errorf("a copy over its user's limit = %v, want a refusal for size", err)
	}
	if versions := f.versionsOf(t, "b", "over"); len(versions) != 0 {
		t.Errorf("a refused copy was committed: %+v", versions)
	}
	within := randomBytes(t, 10)
	if _, err := f.putCopy(p, "b", "within", within, copyOf(t, 2, partTag(within)), nil); err != nil {
		t.Errorf("a copy within its user's limit = %v", err)
	}
}

// TestTheUploadLimitIsTold: what the console is told of the caller's limit
// is the limit an upload of theirs is held to.
func TestTheUploadLimitIsTold(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	tests := []struct {
		name    string
		p       iam.Principal
		want    int64
		wantErr error
	}{
		{name: "a user's own limit", p: limitedAnn, want: limitAnn},
		{name: "a user held to the default", p: limitedBen, want: limitDefault},
		{name: "root", p: porttest.Root(), want: limitDefault},
		{name: "a node", p: limitedNode, want: limitDefault},
		{name: "a user who is gone", p: limitedGone, wantErr: domain.ErrAccessDenied},
		{name: "a user made again", p: limitedReborn, wantErr: domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		got, err := f.objects.UploadLimit(t.Context(), tt.p)
		if tt.wantErr != nil && !errors.Is(err, tt.wantErr) || tt.wantErr == nil && (err != nil || got != tt.want) {
			t.Errorf("%s: %d, %v; want %d, %v", tt.name, got, err, tt.want, tt.wantErr)
		}
	}
}
