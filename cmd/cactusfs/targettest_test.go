package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/events/webhook"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// shownAudit is what GET /audit says, as far as these tests read it.
type shownAudit struct {
	Records []struct {
		Action   string            `json:"action"`
		Resource string            `json:"resource"`
		Outcome  string            `json:"outcome"`
		Details  map[string]string `json:"details"`
	} `json:"records"`
}

// adminCall makes a request of the management API with the API key as the
// bearer credential and returns the status and the body.
func adminCall(ctx context.Context, t *testing.T, method, url string, credentials app.Credentials) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credentials.AccessKeyID+":"+credentials.SecretKey)
	if method == http.MethodPost {
		// Every POST of the management API says its body is JSON, even
		// one that has none.
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

// auditOf waits, at most 30 s, for GET /audit filtered by the action and the
// resource to hold want records, and returns them.
func auditOf(ctx context.Context, t *testing.T, s served, credentials app.Credentials, action, resource string, want int) shownAudit {
	t.Helper()
	query := url.Values{"action": {action}, "resource": {resource}}
	for began := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		code, body := adminCall(ctx, t, http.MethodGet, s.admin+"/api/v1/audit?"+query.Encode(), credentials)
		var page shownAudit
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Records) >= want {
				return page
			}
		}
		if time.Since(began) > 30*time.Second {
			t.Fatalf("GET /audit for %s on %s within 30 s: %d %s; want %d records", action, resource, code, body, want)
		}
	}
}

