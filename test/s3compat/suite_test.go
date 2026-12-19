//go:build s3compat

package s3compat_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func put(t *testing.T, bucket, key string, data []byte) *s3.PutObjectOutput {
	t.Helper()
	out, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(data),
	})
	if err != nil {
		t.Fatalf("PutObject(%s): %v", key, err)
	}
	return out
}

func get(t *testing.T, bucket, key string) ([]byte, *s3.GetObjectOutput) {
	t.Helper()
	out, err := client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("GetObject(%s): %v", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return data, out
}

// The MD5 of "hello", in the two forms S3 uses: hexadecimal in an ETag and
// base64 in a Content-MD5 header; and the Content-MD5 of other content.
const (
	helloETag       = `"5d41402abc4b2a76b9719d911017c592"`
	helloContentMD5 = "XUFAKrxLKna5cZ2REBfFkg=="
	otherContentMD5 = "fXkwN6B2AYZXSwKC8vQ15w=="
)

func TestCreateBucket(t *testing.T) {
	name := newBucket(t)
	if _, err := client().HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Errorf("HeadBucket after CreateBucket: %v", err)
	}
}

func TestCreateBucketWithLocationConstraint(t *testing.T) {
	name := newBucket(t) + "-eu"
	_, err := client().CreateBucket(t.Context(), &s3.CreateBucketInput{
		Bucket:                    aws.String(name),
		CreateBucketConfiguration: &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraintEuWest1},
	})
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := client().DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Errorf("DeleteBucket: %v", err)
	}
}

func TestCreateBucketTwice(t *testing.T) {
	name := newBucket(t)
	_, err := client().CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)})
	if code := errorCode(err); code != "BucketAlreadyOwnedByYou" {
		t.Errorf("second CreateBucket: code = %q (%v), want BucketAlreadyOwnedByYou", code, err)
	}
}

func TestCreateBucketInvalidName(t *testing.T) {
	_, err := client().CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String("Invalid_Name")})
	if code := errorCode(err); code != "InvalidBucketName" {
		t.Errorf("code = %q (%v), want InvalidBucketName", code, err)
	}
}

func TestHeadBucketMissing(t *testing.T) {
	_, err := client().HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String("compat-does-not-exist")})
	if code := errorCode(err); code != "NotFound" {
		t.Errorf("code = %q (%v), want NotFound", code, err)
	}
}

func TestListBuckets(t *testing.T) {
	first, second := newBucket(t), newBucket(t)
	out, err := client().ListBuckets(t.Context(), &s3.ListBucketsInput{})
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	var names []string
	for _, b := range out.Buckets {
		names = append(names, aws.ToString(b.Name))
		if b.CreationDate == nil || b.CreationDate.IsZero() {
			t.Errorf("bucket %s has no creation date", aws.ToString(b.Name))
		}
	}
	if !slices.Contains(names, first) || !slices.Contains(names, second) {
		t.Errorf("ListBuckets = %v, want it to include %s and %s", names, first, second)
	}
	if !slices.IsSorted(names) {
		t.Errorf("ListBuckets is not in name order: %v", names)
	}
}

func TestGetBucketLocation(t *testing.T) {
	name := newBucket(t)
	out, err := client().GetBucketLocation(t.Context(), &s3.GetBucketLocationInput{Bucket: aws.String(name)})
	if err != nil {
		t.Fatalf("GetBucketLocation: %v", err)
	}
	if out.LocationConstraint != "" {
		t.Errorf("LocationConstraint = %q, want empty for us-east-1", out.LocationConstraint)
	}
}

func TestDeleteBucket(t *testing.T) {
	name := newBucket(t)
	if _, err := client().DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
	_, err := client().HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String(name)})
	if code := errorCode(err); code != "NotFound" {
		t.Errorf("HeadBucket after delete: code = %q (%v), want NotFound", code, err)
	}
	_, err = client().DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)})
	if code := errorCode(err); code != "NoSuchBucket" {
		t.Errorf("second DeleteBucket: code = %q (%v), want NoSuchBucket", code, err)
	}
}

func TestDeleteBucketNotEmpty(t *testing.T) {
	name := newBucket(t)
	put(t, name, "k", []byte("x"))
	_, err := client().DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)})
	if code := errorCode(err); code != "BucketNotEmpty" {
		t.Errorf("code = %q (%v), want BucketNotEmpty", code, err)
	}
}

// TestPutObjectDefaults is the call every SDK user makes: over TLS the SDK
// sends an aws-chunked body with a trailing CRC32.
func TestPutObjectDefaults(t *testing.T) {
	name := newBucket(t)
	data := randomBytes(t, 200_000)

	out := put(t, name, "object", data)
	if len(aws.ToString(out.ETag)) != 34 {
		t.Errorf("ETag = %s, want a quoted 32-character digest", aws.ToString(out.ETag))
	}
	if out.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Errorf("ServerSideEncryption = %q, want AES256", out.ServerSideEncryption)
	}
	if aws.ToString(out.ChecksumCRC32) == "" {
		t.Error("the response does not confirm the CRC32 the SDK sent")
	}
	if got, _ := get(t, name, "object"); !bytes.Equal(got, data) {
		t.Error("GetObject returned different bytes")
	}
}

func TestPutObjectEmpty(t *testing.T) {
	name := newBucket(t)
	put(t, name, "empty", nil)
	data, out := get(t, name, "empty")
	if len(data) != 0 || aws.ToInt64(out.ContentLength) != 0 {
		t.Errorf("empty object came back as %d bytes", len(data))
	}
}

// TestPutObjectLarge crosses the size at which the SDK sends
// "Expect: 100-continue" and many encryption segments and checksum blocks.
func TestPutObjectLarge(t *testing.T) {
	name := newBucket(t)
	data := randomBytes(t, 9<<20+12345)
	out := put(t, name, "large", data)
	got, read := get(t, name, "large")
	if !bytes.Equal(got, data) {
		t.Error("GetObject returned different bytes")
	}
	if aws.ToString(out.ETag) == "" || aws.ToString(out.ETag) != aws.ToString(read.ETag) {
		t.Errorf("ETag on upload %s differs from ETag on download %s", aws.ToString(out.ETag), aws.ToString(read.ETag))
	}
}

// TestPutObjectUnseekableBody sends a stream whose length the SDK cannot
// know: chunked transfer encoding with a trailing checksum.
func TestPutObjectUnseekableBody(t *testing.T) {
	name := newBucket(t)
	data := randomBytes(t, 70_000)
	_, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("stream"), Body: io.MultiReader(bytes.NewReader(data)),
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if got, _ := get(t, name, "stream"); !bytes.Equal(got, data) {
		t.Error("GetObject returned different bytes")
	}
}

// TestETagIsTheMD5OfTheObject: clients compare the ETag of a single-part
// upload with the MD5 of what they sent.
func TestETagIsTheMD5OfTheObject(t *testing.T) {
	name := newBucket(t)
	out := put(t, name, "hello", []byte("hello"))
	if got := aws.ToString(out.ETag); got != helloETag {
		t.Errorf("PutObject ETag = %s, want %s", got, helloETag)
	}
	if _, read := get(t, name, "hello"); aws.ToString(read.ETag) != helloETag {
		t.Errorf("GetObject ETag = %s, want %s", aws.ToString(read.ETag), helloETag)
	}
	list, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name)})
	if err != nil || len(list.Contents) != 1 || aws.ToString(list.Contents[0].ETag) != helloETag {
		t.Errorf("ListObjectsV2 ETag: %v", err)
	}
}

func TestPutObjectContentMD5(t *testing.T) {
	name := newBucket(t)

	_, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("good"), Body: strings.NewReader("hello"),
		ContentMD5: aws.String(helloContentMD5),
	})
	if err != nil {
		t.Fatalf("PutObject with a correct Content-MD5: %v", err)
	}

	_, err = client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("bad"), Body: strings.NewReader("hello"),
		ContentMD5: aws.String(otherContentMD5),
	})
	if code := errorCode(err); code != "BadDigest" {
		t.Errorf("PutObject with a wrong Content-MD5: code = %q (%v), want BadDigest", code, err)
	}
	_, err = client().HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("bad")})
	if code := errorCode(err); code != "NotFound" {
		t.Errorf("the rejected object exists: code = %q (%v)", code, err)
	}
}

func TestPutObjectSHA256Checksum(t *testing.T) {
	name := newBucket(t)
	data := randomBytes(t, 50_000)
	out, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("sha"), Body: bytes.NewReader(data),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if aws.ToString(out.ChecksumSHA256) == "" {
		t.Error("the response does not confirm the SHA-256 checksum")
	}
}

func TestPutObjectMissingBucket(t *testing.T) {
	_, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String("compat-does-not-exist"), Key: aws.String("k"), Body: strings.NewReader("x"),
	})
	if code := errorCode(err); code != "NoSuchBucket" {
		t.Errorf("code = %q (%v), want NoSuchBucket", code, err)
	}
}

func TestOverwriteObject(t *testing.T) {
	name := newBucket(t)
	first := put(t, name, "k", []byte("first version"))
	second := put(t, name, "k", []byte("hello"))
	data, out := get(t, name, "k")
	if string(data) != "hello" || aws.ToString(out.ETag) != helloETag || aws.ToString(first.ETag) == aws.ToString(second.ETag) {
		t.Errorf("after overwrite: %q, ETag %s", data, aws.ToString(out.ETag))
	}
}

func TestGetObjectRange(t *testing.T) {
	name := newBucket(t)
	data := randomBytes(t, 200_000)
	put(t, name, "k", data)

	tests := []struct {
		header string
		want   []byte
		rng    string
	}{
		{"bytes=0-99", data[:100], "bytes 0-99/200000"},
		{"bytes=65500-65600", data[65500:65601], "bytes 65500-65600/200000"},
		{"bytes=199990-", data[199990:], "bytes 199990-199999/200000"},
		{"bytes=-25", data[199975:], "bytes 199975-199999/200000"},
	}
	for _, tt := range tests {
		out, err := client().GetObject(t.Context(), &s3.GetObjectInput{
			Bucket: aws.String(name), Key: aws.String("k"), Range: aws.String(tt.header),
		})
		if err != nil {
			t.Fatalf("GetObject(%s): %v", tt.header, err)
		}
		got, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		if err != nil || !bytes.Equal(got, tt.want) || aws.ToString(out.ContentRange) != tt.rng {
			t.Errorf("Range %s: %d bytes, Content-Range %q, %v; want %d bytes, %q",
				tt.header, len(got), aws.ToString(out.ContentRange), err, len(tt.want), tt.rng)
		}
	}

	_, err := client().GetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String(name), Key: aws.String("k"), Range: aws.String("bytes=200000-"),
	})
	if code := errorCode(err); code != "InvalidRange" {
		t.Errorf("unsatisfiable range: code = %q (%v), want InvalidRange", code, err)
	}
}

