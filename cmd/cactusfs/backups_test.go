package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestANodeBacksUpToADirectoryAndRestores: a standalone node as the binary
// wires it - the directories of --backup-dir, the chunk cache, the
// scheduler - answers every endpoint of backups through its management
// API, none of them 501: a destination in a declared directory is defined
// and tested, a plan run, the backup listed and browsed, and restored into
// a new bucket that then holds the object. The recovery key is in no line
// of the log.
func TestANodeBacksUpToADirectoryAndRestores(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	cfg := nodeConfig(dir)
	vault, conf := filepath.Join(dir, "vault"), filepath.Join(dir, "conf")
	for _, d := range []string{vault, conf} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg.BackupDirs = []string{"vault=" + vault, "conf=" + conf}
	logs := &lockedBuffer{buf: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	tel := newTelemetry(t)
	var notice bytes.Buffer
	n, err := openNode(ctx, cfg, tel, logger, &notice)
	if err != nil {
		t.Fatalf("openNode: %v", err)
	}
	t.Cleanup(func() { _ = n.Close() })
	n.startBackground(ctx, cfg)
	handler := adminapi.NewHandler(n.adminConfig(cfg, tel, logger, buildinfo.Get()))
	credentials := shownCredentials(t, notice.String())

	call := func(t *testing.T, want int, method, target string, body any) map[string]any {
		t.Helper()
		var content []byte
		if raw, ok := body.(string); ok {
			content = []byte(raw)
		} else if body != nil {
			var err error
			if content, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		request := httptest.NewRequestWithContext(ctx, method, adminapi.BasePath+target, bytes.NewReader(content))
		request.Header.Set("Authorization", "Bearer "+credentials.AccessKeyID+":"+credentials.SecretKey)
		request.Header.Set("Content-Type", "application/json")
		if strings.Contains(target, "/object?") {
			request.Header.Set("Content-Type", "application/octet-stream")
		}
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		if answer.Code == http.StatusNotImplemented || answer.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, target, answer.Code, want, answer.Body)
		}
		out := map[string]any{}
		if strings.HasPrefix(strings.TrimSpace(answer.Body.String()), "{") {
			if err := json.Unmarshal(answer.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: %v", method, target, err)
			}
		} else {
			out["body"] = answer.Body.String()
		}
		return out
	}
	// pass is the scheduler's pass, waited for: the runs and restores
	// asked for are carried out.
	pass := func(t *testing.T) {
		t.Helper()
		if err := n.backupScheduler.Pass(ctx); err != nil {
			t.Fatalf("a pass of the scheduler: %v", err)
		}
		n.backupScheduler.Wait()
	}

	made := call(t, http.StatusOK, "PUT", "/backup/destinations/vault", map[string]any{"kind": "filesystem", "purpose": "data", "dir": "vault"})
	recoveryKey, _ := made["recovery_key"].(string)
	if recoveryKey == "" {
		t.Fatalf("a new destination came without its recovery key: %v", made)
	}
	call(t, http.StatusOK, "PUT", "/backup/destinations/conf", map[string]any{"kind": "filesystem", "purpose": "config", "dir": "conf"})
	if probe := call(t, http.StatusOK, "POST", "/backup/destinations/vault/test", nil); probe["ok"] != true {
		t.Errorf("the test of the destination = %v", probe)
	}
	call(t, http.StatusOK, "GET", "/backup/destinations/vault", nil)
	// A directory no --backup-dir declares is refused when it is defined.
	call(t, http.StatusBadRequest, "PUT", "/backup/destinations/elsewhere", map[string]any{"kind": "filesystem", "purpose": "data", "dir": "elsewhere"})
	call(t, http.StatusOK, "PUT", "/backup/plans/nightly", map[string]any{"data_destination": "vault", "config_destination": "conf"})
	call(t, http.StatusOK, "GET", "/backup/plans/nightly", nil)

	call(t, http.StatusCreated, "POST", "/buckets", map[string]any{"name": "photos"})
	call(t, http.StatusOK, "PUT", "/buckets/photos/object?key=a", "alpha")
	run := call(t, http.StatusAccepted, "POST", "/backup/plans/nightly/run", nil)
	id, _ := run["id"].(string)
	pass(t)
	if got := call(t, http.StatusOK, "GET", "/backups/"+id, nil); got["state"] != "succeeded" {
		t.Fatalf("the backup = %v", got)
	}
	call(t, http.StatusOK, "GET", "/backups?plan=nightly", nil)
	held := call(t, http.StatusOK, "GET", "/backups/"+id+"/contents?bucket=photos", nil)
	if versions, _ := held["versions"].([]any); len(versions) != 1 {
		t.Errorf("the versions held = %v", held)
	}
	call(t, http.StatusAccepted, "POST", "/backups/"+id+"/verify", map[string]any{"mode": "quick"})

	started := call(t, http.StatusAccepted, "POST", "/restores", map[string]any{
		"kind": "data", "backup": id, "mode": "current",
		"selections": []any{map[string]any{"bucket": "photos", "target": "photos-copy"}},
	})
	restoreID, _ := started["id"].(string)
	pass(t)
	if got := call(t, http.StatusOK, "GET", "/restores/"+restoreID, nil); got["state"] != "done" {
		t.Fatalf("the restore = %v", got)
	}
	call(t, http.StatusOK, "GET", "/restores", nil)
	request := httptest.NewRequestWithContext(ctx, "GET", adminapi.BasePath+"/buckets/photos-copy/object?key=a", http.NoBody)
	request.Header.Set("Authorization", "Bearer "+credentials.AccessKeyID+":"+credentials.SecretKey)
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, request)
	if body, _ := io.ReadAll(answer.Body); answer.Code != http.StatusOK || string(body) != "alpha" {
		t.Errorf("the restored object = %d %q", answer.Code, body)
	}
	logs.mu.Lock()
	logged := logs.buf.String()
	logs.mu.Unlock()
	if strings.Contains(logged, recoveryKey) {
		t.Error("the recovery key is in the log")
	}
}

