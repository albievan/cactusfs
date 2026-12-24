package adminapi_test

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
)

// headerFileLength is the header of the size of the file an upload's client
// means to send (PLAN BK.1).
const headerFileLength = "X-CactusFS-Content-Length"

// TestAnUploadIsStoredOnlyWhole: an upload that says how large its file is
// (X-CactusFS-Content-Length) is stored when its body is that size, and
// refused with 400 IncompleteBody otherwise - nothing stored, and the object
// that was at the key kept. A browser has sent an upload with an empty body
// and Content-Length: 0 (PLAN Goal BK). Without the header an upload is
// stored as it always was; a value that is no size of a file is refused as
// an invalid argument, and nothing is stored either.
func TestAnUploadIsStoredOnlyWhole(t *testing.T) {
	t.Parallel()
	const before = "the object that was there"
	cases := []struct {
		name string
		body string
		// file is the header's value; "" sends none.
		file   string
		status int
		code   string
		detail string
	}{
		{name: "the size of the file", body: "whole file", file: "10", status: http.StatusOK},
		{name: "an empty file, said", body: "", file: "0", status: http.StatusOK},
		{name: "no header", body: "as before", status: http.StatusOK},
		{
			name: "an empty body for a file", body: "", file: "105472", status: http.StatusBadRequest,
			code: "IncompleteBody", detail: "the body is 0 bytes; the file is 105472",
		},
		{
			name: "part of the file", body: "part", file: "10", status: http.StatusBadRequest,
			code: "IncompleteBody", detail: "the body is 4 bytes; the file is 10",
		},
		{
			name: "more than the file", body: "more than the file", file: "4", status: http.StatusBadRequest,
			code: "IncompleteBody", detail: "the body is 18 bytes; the file is 4",
		},
		{name: "negative", body: "x", file: "-1", status: http.StatusBadRequest, code: "InvalidArgument"},
		{name: "past 5 GiB", body: "x", file: strconv.FormatInt(5<<30+1, 10), status: http.StatusBadRequest, code: "InvalidArgument"},
		{name: "not a number", body: "x", file: "1e3", status: http.StatusBadRequest, code: "InvalidArgument"},
		{name: "empty", body: "x", file: " ", status: http.StatusBadRequest, code: "InvalidArgument"},
		{name: "past int64", body: "x", file: "99999999999999999999", status: http.StatusBadRequest, code: "InvalidArgument"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
			f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=a", raw: []byte(before)})

			headers := map[string]string{"Content-Type": "application/octet-stream"}
			if c.file != "" {
				headers[headerFileLength] = c.file
			}
			r := f.do(call{method: "PUT", path: "/buckets/docs/object?key=a", bearer: f.root, raw: []byte(c.body), headers: headers})
			if r.status != c.status {
				t.Fatalf("upload = %d, want %d; body %s", r.status, c.status, r.body)
			}
			want := c.body
			if c.status == http.StatusOK {
				var stored struct {
					Size int64 `json:"size"`
				}
				r.decode(t, &stored)
				if stored.Size != int64(len(c.body)) {
					t.Errorf("stored size = %d, want %d", stored.Size, len(c.body))
				}
			} else {
				p := r.problem(t)
				if p["code"] != c.code {
					t.Errorf("code = %v, want %s", p["code"], c.code)
				}
				if c.detail != "" && p["detail"] != c.detail {
					t.Errorf("detail = %v, want %q", p["detail"], c.detail)
				}
				want = before
			}
			got := f.must(http.StatusOK, call{method: "GET", path: "/buckets/docs/object?key=a"})
			if string(got.body) != want {
				t.Errorf("the object at the key holds %q, want %q", got.body, want)
			}
		})
	}
}

// TestTheFileSizeIsGivenOnce: X-CactusFS-Content-Length given twice is
// refused as an invalid argument, whatever the values, and the object at the
// key is kept.
func TestTheFileSizeIsGivenOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=a", raw: []byte("before")})
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPut, f.URL+adminapi.BasePath+"/buckets/docs/object?key=a", strings.NewReader("after"))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+f.root)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Add(headerFileLength, "5")
	r.Header.Add(headerFileLength, "5")
	resp, err := f.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	answer := reply{status: resp.StatusCode, header: resp.Header, body: data}
	if answer.status != http.StatusBadRequest {
		t.Fatalf("the size given twice = %d, want 400; body %s", answer.status, data)
	}
	if p := answer.problem(t); p["code"] != "InvalidArgument" {
		t.Errorf("code = %v, want InvalidArgument", p["code"])
	}
	if got := f.must(http.StatusOK, call{method: "GET", path: "/buckets/docs/object?key=a"}); string(got.body) != "before" {
		t.Errorf("the object at the key holds %q, want %q", got.body, "before")
	}
}