func TestGetObjectMissing(t *testing.T) {
	name := newBucket(t)
	_, err := client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("absent")})
	if code := errorCode(err); code != "NoSuchKey" {
		t.Errorf("code = %q (%v), want NoSuchKey", code, err)
	}
	_, err = client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("compat-does-not-exist"), Key: aws.String("k")})
	if code := errorCode(err); code != "NoSuchBucket" {
		t.Errorf("missing bucket: code = %q (%v), want NoSuchBucket", code, err)
	}
}

func TestObjectMetadataRoundTrip(t *testing.T) {
	name := newBucket(t)
	data := []byte("hello")
	_, err := client().PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("k"), Body: bytes.NewReader(data),
		ContentType: aws.String("text/plain; charset=utf-8"), CacheControl: aws.String("max-age=3600"),
		ContentDisposition: aws.String(`attachment; filename="a.txt"`), ContentLanguage: aws.String("en"),
		ContentEncoding: aws.String("identity"),
		Metadata:        map[string]string{"owner": "albie", "purpose": "compat"},
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}

	head, err := client().HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("k")})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if aws.ToString(head.ContentType) != "text/plain; charset=utf-8" || aws.ToString(head.CacheControl) != "max-age=3600" ||
		aws.ToString(head.ContentDisposition) != `attachment; filename="a.txt"` || aws.ToString(head.ContentLanguage) != "en" ||
		aws.ToString(head.ContentEncoding) != "identity" {
		t.Errorf("representation headers = %+v", head)
	}
	if head.Metadata["owner"] != "albie" || head.Metadata["purpose"] != "compat" || len(head.Metadata) != 2 {
		t.Errorf("Metadata = %v", head.Metadata)
	}
	if aws.ToInt64(head.ContentLength) != int64(len(data)) || aws.ToString(head.ETag) != helloETag ||
		head.LastModified == nil || head.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Errorf("HeadObject = length %d, ETag %s, modified %v, SSE %q",
			aws.ToInt64(head.ContentLength), aws.ToString(head.ETag), head.LastModified, head.ServerSideEncryption)
	}
}

func TestHeadObjectMissing(t *testing.T) {
	name := newBucket(t)
	_, err := client().HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("absent")})
	if code := errorCode(err); code != "NotFound" {
		t.Errorf("code = %q (%v), want NotFound", code, err)
	}
}

func TestDeleteObject(t *testing.T) {
	name := newBucket(t)
	put(t, name, "k", []byte("x"))
	for attempt := 1; attempt <= 2; attempt++ {
		// Deleting an object that is already gone succeeds.
		if _, err := client().DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("k")}); err != nil {
			t.Fatalf("DeleteObject, attempt %d: %v", attempt, err)
		}
	}
	_, err := client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k")})
	if code := errorCode(err); code != "NoSuchKey" {
		t.Errorf("GetObject after delete: code = %q (%v), want NoSuchKey", code, err)
	}
}

func TestKeysWithSpecialCharacters(t *testing.T) {
	name := newBucket(t)
	keys := []string{
		"plain", "with space", "plus+sign", "percent%20literal", "slash/inside/key", "trailing/",
		"ünï/cødé/鍵", "quote'and\"double", "amp&ersand=equals", "hash#question?", "dots/../up", "a//b", "~tilde*star(paren)",
	}
	for _, key := range keys {
		put(t, name, key, []byte(key))
	}
	for _, key := range keys {
		if data, _ := get(t, name, key); string(data) != key {
			t.Errorf("key %q returned the content of %q", key, data)
		}
	}
	out, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name)})
	if err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	var listed []string
	for _, object := range out.Contents {
		listed = append(listed, aws.ToString(object.Key))
	}
	want := slices.Clone(keys)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("listed keys = %q\nwant %q", listed, want)
	}
}

func listingBucket(t *testing.T) string {
	t.Helper()
	name := newBucket(t)
	for _, key := range []string{"a.txt", "photos/2025/a.jpg", "photos/2025/b.jpg", "photos/2026/c.jpg", "photos/cover.jpg", "videos/x.mp4", "z.txt"} {
		put(t, name, key, []byte(key))
	}
	return name
}

func TestListObjectsV2(t *testing.T) {
	name := listingBucket(t)
	out, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name)})
	if err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	if len(out.Contents) != 7 || aws.ToInt32(out.KeyCount) != 7 || aws.ToBool(out.IsTruncated) {
		t.Fatalf("listing has %d objects, KeyCount %d, truncated %v", len(out.Contents), aws.ToInt32(out.KeyCount), aws.ToBool(out.IsTruncated))
	}
	first := out.Contents[0]
	if aws.ToString(first.Key) != "a.txt" || aws.ToInt64(first.Size) != 5 || len(aws.ToString(first.ETag)) != 34 ||
		first.LastModified == nil || first.StorageClass != types.ObjectStorageClassStandard {
		t.Errorf("first entry = %+v", first)
	}

	prefixed, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name), Prefix: aws.String("photos/2025/")})
	if err != nil || len(prefixed.Contents) != 2 {
		t.Errorf("prefix listing has %d objects (%v), want 2", len(prefixed.Contents), err)
	}
	after, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name), StartAfter: aws.String("photos/cover.jpg")})
	if err != nil || len(after.Contents) != 2 || aws.ToString(after.Contents[0].Key) != "videos/x.mp4" {
		t.Errorf("start-after listing = %d objects (%v)", len(after.Contents), err)
	}
	_, err = client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String("compat-does-not-exist")})
	if code := errorCode(err); code != "NoSuchBucket" {
		t.Errorf("missing bucket: code = %q (%v), want NoSuchBucket", code, err)
	}
}

func TestListObjectsV2Delimiter(t *testing.T) {
	name := listingBucket(t)
	out, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	var keys, prefixes []string
	for _, object := range out.Contents {
		keys = append(keys, aws.ToString(object.Key))
	}
	for _, prefix := range out.CommonPrefixes {
		prefixes = append(prefixes, aws.ToString(prefix.Prefix))
	}
	if !slices.Equal(keys, []string{"a.txt", "z.txt"}) || !slices.Equal(prefixes, []string{"photos/", "videos/"}) {
		t.Errorf("top level: keys %q, prefixes %q", keys, prefixes)
	}

	sub, err := client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{
		Bucket: aws.String(name), Prefix: aws.String("photos/"), Delimiter: aws.String("/"),
	})
	if err != nil || len(sub.Contents) != 1 || len(sub.CommonPrefixes) != 2 ||
		aws.ToString(sub.Contents[0].Key) != "photos/cover.jpg" || aws.ToString(sub.CommonPrefixes[0].Prefix) != "photos/2025/" {
		t.Errorf("one level down: %d objects, %d prefixes (%v)", len(sub.Contents), len(sub.CommonPrefixes), err)
	}
}

func TestListObjectsV2Pagination(t *testing.T) {
	name := listingBucket(t)
	for _, delimiter := range []string{"", "/"} {
		var entries []string
		pages := 0
		paginator := s3.NewListObjectsV2Paginator(client(), &s3.ListObjectsV2Input{
			Bucket: aws.String(name), MaxKeys: aws.Int32(2), Delimiter: aws.String(delimiter),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(t.Context())
			if err != nil {
				t.Fatalf("NextPage: %v", err)
			}
			pages++
			if n := len(page.Contents) + len(page.CommonPrefixes); n > 2 {
				t.Errorf("a page holds %d entries, limit 2", n)
			}
			for _, object := range page.Contents {
				entries = append(entries, aws.ToString(object.Key))
			}
			for _, prefix := range page.CommonPrefixes {
				entries = append(entries, aws.ToString(prefix.Prefix))
			}
		}
		slices.Sort(entries)
		want := []string{"a.txt", "photos/2025/a.jpg", "photos/2025/b.jpg", "photos/2026/c.jpg", "photos/cover.jpg", "videos/x.mp4", "z.txt"}
		if delimiter == "/" {
			want = []string{"a.txt", "photos/", "videos/", "z.txt"}
		}
		if !slices.Equal(entries, want) || pages < 2 {
			t.Errorf("delimiter %q: paged entries = %q in %d pages, want %q", delimiter, entries, pages, want)
		}
	}
}

func TestVirtualHostedStyle(t *testing.T) {
	name := newBucket(t)
	port := target.s3Addr[strings.LastIndex(target.s3Addr, ":"):]
	vhost := newClient(clientOptions{endpoint: "https://" + domain + port, pathStyle: false})

	data := []byte("addressed by host name")
	if _, err := vhost.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("dir/key"), Body: bytes.NewReader(data),
	}); err != nil {
		t.Fatalf("virtual-hosted PutObject: %v", err)
	}
	out, err := vhost.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("dir/key")})
	if err != nil {
		t.Fatalf("virtual-hosted GetObject: %v", err)
	}
	got, _ := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if !bytes.Equal(got, data) {
		t.Errorf("virtual-hosted GetObject = %q", got)
	}
	// The same object is reachable by path style.
	if viaPath, _ := get(t, name, "dir/key"); !bytes.Equal(viaPath, data) {
		t.Errorf("path-style GetObject = %q", viaPath)
	}
	list, err := vhost.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name)})
	if err != nil || len(list.Contents) != 1 {
		t.Errorf("virtual-hosted ListObjectsV2: %d objects (%v)", len(list.Contents), err)
	}
}

func TestWrongSecretIsRejected(t *testing.T) {
	name := newBucket(t)
	put(t, name, "k", []byte("private"))
	intruder := newClient(clientOptions{endpoint: target.endpoint, pathStyle: true, secretKey: strings.Repeat("0", 46)})

	_, err := intruder.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k")})
	if code := errorCode(err); code != "SignatureDoesNotMatch" {
		t.Errorf("GetObject: code = %q (%v), want SignatureDoesNotMatch", code, err)
	}
	_, err = intruder.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(name), Key: aws.String("k"), Body: strings.NewReader("overwritten")})
	if code := errorCode(err); code != "SignatureDoesNotMatch" {
		t.Errorf("PutObject: code = %q (%v), want SignatureDoesNotMatch", code, err)
	}
	if data, _ := get(t, name, "k"); string(data) != "private" {
		t.Errorf("the object was changed: %q", data)
	}
}

func TestAnonymousIsRejected(t *testing.T) {
	name := newBucket(t)
	put(t, name, "k", []byte("private"))
	anonymous := newClient(clientOptions{endpoint: target.endpoint, pathStyle: true, anonymous: true})

	_, err := anonymous.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k")})
	if code := errorCode(err); code != "AccessDenied" {
		t.Errorf("GetObject: code = %q (%v), want AccessDenied", code, err)
	}
	_, err = anonymous.ListBuckets(t.Context(), &s3.ListBucketsInput{})
	if code := errorCode(err); code != "AccessDenied" {
		t.Errorf("ListBuckets: code = %q (%v), want AccessDenied", code, err)
	}
	// An anonymous caller cannot learn whether a bucket exists.
	_, err = anonymous.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("compat-does-not-exist"), Key: aws.String("k")})
	if code := errorCode(err); code != "AccessDenied" {
		t.Errorf("GetObject in a missing bucket: code = %q (%v), want AccessDenied", code, err)
	}
}

