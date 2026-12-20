//go:build integration && !windows

package integration_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	netmail "net/mail"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"

	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/test/clustertest"
)

// The secrets of the messages of sending a file by email (ADR-0051).
var (
	shareCodeInMail  = regexp.MustCompile(`\b([0-9]{8})\b`)
	shareTokenInMail = regexp.MustCompile(`/#/receive\?token=([0-9a-f]{64})`)
	shareOTPInMail   = regexp.MustCompile(`\b([0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5}-[0-9A-Z]{5})\b`)
)

// consoleSession is a console session of one user: its cookie and its CSRF
// token, which any node of the cluster takes.
type consoleSession struct {
	cookie string
	csrf   string
}

// headers are what a request of the session that changes something sends.
func (s consoleSession) headers() map[string]string {
	return map[string]string{"Cookie": s.cookie, "X-CSRF-Token": s.csrf}
}

// shareSignIn signs a user in through a node and returns the session.
func shareSignIn(ctx context.Context, t *testing.T, c *clustertest.Cluster, id, user, password string) consoleSession {
	t.Helper()
	status, header, body, err := gridCall(ctx, c, id, nil, http.MethodPost, "/session", map[string]any{"username": user, "password": password})
	if err != nil || status != http.StatusOK {
		t.Fatalf("sign-in of %s through %s = %d %s (%v)", user, id, status, body, err)
	}
	var session struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(body, &session); err != nil {
		t.Fatal(err)
	}
	cookie, _, _ := strings.Cut(header.Get("Set-Cookie"), ";")
	if cookie == "" || session.CSRFToken == "" {
		t.Fatalf("the sign-in of %s gave no session", user)
	}
	return consoleSession{cookie: cookie, csrf: session.CSRFToken}
}

// sinkText returns the text part of a message the sink kept, decoded.
func sinkText(t *testing.T, data string) string {
	t.Helper()
	msg, err := netmail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var walk func(r io.Reader, contentType, encoding string) string
	walk = func(r io.Reader, contentType, encoding string) string {
		media, params, err := mime.ParseMediaType(contentType)
		if err != nil {
			return ""
		}
		if strings.HasPrefix(media, "multipart/") {
			parts := multipart.NewReader(r, params["boundary"])
			for {
				part, err := parts.NextRawPart()
				if err != nil {
					return ""
				}
				if text := walk(part, part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding")); text != "" {
					return text
				}
			}
		}
		if media != "text/plain" {
			return ""
		}
		if strings.EqualFold(encoding, "quoted-printable") {
			r = quotedprintable.NewReader(r)
		}
		text, _ := io.ReadAll(r)
		return string(text)
	}
	return walk(msg.Body, msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"))
}

// sinkCount is how many messages the sink has kept.
func sinkCount(ctx context.Context, sink *testcontainers.DockerContainer) int {
	lines, err := receiverFile(ctx, sink, sinkMessages)
	if err != nil {
		return 0
	}
	return len(lines)
}

// mailedSecret waits for a message the sink kept for to, after the first
// skip it kept, whose text matches pattern, and returns the match's group.
func mailedSecret(ctx context.Context, t *testing.T, c *clustertest.Cluster, sink *testcontainers.DockerContainer, skip int, to string, pattern *regexp.Regexp) string {
	t.Helper()
	var found string
	c.Eventually("a message to "+to+" holding "+pattern.String(), 3*time.Minute, func() bool {
		lines, err := receiverFile(ctx, sink, sinkMessages)
		if err != nil {
			return false
		}
		for i := len(lines) - 1; i >= skip; i-- {
			var message struct {
				To   string `json:"to"`
				Data string `json:"data"`
			}
			if json.Unmarshal(lines[i], &message) != nil || message.To != to {
				continue
			}
			if match := pattern.FindStringSubmatch(sinkText(t, message.Data)); match != nil {
				found = match[1]
				return true
			}
		}
		return false
	})
	return found
}

// formCall posts a form to a node of the cluster, without credentials.
func formCall(ctx context.Context, c *clustertest.Cluster, id, path string, form url.Values) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+id+":9001/api/v1"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Admin(id).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data, err
}