// TestARefusedUploadCanBeSentAgainUnderItsKey: the refusal of a body that is
// not the whole file is not kept for its Idempotency-Key. The console sends
// the file again under the same key - from the page, once Background Fetch
// sent it without its body - and that request, of another length, is stored,
// neither refused as a reuse of the key nor answered with the refusal. Once
// it is stored, a repeat is answered from what was kept, as ever.
func TestARefusedUploadCanBeSentAgainUnderItsKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	const file = "the bytes of the file"
	headers := map[string]string{
		"Content-Type": "image/webp", "Idempotency-Key": "upload-bk", headerFileLength: strconv.Itoa(len(file)),
	}
	put := call{method: "PUT", path: "/buckets/docs/object?key=CD293971.webp", bearer: f.root, raw: []byte{}, headers: headers}
	for range 2 {
		// Refused, and refused again: neither is an answer kept.
		r := f.do(put)
		if r.status != http.StatusBadRequest || r.header.Get("Idempotent-Replayed") != "" {
			t.Fatalf("the empty body = %d (replayed %q); body %s", r.status, r.header.Get("Idempotent-Replayed"), r.body)
		}
		if p := r.problem(t); p["code"] != "IncompleteBody" {
			t.Fatalf("code = %v, want IncompleteBody", p["code"])
		}
	}
	if r := f.do(call{method: "GET", path: "/buckets/docs/object?key=CD293971.webp", bearer: f.root}); r.status != http.StatusNotFound {
		t.Fatalf("after the refusals the object = %d, want 404", r.status)
	}
	put.raw = []byte(file)
	stored := f.must(http.StatusOK, put)
	var metadata struct {
		Size int64 `json:"size"`
	}
	stored.decode(t, &metadata)
	if metadata.Size != int64(len(file)) {
		t.Fatalf("stored %d bytes, want %d", metadata.Size, len(file))
	}
	again := f.must(http.StatusOK, put)
	if again.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(again.body, stored.body) {
		t.Errorf("the repeat of the stored upload was not answered from what was kept: replayed %q, %s",
			again.header.Get("Idempotent-Replayed"), again.body)
	}
	if got := f.must(http.StatusOK, call{method: "GET", path: "/buckets/docs/object?key=CD293971.webp"}); string(got.body) != file {
		t.Errorf("the object holds %q, want %q", got.body, file)
	}
}

// TestAnUploadCutShortCanBeSentAgainUnderItsKey: a body that ends before its
// Content-Length is refused with 400 IncompleteBody, nothing is stored, and the refusal is not kept
// for its Idempotency-Key either: the whole file sent again under the key is
// stored.
func TestAnUploadCutShortCanBeSentAgainUnderItsKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	const file = "0123456789"
	status, code := f.cutShort("/buckets/docs/object?key=cut", len(file), "0123", "upload-cut")
	if status != http.StatusBadRequest || code != "IncompleteBody" {
		t.Fatalf("the body cut short = %d %s, want 400 IncompleteBody", status, code)
	}
	put := call{
		method: "PUT", path: "/buckets/docs/object?key=cut", bearer: f.root, raw: []byte(file),
		headers: map[string]string{"Content-Type": "application/octet-stream", "Idempotency-Key": "upload-cut"},
	}
	// The refusal is written before its key is given up: a request in
	// between is told the first is in progress.
	deadline := time.Now().Add(10 * time.Second)
	r := f.do(put)
	for r.status == http.StatusConflict && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		r = f.do(put)
	}
	if r.status != http.StatusOK || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("the whole file under the same key = %d (replayed %q); body %s", r.status, r.header.Get("Idempotent-Replayed"), r.body)
	}
	if got := f.must(http.StatusOK, call{method: "GET", path: "/buckets/docs/object?key=cut"}); string(got.body) != file {
		t.Errorf("the object holds %q, want %q", got.body, file)
	}
}

