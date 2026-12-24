package adminapi_test

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
)

// headerOriginalPath is the header of the path of an uploaded file
// (ADR-0054).
const headerOriginalPath = "X-CactusFS-Original-Path"

// pngHead begins as a PNG does.
const pngHead = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR the rest"

// objectTags reads the tags of docs/<key> as a map.
func (f *fixture) objectTags(t *testing.T, key string) map[string]string {
	t.Helper()
	var got struct {
		Tags []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"tags"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/docs/object/tags?key=" + key}).decode(t, &got)
	out := map[string]string{}
	for _, tag := range got.Tags {
		out[tag.Key] = tag.Value
	}
	return out
}

// TestUploadsCarryAutomaticTags: an upload through this API is given the
// path its client gave and the file name it ends with, the client's address as the listener decided it -
// the TCP peer, or a trusted proxy's header, never a header of the
// client's choosing - and the type of its first bytes.
func TestUploadsCarryAutomaticTags(t *testing.T) {
	t.Parallel()
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	elsewhere := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, c := range []struct {
		name    string
		setting adminapi.ClientAddresses
		path    string
		want    map[string]string
	}{
		{
			name: "the TCP peer", setting: adminapi.ClientAddresses{}, path: "Holiday%2F2026%2Fbeach%20%231.png",
			want: map[string]string{
				"original_filepath": "Holiday/2026/beach _1.png", "original_filename": "beach _1.png",
				"original_clientuploadip": "127.0.0.1", "filetype": "image", "project": "apollo",
			},
		},
		{
			name: "a trusted proxy's X-Forwarded-For", setting: adminapi.ClientAddresses{TrustedProxies: loopback, Header: adminapi.ClientIPHeaderForwardedFor},
			path: "C%3A%5CUsers%5CAnn%5Cbeach.png",
			want: map[string]string{
				"original_filepath": "C:/Users/Ann/beach.png", "original_filename": "beach.png",
				"original_clientuploadip": "203.0.113.9", "filetype": "image", "project": "apollo",
			},
		},
		{
			name: "a path that ends with a folder: the key's name", setting: adminapi.ClientAddresses{}, path: "Holiday%2F2026%2F",
			want: map[string]string{
				"original_filepath": "Holiday/2026/", "original_filename": "a",
				"original_clientuploadip": "127.0.0.1", "filetype": "image", "project": "apollo",
			},
		},
		{
			name: "an untrusted X-Forwarded-For is ignored", setting: adminapi.ClientAddresses{TrustedProxies: elsewhere, Header: adminapi.ClientIPHeaderForwardedFor},
			// No path: no original_filepath, and the key's name (PLAN BS.8).
			want: map[string]string{"original_filename": "a", "original_clientuploadip": "127.0.0.1", "filetype": "image", "project": "apollo"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureWith(t, func(cfg *adminapi.Config) { cfg.ClientAddresses = c.setting })
			f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
			headers := map[string]string{
				"Content-Type": "application/octet-stream", "X-CactusFS-Tagging": "project=apollo",
				"X-Forwarded-For": "1.2.3.4, 203.0.113.9",
			}
			if c.path != "" {
				headers[headerOriginalPath] = c.path
			}
			f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=a", raw: []byte(pngHead), headers: headers})
			got := f.objectTags(t, "a")
			if len(got) != len(c.want) {
				t.Errorf("tags = %v, want %v", got, c.want)
			}
			for key, value := range c.want {
				if got[key] != value {
					t.Errorf("tag %s = %q, want %q (all: %v)", key, got[key], value, got)
				}
			}
		})
	}
}

// TestReservedTagKeysAreRefused: no client sets an automatic tag through
// this API, a malformed path is refused, a change of the tag set keeps the
// automatic tags, and the path is part of what makes two uploads the same.
func TestReservedTagKeysAreRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	upload := func(headers map[string]string) reply {
		headers["Content-Type"] = "application/octet-stream"
		return f.do(call{method: "PUT", path: "/buckets/docs/object?key=a", bearer: f.root, raw: []byte(`{"a":1}`), headers: headers})
	}
	for name, headers := range map[string]map[string]string{
		"a reserved key in the tags":    {"X-CactusFS-Tagging": "FileType=pdf"},
		"original_filename in the tags": {"X-CactusFS-Tagging": "original_filename=a", headerOriginalPath: "a"},
		"a path that does not decode":   {headerOriginalPath: "%zz"},
		"a path that is not UTF-8":      {headerOriginalPath: "%ff%fe"},
		"seven tags beside four":        {"X-CactusFS-Tagging": "a=1&b=1&c=1&d=1&e=1&f=1&g=1", headerOriginalPath: "a"},
		"a path longer than 4096 bytes": {headerOriginalPath: string(make4097())},
	} {
		r := upload(headers)
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s: %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}
	if r := f.do(call{method: "GET", path: "/buckets/docs/object?key=a", bearer: f.root}); r.status != http.StatusNotFound {
		t.Fatalf("a refused upload was stored: %d", r.status)
	}

	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=a", raw: []byte(`{"a":1}`), headers: map[string]string{
		"Content-Type": "application/json", headerOriginalPath: "data.json", "Idempotency-Key": "upload-1",
	}})
	automatic := map[string]string{
		"original_filepath": "data.json", "original_filename": "data.json", "original_clientuploadip": "127.0.0.1", "filetype": "json",
	}
	// The same key with another path is another request.
	if r := f.do(call{method: "PUT", path: "/buckets/docs/object?key=a", bearer: f.root, raw: []byte(`{"a":1}`), headers: map[string]string{
		"Content-Type": "application/json", headerOriginalPath: "other.json", "Idempotency-Key": "upload-1",
	}}); r.status != http.StatusUnprocessableEntity {
		t.Errorf("the same key with another path = %d %s, want 422", r.status, r.body)
	}
	// The tags of the object: a reserved key is refused, others kept
	// beside the automatic ones, and removing them removes only theirs.
	if r := f.do(call{method: "PUT", path: "/buckets/docs/object/tags?key=a", bearer: f.root, body: map[string]any{
		"tags": []map[string]string{{"key": "filetype", "value": "pdf"}},
	}}); r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
		t.Errorf("setting a reserved key = %d %s", r.status, r.body)
	}
	if r := f.do(call{method: "PUT", path: "/buckets/docs/object/tags?key=a", bearer: f.root, body: map[string]any{
		"tags": []map[string]string{{"key": "Original_Filename", "value": "other.json"}},
	}}); r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
		t.Errorf("setting original_filename = %d %s", r.status, r.body)
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object/tags?key=a", body: map[string]any{
		"tags": []map[string]string{{"key": "team", "value": "web"}},
	}})
	if got := f.objectTags(t, "a"); len(got) != 5 || got["team"] != "web" || got["original_filename"] != "data.json" {
		t.Errorf("tags after a change = %v", got)
	}
	// What a read of the tags answered, sent back with the client's own
	// changed, is no change of the automatic ones.
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object/tags?key=a", body: map[string]any{
		"tags": []map[string]string{
			{"key": "team", "value": "ops"},
			{"key": "filetype", "value": "json"},
			{"key": "original_filepath", "value": "data.json"},
			{"key": "original_filename", "value": "data.json"},
		},
	}})
	if got := f.objectTags(t, "a"); len(got) != 5 || got["team"] != "ops" || got["original_filename"] != "data.json" {
		t.Errorf("tags after an echo = %v", got)
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/buckets/docs/object/tags?key=a"})
	got := f.objectTags(t, "a")
	if len(got) != len(automatic) {
		t.Errorf("tags after removal = %v, want %v", got, automatic)
	}
	for key, value := range automatic {
		if got[key] != value {
			t.Errorf("tag %s after removal = %q, want %q", key, got[key], value)
		}
	}
}