// sendShare asks for a code through one node and sends the file through
// another, as the console does, and returns the share's ID with the link's
// token and the one-time password the recipient was mailed.
func sendShare(ctx context.Context, t *testing.T, c *clustertest.Cluster, sink *testcontainers.DockerContainer, session consoleSession,
	password, bucketName, key, recipient string,
) (id, token, otp string) {
	t.Helper()
	skip := sinkCount(ctx, sink)
	status, _, body, err := gridCall(ctx, c, "node1", session.headers(), http.MethodPost, "/email-shares/codes",
		map[string]any{"bucket": bucketName, "key": key})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("a code through node1 = %d %s (%v)", status, body, err)
	}
	var issued struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(body, &issued); err != nil {
		t.Fatal(err)
	}
	code := mailedSecret(ctx, t, c, sink, skip, "sender@example.com", shareCodeInMail)
	status, _, body, err = gridCall(ctx, c, "node2", session.headers(), http.MethodPost, "/email-shares", map[string]any{
		"request_id": issued.RequestID, "destination_email": recipient, "password": password, "code": code,
		"message": "Dear recipient,\nas promised.",
	})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("the send through node2 = %d %s (%v)", status, body, err)
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &made); err != nil {
		t.Fatal(err)
	}
	c.Eventually("the share to be sent", 3*time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node3", session.headers(), http.MethodGet, "/email-shares/"+made.ID, nil)
		return err == nil && status == http.StatusOK && bytes.Contains(body, []byte(`"status":"sent"`))
	})
	// The sender's words come with the link, quoted.
	mailedSecret(ctx, t, c, sink, skip, recipient, regexp.MustCompile(`(> as promised\.)`))
	return made.ID, mailedSecret(ctx, t, c, sink, skip, recipient, shareTokenInMail), mailedSecret(ctx, t, c, sink, skip, recipient, shareOTPInMail)
}

// startSharing makes a cluster of four nodes send files by email through a
// STARTTLS sink run from bin (smtpsink), with the user "sender"
// (bucket-admin, a password, sender@example.com) signed in through node1,
// and the bucket "shared" holding objects. It returns the sink, the root's headers, the
// sender's session and password.
func startSharing(ctx context.Context, t *testing.T, c *clustertest.Cluster, bin string, objects map[string][]byte) (
	sink *testcontainers.DockerContainer, root map[string]string, session consoleSession, password string,
) {
	t.Helper()
	root = gridBearer(c.AccessKey, c.SecretKey)
	ca := newNotifyCA(t)
	relayPassword := "relay-" + c.SecretKey[:20]
	sink = startSink(ctx, t, c.Network(), bin, ca, relayPassword)
	status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPut, "/mail/settings", map[string]any{
		"host": sinkHost, "port": 2525, "tls": "starttls", "username": "cactusfs", "password": relayPassword,
		"from": "cactusfs@example.com", "console_url": "https://console.example.com", "ca_pem": string(ca.pem),
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("PUT /mail/settings = %d %s (%v)", status, body, err)
	}
	password = "sender-" + c.SecretKey[:24]
	if _, _, err := gridUser(ctx, c, "node1", root, "sender", map[string]any{
		"roles": []string{"bucket-admin"}, "password": password, "email": "sender@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	if status, _, body, err := gridCall(ctx, c, "node1", root, http.MethodPost, "/buckets", map[string]any{"name": "shared"}); err != nil || status != http.StatusCreated {
		t.Fatalf("create the bucket = %d %s (%v)", status, body, err)
	}
	for key, data := range objects {
		if _, err := c.S3("node4").PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("shared"), Key: aws.String(key), Body: bytes.NewReader(data)}); err != nil {
			t.Fatalf("PutObject %s: %v", key, err)
		}
	}
	return sink, root, shareSignIn(ctx, t, c, "node1", "sender", password), password
}

