package s3api

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// setS3OriginalFilename stores tag rules for bucketName that have the
// setting S3OriginalFilename as on says (ADR-0054 item 12).
func (s *testServer) setS3OriginalFilename(t *testing.T, bucketName string, on bool) {
	t.Helper()
	document, err := bucket.TagRules{S3OriginalFilename: on}.Document()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.meta.SetBucketConfig(context.Background(), bucketName, bucket.ConfigTagRules, document); err != nil {
		t.Fatal(err)
	}
}

// ownTagging is an x-amz-tagging header of n tags of a client's own.
func ownTagging(n int) string {
	pairs := make([]string, 0, n)
	for i := range n {
		pairs = append(pairs, fmt.Sprintf("t%d=v", i))
	}
	return strings.Join(pairs, "&")
}

// ownTagMap is the map of ownTagging(n), with original_filename = name
// beside it when name is not "".
func ownTagMap(n int, name string) map[string]string {
	out := map[string]string{}
	for i := range n {
		out[fmt.Sprintf("t%d", i)] = "v"
	}
	if name != "" {
		out[object.TagOriginalFilename] = name
	}
	return out
}

// TestS3UploadsGetTheirFilenameWhereTheBucketSaysSo: PutObject and
// CompleteMultipartUpload give original_filename - the key's file name -
// in a bucket whose tag rules have s3_original_filename on, where the
// client's own tags leave room for it, and never refuse an upload for it;
// off (the default), an S3 upload carries exactly the tags its client set.
func TestS3UploadsGetTheirFilenameWhereTheBucketSaysSo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		on      bool
		key     string
		tagging string
		want    map[string]string
	}{
		{name: "off", key: "photos/Beach%20Day.JPG", tagging: "stage=draft", want: map[string]string{"stage": "draft"}},
		{name: "off, no tags", key: "photos/a.txt", want: map[string]string{}},
		{name: "on", on: true, key: "photos/Beach%20Day.JPG", want: ownTagMap(0, "Beach Day.JPG")},
		{name: "on, beside its own", on: true, key: "a/b.txt", tagging: "stage=draft", want: map[string]string{"stage": "draft", object.TagOriginalFilename: "b.txt"}},
		{name: "on, nine of its own: added", on: true, key: "a/b.txt", tagging: ownTagging(9), want: ownTagMap(9, "b.txt")},
		{name: "on, ten of its own: left off, not refused", on: true, key: "a/b.txt", tagging: ownTagging(10), want: ownTagMap(10, "")},
		{name: "on, a key ending in a slash", on: true, key: "folder/", want: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := newTestServer(t, "")
			s.createBucket("bkt")
			if tt.on {
				s.setS3OriginalFilename(t, "bkt", true)
			}
			headers := map[string]string{}
			if tt.tagging != "" {
				headers["x-amz-tagging"] = tt.tagging
			}
			// PutObject.
			s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/" + tt.key, body: []byte("x"), headers: headers}), http.StatusOK)
			key := strings.ReplaceAll(tt.key, "%20", " ")
			v, err := s.meta.GetObject(ctx, "bkt", key)
			if err != nil || len(v.Tags) != len(tt.want) || (len(tt.want) > 0 && !maps.Equal(v.Tags, tt.want)) {
				t.Errorf("PutObject: tags = %v, %v; want %v", v.Tags, err, tt.want)
			}
			if head := s.mustStatus(s.do(call{method: http.MethodHead, path: "/bkt/" + tt.key}), http.StatusOK); len(tt.want) > 0 &&
				head.header.Get("x-amz-tagging-count") != fmt.Sprint(len(tt.want)) {
				t.Errorf("x-amz-tagging-count = %q, want %d", head.header.Get("x-amz-tagging-count"), len(tt.want))
			}
			if name, ok := tt.want[object.TagOriginalFilename]; ok {
				got := s.mustStatus(s.do(call{method: http.MethodGet, path: "/bkt/" + tt.key + "?tagging"}), http.StatusOK)
				if !strings.Contains(string(got.body), "<Key>original_filename</Key><Value>"+name+"</Value>") {
					t.Errorf("GetObjectTagging = %s", got.body)
				}
			}
			// CompleteMultipartUpload, of another key in the same folder.
			multipart := tt.key + ".parts"
			id := s.createUpload("/bkt/"+multipart, headers)
			part := s.uploadPart("/bkt/"+multipart, id, 1, []byte("the whole of it"))
			s.mustStatus(s.do(call{method: http.MethodPost, path: "/bkt/" + multipart + "?uploadId=" + id, body: completeBody(listedPart(1, part))}), http.StatusOK)
			want := maps.Clone(tt.want)
			if _, ok := want[object.TagOriginalFilename]; ok {
				want[object.TagOriginalFilename] += ".parts"
			}
			if tt.key == "folder/" && tt.on {
				// "folder/.parts" names a file.
				want = map[string]string{object.TagOriginalFilename: ".parts"}
			}
			m, err := s.meta.GetObject(ctx, "bkt", strings.ReplaceAll(multipart, "%20", " "))
			if err != nil || len(m.Tags) != len(want) || (len(want) > 0 && !maps.Equal(m.Tags, want)) {
				t.Errorf("CompleteMultipartUpload: tags = %v, %v; want %v", m.Tags, err, want)
			}
		})
	}
}

