package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// cliEnv is the environment of the client: the endpoint, the API key and
// the CA of a TLS server.
type cliEnv struct {
	vars map[string]string
}

func (e cliEnv) get(name string) string { return e.vars[name] }

// newCLIEnv writes the API key's secret and the server's certificate into
// files and returns the client's environment for them.
func newCLIEnv(t *testing.T, server *httptest.Server, accessKeyID, secret string) cliEnv {
	t.Helper()
	dir := t.TempDir()
	secretFile, caFile := filepath.Join(dir, "secret"), filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return cliEnv{vars: map[string]string{
		envCLIEndpoint: server.URL, envCLIAccessKeyID: accessKeyID, envCLIKeyFile: secretFile, envCLICAFile: caFile,
	}}
}

// cli runs "cactusfs backup ..." and returns its code and output.
func cli(ctx context.Context, env cliEnv, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(ctx, append([]string{"backup"}, args...), &stdout, &stderr, env.get)
	return code, stdout.String(), stderr.String()
}

// TestCLISettingsRegistry: the client's settings are named as the
// exporter's are, have their own variables, read the secret from a file
// only, and are listed last in the documents.
func TestCLISettingsRegistry(t *testing.T) {
	t.Parallel()
	name := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	others := map[string]bool{}
	for _, spec := range append(serverSettings(), exportSettings()...) {
		others[spec.Env] = true
	}
	secretFiles := 0
	for _, spec := range cliSettings() {
		want := "CACTUSFS_CLI_" + strings.ToUpper(strings.ReplaceAll(spec.Name, "-", "_"))
		if !name.MatchString(spec.Name) || spec.Env != want || others[spec.Env] {
			t.Errorf("%s: variable %s, want %s and no other command's", spec.Name, spec.Env, want)
		}
		if spec.Group != groupCLI || !spec.Flag || spec.Usage == "" || !spec.Kind.Valid() || !spec.Scope.Valid() || spec.Kind == cluster.SettingSecret {
			t.Errorf("%s: %+v", spec.Name, spec)
		}
		if spec.holdsSecret() {
			secretFiles++
		}
		var cfg cliConfig
		if _, ok := spec.bind(&settingTargets{cli: &cfg}).(*string); !ok {
			t.Errorf("%s is not kept in a string", spec.Name)
		}
	}
	if secretFiles != 1 {
		t.Errorf("%d settings hold a secret; want the one of secret-file", secretFiles)
	}
	if groups := documentedGroups(); groups[len(groups)-1] != cliSettingGroup() {
		t.Error("the client's heading is not the documents' last")
	}
}

