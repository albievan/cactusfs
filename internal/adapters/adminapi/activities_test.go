package adminapi_test

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
)

// activityReply is an activity as the API answers it.
type activityReply struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Kind      string `json:"kind"`
	Bucket    string `json:"bucket"`
	State     string `json:"state"`
	Initiator struct {
		User        string `json:"user"`
		AccessKeyID string `json:"access_key_id"`
		Via         string `json:"via"`
	} `json:"initiator"`
	Total    int64 `json:"total"`
	Listed   int64 `json:"listed"`
	Deleted  int64 `json:"deleted"`
	Failed   int64 `json:"failed"`
	Skipped  int64 `json:"skipped"`
	Refusals []struct {
		Reason string `json:"reason"`
		Count  int64  `json:"count"`
	} `json:"refusals"`
	Threads   int  `json:"threads"`
	MayCancel bool `json:"may_cancel"`
}

// TestBulkDeletionsOverHTTP (PLAN Goal AG): a deletion is answered 202 with
// where to follow it, goes on to its end, shows who started it, is seen by
// that user and an administrator but not by another user, and is audited.
func TestBulkDeletionsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "reports"}})
	for i := range 30 {
		f.must(http.StatusOK, call{method: "PUT", path: fmt.Sprintf("/buckets/reports/object?key=daily/%02d", i), raw: []byte("x")})
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/reports/object?key=keep", raw: []byte("x")})
	alice := f.userKey("alice", "read-write")
	bob := f.userKey("bob", "read-write")
	audrey := f.userKey("audrey", "auditor")

	var started activityReply
	r := f.must(http.StatusAccepted, call{method: "POST", path: "/buckets/reports/deletions", bearer: alice, body: map[string]any{"all": true, "prefix": "daily/"}})
	r.decode(t, &started)
	if r.header.Get("Location") != "/api/v1/activities/"+started.ID || started.Kind != "delete-all" || started.Initiator.User != "alice" ||
		started.Initiator.Via != "api-key" || !strings.HasPrefix(alice, started.Initiator.AccessKeyID+":") || started.Node != "node-a" {
		t.Fatalf("started = %+v, Location %q", started, r.header.Get("Location"))
	}
	var ended activityReply
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.must(http.StatusOK, call{method: "GET", path: "/activities/" + started.ID, bearer: alice}).decode(t, &ended)
		if ended.State == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %+v", ended)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ended.Deleted != 30 || ended.Total != 30 || ended.Failed != 0 || ended.MayCancel {
		t.Errorf("ended = %+v", ended)
	}
	var keys struct {
		Objects []struct {
			Key string `json:"key"`
		} `json:"objects"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/reports/objects"}).decode(t, &keys)
	if len(keys.Objects) != 1 || keys.Objects[0].Key != "keep" {
		t.Errorf("left: %+v", keys.Objects)
	}

	// A user who may not delete the first key named is refused before
	// anything is made.
	carol := f.userKey("carol", "read-only")
	f.must(http.StatusForbidden, call{method: "POST", path: "/buckets/reports/deletions", bearer: carol, body: map[string]any{"keys": []string{"keep"}}})

	seen := func(bearer string) []string {
		var list struct {
			Activities []activityReply `json:"activities"`
			Nodes      []struct {
				Node string `json:"node"`
				Max  int    `json:"max"`
			} `json:"nodes"`
			Unreachable []string `json:"unreachable"`
		}
		f.must(http.StatusOK, call{method: "GET", path: "/activities?state=finished", bearer: bearer}).decode(t, &list)
		if len(list.Nodes) != 1 || list.Nodes[0].Node != "node-a" || list.Nodes[0].Max < 4 || list.Unreachable == nil {
			t.Errorf("nodes = %+v, unreachable %v", list.Nodes, list.Unreachable)
		}
		var ids []string
		for _, a := range list.Activities {
			ids = append(ids, a.ID)
		}
		return ids
	}
	if ids := seen(alice); !slices.Equal(ids, []string{started.ID}) {
		t.Errorf("alice sees %v", ids)
	}
	if ids := seen(bob); len(ids) != 0 {
		t.Errorf("bob sees %v", ids)
	}
	if ids := seen(audrey); !slices.Equal(ids, []string{started.ID}) {
		t.Errorf("the auditor sees %v", ids)
	}
	f.must(http.StatusForbidden, call{method: "GET", path: "/activities/" + started.ID, bearer: bob})
	f.must(http.StatusForbidden, call{method: "POST", path: "/activities/" + started.ID + "/cancel", bearer: bob, headers: map[string]string{"Content-Type": "application/json"}})
	// Stopping one that has ended changes nothing.
	var again activityReply
	f.must(http.StatusAccepted, call{method: "POST", path: "/activities/" + started.ID + "/cancel", bearer: alice, headers: map[string]string{"Content-Type": "application/json"}}).decode(t, &again)
	if again.State != "done" {
		t.Errorf("after a stop of an ended one: %+v", again)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/activities/ffffffffffffffffffffffffffffffff"})

	// What is asked wrongly is refused before anything is made.
	for _, body := range []map[string]any{
		{"all": true, "keys": []string{"keep"}},
		{},
		{"keys": []string{"keep"}, "prefix": "k"},
		{"keys": make([]string, 1001)},
	} {
		if r := f.do(call{method: "POST", path: "/buckets/reports/deletions", bearer: f.root, body: body}); r.status != http.StatusBadRequest {
			t.Errorf("%v = %d: %s", body, r.status, r.body)
		}
	}

	var startedAudit, endedAudit bool
	for _, record := range f.trail() {
		switch record.Details["operation"] {
		case "StartDeletion":
			startedAudit = record.Details["activity"] == started.ID && record.Details["prefix"] == "daily/" && strings.Contains(record.Actor, "alice")
		case "EndDeletion":
			endedAudit = endedAudit || (record.Details["activity"] == started.ID && record.Details["deleted"] == "30" && record.Details["state"] == "done")
		}
	}
	if !startedAudit || !endedAudit {
		t.Errorf("audited: start %v, end %v", startedAudit, endedAudit)
	}
}

// TestAStalledUploadIsKilledOverHTTP (PLAN Goal AG): an upload whose client
// has stopped sending is an activity of its uploader; its kill switch ends
// the read at once - not at the listener's timeout - and nothing is stored.
func TestAStalledUploadIsKilledOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "media"}})
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	go func() { _, _ = writer.Write([]byte("the first bytes")) }()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, f.URL+adminapi.BasePath+"/buckets/media/object?key=stalled", reader)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = 1 << 20
	request.Header.Set("Authorization", "Bearer "+f.root)
	request.Header.Set("Content-Type", "application/octet-stream")
	answered := make(chan int, 1)
	go func() {
		resp, err := f.Client().Do(request)
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	var upload activityReply
	deadline := time.Now().Add(10 * time.Second)
	for upload.ID == "" {
		if time.Now().After(deadline) {
			t.Fatal("the upload never showed among the activities")
		}
		var list struct {
			Activities []activityReply `json:"activities"`
		}
		f.must(http.StatusOK, call{method: "GET", path: "/activities?state=running"}).decode(t, &list)
		for _, a := range list.Activities {
			if a.Kind == "upload" && a.Bucket == "media" {
				upload = a
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.must(http.StatusAccepted, call{method: "POST", path: "/activities/" + upload.ID + "/cancel", headers: map[string]string{"Content-Type": "application/json"}})
	// The server has stopped reading at once: the upload has ended, well
	// before the listener's timeout. (The client's answer may follow a few
	// seconds later, once its transport gives up the rest of its body.)
	var after activityReply
	for deadline := time.Now().Add(2 * time.Second); after.State != "cancelled"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the kill did not end the upload: %+v", after)
		}
		f.must(http.StatusOK, call{method: "GET", path: "/activities/" + upload.ID}).decode(t, &after)
	}
	select {
	case status := <-answered:
		if status >= 200 && status < 300 {
			t.Errorf("a killed upload was answered %d", status)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the client of the killed upload was never answered")
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/media/object/metadata?key=stalled"})
}