// peerView is a cluster of the nodes named.
type peerView []string

func (v peerView) Topology(context.Context) (cluster.Topology, error) { return cluster.Topology{}, nil }

func (v peerView) Nodes(context.Context) ([]cluster.Node, error) {
	nodes := make([]cluster.Node, 0, len(v))
	for _, id := range v {
		nodes = append(nodes, cluster.Node{ID: id})
	}
	return nodes, nil
}

// scriptedPeers answers each node as it is told, and records who was asked.
type scriptedPeers struct {
	answers map[string]error
	asked   []string
}

func (s *scriptedPeers) TestBackupDestination(_ context.Context, nodeID, _, _ string) (ports.BackupProbe, error) {
	s.asked = append(s.asked, nodeID)
	return ports.BackupProbe{OK: true, Node: nodeID}, s.answers[nodeID]
}

func (s *scriptedPeers) BrowseBackup(_ context.Context, nodeID string, _ ports.BackupBrowseQuery) (ports.BackupPage, error) {
	s.asked = append(s.asked, nodeID)
	return ports.BackupPage{Next: nodeID}, s.answers[nodeID]
}

// TestTheOtherNodesAreAskedInTurn: a destination this node cannot reach is
// asked of the other members in the order of their IDs, never of itself;
// one that cannot reach it either, or runs a release without the call, is
// passed over; any other failure is the answer; a node outside a cluster,
// or one no member answers, finds the destination unreachable.
func TestTheOtherNodesAreAskedInTurn(t *testing.T) {
	t.Parallel()
	denied := fmt.Errorf("rpc: %w", domain.ErrAccessDenied)
	for _, tc := range []struct {
		name      string
		noCluster bool
		answers   map[string]error
		wantNode  string
		wantAsked []string
		wantErr   error
	}{
		{name: "the first answers", wantNode: "node-b", wantAsked: []string{"node-b"}},
		{
			name:     "unreachable and old releases are passed over",
			answers:  map[string]error{"node-b": domain.ErrUnavailable, "node-c": fmt.Errorf("old: %w", domain.ErrNotSupported)},
			wantNode: "node-d", wantAsked: []string{"node-b", "node-c", "node-d"},
		},
		{
			name: "another failure is the answer", answers: map[string]error{"node-b": denied},
			wantAsked: []string{"node-b"}, wantErr: domain.ErrAccessDenied,
		},
		{
			name:      "no member reaches it",
			answers:   map[string]error{"node-b": domain.ErrUnavailable, "node-c": domain.ErrUnavailable, "node-d": domain.ErrUnavailable},
			wantAsked: []string{"node-b", "node-c", "node-d"}, wantErr: domain.ErrUnavailable,
		},
		{name: "outside a cluster", noCluster: true, wantErr: domain.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, browse := range []bool{false, true} {
				rpc := &scriptedPeers{answers: tc.answers}
				peers := backupPeers{self: "node-a", view: peerView{"node-d", "node-a", "node-c", "node-b"}, rpc: func() rpcBackups {
					if tc.noCluster {
						return nil
					}
					return rpc
				}}
				var node string
				var err error
				if browse {
					var page ports.BackupPage
					page, err = peers.BrowseBackup(t.Context(), ports.BackupBrowseQuery{})
					node = page.Next
				} else {
					var probe ports.BackupProbe
					probe, err = peers.TestBackupDestination(t.Context(), "vault", "user/alice")
					node = probe.Node
				}
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Errorf("browse %v: err = %v, want %v", browse, err, tc.wantErr)
					}
				} else if err != nil || node != tc.wantNode {
					t.Errorf("browse %v: answered by %q, %v; want %q", browse, node, err, tc.wantNode)
				}
				if !slices.Equal(rpc.asked, tc.wantAsked) {
					t.Errorf("browse %v: asked %v, want %v", browse, rpc.asked, tc.wantAsked)
				}
			}
		})
	}
}

