//go:build integration && rollingupgrade && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/test/clustertest"
)

// schema4Commit is the commit whose release the upgrade to schema 5 starts
// from: the one whose binary wrote the fixture testdata/schema-4, and whose
// MetadataVersion is 4.
const schema4Commit = "84334a7"

// schema5Quota is the quota a bucket is given at level 5.
const schema5Quota int64 = 1 << 30

// schema5Only names the buckets of bbolt that only an entry of schema 5
// makes (ADR-0023, "New in the state").
func schema5Only() []string {
	return []string{"bucketusage", "outbox", "outboxcursor", "resync", "targetrefs", "targets"}
}

// schema5MemberOf reads a state database a stopped node left in its volume.
func schema5MemberOf(t *testing.T, state []byte) schema5State {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.db"), state, 0o600); err != nil {
		t.Fatal(err)
	}
	return schema5StateOf(t, dir)
}

// schema5Written is an object a rolling upgrade wrote, to be read back.
type schema5Written struct {
	bucket, key, sum string
	size             int
}

// TestRollingUpgradeFromSchema4ToSchema5: a cluster of the release of schema
// 4 is upgraded to this release one node at a time (ADR-0023, "Level rule
// and state schema", "Rollback"), with the binaries themselves: the three
// voters start from the image $CACTUSFS_TEST_IMAGE_ROLLING_FROM names - an
// image of commit 84334a7, whose MetadataVersion is 4 and whose binary wrote
// the fixture of schema 4 - and the fourth node from the image under test.
// Nothing stands in for the release before.
//
//	make test-rolling
//
// which is
//
//	git archive 84334a7 | docker build -t cactusfs-test:rolling-from -
//	CACTUSFS_TEST_IMAGE_ROLLING_FROM=cactusfs-test:rolling-from CACTUSFS_TEST_ROLLING_FROM_COMMIT=84334a7 \
//	    go test -tags='integration rollingupgrade' -run 'TestRollingUpgradeFromSchema4ToSchema5' -count=1 -timeout 40m ./test/integration/
//
// It is behind a build tag of its own because that image cannot be made
// from this tree: it needs the history of the repository, which an export of
// the source does not have. Without the image named, or with an image of
// another commit, it fails; it is never skipped.
//
// While any member is of the release before - through the node of this
// release, through a node of that one, and through each node as soon as it
// is upgraded: the deployment says it is at level 4; a bucket is created, an
// object put, read and deleted, a multipart upload completed - all succeed;
// what was written before is read back as the bytes it was; a quota is
// refused as "unavailable" (503) by every node of this release; and the state of every member that is stopped - the node
// of this release, and each node of the release before as it leaves - says
// schema 4 and holds nothing only schema 5 makes: the counter of the nodes of
// this release proposes no walk while the cluster is at level 4.
//
// When the last has registered that it knows schema 5 the deployment says
// level 5, and the counter of the node that leads counts every bucket that
// was there before, by nobody's asking (ADR-0023, "Rollback"): its walk is an
// entry of schema 5, so the state says 5, without a bucket being
// created or anything being written. Every node answers the usage of those
// buckets as exact, of exactly what was written into them, and the state of
// a member holds their records. The first bucket that is created at level 5
// is counted from its creation, through whichever node its changes come; a
// quota is taken, read back through every node, and removed. The state of
// every member says this tree's schema - the put of an object at its level
// is an entry of it (ADR-0043) - and holds the usage records of every bucket - of
// before and of level 5 - exact and the same bytes on every member, also
// after a change of leader, under which a second bucket is counted like the
// first; and everything that was written at level 4 is still the bytes it
// was.
func TestRollingUpgradeFromSchema4ToSchema5(t *testing.T) {
	old := rollingFrom(t, schema4Commit)
	// Not beside the others: one cluster a test file, and every step of
	// this one waits for a node.
	nodes, voters := clustertest.Nodes, clustertest.Nodes[:3]
	images := map[string]string{}
	for _, id := range voters {
		images[id] = old
	}
	c := clustertest.Start(t, clustertest.Options{Images: images})
	for _, id := range voters {
		if c.ImageOf(id) != old {
			t.Fatalf("%s runs %s, want %s", id, c.ImageOf(id), old)
		}
	}
	if c.ImageOf("node4") == old {
		t.Fatalf("the image under test is %s, the image of the release before: nothing would be upgraded", old)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	root := gridBearer(c.AccessKey, c.SecretKey)
	// What a node of this tree registers, and what one of the release
	// before does.
	const mine, before = raftmeta.MetadataVersion, 4
	if mine < 5 {
		t.Fatalf("this tree is of metadata version %d: this test is of the upgrade to schema 5 or later", mine)
	}
	levels := map[string]int{"node4": mine}
	for _, id := range voters {
		levels[id] = before
	}
	registered := func() {
		t.Helper()
		var got map[string]int
		var err error
		deadline := time.Now().Add(2 * time.Minute)
		for {
			if _, got, err = schema4Cluster(ctx, c, "node4", root); err == nil && maps.Equal(got, levels) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the metadata versions the nodes registered = %v (%v), want %v", got, err, levels)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	// level waits until a node of this release says the deployment is at
	// the level given: what the node itself would write at.
	level := func(id string, want int) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s to say the deployment is at level %d", id, want), 2*time.Minute, func() bool {
			view, _, err := settingsRead(t, c, id, root)
			return err == nil && view.Cluster.MetadataLevel == want
		})
	}
	// answering waits until a node answers the list of buckets: it has then
	// applied everything the list was read behind.
	answering := func(id string) {
		t.Helper()
		c.Eventually(id+" to answer", 2*time.Minute, func() bool {
			status, _, _, err := gridCall(ctx, c, id, root, http.MethodGet, "/buckets", nil)
			return err == nil && status == http.StatusOK
		})
	}

	// want is what each bucket holds, as its usage record counts it.
	want := map[string]bucket.UsageTotals{}
	var written []schema5Written
	put := func(id, bucketName, key string, size int) []byte {
		t.Helper()
		content := randomBytes(t, size)
		if err := c.Put(ctx, id, bucketName, key, content); err != nil {
			t.Fatalf("Put %s/%s through %s: %v", bucketName, key, id, err)
		}
		written = append(written, schema5Written{bucket: bucketName, key: key, sum: sumOf(content), size: size})
		return content
	}
	// readBack reads, through a node, everything that was written so far,
	// and holds it to the bytes it was.
	readBack := func(when, id string) {
		t.Helper()
		for _, w := range written {
			got, err := c.Get(ctx, id, w.bucket, w.key)
			if err != nil || len(got) != w.size || sumOf(got) != w.sum {
				t.Errorf("%s: %s/%s through %s is %d bytes, %v; want the %d that were written", when, w.bucket, w.key, id, len(got), err, w.size)
			}
		}
	}
	// use is everything that worked before schema 5, through one node: a
	// bucket created, an object put and read, one put and deleted, and a
	// multipart upload completed.
	var created []string
	use := func(id, name string) {
		t.Helper()
		client := c.S3(id)
		if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatalf("CreateBucket through %s at level 4: %v", id, err)
		}
		created = append(created, name)
		content := put(id, name, "k", 100_000)
		if got, err := c.Get(ctx, id, name, "k"); err != nil || !bytes.Equal(got, content) {
			t.Fatalf("Get through %s at level 4: %d bytes, %v", id, len(got), err)
		}
		if err := c.Put(ctx, id, name, "gone", []byte("soon")); err != nil {
			t.Fatalf("Put through %s at level 4: %v", id, err)
		}
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String("gone")}); err != nil {
			t.Fatalf("DeleteObject through %s at level 4: %v", id, err)
		}
		upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(name), Key: aws.String("multi")})
		if err != nil {
			t.Fatalf("CreateMultipartUpload through %s at level 4: %v", id, err)
		}
		reel := randomBytes(t, 70_000)
		part, err := client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(name), Key: aws.String("multi"), UploadId: upload.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(reel)})
		if err != nil {
			t.Fatalf("UploadPart through %s at level 4: %v", id, err)
		}
		if _, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: aws.String(name), Key: aws.String("multi"), UploadId: upload.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}},
		}); err != nil {
			t.Fatalf("CompleteMultipartUpload through %s at level 4: %v", id, err)
		}
		written = append(written, schema5Written{bucket: name, key: "multi", sum: sumOf(reel), size: len(reel)})
		// Where versions are not kept: k and multi, and nothing of gone.
		const held = 100_000 + 70_000
		want[name] = bucket.UsageTotals{Objects: 2, CurrentBytes: held, Versions: 2, StoredBytes: held}
	}
	// quota asks a node of this release to give a bucket a quota of
	// schema5Quota bytes, and returns the answer.
	quota := func(id, name string) (int, []byte) {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodPut, "/buckets/"+name+"/quota", map[string]any{"quota_bytes": schema5Quota})
		if err != nil {
			t.Fatalf("PUT the quota of %s through %s: %v", name, id, err)
		}
		return status, body
	}
	// notTaken says that a quota is not taken below level 5: the use case
	// refuses it as "unavailable", since its entry is of schema 5.
	notTaken := func(id, name string) {
		t.Helper()
		if status, body := quota(id, name); status != http.StatusServiceUnavailable {
			t.Errorf("at level 4, PUT the quota of %s through %s = %d %s; want 503", name, id, status, body)
		}
	}
	// usageThrough asks a node for the usage of a bucket, and returns its
	// figures and whether they are the exact count of the bucket's record.
	usageThrough := func(id, name string) (bucket.UsageTotals, bool, error) {
		status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/buckets/"+name+"/usage", nil)
		if err != nil {
			return bucket.UsageTotals{}, false, err
		}
		if status != http.StatusOK {
			return bucket.UsageTotals{}, false, fmt.Errorf("the usage of %s through %s = %d %s", name, id, status, body)
		}
		var shown schema5Shown
		if err := json.Unmarshal(body, &shown); err != nil {
			return bucket.UsageTotals{}, false, fmt.Errorf("the usage of %s through %s, %s: %w", name, id, body, err)
		}
		if !shown.Exact {
			return bucket.UsageTotals{}, false, nil
		}
		if !shown.Complete || shown.Versions == nil || shown.StoredBytes == nil || shown.UploadBytes == nil {
			return bucket.UsageTotals{}, false, fmt.Errorf("the usage of %s through %s is exact and not complete, or without the figures of the record: %s", name, id, body)
		}
		return bucket.UsageTotals{
			Objects: shown.ObjectCount, CurrentBytes: shown.TotalSize, Versions: *shown.Versions, StoredBytes: *shown.StoredBytes, UploadBytes: *shown.UploadBytes,
		}, true, nil
	}
	// exact waits until every node answers the usage of every bucket named
	// as exact, and says of each answer that it is what the bucket holds:
	// the same figures on every node.
	exact := func(when string, names ...string) {
		t.Helper()
		c.Eventually(fmt.Sprintf("%s: every node to answer the usage of %v as exact", when, names), 2*time.Minute, func() bool {
			for _, id := range nodes {
				for _, name := range names {
					if _, counted, err := usageThrough(id, name); err != nil || !counted {
						return false
					}
				}
			}
			return true
		})
		for _, id := range nodes {
			for _, name := range names {
				got, counted, err := usageThrough(id, name)
				if err != nil || !counted || got != want[name] {
					t.Errorf("%s: the usage of %s through %s = exact %v, %+v (%v); want exact, %+v", when, name, id, counted, got, err, want[name])
				}
			}
		}
	}
	// below says of a state database that it is one the release of schema 4
	// opens: of schema 4, with nothing only schema 5 makes.
	below := func(when, id string, state schema5State) {
		t.Helper()
		if state.Schema != before || len(state.Usage) != 0 {
			t.Errorf("%s: the state of %s says schema %d and holds %d usage records; want %d and none", when, id, state.Schema, len(state.Usage), before)
		}
		for _, name := range schema5Only() {
			if slices.Contains(state.Buckets, name) {
				t.Errorf("%s: the state of %s holds %q, which only schema 5 makes", when, id, name)
			}
		}
	}

	// holds says of the state of a stopped member that it says the schema
	// given and holds the usage records of exactly the buckets named, each
	// exact, not being counted, and of the totals wanted.
	holds := func(when, id string, member schema5State, schema uint64, counted ...string) {
		t.Helper()
		// A walk and a bucket are entries of schema 5 at any level from 5
		// on; only the revocation of a node writes schema 6 (ADR-0030). The
		// put of an object at the level of this tree is an entry of the
		// newest schema (ADR-0043).
		if member.Schema != schema {
			t.Errorf("%s: the state of %s says schema %d, want %d", when, id, member.Schema, schema)
		}
		if got := slices.Sorted(maps.Keys(member.Usage)); !slices.Equal(got, slices.Sorted(slices.Values(counted))) {
			t.Errorf("%s: the state of %s holds the usage records of %v; want those of %v", when, id, got, counted)
		}
		for _, name := range counted {
			usage, err := bucket.ParseUsage([]byte(member.Usage[name]))
			if err != nil {
				t.Errorf("%s: the usage record of %s on %s: %v (%s)", when, name, id, err, member.Usage[name])
				continue
			}
			if !usage.Exact || usage.Walking() || usage.UsageTotals != want[name] {
				t.Errorf("%s: on %s the bucket %s holds exact = %v, being counted = %v, %+v; want %+v", when, id, name, usage.Exact, usage.Walking(), usage.UsageTotals, want[name])
			}
		}
	}

	// Three voters of the release before, and the node of this release.
	registered()
	level("node4", before)
	use("node4", "level-four")
	use(voters[0], "level-four-old")
	notTaken("node4", "level-four")
	readBack("at level 4", "node4")
	readBack("at level 4", voters[1])
	// What the node of this release holds: stopped, read, started again.
	answering("node4")
	c.Stop("node4")
	below("at level 4", "node4", schema5MemberOf(t, c.MetaFile("node4", "state.db")))
	c.Restart("node4")

	for i, id := range voters {
		// What the node of the release before holds when it is stopped
		// for good - once it has answered, and so has applied what there
		// is.
		answering(id)
		c.Stop(id)
		below(fmt.Sprintf("upgrade step %d", i), id, schema5MemberOf(t, c.MetaFile(id, "state.db")))
		c.Upgrade(id, "")
		c.WaitReady(id)
		if c.ImageOf(id) == old {
			t.Fatalf("%s still runs %s after its upgrade", id, old)
		}
		levels[id] = mine
		registered()
		if i == len(voters)-1 {
			break
		}
		// Still held by the members that are left: through the node that
		// was just upgraded, which says so itself.
		level(id, before)
		level("node4", before)
		use(id, "still-four-"+id)
		notTaken(id, "still-four-"+id)
		readBack(fmt.Sprintf("upgrade step %d", i), id)
		readBack(fmt.Sprintf("upgrade step %d", i), voters[len(voters)-1])
	}

	// Every member has registered that it knows schema 5: the deployment is
	// at level 5, as each node says of itself - and each must have seen it
	// before it is asked to write, or it writes as at level 4. Registering
	// is no entry of schema 5; the walk of the counter of the node that
	// leads is, and it counts every bucket that was there before without
	// anybody asking - nothing is written here until every node answers
	// their usage as exact, and of what was written into them.
	for _, id := range nodes {
		level(id, mine)
	}
	readBack("at level 5, as the buckets of before are counted", "node1")
	exact("at level 5, counted by the leader of its own accord", created...)
	answering("node4")
	c.Stop("node4")
	holds("at level 5, before anything was written", "node4", schema5MemberOf(t, c.MetaFile("node4", "state.db")), 5, created...)
	c.Restart("node4")
	answering("node4")
	level("node4", mine)

	// The first bucket that is created at level 5 is counted from its
	// creation, through whichever node its changes come.
	const first, second = "level-five", "level-five-after"
	if _, err := c.S3("node1").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(first)}); err != nil {
		t.Fatalf("CreateBucket through node1 at level 5: %v", err)
	}
	put("node2", first, "a", 100_000)
	if err := c.Put(ctx, "node3", first, "b", []byte("soon gone")); err != nil {
		t.Fatalf("Put through node3 at level 5: %v", err)
	}
	if _, err := c.S3("node4").DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(first), Key: aws.String("b")}); err != nil {
		t.Fatalf("DeleteObject through node4 at level 5: %v", err)
	}
	pending, err := c.S3("node4").CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(first), Key: aws.String("pending")})
	if err != nil {
		t.Fatalf("CreateMultipartUpload through node4 at level 5: %v", err)
	}
	if _, err := c.S3("node2").UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(first), Key: aws.String("pending"), UploadId: pending.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(randomBytes(t, 70_000)),
	}); err != nil {
		t.Fatalf("UploadPart through node2 at level 5: %v", err)
	}
	want[first] = bucket.UsageTotals{Objects: 1, CurrentBytes: 100_000, Versions: 1, StoredBytes: 100_000, UploadBytes: 70_000}
	exact("after the first bucket of level 5", first)
	// The cluster is at level 5: a quota is taken, through a node that does
	// not lead, and every node reads it back with what counts against it -
	// the stored versions and the parts of the upload in progress; removed,
	// no node reads one.
	if status, body := quota("node4", first); status != http.StatusOK {
		t.Fatalf("at level 5, PUT the quota of %s through node4 = %d %s; want 200", first, status, body)
	}
	quotaRead := func(when string, quotaBytes *int64) {
		t.Helper()
		used := want[first].Used()
		c.Eventually(fmt.Sprintf("%s: every node to read the quota of %s", when, first), 2*time.Minute, func() bool {
			for _, id := range nodes {
				status, _, body, err := gridCall(ctx, c, id, root, http.MethodGet, "/buckets/"+first+"/quota", nil)
				var got struct {
					QuotaBytes *int64 `json:"quota_bytes"`
					UsedBytes  int64  `json:"used_bytes"`
					Exact      bool   `json:"exact"`
				}
				if err != nil || status != http.StatusOK || json.Unmarshal(body, &got) != nil || !got.Exact || got.UsedBytes != used ||
					(got.QuotaBytes == nil) != (quotaBytes == nil) || (quotaBytes != nil && *got.QuotaBytes != *quotaBytes) {
					return false
				}
			}
			return true
		})
	}
	set := schema5Quota
	quotaRead("after the quota was set", &set)
	if status, _, body, err := gridCall(ctx, c, "node3", root, http.MethodDelete, "/buckets/"+first+"/quota", nil); err != nil || status != http.StatusNoContent {
		t.Fatalf("at level 5, DELETE the quota of %s through node3 = %d %s (%v); want 204", first, status, body, err)
	}
	quotaRead("after the quota was removed", nil)
	for _, id := range nodes {
		readBack("after the first bucket of level 5", id)
	}

	// leading waits until the metadata group has a leader and returns it.
	// It asks the node that never leads.
	leading := func() string {
		t.Helper()
		var leader string
		c.Eventually("the metadata group to have a leader", 2*time.Minute, func() bool {
			var err error
			leader, _, err = schema4Cluster(ctx, c, "node4", root)
			return err == nil && slices.Contains(nodes, leader)
		})
		return leader
	}
	// stopped stops a node, when it has answered, and returns what its
	// state database holds.
	stopped := func(id string) schema5State {
		t.Helper()
		answering(id)
		c.Stop(id)
		return schema5MemberOf(t, c.MetaFile(id, "state.db"))
	}
	// alike says of the members that their states say the newest schema -
	// an object has been put at the level of this tree - and hold the usage
	// records of exactly the buckets named (holds) - every bucket, of before
	// and of level 5 - and the same bytes on every member.
	alike := func(when string, members map[string]schema5State, counted ...string) {
		t.Helper()
		reference := members[nodes[0]]
		for _, id := range nodes {
			member, read := members[id]
			if !read {
				t.Fatalf("%s: the state of %s was not read", when, id)
			}
			holds(when, id, member, newestStateSchema, counted...)
			if !maps.Equal(member.Usage, reference.Usage) {
				t.Errorf("%s: bucketusage on %s:\n%v\non %s:\n%v", when, id, member.Usage, nodes[0], reference.Usage)
			}
		}
	}
	// Every member holds so: each is stopped in turn and started again, but
	// for the leader of the metadata group, which is stopped last and stays
	// so - that is the change of leader.
	members := map[string]schema5State{}
	for _, id := range nodes {
		if id != leading() {
			members[id] = stopped(id)
			c.Restart(id)
		}
	}
	leader := leading()
	members[leader] = stopped(leader)
	// (A node that led when its turn came and no longer does.)
	for _, id := range nodes {
		if _, read := members[id]; !read {
			members[id] = stopped(id)
			c.Restart(id)
		}
	}
	alike("at level 5", members, append(slices.Clone(created), first)...)

	// Another node leads. Through the node that never does: a second
	// bucket, counted like the first, and an object more in the first. Each
	// is asked until it succeeds - the node may yet have to find out who
	// leads - and an attempt whose answer was lost leaves what its
	// repetition leaves: a bucket there is, a key with one object.
	var successor string
	c.Eventually("another node to lead the metadata group", 2*time.Minute, func() bool {
		var err error
		successor, _, err = schema4Cluster(ctx, c, "node4", root)
		return err == nil && slices.Contains(nodes, successor) && successor != leader
	})
	c.Eventually("a bucket to be created under "+successor, 2*time.Minute, func() bool {
		_, err := c.S3("node4").CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(second)})
		return err == nil || apiCode(err) == "BucketAlreadyOwnedByYou" || apiCode(err) == "BucketAlreadyExists"
	})
	late := randomBytes(t, 30_000)
	for _, name := range []string{second, first} {
		c.Eventually("an upload into "+name+" under "+successor, 2*time.Minute, func() bool {
			return c.Put(ctx, "node4", name, "late", late) == nil
		})
		written = append(written, schema5Written{bucket: name, key: "late", sum: sumOf(late), size: len(late)})
	}
	want[second] = bucket.UsageTotals{Objects: 1, CurrentBytes: 30_000, Versions: 1, StoredBytes: 30_000}
	want[first] = bucket.UsageTotals{Objects: 2, CurrentBytes: 130_000, Versions: 2, StoredBytes: 130_000, UploadBytes: 70_000}

	// The old leader returns, and holds what the others do.
	c.Restart(leader)
	members = map[string]schema5State{}
	for _, id := range nodes {
		members[id] = stopped(id)
		c.Restart(id)
	}
	alike("after a change of leader", members, append(slices.Clone(created), first, second)...)
	// With every member stopped and started once more, everything that was
	// written - at level 4, during the upgrade and at level 5 - is the bytes
	// it was, through every node.
	for _, id := range nodes {
		answering(id)
		readBack("after every member was restarted", id)
	}
	if len(written) < 11 || len(created) < 4 {
		t.Errorf("%d objects in %d buckets of before were read back: the test proves less than it says", len(written), len(created))
	}
}
