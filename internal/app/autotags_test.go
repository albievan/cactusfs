package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/netip"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// Automatic tags (ADR-0054): an upload through the management API is given
// original_filepath, original_filename, original_clientuploadip and
// filetype by the store; no client sets, replaces or removes them.

// pngBytes begin as a PNG does.
var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR and the rest of a picture")

// from is principal as a client at addr, as the listener decided it.
func from(p iam.Principal, addr string) iam.Principal {
	if addr != "" {
		p.Session.SourceIP = netip.MustParseAddr(addr)
	}
	return p
}

// adminPut stores data at bucketName/key as principal through the
// management API's way of uploading: with automatic tags.
func adminPut(ctx context.Context, f *fixture, p iam.Principal, bucketName, key, path string, data []byte, own []object.Tag) (object.Version, error) {
	return f.objects.Put(ctx, p, app.PutInput{
		Bucket: bucketName, Key: key, Body: bytes.NewReader(data), Size: int64(len(data)), ContentType: "application/octet-stream",
		Tags: own, Automatic: &app.AutomaticInput{OriginalPath: path},
		Verify: func() (string, error) { return partTag(data), nil },
	})
}

func TestAutomaticTags(t *testing.T) {
	t.Parallel()
	six := tags("a", "1", "b", "1", "c", "1", "d", "1", "e", "1", "f", "1")
	seven := append(tags("g", "1"), six...)
	eight := append(tags("h", "1"), seven...)
	tests := []struct {
		name      string
		principal iam.Principal
		in        app.PutInput
		rules     *bucket.TagRules
		want      map[string]string
		err       error
		words     string
	}{
		{
			name: "all four", principal: from(porttest.Root(), "::ffff:192.0.2.7"),
			in: app.PutInput{
				Key: "photos/beach.png", Body: bytes.NewReader(pngBytes), Size: int64(len(pngBytes)),
				Automatic: &app.AutomaticInput{OriginalPath: `C:\Users\Ann\Beach #1.png`}, Tags: tags("project", "apollo"),
			},
			want: map[string]string{
				"project": "apollo", "original_filepath": "C:/Users/Ann/Beach _1.png", "original_filename": "Beach _1.png",
				"original_clientuploadip": "192.0.2.7", "filetype": "image",
			},
		},
		{
			name: "no path: no original_filepath, the key's name", principal: from(porttest.Root(), "2001:DB8::1"),
			in:   app.PutInput{Key: "in/2026/Data #1.json", Body: strings.NewReader(`{"a":1}`), Size: 7, Automatic: &app.AutomaticInput{}},
			want: map[string]string{"original_clientuploadip": "2001:db8::1", "filetype": "json", "original_filename": "Data _1.json"},
		},
		{
			name: "no address, no tag", principal: porttest.Root(),
			in:   app.PutInput{Key: "k", Body: strings.NewReader(""), Size: 0, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			want: map[string]string{"original_filepath": "k", "original_filename": "k", "filetype": "empty"},
		},
		{
			name: "size not declared", principal: porttest.Root(),
			in:   app.PutInput{Key: "k", Body: strings.NewReader("a,b\n1,2\n"), Size: -1, ContentType: "text/csv", Automatic: &app.AutomaticInput{}},
			want: map[string]string{"filetype": "csv", "original_filename": "k"},
		},
		{
			name: "S3 gives none", principal: from(porttest.Root(), "192.0.2.7"),
			in:   app.PutInput{Key: "k", Body: bytes.NewReader(pngBytes), Size: int64(len(pngBytes)), Tags: tags("x", "1")},
			want: map[string]string{"x": "1"},
		},
		{
			name: "a path ending in a separator: the key's name", principal: porttest.Root(),
			in:   app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Automatic: &app.AutomaticInput{OriginalPath: `C:\photos\`}},
			want: map[string]string{"original_filepath": "C:/photos/", "original_filename": "k", "filetype": "text"},
		},
		{
			name: "a key ending in a slash, no path: no name", principal: porttest.Root(),
			in:   app.PutInput{Key: "folder/", Body: strings.NewReader(""), Size: 0, Automatic: &app.AutomaticInput{}},
			want: map[string]string{"filetype": "empty"},
		},
		{
			name: "a long path keeps its name whole", principal: porttest.Root(),
			in: app.PutInput{
				Key: "k", Body: strings.NewReader("x"), Size: 1,
				Automatic: &app.AutomaticInput{OriginalPath: strings.Repeat("d/", 200) + "Report Q4.TXT"},
			},
			want: map[string]string{
				"original_filepath": ".../" + (strings.Repeat("d/", 200) + "Report Q4.TXT")[400+13-252:],
				"original_filename": "Report Q4.TXT", "filetype": "text",
			},
		},
		{
			name: "six of the client's own", principal: from(porttest.Root(), "192.0.2.7"),
			in: app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: six, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			want: map[string]string{
				"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1",
				"original_filepath": "k", "original_filename": "k", "original_clientuploadip": "192.0.2.7", "filetype": "text",
			},
		},
		{
			name: "seven of the client's own", principal: from(porttest.Root(), "192.0.2.7"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: seven, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			err: domain.ErrInvalidTag, words: "at most 6 of your own: 4 are set by the store",
		},
		{
			name: "seven of the client's own without a path", principal: from(porttest.Root(), "192.0.2.7"),
			in: app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: seven, Automatic: &app.AutomaticInput{}},
			want: map[string]string{
				"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1",
				"original_clientuploadip": "192.0.2.7", "filetype": "text", "original_filename": "k",
			},
		},
		{
			// The path names no file, so the name falls back to the key's:
			// four automatic tags, room for six.
			name: "seven of the client's own, a path ending in a separator", principal: from(porttest.Root(), "192.0.2.7"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: seven, Automatic: &app.AutomaticInput{OriginalPath: `C:\photos\`}},
			err: domain.ErrInvalidTag, words: "at most 6 of your own: 4 are set by the store",
		},
		{
			// A key ending in a slash and no path give no name: two
			// automatic tags, room for eight.
			name: "eight of the client's own, a key ending in a slash, no path", principal: from(porttest.Root(), "192.0.2.7"),
			in: app.PutInput{Key: "folder/", Body: strings.NewReader("x"), Size: 1, Tags: eight, Automatic: &app.AutomaticInput{}},
			want: map[string]string{
				"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1", "h": "1",
				"original_clientuploadip": "192.0.2.7", "filetype": "text",
			},
		},
		{
			name: "eight of the client's own without a path", principal: from(porttest.Root(), "192.0.2.7"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: eight, Automatic: &app.AutomaticInput{}},
			err: domain.ErrInvalidTag, words: "at most 7 of your own: 3 are set by the store",
		},
		{
			name: "eight of the client's own", principal: from(porttest.Root(), "192.0.2.7"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: eight, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			err: domain.ErrInvalidTag, words: "at most 6 of your own: 4 are set by the store",
		},
		{
			name: "a reserved key, through the management API", principal: porttest.Root(),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("filetype", "pdf"), Automatic: &app.AutomaticInput{}},
			err: domain.ErrInvalidTag, words: "set by the store",
		},
		{
			name: "a reserved key from who may not put: denied first", principal: allowing("s3:GetObject"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("filetype", "pdf")},
			err: domain.ErrAccessDenied,
		},
		{
			name: "original_filename, through the management API", principal: porttest.Root(),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("original_filename", "k"), Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			err: domain.ErrInvalidTag, words: "set by the store",
		},
		{
			name: "original_filename, through S3, in another case", principal: porttest.Root(),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("Original_FileName", "k")},
			err: domain.ErrInvalidTag, words: "set by the store",
		},
		{
			name: "a reserved key, through S3, in another case", principal: porttest.Root(),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("Original_ClientUploadIP", "10.0.0.1")},
			err: domain.ErrInvalidTag, words: "set by the store",
		},
		{
			name: "lowercase keeps the path's case", principal: porttest.Root(), rules: &bucket.TagRules{Lowercase: true},
			in:   app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("Stage", "Draft"), Automatic: &app.AutomaticInput{OriginalPath: "My Files/K.txt"}},
			want: map[string]string{"stage": "draft", "original_filepath": "My Files/K.txt", "original_filename": "K.txt", "filetype": "text"},
		},
		{
			name: "catalogue_only leaves them be", principal: porttest.Root(), rules: &bucket.TagRules{CatalogueOnly: true},
			in:   app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			want: map[string]string{"original_filepath": "k", "original_filename": "k", "filetype": "text"},
		},
		{
			name: "required original_filename, met", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "original_filename"}}},
			in:    app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Automatic: &app.AutomaticInput{OriginalPath: "a/b.txt"}},
			want:  map[string]string{"original_filepath": "a/b.txt", "original_filename": "b.txt", "filetype": "text"},
		},
		{
			name: "required original_filename, met without a path", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "original_filename"}}},
			in:    app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Automatic: &app.AutomaticInput{}},
			want:  map[string]string{"original_filename": "k", "filetype": "text"},
		},
		{
			name: "required original_filename, an S3 upload", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "original_filename"}}},
			in:    app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1},
			err:   domain.ErrTagRule,
		},
		{
			name: "required filetype, met", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype", Values: []string{"image", "pdf"}}}},
			in:    app.PutInput{Key: "k", Body: bytes.NewReader(pngBytes), Size: int64(len(pngBytes)), Automatic: &app.AutomaticInput{}},
			want:  map[string]string{"filetype": "image", "original_filename": "k"},
		},
		{
			name: "required filetype, another", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype", Values: []string{"pdf"}}}},
			in:    app.PutInput{Key: "k", Body: bytes.NewReader(pngBytes), Size: int64(len(pngBytes)), Automatic: &app.AutomaticInput{}},
			err:   domain.ErrTagRule,
		},
		{
			name: "required filetype, an S3 upload", principal: porttest.Root(),
			rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: "filetype"}}},
			in:    app.PutInput{Key: "k", Body: bytes.NewReader(pngBytes), Size: int64(len(pngBytes))},
			err:   domain.ErrTagRule,
		},
		{
			name: "no s3:PutObjectTagging asked for them", principal: from(allowing("s3:PutObject"), "192.0.2.9"),
			in:   app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Automatic: &app.AutomaticInput{OriginalPath: "k"}},
			want: map[string]string{"original_filepath": "k", "original_filename": "k", "original_clientuploadip": "192.0.2.9", "filetype": "text"},
		},
		{
			name: "the client's own still ask it", principal: allowing("s3:PutObject"),
			in:  app.PutInput{Key: "k", Body: strings.NewReader("x"), Size: 1, Tags: tags("x", "1"), Automatic: &app.AutomaticInput{}},
			err: domain.ErrAccessDenied,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			f.createBucket(t, "b")
			if tt.rules != nil {
				f.setTagRules(ctx, t, "b", *tt.rules)
			}
			in := tt.in
			in.Bucket = "b"
			v, err := f.objects.Put(ctx, tt.principal, in)
			if tt.err != nil {
				if !errors.Is(err, tt.err) || !strings.Contains(errString(err), tt.words) {
					t.Fatalf("Put = %v, want %v saying %q", err, tt.err, tt.words)
				}
				if _, err := f.meta.GetObject(ctx, "b", "k"); !errors.Is(err, domain.ErrObjectNotFound) {
					t.Errorf("a refused upload was stored: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if !maps.Equal(v.Tags, tt.want) {
				t.Errorf("tags = %v, want %v", v.Tags, tt.want)
			}
			stored, err := f.objects.Tags(ctx, porttest.Root(), app.LockInput{Bucket: "b", Key: in.Key})
			if err != nil || !maps.Equal(stored.Tags, tt.want) {
				t.Errorf("stored tags = %v, %v; want %v", stored.Tags, err, tt.want)
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestAutomaticTagsAreKept: no change of the tag set replaces or removes
// them, no client gives one of their keys on any path, and a copy carries
// them as lineage.
func TestAutomaticTagsAreKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.createBucket(t, "b")
	f.createBucket(t, "dst")
	root := from(porttest.Root(), "192.0.2.7")
	if _, err := adminPut(ctx, f, root, "b", "k", "docs/k.png", pngBytes, tags("stage", "draft")); err != nil {
		t.Fatal(err)
	}
	automatic := map[string]string{
		"original_filepath": "docs/k.png", "original_filename": "k.png", "original_clientuploadip": "192.0.2.7", "filetype": "image",
	}
	with := func(own map[string]string) map[string]string {
		out := maps.Clone(automatic)
		maps.Copy(out, own)
		return out
	}
	at := app.LockInput{Bucket: "b", Key: "k"}

	steps := []struct {
		name string
		do   func() (object.Version, error)
		want map[string]string
		err  error
	}{
		{"replaced", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("team", "web"))
		}, with(map[string]string{"team": "web"}), nil},
		{"read, changed and sent back whole", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("team", "ops", "original_filepath", "docs/k.png",
				"original_filename", "k.png", "original_clientuploadip", "192.0.2.7", "filetype", "image"))
		}, with(map[string]string{"team": "ops"}), nil},
		{"six beside four echoed", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("a", "1", "b", "1", "c", "1", "d", "1", "e", "1", "f", "1",
				"original_filepath", "docs/k.png", "original_filename", "k.png", "filetype", "image"))
		}, with(map[string]string{"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1"}), nil},
		{"seven beside four", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("a", "1", "b", "1", "c", "1", "d", "1", "e", "1", "f", "1", "g", "1"))
		}, nil, domain.ErrInvalidTag},
		{"original_filename with another value", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("team", "ops", "original_filename", "other.png"))
		}, nil, domain.ErrInvalidTag},
		{"an echo with another value", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("team", "ops", "filetype", "pdf"))
		}, nil, domain.ErrInvalidTag},
		{"removed", func() (object.Version, error) { return f.objects.SetTags(ctx, porttest.Root(), at, nil) }, automatic, nil},
		{"a reserved key set", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("FileType", "pdf"))
		}, nil, domain.ErrInvalidTag},
		{"original_filename set in another case", func() (object.Version, error) {
			return f.objects.SetTags(ctx, porttest.Root(), at, tags("ORIGINAL_FILENAME", "k.png"))
		}, nil, domain.ErrInvalidTag},
	}
	for _, step := range steps {
		v, err := step.do()
		if !errors.Is(err, step.err) || (step.err == nil && err != nil) {
			t.Errorf("%s = %v, want %v", step.name, err, step.err)
			continue
		}
		if step.err == nil && !maps.Equal(v.Tags, step.want) {
			t.Errorf("%s: tags = %v, want %v", step.name, v.Tags, step.want)
		}
	}
	if got, err := f.objects.Tags(ctx, porttest.Root(), at); err != nil || !maps.Equal(got.Tags, automatic) {
		t.Errorf("tags at the end = %v, %v; want %v", got.Tags, err, automatic)
	}

	// A copy carries them without s3:PutObjectTagging on its target.
	copier := allowing("s3:GetObject", "s3:GetObjectTagging", "s3:PutObject")
	out, err := f.objects.Copy(ctx, copier, app.CopyInput{
		Source: app.GetInput{Bucket: "b", Key: "k"}, Destination: app.PutInput{Bucket: "dst", Key: "copy"}, Digest: tagged,
	})
	if err != nil || !maps.Equal(out.Version.Tags, automatic) {
		t.Errorf("Copy = %v, %v; want the tags %v", out.Version.Tags, err, automatic)
	}
	// Tags given in their place are a client's.
	_, err = f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
		Source: app.GetInput{Bucket: "b", Key: "k"}, Destination: app.PutInput{Bucket: "dst", Key: "replaced", Tags: tags("filetype", "pdf")},
		ReplaceTags: true, Digest: tagged,
	})
	if !errors.Is(err, domain.ErrInvalidTag) {
		t.Errorf("Copy REPLACE with a reserved key = %v, want ErrInvalidTag", err)
	}
	// ... but for one of the source's, repeated unchanged.
	echoed, err := f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
		Source: app.GetInput{Bucket: "b", Key: "k"}, Destination: app.PutInput{Bucket: "dst", Key: "echoed", Tags: tags("x", "1", "filetype", "image")},
		ReplaceTags: true, Digest: tagged,
	})
	if err != nil || !maps.Equal(echoed.Version.Tags, map[string]string{"x": "1", "filetype": "image"}) {
		t.Errorf("Copy REPLACE repeating the source's filetype = %v, %v", echoed.Version.Tags, err)
	}
	replaced, err := f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
		Source: app.GetInput{Bucket: "b", Key: "k"}, Destination: app.PutInput{Bucket: "dst", Key: "replaced", Tags: tags("x", "1")},
		ReplaceTags: true, Digest: tagged,
	})
	if err != nil || !maps.Equal(replaced.Version.Tags, map[string]string{"x": "1"}) {
		t.Errorf("Copy REPLACE = %v, %v", replaced.Version.Tags, err)
	}
}

// TestMultipartUploadsDropAutomaticTags: a multipart upload's client - a
// copy through one, with the tags read from its source - may send the
// automatic tags, which are left out, never stored (ADR-0054 "As built"
// item 9); its own are kept.
func TestMultipartUploadsDropAutomaticTags(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		given []object.Tag
		want  map[string]string
	}{
		{"none", nil, map[string]string{}},
		{"own only", tags("stage", "draft"), map[string]string{"stage": "draft"}},
		{
			"the source's, read back", tags("stage", "draft", "filetype", "image", "original_filepath", "a/b.png",
				"original_filename", "b.png", "original_clientuploadip", "192.0.2.7"),
			map[string]string{"stage": "draft"},
		},
		{"in another case", tags("FileType", "pdf", "Original_Filename", "b.png"), map[string]string{}},
		{
			"seven of its own beside four", tags("a", "1", "b", "1", "c", "1", "d", "1", "e", "1", "f", "1", "g", "1", "filetype", "image",
				"original_filepath", "x", "original_filename", "x", "original_clientuploadip", "10.0.0.1"),
			map[string]string{"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			f.createBucket(t, "b")
			upload, err := f.objects.CreateUpload(ctx, porttest.Root(), app.CreateUploadInput{Bucket: "b", Key: "m", Tags: tt.given})
			if err != nil {
				t.Fatalf("CreateUpload: %v", err)
			}
			if len(upload.Tags) != len(tt.want) || (len(tt.want) > 0 && !maps.Equal(upload.Tags, tt.want)) {
				t.Errorf("the upload's tags = %v, want %v", upload.Tags, tt.want)
			}
			v := f.complete(t, upload, f.uploadPart(t, upload, 1, []byte("the whole of it")))
			if len(v.Tags) != len(tt.want) || (len(tt.want) > 0 && !maps.Equal(v.Tags, tt.want)) {
				t.Errorf("the completed version's tags = %v, want %v", v.Tags, tt.want)
			}
		})
	}
}

// TestAutomaticTagsOfAnOldClientTag: a tag of an automatic key that a
// client set before the keys were reserved is kept as theirs are.
func TestAutomaticTagsOfAnOldClientTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.createBucket(t, "b")
	v := f.put(t, "b", "k", []byte("x"))
	if _, err := f.meta.SetTags(ctx, "b", "k", v.Ref(), map[string]string{"FileType": "mine", "a": "1"}); err != nil {
		t.Fatal(err)
	}
	got, err := f.objects.SetTags(ctx, porttest.Root(), app.LockInput{Bucket: "b", Key: "k"}, tags("b", "2"))
	if err != nil || !maps.Equal(got.Tags, map[string]string{"FileType": "mine", "b": "2"}) {
		t.Errorf("SetTags = %v, %v", got.Tags, err)
	}
}

// TestPutReadsTheHeadOnce: the head an upload with automatic tags reads is
// given back in front of the rest, so that the bytes stored and the entity
// tag are those sent, whatever the size; the upload limits still refuse.
func TestPutReadsTheHeadOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.createBucket(t, "b")
	for _, size := range []int{0, 1, 4095, 4096, 4097, 64 << 10, 5 << 20} {
		for _, declared := range []bool{true, false} {
			data := randomBytes(t, size)
			n := int64(size)
			if !declared {
				n = -1
			}
			key := "k"
			v, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
				Bucket: "b", Key: key, Body: iotestHalf(data), Size: n, Automatic: &app.AutomaticInput{},
				Verify: func() (string, error) { return partTag(data), nil },
			})
			if err != nil {
				t.Fatalf("Put of %d bytes (declared %v): %v", size, declared, err)
			}
			if v.Size != int64(size) || v.ETag != partTag(data) {
				t.Errorf("%d bytes: stored %d bytes, ETag %s; want %s", size, v.Size, v.ETag, partTag(data))
			}
			got, _, err := f.get("b", key, nil)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("%d bytes (declared %v): read back %d bytes, %v", size, declared, len(got), err)
			}
			if size == 0 && v.Tags["filetype"] != "empty" {
				t.Errorf("the filetype of nothing = %q", v.Tags["filetype"])
			}
		}
	}

	// A body that fails within its head fails the upload, as it would
	// have without automatic tags.
	broken := io.MultiReader(strings.NewReader("abc"), brokenBody{errors.New("connection reset")})
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "b", Key: "broken", Body: broken, Size: 10, Automatic: &app.AutomaticInput{},
	}); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("Put of a body that failed = %v", err)
	}
}

// iotestHalf reads data at most half of what is asked each time, so that
// the head is read in more than one read.
func iotestHalf(data []byte) io.Reader { return &halfReader{r: bytes.NewReader(data)} }

type halfReader struct{ r io.Reader }

func (h *halfReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:(len(p)+1)/2]
	}
	return h.r.Read(p)
}

type brokenBody struct{ err error }

func (f brokenBody) Read([]byte) (int, error) { return 0, f.err }

// TestAutomaticTagsKeepTheLimits: a declared size over the upload limit is
// refused before a byte of the body is read, and a stream over it is cut,
// with automatic tags as without.
func TestAutomaticTagsKeepTheLimits(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	ctx := context.Background()
	_, err := f.objects.Put(ctx, limitedBen, app.PutInput{
		Bucket: "b", Key: "declared", Body: unreadBody{t}, Size: limitDefault + 1, Automatic: &app.AutomaticInput{},
	})
	if !tooLarge(err, limitDefault) {
		t.Errorf("a declared size over the limit = %v", err)
	}
	data := make([]byte, limitDefault+1)
	_, err = f.objects.Put(ctx, limitedBen, app.PutInput{
		Bucket: "b", Key: "stream", Body: bytes.NewReader(data), Size: -1, Automatic: &app.AutomaticInput{},
		Verify: func() (string, error) { return partTag(data), nil },
	})
	if !tooLarge(err, limitDefault) {
		t.Errorf("a stream over the limit = %v", err)
	}
	// The quota is asked before the head is read, too.
	q := newQuotaFixture(t, nil)
	q.setQuota(t, 10)
	if _, err := q.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "b", Key: "over", Body: unreadBody{t}, Size: 11, Automatic: &app.AutomaticInput{},
	}); !errors.Is(err, domain.ErrQuotaExceeded) {
		t.Errorf("a declared size over the quota = %v, want ErrQuotaExceeded", err)
	}
	if f.committed(t, "b", "declared") || f.committed(t, "b", "stream") {
		t.Error("an upload over the limit was committed")
	}
}

// TestTransformationsCarryAutomaticTags: a transformation's copy of an
// upload of the management API carries its automatic tags as lineage: an
// owner who may not tag the target still gets the copy. The source's
// automatic original_filename is the copy's, unchanged; a source without
// one - an S3 upload, or an admin upload given no path - gives the copy
// the name of the source's key, as before (ADR-0052 item 6). Never two
// values, and a source of four automatic tags and six of its own still
// leaves room, for nothing is added.
func TestTransformationsCarryAutomaticTags(t *testing.T) {
	t.Parallel()
	six := tags("a", "1", "b", "1", "c", "1", "d", "1", "e", "1", "f", "1")
	tests := []struct {
		name   string
		in     app.PutInput
		mayTag bool
		// target, when set, are the tag rules of the copy's bucket.
		target *bucket.TagRules
		want   map[string]string
	}{
		{
			name: "the source's name kept, not the key's",
			in:   app.PutInput{Key: "0231231.jpg", Automatic: &app.AutomaticInput{OriginalPath: `D:\shoots\Beach Day.JPG`}},
			want: map[string]string{
				bucket.TagOriginalFilename: "Beach Day.JPG", "original_filepath": "D:/shoots/Beach Day.JPG", "filetype": "text",
			},
		},
		{
			name:   "a target that lower-cases its tags keeps the name's case",
			in:     app.PutInput{Key: "0231231.jpg", Automatic: &app.AutomaticInput{OriginalPath: `D:\shoots\Beach Day.JPG`}},
			target: &bucket.TagRules{Lowercase: true},
			want: map[string]string{
				bucket.TagOriginalFilename: "Beach Day.JPG", "original_filepath": "D:/shoots/Beach Day.JPG", "filetype": "text",
			},
		},
		{
			name:   "a target that takes only the catalogue's tags, with no entry for them",
			in:     app.PutInput{Key: "0231231.jpg", Automatic: &app.AutomaticInput{OriginalPath: "shoots/first.jpg"}},
			target: &bucket.TagRules{CatalogueOnly: true},
			want: map[string]string{
				bucket.TagOriginalFilename: "first.jpg", "original_filepath": "shoots/first.jpg", "filetype": "text",
			},
		},
		{
			name: "an admin upload without a path: the key's name",
			in:   app.PutInput{Key: "0231231.jpg", Automatic: &app.AutomaticInput{}},
			want: map[string]string{bucket.TagOriginalFilename: "0231231.jpg", "filetype": "text"},
		},
		{
			name: "an S3 upload: the key's name",
			in:   app.PutInput{Key: "0231231.jpg"},
			want: map[string]string{bucket.TagOriginalFilename: "0231231.jpg"},
		},
		{
			name: "six of its own beside four: room left",
			in: app.PutInput{
				Key: "0231231.jpg", Tags: six, Automatic: &app.AutomaticInput{OriginalPath: "shoots/first.jpg"},
			},
			mayTag: true,
			want: map[string]string{
				"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1",
				bucket.TagOriginalFilename: "first.jpg", "original_filepath": "shoots/first.jpg", "filetype": "text",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			rules := f.set(t, alice(), albiesRule())
			if !tt.mayTag {
				f.users.set(func() {
					id := f.users.users["alice"]
					id.Policies = append(id.Policies, iam.Document{Version: iam.PolicyVersion, Statements: []iam.Statement{{
						Effect: iam.Deny, Actions: []string{"s3:PutObjectTagging"}, Resources: []string{"arn:aws:s3:::catalogue/*"},
					}}})
					f.users.users["alice"] = id
				})
			}
			if tt.target != nil {
				f.setTagRules(t.Context(), t, "catalogue", *tt.target)
			}
			source := f.putObject(t, tt.in)
			ref := source.Ref()
			result := f.apply(t, rules, "0231231.jpg", &ref)
			if result.Outcome != app.TransformCopied {
				t.Fatalf("Apply = %+v", result)
			}
			if !maps.Equal(result.Copy.Tags, tt.want) {
				t.Errorf("the copy's tags = %v, want %v", result.Copy.Tags, tt.want)
			}
		})
	}
}

// TestCopiesOfCopiesKeepTheFirstName: no rule copies a transformation's
// copy (ADR-0044, transform_output) - a second rule over the copies'
// bucket skips them - but a copy of a copy is made when the copy is copied
// back with its metadata replaced (S3 CopyObject, REPLACE) and the rule
// takes that. The copy of the copy of an admin upload keeps the first name
// - the store's own account travels with the path it comes from - while
// that of an S3 upload, whose name is lineage and no upload's, is given
// the name of its own source's key. Always one value.
func TestCopiesOfCopiesKeepTheFirstName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   app.PutInput
		want string
	}{
		{
			name: "of an admin upload",
			in:   app.PutInput{Key: "0231231.jpg", Automatic: &app.AutomaticInput{OriginalPath: `D:\shoots\Beach Day.JPG`}},
			want: "Beach Day.JPG",
		},
		{name: "of an S3 upload", in: app.PutInput{Key: "0231231.jpg"}, want: "0231232.jpg"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newTransformFixture(t, 0)
			if err := f.buckets.Create(ctx, porttest.Root(), "archive"); err != nil {
				t.Fatal(err)
			}
			rules := f.set(t, alice(), albiesRule())
			source := f.putObject(t, tt.in)
			ref := source.Ref()
			copied := f.apply(t, rules, "0231231.jpg", &ref)
			if copied.Outcome != app.TransformCopied {
				t.Fatalf("Apply = %+v", copied)
			}
			copyRef := copied.Copy.Ref()

			// A second rule, over catalogue, does not copy the copy.
			second, err := f.svc.Put(ctx, alice(), "catalogue", []bucket.TransformRule{{
				Label: "again", Enabled: true, Name: folderItem(), TargetBucket: "archive",
			}})
			if err != nil {
				t.Fatalf("Put of the second rule: %v", err)
			}
			again, err := f.exec.Apply(ctx, app.TransformApply{
				Bucket: "catalogue", Key: copied.TargetKey, Version: &copyRef, Rules: second, Rule: second.Rules[0],
			})
			if err != nil || again.Outcome != app.TransformSkipped || again.Reason != app.ReasonTransformOutput {
				t.Fatalf("Apply of the second rule to a copy = %+v, %v; want skipped transform_output", again, err)
			}

			// Copied back with its metadata replaced, its tags carried, it
			// is a source the rule takes.
			back, err := f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
				Source: app.GetInput{Bucket: "catalogue", Key: copied.TargetKey}, Destination: app.PutInput{Bucket: "uploads", Key: "0231232.jpg"},
				ReplaceMetadata: true, Digest: tagged,
			})
			if err != nil {
				t.Fatalf("Copy back: %v", err)
			}
			backRef := back.Version.Ref()
			twice := f.apply(t, rules, "0231232.jpg", &backRef)
			if twice.Outcome != app.TransformCopied {
				t.Fatalf("Apply to the copy copied back = %+v", twice)
			}
			names := 0
			for key := range twice.Copy.Tags {
				if strings.EqualFold(key, bucket.TagOriginalFilename) {
					names++
				}
			}
			if got := twice.Copy.Tags[bucket.TagOriginalFilename]; got != tt.want || names != 1 {
				t.Errorf("the copy of the copy's original_filename = %q (%d of the key), want %q once (all: %v)", got, names, tt.want, twice.Copy.Tags)
			}
		})
	}
}