// TestTheRepositoriesOfDestinations: a declared directory is opened once
// and kept; one not declared is not supported here; an s3 repository is
// made again only when its destination changed; an unknown kind is
// refused; closing closes what was opened.
func TestTheRepositoriesOfDestinations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	dirs, err := backupfs.ParseDirs([]string{"vault=" + dir})
	if err != nil {
		t.Fatal(err)
	}
	repos := newBackupRepositories(dirs, nil, nil, newTelemetry(t), porttest.NewClock(time.Now()), "0.0.0")
	vault := backup.Destination{Name: "vault", Kind: backup.KindFilesystem, Dir: "vault"}
	first, err := repos.Open(ctx, vault)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := repos.Open(ctx, vault); err != nil || again != first {
		t.Errorf("the directory was opened again: %v", err)
	}
	if _, err := repos.Open(ctx, backup.Destination{Name: "other", Kind: backup.KindFilesystem, Dir: "other"}); !errors.Is(err, domain.ErrNotSupported) {
		t.Errorf("an undeclared directory = %v, want ErrNotSupported", err)
	}
	if _, err := repos.Open(ctx, backup.Destination{Name: "odd", Kind: "tape"}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("an unknown kind = %v", err)
	}
	remote := backup.Destination{
		Name: "offsite", Kind: backup.KindS3, Purpose: backup.PurposeData, Endpoint: "https://s3.example.com", Region: "eu-1", Bucket: "offsite-backups",
		AccessKeyID: "AKID", Secret: iam.SealedSecret{KMSKeyID: "k", WrappedKey: []byte{1}, Nonce: []byte{2}, Ciphertext: []byte{3}},
	}
	s3First, err := repos.Open(ctx, remote)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := repos.Open(ctx, remote); again != s3First {
		t.Error("an unchanged s3 destination was made again")
	}
	changed := remote
	changed.Secret.Ciphertext = []byte{4}
	if again, _ := repos.Open(ctx, changed); again == s3First {
		t.Error("an s3 destination whose secret changed kept its repository")
	}
	if !sameS3Destination(remote, remote) || sameS3Destination(remote, changed) {
		t.Error("sameS3Destination")
	}
	if err := repos.Close(); err != nil {
		t.Fatal(err)
	}
	if len(repos.opened) != 0 || len(repos.remote) != 0 {
		t.Error("Close kept what was opened")
	}
	for _, d := range []backup.Destination{vault, remote} {
		if _, err := repos.Open(ctx, d); !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("%s opened after Close: %v", d.Name, err)
		}
	}
	if len(repos.opened) != 0 || len(repos.remote) != 0 {
		t.Error("something was opened after Close, and is never closed")
	}
}