// TestAJSONBodyCutShortIsIncompleteToo: any request whose body ends before its
// Content-Length is refused 400 IncompleteBody - not only an upload - with a
// title that names no upload, and nothing is changed.
func TestAJSONBodyCutShortIsIncompleteToo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const whole = `{"name":"cut-short"}`
	status, code, title := f.cutShortRequest("POST", "/buckets", "application/json", len(whole), whole[:8], "bucket-cut")
	if status != http.StatusBadRequest || code != "IncompleteBody" {
		t.Fatalf("the JSON body cut short = %d %s, want 400 IncompleteBody", status, code)
	}
	if title != "The request body did not arrive whole" {
		t.Errorf("title = %q, want one that names no upload", title)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/cut-short"})
}

// cutShort sends an upload that declares length bytes, sends body and stops
// sending, and returns the answer's status and problem code.
func (f *fixture) cutShort(path string, length int, body, key string) (int, string) {
	f.t.Helper()
	status, code, _ := f.cutShortRequest("PUT", path, "application/octet-stream", length, body, key)
	return status, code
}

// cutShortRequest sends a request of method and contentType that declares
// length bytes, sends body and stops sending, and returns the answer's
// status, problem code and title.
func (f *fixture) cutShortRequest(method, path, contentType string, length int, body, key string) (int, string, string) {
	f.t.Helper()
	transport, ok := f.Client().Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		f.t.Fatal("the fixture's client has no TLS configuration")
	}
	config := transport.TLSClientConfig.Clone()
	config.ServerName = "example.com"
	dialer := tls.Dialer{Config: config}
	conn, err := dialer.DialContext(f.t.Context(), "tcp", f.Listener.Addr().String())
	if err != nil {
		f.t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		f.t.Fatal(err)
	}
	var head bytes.Buffer
	fmt.Fprintf(&head, "%s %s%s HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n", method, adminapi.BasePath, path, length)
	header := http.Header{}
	header.Set("Authorization", "Bearer "+f.root)
	header.Set("Content-Type", contentType)
	header.Set("Idempotency-Key", key)
	if err := header.Write(&head); err != nil {
		f.t.Fatal(err)
	}
	head.WriteString("\r\n")
	head.WriteString(body)
	if _, err := conn.Write(head.Bytes()); err != nil {
		f.t.Fatalf("writing the request: %v", err)
	}
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		f.t.Fatal("not a TLS connection")
	}
	if err := tlsConn.CloseWrite(); err != nil {
		f.t.Fatalf("closing the write side: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		f.t.Fatalf("no answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("reading the answer: %v", err)
	}
	var p struct {
		Code  string `json:"code"`
		Title string `json:"title"`
	}
	_ = json.Unmarshal(data, &p)
	return resp.StatusCode, p.Code, p.Title
}

// TestAnUploadWithoutContentLengthCanBeSentAgainUnderItsKey: an upload that
// says the file's size and comes without a Content-Length (a streamed body)
// is refused as not whole, 400 IncompleteBody, and the refusal is not kept
// for its Idempotency-Key: the file sent again under the key is stored
// (PLAN BK.4).
func TestAnUploadWithoutContentLengthCanBeSentAgainUnderItsKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	const file = "the bytes of the file"
	path := "/buckets/docs/object?key=streamed.webp"
	// A body of unknown length goes out chunked: no Content-Length.
	r, err := http.NewRequestWithContext(t.Context(), "PUT", f.URL+adminapi.BasePath+path, io.NopCloser(strings.NewReader(file)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+f.root)
	r.Header.Set("Content-Type", "image/webp")
	r.Header.Set("Idempotency-Key", "upload-streamed")
	r.Header.Set(headerFileLength, strconv.Itoa(len(file)))
	resp, err := f.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	refused := reply{status: resp.StatusCode, header: resp.Header, body: data}
	if refused.status != http.StatusBadRequest {
		t.Fatalf("the streamed upload = %d, want 400; body %s", refused.status, refused.body)
	}
	if p := refused.problem(t); p["code"] != "IncompleteBody" {
		t.Fatalf("code = %v, want IncompleteBody", p["code"])
	}
	headers := map[string]string{"Content-Type": "image/webp", "Idempotency-Key": "upload-streamed", headerFileLength: strconv.Itoa(len(file))}
	stored := f.must(http.StatusOK, call{method: "PUT", path: path, raw: []byte(file), headers: headers})
	if stored.header.Get("Idempotent-Replayed") != "" {
		t.Errorf("the whole upload was answered from a kept refusal: %s", stored.body)
	}
	if got := f.must(http.StatusOK, call{method: "GET", path: path}); string(got.body) != file {
		t.Errorf("the object holds %q, want %q", got.body, file)
	}
}
