package app_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

// The fakes of the exporter's tests. The entity tag of an object of one part
// is its MD5 as S3 defines it; these tests give the exporter a hash of the
// same size in its place (FNV-128a), so that no test needs a weak hash, and
// the exporter is held to whatever hash it is given.

func testETagHash() hash.Hash { return fnv.New128a() }

// testETag returns the entity tag of an object of one part of body.
func testETag(body string) string {
	h := testETagHash()
	_, _ = io.WriteString(h, body)
	return hex.EncodeToString(h.Sum(nil))
}

// fakeExportSource is a staging bucket in memory, listed a page at a time.
type fakeExportSource struct {
	mu      sync.Mutex
	objects map[string]string
	// etags overrides an object's entity tag, as a read answers it.
	etags map[string]string
	// short has a read of the key end that many bytes early.
	short map[string]int
	// failGet has a read of the key fail; failList, every listing.
	failGet  map[string]bool
	failList error
	// gone has a read of the key find nothing, as when it was removed
	// since the listing.
	gone map[string]bool
	// pageSize is how many objects a page holds; 0 is 2.
	pageSize int
	lists    int
	gets     []string
	// deleted counts what was ever removed from the bucket; nothing may
	// be.
	deleted int
}

func (s *fakeExportSource) info(key string) ports.ExportObject {
	etag := testETag(s.objects[key])
	if override, ok := s.etags[key]; ok {
		etag = override
	}
	return ports.ExportObject{Key: key, Size: int64(len(s.objects[key])), ETag: etag}
}

func (s *fakeExportSource) List(_ context.Context, bucketName, prefix, after string) ([]ports.ExportObject, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	if bucketName != "staging" {
		return nil, "", fmt.Errorf("list: %w", domain.ErrBucketNotFound)
	}
	if s.failList != nil {
		return nil, "", s.failList
	}
	size := s.pageSize
	if size == 0 {
		size = 2
	}
	var page []ports.ExportObject
	for _, key := range slices.Sorted(maps.Keys(s.objects)) {
		if !strings.HasPrefix(key, prefix) || key <= after {
			continue
		}
		if len(page) == size {
			return page, page[len(page)-1].Key, nil
		}
		page = append(page, s.info(key))
	}
	return page, "", nil
}

func (s *fakeExportSource) Get(_ context.Context, _, key string) (io.ReadCloser, ports.ExportObject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = append(s.gets, key)
	switch {
	case s.failGet[key]:
		return nil, ports.ExportObject{}, errors.New("get: the deployment refused the read")
	case s.gone[key]:
		return nil, ports.ExportObject{}, fmt.Errorf("get: %w", domain.ErrObjectNotFound)
	}
	body := s.objects[key]
	body = body[:len(body)-s.short[key]]
	return io.NopCloser(strings.NewReader(body)), s.info(key), nil
}

// fakeExportSink is a directory in memory that writes as the port says: the
// whole body, or nothing.
type fakeExportSink struct {
	mu        sync.Mutex
	files     map[string][]byte
	failWrite map[string]bool
	failStat  map[string]bool
	writes    []string
	removed   int
}

func newFakeExportSink() *fakeExportSink {
	return &fakeExportSink{files: map[string][]byte{}}
}

func (s *fakeExportSink) Stat(_ context.Context, p string) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failStat[p] {
		return 0, false, errors.New("stat: the share is gone")
	}
	data, ok := s.files[p]
	return int64(len(data)), ok, nil
}

func (s *fakeExportSink) Write(_ context.Context, p string, body io.Reader, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, p)
	if s.failWrite[p] {
		return errors.New("write: the share is full")
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, body); err != nil {
		return err
	}
	if int64(buf.Len()) != size {
		return errors.New("write: the body was not its size")
	}
	s.files[p] = buf.Bytes()
	return nil
}

