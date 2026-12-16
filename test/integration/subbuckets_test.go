//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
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

// nestedPath is the management API's path of a sub-bucket: a nested one's
// segments joined by an encoded slash, as `{name}` takes them (ADR-0039).
func nestedPath(bucketName, path string) string {
	return "/buckets/" + bucketName + "/subbuckets/" + strings.ReplaceAll(path, "/", "%2F")
}

// subBucketDepth asks a node how deep the deployment lets sub-buckets nest.
func subBucketDepth(ctx context.Context, c *clustertest.Cluster, id string, headers map[string]string) (int, error) {
	status, _, body, err := gridCall(ctx, c, id, headers, http.MethodGet, "/settings/sub-buckets", nil)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("the settings of sub-buckets through %s = %d %s", id, status, body)
	}
	var settings struct {
		MaxDepth int `json:"max_depth"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return 0, fmt.Errorf("the settings of sub-buckets through %s: %w: %s", id, err, body)
	}
	return settings.MaxDepth, nil
}

// adminAnswer judges an answer of the management API: nil when it is the
// status and problem code wanted (code "" for any); a plain error for no
// answer or one of 5xx, which an election may cause; errWrongAnswer for
// anything else.
func adminAnswer(what string, status int, body []byte, err error, want int, code string) error {
	switch {
	case err == nil && status == want && (code == "" || problemCode(body) == code):
		return nil
	case err != nil || status == 0 || status >= http.StatusInternalServerError:
		return errors.Join(fmt.Errorf("%s: not answered yet (status %d)", what, status), err)
	default:
		return fmt.Errorf("%w: %s = %d %s, want %d %s", errWrongAnswer, what, status, body, want, code)
	}
}

// nestedTree is what every node is to say of the sub-buckets of the bucket
// tree in TestNestedSubBucketsAcrossTheCluster: the deployment's depth and
// the children of each sub-bucket that has any.
type nestedTree struct {
	depth    int
	children map[string][]string
}

// nestedAnswers asks one node what the sub-buckets of tree are and what it
// refuses; nil when every answer is the one expected. Every request is
// made, so that a wrong answer is seen even in a round where another was not
// answered; the error wraps errWrongAnswer when any answer was wrong.
func nestedAnswers(ctx context.Context, c *clustertest.Cluster, id string, root map[string]string, want nestedTree) error {
	var errs []error
	switch depth, err := subBucketDepth(ctx, c, id, root); {
	case err != nil:
		errs = append(errs, err)
	case depth != want.depth:
		errs = append(errs, fmt.Errorf("%w: the depth through %s = %d, want %d", errWrongAnswer, id, depth, want.depth))
	}
	for parent, children := range want.children {
		switch got, _, err := subBucketChildren(ctx, c, id, root, "tree", parent, "", 1000); {
		case err != nil:
			errs = append(errs, err)
		case !slices.Equal(got, children):
			errs = append(errs, fmt.Errorf("%w: the sub-buckets inside tree/%s through %s = %q, want %q", errWrongAnswer, parent, id, got, children))
		}
	}
	// The deepest that is there is read whole, with its path.
	status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, nestedPath("tree", "a/b/c"), nil)
	if err = adminAnswer("GET tree/a/b/c through "+id, status, body, err, http.StatusOK, ""); err != nil {
		errs = append(errs, err)
	} else {
		var made struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if err := json.Unmarshal(body, &made); err != nil || made.Name != "c" || made.Path != "a/b/c" {
			errs = append(errs, fmt.Errorf("%w: GET tree/a/b/c through %s = %s", errWrongAnswer, id, body))
		}
	}
	// One level more than the deployment allows is refused by every node
	// alike (the test's depths are 2 and 3); and nothing is made inside a
	// sub-bucket that is not there.
	deeper := strings.Join([]string{"a", "b", "c"}[:want.depth], "/") + "/x"
	status, _, body, err = gridCall(ctx, c, id, root, http.MethodPut, nestedPath("tree", deeper), map[string]any{})
	errs = append(errs, adminAnswer("PUT tree/"+deeper+" through "+id, status, body, err, http.StatusBadRequest, "SubBucketTooDeep"))
	status, _, body, err = gridCall(ctx, c, id, root, http.MethodPut, nestedPath("tree", "nowhere/x"), map[string]any{})
	errs = append(errs, adminAnswer("PUT tree/nowhere/x through "+id, status, body, err, http.StatusNotFound, "NoSuchParentSubBucket"))
	// A sub-bucket with a sub-bucket inside it is not deleted.
	for _, path := range []string{"a", "a/b"} {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodDelete, nestedPath("tree", path), nil)
		errs = append(errs, adminAnswer("DELETE tree/"+path+" through "+id, status, body, err, http.StatusConflict, "SubBucketNotEmpty"))
	}
	return errors.Join(errs...)
}

// chainAnswers asks one node, as the writer - who has no role, so that
// only the policies of the sub-buckets grant them anything - to write under
// the chain of tree/a: allowed under a/x by a's Allow and under a/b by
// a/b's own Allow (a's covers only a/x); refused under a/b/c, where a/b's
// Deny, on the second level of the chain, wins over a/b's Allow; and refused
// beside the sub-buckets, under side/, where nothing grants it. Every
// request is made, whatever came before; the error wraps errWrongAnswer when
// any answer was wrong.
func chainAnswers(ctx context.Context, writer *s3.Client, id string) error {
	put := func(key string) error {
		_, err := writer.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("tree"), Key: aws.String(key), Body: bytes.NewReader([]byte("x"))})
		return err
	}
	allowed := func(key string) error {
		err := put(key)
		if status := sdkStatus(err); err != nil && status != 0 && status < http.StatusInternalServerError {
			return fmt.Errorf("%w: PUT tree/%s as writer through %s = %d: %w", errWrongAnswer, key, id, status, err)
		}
		return err
	}
	refused := func(key string) error {
		err := put(key)
		if err == nil {
			return fmt.Errorf("%w: PUT tree/%s as writer through %s was allowed, want 403 AccessDenied", errWrongAnswer, key, id)
		}
		return mustRefuse("PUT tree/"+key+" as writer through "+id, sdkStatus(err), apiCode(err), err)
	}
	return errors.Join(allowed("a/x/k"), allowed("a/b/k"), refused("a/b/c/k"), refused("side/k"))
}

// TestNestedSubBucketsAcrossTheCluster (PLAN AC.8, ADR-0039): nested
// sub-buckets in the product as it is deployed, 4 nodes. The depth set
// through one node is read back by every node; a nested sub-bucket made
// through one is listed by its parent through every other; every node
// refuses the same create that is too deep, one inside a sub-bucket that is
// not there, and the deletion of a sub-bucket with one inside it. A Deny on
// a/b, the second level of the chain, binds a user without a role under
// a/b/c however a/b's own policy and a's allow them; a's Allow lets them
// write under a/x, and only a/b's lets them write under a/b. The
// leader is stopped; through the nodes left a sub-bucket is made, the depth
// lowered - those deeper stay, none deeper is made - and an empty one
// deleted, and every node, the old leader back among them, agrees.
func TestNestedSubBucketsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	root := gridBearer(c.AccessKey, c.SecretKey)
	// must sends a change through a node and waits out an answer that does
	// not come or is of 5xx; any other answer than the one wanted fails the
	// test at once. A change answered 5xx may have been made: a change made
	// again is answered as the first was, and a deletion found done is done.
	must := func(id string, want int, method, path string, body any) {
		t.Helper()
		tried := false
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered %d", method, path, id, want), 2*time.Minute, func() bool {
			status, _, answer, err := gridCall(ctx, c, id, root, method, path, body)
			if tried && method == http.MethodDelete && status == http.StatusNotFound {
				return true
			}
			err = adminAnswer(method+" "+path+" through "+id, status, answer, err, want, "")
			if errors.Is(err, errWrongAnswer) {
				t.Fatal(err)
			}
			tried = true
			return err == nil
		})
	}
	// agree waits until every node of ids gives the answers of want, and
	// fails at once on a wrong one.
	agree := func(when string, ids []string, want nestedTree) {
		t.Helper()
		for _, id := range ids {
			told := ""
			c.Eventually(when+": the sub-buckets of tree through "+id, 2*time.Minute, func() bool {
				err := nestedAnswers(ctx, c, id, root, want)
				if errors.Is(err, errWrongAnswer) {
					t.Fatalf("%s: %v", when, err)
				}
				if err != nil && err.Error() != told {
					told = err.Error()
					t.Logf("%s, not yet: %v", when, err)
				}
				return err == nil
			})
		}
	}
	chain := func(when string, ids []string, writer func(id string) *s3.Client) {
		t.Helper()
		for _, id := range ids {
			c.Eventually(when+": the chain of tree/a through "+id, 2*time.Minute, func() bool {
				err := chainAnswers(ctx, writer(id), id)
				if errors.Is(err, errWrongAnswer) {
					t.Fatalf("%s: %v", when, err)
				}
				return err == nil
			})
		}
	}

	must("node1", http.StatusCreated, http.MethodPost, "/buckets", map[string]any{"name": "tree"})
	if depth, err := subBucketDepth(ctx, c, "node2", root); err != nil || depth != 15 {
		t.Fatalf("the depth before it is set = %d (%v), want 15", depth, err)
	}
	must("node1", http.StatusOK, http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 3})
	// Each level made through another node: the parent it is made in is the
	// one the node before made.
	for i, path := range []string{"a", "a/b", "a/b/c"} {
		must(clustertest.Nodes[i], http.StatusOK, http.MethodPut, nestedPath("tree", path), map[string]any{})
	}
	want := nestedTree{depth: 3, children: map[string][]string{"": {"a"}, "a": {"b"}, "a/b": {"c"}, "a/b/c": nil}}
	agree("at depth 3", clustertest.Nodes, want)

	// The chain, for a writer with no role: a allows them under a/x; a/b
	// allows them under a/b and denies anyone under a/b/c.
	must("node2", http.StatusOK, http.MethodPut, nestedPath("tree", "a"), map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/writer"},
			"Action": "s3:PutObject", "Resource": "arn:aws:s3:::tree/a/x/*",
		}},
	}})
	must("node3", http.StatusOK, http.MethodPut, nestedPath("tree", "a/b"), map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{
				"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/writer"},
				"Action": "s3:PutObject", "Resource": "arn:aws:s3:::tree/a/b/*",
			},
			map[string]any{
				"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::tree/a/b/c/*",
			},
		},
	}})
	keyID, secret, err := gridUser(ctx, c, "node1", root, "writer", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	writer := func(id string) *s3.Client { return gridS3(c, id, keyID, secret) }
	chain("with the Deny on a/b", clustertest.Nodes, writer)
	// The policies set kept the sub-buckets inside them.
	agree("with the policies", clustertest.Nodes, want)

	// The leader is stopped, as an orchestrator stops it, and another elected.
	leader, err := askLeader(ctx, c, "node2")
	if err != nil {
		t.Fatal(err)
	}
	var others []string
	for _, id := range clustertest.Nodes {
		if id != leader {
			others = append(others, id)
		}
	}
	c.Stop(leader)
	c.Eventually("a leader other than "+leader, 2*time.Minute, func() bool {
		now, err := askLeader(ctx, c, others[0])
		return err == nil && now != leader
	})
	t.Logf("%s stopped; through %q", leader, others)
	must(others[0], http.StatusOK, http.MethodPut, nestedPath("tree", "a/e"), map[string]any{})
	want.children["a"] = []string{"b", "e"}
	agree("a sub-bucket made without "+leader, others, want)
	chain("without "+leader, others, writer)

	// Lowered to 2: a/b/c stays and is read; nothing of 3 levels is made.
	must(others[1], http.StatusOK, http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 2})
	want.depth = 2
	agree("at depth 2", others, want)
	for _, id := range others {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, nestedPath("tree", "a/e/f"), map[string]any{})
		if err := adminAnswer("PUT tree/a/e/f at depth 2 through "+id, status, body, err, http.StatusBadRequest, "SubBucketTooDeep"); err != nil {
			t.Error(err)
		}
	}
	// An empty one is deleted; one with a sub-bucket inside is not (above).
	must(others[2], http.StatusNoContent, http.MethodDelete, nestedPath("tree", "a/e"), nil)
	want.children["a"] = []string{"b"}
	agree("a/e deleted", others, want)

	// The old leader back: it agrees with the others in everything.
	c.Restart(leader)
	c.WaitReady(leader)
	agree(leader+" back", clustertest.Nodes, want)
	chain(leader+" back", clustertest.Nodes, writer)
}
