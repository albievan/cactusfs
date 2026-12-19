//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/albievan/cactusfs/test/clustertest"
)

// Sub-buckets without a depth limit across the cluster (PLAN AP.9,
// ADR-0047).

// deepBucket is the bucket the chains of the test are made in.
const deepBucket = "deep"

// deepChain is the path of the sub-bucket at the level given of the test's
// chain: l01/l02/.../lNN.
func deepChain(level int) string {
	segments := make([]string, level)
	for i := range segments {
		segments[i] = fmt.Sprintf("l%02d", i+1)
	}
	return strings.Join(segments, "/")
}

// deepWide is the path of the sub-bucket at the level given of the test's
// wide chain, each segment of 59 bytes; the last of length bytes instead.
// Sixteen levels of 59 bytes are 959 bytes of path, the most a path may be.
func deepWide(level, length int) string {
	segments := make([]string, level)
	for i := range segments {
		size := 59
		if i == level-1 {
			size = length
		}
		segments[i] = fmt.Sprintf("w%02d", i+1) + strings.Repeat("x", size-3)
	}
	return strings.Join(segments, "/")
}

// deepSettings asks a node for the deployment's settings of sub-buckets.
func deepSettings(ctx context.Context, c *clustertest.Cluster, id string, root map[string]string) (maxDepth int, unlimited bool, err error) {
	status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/settings/sub-buckets", nil)
	if err != nil {
		return 0, false, err
	}
	if status != http.StatusOK {
		return 0, false, fmt.Errorf("the settings of sub-buckets through %s = %d %s", id, status, body)
	}
	var settings struct {
		MaxDepth  int  `json:"max_depth"`
		Unlimited bool `json:"unlimited"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return 0, false, fmt.Errorf("the settings of sub-buckets through %s: %w: %s", id, err, body)
	}
	return settings.MaxDepth, settings.Unlimited, nil
}

// deepAllowed asks one node, as the diver - who has no role, so that only
// the policy of the sub-bucket at level 40 grants them anything - to write,
// read back and list a key at level 40; nil when every answer is the one
// expected. A key of the level above is refused: nothing grants it.
func deepAllowed(ctx context.Context, diver *s3.Client, id, key string, data []byte) error {
	var errs []error
	_, err := diver.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(deepBucket), Key: aws.String(key), Body: bytes.NewReader(data)})
	if status := sdkStatus(err); err != nil && status != 0 && status < http.StatusInternalServerError {
		return fmt.Errorf("%w: PUT %s/%s as diver through %s = %d: %w", errWrongAnswer, deepBucket, key, id, status, err)
	} else if err != nil {
		return err
	}
	switch got, err := gridGet(ctx, diver, deepBucket, key); {
	case err != nil:
		errs = append(errs, fmt.Errorf("GET %s/%s as diver through %s: %w", deepBucket, key, id, err))
	case !bytes.Equal(got, data):
		errs = append(errs, fmt.Errorf("%w: GET %s/%s as diver through %s: the content differs", errWrongAnswer, deepBucket, key, id))
	}
	prefix := deepChain(40) + "/"
	listed, err := diver.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(deepBucket), Prefix: aws.String(prefix)})
	if err != nil {
		errs = append(errs, fmt.Errorf("ListObjectsV2 of %s under level 40 as diver through %s: %w", deepBucket, id, err))
	} else {
		keys := []string{}
		for _, object := range listed.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
		if !slices.Contains(keys, key) {
			errs = append(errs, fmt.Errorf("%w: ListObjectsV2 of %s under level 40 as diver through %s = %q, without %s", errWrongAnswer, deepBucket, id, keys, key))
		}
	}
	above := deepChain(39) + "/k"
	_, err = diver.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(deepBucket), Key: aws.String(above), Body: bytes.NewReader(data)})
	if err == nil {
		errs = append(errs, fmt.Errorf("%w: PUT %s/%s as diver through %s was allowed, want 403 AccessDenied", errWrongAnswer, deepBucket, above, id))
	} else {
		errs = append(errs, mustRefuse("PUT "+deepBucket+"/"+above+" as diver through "+id, sdkStatus(err), apiCode(err), err))
	}
	return errors.Join(errs...)
}

// deepDenied asks one node, as the diver, to write and read a key at level
// 40 while the sub-bucket at level 20 denies both to everyone: each is
// refused 403 AccessDenied, whatever level 40 allows.
func deepDenied(ctx context.Context, diver *s3.Client, id, key string, data []byte) error {
	_, err := diver.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(deepBucket), Key: aws.String(key + "-denied"), Body: bytes.NewReader(data)})
	put := mustRefuse("PUT "+deepBucket+"/"+key+"-denied as diver through "+id, sdkStatus(err), apiCode(err), err)
	if err == nil {
		put = fmt.Errorf("%w: PUT %s/%s-denied as diver through %s was allowed under the Deny at level 20", errWrongAnswer, deepBucket, key, id)
	}
	_, err = gridGet(ctx, diver, deepBucket, key)
	get := mustRefuse("GET "+deepBucket+"/"+key+" as diver through "+id, sdkStatus(err), apiCode(err), err)
	if err == nil {
		get = fmt.Errorf("%w: GET %s/%s as diver through %s was allowed under the Deny at level 20", errWrongAnswer, deepBucket, key, id)
	}
	return errors.Join(put, get)
}

// TestDeepSubBucketsAcrossTheCluster (PLAN AP.9, ADR-0047): sub-buckets
// without a depth limit in the product as it is deployed, on four nodes.
// The depth is set to 0 - no limit - and every node says so. A chain of 40
// levels is made, each level through another node; at level 20 the leader
// is killed, and the chain is made on through the others. Every node reads
// the sub-bucket at level 40. Through every node, a user with no role writes,
// reads and lists a key at level 40 that the policy of level 40 allows; a
// Deny of level 20 then refuses both through every node. A path of 959 bytes
// is made, one of 960 bytes refused. The depth set to 5: a level 41 is
// refused through every node, the chain of 40 stays, the policy of level 20
// is removed by putting it again, and the key at level 40 is served.
//
// Not parallel: the container tests of milestone 8 are not.
func TestDeepSubBucketsAcrossTheCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	c := clustertest.Start(t, clustertest.Options{})
	nodes := clustertest.Nodes
	root := gridBearer(c.AccessKey, c.SecretKey)
	// must sends a change through a node and waits out an answer that does
	// not come or is of 5xx; any other answer than the one wanted fails the
	// test at once. A change answered 5xx may have been made: a put made
	// again is answered as the first was.
	must := func(id string, want int, code, method, path string, body any) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s %s through %s to be answered %d", method, path, id, want), 2*time.Minute, func() bool {
			status, _, answer, err := gridCall(ctx, c, id, root, method, path, body)
			err = adminAnswer(method+" "+path+" through "+id, status, answer, err, want, code)
			if errors.Is(err, errWrongAnswer) {
				t.Fatal(err)
			}
			return err == nil
		})
	}
	settled := func(when string, ids []string, depth int, unlimited bool) {
		t.Helper()
		for _, id := range ids {
			c.Eventually(fmt.Sprintf("%s: the settings through %s", when, id), 2*time.Minute, func() bool {
				got, none, err := deepSettings(ctx, c, id, root)
				if err == nil && (got != depth || none != unlimited) {
					t.Fatalf("%s: the settings through %s = max_depth %d, unlimited %t; want %d, %t", when, id, got, none, depth, unlimited)
				}
				return err == nil
			})
		}
	}
	// within waits, through every node of ids, until check holds, and
	// fails at once on a wrong answer.
	within := func(when string, ids []string, check func(id string) error) {
		t.Helper()
		for _, id := range ids {
			told := ""
			c.Eventually(when+" through "+id, 2*time.Minute, func() bool {
				err := check(id)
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

	must("node1", http.StatusCreated, "", http.MethodPost, "/buckets", map[string]any{"name": deepBucket})
	settled("before it is set", nodes, 15, false)
	// No limit is taken once the cluster writes at metadata level 14 (503
	// until every node has registered).
	must("node1", http.StatusOK, "", http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 0})
	settled("no limit", nodes, 15, true)

	// The chain of 40, each level through another node; the leader killed
	// before level 20, and the rest made through the others.
	through := nodes
	killed := ""
	for level := 1; level <= 40; level++ {
		if level == 20 {
			leader, err := askLeader(ctx, c, "node1")
			if err != nil {
				t.Fatal(err)
			}
			killed = leader
			t.Logf("killing the leader %s before level 20 of the chain", leader)
			c.Kill(leader)
			through = slices.DeleteFunc(slices.Clone(nodes), func(id string) bool { return id == leader })
		}
		must(through[level%len(through)], http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepChain(level)), map[string]any{})
	}
	c.Restart(killed)
	c.WaitReady(nodes...)
	readsLevel40 := func(id string) error {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, nestedPath(deepBucket, deepChain(40)), nil)
		if err = adminAnswer("GET the sub-bucket at level 40 through "+id, status, body, err, http.StatusOK, ""); err != nil {
			return err
		}
		var made struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if err := json.Unmarshal(body, &made); err != nil || made.Name != "l40" || made.Path != deepChain(40) {
			return fmt.Errorf("%w: GET the sub-bucket at level 40 through %s = %s", errWrongAnswer, id, body)
		}
		return nil
	}
	within("the sub-bucket at level 40", nodes, readsLevel40)
	t.Logf("a chain of 40 levels made, %s killed at level 20; every node reads level 40", killed)

	// Level 40 lets the diver, who has no role, write, read and list there.
	must("node2", http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepChain(40)), map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{
				"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/diver"},
				"Action": []string{"s3:PutObject", "s3:GetObject"}, "Resource": "arn:aws:s3:::" + deepBucket + "/" + deepChain(40) + "/*",
			},
			map[string]any{
				"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam:::user/diver"},
				"Action": "s3:ListBucket", "Resource": "arn:aws:s3:::" + deepBucket,
			},
		},
	}})
	keyID, secret, err := gridUser(ctx, c, "node3", root, "diver", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	data := randomBytes(t, 4096)
	keyOf := func(id string) string { return deepChain(40) + "/object-" + id }
	within("the diver at level 40", nodes, func(id string) error {
		return deepAllowed(ctx, gridS3(c, id, keyID, secret), id, keyOf(id), data)
	})

	// A Deny at level 20 binds the chain below it.
	must("node4", http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepChain(20)), map[string]any{"policy": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Deny", "Principal": "*", "Action": []string{"s3:PutObject", "s3:GetObject"},
			"Resource": "arn:aws:s3:::" + deepBucket + "/" + deepChain(20) + "/*",
		}},
	}})
	within("the Deny at level 20", nodes, func(id string) error {
		return deepDenied(ctx, gridS3(c, id, keyID, secret), id, keyOf(id), data)
	})
	t.Logf("the diver allowed at level 40 through every node, and refused under the Deny at level 20")

	// The bound of a path is its bytes: 959 are made, 960 are not.
	for level := 1; level <= 15; level++ {
		must(nodes[level%len(nodes)], http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepWide(level, 59)), map[string]any{})
	}
	if widest := deepWide(16, 59); len(widest) != 959 {
		t.Fatalf("the widest path of the test is %d bytes, want 959", len(widest))
	}
	must("node3", http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepWide(16, 59)), map[string]any{})
	for _, id := range nodes {
		for _, path := range []string{deepWide(16, 60), deepWide(16, 59) + "/x"} {
			status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, nestedPath(deepBucket, path), map[string]any{})
			if err := adminAnswer(fmt.Sprintf("PUT a path of %d bytes through %s", len(path), id), status, body, err, http.StatusBadRequest, "SubBucketTooDeep"); err != nil {
				t.Error(err)
			}
		}
	}

	// The depth lowered to 5: nothing deeper is made, the chain stays, and
	// a sub-bucket of it is put again in its place.
	must("node1", http.StatusOK, "", http.MethodPut, "/settings/sub-buckets", map[string]any{"max_depth": 5})
	settled("at depth 5", nodes, 5, false)
	for _, id := range nodes {
		path := deepChain(40) + "/l41"
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, nestedPath(deepBucket, path), map[string]any{})
		if err := adminAnswer("PUT level 41 at depth 5 through "+id, status, body, err, http.StatusBadRequest, "SubBucketTooDeep"); err != nil {
			t.Error(err)
		}
	}
	within("the sub-bucket at level 40 at depth 5", nodes, readsLevel40)
	must("node2", http.StatusOK, "", http.MethodPut, nestedPath(deepBucket, deepChain(20)), map[string]any{})
	within("the diver at level 40 at depth 5, the Deny removed", nodes, func(id string) error {
		return deepAllowed(ctx, gridS3(c, id, keyID, secret), id, keyOf(id), data)
	})
}