// TestAdminEndpoint: an https origin, or http on loopback only.
func TestAdminEndpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://cactusfs.example:9001", "https://cactusfs.example:9001/api/v1"},
		{"https://cactusfs.example:9001/", "https://cactusfs.example:9001/api/v1"},
		{"http://127.0.0.1:9001", "http://127.0.0.1:9001/api/v1"},
		{"http://[::1]:9001", "http://[::1]:9001/api/v1"},
		{"http://localhost:9001", ""},
		{"http://127.0.0.1.example:9001", ""},
		{"http://cactusfs.example:9001", ""},
		{"ftp://cactusfs.example", ""},
		{"https://user:pw@cactusfs.example", ""},
		{"https://cactusfs.example/api/v1", ""},
		{"https://cactusfs.example?x=1", ""},
		{"cactusfs.example:9001", ""},
		{"", ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			got, err := adminEndpoint(tc.raw)
			if tc.want == "" {
				if err == nil {
					t.Errorf("adminEndpoint = %s, want refused", got)
				}
				return
			}
			if err != nil || got.String() != tc.want {
				t.Errorf("adminEndpoint = %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

// recorded is a request a fake admin API saw.
type recorded struct {
	method, path, query, auth, idempotency, body string
}

// fakeAdmin is an admin API that answers every request with the status,
// body and header it was made with, and records each request in its log.
type fakeAdmin struct {
	answer http.HandlerFunc
	log    *requestLog
}

// newFakeAdmin returns a fakeAdmin with an empty log. The answer is the
// fake's own text, never anything of a request.
func newFakeAdmin(status int, body string, header map[string]string) *fakeAdmin {
	log := &requestLog{}
	answer := func(w http.ResponseWriter, r *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		log.record(r)
	}
	return &fakeAdmin{answer: answer, log: log}
}

// requestLog is the requests a fake admin API saw.
type requestLog struct {
	mu   sync.Mutex
	seen []recorded
}

func (f *fakeAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) { f.answer(w, r) }

// record keeps what r asked.
func (l *requestLog) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, recorded{
		method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery, auth: r.Header.Get("Authorization"),
		idempotency: r.Header.Get("Idempotency-Key"), body: string(body),
	})
}

func (f *fakeAdmin) last() recorded {
	f.log.mu.Lock()
	defer f.log.mu.Unlock()
	if len(f.log.seen) == 0 {
		return recorded{}
	}
	return f.log.seen[len(f.log.seen)-1]
}

// TestBackupCLIRequests: each action is the request the API defines, with
// the API key as a bearer credential, an Idempotency-Key on a change, and
// a body or query only from the flags that make one.
func TestBackupCLIRequests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	body, keyFile := filepath.Join(dir, "body.json"), filepath.Join(dir, "recovery")
	if err := os.WriteFile(body, []byte(`{"kind":"filesystem","purpose":"data","dir":"vault"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const recoveryKey = "CFSRK1-TEST-KEY-NOT-REAL"
	if err := os.WriteFile(keyFile, []byte(recoveryKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hexKey := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tc := range []struct {
		args                []string
		method, path, query string
		body                string
		change              bool
		idempotency         string
	}{
		{args: []string{"destinations", "list"}, method: "GET", path: "/api/v1/backup/destinations"},
		{args: []string{"destinations", "get", "vault"}, method: "GET", path: "/api/v1/backup/destinations/vault"},
		{args: []string{"destinations", "put", "vault", "--file", body}, method: "PUT", path: "/api/v1/backup/destinations/vault", body: `{"kind":"filesystem","purpose":"data","dir":"vault"}`, change: true},
		{args: []string{"destinations", "delete", "vault"}, method: "DELETE", path: "/api/v1/backup/destinations/vault", change: true},
		{args: []string{"destinations", "test", "vault"}, method: "POST", path: "/api/v1/backup/destinations/vault/test", change: true},
		{args: []string{"destinations", "import", "vault"}, method: "POST", path: "/api/v1/backup/destinations/vault/import", change: true},
		{args: []string{"destinations", "connect", "vault", "--recovery-key-file", keyFile}, method: "POST", path: "/api/v1/backup/destinations/vault/connect", body: `{"recovery_key":"` + recoveryKey + `"}`, change: true},
		{args: []string{"plans", "run", "nightly", "--idempotency-key", "nightly-once"}, method: "POST", path: "/api/v1/backup/plans/nightly/run", change: true, idempotency: "nightly-once"},
		{args: []string{"runs", "list", "--plan", "nightly", "--state", "failed"}, method: "GET", path: "/api/v1/backups", query: "plan=nightly&state=failed"},
		{args: []string{"runs", "verify", "0123", "--mode", "full"}, method: "POST", path: "/api/v1/backups/0123/verify", body: `{"mode":"full"}`, change: true},
		{args: []string{"runs", "contents", "0123", "--bucket", "photos", "--limit", "10"}, method: "GET", path: "/api/v1/backups/0123/contents", query: "bucket=photos&limit=10"},
		{args: []string{"restores", "start", "--file", body}, method: "POST", path: "/api/v1/restores", body: `{"kind":"filesystem","purpose":"data","dir":"vault"}`, change: true},
		{args: []string{"restores", "cancel", "a/b"}, method: "POST", path: "/api/v1/restores/a%2Fb/cancel", change: true},
	} {
		t.Run(strings.Join(tc.args[:2], " "), func(t *testing.T) {
			t.Parallel()
			api := newFakeAdmin(http.StatusOK, `{"ok":true}`, nil)
			server := httptest.NewTLSServer(api)
			defer server.Close()
			env := newCLIEnv(t, server, "AKIDCLI", "cli-secret")
			code, stdout, stderr := cli(t.Context(), env, tc.args...)
			if code != exitOK {
				t.Fatalf("code %d: %s", code, stderr)
			}
			got := api.last()
			if got.method != tc.method || got.path != tc.path || got.query != tc.query || got.body != tc.body {
				t.Errorf("the request = %+v, want %s %s ?%s %s", got, tc.method, tc.path, tc.query, tc.body)
			}
			if got.auth != "Bearer AKIDCLI:cli-secret" {
				t.Errorf("Authorization %q", got.auth)
			}
			switch {
			case tc.idempotency != "" && got.idempotency != tc.idempotency:
				t.Errorf("Idempotency-Key %q, want %q", got.idempotency, tc.idempotency)
			case tc.idempotency == "" && tc.change && !hexKey.MatchString(got.idempotency):
				t.Errorf("Idempotency-Key %q, want a random one", got.idempotency)
			case !tc.change && got.idempotency != "":
				t.Errorf("a read carries Idempotency-Key %q", got.idempotency)
			}
			if !strings.Contains(stdout, `"ok": true`) {
				t.Errorf("the answer printed = %q", stdout)
			}
			if strings.Contains(stdout+stderr, recoveryKey) || strings.Contains(stdout+stderr, "cli-secret") {
				t.Error("a secret was printed")
			}
		})
	}
}

// TestBackupCLIRefusals: a problem, a redirect (not followed: the
// credential goes nowhere else), a usage error, a missing setting or file.
func TestBackupCLIRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		header map[string]string
		args   []string
		unset  string
		code   int
		says   string
	}{
		{name: "a problem", status: 404, body: `{"type":"about:blank","title":"Not Found","status":404,"code":"NotFound","detail":"no destination vault"}`, args: []string{"destinations", "get", "vault"}, code: exitError, says: "404 NotFound: no destination vault"},
		{name: "a problem with control characters", status: 400, body: `{"title":"Bad","status":400,"code":"Bad\u001b[31mCode","detail":"\u001b[2Jcleared\u0007\r\nforged line"}`, args: []string{"destinations", "get", "vault"}, code: exitError, says: "400 Bad[31mCode: [2Jclearedforged line"},
		{name: "a redirect", status: 302, header: map[string]string{"Location": "https://elsewhere.example/"}, args: []string{"destinations", "list"}, code: exitError, says: "answered 302"},
		{name: "an unknown action", status: 200, args: []string{"destinations", "rename", "a"}, code: exitUsage, says: "unknown action"},
		{name: "too many arguments", status: 200, args: []string{"destinations", "list", "x"}, code: exitUsage, says: "want 0 argument(s)"},
		{name: "no body file", status: 200, args: []string{"plans", "put", "nightly"}, code: exitUsage, says: "--file is required"},
		{name: "a bad mode", status: 200, args: []string{"runs", "verify", "x", "--mode", "deep"}, code: exitUsage, says: "--mode"},
		{name: "no endpoint", status: 200, args: []string{"destinations", "list"}, unset: envCLIEndpoint, code: exitUsage, says: "--endpoint required"},
		{name: "no secret file", status: 200, args: []string{"destinations", "list"}, unset: envCLIKeyFile, code: exitUsage, says: "--secret-file required"},
		{name: "no recovery key file", status: 200, args: []string{"destinations", "connect", "vault"}, code: exitUsage, says: "--recovery-key-file is required"},
		{name: "an unknown group", status: 200, args: []string{"vaults", "list"}, code: exitUsage, says: "unknown command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := newFakeAdmin(tc.status, tc.body, tc.header)
			server := httptest.NewTLSServer(api)
			defer server.Close()
			env := newCLIEnv(t, server, "AKIDCLI", "cli-secret")
			if tc.unset != "" {
				delete(env.vars, tc.unset)
			}
			code, _, stderr := cli(t.Context(), env, tc.args...)
			if code != tc.code || !strings.Contains(stderr, tc.says) {
				t.Errorf("code %d, stderr %q; want %d and %q", code, stderr, tc.code, tc.says)
			}
			if strings.Contains(stderr, "cli-secret") {
				t.Error("the secret is in the error")
			}
			if strings.ContainsFunc(stderr, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }) {
				t.Errorf("stderr holds a control character: %q", stderr)
			}
		})
	}
}

// TestPrivateFiles: a file holding a secret - the API key's, a recovery
// key - is read only when neither its group nor others may read or write
// it (except on Windows, whose permissions are not these bits), and only
// when it is a regular file; what it holds is in no error.
func TestPrivateFiles(t *testing.T) {
	t.Parallel()
	const secret = "a-secret-not-real"
	for _, tc := range []struct {
		name string
		mode os.FileMode
		dir  bool
	}{
		{name: "0600", mode: 0o600},
		{name: "0400", mode: 0o400},
		{name: "0640, group may read", mode: 0o640},
		{name: "0620, group may write", mode: 0o620},
		{name: "0604, others may read", mode: 0o604},
		{name: "0644", mode: 0o644},
		{name: "a directory", mode: 0o700, dir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "key")
			if tc.dir {
				if err := os.Mkdir(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			refused := tc.dir || (runtime.GOOS != "windows" && tc.mode&0o077 != 0)
			got, err := readPrivateFile(path, 64, "--secret-file")
			if refused {
				if err == nil {
					t.Fatalf("readPrivateFile = %q, want refused", got)
				}
				if strings.Contains(err.Error(), secret) {
					t.Error("the secret is in the error")
				}
				return
			}
			if err != nil || strings.TrimSpace(string(got)) != secret {
				t.Errorf("readPrivateFile = %q, %v", got, err)
			}
		})
	}
	if runtime.GOOS == "windows" {
		return
	}
	// Through the commands: the API key's secret file and the recovery key
	// file, readable by others, are refused before any request.
	api := newFakeAdmin(http.StatusOK, `{}`, nil)
	server := httptest.NewTLSServer(api)
	defer server.Close()
	env := newCLIEnv(t, server, "AKIDCLI", "cli-secret")
	keyFile := filepath.Join(t.TempDir(), "recovery")
	if err := os.WriteFile(keyFile, []byte("CFSRK1-NOT-REAL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		file string
		mode os.FileMode
		args []string
		code int
	}{
		// One code for a loose file of a secret, whichever command reads it.
		{"a secret file others may read", env.vars[envCLIKeyFile], 0o644, []string{"destinations", "list"}, exitCannotRead},
		{"a recovery key file the group may read", keyFile, 0o640, []string{"inspect", "--dir", t.TempDir(), "--recovery-key-file", keyFile}, exitCannotRead},
		{"a recovery key file others may read, to connect", keyFile, 0o604, []string{"destinations", "connect", "vault", "--recovery-key-file", keyFile}, exitCannotRead},
	} {
		if err := os.Chmod(tc.file, tc.mode); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := cli(t.Context(), env, tc.args...); code != tc.code || !strings.Contains(stderr, "chmod 600") {
			t.Errorf("%s = %d: %s", tc.name, code, stderr)
		}
	}
	if err := os.Chmod(env.vars[envCLIKeyFile], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.vars[envCLIKeyFile], []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := cli(t.Context(), env, "destinations", "list"); code != exitCannotRead || !strings.Contains(stderr, "holds nothing") {
		t.Errorf("a secret file that holds nothing = %d: %s", code, stderr)
	}
	if got := api.last(); got.method != "" {
		t.Errorf("a request reached the server: %+v", got)
	}
}

// TestPrivateFileIsLookedAtBeforeItIsRead: a FIFO in place of a file of a
// secret is refused at once: it is opened without waiting for a writer.
func TestPrivateFileIsLookedAtBeforeItIsRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "key")
	if runtime.GOOS == "windows" {
		// No FIFO in Windows's filesystem: nothing to open in its place.
		return
	}
	if err := makeFIFO(path); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readPrivateFile(path, 64, "--recovery-key-file")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || exitFor(err) != exitCannotRead {
			t.Errorf("readPrivateFile of a FIFO = %v, want refused as not a regular file", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("readPrivateFile of a FIFO is still waiting after 10s")
	}
}

// TestOfflineExitCodes: 2 for a flag missing or wrong, found before
// anything is opened; 3 when the key file cannot be read or the repository
// opened or listed.
// (1, a verification that failed, is TestBackupCLIAgainstANode's.)
func TestOfflineExitCodes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "recovery")
	if err := os.WriteFile(keyFile, []byte("CFSRK1-NOT-REAL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	missing := filepath.Join(dir, "nowhere")
	for _, tc := range []struct {
		name string
		args []string
		code int
		says string
	}{
		{"inspect without --dir", []string{"inspect", "--recovery-key-file", keyFile}, exitUsage, "--dir is required"},
		{"verify without --dir", []string{"verify", "--offline", "--recovery-key-file", keyFile}, exitUsage, "--dir is required"},
		{"inspect without a key file", []string{"inspect", "--dir", empty}, exitUsage, "--recovery-key-file is required"},
		{"verify without a key file", []string{"verify", "--offline", "--dir", empty}, exitUsage, "--recovery-key-file is required"},
		{"a bad mode", []string{"verify", "--offline", "--dir", missing, "--recovery-key-file", missing, "--mode", "deep"}, exitUsage, `--mode "deep"`},
		{"a backup ID that is not one", []string{"verify", "--offline", "--dir", missing, "--recovery-key-file", missing, "--backup", "../nightly"}, exitUsage, `--backup "../nightly"`},
		{"an argument", []string{"inspect", "--dir", empty, "--recovery-key-file", keyFile, "extra"}, exitUsage, "unexpected argument"},
		{"no such directory", []string{"inspect", "--dir", missing, "--recovery-key-file", keyFile}, exitCannotRead, "--dir"},
		{"no such key file", []string{"verify", "--offline", "--dir", empty, "--recovery-key-file", missing}, exitCannotRead, "--recovery-key-file"},
		{"no repository in the directory", []string{"inspect", "--dir", empty, "--recovery-key-file", keyFile}, exitCannotRead, ""},
		{"verify, no repository in the directory", []string{"verify", "--offline", "--dir", empty, "--recovery-key-file", keyFile}, exitCannotRead, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, _, stderr := cli(t.Context(), cliEnv{vars: map[string]string{}}, tc.args...)
			if code != tc.code || !strings.Contains(stderr, tc.says) {
				t.Errorf("code %d, stderr %q; want %d and %q", code, stderr, tc.code, tc.says)
			}
		})
	}
}

// TestBackupCLIRefusesAServerWithoutTheCA: the server's certificate is
// verified; one the CA file does not sign is refused before any request.
func TestBackupCLIRefusesAServerWithoutTheCA(t *testing.T) {
	t.Parallel()
	api := newFakeAdmin(http.StatusOK, `{}`, nil)
	server := httptest.NewUnstartedServer(api)
	// The handshake the client refuses is not this test's output.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	env := newCLIEnv(t, server, "AKIDCLI", "cli-secret")
	// A CA of its own, which did not sign the server's certificate.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.vars[envCLICAFile], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := cli(t.Context(), env, "destinations", "list"); code != exitError || !strings.Contains(stderr, "certificate") {
		t.Errorf("code %d, stderr %q", code, stderr)
	}
	if got := api.last(); got.method != "" {
		t.Errorf("a request reached the server: %+v", got)
	}
}

// TestBackupCLIAgainstANode: the client drives a standalone node through
// its admin API over TLS - a destination, a plan, a backup, its
// verification and a restore - and then reads the repository offline from
// its directory with the recovery key the client was shown once: inspected,
// verified fully, and found corrupt once a chunk is changed.
func TestBackupCLIAgainstANode(t *testing.T) {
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
	server := httptest.NewTLSServer(handler)
	defer server.Close()
	credentials := shownCredentials(t, notice.String())
	env := newCLIEnv(t, server, credentials.AccessKeyID, credentials.SecretKey)
	files := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(files, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ok := func(args ...string) map[string]any {
		t.Helper()
		code, stdout, stderr := cli(ctx, env, args...)
		if code != exitOK {
			t.Fatalf("%v = %d: %s", args, code, stderr)
		}
		out := map[string]any{}
		if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
			if err := json.Unmarshal([]byte(stdout), &out); err != nil {
				t.Fatalf("%v: %v", args, err)
			}
		}
		return out
	}
	pass := func() {
		t.Helper()
		if err := n.backupScheduler.Pass(ctx); err != nil {
			t.Fatalf("a pass of the scheduler: %v", err)
		}
		n.backupScheduler.Wait()
	}
	direct := func(method, target, contentType, body string, want int) {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, method, adminapi.BasePath+target, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+credentials.AccessKeyID+":"+credentials.SecretKey)
		request.Header.Set("Content-Type", contentType)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		if answer.Code != want {
			t.Fatalf("%s %s = %d: %s", method, target, answer.Code, answer.Body)
		}
	}

	made := ok("destinations", "put", "vault", "--file", write("vault.json", `{"kind":"filesystem","purpose":"data","dir":"vault"}`))
	recoveryKey, _ := made["recovery_key"].(string)
	if recoveryKey == "" {
		t.Fatalf("a new destination came without its recovery key: %v", made)
	}
	ok("destinations", "put", "conf", "--file", write("conf.json", `{"kind":"filesystem","purpose":"config","dir":"conf"}`))
	if probe := ok("destinations", "test", "vault"); probe["ok"] != true {
		t.Errorf("the test of the destination = %v", probe)
	}
	ok("plans", "put", "nightly", "--file", write("plan.json", `{"data_destination":"vault","config_destination":"conf"}`))
	direct("POST", "/buckets", "application/json", `{"name":"photos"}`, http.StatusCreated)
	direct("PUT", "/buckets/photos/object?key=a", "application/octet-stream", "alpha", http.StatusOK)
	started := ok("plans", "run", "nightly")
	id, _ := started["id"].(string)
	pass()
	if got := ok("runs", "get", id); got["state"] != "succeeded" {
		t.Fatalf("the backup = %v", got)
	}
	ok("runs", "list", "--plan", "nightly")
	ok("runs", "contents", id, "--bucket", "photos")
	ok("runs", "verify", id, "--mode", "full")
	restore := ok("restores", "start", "--file", write("restore.json",
		`{"kind":"data","backup":"`+id+`","mode":"current","selections":[{"bucket":"photos","target":"photos-copy"}]}`))
	restoreID, _ := restore["id"].(string)
	pass()
	if got := ok("restores", "get", restoreID); got["state"] != "done" {
		t.Fatalf("the restore = %v", got)
	}
	if code, _, stderr := cli(ctx, env, "destinations", "get", "nowhere"); code != exitError || !strings.Contains(stderr, "404") {
		t.Errorf("an unknown destination = %d: %s", code, stderr)
	}

	// Offline, from the directory alone.
	keyFile := write("recovery", recoveryKey+"\n")
	code, stdout, stderr := cli(ctx, env, "inspect", "--dir", vault, "--recovery-key-file", keyFile)
	if code != exitOK || !strings.Contains(stdout, id) || !strings.Contains(stdout, "nightly") {
		t.Fatalf("inspect = %d: %s %s", code, stdout, stderr)
	}
	code, stdout, stderr = cli(ctx, env, "verify", "--offline", "--dir", vault, "--recovery-key-file", keyFile, "--mode", "full", "--json")
	var verified []map[string]any
	if code != exitOK || json.Unmarshal([]byte(stdout), &verified) != nil || len(verified) != 1 || verified[0]["ID"] != id {
		t.Fatalf("verify --offline = %d: %s %s", code, stdout, stderr)
	}
	if code, _, stderr := cli(ctx, env, "verify", "--dir", vault, "--recovery-key-file", keyFile); code != exitUsage || !strings.Contains(stderr, "--offline is required") {
		t.Errorf("verify without --offline = %d: %s", code, stderr)
	}
	if code, _, _ := cli(ctx, env, "inspect", "--dir", vault, "--recovery-key-file", write("wrong", "CFSRK1-AAAA\n")); code != exitCannotRead {
		t.Errorf("inspect with a wrong key = %d", code)
	}
	offlineNeverWrites(ctx, t, env, vault, keyFile, id)
	// A chunk changed is found by a full verification.
	place, err := os.OpenRoot(vault)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = place.Close() }()
	chunk := ""
	_ = fs.WalkDir(place.FS(), "cactusfs-backup-v1/chunks", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && chunk == "" {
			chunk = name
		}
		return nil
	})
	if chunk == "" {
		t.Fatal("no chunk in the repository")
	}
	if err := place.Chmod(chunk, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := place.ReadFile(chunk)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := place.WriteFile(chunk, data, 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = cli(ctx, env, "verify", "--offline", "--dir", vault, "--recovery-key-file", keyFile, "--mode", "full")
	if code != exitError || !strings.Contains(stdout, "failed: corrupt") {
		t.Errorf("verify --offline of a changed chunk = %d: %s", code, stdout)
	}
	logs.mu.Lock()
	logged := logs.buf.String()
	logs.mu.Unlock()
	if strings.Contains(logged, recoveryKey) {
		t.Error("the recovery key is in the log")
	}
}

// TestBackupFreshnessIsReused: a reading of the freshness of backups is
// shown again for backupFreshnessReuse, then read anew; one that failed is
// not kept, and says it cannot say.
func TestBackupFreshnessIsReused(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	reads, fail := 0, false
	var logs bytes.Buffer
	g := &backupFreshnessGauges{
		read: func(context.Context) (backup.Freshness, error) {
			reads++
			if fail {
				return backup.Freshness{}, errors.New("the store cannot say")
			}
			return backup.Freshness{ScheduledPlans: reads}, nil
		},
		now:    func() time.Time { return now },
		logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	// A reading that fails is logged the first time, then at most every
	// backupFreshnessLogEvery while they go on; one that succeeds starts
	// that again.
	for _, step := range []struct {
		advance time.Duration
		fail    bool
		plans   int
		known   bool
		reads   int
		logged  int
	}{
		{0, false, 1, true, 1, 0},
		{backupFreshnessReuse - time.Second, false, 1, true, 1, 0},
		{time.Second, false, 2, true, 2, 0},
		{backupFreshnessReuse, true, 0, false, 3, 1},
		{0, true, 0, false, 4, 1},
		{backupFreshnessLogEvery - time.Second, true, 0, false, 5, 1},
		{time.Second, true, 0, false, 6, 2},
		{0, false, 7, true, 7, 2},
		{backupFreshnessReuse, true, 0, false, 8, 3},
	} {
		now = now.Add(step.advance)
		fail = step.fail
		f, known := g.BackupFreshness()
		if f.ScheduledPlans != step.plans || known != step.known || reads != step.reads {
			t.Errorf("after %s: %+v, %v after %d reads; want %d plans, %v after %d", step.advance, f, known, reads, step.plans, step.known, step.reads)
		}
		if got := strings.Count(logs.String(), "the freshness of backups could not be read"); got != step.logged {
			t.Errorf("after read %d: logged %d times, want %d", reads, got, step.logged)
		}
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), "the store cannot say") {
		t.Errorf("the log says %s", logs.String())
	}
}

// offlineNeverWrites: inspect and verify --offline read a repository and
// write nothing to it - on a copy made read-only (not on Windows, whose
// permissions are not these bits), and compared file by file before and
// after - and an oversized manifest, or one that is a link out of the
// directory, is reported unreadable without being read.
func offlineNeverWrites(ctx context.Context, t *testing.T, env cliEnv, vault, keyFile, id string) {
	t.Helper()
	ro := copyTree(t, vault)
	if runtime.GOOS != "windows" {
		setTreeMode(t, ro, 0o500, 0o400)
		t.Cleanup(func() { setTreeMode(t, ro, 0o700, 0o600) })
	}
	before := snapshotTree(t, ro)
	if code, stdout, stderr := cli(ctx, env, "inspect", "--dir", ro, "--recovery-key-file", keyFile); code != exitOK || !strings.Contains(stdout, id) {
		t.Errorf("inspect of a read-only copy = %d: %s %s", code, stdout, stderr)
	}
	if code, stdout, stderr := cli(ctx, env, "verify", "--offline", "--dir", ro, "--recovery-key-file", keyFile, "--mode", "full"); code != exitOK {
		t.Errorf("verify --offline of a read-only copy = %d: %s %s", code, stdout, stderr)
	}
	if after := snapshotTree(t, ro); !maps.Equal(before, after) {
		t.Errorf("the offline commands changed the repository:\nbefore %v\nafter  %v", before, after)
	}

	manifestOf := func(dir string) string {
		t.Helper()
		var found string
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Base(filepath.Dir(path)) == repo.ManifestDir {
				found = path
			}
			return nil
		})
		if found == "" {
			t.Fatal("no manifest in the repository")
		}
		return found
	}
	// A manifest larger than a manifest may be: refused by its size, never read.
	big := copyTree(t, vault)
	manifest := manifestOf(big)
	if err := os.Truncate(manifest, repo.MaxManifestBytes*2); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := cli(ctx, env, "inspect", "--dir", big, "--recovery-key-file", keyFile); code != exitOK || !strings.Contains(stdout, "unreadable manifest: "+id) {
		t.Errorf("inspect with an oversized manifest = %d: %s %s", code, stdout, stderr)
	}
	if runtime.GOOS == "windows" {
		return
	}
	// A manifest that is a link to a file outside the directory: not followed.
	linked := copyTree(t, vault)
	manifest = manifestOf(linked)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("OUTSIDE-THE-REPOSITORY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, manifest); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := cli(ctx, env, "inspect", "--dir", linked, "--recovery-key-file", keyFile)
	if code == exitOK && strings.Contains(stdout, id) && !strings.Contains(stdout, "unreadable manifest: "+id) {
		t.Errorf("inspect followed a link out of the directory: %s", stdout)
	}
	if strings.Contains(stdout+stderr, "OUTSIDE") {
		t.Errorf("inspect printed what is outside the directory: %s %s", stdout, stderr)
	}
}

// copyTree copies a directory of regular files into a new one.
func copyTree(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// snapshotTree is every entry of a directory: its mode, size, time and
// the SHA-256 of a file's bytes.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	out := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			data, err := root.ReadFile(path)
			if err != nil {
				return err
			}
			entry += fmt.Sprintf(" %x", sha256.Sum256(data))
		}
		out[path] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// setTreeMode gives every directory below dir, dir included, one mode and
// every file another: files first, so that a directory made read-only is
// not entered again.
func setTreeMode(t *testing.T, dir string, dirs, files os.FileMode) {
	t.Helper()
	var all []string
	_ = filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err == nil {
			all = append(all, path)
		}
		return nil
	})
	if dirs&0o200 != 0 {
		// Opening up: the directories first, from the top, so that what is
		// below can be reached.
		for _, path := range all {
			if info, err := os.Lstat(path); err == nil && info.IsDir() {
				_ = os.Chmod(path, dirs)
			}
		}
	}
	for i := len(all) - 1; i >= 0; i-- {
		info, err := os.Lstat(all[i])
		if err != nil {
			t.Fatal(err)
		}
		mode := files
		if info.IsDir() {
			mode = dirs
		}
		if err := os.Chmod(all[i], mode); err != nil {
			t.Fatal(err)
		}
	}
}