// presignedDo sends a presigned request with a plain HTTP client: no SDK, no
// credentials - only the URL and the headers that were signed into it.
func presignedDo(t *testing.T, method, rawURL string, header http.Header, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := httpClient().Do(req)
	if err != nil {
		t.Fatalf("%s presigned: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read presigned response: %v", err)
	}
	return resp.StatusCode, data
}

func TestPresignedGetObject(t *testing.T) {
	name := newBucket(t)
	put(t, name, "shared/report.txt", []byte("for whoever holds the link"))
	presigner := s3.NewPresignClient(client())

	signed, err := presigner.PresignGetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("shared/report.txt")},
		s3.WithPresignExpires(5*time.Minute))
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	status, data := presignedDo(t, signed.Method, signed.URL, signed.SignedHeader, nil)
	if status != http.StatusOK || string(data) != "for whoever holds the link" {
		t.Fatalf("presigned GET = %d %q", status, data)
	}
	// The URL is for that object and nothing else.
	other := strings.Replace(signed.URL, "report.txt", "other.txt", 1)
	if status, data := presignedDo(t, signed.Method, other, signed.SignedHeader, nil); status != http.StatusForbidden || !strings.Contains(string(data), "SignatureDoesNotMatch") {
		t.Errorf("the URL of one object used for another = %d %s", status, data)
	}
	if status, _ := presignedDo(t, http.MethodDelete, signed.URL, signed.SignedHeader, nil); status != http.StatusForbidden {
		t.Errorf("a GET URL used to DELETE = %d", status)
	}
	if data, _ := get(t, name, "shared/report.txt"); string(data) != "for whoever holds the link" {
		t.Error("the object was changed through a GET URL")
	}
}

func TestPresignedPutObject(t *testing.T) {
	name := newBucket(t)
	presigner := s3.NewPresignClient(client())
	signed, err := presigner.PresignPutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("uploads/from-a-browser.bin"), ContentType: aws.String("application/x-test"),
	}, s3.WithPresignExpires(5*time.Minute))
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	content := bytes.Repeat([]byte("uploaded with a link "), 4096)
	if status, data := presignedDo(t, signed.Method, signed.URL, signed.SignedHeader, content); status != http.StatusOK {
		t.Fatalf("presigned PUT = %d %s", status, data)
	}
	data, out := get(t, name, "uploads/from-a-browser.bin")
	if !bytes.Equal(data, content) {
		t.Fatal("the object is not what was uploaded")
	}
	if aws.ToString(out.ContentType) != "application/x-test" {
		t.Errorf("Content-Type = %q", aws.ToString(out.ContentType))
	}
}

func TestPresignedURLExpires(t *testing.T) {
	name := newBucket(t)
	put(t, name, "k", []byte("briefly shared"))
	presigner := s3.NewPresignClient(client())
	signed, err := presigner.PresignGetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k")},
		s3.WithPresignExpires(2*time.Second))
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	if status, _ := presignedDo(t, signed.Method, signed.URL, signed.SignedHeader, nil); status != http.StatusOK {
		t.Fatalf("presigned GET before expiry = %d", status)
	}
	time.Sleep(4 * time.Second)
	if status, data := presignedDo(t, signed.Method, signed.URL, signed.SignedHeader, nil); status != http.StatusForbidden || !strings.Contains(string(data), "AccessDenied") {
		t.Errorf("presigned GET after expiry = %d %s", status, data)
	}
}

func enableVersioning(t *testing.T, name string, status types.BucketVersioningStatus) {
	t.Helper()
	_, err := client().PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
		Bucket: aws.String(name), VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	})
	if err != nil {
		t.Fatalf("PutBucketVersioning(%s): %v", status, err)
	}
}

func getVersion(t *testing.T, name, key, versionID string) (string, error) {
	t.Helper()
	out, err := client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String(key), VersionId: aws.String(versionID)})
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("read version %s: %v", versionID, err)
	}
	if aws.ToString(out.VersionId) != versionID {
		t.Errorf("GetObject(versionId=%s) says it is version %q", versionID, aws.ToString(out.VersionId))
	}
	return string(data), nil
}

func TestBucketVersioning(t *testing.T) {
	name := newBucket(t)
	c := client()
	state, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: aws.String(name)})
	if err != nil || state.Status != "" {
		t.Fatalf("GetBucketVersioning of a new bucket = %q, %v", state.Status, err)
	}
	enableVersioning(t, name, types.BucketVersioningStatusEnabled)
	state, err = c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: aws.String(name)})
	if err != nil || state.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("GetBucketVersioning = %q, %v", state.Status, err)
	}
	enableVersioning(t, name, types.BucketVersioningStatusSuspended)
	state, err = c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: aws.String(name)})
	if err != nil || state.Status != types.BucketVersioningStatusSuspended {
		t.Fatalf("GetBucketVersioning after suspending = %q, %v", state.Status, err)
	}
}

func TestObjectVersions(t *testing.T) {
	name := newBucket(t)
	c := client()
	put(t, name, "k", []byte("before versioning"))
	enableVersioning(t, name, types.BucketVersioningStatusEnabled)
	first := aws.ToString(put(t, name, "k", []byte("first")).VersionId)
	second := aws.ToString(put(t, name, "k", []byte("second")).VersionId)
	if first == "" || second == "" || first == second {
		t.Fatalf("version IDs %q and %q", first, second)
	}
	for id, want := range map[string]string{"null": "before versioning", first: "first", second: "second"} {
		if got, err := getVersion(t, name, "k", id); err != nil || got != want {
			t.Errorf("version %s = %q, %v; want %q", id, got, err, want)
		}
	}
	if data, out := get(t, name, "k"); string(data) != "second" || aws.ToString(out.VersionId) != second {
		t.Errorf("current = %q, version %q", data, aws.ToString(out.VersionId))
	}

	// Deleting adds a marker and keeps everything.
	deleted, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("k")})
	if err != nil || !aws.ToBool(deleted.DeleteMarker) || aws.ToString(deleted.VersionId) == "" {
		t.Fatalf("DeleteObject = %+v, %v", deleted, err)
	}
	marker := aws.ToString(deleted.VersionId)
	if _, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k")}); errorCode(err) != "NoSuchKey" {
		t.Errorf("GetObject after a delete: %v", err)
	}
	if got, err := getVersion(t, name, "k", second); err != nil || got != "second" {
		t.Errorf("the last version after a delete = %q, %v", got, err)
	}

	listed, err := c.ListObjectVersions(t.Context(), &s3.ListObjectVersionsInput{Bucket: aws.String(name)})
	if err != nil {
		t.Fatalf("ListObjectVersions: %v", err)
	}
	if len(listed.Versions) != 3 || len(listed.DeleteMarkers) != 1 {
		t.Fatalf("ListObjectVersions: %d versions and %d markers, want 3 and 1", len(listed.Versions), len(listed.DeleteMarkers))
	}
	if m := listed.DeleteMarkers[0]; aws.ToString(m.VersionId) != marker || !aws.ToBool(m.IsLatest) {
		t.Errorf("the delete marker = %+v", m)
	}
	var ids []string
	for _, v := range listed.Versions {
		ids = append(ids, aws.ToString(v.VersionId))
		if aws.ToBool(v.IsLatest) {
			t.Errorf("version %s is latest although a marker is newer", aws.ToString(v.VersionId))
		}
	}
	if !slices.Equal(ids, []string{second, first, "null"}) {
		t.Errorf("versions in the listing = %v, want newest first", ids)
	}

	// Removing the marker restores the object; removing a version is final.
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("k"), VersionId: aws.String(marker)}); err != nil {
		t.Fatalf("DeleteObject(marker): %v", err)
	}
	if data, _ := get(t, name, "k"); string(data) != "second" {
		t.Errorf("after the marker was removed: %q", data)
	}
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("k"), VersionId: aws.String(first)}); err != nil {
		t.Fatalf("DeleteObject(version): %v", err)
	}
	if _, err := getVersion(t, name, "k", first); errorCode(err) != "NoSuchVersion" {
		t.Errorf("a removed version: %v", err)
	}
	// A bucket with versions left cannot be deleted.
	if _, err := c.DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)}); errorCode(err) != "BucketNotEmpty" {
		t.Errorf("DeleteBucket with versions left: %v", err)
	}
}

func TestListObjectVersionsPagination(t *testing.T) {
	name := newBucket(t)
	enableVersioning(t, name, types.BucketVersioningStatusEnabled)
	want := 0
	for _, key := range []string{"a", "b/1", "b/2", "c"} {
		for round := range 3 {
			put(t, name, key, []byte(fmt.Sprintf("%s-%d", key, round)))
			want++
		}
	}
	seen := map[string]bool{}
	pages := s3.NewListObjectVersionsPaginator(client(), &s3.ListObjectVersionsInput{Bucket: aws.String(name), MaxKeys: aws.Int32(5)})
	count := 0
	for pages.HasMorePages() {
		page, err := pages.NextPage(t.Context())
		if err != nil {
			t.Fatalf("ListObjectVersions: %v", err)
		}
		if len(page.Versions) > 5 {
			t.Fatalf("a page of 5 has %d versions", len(page.Versions))
		}
		for _, v := range page.Versions {
			id := aws.ToString(v.Key) + "@" + aws.ToString(v.VersionId)
			if seen[id] {
				t.Fatalf("version %s is listed twice", id)
			}
			seen[id] = true
			count++
		}
	}
	if count != want {
		t.Errorf("pages of 5 list %d versions, want %d", count, want)
	}
	rolled, err := client().ListObjectVersions(t.Context(), &s3.ListObjectVersionsInput{Bucket: aws.String(name), Delimiter: aws.String("/")})
	if err != nil || len(rolled.CommonPrefixes) != 1 || aws.ToString(rolled.CommonPrefixes[0].Prefix) != "b/" || len(rolled.Versions) != 6 {
		t.Errorf("with a delimiter: %d versions, prefixes %v, %v", len(rolled.Versions), rolled.CommonPrefixes, err)
	}
}

func TestSuspendedVersioning(t *testing.T) {
	name := newBucket(t)
	enableVersioning(t, name, types.BucketVersioningStatusEnabled)
	kept := aws.ToString(put(t, name, "k", []byte("kept")).VersionId)
	enableVersioning(t, name, types.BucketVersioningStatusSuspended)
	put(t, name, "k", []byte("null one"))
	put(t, name, "k", []byte("null two"))
	listed, err := client().ListObjectVersions(t.Context(), &s3.ListObjectVersionsInput{Bucket: aws.String(name)})
	if err != nil || len(listed.Versions) != 2 {
		t.Fatalf("ListObjectVersions: %d versions, %v; want the kept one and one null version", len(listed.Versions), err)
	}
	if got, err := getVersion(t, name, "k", "null"); err != nil || got != "null two" {
		t.Errorf("the null version = %q, %v", got, err)
	}
	if got, err := getVersion(t, name, "k", kept); err != nil || got != "kept" {
		t.Errorf("the version with an ID = %q, %v", got, err)
	}
}