// TestS3FilenameStaysTheStores: with the setting on, a client still may
// not set original_filename (InvalidTag, as with it off); a copy carries
// its source's tags and is given no name of its own.
func TestS3FilenameStaysTheStores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestServer(t, "")
	s.createBucket("bkt")
	s.createBucket("src")
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/src/source.txt", body: []byte("s"), headers: map[string]string{"x-amz-tagging": "stage=final"}}), http.StatusOK)
	s.setS3OriginalFilename(t, "bkt", true)
	for _, c := range []call{
		{method: http.MethodPut, path: "/bkt/k.txt", body: []byte("x"), headers: map[string]string{"x-amz-tagging": "original_filename=k.txt"}},
		{method: http.MethodPut, path: "/bkt/k.txt", body: []byte("x"), headers: map[string]string{"x-amz-tagging": "Original_Filename=other"}},
		{method: http.MethodPut, path: "/bkt/copy.txt", headers: map[string]string{
			"x-amz-copy-source": "/src/source.txt", "x-amz-tagging-directive": "REPLACE", "x-amz-tagging": "original_filename=copy.txt",
		}},
	} {
		s.expectError(s.do(c), http.StatusBadRequest, "InvalidTag")
	}
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/copy.txt", headers: map[string]string{"x-amz-copy-source": "/src/source.txt"}}), http.StatusOK)
	if copied, err := s.meta.GetObject(ctx, "bkt", "copy.txt"); err != nil || !maps.Equal(copied.Tags, map[string]string{"stage": "final"}) {
		t.Errorf("a copy's tags = %v, %v; want its source's alone", copied.Tags, err)
	}
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/replaced.txt", headers: map[string]string{
		"x-amz-copy-source": "/src/source.txt", "x-amz-tagging-directive": "REPLACE", "x-amz-tagging": "a=1",
	}}), http.StatusOK)
	if copied, err := s.meta.GetObject(ctx, "bkt", "replaced.txt"); err != nil || !maps.Equal(copied.Tags, map[string]string{"a": "1"}) {
		t.Errorf("a copy REPLACE's tags = %v, %v", copied.Tags, err)
	}
	// Turned off again: S3 uploads carry their client's tags alone.
	s.setS3OriginalFilename(t, "bkt", false)
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/later.txt", body: []byte("x")}), http.StatusOK)
	if later, err := s.meta.GetObject(ctx, "bkt", "later.txt"); err != nil || len(later.Tags) != 0 {
		t.Errorf("after the setting was turned off: tags = %v, %v", later.Tags, err)
	}
}

// TestReplicasAreNotGivenTheS3Filename: a replica's tags are those its
// source sent, whatever the setting of its bucket: a source's object
// without original_filename is copied without it.
func TestReplicasAreNotGivenTheS3Filename(t *testing.T) {
	t.Parallel()
	s := newReplicaServer(t)
	ctx := context.Background()
	s.setS3OriginalFilename(t, "replica", true)
	data := []byte("replicated")
	id := newVersionID(t)
	s.mustStatus(s.as("replicator", call{method: http.MethodPut, path: "/replica/dir/k.txt", body: data, headers: with(replicaHeadersOf(id, 1, data),
		"X-Amz-Tagging", "filetype=text")}), http.StatusOK)
	stored, err := s.meta.GetVersion(ctx, "replica", "dir/k.txt", object.VersionRef{ID: id})
	if err != nil || !maps.Equal(stored.Tags, map[string]string{"filetype": "text"}) {
		t.Errorf("the replica's tags = %v, %v; want those its source sent", stored.Tags, err)
	}
}