func newTestExporter(t *testing.T, source *fakeExportSource, sink *fakeExportSink, prefix string) (*app.Exporter, *[]app.ExportOutcome) {
	t.Helper()
	var outcomes []app.ExportOutcome
	e, err := app.NewExporter(app.ExporterConfig{
		Source: source, Sink: sink, Bucket: "staging", Prefix: prefix, ETagHash: testETagHash,
		OnOutcome: func(o app.ExportOutcome) { outcomes = append(outcomes, o) },
	})
	if err != nil {
		t.Fatalf("NewExporter: %v", err)
	}
	return e, &outcomes
}

// TestExportPass: what one pass makes of a staging bucket, a case at a time.
func TestExportPass(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		source  *fakeExportSource
		present map[string]string
		sink    *fakeExportSink
		prefix  string
		want    app.ExportPass
		// files is what the destination holds after the pass.
		files map[string]string
		// gets is what was read from the bucket.
		gets []string
	}{
		{
			name:   "TestExportWritesNewObjects",
			source: &fakeExportSource{objects: map[string]string{"a.jpg": "alpha", "dir/b.jpg": "bravo", "dir/sub/c.txt": "charlie"}},
			want:   app.ExportPass{Written: 3},
			files:  map[string]string{"a.jpg": "alpha", "dir/b.jpg": "bravo", "dir/sub/c.txt": "charlie"},
			gets:   []string{"a.jpg", "dir/b.jpg", "dir/sub/c.txt"},
		},
		{
			name:    "TestExportSkipsWhatIsPresent",
			source:  &fakeExportSource{objects: map[string]string{"a.jpg": "alpha", "b.jpg": "bravo", "c.jpg": "charlie"}},
			present: map[string]string{"a.jpg": "ALPHA", "b.jpg": "old"},
			// a.jpg has the object's size and is left alone; b.jpg has
			// another and is replaced.
			want:  app.ExportPass{Written: 2, Present: 1},
			files: map[string]string{"a.jpg": "ALPHA", "b.jpg": "bravo", "c.jpg": "charlie"},
			gets:  []string{"b.jpg", "c.jpg"},
		},
		{
			name: "TestExportRefusesUnportableKeys",
			source: &fakeExportSource{objects: map[string]string{
				"CON.jpg": "x", "a/../b": "x", "/abs": "x", ".hidden": "x", "trailing.": "x", "spa ce.jpg": "x",
				"a//b": "x", "ok.jpg": "fine", "ünï.jpg": "x", "folder/": "",
				// Numbered copies whose directory came from a folder item
				// Windows reserves: the directory, not only the file, is
				// judged.
				"aux/aux_0001.jpg": "x", "photos/Lpt1/Lpt1_0002.jpg": "x",
			}},
			want:  app.ExportPass{Written: 1, Refused: 10},
			files: map[string]string{"ok.jpg": "fine"},
			gets:  []string{"ok.jpg"},
		},
		{
			name:   "keys that differ in case alone: the first in key order has the path",
			source: &fakeExportSource{objects: map[string]string{"Photo.jpg": "upper", "photo.jpg": "lower", "PHOTO.JPG": "all"}},
			want:   app.ExportPass{Written: 1, Refused: 2},
			files:  map[string]string{"PHOTO.JPG": "all"},
			gets:   []string{"PHOTO.JPG"},
		},
		{
			name: "TestExportVerifiesTheEntityTag",
			source: &fakeExportSource{
				objects: map[string]string{"good.jpg": "good", "bad.jpg": "tampered", "short.jpg": "shortened", "parts.jpg": "of parts"},
				etags:   map[string]string{"bad.jpg": testETag("original"), "parts.jpg": "0123456789abcdef0123456789abcdef-2"},
				short:   map[string]int{"short.jpg": 3},
			},
			// An object of parts is held to its size alone.
			want:  app.ExportPass{Written: 2, Failed: 2},
			files: map[string]string{"good.jpg": "good", "parts.jpg": "of parts"},
			gets:  []string{"bad.jpg", "good.jpg", "parts.jpg", "short.jpg"},
		},
		{
			name: "a prefix: only what is below it, at the rest of its key",
			source: &fakeExportSource{objects: map[string]string{
				"export/a.jpg": "a", "export/d/b.jpg": "b", "exported.jpg": "no", "other/c.jpg": "no",
			}},
			prefix: "export/",
			want:   app.ExportPass{Written: 2},
			files:  map[string]string{"a.jpg": "a", "d/b.jpg": "b"},
			gets:   []string{"export/a.jpg", "export/d/b.jpg"},
		},
		{
			name: "failures of the destination and of a read are counted, and the pass goes on",
			source: &fakeExportSource{
				objects: map[string]string{"a.jpg": "a", "b.jpg": "b", "c.jpg": "c", "d.jpg": "d"},
				failGet: map[string]bool{"b.jpg": true},
			},
			sink:  &fakeExportSink{failWrite: map[string]bool{"c.jpg": true}, failStat: map[string]bool{"d.jpg": true}},
			want:  app.ExportPass{Written: 1, Failed: 3},
			files: map[string]string{"a.jpg": "a"},
			gets:  []string{"a.jpg", "b.jpg", "c.jpg"},
		},
		{
			name: "an object removed since the listing is no outcome",
			source: &fakeExportSource{
				objects: map[string]string{"a.jpg": "a", "b.jpg": "b"},
				gone:    map[string]bool{"b.jpg": true},
			},
			want:  app.ExportPass{Written: 1},
			files: map[string]string{"a.jpg": "a"},
			gets:  []string{"a.jpg", "b.jpg"},
		},
		{
			name:   "an empty bucket",
			source: &fakeExportSource{objects: map[string]string{}},
			files:  map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source, sink := tt.source, tt.sink
			if sink == nil {
				sink = newFakeExportSink()
			}
			if sink.files == nil {
				sink.files = map[string][]byte{}
			}
			for p, data := range tt.present {
				sink.files[p] = []byte(data)
			}
			e, outcomes := newTestExporter(t, source, sink, tt.prefix)
			got, err := e.Pass(t.Context())
			if err != nil {
				t.Fatalf("Pass: %v", err)
			}
			if got != tt.want {
				t.Errorf("Pass = %+v, want %+v", got, tt.want)
			}
			if n := got.Written + got.Present + got.Refused + got.Failed; len(*outcomes) != n {
				t.Errorf("%d outcomes reported, %d counted", len(*outcomes), n)
			}
			files := map[string]string{}
			for p, data := range sink.files {
				files[p] = string(data)
			}
			if !maps.Equal(files, tt.files) {
				t.Errorf("destination = %v, want %v", files, tt.files)
			}
			slices.Sort(source.gets)
			if !slices.Equal(source.gets, tt.gets) {
				t.Errorf("read %v, want %v", source.gets, tt.gets)
			}
		})
	}
}

