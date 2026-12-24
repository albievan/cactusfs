package s3api

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestReservedTagKeysAreRefused: the keys of the automatic tags (ADR-0054)
// are the store's; an S3 client that gives one, in any case, is refused
// InvalidTag on every way of setting tags but CreateMultipartUpload (see
// TestMultipartUploadsDropAutomaticTags), an S3 upload is given none, a
// change of the tag set keeps those a version has, and
// x-amz-tagging-count counts them.
func TestReservedTagKeysAreRefused(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, "")
	s.createBucket("bkt")
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/src", body: []byte("q3"), headers: map[string]string{"x-amz-tagging": "project=apollo"}}), http.StatusOK)

	for _, r := range []struct {
		name string
		c    call
	}{
		{"PutObject", call{method: http.MethodPut, path: "/bkt/k", body: []byte("x"), headers: map[string]string{"x-amz-tagging": "filetype=pdf"}}},
		{"PutObject, another case", call{method: http.MethodPut, path: "/bkt/k", body: []byte("x"), headers: map[string]string{"x-amz-tagging": "Original_FilePath=a"}}},
		{"PutObject, original_filename", call{method: http.MethodPut, path: "/bkt/k", body: []byte("x"), headers: map[string]string{"x-amz-tagging": "original_filename=k"}}},
		{"PutObjectTagging", call{method: http.MethodPut, path: "/bkt/src?tagging", body: tagBody("original_clientuploadip", "10.0.0.1")}},
		{"PutObjectTagging, original_filename", call{method: http.MethodPut, path: "/bkt/src?tagging", body: tagBody("Original_Filename", "q3.txt")}},
		{"CopyObject REPLACE", call{method: http.MethodPut, path: "/bkt/copy", headers: map[string]string{
			"x-amz-copy-source": "/bkt/src", "x-amz-tagging-directive": "REPLACE", "x-amz-tagging": "filetype=pdf",
		}}},
	} {
		s.expectError(s.do(r.c), http.StatusBadRequest, "InvalidTag")
	}
	if got := s.mustStatus(s.do(call{method: http.MethodGet, path: "/bkt/src?tagging"}), http.StatusOK); bytes.Contains(got.body, []byte("filetype")) ||
		bytes.Contains(got.body, []byte("original_")) {
		t.Errorf("an S3 upload was given an automatic tag: %s", got.body)
	}

	// A version that has them - an upload of the management API - keeps
	// them through PutObjectTagging and DeleteObjectTagging.
	ctx := context.Background()
	v, err := s.meta.GetObject(ctx, "bkt", "src")
	if err != nil {
		t.Fatal(err)
	}
	automatic := map[string]string{
		"original_filepath": "Docs/q3.txt", "original_filename": "q3.txt", "original_clientuploadip": "192.0.2.7", "filetype": "text",
	}
	if _, err := s.meta.SetTags(ctx, "bkt", "src", v.Ref(), automatic); err != nil {
		t.Fatal(err)
	}
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/src?tagging", body: tagBody("stage", "final")}), http.StatusOK)
	if head := s.mustStatus(s.do(call{method: http.MethodHead, path: "/bkt/src"}), http.StatusOK); head.header.Get("x-amz-tagging-count") != "5" {
		t.Errorf("x-amz-tagging-count = %q, want 5", head.header.Get("x-amz-tagging-count"))
	}
	s.mustStatus(s.do(call{method: http.MethodDelete, path: "/bkt/src?tagging"}), http.StatusNoContent)
	got := s.mustStatus(s.do(call{method: http.MethodGet, path: "/bkt/src?tagging"}), http.StatusOK)
	for key, value := range automatic {
		if !bytes.Contains(got.body, []byte("<Key>"+key+"</Key><Value>"+value+"</Value>")) {
			t.Errorf("after DeleteObjectTagging the tag %s is gone: %s", key, got.body)
		}
	}
	if bytes.Contains(got.body, []byte("stage")) {
		t.Errorf("DeleteObjectTagging kept the client's tag: %s", got.body)
	}
	// A client that reads the tags and sends them all back, its own
	// changed, is not refused: what it repeats unchanged is no change.
	// Another value of one is.
	echo := tagBody("original_filepath", "Docs/q3.txt", "original_filename", "q3.txt", "original_clientuploadip", "192.0.2.7",
		"filetype", "text", "stage", "draft")
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/src?tagging", body: echo}), http.StatusOK)
	if head := s.mustStatus(s.do(call{method: http.MethodHead, path: "/bkt/src"}), http.StatusOK); head.header.Get("x-amz-tagging-count") != "5" {
		t.Errorf("after an echo x-amz-tagging-count = %q, want 5", head.header.Get("x-amz-tagging-count"))
	}
	s.expectError(s.do(call{method: http.MethodPut, path: "/bkt/src?tagging", body: tagBody("filetype", "pdf", "stage", "draft")}), http.StatusBadRequest, "InvalidTag")
	s.expectError(s.do(call{method: http.MethodPut, path: "/bkt/src?tagging", body: tagBody("original_filename", "other.txt", "stage", "draft")}),
		http.StatusBadRequest, "InvalidTag")
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/echoed", headers: map[string]string{
		"x-amz-copy-source": "/bkt/src", "x-amz-tagging-directive": "REPLACE", "x-amz-tagging": "filetype=text&stage=final",
	}}), http.StatusOK)
	if echoed, err := s.meta.GetObject(ctx, "bkt", "echoed"); err != nil || len(echoed.Tags) != 2 || echoed.Tags["filetype"] != "text" {
		t.Errorf("a copy REPLACE that repeats a tag of its source = %v, %v", echoed.Tags, err)
	}
	s.mustStatus(s.do(call{method: http.MethodDelete, path: "/bkt/src?tagging"}), http.StatusNoContent)
	// A copy carries them.
	s.mustStatus(s.do(call{method: http.MethodPut, path: "/bkt/copy", headers: map[string]string{"x-amz-copy-source": "/bkt/src"}}), http.StatusOK)
	if copied, err := s.meta.GetObject(ctx, "bkt", "copy"); err != nil || len(object.AutomaticTagsOf(copied.Tags)) != 4 || copied.Tags["original_filename"] != "q3.txt" {
		t.Errorf("the copy's tags = %v, %v", copied.Tags, err)
	}
}