func TestDeleteObjects(t *testing.T) {
	name := newBucket(t)
	c := client()
	for _, key := range []string{"a", "b", "dir/c", "kept"} {
		put(t, name, key, []byte(key))
	}
	out, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{
		Bucket: aws.String(name),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{
			{Key: aws.String("a")}, {Key: aws.String("b")}, {Key: aws.String("dir/c")}, {Key: aws.String("never-there")},
		}},
	})
	if err != nil || len(out.Deleted) != 4 || len(out.Errors) != 0 {
		t.Fatalf("DeleteObjects = %d deleted, %d errors, %v", len(out.Deleted), len(out.Errors), err)
	}
	listed, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name)})
	if err != nil || len(listed.Contents) != 1 || aws.ToString(listed.Contents[0].Key) != "kept" {
		t.Errorf("after DeleteObjects the bucket holds %d objects, %v", len(listed.Contents), err)
	}
}

func lockedBucket(t *testing.T) string {
	t.Helper()
	suffix := randomBytes(t, 4)
	name := fmt.Sprintf("compat-lock-%x", suffix)
	if _, err := client().CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatalf("CreateBucket with Object Lock: %v", err)
	}
	// Nothing removes what the tests lock in it, so the bucket stays: it
	// is the server's data directory, which goes with the test run.
	return name
}

func TestObjectLockConfiguration(t *testing.T) {
	name := lockedBucket(t)
	c := client()
	state, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: aws.String(name)})
	if err != nil || state.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("versioning of a bucket created with Object Lock = %q, %v", state.Status, err)
	}
	cfg, err := c.GetObjectLockConfiguration(t.Context(), &s3.GetObjectLockConfigurationInput{Bucket: aws.String(name)})
	if err != nil || cfg.ObjectLockConfiguration == nil || cfg.ObjectLockConfiguration.ObjectLockEnabled != types.ObjectLockEnabledEnabled || cfg.ObjectLockConfiguration.Rule != nil {
		t.Fatalf("GetObjectLockConfiguration = %+v, %v", cfg.ObjectLockConfiguration, err)
	}
	_, err = c.PutObjectLockConfiguration(t.Context(), &s3.PutObjectLockConfigurationInput{
		Bucket: aws.String(name),
		ObjectLockConfiguration: &types.ObjectLockConfiguration{
			ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule:              &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1)}},
		},
	})
	if err != nil {
		t.Fatalf("PutObjectLockConfiguration: %v", err)
	}
	put(t, name, "defaulted", []byte("x"))
	head, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("defaulted")})
	if err != nil || head.ObjectLockMode != types.ObjectLockModeGovernance || head.ObjectLockRetainUntilDate == nil {
		t.Errorf("a version put under a default retention: mode %q, until %v, %v", head.ObjectLockMode, head.ObjectLockRetainUntilDate, err)
	}
	plain := newBucket(t)
	if _, err := c.GetObjectLockConfiguration(t.Context(), &s3.GetObjectLockConfigurationInput{Bucket: aws.String(plain)}); errorCode(err) != "ObjectLockConfigurationNotFoundError" {
		t.Errorf("GetObjectLockConfiguration of a plain bucket: %v", err)
	}
	if _, err := c.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
		Bucket: aws.String(name), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusSuspended},
	}); errorCode(err) != "InvalidBucketState" {
		t.Errorf("suspending versioning on a locked bucket: %v", err)
	}
}

func TestObjectLockCompliance(t *testing.T) {
	name := lockedBucket(t)
	c := client()
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	stored, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("ledger"), Body: strings.NewReader("entries"),
		ObjectLockMode: types.ObjectLockModeCompliance, ObjectLockRetainUntilDate: aws.Time(until),
	})
	if err != nil {
		t.Fatalf("PutObject with compliance retention: %v", err)
	}
	version := stored.VersionId
	retention, err := c.GetObjectRetention(t.Context(), &s3.GetObjectRetentionInput{Bucket: aws.String(name), Key: aws.String("ledger")})
	if err != nil || retention.Retention.Mode != types.ObjectLockRetentionModeCompliance || !retention.Retention.RetainUntilDate.Equal(until) {
		t.Fatalf("GetObjectRetention = %+v, %v", retention.Retention, err)
	}
	// The root credential, with the bypass: refused.
	for _, bypass := range []*bool{nil, aws.Bool(true)} {
		_, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("ledger"), VersionId: version, BypassGovernanceRetention: bypass})
		if errorCode(err) != "AccessDenied" {
			t.Fatalf("deleting a compliance-locked version (bypass %v): %v", bypass != nil, err)
		}
	}
	_, err = c.PutObjectRetention(t.Context(), &s3.PutObjectRetentionInput{
		Bucket: aws.String(name), Key: aws.String("ledger"), VersionId: version, BypassGovernanceRetention: aws.Bool(true),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(until.Add(-time.Minute))},
	})
	if errorCode(err) != "AccessDenied" {
		t.Errorf("shortening a compliance retention: %v", err)
	}
	_, err = c.PutObjectRetention(t.Context(), &s3.PutObjectRetentionInput{
		Bucket: aws.String(name), Key: aws.String("ledger"), VersionId: version,
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(until.Add(time.Hour))},
	})
	if err != nil {
		t.Errorf("extending a compliance retention: %v", err)
	}
	// Deleting the object makes a marker; the version is under it.
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("ledger")}); err != nil {
		t.Fatalf("deleting the object: %v", err)
	}
	if got, err := getVersion(t, name, "ledger", aws.ToString(version)); err != nil || got != "entries" {
		t.Fatalf("the compliance-locked version after all of it = %q, %v", got, err)
	}
	if _, err := c.DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)}); errorCode(err) != "BucketNotEmpty" {
		t.Errorf("deleting a bucket that holds a locked version: %v", err)
	}
}

func TestObjectLockGovernanceAndLegalHold(t *testing.T) {
	name := lockedBucket(t)
	c := client()
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	stored, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("draft"), Body: strings.NewReader("draft"),
		ObjectLockMode: types.ObjectLockModeGovernance, ObjectLockRetainUntilDate: aws.Time(until),
	})
	if err != nil {
		t.Fatalf("PutObject with governance retention: %v", err)
	}
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("draft"), VersionId: stored.VersionId}); errorCode(err) != "AccessDenied" {
		t.Fatalf("deleting a governance-locked version without bypass: %v", err)
	}
	if _, err := c.PutObjectLegalHold(t.Context(), &s3.PutObjectLegalHoldInput{
		Bucket: aws.String(name), Key: aws.String("draft"), VersionId: stored.VersionId, LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOn},
	}); err != nil {
		t.Fatalf("PutObjectLegalHold: %v", err)
	}
	hold, err := c.GetObjectLegalHold(t.Context(), &s3.GetObjectLegalHoldInput{Bucket: aws.String(name), Key: aws.String("draft"), VersionId: stored.VersionId})
	if err != nil || hold.LegalHold.Status != types.ObjectLockLegalHoldStatusOn {
		t.Fatalf("GetObjectLegalHold = %+v, %v", hold.LegalHold, err)
	}
	// Under legal hold the bypass lifts nothing.
	remove := &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("draft"), VersionId: stored.VersionId, BypassGovernanceRetention: aws.Bool(true)}
	if _, err := c.DeleteObject(t.Context(), remove); errorCode(err) != "AccessDenied" {
		t.Fatalf("deleting a version under legal hold: %v", err)
	}
	if _, err := c.PutObjectLegalHold(t.Context(), &s3.PutObjectLegalHoldInput{
		Bucket: aws.String(name), Key: aws.String("draft"), VersionId: stored.VersionId, LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff},
	}); err != nil {
		t.Fatalf("taking the legal hold off: %v", err)
	}
	// The root credential may bypass governance, when it says so.
	if _, err := c.DeleteObject(t.Context(), remove); err != nil {
		t.Fatalf("deleting a governance-locked version with bypass: %v", err)
	}
	if _, err := getVersion(t, name, "draft", aws.ToString(stored.VersionId)); errorCode(err) != "NoSuchVersion" {
		t.Errorf("the removed version: %v", err)
	}
	// A lock asked for in a bucket that cannot hold one is an error.
	plain := newBucket(t)
	_, err = c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(plain), Key: aws.String("k"), Body: strings.NewReader("x"),
		ObjectLockMode: types.ObjectLockModeGovernance, ObjectLockRetainUntilDate: aws.Time(until),
	})
	if errorCode(err) != "InvalidRequest" {
		t.Errorf("a locked put into a bucket without Object Lock: %v", err)
	}
}

// minPart is the smallest part a multipart upload may have before its last.
const minPart = 5 << 20

// sendParts uploads the given parts of a new multipart upload with the SDK
// and returns the upload ID and what a completion lists.
func sendParts(t *testing.T, bucket, key string, in *s3.CreateMultipartUploadInput, parts ...[]byte) (string, []types.CompletedPart) {
	t.Helper()
	c := client()
	in.Bucket, in.Key = aws.String(bucket), aws.String(key)
	created, err := c.CreateMultipartUpload(t.Context(), in)
	if err != nil || aws.ToString(created.UploadId) == "" {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	var listed []types.CompletedPart
	var number int32
	for _, data := range parts {
		number++
		out, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
			Bucket: aws.String(bucket), Key: aws.String(key), UploadId: created.UploadId, PartNumber: aws.Int32(number), Body: bytes.NewReader(data),
		})
		if err != nil || aws.ToString(out.ETag) == "" {
			t.Fatalf("UploadPart %d: %v", number, err)
		}
		// Whatever checksum the SDK sent and the server verified goes
		// into the completion, as the SDK's own upload manager does it.
		listed = append(listed, types.CompletedPart{PartNumber: aws.Int32(number), ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32})
	}
	return aws.ToString(created.UploadId), listed
}