// TestExportNeverDeletes: what is at the destination and not in the bucket
// stays, and so does what the bucket had and has no longer; the bucket is
// only read.
func TestExportNeverDeletes(t *testing.T) {
	t.Parallel()
	source := &fakeExportSource{objects: map[string]string{"a.jpg": "alpha", "b.jpg": "bravo"}}
	sink := newFakeExportSink()
	sink.files["mine.txt"] = []byte("the operator's own")
	e, _ := newTestExporter(t, source, sink, "")
	if got, err := e.Pass(t.Context()); err != nil || got.Written != 2 {
		t.Fatalf("first pass = %+v, %v", got, err)
	}
	// The bucket loses an object; the second pass writes nothing and
	// keeps every file.
	delete(source.objects, "a.jpg")
	got, err := e.Pass(t.Context())
	if err != nil || got != (app.ExportPass{Present: 1}) {
		t.Fatalf("second pass = %+v, %v", got, err)
	}
	for _, p := range []string{"a.jpg", "b.jpg", "mine.txt"} {
		if _, ok := sink.files[p]; !ok {
			t.Errorf("%s was removed from the destination", p)
		}
	}
	if sink.removed != 0 || source.deleted != 0 {
		t.Errorf("removed %d files and %d objects", sink.removed, source.deleted)
	}
}