// TestTheServedNodeBacksUpAndRestores is the binary test of PLAN BQ.21: a
// standalone node started as the binary starts it (runServer), with a
// directory declared by --backup-dir, is given a destination and a plan
// through its management API over HTTP with the root API key; the plan's
// backup is run by the node's own scheduler, then restored into a new
// bucket, from which the object is read back through the S3 API with
// SigV4.
func TestTheServedNodeBacksUpAndRestores(t *testing.T) {
	t.Parallel()
	vault, conf := t.TempDir(), t.TempDir()
	call, s3Addr, root, stop := servedNodeWith(t, func(cfg *serverConfig) {
		cfg.BackupDirs = []string{"vault=" + vault, "conf=" + conf}
		cfg.backupInterval = 100 * time.Millisecond
	})
	defer stop()

	must := func(want int, method, path, body string) string {
		t.Helper()
		status, answer := call(method, "/api/v1"+path, root, body)
		if status != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, status, answer, want)
		}
		return answer
	}
	field := func(answer, name string) string {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal([]byte(answer), &fields); err != nil {
			t.Fatalf("%v: %s", err, answer)
		}
		value, _ := fields[name].(string)
		return value
	}
	// eventually polls path until its state is want.
	eventually := func(path, want string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			answer := must(http.StatusOK, http.MethodGet, path, "")
			state := field(answer, "state")
			if state == want {
				return
			}
			if state == "failed" || time.Now().After(deadline) {
				t.Fatalf("%s = %s, want state %s", path, answer, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	made := must(http.StatusOK, http.MethodPut, "/backup/destinations/vault", `{"kind":"filesystem","purpose":"data","dir":"vault"}`)
	if field(made, "recovery_key") == "" {
		t.Fatalf("a new destination came without its recovery key: %s", made)
	}
	must(http.StatusOK, http.MethodPut, "/backup/destinations/conf", `{"kind":"filesystem","purpose":"config","dir":"conf"}`)
	must(http.StatusOK, http.MethodPut, "/backup/plans/nightly", `{"data_destination":"vault","config_destination":"conf"}`)
	must(http.StatusCreated, http.MethodPost, "/buckets", `{"name":"photos"}`)
	must(http.StatusOK, http.MethodPut, "/buckets/photos/object?key=a", "alpha")

	id := field(must(http.StatusAccepted, http.MethodPost, "/backup/plans/nightly/run", "{}"), "id")
	eventually("/backups/"+id, "succeeded")
	restore := field(must(http.StatusAccepted, http.MethodPost, "/restores",
		`{"kind":"data","backup":"`+id+`","mode":"current","selections":[{"bucket":"photos","target":"photos-copy"}]}`), "id")
	eventually("/restores/"+restore, "done")

	keyID, secret, _ := strings.Cut(root, ":")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+s3Addr+"/photos-copy/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	const emptyPayload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	req.Header.Set("X-Amz-Content-Sha256", emptyPayload)
	if err := v4.NewSigner().SignHTTP(t.Context(), aws.Credentials{AccessKeyID: keyID, SecretAccessKey: secret}, req, emptyPayload, "s3", s3api.DefaultRegion, time.Now()); err != nil {
		t.Fatal(err)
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
	if resp.StatusCode != http.StatusOK || string(body) != "alpha" {
		t.Errorf("GET /photos-copy/a through S3 = %d %q, want 200 and the object", resp.StatusCode, body)
	}
}