func TestMultipartUpload(t *testing.T) {
	name := newBucket(t)
	c := client()
	first, second := randomBytes(t, minPart+11), randomBytes(t, 70_000)
	id, parts := sendParts(t, name, "films/one.mp4", &s3.CreateMultipartUploadInput{
		ContentType: aws.String("video/mp4"), Metadata: map[string]string{"take": "3"},
	}, first, second)

	listedParts, err := c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: aws.String(name), Key: aws.String("films/one.mp4"), UploadId: aws.String(id)})
	if err != nil || len(listedParts.Parts) != 2 || aws.ToInt64(listedParts.Parts[0].Size) != minPart+11 ||
		aws.ToString(listedParts.Parts[1].ETag) != aws.ToString(parts[1].ETag) || aws.ToBool(listedParts.IsTruncated) {
		t.Fatalf("ListParts = %+v, %v", listedParts, err)
	}
	uploads, err := c.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: aws.String(name), Prefix: aws.String("films/")})
	if err != nil || len(uploads.Uploads) != 1 || aws.ToString(uploads.Uploads[0].UploadId) != id || aws.ToString(uploads.Uploads[0].Key) != "films/one.mp4" {
		t.Fatalf("ListMultipartUploads = %+v, %v", uploads, err)
	}
	if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("films/one.mp4")}); err == nil {
		t.Fatal("the object exists before its upload is completed")
	}

	done, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("films/one.mp4"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	if etag := aws.ToString(done.ETag); !strings.HasSuffix(etag, `-2"`) || aws.ToString(done.Key) != "films/one.mp4" {
		t.Errorf("CompleteMultipartUpload = ETag %s, key %s", etag, aws.ToString(done.Key))
	}
	got, out := get(t, name, "films/one.mp4")
	if !bytes.Equal(got, slices.Concat(first, second)) {
		t.Errorf("GetObject returned %d bytes, want the two parts in order", len(got))
	}
	if aws.ToString(out.ETag) != aws.ToString(done.ETag) || aws.ToString(out.ContentType) != "video/mp4" || out.Metadata["take"] != "3" {
		t.Errorf("GetObject: ETag %s, type %s, metadata %v", aws.ToString(out.ETag), aws.ToString(out.ContentType), out.Metadata)
	}
	// A range across the boundary of the parts.
	ranged, err := c.GetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String(name), Key: aws.String("films/one.mp4"), Range: aws.String(fmt.Sprintf("bytes=%d-%d", minPart+1, minPart+20)),
	})
	if err != nil {
		t.Fatalf("GetObject with a range: %v", err)
	}
	across, _ := io.ReadAll(ranged.Body)
	_ = ranged.Body.Close()
	if !bytes.Equal(across, slices.Concat(first[minPart+1:], second[:10])) {
		t.Errorf("a range across the parts = %d bytes", len(across))
	}
	// The upload is over.
	if _, err := c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: aws.String(name), Key: aws.String("films/one.mp4"), UploadId: aws.String(id)}); errorCode(err) != "NoSuchUpload" {
		t.Errorf("ListParts after completion: code %q (%v), want NoSuchUpload", errorCode(err), err)
	}
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("films/one.mp4")}); err != nil {
		t.Errorf("DeleteObject: %v", err)
	}
}

func TestAbortMultipartUpload(t *testing.T) {
	name := newBucket(t)
	c := client()
	put(t, name, "k", []byte("the object"))
	id, _ := sendParts(t, name, "k", &s3.CreateMultipartUploadInput{}, []byte("a part"))
	ref := &s3.AbortMultipartUploadInput{Bucket: aws.String(name), Key: aws.String("k"), UploadId: aws.String(id)}
	if _, err := c.AbortMultipartUpload(t.Context(), ref); err != nil {
		t.Fatalf("AbortMultipartUpload: %v", err)
	}
	if _, err := c.AbortMultipartUpload(t.Context(), ref); errorCode(err) != "NoSuchUpload" {
		t.Errorf("aborting twice: code %q (%v), want NoSuchUpload", errorCode(err), err)
	}
	_, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
		Bucket: aws.String(name), Key: aws.String("k"), UploadId: aws.String(id), PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("x")),
	})
	if errorCode(err) != "NoSuchUpload" {
		t.Errorf("UploadPart after abort: code %q (%v), want NoSuchUpload", errorCode(err), err)
	}
	uploads, err := c.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: aws.String(name)})
	if err != nil || len(uploads.Uploads) != 0 {
		t.Errorf("uploads after abort = %d, %v", len(uploads.Uploads), err)
	}
	if got, _ := get(t, name, "k"); string(got) != "the object" {
		t.Errorf("aborting an upload changed the object: %q", got)
	}
	// A bucket with an upload still in progress can be deleted: an upload
	// is not an object.
	sendParts(t, name, "left-behind", &s3.CreateMultipartUploadInput{}, []byte("a part"))
	if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("k")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Errorf("DeleteBucket with an upload in progress: %v", err)
	}
}

func TestCompleteMultipartUploadRefusals(t *testing.T) {
	name := newBucket(t)
	c := client()
	id, parts := sendParts(t, name, "k", &s3.CreateMultipartUploadInput{}, []byte("small"), randomBytes(t, minPart), []byte("tail"))
	complete := func(listed ...types.CompletedPart) error {
		_, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
			Bucket: aws.String(name), Key: aws.String("k"), UploadId: aws.String(id),
			MultipartUpload: &types.CompletedMultipartUpload{Parts: listed},
		})
		return err
	}
	wrongTag := types.CompletedPart{PartNumber: aws.Int32(2), ETag: parts[0].ETag}
	missing := types.CompletedPart{PartNumber: aws.Int32(7), ETag: parts[0].ETag}
	for want, listed := range map[string][]types.CompletedPart{
		"InvalidPartOrder": {parts[1], parts[0]},
		"EntityTooSmall":   {parts[0], parts[1]},
		"InvalidPart":      {wrongTag},
	} {
		if err := complete(listed...); errorCode(err) != want {
			t.Errorf("code = %q (%v), want %s", errorCode(err), err, want)
		}
	}
	if err := complete(parts[1], missing); errorCode(err) != "InvalidPart" {
		t.Errorf("a part that was not uploaded: code %q (%v), want InvalidPart", errorCode(err), err)
	}
	if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("k")}); err == nil {
		t.Error("a refused completion made an object")
	}
	// Some of the parts, in order, with the last one small: an object.
	if err := complete(parts[1], parts[2]); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	if got, _ := get(t, name, "k"); len(got) != minPart+4 || string(got[minPart:]) != "tail" {
		t.Errorf("the object is %d bytes", len(got))
	}
}

// Two customer keys for SSE-C - thirty-two times "k" and thirty-two times
// "o" - in base64, each with the MD5 digest that S3 wants beside it. They are
// written out because this suite computes no MD5 of its own.
const (
	customerKeyK    = "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s="
	customerKeyKMD5 = "mT2HRsMGJ5IX5C+0rreZ8Q=="
	customerKeyO    = "b29vb29vb29vb29vb29vb29vb29vb29vb29vb29vb28="
	customerKeyOMD5 = "PU6HMsdu0iozac5HrrKJcg=="
)

func TestSSECustomerKey(t *testing.T) {
	name := newBucket(t)
	c := client()
	key, digest := aws.String(customerKeyK), aws.String(customerKeyKMD5)
	data := randomBytes(t, 200_000)
	put, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("secret"), Body: bytes.NewReader(data),
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	})
	if err != nil {
		t.Fatalf("PutObject with a customer key: %v", err)
	}
	if aws.ToString(put.SSECustomerAlgorithm) != "AES256" || aws.ToString(put.SSECustomerKeyMD5) == "" {
		t.Errorf("PutObject answered algorithm %q, digest %q", aws.ToString(put.SSECustomerAlgorithm), aws.ToString(put.SSECustomerKeyMD5))
	}
	out, err := c.GetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String(name), Key: aws.String("secret"), SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	})
	if err != nil {
		t.Fatalf("GetObject with the key: %v", err)
	}
	got, _ := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if !bytes.Equal(got, data) || aws.ToString(out.SSECustomerKeyMD5) != aws.ToString(put.SSECustomerKeyMD5) {
		t.Errorf("GetObject returned %d bytes, digest %q", len(got), aws.ToString(out.SSECustomerKeyMD5))
	}
	if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{
		Bucket: aws.String(name), Key: aws.String("secret"), SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	}); err != nil {
		t.Errorf("HeadObject with the key: %v", err)
	}
	if _, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("secret")}); errorCode(err) != "InvalidRequest" {
		t.Errorf("GetObject without the key: code %q (%v), want InvalidRequest", errorCode(err), err)
	}
	_, err = c.GetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String(name), Key: aws.String("secret"), SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: aws.String(customerKeyO), SSECustomerKeyMD5: aws.String(customerKeyOMD5),
	})
	if errorCode(err) != "AccessDenied" {
		t.Errorf("GetObject with another key: code %q (%v), want AccessDenied", errorCode(err), err)
	}
	if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("secret")}); err == nil {
		t.Error("HeadObject without the key succeeded")
	}
}

func TestSSECustomerKeyMultipart(t *testing.T) {
	name := newBucket(t)
	c := client()
	key, digest := aws.String(customerKeyK), aws.String(customerKeyKMD5)
	created, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("film"), SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload with a customer key: %v", err)
	}
	contents := [][]byte{randomBytes(t, minPart), randomBytes(t, 999)}
	var parts []types.CompletedPart
	var number int32
	for _, data := range contents {
		number++
		sent, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
			Bucket: aws.String(name), Key: aws.String("film"), UploadId: created.UploadId, PartNumber: aws.Int32(number), Body: bytes.NewReader(data),
			SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
		})
		if err != nil {
			t.Fatalf("UploadPart %d: %v", number, err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(number), ETag: sent.ETag, ChecksumCRC32: sent.ChecksumCRC32})
	}
	if _, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
		Bucket: aws.String(name), Key: aws.String("film"), UploadId: created.UploadId, PartNumber: aws.Int32(3), Body: bytes.NewReader([]byte("x")),
	}); errorCode(err) != "InvalidRequest" {
		t.Errorf("UploadPart without the key: code %q (%v), want InvalidRequest", errorCode(err), err)
	}
	// With the key, as the SDKs' transfer managers complete an upload;
	// and not with another.
	if _, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("film"), UploadId: created.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: aws.String(customerKeyO), SSECustomerKeyMD5: aws.String(customerKeyOMD5),
	}); errorCode(err) != "AccessDenied" {
		t.Errorf("CompleteMultipartUpload with another key: code %q (%v), want AccessDenied", errorCode(err), err)
	}
	if _, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("film"), UploadId: created.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	out, err := c.GetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String(name), Key: aws.String("film"), SSECustomerAlgorithm: aws.String("AES256"), SSECustomerKey: key, SSECustomerKeyMD5: digest,
	})
	if err != nil {
		t.Fatalf("GetObject with the key: %v", err)
	}
	got, _ := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if !bytes.Equal(got, slices.Concat(contents...)) {
		t.Errorf("GetObject returned %d bytes", len(got))
	}
}