// TestExportPassFails: a listing that fails, a bucket that is not there and
// a context that ends each end the pass with an error; what was done before
// is counted.
func TestExportPassFails(t *testing.T) {
	t.Parallel()
	refused := errors.New("list: 403 AccessDenied")
	tests := []struct {
		name   string
		source *fakeExportSource
		bucket string
		cancel bool
		want   error
	}{
		{name: "a listing refused", source: &fakeExportSource{objects: map[string]string{"a": "a"}, failList: refused}, bucket: "staging", want: refused},
		{name: "no such bucket", source: &fakeExportSource{objects: map[string]string{}}, bucket: "missing", want: domain.ErrBucketNotFound},
		{name: "the context ended", source: &fakeExportSource{objects: map[string]string{"a": "a"}}, bucket: "staging", cancel: true, want: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var passes []error
			e, err := app.NewExporter(app.ExporterConfig{
				Source: tt.source, Sink: newFakeExportSink(), Bucket: tt.bucket, ETagHash: testETagHash,
				OnPass: func(_ app.ExportPass, err error) { passes = append(passes, err) },
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			if tt.cancel {
				cancel()
			}
			defer cancel()
			if _, err := e.Pass(ctx); !errors.Is(err, tt.want) {
				t.Errorf("Pass error = %v, want %v", err, tt.want)
			}
			if len(passes) != 1 || !errors.Is(passes[0], tt.want) {
				t.Errorf("OnPass saw %v", passes)
			}
		})
	}
}

// TestExportPassEndsWithItsContext: a context that ends while an object is
// read or written ends the pass, which is no failure of the object.
func TestExportPassEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := &fakeExportSource{objects: map[string]string{"a.jpg": "alpha", "b.jpg": "bravo"}}
	sink := &cancellingSink{fakeExportSink: newFakeExportSink(), cancel: cancel}
	e, err := app.NewExporter(app.ExporterConfig{Source: source, Sink: sink, Bucket: "staging", ETagHash: testETagHash})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Pass(ctx)
	if !errors.Is(err, context.Canceled) || got != (app.ExportPass{}) {
		t.Errorf("Pass = %+v, %v; want nothing counted and the context's error", got, err)
	}
}

// cancellingSink ends the pass's context at its first write.
type cancellingSink struct {
	*fakeExportSink
	cancel context.CancelFunc
}

func (s *cancellingSink) Write(context.Context, string, io.Reader, int64) error {
	s.cancel()
	return context.Canceled
}