// TestSendingAFileByEmail (PLAN AT.15, ADR-0051): a code asked for through
// node1, the file sent through node2 with the password and the code; the
// recipient is mailed the link and, apart, the password; the link is
// inspected and claimed through node2 and downloaded through node3 without
// any session; the package is a ZIP of one entry, AES-encrypted (method 99,
// WinZip AE-2); a second claim is refused; and the table row holds when and
// from where. Then twenty claims of another share at once across the four
// nodes give one ticket.
func TestSendingAFileByEmail(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	content := randomBytes(t, 3<<20)
	bin := buildProgram(ctx, t, "smtpsink")
	c := clustertest.Start(t, clustertest.Options{})
	sink, root, session, password := startSharing(ctx, t, c, bin, map[string][]byte{"docs/report.txt": content, "docs/other.txt": content})

	id, token, otp := sendShare(ctx, t, c, sink, session, password, "shared", "docs/report.txt", "bob@example.org")
	status, header, body, err := gridCall(ctx, c, "node2", nil, http.MethodPost, "/email-shares/receive", map[string]any{"token": token})
	if err != nil || status != http.StatusOK || header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("inspect through node2 = %d %s (%v)", status, body, err)
	}
	status, _, body, err = gridCall(ctx, c, "node2", nil, http.MethodPost, "/email-shares/receive/claim",
		map[string]any{"token": token, "otp": strings.ToLower(strings.ReplaceAll(otp, "-", ""))})
	if err != nil || status != http.StatusOK {
		t.Fatalf("claim through node2 = %d %s (%v)", status, body, err)
	}
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(body, &ticket); err != nil {
		t.Fatal(err)
	}
	status, header, archive, err := formCall(ctx, c, "node3", "/email-shares/receive/download", url.Values{"ticket": {ticket.Ticket}})
	if err != nil || status != http.StatusOK || header.Get("Content-Type") != "application/zip" {
		t.Fatalf("download through node3 = %d %v (%v)", status, header, err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(reader.File) != 1 || reader.File[0].Name != "report.txt" || reader.File[0].Method != 99 {
		t.Fatalf("the package is not one AE-2 entry report.txt: %v", err)
	}
	status, _, body, err = gridCall(ctx, c, "node4", nil, http.MethodPost, "/email-shares/receive/claim", map[string]any{"token": token, "otp": otp})
	if err != nil || status != http.StatusGone {
		t.Errorf("a second claim through node4 = %d %s (%v)", status, body, err)
	}
	var row map[string]any
	c.Eventually("the download to be recorded", time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node4", root, http.MethodGet, "/email-shares/"+id, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, &row) == nil && row["status"] == "downloaded"
	})
	if row["recipient_ip"] == nil || row["downloaded_at"] == nil || row["destination_email"] != "bob@example.org" || row["sender"] != "sender" {
		t.Errorf("the table row = %v", row)
	}

	// Twenty claims of one link at once, through every node: one ticket.
	_, token, otp = sendShare(ctx, t, c, sink, session, password, "shared", "docs/other.txt", "carol@example.org")
	var (
		mu       sync.Mutex
		statuses = map[int]int{}
		wg       sync.WaitGroup
	)
	for i := range 20 {
		wg.Go(func() {
			status, _, _, err := gridCall(ctx, c, clustertest.Nodes[i%len(clustertest.Nodes)], nil, http.MethodPost,
				"/email-shares/receive/claim", map[string]any{"token": token, "otp": otp})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				status = -1
			}
			statuses[status]++
		})
	}
	wg.Wait()
	if statuses[http.StatusOK] != 1 || statuses[http.StatusOK]+statuses[http.StatusConflict] != 20 {
		t.Errorf("twenty claims at once = %v, want one 200 and the rest 409", statuses)
	}
	t.Logf("claims at once: %v", statuses)
}

