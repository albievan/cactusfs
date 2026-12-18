package s3api

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/httpdrain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Upload limits (PLAN AM.6, ADR-0046): whatever the operation, an upload
// over the caller's limit is S3's 400 EntityTooLarge, with the size and the
// limit when they are known, and counted as a refusal for the limit.

// setDefaultLimit sets the deployment's default upload limit.
func (s *testServer) setDefaultLimit(limit int64) {
	s.t.Helper()
	if err := s.iamStore.PutUploadSettings(s.t.Context(), object.UploadSettings{DefaultMaxBytes: limit}, audit.Record{}); err != nil {
		s.t.Fatal(err)
	}
}

// tooLargeOf is what an EntityTooLarge says: the size and the limit.
func (s *testServer) tooLargeOf(r reply) (proposed, allowed int64) {
	s.t.Helper()
	s.expectError(r, http.StatusBadRequest, "EntityTooLarge")
	var e errorResponse
	if err := xml.Unmarshal(r.body, &e); err != nil {
		s.t.Fatal(err)
	}
	return e.ProposedSize, e.MaxSizeAllowed
}

// TestAPutOverTheLimitIsRefusedBeforeItsBody: a PUT whose declared length
// is over the caller's limit is answered EntityTooLarge without "100
// Continue" and without a byte of its body read - the client that waits
// to be told never sends it - and nothing is stored.
func TestAPutOverTheLimitIsRefusedBeforeItsBody(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, "")
	s.createBucket("media")
	s.setDefaultLimit(1 << 20)
	size := httpdrain.DefaultBytes + 1<<20
	a := s.rawPut(t.Context(), rawPut{path: "/media/big", size: size, expect: true, withhold: true})
	if a.resp.StatusCode != http.StatusBadRequest || a.code != "EntityTooLarge" || a.continued {
		t.Errorf("= %d %s (continued %v), want 400 EntityTooLarge and no 100 Continue", a.resp.StatusCode, a.code, a.continued)
	}
	if _, err := s.meta.GetObject(t.Context(), "media", "big"); err == nil {
		t.Error("the refused object was stored")
	}
	if !s.seen.last().OverUploadLimit {
		t.Errorf("the refusal is not counted as one for the limit: %+v", s.seen.last())
	}
	// A body within the limit is stored, and is not counted.
	s.putObject("/media/small", make([]byte, 1<<20))
	if s.seen.last().OverUploadLimit {
		t.Error("an upload within the limit is counted as refused")
	}
	// The size and the limit, said in the error document.
	r := s.do(call{method: http.MethodPut, path: "/media/over", body: make([]byte, 1<<20+1)})
	if proposed, allowed := s.tooLargeOf(r); proposed != 1<<20+1 || allowed != 1<<20 {
		t.Errorf("ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
}

// TestMultipartAndCopiesAreHeldToTheLimit: a part over the limit, a part
// that takes the upload past it, a completion over the limit of now, a
// copy and a part copied over it are each EntityTooLarge, and nothing
// over the limit is committed.
func TestMultipartAndCopiesAreHeldToTheLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, "")
	s.createBucket("media")
	first, last := randomPart(t, object.MinPartSize), randomPart(t, 3000)
	s.putObject("/media/source", last)
	limit := int64(object.MinPartSize + 2000)
	s.setDefaultLimit(limit)

	// A part over the limit, and one that takes the upload past it.
	id := s.createUpload("/media/movie", nil)
	r := s.do(call{method: http.MethodPut, path: fmt.Sprintf("/media/movie?partNumber=1&uploadId=%s", id), body: randomPart(t, int(limit)+1)})
	if proposed, allowed := s.tooLargeOf(r); proposed != limit+1 || allowed != limit {
		t.Errorf("a part over the limit: ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
	firstTag := s.uploadPart("/media/movie", id, 1, first)
	r = s.do(call{method: http.MethodPut, path: fmt.Sprintf("/media/movie?partNumber=2&uploadId=%s", id), body: last})
	if proposed, allowed := s.tooLargeOf(r); proposed != object.MinPartSize+3000 || allowed != limit {
		t.Errorf("a part past the running total: ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
	// Within the limit when sent; over the limit of the completion.
	lastTag := s.uploadPart("/media/movie", id, 2, last[:1000])
	s.setDefaultLimit(object.MinPartSize)
	r = s.do(call{method: http.MethodPost, path: "/media/movie?uploadId=" + id, body: completeBody(listedPart(1, firstTag), listedPart(2, lastTag))})
	if proposed, allowed := s.tooLargeOf(r); proposed != object.MinPartSize+1000 || allowed != object.MinPartSize {
		t.Errorf("a completion over the limit: ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
	if _, err := s.meta.GetObject(t.Context(), "media", "movie"); err == nil {
		t.Error("an upload refused at its completion made an object")
	}

	// A copy, and a part copied, over the limit.
	s.setDefaultLimit(10)
	r = s.do(call{method: http.MethodPut, path: "/media/copy", headers: map[string]string{"x-amz-copy-source": "/media/source"}})
	if proposed, allowed := s.tooLargeOf(r); proposed != 3000 || allowed != 10 {
		t.Errorf("a copy over the limit: ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
	if _, err := s.meta.GetObject(t.Context(), "media", "copy"); err == nil {
		t.Error("a copy over the limit was stored")
	}
	r = s.do(call{
		method: http.MethodPut, path: fmt.Sprintf("/media/movie?partNumber=3&uploadId=%s", id),
		headers: map[string]string{"x-amz-copy-source": "/media/source"},
	})
	if proposed, allowed := s.tooLargeOf(r); proposed != 3000 || allowed != 10 {
		t.Errorf("a part copied over the limit: ProposedSize %d, MaxSizeAllowed %d", proposed, allowed)
	}
}