func TestSSEKMS(t *testing.T) {
	name := newBucket(t)
	c := client()
	put, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("k"), Body: bytes.NewReader([]byte("hello")),
		ServerSideEncryption:    types.ServerSideEncryptionAwsKms,
		SSEKMSEncryptionContext: aws.String("eyJ0ZWFtIjoiZmluYW5jZSJ9"), // {"team":"finance"}
	})
	if err != nil {
		t.Fatalf("PutObject with SSE-KMS: %v", err)
	}
	if put.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(put.SSEKMSKeyId) == "" {
		t.Errorf("PutObject answered %q, key %q", put.ServerSideEncryption, aws.ToString(put.SSEKMSKeyId))
	}
	got, out := get(t, name, "k")
	if string(got) != "hello" || out.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(out.SSEKMSKeyId) != aws.ToString(put.SSEKMSKeyId) {
		t.Errorf("GetObject = %q, %q, key %q", got, out.ServerSideEncryption, aws.ToString(out.SSEKMSKeyId))
	}
	// The key the server named can be asked for by name; no other can.
	if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("named"), Body: bytes.NewReader([]byte("x")),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: put.SSEKMSKeyId,
	}); err != nil {
		t.Errorf("PutObject under the deployment's key by name: %v", err)
	}
	_, err = c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("other"), Body: bytes.NewReader([]byte("x")),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String("arn:aws:kms:us-east-1:111122223333:key/none"),
	})
	if errorCode(err) != "InvalidArgument" {
		t.Errorf("PutObject under another KMS key: code %q (%v), want InvalidArgument", errorCode(err), err)
	}
	// The default says what it is.
	plain := put2(t, name)
	if plain != types.ServerSideEncryptionAes256 {
		t.Errorf("a plain object is encrypted as %q", plain)
	}
}

func put2(t *testing.T, bucket string) types.ServerSideEncryption {
	t.Helper()
	put(t, bucket, "plain", []byte("x"))
	_, out := get(t, bucket, "plain")
	return out.ServerSideEncryption
}

func TestBucketPolicyPublicRead(t *testing.T) {
	name := newBucket(t)
	c := client()
	nobody := newClient(clientOptions{endpoint: target.endpoint, pathStyle: true, anonymous: true})
	put(t, name, "index.html", []byte("<h1>hello</h1>"))

	if _, err := nobody.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("index.html")}); errorCode(err) != "AccessDenied" {
		t.Fatalf("anonymous GetObject before a policy: code %q (%v), want AccessDenied", errorCode(err), err)
	}
	if _, err := c.GetBucketPolicy(t.Context(), &s3.GetBucketPolicyInput{Bucket: aws.String(name)}); errorCode(err) != "NoSuchBucketPolicy" {
		t.Errorf("GetBucketPolicy without one: code %q (%v)", errorCode(err), err)
	}
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Sid":"public","Effect":"Allow","Principal":"*",`+
		`"Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::%s/*"}]}`, name)
	if _, err := c.PutBucketPolicy(t.Context(), &s3.PutBucketPolicyInput{Bucket: aws.String(name), Policy: aws.String(policy)}); err != nil {
		t.Fatalf("PutBucketPolicy: %v", err)
	}
	got, err := c.GetBucketPolicy(t.Context(), &s3.GetBucketPolicyInput{Bucket: aws.String(name)})
	if err != nil || aws.ToString(got.Policy) != policy {
		t.Errorf("GetBucketPolicy = %q, %v", aws.ToString(got.Policy), err)
	}
	out, err := nobody.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("index.html")})
	if err != nil {
		t.Fatalf("anonymous GetObject of what the policy opens: %v", err)
	}
	body, _ := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if string(body) != "<h1>hello</h1>" {
		t.Errorf("anonymous GetObject = %q", body)
	}
	// Nobody writes, whatever the policy says.
	if _, err := nobody.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(name), Key: aws.String("defaced"), Body: bytes.NewReader([]byte("x"))}); errorCode(err) != "AccessDenied" {
		t.Errorf("anonymous PutObject: code %q (%v), want AccessDenied", errorCode(err), err)
	}
	if _, err := nobody.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("index.html")}); errorCode(err) != "AccessDenied" {
		t.Errorf("anonymous DeleteObject: code %q (%v), want AccessDenied", errorCode(err), err)
	}
	if _, err := c.DeleteBucketPolicy(t.Context(), &s3.DeleteBucketPolicyInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("DeleteBucketPolicy: %v", err)
	}
	if _, err := nobody.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("index.html")}); errorCode(err) != "AccessDenied" {
		t.Errorf("anonymous GetObject after the policy was removed: code %q (%v)", errorCode(err), err)
	}
}

func TestBucketCors(t *testing.T) {
	name := newBucket(t)
	c := client()
	if _, err := c.GetBucketCors(t.Context(), &s3.GetBucketCorsInput{Bucket: aws.String(name)}); errorCode(err) != "NoSuchCORSConfiguration" {
		t.Errorf("GetBucketCors without rules: code %q (%v)", errorCode(err), err)
	}
	rules := []types.CORSRule{{
		ID: aws.String("app"), AllowedOrigins: []string{"https://app.example"}, AllowedMethods: []string{"GET", "PUT"},
		AllowedHeaders: []string{"*"}, ExposeHeaders: []string{"ETag"}, MaxAgeSeconds: aws.Int32(300),
	}}
	if _, err := c.PutBucketCors(t.Context(), &s3.PutBucketCorsInput{Bucket: aws.String(name), CORSConfiguration: &types.CORSConfiguration{CORSRules: rules}}); err != nil {
		t.Fatalf("PutBucketCors: %v", err)
	}
	got, err := c.GetBucketCors(t.Context(), &s3.GetBucketCorsInput{Bucket: aws.String(name)})
	if err != nil || len(got.CORSRules) != 1 || !slices.Equal(got.CORSRules[0].AllowedMethods, []string{"GET", "PUT"}) ||
		aws.ToInt32(got.CORSRules[0].MaxAgeSeconds) != 300 || aws.ToString(got.CORSRules[0].ID) != "app" {
		t.Errorf("GetBucketCors = %+v, %v", got, err)
	}
	// The preflight a browser sends, without credentials.
	preflight := func(origin string) (int, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, target.endpoint+"/"+name+"/k", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "PUT")
		req.Header.Set("Access-Control-Request-Headers", "content-type")
		resp, err := httpClient().Do(req)
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}
	if status, header := preflight("https://app.example"); status != http.StatusOK || header.Get("Access-Control-Allow-Origin") != "https://app.example" ||
		header.Get("Access-Control-Max-Age") != "300" {
		t.Errorf("preflight = %d, %v", status, header)
	}
	if status, header := preflight("https://evil.example"); status != http.StatusForbidden || header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight from another origin = %d, %v", status, header)
	}
	if _, err := c.DeleteBucketCors(t.Context(), &s3.DeleteBucketCorsInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("DeleteBucketCors: %v", err)
	}
	if status, _ := preflight("https://app.example"); status != http.StatusForbidden {
		t.Errorf("preflight after the rules were removed = %d", status)
	}
}

func TestTagging(t *testing.T) {
	name := newBucket(t)
	c := client()
	tagSet := func(pairs ...string) *types.Tagging {
		set := &types.Tagging{}
		for i := 0; i+1 < len(pairs); i += 2 {
			set.TagSet = append(set.TagSet, types.Tag{Key: aws.String(pairs[i]), Value: aws.String(pairs[i+1])})
		}
		return set
	}
	if _, err := c.PutBucketTagging(t.Context(), &s3.PutBucketTaggingInput{Bucket: aws.String(name), Tagging: tagSet("team", "finance")}); err != nil {
		t.Fatalf("PutBucketTagging: %v", err)
	}
	bucketTags, err := c.GetBucketTagging(t.Context(), &s3.GetBucketTaggingInput{Bucket: aws.String(name)})
	if err != nil || len(bucketTags.TagSet) != 1 || aws.ToString(bucketTags.TagSet[0].Value) != "finance" {
		t.Errorf("GetBucketTagging = %+v, %v", bucketTags, err)
	}
	if _, err := c.DeleteBucketTagging(t.Context(), &s3.DeleteBucketTaggingInput{Bucket: aws.String(name)}); err != nil {
		t.Errorf("DeleteBucketTagging: %v", err)
	}
	if _, err := c.GetBucketTagging(t.Context(), &s3.GetBucketTaggingInput{Bucket: aws.String(name)}); errorCode(err) != "NoSuchTagSet" {
		t.Errorf("GetBucketTagging without tags: code %q (%v)", errorCode(err), err)
	}

	if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("report"), Body: bytes.NewReader([]byte("q3")), Tagging: aws.String("project=apollo&stage=draft+one"),
	}); err != nil {
		t.Fatalf("PutObject with tags: %v", err)
	}
	objectTags, err := c.GetObjectTagging(t.Context(), &s3.GetObjectTaggingInput{Bucket: aws.String(name), Key: aws.String("report")})
	if err != nil || len(objectTags.TagSet) != 2 {
		t.Fatalf("GetObjectTagging = %+v, %v", objectTags, err)
	}
	head, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("report")})
	if err != nil {
		t.Fatal(err)
	}
	_, out := get(t, name, "report")
	if aws.ToInt32(out.TagCount) != 2 || aws.ToInt64(head.ContentLength) != 2 {
		t.Errorf("TagCount = %d", aws.ToInt32(out.TagCount))
	}
	if _, err := c.PutObjectTagging(t.Context(), &s3.PutObjectTaggingInput{Bucket: aws.String(name), Key: aws.String("report"), Tagging: tagSet("stage", "final")}); err != nil {
		t.Fatalf("PutObjectTagging: %v", err)
	}
	objectTags, err = c.GetObjectTagging(t.Context(), &s3.GetObjectTaggingInput{Bucket: aws.String(name), Key: aws.String("report")})
	if err != nil || len(objectTags.TagSet) != 1 || aws.ToString(objectTags.TagSet[0].Value) != "final" {
		t.Errorf("GetObjectTagging after replacing = %+v, %v", objectTags, err)
	}
	if _, err := c.DeleteObjectTagging(t.Context(), &s3.DeleteObjectTaggingInput{Bucket: aws.String(name), Key: aws.String("report")}); err != nil {
		t.Errorf("DeleteObjectTagging: %v", err)
	}
	if got, _ := get(t, name, "report"); string(got) != "q3" {
		t.Errorf("the object after its tags were deleted: %q", got)
	}
}

