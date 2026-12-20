package s3client_test

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/s3client"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// reader returns a reader of the site with key and secret, trusting the
// site's certificate, its clock the site's.
func (s *site) reader(keyID string, secret []byte) *s3client.Reader {
	s.t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(s.server.Certificate())
	r, err := s3client.NewReader(s.server.URL, keyID, secret, pool,
		s3client.ReaderOptions{Region: s3api.DefaultRegion, Version: "1.2.3-test", Clock: porttest.NewClock(siteNow)})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(r.Close)
	return r
}

// put stores body under key as the site's root.
func (s *site) put(bucketName, key, body string) {
	s.t.Helper()
	if resp, data := s.root(http.MethodPut, "/"+bucketName+"/"+key, nil, []byte(body)); resp.StatusCode != http.StatusOK {
		s.t.Fatalf("put %s = %d %s", key, resp.StatusCode, data)
	}
}

// listAll lists the bucket below prefix a page at a time, as the exporter
// does.
func listAll(t *testing.T, r *s3client.Reader, bucketName, prefix string) []ports.ExportObject {
	t.Helper()
	var all []ports.ExportObject
	after := ""
	for range 100 {
		page, next, err := r.List(t.Context(), bucketName, prefix, after)
		if err != nil {
			t.Fatalf("List after %q: %v", after, err)
		}
		all = append(all, page...)
		if next == "" {
			return all
		}
		after = next
	}
	t.Fatal("the listing does not end")
	return nil
}

// TestReaderListsAndReads: the reader lists a bucket below a prefix over
// several pages, keys a document could not carry included, and reads an
// object with its size and entity tag - against the real S3 handler, which
// verifies every signature.
func TestReaderListsAndReads(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.createPlain("staging", false)
	keys := []string{"export/a.jpg", "export/b c+d.jpg", "export/dir/e.txt", "export/ünï.txt", "other/x.txt"}
	for i, key := range keys {
		s.put("staging", key, fmt.Sprintf("body %d of %s", i, key))
	}
	r := s.reader(s.keyID, s.key)
	s3client.SetReaderPage(r, 2)
	got := listAll(t, r, "staging", "export/")
	var listed []string
	for _, o := range got {
		listed = append(listed, o.Key)
		if o.Size <= 0 || len(o.ETag) != 32 {
			t.Errorf("%q listed with size %d and entity tag %q", o.Key, o.Size, o.ETag)
		}
	}
	if want := keys[:4]; !slices.Equal(listed, want) {
		t.Errorf("listed %q, want %q", listed, want)
	}

	body, info, err := r.Get(t.Context(), "staging", "export/b c+d.jpg")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(data) != "body 1 of export/b c+d.jpg" {
		t.Errorf("read %q, %v", data, err)
	}
	if info.Size != int64(len(data)) || info.ETag != got[1].ETag || info.Key != "export/b c+d.jpg" {
		t.Errorf("Get answered %+v; the listing %+v", info, got[1])
	}
}

// TestReaderRefusals: what the deployment refuses arrives as the sentinel a
// caller acts on, and names no key and no secret.
func TestReaderRefusals(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.createPlain("staging", false)
	s.put("staging", "a.jpg", "alpha")
	good := s.reader(s.keyID, s.key)
	wrong := s.reader(s.keyID, []byte("not the secret of the key"))

	if _, _, err := good.Get(t.Context(), "staging", "missing-key.jpg"); !errors.Is(err, domain.ErrObjectNotFound) {
		t.Errorf("Get of a missing object = %v", err)
	}
	if _, _, err := good.List(t.Context(), "missing-bucket", "", ""); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("List of a missing bucket = %v", err)
	}
	_, _, err := wrong.List(t.Context(), "staging", "", "")
	if !errors.Is(err, domain.ErrAccessDenied) || !errors.Is(err, s3client.ErrReaderStatus) {
		t.Errorf("List with the wrong secret = %v", err)
	}
	if _, _, err := wrong.Get(t.Context(), "staging", "a.jpg"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Get with the wrong secret = %v", err)
	}
	for _, e := range []error{err} {
		if text := e.Error(); strings.Contains(text, "a.jpg") || strings.Contains(text, "not the secret") || strings.Contains(text, string(s.key)) {
			t.Errorf("the error says too much: %s", text)
		}
	}
	// A closed reader signs nothing.
	closed := s.reader(s.keyID, s.key)
	closed.Close()
	if _, _, err := closed.List(t.Context(), "staging", "", ""); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("List of a closed reader = %v", err)
	}
	// Names that are no bucket or key are not sent.
	if _, _, err := good.List(t.Context(), "Not_A_Bucket", "", ""); !errors.Is(err, domain.ErrInvalidBucketName) {
		t.Errorf("List of a name that is no bucket = %v", err)
	}
	if _, _, err := good.Get(t.Context(), "staging", ""); !errors.Is(err, domain.ErrInvalidObjectKey) {
		t.Errorf("Get of no key = %v", err)
	}
}

// TestReaderTrustsOnlyItsCA: an endpoint whose certificate is not of the CA
// the reader was given is not read, and the error says so without the URL.
func TestReaderTrustsOnlyItsCA(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	r, err := s3client.NewReader(s.server.URL, s.keyID, s.key, x509.NewCertPool(),
		s3client.ReaderOptions{Clock: porttest.NewClock(siteNow)})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, _, err = r.List(t.Context(), "staging", "", "")
	if !errors.Is(err, domain.ErrUnavailable) || !strings.Contains(err.Error(), "not trusted") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("List against an untrusted certificate = %v", err)
	}
	if got := fmt.Sprintf("%v %+v %#v", r, r, r); strings.Contains(got, string(s.key)) || !strings.Contains(got, "s3 reader of https://") {
		t.Errorf("printed: %s", got)
	}
}

// TestNewReaderRefuses: an endpoint that is no https origin, and a missing
// credential.
func TestNewReaderRefuses(t *testing.T) {
	t.Parallel()
	secret := []byte("secret")
	tests := []struct {
		name     string
		endpoint string
		keyID    string
		secret   []byte
	}{
		{name: "plain http", endpoint: "http://cactusfs.example:9000", keyID: "AK", secret: secret},
		{name: "a path", endpoint: "https://cactusfs.example:9000/bucket", keyID: "AK", secret: secret},
		{name: "user information", endpoint: "https://user@cactusfs.example:9000", keyID: "AK", secret: secret},
		{name: "a query", endpoint: "https://cactusfs.example:9000?x=1", keyID: "AK", secret: secret},
		{name: "a fragment", endpoint: "https://cactusfs.example:9000#x", keyID: "AK", secret: secret},
		{name: "no host", endpoint: "https://", keyID: "AK", secret: secret},
		{name: "not a URL", endpoint: "https://[::1", keyID: "AK", secret: secret},
		{name: "no key", endpoint: "https://cactusfs.example:9000", secret: secret},
		{name: "no secret", endpoint: "https://cactusfs.example:9000", keyID: "AK"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := s3client.NewReader(tt.endpoint, tt.keyID, tt.secret, nil, s3client.ReaderOptions{}); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("NewReader error = %v", err)
			}
		})
	}
	// The origin with a trailing slash is still an origin.
	r, err := s3client.NewReader("https://cactusfs.example:9000/", "AK", secret, nil, s3client.ReaderOptions{})
	if err != nil {
		t.Fatalf("NewReader of an origin with its slash: %v", err)
	}
	r.Close()
}
