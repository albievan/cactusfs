//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/test/clustertest"
)

// errWrongAnswer marks an answer that is wrong rather than missing: a
// request that must be refused was let in or told something else than 403
// AccessDenied, or one that is allowed was answered with other content. The
// test fails on it at once; it is never waited out, not even during an
// election. An allowed request that fails is waited out: refusing too much
// lets nobody in, and is caught when the wait runs out.
var errWrongAnswer = errors.New("wrong answer")

// sdkStatus is the status of the answer to a call of the SDK: 200 when it
// succeeded, 0 when no answer came.
func sdkStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	return statusOf(err)
}

// xmlCode is the code of an S3 error document, or "" for any other body.
func xmlCode(body []byte) string {
	var problem struct {
		Code string `xml:"Code"`
	}
	if xml.Unmarshal(body, &problem) != nil {
		return ""
	}
	return problem.Code
}

// mustRefuse judges the answer to a request that must be refused: nil for
// 403 AccessDenied; a plain error when the server gave no answer or one of
// 5xx, which an election may cause; errWrongAnswer for anything else - a 2xx
// lets the caller in, and another 4xx (404, say) is not the refusal either.
func mustRefuse(what string, status int, code string, err error) error {
	switch {
	case status == http.StatusForbidden && code == "AccessDenied":
		return nil
	case status == 0 || status >= http.StatusInternalServerError:
		return errors.Join(fmt.Errorf("%s: not answered yet (status %d)", what, status), err)
	default:
		return errors.Join(fmt.Errorf("%w: %s = %d %q, want 403 AccessDenied", errWrongAnswer, what, status, code), err)
	}
}

// subBucketAnswers is what a plain user and an anonymous client are told
// through one node about the keys of the test's buckets; nil when every
// answer is the one expected. Every request is made, whatever came before,
// so that a wrong answer is seen even in a round where another request was
// not answered; the error wraps errWrongAnswer when any answer was wrong.
func subBucketAnswers(ctx context.Context, c *clustertest.Cluster, id string, user *s3.Client, content map[string][]byte) error {
	var errs []error
	// The user's own policies grant nothing of the bucket; the sub-bucket's
	// lets them read its keys and list it.
	switch got, err := gridGet(ctx, user, "parent", "sub/k"); {
	case err != nil:
		errs = append(errs, fmt.Errorf("GET parent/sub/k as plain through %s: %w", id, err))
	case !bytes.Equal(got, content["parent/sub/k"]):
		errs = append(errs, fmt.Errorf("%w: GET parent/sub/k as plain through %s: the content differs", errWrongAnswer, id))
	}
	// Outside the sub-bucket: at the top of the bucket, and under a key
	// that begins with the sub-bucket's name but not its name and a slash.
	for _, key := range []string{"k", "subway/k"} {
		_, err := gridGet(ctx, user, "parent", key)
		errs = append(errs, mustRefuse("GET parent/"+key+" as plain through "+id, sdkStatus(err), apiCode(err), err))
	}
	listed, err := user.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("parent"), Prefix: aws.String("sub/")})
	if err != nil {
		errs = append(errs, fmt.Errorf("ListObjectsV2 of parent with the prefix sub/ as plain through %s: %w", id, err))
	} else {
		keys := make([]string, 0, len(listed.Contents))
		for _, object := range listed.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
		if want := []string{"sub/j", "sub/k"}; !slices.Equal(keys, want) {
			errs = append(errs, fmt.Errorf("%w: ListObjectsV2 of parent with the prefix sub/ as plain through %s = %q, want %q", errWrongAnswer, id, keys, want))
		}
	}
	// Only a prefix that begins with the sub-bucket's name and a slash is in
	// the sub-bucket: without one, or with "sub" alone, the bucket is listed,
	// which nothing grants the user.
	for _, prefix := range []*string{nil, aws.String("sub")} {
		_, err := user.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("parent"), Prefix: prefix})
		what := fmt.Sprintf("ListObjectsV2 of parent with the prefix %q as plain through %s", aws.ToString(prefix), id)
		errs = append(errs, mustRefuse(what, sdkStatus(err), apiCode(err), err))
	}

	// Anonymous: the public bucket is read by anyone; its private
	// sub-bucket by nobody without credentials; and a sub-bucket's Allow
	// never admits an anonymous caller.
	switch status, body, err := anonymousGet(ctx, c, id, "public", "open"); {
	case err != nil || status != http.StatusOK:
		errs = append(errs, errors.Join(fmt.Errorf("anonymous GET public/open through %s = %d", id, status), err))
	case !bytes.Equal(body, content["public/open"]):
		errs = append(errs, fmt.Errorf("%w: anonymous GET public/open through %s: the content differs", errWrongAnswer, id))
	}
	for _, object := range []struct{ bucket, key string }{{"public", "private/secret"}, {"parent", "sub/k"}} {
		status, body, err := anonymousGet(ctx, c, id, object.bucket, object.key)
		errs = append(errs, mustRefuse("anonymous GET "+object.bucket+"/"+object.key+" through "+id, status, xmlCode(body), err))
	}
	return errors.Join(errs...)
}