// TestATargetIsTestedAndScopedToASubBucket is the binary test of ADR-0056
// and ADR-0057 (PLAN BN.7, BO.7). A standalone node has a webhook target
// scoped to the sub-bucket "photos/2026", and a bucket that notifies it of
// every put. A test of the target sends the receiver the test message,
// signed as a notification is; the test is answered ok with its ID and is
// in the audit trail under admin:TestTarget. A test of a target that
// answers 401 fails of class auth, and of one where nothing listens of class
// connect; both are audited with their class. Of two puts only the one under
// the sub-bucket is told, and its delivery is in the audit trail as
// notification:Delivered, naming the key and the origin of the endpoint -
// never its path or secret.
func TestATargetIsTestedAndScopedToASubBucket(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	receiver := newHookReceiver(t)
	// A receiver that refuses every request as unauthorised, and an
	// address where nothing listens.
	refusing := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	refusing.Config.ErrorLog = log.New(io.Discard, "", 0)
	refusing.StartTLS()
	t.Cleanup(refusing.Close)
	dead := unreachable(t)
	cfg := notifyConfig(t)
	const hookMark = "MARKED-5e20-hook"
	var signingKey string
	credentials := newDeployment(t, cfg, func(n *node, root iam.Principal) {
		if _, err := n.subBuckets.Create(ctx, root, "photos", "2026", nil); err != nil {
			t.Fatal(err)
		}
		made, err := n.targets.Put(ctx, root, app.TargetInput{
			Name: "hook", Kind: delivery.KindWebhook, Endpoint: receiver.server.URL + "/hooks/in", CAPEM: receiver.caPEM(),
			Buckets: []string{"photos/2026"}, Auth: delivery.Auth{Mode: delivery.AuthBearer}, Secret: hookMark,
		})
		if err != nil {
			t.Fatal(err)
		}
		signingKey = made.SigningKey
		for _, in := range []app.TargetInput{
			{
				Name: "refusing", Kind: delivery.KindWebhook, Endpoint: refusing.URL + "/hooks/in", Buckets: []string{"photos/2026"},
				CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: refusing.Certificate().Raw}),
			},
			{Name: "dead", Kind: delivery.KindWebhook, Endpoint: "https://" + dead + "/hooks/in", Buckets: []string{"photos"}},
		} {
			if _, err := n.targets.Put(ctx, root, in); err != nil {
				t.Fatalf("Put %s: %v", in.Name, err)
			}
		}
		notifications := app.NewNotificationService(app.NotificationServiceConfig{
			Buckets: n.meta, Targets: n.meta, Authz: n.authorizer, Auditor: n.auditor,
		})
		rules := []bucket.NotificationRule{{Target: "hook", On: []delivery.Event{delivery.EventPut}}}
		if _, err := notifications.Set(ctx, root, "photos", bucket.NotificationConfig{Rules: rules}); err != nil {
			t.Fatal(err)
		}
	})
	s := serveUntilReady(ctx, t, cfg)

	// The test.
	code, body := adminCall(ctx, t, http.MethodPost, s.admin+"/api/v1/targets/hook/test", credentials)
	var result struct {
		Result string `json:"result"`
		Class  string `json:"class"`
		TestID string `json:"test_id"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Result != "ok" || !delivery.ValidTestID(result.TestID) {
		t.Fatalf("POST /targets/hook/test = %d %s", code, body)
	}
	select {
	case got := <-receiver.got:
		if got.path != "/hooks/in" || got.header.Get("Authorization") != "Bearer "+hookMark {
			t.Errorf("the test message went to %q, with the hookMark secret: %v", got.path, got.header.Get("Authorization") == "Bearer "+hookMark)
		}
		if !webhook.Verify([]byte(signingKey), got.header.Get(webhook.HeaderTimestamp), got.body, got.header.Get(webhook.HeaderSignature)) {
			t.Error("the signature of the test message does not verify")
		}
		if typ := got.header.Get(webhook.HeaderEventType); typ != ports.MessageTargetTest {
			t.Errorf("the test message is of type %q", typ)
		}
		var message struct{ Event, Target, TestID string }
		if err := json.Unmarshal(got.body, &message); err != nil || message.Event != delivery.TestEventName ||
			message.Target != "hook" || message.TestID != result.TestID {
			t.Errorf("the test message %s (%v), want the test %s of hook", got.body, err, result.TestID)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the receiver got no test message within 30 s; log:\n%s", s.logText())
	}
	resource := iam.Resource{Admin: "target/hook"}.String()
	tested := auditOf(ctx, t, s, credentials, string(iam.ActionTestTarget), resource, 1)
	if r := tested.Records[0]; r.Details["result"] != "ok" || r.Details["test_id"] != result.TestID {
		t.Errorf("the test is audited as %+v", r)
	}

	// A test that fails says the class of its failure, and is audited as
	// one that ran.
	for name, class := range map[string]delivery.Class{"refusing": delivery.ClassAuth, "dead": delivery.ClassConnect} {
		code, body := adminCall(ctx, t, http.MethodPost, s.admin+"/api/v1/targets/"+name+"/test", credentials)
		var failed struct {
			Result string `json:"result"`
			Class  string `json:"class"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &failed) != nil || failed.Result != "failed" || failed.Class != string(class) {
			t.Errorf("POST /targets/%s/test = %d %s, want failed of class %s", name, code, body, class)
		}
		records := auditOf(ctx, t, s, credentials, string(iam.ActionTestTarget), iam.Resource{Admin: "target/" + name}.String(), 1)
		if r := records.Records[0]; r.Details["result"] != "failed" || r.Details["class"] != string(class) {
			t.Errorf("the test of %s is audited as %+v", name, r)
		}
	}

	// Of two puts only the one under the sub-bucket is told.
	putObject(ctx, t, s.s3, cfg.Region, credentials, "elsewhere.jpg")
	putObject(ctx, t, s.s3, cfg.Region, credentials, "2026/cactus.jpg")
	select {
	case got := <-receiver.got:
		if key := wantSignedNotification(t, got, signingKey, hookMark); key != "2026/cactus.jpg" {
			t.Errorf("the target scoped to photos/2026 was told of %q", key)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the receiver was told of no put within 30 s; log:\n%s", s.logText())
	}
	delivered := auditOf(ctx, t, s, credentials, string(delivery.ActionNotificationDelivered), resource, 1)
	if len(delivered.Records) != 1 {
		t.Fatalf("the deliveries in the audit trail: %+v, want the one put under the sub-bucket", delivered.Records)
	}
	r := delivered.Records[0]
	if r.Details["bucket"] != "photos" || r.Details["key"] != "2026/cactus.jpg" || r.Outcome != "success" {
		t.Errorf("the delivery is audited as %+v", r)
	}
	for _, v := range r.Details {
		if strings.Contains(v, "/hooks/in") || strings.Contains(v, hookMark) {
			t.Errorf("the record of a delivery holds the path or the secret of the target: %+v", r.Details)
		}
	}
	select {
	case got := <-receiver.got:
		t.Errorf("the receiver was told of more: %s", got.body)
	default:
	}

	s.stop(t)
	text := s.logText()
	for _, secret := range []string{hookMark, signingKey, "/hooks/in"} {
		if strings.Contains(text, secret) {
			t.Errorf("the log holds a secret of the target: %q", secret)
		}
	}
}