// TestMultipartUploadWithTags: tags given when a multipart upload is created
// are the tags of the object it completes, as they were sent - a bucket made
// with CreateBucket keeps the case of its tags (ADR-0018).
func TestMultipartUploadWithTags(t *testing.T) {
	name := newBucket(t)
	c := client()
	first, second := randomBytes(t, minPart), randomBytes(t, 1000)
	id, parts := sendParts(t, name, "tagged", &s3.CreateMultipartUploadInput{Tagging: aws.String("Project=Apollo&stage=draft+one")}, first, second)
	if _, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("tagged"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	tags, err := c.GetObjectTagging(t.Context(), &s3.GetObjectTaggingInput{Bucket: aws.String(name), Key: aws.String("tagged")})
	if err != nil {
		t.Fatalf("GetObjectTagging: %v", err)
	}
	got := map[string]string{}
	for _, tag := range tags.TagSet {
		got[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if want := map[string]string{"Project": "Apollo", "stage": "draft one"}; len(tags.TagSet) != len(want) || !maps.Equal(got, want) {
		t.Errorf("GetObjectTagging = %v, want %v", got, want)
	}
	data, out := get(t, name, "tagged")
	if !bytes.Equal(data, slices.Concat(first, second)) || aws.ToInt32(out.TagCount) != 2 {
		t.Errorf("GetObject: %d bytes, TagCount %d", len(data), aws.ToInt32(out.TagCount))
	}
}

func TestBucketLifecycleConfiguration(t *testing.T) {
	name := newBucket(t)
	c := client()
	if _, err := c.GetBucketLifecycleConfiguration(t.Context(), &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(name)}); errorCode(err) != "NoSuchLifecycleConfiguration" {
		t.Errorf("GetBucketLifecycleConfiguration without rules: code %q (%v)", errorCode(err), err)
	}
	rules := []types.LifecycleRule{
		{
			ID: aws.String("logs"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("logs/")},
			Expiration:                     &types.LifecycleExpiration{Days: aws.Int32(30)},
			NoncurrentVersionExpiration:    &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(7)},
			AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(2)},
		},
		{
			ID: aws.String("markers"), Status: types.ExpirationStatusDisabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
			Expiration: &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)},
		},
	}
	if _, err := c.PutBucketLifecycleConfiguration(t.Context(), &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(name), LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: rules},
	}); err != nil {
		t.Fatalf("PutBucketLifecycleConfiguration: %v", err)
	}
	got, err := c.GetBucketLifecycleConfiguration(t.Context(), &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(name)})
	if err != nil || len(got.Rules) != 2 {
		t.Fatalf("GetBucketLifecycleConfiguration = %+v, %v", got, err)
	}
	first, second := got.Rules[0], got.Rules[1]
	if aws.ToString(first.ID) != "logs" || first.Status != types.ExpirationStatusEnabled || first.Filter == nil || aws.ToString(first.Filter.Prefix) != "logs/" ||
		first.Expiration == nil || aws.ToInt32(first.Expiration.Days) != 30 || first.NoncurrentVersionExpiration == nil ||
		aws.ToInt32(first.NoncurrentVersionExpiration.NoncurrentDays) != 7 || first.AbortIncompleteMultipartUpload == nil ||
		aws.ToInt32(first.AbortIncompleteMultipartUpload.DaysAfterInitiation) != 2 {
		t.Errorf("the first rule reads back as %+v", first)
	}
	if second.Status != types.ExpirationStatusDisabled || second.Expiration == nil || !aws.ToBool(second.Expiration.ExpiredObjectDeleteMarker) {
		t.Errorf("the second rule reads back as %+v", second)
	}
	// A transition is not something this store can do, and says so.
	_, err = c.PutBucketLifecycleConfiguration(t.Context(), &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(name), LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID: aws.String("cold"), Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
			Transitions: []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassGlacier}},
		}}},
	})
	if errorCode(err) != "NotImplemented" {
		t.Errorf("a transition: code %q (%v), want NotImplemented", errorCode(err), err)
	}
	if _, err := c.DeleteBucketLifecycle(t.Context(), &s3.DeleteBucketLifecycleInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("DeleteBucketLifecycle: %v", err)
	}
	if _, err := c.GetBucketLifecycleConfiguration(t.Context(), &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(name)}); errorCode(err) != "NoSuchLifecycleConfiguration" {
		t.Errorf("after removal: code %q (%v)", errorCode(err), err)
	}
}

func TestCopyObject(t *testing.T) {
	name := newBucket(t)
	c := client()
	data := randomBytes(t, 150_000)
	if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(name), Key: aws.String("dir/source file"), Body: bytes.NewReader(data),
		ContentType: aws.String("image/png"), Metadata: map[string]string{"owner": "albie"},
	}); err != nil {
		t.Fatal(err)
	}
	source := aws.String(name + "/dir/source%20file")
	out, err := c.CopyObject(t.Context(), &s3.CopyObjectInput{Bucket: aws.String(name), Key: aws.String("copy"), CopySource: source})
	if err != nil || out.CopyObjectResult == nil || aws.ToString(out.CopyObjectResult.ETag) == "" {
		t.Fatalf("CopyObject = %+v, %v", out, err)
	}
	got, head := get(t, name, "copy")
	if !bytes.Equal(got, data) || aws.ToString(head.ContentType) != "image/png" || head.Metadata["owner"] != "albie" ||
		aws.ToString(head.ETag) != aws.ToString(out.CopyObjectResult.ETag) {
		t.Errorf("the copy: %d bytes, type %s, metadata %v", len(got), aws.ToString(head.ContentType), head.Metadata)
	}
	if _, err := c.CopyObject(t.Context(), &s3.CopyObjectInput{
		Bucket: aws.String(name), Key: aws.String("replaced"), CopySource: source,
		MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("text/plain"), Metadata: map[string]string{"stage": "final"},
	}); err != nil {
		t.Fatalf("CopyObject with REPLACE: %v", err)
	}
	if _, head := get(t, name, "replaced"); aws.ToString(head.ContentType) != "text/plain" || head.Metadata["stage"] != "final" || head.Metadata["owner"] != "" {
		t.Errorf("the copy with replaced metadata: type %s, metadata %v", aws.ToString(head.ContentType), head.Metadata)
	}
	_, err = c.CopyObject(t.Context(), &s3.CopyObjectInput{
		Bucket: aws.String(name), Key: aws.String("never"), CopySource: source, CopySourceIfMatch: aws.String(`"0123456789abcdef0123456789abcdef"`),
	})
	if errorCode(err) != "PreconditionFailed" {
		t.Errorf("CopyObject whose condition fails: code %q (%v)", errorCode(err), err)
	}
	if _, err := c.CopyObject(t.Context(), &s3.CopyObjectInput{Bucket: aws.String(name), Key: aws.String("never"), CopySource: aws.String(name + "/missing")}); errorCode(err) != "NoSuchKey" {
		t.Errorf("CopyObject of a missing source: code %q (%v)", errorCode(err), err)
	}
}

func TestUploadPartCopy(t *testing.T) {
	name := newBucket(t)
	c := client()
	data := randomBytes(t, minPart+5000)
	put(t, name, "source", data)
	created, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: aws.String(name), Key: aws.String("assembled")})
	if err != nil {
		t.Fatal(err)
	}
	var parts []types.CompletedPart
	var number int32
	for _, span := range []string{fmt.Sprintf("bytes=0-%d", minPart-1), fmt.Sprintf("bytes=%d-%d", minPart, minPart+4999)} {
		number++
		out, err := c.UploadPartCopy(t.Context(), &s3.UploadPartCopyInput{
			Bucket: aws.String(name), Key: aws.String("assembled"), UploadId: created.UploadId, PartNumber: aws.Int32(number),
			CopySource: aws.String(name + "/source"), CopySourceRange: aws.String(span),
		})
		if err != nil || out.CopyPartResult == nil {
			t.Fatalf("UploadPartCopy %d: %v", number, err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(number), ETag: out.CopyPartResult.ETag})
	}
	if _, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("assembled"), UploadId: created.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	if got, _ := get(t, name, "assembled"); !bytes.Equal(got, data) {
		t.Errorf("the object assembled from copied parts is %d bytes", len(got))
	}
}

func TestConditionalGet(t *testing.T) {
	name := newBucket(t)
	c := client()
	etag := aws.ToString(put(t, name, "k", []byte("hello")).ETag)
	if etag != helloETag {
		t.Fatalf("ETag = %s", etag)
	}
	status := func(err error) int {
		var failed interface{ HTTPStatusCode() int }
		if errors.As(err, &failed) {
			return failed.HTTPStatusCode()
		}
		return 0
	}
	_, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k"), IfNoneMatch: aws.String(etag)})
	if status(err) != http.StatusNotModified {
		t.Errorf("GetObject with If-None-Match of its own tag: %v", err)
	}
	_, err = c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k"), IfMatch: aws.String(`"another"`)})
	if errorCode(err) != "PreconditionFailed" {
		t.Errorf("GetObject with If-Match of another tag: code %q (%v)", errorCode(err), err)
	}
	out, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(name), Key: aws.String("k"), IfMatch: aws.String(etag)})
	if err != nil {
		t.Fatalf("GetObject with If-Match of its own tag: %v", err)
	}
	_ = out.Body.Close()
	_, err = c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("k"), IfModifiedSince: aws.Time(time.Now().Add(time.Hour))})
	if status(err) != http.StatusNotModified {
		t.Errorf("HeadObject with If-Modified-Since in the future: %v", err)
	}
}

func TestListObjectsV1(t *testing.T) {
	name := newBucket(t)
	c := client()
	for _, key := range []string{"a", "b", "dir/1", "dir/2", "e"} {
		put(t, name, key, []byte(key))
	}
	var seen []string
	var marker *string
	for range 10 {
		page, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: aws.String(name), Delimiter: aws.String("/"), MaxKeys: aws.Int32(2), Marker: marker})
		if err != nil {
			t.Fatalf("ListObjects: %v", err)
		}
		for _, entry := range page.Contents {
			seen = append(seen, aws.ToString(entry.Key))
		}
		for _, prefix := range page.CommonPrefixes {
			seen = append(seen, aws.ToString(prefix.Prefix))
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		marker = page.NextMarker
	}
	slices.Sort(seen)
	if !slices.Equal(seen, []string{"a", "b", "dir/", "e"}) {
		t.Errorf("ListObjects, page by page, listed %v", seen)
	}
}

// attempts is an HTTP client of the SDK that counts the requests it sends:
// one for each attempt of an operation.
type attempts struct {
	next s3.HTTPClient
	sent *atomic.Int32
}

// Do implements s3.HTTPClient.
func (a attempts) Do(req *http.Request) (*http.Response, error) {
	a.sent.Add(1)
	return a.next.Do(req)
}

// quotaAdmin makes one call to the management API's listener as root, at a
// path below its address, and returns the status and the body of the
// answer.
func quotaAdmin(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "https://"+target.adminAddr+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+target.accessKey+":"+target.secretKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := &http.Client{
		Timeout:   time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: target.pool, MinVersion: tls.VersionTLS12}},
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp.StatusCode, answer
}

// quotaRefusalsSoFar returns how many writes the server has refused for a
// quota since it started (cactusfs_quota_refusals_total).
func quotaRefusalsSoFar(t *testing.T) int64 {
	t.Helper()
	status, body := quotaAdmin(t, http.MethodGet, "/metrics", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics = %d", status)
	}
	for line := range strings.Lines(string(body)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "cactusfs_quota_refusals_total "); ok {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatalf("cactusfs_quota_refusals_total = %q: %v", value, err)
			}
			return n
		}
	}
	t.Fatal("GET /metrics: cactusfs_quota_refusals_total is not shown")
	return 0
}

