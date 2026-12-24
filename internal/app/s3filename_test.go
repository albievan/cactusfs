package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// The bucket setting S3OriginalFilename (ADR-0054 item 12, PLAN BS.14):
// S3 uploads - PutObject, and the object CompleteMultipartUpload makes -
// get original_filename, the key's file name, where the client's own tags
// leave room for it; off, an S3 upload carries exactly its client's tags.

// ownTags are n tags of a client's own.
func ownTags(n int) []object.Tag {
	out := make([]object.Tag, 0, n)
	for i := range n {
		out = append(out, object.Tag{Key: fmt.Sprintf("t%d", i), Value: "v"})
	}
	return out
}

// withName is the tag map of own with original_filename = name beside it.
func withName(own []object.Tag, name string) map[string]string {
	out := map[string]string{}
	for _, tag := range own {
		out[tag.Key] = tag.Value
	}
	if name != "" {
		out[object.TagOriginalFilename] = name
	}
	return out
}

// s3Put stores data as an S3 upload does: no automatic input, no replica.
func s3Put(ctx context.Context, f *fixture, key string, data []byte, own []object.Tag) (object.Version, error) {
	return f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "b", Key: key, Body: bytes.NewReader(data), Size: int64(len(data)), Tags: own,
		Verify: func() (string, error) { return partTag(data), nil },
	})
}

func TestS3UploadsGetTheirFilename(t *testing.T) {
	t.Parallel()
	on := &bucket.TagRules{S3OriginalFilename: true}
	tests := []struct {
		name  string
		rules *bucket.TagRules
		key   string
		own   []object.Tag
		want  map[string]string
		err   error
	}{
		{name: "no rules", key: "photos/Beach Day.JPG", want: map[string]string{}},
		{
			name: "rules without the setting", rules: &bucket.TagRules{Lowercase: true}, key: "photos/a.txt", own: tags("Stage", "Draft"),
			want: map[string]string{"stage": "draft"},
		},
		{name: "on, no tags of its own", rules: on, key: "photos/Beach Day.JPG", want: withName(nil, "Beach Day.JPG")},
		{name: "on, a key without a folder", rules: on, key: "Data _1.json", want: withName(nil, "Data _1.json")},
		{name: "on, beside its own", rules: on, key: "a/b.txt", own: tags("stage", "draft"), want: withName(tags("stage", "draft"), "b.txt")},
		{name: "on, nine of its own: added", rules: on, key: "a/b.txt", own: ownTags(9), want: withName(ownTags(9), "b.txt")},
		{name: "on, ten of its own: left off, not refused", rules: on, key: "a/b.txt", own: ownTags(10), want: withName(ownTags(10), "")},
		{name: "on, a key ending in a slash: none", rules: on, key: "folder/", want: map[string]string{}},
		{
			name: "on and lower-casing: the name keeps its case", rules: &bucket.TagRules{Lowercase: true, S3OriginalFilename: true},
			key: "a/Beach Day.JPG", own: tags("Stage", "Draft"), want: map[string]string{"stage": "draft", object.TagOriginalFilename: "Beach Day.JPG"},
		},
		{
			name: "on and catalogue only: the name is not the catalogue's", rules: &bucket.TagRules{CatalogueOnly: true, S3OriginalFilename: true},
			key: "a/b.txt", want: withName(nil, "b.txt"),
		},
		{
			name: "on: required original_filename is met", rules: &bucket.TagRules{S3OriginalFilename: true, Required: []bucket.RequiredTag{{Key: object.TagOriginalFilename}}},
			key: "a/b.txt", want: withName(nil, "b.txt"),
		},
		{
			name: "off: required original_filename is unmet", rules: &bucket.TagRules{Required: []bucket.RequiredTag{{Key: object.TagOriginalFilename}}},
			key: "a/b.txt", err: domain.ErrTagRule,
		},
		{
			name: "on, ten of its own: required original_filename is unmet", rules: &bucket.TagRules{S3OriginalFilename: true, Required: []bucket.RequiredTag{{Key: object.TagOriginalFilename}}},
			key: "a/b.txt", own: ownTags(10), err: domain.ErrTagRule,
		},
		{name: "on: a client still may not set it", rules: on, key: "a/b.txt", own: tags(object.TagOriginalFilename, "b.txt"), err: domain.ErrInvalidTag},
		{name: "on: nor in another case", rules: on, key: "a/b.txt", own: tags("Original_Filename", "x"), err: domain.ErrInvalidTag},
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
			v, err := s3Put(ctx, f, tt.key, []byte("x"), tt.own)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("Put = %v, want %v", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if len(v.Tags) != len(tt.want) || (len(tt.want) > 0 && !maps.Equal(v.Tags, tt.want)) {
				t.Errorf("tags = %v, want %v", v.Tags, tt.want)
			}
		})
	}
}