// TestADownloadOutlivesItsNode (PLAN AT.15, ADR-0051 item 7): a download
// whose node is killed while it streams leaves the link usable. The link
// is claimed through node1 and the package downloaded through node3, which
// is killed after the first MiB; the claim still holds the share (409)
// until its lease runs out (share.RenewLease after the download opened);
// then a claim through another node gives a new ticket, the package is
// downloaded once, complete, through node4 and opens to the object; and a
// claim after it is 410.
func TestADownloadOutlivesItsNode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	// Larger than every buffer between the node and the test, so that the
	// node cannot have written its last byte when it is killed.
	content := randomBytes(t, 48<<20)
	bin := buildProgram(ctx, t, "smtpsink")
	c := clustertest.Start(t, clustertest.Options{})
	sink, _, session, password := startSharing(ctx, t, c, bin, map[string][]byte{"docs/large.bin": content})
	id, token, otp := sendShare(ctx, t, c, sink, session, password, "shared", "docs/large.bin", "bob@example.org")

	claim := func(node string) (int, string) {
		t.Helper()
		status, _, body, err := gridCall(ctx, c, node, nil, http.MethodPost, "/email-shares/receive/claim", map[string]any{"token": token, "otp": otp})
		if err != nil {
			return -1, err.Error()
		}
		var ticket struct {
			Ticket string `json:"ticket"`
		}
		_ = json.Unmarshal(body, &ticket)
		return status, ticket.Ticket
	}
	status, ticket := claim("node1")
	if status != http.StatusOK || ticket == "" {
		t.Fatalf("claim through node1 = %d", status)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://node3:9001/api/v1/email-shares/receive/download",
		strings.NewReader(url.Values{"ticket": {ticket}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Admin("node3").Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the download through node3 = %v (%v)", resp, err)
	}
	first, err := io.ReadFull(resp.Body, make([]byte, 1<<20))
	if err != nil {
		t.Fatalf("the first MiB through node3: %d bytes, %v", first, err)
	}
	killed := time.Now()
	c.Kill("node3")
	_ = resp.Body.Close()

	// The killed download holds the share until its lease runs out: a claim
	// is refused, 409, and then given. The claims go round the nodes left,
	// a few a minute, under the limit of attempts from one address.
	survivors := []string{"node1", "node2", "node4"}
	conflicts := 0
	for i := 0; ; i++ {
		if time.Since(killed) > share.RenewLease+2*time.Minute {
			t.Fatalf("no claim was given %v after the node was killed (%d refused 409)", time.Since(killed), conflicts)
		}
		status, ticket = claim(survivors[i%len(survivors)])
		if status == http.StatusOK {
			break
		}
		switch status {
		case http.StatusConflict:
			conflicts++
		case http.StatusGone:
			t.Fatal("the link ended with a download that did not finish")
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(15 * time.Second):
		}
	}
	if conflicts == 0 {
		t.Error("the claim of the killed download did not hold the share: no claim was refused 409 while it lived")
	}
	t.Logf("a claim was given %v after node3 was killed, %d refused before", time.Since(killed).Round(time.Second), conflicts)

	status, header, archive, err := formCall(ctx, c, "node4", "/email-shares/receive/download", url.Values{"ticket": {ticket}})
	if err != nil || status != http.StatusOK || header.Get("Content-Type") != "application/zip" {
		t.Fatalf("the second download through node4 = %d %v (%v)", status, header, err)
	}
	if first >= len(archive) {
		t.Fatalf("the first download read %d bytes of a package of %d: it was not cut short", first, len(archive))
	}
	if !bytes.Equal(openShareArchive(t, archive, otp), content) {
		t.Fatal("the package downloaded does not open to the object")
	}
	if status, _ := claim("node2"); status != http.StatusGone {
		t.Errorf("a claim after the complete download = %d, want 410", status)
	}
	c.Eventually("the download to be recorded", time.Minute, func() bool {
		status, _, body, err := gridCall(ctx, c, "node1", session.headers(), http.MethodGet, "/email-shares/"+id, nil)
		return err == nil && status == http.StatusOK && bytes.Contains(body, []byte(`"status":"downloaded"`))
	})
}