// TestNotificationsAuditedWhenTheyFail is the binary test of the setting
// notification-audit (ADR-0057, PLAN BO.7): with "failures" a notification
// a target took is not written to the audit trail, and one a target refused
// - 400, passed and not sent again - is, as notification:Refused with its
// class and status.
func TestNotificationsAuditedWhenTheyFail(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	receiver := newHookReceiver(t)
	refusing := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	refusing.Config.ErrorLog = log.New(io.Discard, "", 0)
	refusing.StartTLS()
	t.Cleanup(refusing.Close)
	cfg := notifyConfig(t)
	cfg.NotificationAudit = delivery.ReportFailures
	credentials := newDeployment(t, cfg, func(n *node, root iam.Principal) {
		for _, in := range []app.TargetInput{
			{Name: "hook", Kind: delivery.KindWebhook, Endpoint: receiver.server.URL + "/hooks/in", CAPEM: receiver.caPEM(), Buckets: []string{"photos"}},
			{
				Name: "refusing", Kind: delivery.KindWebhook, Endpoint: refusing.URL + "/hooks/in", Buckets: []string{"photos"},
				CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: refusing.Certificate().Raw}),
			},
		} {
			if _, err := n.targets.Put(ctx, root, in); err != nil {
				t.Fatalf("Put %s: %v", in.Name, err)
			}
		}
		notifications := app.NewNotificationService(app.NotificationServiceConfig{
			Buckets: n.meta, Targets: n.meta, Authz: n.authorizer, Auditor: n.auditor,
		})
		var rules []bucket.NotificationRule
		for _, name := range []string{"hook", "refusing"} {
			rules = append(rules, bucket.NotificationRule{Target: name, On: []delivery.Event{delivery.EventPut}})
		}
		if _, err := notifications.Set(ctx, root, "photos", bucket.NotificationConfig{Rules: rules}); err != nil {
			t.Fatal(err)
		}
	})
	s := serveUntilReady(ctx, t, cfg)
	putObject(ctx, t, s.s3, cfg.Region, credentials, "cactus.jpg")
	select {
	case <-receiver.got:
	case <-time.After(30 * time.Second):
		t.Fatalf("the receiver was told of no put within 30 s; log:\n%s", s.logText())
	}
	refused := auditOf(ctx, t, s, credentials, string(delivery.ActionNotificationRefused), iam.Resource{Admin: "target/refusing"}.String(), 1)
	if r := refused.Records[0]; r.Details["class"] != string(delivery.ClassRejected) || r.Details["status"] != "4xx" || r.Details["key"] != "cactus.jpg" {
		t.Errorf("the refusal is audited as %+v", r)
	}
	// What the hook took is acknowledged by the time the refusal is: the
	// acknowledgements of both are entries of the same worker.
	query := url.Values{"action": {"notification:*"}, "resource": {iam.Resource{Admin: "target/hook"}.String()}}
	code, body := adminCall(ctx, t, http.MethodGet, s.admin+"/api/v1/audit?"+query.Encode(), credentials)
	var page shownAudit
	if code != http.StatusOK || json.Unmarshal(body, &page) != nil || len(page.Records) != 0 {
		t.Errorf("with failures audited, the hook's delivery is in the trail: %d %s", code, body)
	}
}