// TestMultipartUploadsDropAutomaticTags: CreateMultipartUpload with tags
// that hold automatic ones - aws s3 cp of an object uploaded through the
// management API, its tags read from the source - succeeds; the automatic
// tags are left out and the completed object holds none from the client,
// and an S3 multipart upload is given none of its own (ADR-0054 "As
// built" item 9).
func TestMultipartUploadsDropAutomaticTags(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, "")
	s.createBucket("bkt")
	id := s.createUpload("/bkt/m", map[string]string{
		"x-amz-tagging": "stage=draft&filetype=image&Original_FilePath=a%2Fb.png&original_filename=b.png&original_clientuploadip=192.0.2.7",
	})
	part := s.uploadPart("/bkt/m", id, 1, []byte("the whole of it"))
	s.mustStatus(s.do(call{method: http.MethodPost, path: "/bkt/m?uploadId=" + id, body: completeBody(listedPart(1, part))}), http.StatusOK)
	v, err := s.meta.GetObject(context.Background(), "bkt", "m")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Tags) != 1 || v.Tags["stage"] != "draft" || object.AutomaticTagsOf(v.Tags) != nil {
		t.Errorf("the completed object's tags = %v, want stage alone", v.Tags)
	}
}

// TestReplicasKeepAutomaticTags: a replica's tags are its source's, the
// automatic ones among them (ADR-0054 item 11): taken from a replica's
// upload, and from a later change sent by its source - but only from who
// holds s3:ReplicateObject. Whoever may only tag the object forges or
// erases none by sending the source's header.
func TestReplicasKeepAutomaticTags(t *testing.T) {
	t.Parallel()
	s := newReplicaServer(t)
	ctx := context.Background()
	tagger(ctx, t, s)
	data := []byte("replicated")
	id := newVersionID(t)
	s.mustStatus(s.as("replicator", call{method: http.MethodPut, path: "/replica/k", body: data, headers: with(replicaHeadersOf(id, 1, data),
		"X-Amz-Tagging", "filetype=text&original_clientuploadip=192.0.2.7&original_filename=k.txt")}), http.StatusOK)
	stored, err := s.meta.GetVersion(ctx, "replica", "k", object.VersionRef{ID: id})
	if err != nil || stored.Tags["filetype"] != "text" || stored.Tags["original_clientuploadip"] != "192.0.2.7" || stored.Tags["original_filename"] != "k.txt" {
		t.Fatalf("the replica's tags = %v, %v", stored.Tags, err)
	}
	tagging := "/replica/k?tagging&versionId=" + id.String()
	source := map[string]string{headerReplicaSource: replicaSourceID}

	// Who may tag, but not replicate: a forged automatic tag is refused,
	// and the source's header erases none.
	s.expectError(s.as("tagger", call{method: http.MethodPut, path: tagging, body: tagBody("original_filepath", "forged"), headers: source}),
		http.StatusBadRequest, "InvalidTag")
	s.mustStatus(s.as("tagger", call{method: http.MethodPut, path: tagging, body: tagBody("team", "web"), headers: source}), http.StatusOK)
	stored, err = s.meta.GetVersion(ctx, "replica", "k", object.VersionRef{ID: id})
	if err != nil || len(stored.Tags) != 4 || stored.Tags["filetype"] != "text" || stored.Tags["original_filename"] != "k.txt" {
		t.Errorf("the replica's tags after a change of who does not replicate = %v, %v", stored.Tags, err)
	}

	// Who replicates - root holds s3:ReplicateObject - sends the source's
	// whole tag set, taken as it is.
	s.mustStatus(s.do(call{method: http.MethodPut, path: tagging, body: tagBody("filetype", "text", "original_filepath", "a/b.txt"), headers: source}), http.StatusOK)
	stored, err = s.meta.GetVersion(ctx, "replica", "k", object.VersionRef{ID: id})
	if err != nil || len(stored.Tags) != 2 || stored.Tags["original_filepath"] != "a/b.txt" {
		t.Errorf("the replica's tags after a change of its source = %v, %v", stored.Tags, err)
	}
}

// tagger adds to s the user "tagger", who may read and change the tags of
// the objects of the bucket "replica" and nothing else.
func tagger(ctx context.Context, t *testing.T, s *replicaServer) {
	t.Helper()
	root := s.principal()
	document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutObjectTagging","s3:GetObjectTagging"],"Resource":["arn:aws:s3:::replica/*"]}]}`
	if err := s.iam.PutPolicy(ctx, root, "tagger", []byte(document), true); err != nil {
		t.Fatal(err)
	}
	if err := s.iam.PutRole(ctx, root, iam.Role{Name: "tagger", Policies: []string{"tagger"}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.iam.CreateUser(ctx, root, app.UserInput{Name: "tagger", Roles: []string{"tagger"}}); err != nil {
		t.Fatal(err)
	}
	creds, _, err := s.iam.CreateAPIKey(ctx, root, app.APIKeyInput{Owner: "tagger"})
	if err != nil {
		t.Fatal(err)
	}
	s.keys["tagger"] = userKey{id: creds.AccessKeyID, secret: []byte(creds.SecretKey)}
}