// TestQuotaExceededIsNotRetried: a write that a bucket's quota refuses is
// answered 403 QuotaExceeded (ADR-0024), which the SDK takes for the
// caller's fault: it makes one attempt and does not try again - where a 503
// or a 507 would be tried again by the same client, whose retryer, as the
// SDK makes it by default, makes up to three attempts. A PutObject and an
// UploadPart past the quota are each refused after one request, the server
// counted one refusal for each, and nothing was stored.
func TestQuotaExceededIsNotRetried(t *testing.T) {
	name := newBucket(t)
	if status, body := quotaAdmin(t, http.MethodPut, "/api/v1/buckets/"+name+"/quota", []byte(`{"quota_bytes":1024}`)); status != http.StatusOK {
		t.Fatalf("PUT the quota of %s = %d %s", name, status, body)
	}
	put(t, name, "fits", randomBytes(t, 1000))
	c := client()
	upload, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: aws.String(name), Key: aws.String("parts")})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	// Registered after the bucket's own clean-up, so run before it: a
	// bucket with an upload in progress is not deleted.
	t.Cleanup(func() {
		_, _ = c.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{
			Bucket: aws.String(name), Key: aws.String("parts"), UploadId: upload.UploadId,
		})
	})

	before := quotaRefusalsSoFar(t)
	for _, call := range []struct {
		name string
		do   func(count func(*s3.Options)) error
	}{
		{"PutObject", func(count func(*s3.Options)) error {
			_, err := c.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String(name), Key: aws.String("too-much"), Body: bytes.NewReader(randomBytes(t, 100)),
			}, count)
			return err
		}},
		{"UploadPart", func(count func(*s3.Options)) error {
			_, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
				Bucket: aws.String(name), Key: aws.String("parts"), UploadId: upload.UploadId, PartNumber: aws.Int32(1),
				Body: bytes.NewReader(randomBytes(t, 100)),
			}, count)
			return err
		}},
	} {
		var sent atomic.Int32
		allowed := 0
		err := call.do(func(o *s3.Options) {
			if o.Retryer != nil {
				allowed = o.Retryer.MaxAttempts()
			}
			o.HTTPClient = attempts{next: o.HTTPClient, sent: &sent}
		})
		var failed interface{ HTTPStatusCode() int }
		if !errors.As(err, &failed) || failed.HTTPStatusCode() != http.StatusForbidden || errorCode(err) != "QuotaExceeded" {
			t.Errorf("%s past the quota: %v; want 403 QuotaExceeded", call.name, err)
		}
		if allowed < 2 {
			t.Errorf("%s: the client makes %d attempts at most: the test shows nothing of retries", call.name, allowed)
		}
		if got := sent.Load(); got != 1 {
			t.Errorf("%s past the quota was sent %d times; want one attempt", call.name, got)
		}
	}
	if got := quotaRefusalsSoFar(t) - before; got != 2 {
		t.Errorf("the server counted %d refusals for the quota; want 2, one for each request", got)
	}
	if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String("too-much")}); errorCode(err) != "NotFound" {
		t.Errorf("HeadObject of the refused object: %v; want NotFound", err)
	}
}

// uploadLimitDefault is the built-in default upload limit of a deployment
// that has set none: 5 TiB (object.MaxMultipartSize).
const uploadLimitDefault = 5 << 40

// setUploadDefault sets the deployment's default upload limit (ADR-0046).
// It takes its own context: it also runs in a clean-up, after the test's
// context has ended.
func setUploadDefault(ctx context.Context, limit int64) error {
	body := []byte(`{"default_max_upload_bytes":` + strconv.FormatInt(limit, 10) + `}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://"+target.adminAddr+"/api/v1/settings/uploads", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+target.accessKey+":"+target.secretKey)
	req.Header.Set("Content-Type", "application/json")
	c := &http.Client{
		Timeout:   time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: target.pool, MinVersion: tls.VersionTLS13}},
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PUT /settings/uploads %d = %d %s", limit, resp.StatusCode, answer)
	}
	return nil
}

// TestUploadOverTheLimitIsEntityTooLarge (PLAN AM.9, ADR-0046): with the
// deployment's default lowered, root - who has no user record and is held
// to the default - is refused a PutObject, the completion of a multipart
// upload and a CopyObject over it with S3's EntityTooLarge, which an SDK
// does not retry, and nothing is stored; an object at the limit is taken.
// The default is set back to 5 TiB at the end. Not parallel, as no test of
// the suite is: while the default is lowered nothing else uploads.
func TestUploadOverTheLimitIsEntityTooLarge(t *testing.T) {
	name := newBucket(t)
	c := client()
	const limit = minPart + 1000
	// Sent under the built-in default: a source over the limit, and the
	// parts of an upload whose total is over it.
	put(t, name, "source", randomBytes(t, limit+1))
	id, parts := sendParts(t, name, "parts", &s3.CreateMultipartUploadInput{}, randomBytes(t, minPart), randomBytes(t, 2000))
	t.Cleanup(func() {
		_, _ = c.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{Bucket: aws.String(name), Key: aws.String("parts"), UploadId: aws.String(id)})
	})
	t.Cleanup(func() {
		if err := setUploadDefault(context.Background(), uploadLimitDefault); err != nil {
			t.Errorf("the default set back to 5 TiB: %v", err)
		}
	})
	if err := setUploadDefault(t.Context(), limit); err != nil {
		t.Fatal(err)
	}

	_, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(name), Key: aws.String("over"), Body: bytes.NewReader(randomBytes(t, limit+1))})
	if errorCode(err) != "EntityTooLarge" {
		t.Errorf("PutObject of %d bytes under a limit of %d: %v; want EntityTooLarge", limit+1, limit, err)
	}
	put(t, name, "at-the-limit", randomBytes(t, limit))
	_, err = c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(name), Key: aws.String("parts"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if errorCode(err) != "EntityTooLarge" {
		t.Errorf("CompleteMultipartUpload of %d bytes under a limit of %d: %v; want EntityTooLarge", minPart+2000, limit, err)
	}
	_, err = c.CopyObject(t.Context(), &s3.CopyObjectInput{Bucket: aws.String(name), Key: aws.String("copy"), CopySource: aws.String(name + "/source")})
	if errorCode(err) != "EntityTooLarge" {
		t.Errorf("CopyObject of %d bytes under a limit of %d: %v; want EntityTooLarge", limit+1, limit, err)
	}
	for _, key := range []string{"over", "parts", "copy"} {
		if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String(key)}); errorCode(err) != "NotFound" {
			t.Errorf("HeadObject of the refused %s: %v; want NotFound", key, err)
		}
	}
}

// subBucketAdmin makes one call to the management API as root and returns
// the status and the body of the answer. It takes its own context: it also
// runs in a clean-up, after the test's context has ended.
func subBucketAdmin(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+target.adminAddr+"/api/v1"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+target.accessKey+":"+target.secretKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := &http.Client{
		Timeout:   time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: target.pool, MinVersion: tls.VersionTLS13}},
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	return resp.StatusCode, answer, err
}

// setSubBucketDepth sets how deep sub-buckets may nest: 0 for no limit
// (ADR-0047). It waits out a 503 while the server's metadata level is below
// the one the setting needs.
func setSubBucketDepth(ctx context.Context, depth int) error {
	body := []byte(`{"max_depth":` + strconv.Itoa(depth) + `}`)
	for {
		status, answer, err := subBucketAdmin(ctx, http.MethodPut, "/settings/sub-buckets", body)
		switch {
		case err != nil:
			return err
		case status == http.StatusOK:
			return nil
		case status != http.StatusServiceUnavailable:
			return fmt.Errorf("PUT /settings/sub-buckets %d = %d %s", depth, status, answer)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("PUT /settings/sub-buckets %d: still 503 %s: %w", depth, answer, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// subBucketPath is the management API's path of a sub-bucket of a bucket:
// a nested one's segments joined by an encoded slash (ADR-0039).
func subBucketPath(bucket, path string) string {
	return "/buckets/" + bucket + "/subbuckets/" + strings.ReplaceAll(path, "/", "%2F")
}

// TestKeyUnderATwentyLevelSubBucket (PLAN AP.9, ADR-0047): with no limit of
// depth, a bucket holds a sub-bucket 20 levels deep, and a key under it is
// an ordinary key to an S3 client: written, read back, its metadata read,
// listed under its prefix, and its sub-bucket listed as a common prefix of
// the level above. The depth is set back to 15, the default, at the end.
func TestKeyUnderATwentyLevelSubBucket(t *testing.T) {
	name := newBucket(t)
	c := client()
	t.Cleanup(func() {
		if err := setSubBucketDepth(context.Background(), 15); err != nil {
			t.Errorf("the depth set back to 15: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := setSubBucketDepth(ctx, 0); err != nil {
		t.Fatal(err)
	}
	segments := make([]string, 20)
	for i := range segments {
		segments[i] = fmt.Sprintf("level-%02d", i+1)
	}
	path := func(depth int) string { return strings.Join(segments[:depth], "/") }
	// Removed deepest first, before the bucket is.
	t.Cleanup(func() {
		for depth := len(segments); depth >= 1; depth-- {
			_, _, _ = subBucketAdmin(context.Background(), http.MethodDelete, subBucketPath(name, path(depth)), nil)
		}
	})
	for depth := 1; depth <= len(segments); depth++ {
		status, answer, err := subBucketAdmin(t.Context(), http.MethodPut, subBucketPath(name, path(depth)), []byte(`{}`))
		if err != nil || status != http.StatusOK {
			t.Fatalf("PUT the sub-bucket at level %d = %d %s (%v)", depth, status, answer, err)
		}
	}

	key := path(20) + "/object.txt"
	data := randomBytes(t, 3000)
	put(t, name, key, data)
	if got, _ := get(t, name, key); !bytes.Equal(got, data) {
		t.Errorf("GetObject of %s: the content differs", key)
	}
	head, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String(key)})
	if err != nil {
		t.Errorf("HeadObject of %s: %v", key, err)
	} else if aws.ToInt64(head.ContentLength) != int64(len(data)) {
		t.Errorf("HeadObject of %s: a length of %d, want %d", key, aws.ToInt64(head.ContentLength), len(data))
	}
	listed, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(name), Prefix: aws.String(path(20) + "/")})
	if err != nil {
		t.Fatalf("ListObjectsV2 under level 20: %v", err)
	}
	if len(listed.Contents) != 1 || aws.ToString(listed.Contents[0].Key) != key {
		t.Errorf("ListObjectsV2 under level 20 = %d keys, want %s alone", len(listed.Contents), key)
	}
	above, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{
		Bucket: aws.String(name), Prefix: aws.String(path(19) + "/"), Delimiter: aws.String("/"),
	})
	if err != nil {
		t.Fatalf("ListObjectsV2 under level 19 with a delimiter: %v", err)
	}
	if len(above.Contents) != 0 || len(above.CommonPrefixes) != 1 || aws.ToString(above.CommonPrefixes[0].Prefix) != path(20)+"/" {
		t.Errorf("ListObjectsV2 under level 19 with a delimiter = %d keys and %d prefixes, want the prefix %s/ alone",
			len(above.Contents), len(above.CommonPrefixes), path(20))
	}
}