// TestUploadsWithoutAPathCarryTheKeysName (Albie, 2026-12-24, PLAN BS.8):
// an upload through this API without X-CactusFS-Original-Path - an API
// client, or a hand-made request - is given original_filename, the file
// name of its key, and no original_filepath.
func TestUploadsWithoutAPathCarryTheKeysName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=" + url.QueryEscape("in/2026/Beach Day.PNG"), raw: []byte(pngHead), headers: map[string]string{
		"Content-Type": "application/octet-stream",
	}})
	got := f.objectTags(t, url.QueryEscape("in/2026/Beach Day.PNG"))
	if got["original_filename"] != "Beach Day.PNG" || got["filetype"] != "image" {
		t.Errorf("tags = %v, want original_filename Beach Day.PNG", got)
	}
	if _, ok := got["original_filepath"]; ok {
		t.Errorf("tags = %v: an original_filepath without a path", got)
	}
}

// TestTheOriginalPathIsGivenOnce: two X-CactusFS-Original-Path headers
// are refused, not one of them chosen.
func TestTheOriginalPathIsGivenOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPut, f.URL+adminapi.BasePath+"/buckets/docs/object?key=a", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+f.root)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Add(headerOriginalPath, "a.txt")
	r.Header.Add(headerOriginalPath, "b.txt")
	resp, err := f.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("two original paths = %d, want 400", resp.StatusCode)
	}
	if r := f.do(call{method: "GET", path: "/buckets/docs/object?key=a", bearer: f.root}); r.status != http.StatusNotFound {
		t.Errorf("an upload with two original paths was stored: %d", r.status)
	}
}

// make4097 is a path of 4097 bytes, which needs no escaping.
func make4097() []byte {
	b := make([]byte, 4097)
	for i := range b {
		b[i] = 'a'
	}
	return b
}
