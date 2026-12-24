package adminapi_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/preview/previewtest"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// storeExactly puts an object as root with exactly the stored type given -
// none included, which an upload through the API would make
// application/octet-stream.
func (f *previewFixture) storeExactly(key, storedType string, data []byte) {
	f.t.Helper()
	if _, err := f.objects.Put(context.Background(), porttest.Root(), app.PutInput{
		Bucket: "photos", Key: key, Body: bytes.NewReader(data), Size: int64(len(data)), ContentType: storedType,
	}); err != nil {
		f.t.Fatalf("Put(%s): %v", key, err)
	}
}

// TestPreviewOfMaliciousFiles: every file of the malicious-file suite (PLAN
// O.11) through the API. A refusal is problem+json - 415 NotPreviewable or
// 413 PreviewTooLarge - with nothing of the file in it; what is shown is
// only ever every byte of it as an attachment of
// application/octet-stream, with nosniff and a sandbox, of the kind its
// bytes prove.
func TestPreviewOfMaliciousFiles(t *testing.T) {
	t.Parallel()
	f := newPreviewFixture(t)
	cases := previewtest.Cases()
	for i, c := range cases {
		f.storeExactly("m"+strconv.Itoa(i), c.StoredType, c.Data)
	}
	for i, c := range cases {
		r := f.do(call{method: "GET", path: "/buckets/photos/object/preview?key=m" + strconv.Itoa(i), bearer: f.root})
		if c.Refusal != nil {
			status, code := http.StatusUnsupportedMediaType, "NotPreviewable"
			if errors.Is(c.Refusal, domain.ErrPreviewTooLarge) {
				status, code = http.StatusRequestEntityTooLarge, "PreviewTooLarge"
			}
			if r.status != status || r.header.Get("Content-Type") != "application/problem+json" || r.problem(t)["code"] != code {
				t.Errorf("%s: %d %s %s, want %d %s", c.Name, r.status, r.header.Get("Content-Type"), r.body, status, code)
			}
			if bytes.Contains(r.body, []byte(previewtest.Marker)) || bytes.Contains(r.body, []byte("<script")) ||
				r.header.Get("X-CactusFS-Preview-Kind") != "" || r.header.Get("X-CactusFS-Preview-Converted") != "" ||
				r.header.Get("Content-Disposition") != "" {
				t.Errorf("%s: something of the file was sent: %v %s", c.Name, r.header, r.body)
			}
			continue
		}
		if r.status != http.StatusOK {
			t.Errorf("%s: %d %s, want 200", c.Name, r.status, r.body)
			continue
		}
		for name, want := range previewHeaders {
			if got := r.header.Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", c.Name, name, got, want)
			}
		}
		if got := r.header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
			t.Errorf("%s: Content-Disposition = %q", c.Name, got)
		}
		// A TIFF is sent as the PNG made of it, and says so (ADR-0055).
		want, converted := c.Data, ""
		if c.Kind.Converted() {
			want, converted = porttest.ConvertedPNG(c.Data), string(c.Kind)
		}
		if r.header.Get("X-CactusFS-Preview-Kind") != string(c.Kind) || !bytes.Equal(r.body, want) ||
			r.header.Get("Content-Length") != strconv.Itoa(len(want)) {
			t.Errorf("%s: kind %q and %d bytes, want %q and %d", c.Name, r.header.Get("X-CactusFS-Preview-Kind"), len(r.body), c.Kind, len(want))
		}
		if got := r.header.Get("X-CactusFS-Preview-Converted"); got != converted {
			t.Errorf("%s: X-CactusFS-Preview-Converted = %q, want %q", c.Name, got, converted)
		}
		// A converted image's entity tag is weak and not the object's.
		if etag := r.header.Get("ETag"); strings.HasPrefix(etag, "W/") != (converted != "") {
			t.Errorf("%s: ETag = %q", c.Name, etag)
		}
	}
}

// TestAPreviewOverTheCapReadsNothing: an object one byte larger than the
// cap is 413 by its size alone. Its shards fail every read, so any read of
// them would have answered otherwise.
func TestAPreviewOverTheCapReadsNothing(t *testing.T) {
	t.Parallel()
	f := newPreviewFixture(t)
	f.storeExactly("over.png", "image/png", previewtest.OneByteOver(app.DefaultPreviewMaxSize))
	f.storeExactly("at.png", "image/png", previewtest.PNGOf(10, 10, 1<<20))
	if len(f.drive.IDs()) == 0 {
		t.Fatal("no shard was stored")
	}
	for _, id := range f.drive.IDs() {
		f.drive.Damage(id)
	}
	for _, tt := range []struct {
		key    string
		status int
		code   string
	}{
		{key: "over.png", status: http.StatusRequestEntityTooLarge, code: "PreviewTooLarge"},
		// The same damage, on an object within the cap, fails the read.
		{key: "at.png", status: http.StatusInternalServerError},
	} {
		r := f.do(call{method: "GET", path: "/buckets/photos/object/preview?key=" + tt.key, bearer: f.root})
		if r.status != tt.status || (tt.code != "" && r.problem(t)["code"] != tt.code) {
			t.Errorf("%s: %d %s, want %d %s", tt.key, r.status, r.body, tt.status, tt.code)
		}
	}
}

// TestABusyTIFFConversionIs429: while the node converts another image, a
// TIFF preview is 429 TooManyRequests with Retry-After 1 and nothing of the
// file - no shard of it read; once it is free, it is the PNG, with a weak
// entity tag of its own.
func TestABusyTIFFConversionIs429(t *testing.T) {
	t.Parallel()
	f := newPreviewFixture(t)
	data := previewtest.TIFFHeader(false, 64, 64, 1, 0)
	f.storeExactly("damaged.tif", "image/tiff", data)
	// Its shards damaged: a read of them would answer otherwise than 429.
	for _, id := range f.drive.IDs() {
		stored, _ := f.drive.Bytes(id)
		damaged := bytes.Clone(stored)
		damaged[len(damaged)-1] ^= 0xFF
		f.drive.Corrupt(id, damaged)
	}
	f.storeExactly("scan.tif", "image/tiff", data)
	f.converter.Fail(domain.ErrTooManyRequests)
	r := f.do(call{method: "GET", path: "/buckets/photos/object/preview?key=damaged.tif", bearer: f.root})
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "1" || r.problem(t)["code"] != "TooManyRequests" ||
		r.header.Get("X-CactusFS-Preview-Converted") != "" {
		t.Fatalf("busy: %d %v %s", r.status, r.header, r.body)
	}
	f.converter.Fail(nil)
	r = f.do(call{method: "GET", path: "/buckets/photos/object/preview?key=scan.tif", bearer: f.root})
	if r.status != http.StatusOK || r.header.Get("X-CactusFS-Preview-Converted") != "tiff" || !bytes.Equal(r.body, porttest.ConvertedPNG(data)) ||
		!strings.HasPrefix(r.header.Get("ETag"), `W/"`) || !strings.HasSuffix(r.header.Get("ETag"), `-png"`) {
		t.Fatalf("free: %d %v %d bytes", r.status, r.header, len(r.body))
	}
}