func TestS3MultipartUploadsGetTheirFilename(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		rules *bucket.TagRules
		given []object.Tag
		want  map[string]string
	}{
		{name: "off", rules: &bucket.TagRules{}, given: tags("stage", "draft"), want: map[string]string{"stage": "draft"}},
		{name: "on", rules: &bucket.TagRules{S3OriginalFilename: true}, want: withName(nil, "m.bin")},
		{name: "on, nine of its own", rules: &bucket.TagRules{S3OriginalFilename: true}, given: ownTags(9), want: withName(ownTags(9), "m.bin")},
		{name: "on, ten of its own: left off", rules: &bucket.TagRules{S3OriginalFilename: true}, given: ownTags(10), want: withName(ownTags(10), "")},
		{
			// A client copying an object sends the source's tags: the
			// store's own name replaces the dropped one.
			name: "on, a source's automatic tags sent back", rules: &bucket.TagRules{S3OriginalFilename: true},
			given: tags("stage", "draft", "original_filename", "other.png", "filetype", "image"),
			want:  withName(tags("stage", "draft"), "m.bin"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			f.createBucket(t, "b")
			f.setTagRules(ctx, t, "b", *tt.rules)
			upload, err := f.objects.CreateUpload(ctx, porttest.Root(), app.CreateUploadInput{Bucket: "b", Key: "dir/m.bin", Tags: tt.given})
			if err != nil {
				t.Fatalf("CreateUpload: %v", err)
			}
			v := f.complete(t, upload, f.uploadPart(t, upload, 1, []byte("the whole of it")))
			if len(v.Tags) != len(tt.want) || (len(tt.want) > 0 && !maps.Equal(v.Tags, tt.want)) {
				t.Errorf("the completed version's tags = %v, want %v", v.Tags, tt.want)
			}
		})
	}
}

// TestS3FilenameIsNotGivenToCopiesOrAdminUploads: a copy carries its
// source's tags, a replica those its source sent, and an upload of the
// management API its own automatic tags, whatever the setting.
func TestS3FilenameIsNotGivenToCopiesOrAdminUploads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.createBucket(t, "b")
	f.setTagRules(ctx, t, "b", bucket.TagRules{S3OriginalFilename: true})

	// Stored before the setting was on, in another bucket: no name.
	f.createBucket(t, "src")
	data := []byte("source")
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "src", Key: "dir/source.txt", Body: bytes.NewReader(data), Size: int64(len(data)), Tags: tags("stage", "draft"),
	}); err != nil {
		t.Fatal(err)
	}
	copied, err := f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
		Source: app.GetInput{Bucket: "src", Key: "dir/source.txt"}, Destination: app.PutInput{Bucket: "b", Key: "dir/copy.txt"}, Digest: tagged,
	})
	if err != nil || !maps.Equal(copied.Version.Tags, map[string]string{"stage": "draft"}) {
		t.Errorf("a copy's tags = %v, %v; want the source's alone", copied.Version.Tags, err)
	}
	// A copy with tags of its own (REPLACE) is not given one either.
	replaced, err := f.objects.Copy(ctx, porttest.Root(), app.CopyInput{
		Source: app.GetInput{Bucket: "src", Key: "dir/source.txt"}, Destination: app.PutInput{Bucket: "b", Key: "dir/again.txt", Tags: tags("a", "1")},
		ReplaceTags: true, Digest: tagged,
	})
	if err != nil || !maps.Equal(replaced.Version.Tags, map[string]string{"a": "1"}) {
		t.Errorf("a copy with its own tags = %v, %v", replaced.Version.Tags, err)
	}
	// The management API's upload: the path's name, as without the setting.
	v, err := adminPut(ctx, f, porttest.Root(), "b", "k.bin", `C:\Users\a\Beach Day.PNG`, pngBytes, nil)
	if err != nil || v.Tags[object.TagOriginalFilename] != "Beach Day.PNG" || len(v.Tags) != 3 {
		t.Errorf("an admin upload's tags = %v, %v", v.Tags, err)
	}
}

func TestS3FilenameIsNotGivenToReplicas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReplicaFixture(t)
	f.setTagRules(ctx, t, "b", bucket.TagRules{S3OriginalFilename: true})
	data := []byte("copy")
	got, err := f.putCopy(allowing(string(iam.ActionReplicateObject), string(iam.ActionPutObjectTagging)), "b", "dir/k.txt", data, copyOf(t, 7, partTag(data)), func(in *app.PutInput) {
		in.Tags = tags("stage", "draft")
	})
	if err != nil || !maps.Equal(got.Tags, map[string]string{"stage": "draft"}) {
		t.Errorf("a replica's tags = %v, %v; want those its source sent", got.Tags, err)
	}
}