// TestExportRun: Run passes again after its interval until its context
// ends; with no interval it passes once and returns that pass's error.
func TestExportRun(t *testing.T) {
	t.Parallel()
	t.Run("again and again", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		source := &fakeExportSource{objects: map[string]string{"a.jpg": "alpha"}}
		passes := 0
		e, err := app.NewExporter(app.ExporterConfig{
			Source: source, Sink: newFakeExportSink(), Bucket: "staging", ETagHash: testETagHash,
			OnPass: func(app.ExportPass, error) {
				passes++
				if passes == 3 {
					cancel()
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Run(ctx, time.Millisecond); err != nil {
			t.Errorf("Run = %v", err)
		}
		if passes != 3 {
			t.Errorf("%d passes", passes)
		}
	})
	t.Run("once", func(t *testing.T) {
		t.Parallel()
		refused := errors.New("refused")
		source := &fakeExportSource{objects: map[string]string{}, failList: refused}
		e, err := app.NewExporter(app.ExporterConfig{Source: source, Sink: newFakeExportSink(), Bucket: "staging", ETagHash: testETagHash})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Run(t.Context(), 0); !errors.Is(err, refused) {
			t.Errorf("Run = %v, want %v", err, refused)
		}
		if source.lists != 1 {
			t.Errorf("%d listings", source.lists)
		}
	})
}

// TestNewExporterRefuses: a configuration the exporter cannot work with.
func TestNewExporterRefuses(t *testing.T) {
	t.Parallel()
	source, sink := &fakeExportSource{}, newFakeExportSink()
	tests := []struct {
		name string
		cfg  app.ExporterConfig
	}{
		{name: "no source", cfg: app.ExporterConfig{Sink: sink, Bucket: "staging", ETagHash: testETagHash}},
		{name: "no sink", cfg: app.ExporterConfig{Source: source, Bucket: "staging", ETagHash: testETagHash}},
		{name: "no hash", cfg: app.ExporterConfig{Source: source, Sink: sink, Bucket: "staging"}},
		{name: "no bucket", cfg: app.ExporterConfig{Source: source, Sink: sink, ETagHash: testETagHash}},
		{name: "a bucket that is no name", cfg: app.ExporterConfig{Source: source, Sink: sink, Bucket: "Not_A_Bucket", ETagHash: testETagHash}},
		{name: "a prefix without its slash", cfg: app.ExporterConfig{Source: source, Sink: sink, Bucket: "staging", Prefix: "export", ETagHash: testETagHash}},
		{name: "a prefix from the root", cfg: app.ExporterConfig{Source: source, Sink: sink, Bucket: "staging", Prefix: "/export/", ETagHash: testETagHash}},
		{name: "a prefix as long as a key", cfg: app.ExporterConfig{Source: source, Sink: sink, Bucket: "staging", Prefix: strings.Repeat("p", 1023) + "/", ETagHash: testETagHash}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := app.NewExporter(tt.cfg); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("NewExporter error = %v, want %v", err, domain.ErrInvalidArgument)
			}
		})
	}
}

// TestExportOutcomes: the outcomes, in the order they are counted.
func TestExportOutcomes(t *testing.T) {
	t.Parallel()
	want := []app.ExportOutcome{app.ExportWritten, app.ExportPresent, app.ExportRefused, app.ExportFailed}
	if got := app.ExportOutcomes(); !slices.Equal(got, want) {
		t.Errorf("ExportOutcomes = %v", got)
	}
}

// FuzzExportPath: a key becomes a path only below its prefix, and a path it
// becomes is portable - relative, of portable names, never "." or "..", and
// no longer than a key - and is the rest of the key, so that two keys never
// share one.
func FuzzExportPath(f *testing.F) {
	for _, seed := range [][2]string{
		{"", "a.jpg"},
		{"export/", "export/a/b.jpg"},
		{"", "../etc/passwd"},
		{"", "/abs"},
		{"", "CON.jpg"},
		{"", "a\\b"},
		{"", "a/./b"},
		{"x/", "y/z"},
		{"", "a/"},
		{"", "nul"},
		{"", "C:/x"},
		{"", strings.Repeat("a/", 40) + "b"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, prefix, key string) {
		p, err := app.ExportPath(prefix, key)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("error %v does not wrap ErrInvalidArgument", err)
			}
			return
		}
		if prefix+p != key {
			t.Fatalf("ExportPath(%q, %q) = %q, not the rest of the key", prefix, key, p)
		}
		if path.IsAbs(p) || path.Clean(p) != p || p == "." || strings.HasPrefix(p, "..") || strings.ContainsAny(p, "\\:") {
			t.Fatalf("ExportPath(%q, %q) = %q, which is no clean relative path", prefix, key, p)
		}
		segments := strings.Split(p, "/")
		if len(segments) > app.MaxExportDepth {
			t.Fatalf("%q has %d segments", p, len(segments))
		}
		for _, s := range segments {
			if s == "" || s[0] == '.' || s[len(s)-1] == '.' || len(s) > 255 {
				t.Fatalf("%q has the segment %q", p, s)
			}
		}
	})
}