// anonymousGet reads an object path-style with no credentials at all.
func anonymousGet(ctx context.Context, c *clustertest.Cluster, id, bucketName, key string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+id+":9000/"+bucketName+"/"+key, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.HTTP(id).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("anonymous GET %s/%s through %s: %w", bucketName, key, id, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("anonymous GET %s/%s through %s: %w", bucketName, key, id, err)
	}
	return resp.StatusCode, body, nil
}

// TestSubBucketsAcrossTheCluster: sub-buckets in the product as it is
// deployed (ADR-0017, PLAN C.7). Through the management API root makes a
// bucket and a sub-bucket whose policy lets a plain user - an API key and no
// policy of their own that grants the bucket - read and list the
// sub-bucket's keys, and a public bucket with a private sub-bucket. With
// aws-sdk-go-v2 the user reads and lists the sub-bucket and nothing else of
// the bucket, and an anonymous client reads the public bucket but not its
// private sub-bucket. The answers are the same through another node once the
// leader of the metadata group has been stopped and another elected.
func TestSubBucketsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)

	mustAdmin := func(id string, want int, method, path string, body any) {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, id, root, method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("%s %s through %s = %d %s, want %d", method, path, id, status, answer, want)
		}
	}
	mustAdmin("node1", http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": "parent"})
	mustAdmin("node1", http.StatusOK, http.MethodPut, "/buckets/parent/subbuckets/sub", map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{
				"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/plain"},
				"Action": "s3:GetObject", "Resource": "arn:aws:s3:::parent/sub/*",
			},
			map[string]any{
				"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/plain"},
				"Action": "s3:ListBucket", "Resource": "arn:aws:s3:::parent",
			},
		},
	}})
	mustAdmin("node1", http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": "public"})
	mustAdmin("node1", http.StatusOK, http.MethodPut, "/buckets/public/policy", map[string]any{"document": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::public/*",
		}},
	}})
	mustAdmin("node1", http.StatusOK, http.MethodPut, "/buckets/public/subbuckets/private", map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Deny", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::public/private/*",
		}},
	}})

	// A user with no role, no group and no policy: what they may do comes
	// from the sub-bucket's policy alone.
	accessKeyID, secretKey, err := gridUser(ctx, c, "node1", root, "plain", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}

	content := map[string][]byte{}
	for _, object := range []struct{ bucket, key string }{
		{"parent", "sub/k"},
		{"parent", "sub/j"},
		{"parent", "k"},
		{"parent", "subway/k"},
		{"public", "open"},
		{"public", "private/secret"},
	} {
		data := randomBytes(t, 4096)
		if err := c.Put(ctx, "node1", object.bucket, object.key, data); err != nil {
			t.Fatalf("Put %s/%s through node1: %v", object.bucket, object.key, err)
		}
		content[object.bucket+"/"+object.key] = data
	}

	// Through a node other than the one that took the changes.
	if err := subBucketAnswers(ctx, c, "node2", gridS3(c, "node2", accessKeyID, secretKey), content); err != nil {
		t.Fatal(err)
	}

	// The leader is stopped, as an orchestrator stops it; another is
	// elected, and a node that is neither answers as before.
	leader, err := askLeader(ctx, c, "node2")
	if err != nil {
		t.Fatal(err)
	}
	other := "node3"
	if leader == other {
		other = "node4"
	}
	c.Stop(leader)
	c.Eventually("a leader other than "+leader, 2*time.Minute, func() bool {
		now, err := askLeader(ctx, c, other)
		return err == nil && now != leader
	})
	user := gridS3(c, other, accessKeyID, secretKey)
	// Each missing answer is told once, so that a wait that times out says
	// what was missing.
	// An answer that is wrong - above all one that lets in what must be
	// refused - fails the test at once: only no answer is waited out.
	told := ""
	c.Eventually("the sub-bucket's answers through "+other+" without "+leader, 2*time.Minute, func() bool {
		err := subBucketAnswers(ctx, c, other, user, content)
		if errors.Is(err, errWrongAnswer) {
			t.Fatalf("through %s without %s: %v", other, leader, err)
		}
		if err != nil && err.Error() != told {
			told = err.Error()
			t.Logf("not yet: %v", err)
		}
		return err == nil
	})
}

// TestASubBucketMadeByWhoMayOnlyMakeOne (PLAN Goal U): a user whose one policy
// is s3:PutSubBucket on a bucket makes a sub-bucket of it with an API key,
// through a node other than the one that took the policy; asked to create
// only, a second creation of that name is refused 412 and the first left as
// it was; deleting it is refused - the user holds nothing else.
func TestASubBucketMadeByWhoMayOnlyMakeOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	mustAdmin := func(want int, method, path string, body any) {
		t.Helper()
		status, _, answer, err := gridCall(ctx, c, "node1", root, method, path, body)
		if err != nil || status != want {
			t.Fatalf("%s %s = %d %s (%v), want %d", method, path, status, answer, err, want)
		}
	}
	mustAdmin(http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": "studio"})
	mustAdmin(http.StatusCreated, http.MethodPost, "/policies", map[string]any{"name": "make-sub-buckets", "document": map[string]any{
		"Version":   "2012-10-17",
		"Statement": []any{map[string]any{"Effect": "Allow", "Action": "s3:PutSubBucket", "Resource": "arn:aws:s3:::studio"}},
	}})
	mustAdmin(http.StatusCreated, http.MethodPost, "/roles", map[string]any{"name": "sub-bucket-maker", "policies": []string{"make-sub-buckets"}})
	keyID, secret, err := gridUser(ctx, c, "node1", root, "maker", map[string]any{"roles": []string{"sub-bucket-maker"}})
	if err != nil {
		t.Fatal(err)
	}
	maker := gridBearer(keyID, secret)
	only := map[string]string{"Authorization": maker["Authorization"], "If-None-Match": "*"}

	c.Eventually("the maker makes a sub-bucket through node2", 2*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node2", only, http.MethodPut, "/buckets/studio/subbuckets/drafts", map[string]any{})
		if err == nil && status != http.StatusOK && status != http.StatusForbidden && status != http.StatusUnauthorized && status < 500 {
			t.Fatalf("PUT studio/drafts by the maker = %d %s", status, body)
		}
		return err == nil && status == http.StatusOK
	})
	status, _, body, err := gridCall(ctx, c, "node2", only, http.MethodPut, "/buckets/studio/subbuckets/drafts", map[string]any{})
	if err != nil || status != http.StatusPreconditionFailed || !bytes.Contains(body, []byte("SubBucketExists")) {
		t.Errorf("a second create-only PUT = %d %s (%v), want 412 SubBucketExists", status, body, err)
	}
	status, _, body, err = gridCall(ctx, c, "node3", maker, http.MethodDelete, "/buckets/studio/subbuckets/drafts", nil)
	if err != nil || status != http.StatusForbidden {
		t.Errorf("DELETE by who may only make sub-buckets = %d %s (%v), want 403", status, body, err)
	}
	status, _, body, err = gridCall(ctx, c, "node3", root, http.MethodGet, "/buckets/studio/subbuckets/drafts", nil)
	if err != nil || status != http.StatusOK {
		t.Errorf("the sub-bucket made = %d %s (%v)", status, body, err)
	}
}

// TestManySubBucketsAcrossTheCluster (PLAN AJ.12, ADR-0043): a bucket of
// 5 000 sub-buckets, made through the management API of every node at once.
// The paged listing reaches them all, in name order, through any node and
// whatever the size of its pages. A Deny on one of them refuses an S3 PUT
// under it through every node while a neighbour takes one, and making a
// sub-bucket that is there again changes nothing.
func TestManySubBucketsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPost, "/buckets", map[string]any{"name": "many"})
	if err != nil || status != http.StatusCreated {
		t.Fatalf("create many = %d %s (%v)", status, body, err)
	}

	const count = 5000
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("s%05d", i)
	}
	var made atomic.Int64
	begun := time.Now()
	err = clustertest.Each(names, 32, func(name string) error {
		id := clustertest.Nodes[int(made.Add(1))%len(clustertest.Nodes)]
		for attempt := 0; ; attempt++ {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/buckets/many/subbuckets/"+name, map[string]any{})
			switch {
			case err == nil && status == http.StatusOK:
				return nil
			case attempt < 5 && (err != nil || status >= http.StatusInternalServerError):
				time.Sleep(time.Second)
			case err != nil:
				return fmt.Errorf("PUT many/%s through %s: %w", name, id, err)
			default:
				return fmt.Errorf("PUT many/%s through %s = %d %s", name, id, status, body)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d sub-buckets made in %s", count, time.Since(begun).Round(time.Second))

	for _, through := range []struct {
		id    string
		limit int
	}{{"node1", 1000}, {"node2", 777}, {"node4", 1}} {
		if through.limit == 1 {
			// A page of one is 5 000 pages: the last hundred are asked.
			got, pages, err := subBucketNames(ctx, c, through.id, root, "many", "s049", through.limit)
			if err != nil || !slices.Equal(got, names[4900:]) || pages != 100 {
				t.Errorf("the sub-buckets of many beginning s049, a page of one, through %s: %d in %d pages (%v), want 100", through.id, len(got), pages, err)
			}
			continue
		}
		got, pages, err := subBucketNames(ctx, c, through.id, root, "many", "", through.limit)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, names) {
			t.Errorf("the sub-buckets of many through %s, %d a page: %d in %d pages, want all %d in name order", through.id, through.limit, len(got), pages, count)
		}
		if want := (count + through.limit - 1) / through.limit; pages != want {
			t.Errorf("the sub-buckets of many through %s, %d a page, came in %d pages, want %d", through.id, through.limit, pages, want)
		}
	}

	// A Deny on one sub-bucket of 5 000 binds a user whose role lets them
	// write the bucket.
	denied := map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::many/s02500/*",
		}},
	}}
	status, _, body, err = gridCall(ctx, c, "node3", root, http.MethodPut, "/buckets/many/subbuckets/s02500", denied)
	if err != nil || status != http.StatusOK {
		t.Fatalf("the Deny on many/s02500 = %d %s (%v)", status, body, err)
	}
	keyID, secret, err := gridUser(ctx, c, "node1", root, "writer", map[string]any{"roles": []string{"read-write"}})
	if err != nil {
		t.Fatal(err)
	}
	writes := func(when string) {
		t.Helper()
		for _, id := range clustertest.Nodes {
			writer := gridS3(c, id, keyID, secret)
			_, err := writer.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("many"), Key: aws.String("s02500/k"), Body: bytes.NewReader([]byte("x"))})
			if err := mustRefuse(when+": PUT many/s02500/k as writer through "+id, sdkStatus(err), apiCode(err), err); err != nil {
				t.Error(err)
			}
			if _, err := writer.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("many"), Key: aws.String("s02501/k"), Body: bytes.NewReader([]byte("x"))}); err != nil {
				t.Errorf("%s: PUT many/s02501/k as writer through %s: %v", when, id, err)
			}
		}
	}
	writes("with the Deny")

	// Making again what is there: the same answer, the same sub-bucket, and
	// no other.
	read := func(name string) []byte {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, "node2", root, http.MethodGet, "/buckets/many/subbuckets/"+name, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("GET many/%s = %d %s (%v)", name, status, body, err)
		}
		return body
	}
	first, policed := read("s00001"), read("s02500")
	for _, id := range clustertest.Nodes {
		for name, body := range map[string]any{"s00001": map[string]any{}, "s02500": denied} {
			status, _, answer, err := gridCall(ctx, c, id, root, http.MethodPut, "/buckets/many/subbuckets/"+name, body)
			if err != nil || status != http.StatusOK {
				t.Errorf("PUT many/%s again through %s = %d %s (%v)", name, id, status, answer, err)
			}
		}
	}
	if again := read("s00001"); !bytes.Equal(again, first) {
		t.Errorf("many/s00001 made again = %s, was %s", again, first)
	}
	if again := read("s02500"); !bytes.Equal(again, policed) {
		t.Errorf("many/s02500 made again with its policy = %s, was %s", again, policed)
	}
	if got, _, err := subBucketNames(ctx, c, "node3", root, "many", "", 1000); err != nil || !slices.Equal(got, names) {
		t.Errorf("the sub-buckets of many after they were made again: %d (%v), want the %d", len(got), err, count)
	}
	writes("after the sub-buckets were made again")
}
