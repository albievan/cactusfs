package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// exportEnv is the environment of an exporter that has everything it needs.
func exportEnv(t *testing.T, over map[string]string) func(string) string {
	t.Helper()
	env := map[string]string{
		envExportEndpoint: "https://cactusfs.example:9000", envExportBucket: "staging", envExportTo: t.TempDir(),
		envExportAccessKeyID: "AKEXPORTER", envExportKeyFile: filepath.Join(t.TempDir(), "secret"),
	}
	for name, value := range over {
		env[name] = value
	}
	return envMap(env)
}

// TestExportSubcommandSettings (PLAN AS.11): each setting has its default,
// then its variable, then its flag; what the exporter cannot work with is a
// mistake of the command line, named, and never the secret.
func TestExportSubcommandSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		env     map[string]string
		args    []string
		wantErr string
		check   func(t *testing.T, cfg exportConfig)
	}{
		{
			name: "the defaults",
			check: func(t *testing.T, cfg exportConfig) {
				if cfg.Interval != defaultExportInterval || cfg.Listen != defaultExportListen || cfg.Region != "us-east-1" || cfg.LogLevel.String() != "INFO" || cfg.Prefix != "" {
					t.Errorf("defaults: %+v", cfg)
				}
			},
		},
		{
			name: "a variable, and a flag that wins over it",
			env:  map[string]string{envExportPrefix: "from-env/", envExportInterval: "5m", envExportLogLevel: "debug"},
			args: []string{"--prefix", "from-flag/", "--listen", "[::1]:9100"},
			check: func(t *testing.T, cfg exportConfig) {
				if cfg.Prefix != "from-flag/" || cfg.Interval != 5*time.Minute || cfg.Listen != "[::1]:9100" || cfg.LogLevel.String() != "DEBUG" {
					t.Errorf("got %+v", cfg)
				}
			},
		},
		{name: "one pass", args: []string{"--interval", "0"}, check: func(t *testing.T, cfg exportConfig) {
			if cfg.Interval != 0 {
				t.Errorf("interval %s", cfg.Interval)
			}
		}},
		{name: "no listener", args: []string{"--listen", ""}, check: func(t *testing.T, cfg exportConfig) {
			if cfg.Listen != "" {
				t.Errorf("listen %q", cfg.Listen)
			}
		}},
		{
			name: "what is required", env: map[string]string{envExportBucket: "", envExportKeyFile: "", envExportEndpoint: ""},
			wantErr: "--bucket, --endpoint, --secret-file required",
		},
		{name: "plain http", env: map[string]string{envExportEndpoint: "http://cactusfs.example:9000"}, wantErr: "want an https origin"},
		{name: "a path in the endpoint", args: []string{"--endpoint", "https://cactusfs.example:9000/staging"}, wantErr: "want an https origin"},
		{
			name: "user information is not repeated", args: []string{"--endpoint", "https://user:hunter2@cactusfs.example:9000"},
			wantErr: "want an https origin",
			check:   nil,
		},
		{name: "a bucket that is no name", args: []string{"--bucket", "Not_A_Bucket"}, wantErr: "--bucket"},
		{name: "a prefix without its slash", args: []string{"--prefix", "export"}, wantErr: "--prefix"},
		{name: "a prefix from the root", args: []string{"--prefix", "/export/"}, wantErr: "--prefix"},
		{name: "an interval too short", args: []string{"--interval", "1s"}, wantErr: "--interval 1s"},
		{name: "a negative interval", args: []string{"--interval", "-1m"}, wantErr: "--interval"},
		{name: "a listener off loopback", args: []string{"--listen", "0.0.0.0:9004"}, wantErr: "loopback IP address only"},
		{name: "a listener by name", args: []string{"--listen", "localhost:9004"}, wantErr: "loopback IP address only"},
		{name: "a log level", args: []string{"--log-level", "loud"}, wantErr: `log level "loud"`},
		{name: "a stray argument", args: []string{"now"}, wantErr: `unexpected argument "now"`},
		{name: "an interval that is no duration", env: map[string]string{envExportInterval: "often"}, wantErr: envExportInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := parseExportSettings(tt.args, exportEnv(t, tt.env), io.Discard, true)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("the error repeats a credential: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseExportSettings: %v", err)
			}
			if tt.check != nil {
				tt.check(t, cfg)
			}
		})
	}

	// The secret has no flag and no variable: only the path of its file.
	if _, err := parseExportSettings([]string{"--secret", "x"}, exportEnv(t, nil), io.Discard, true); !errors.Is(err, errFlagParse) {
		t.Errorf("--secret = %v, want a mistake of the command line", err)
	}
	// The probe needs the listener alone.
	if _, err := parseExportSettings(nil, noEnv, io.Discard, false); err != nil {
		t.Errorf("the probe's settings: %v", err)
	}
	if _, err := parseExportSettings([]string{"--help"}, noEnv, io.Discard, true); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("--help = %v", err)
	}
}

// TestExportCommandExitCodes: the command line's mistakes are usage, help is
// no error, and the command is in the usage of the binary.
func TestExportCommandExitCodes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		args []string
		want int
		says string
	}{
		{args: []string{"export", "--help"}, want: exitOK, says: "Usage: cactusfs export"},
		{args: []string{"export", "--nope"}, want: exitUsage, says: "flag provided but not defined"},
		{args: []string{"export"}, want: exitUsage, says: "required"},
		{args: []string{"export", "probe", "--listen", ""}, want: exitError, says: "serves nothing to ask"},
		{args: []string{"export", "probe", "--listen", "127.0.0.1:1"}, want: exitError, says: "no answer"},
	} {
		var stdout, stderr bytes.Buffer
		if got := run(t.Context(), tt.args, &stdout, &stderr, noEnv); got != tt.want || !strings.Contains(stderr.String(), tt.says) {
			t.Errorf("%v = %d, stderr %q; want %d and %q", tt.args, got, stderr.String(), tt.want, tt.says)
		}
	}
	if !strings.Contains(usage, "\n  export ") {
		t.Error("the usage of cactusfs does not name the export command")
	}
}

// TestExportSettingsRegistry: the exporter's settings are declared as the
// server's are, each once, its variable CACTUSFS_EXPORT_ and its flag's name,
// under its own heading; what holds a secret is a file, without a default.
func TestExportSettingsRegistry(t *testing.T) {
	t.Parallel()
	name := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	seen := map[string]bool{}
	server := map[string]bool{}
	for _, spec := range serverSettings() {
		server[spec.Env] = true
	}
	secretFiles := 0
	for _, spec := range exportSettings() {
		if !name.MatchString(spec.Name) || seen[spec.Name] {
			t.Errorf("%q: a name of lowercase words, declared once", spec.Name)
		}
		seen[spec.Name] = true
		if want := "CACTUSFS_EXPORT_" + strings.ToUpper(strings.ReplaceAll(spec.Name, "-", "_")); spec.Env != want || server[spec.Env] {
			t.Errorf("%s: variable %s, want %s and none of the server's", spec.Name, spec.Env, want)
		}
		if spec.Group != groupExport || !spec.Flag || spec.Usage == "" || !spec.Kind.Valid() || !spec.Scope.Valid() {
			t.Errorf("%s: %+v", spec.Name, spec)
		}
		if spec.Kind == cluster.SettingSecret {
			t.Errorf("%s: a secret of the exporter is read from a file, never a variable", spec.Name)
		}
		if spec.holdsSecret() {
			secretFiles++
			if spec.Default != "" {
				t.Errorf("%s holds a secret and has a default", spec.Name)
			}
		}
		var cfg exportConfig
		switch spec.bind(&settingTargets{export: &cfg}).(type) {
		case *string, *time.Duration:
		default:
			t.Errorf("%s is kept in a %T", spec.Name, spec.bind(&settingTargets{export: &cfg}))
		}
	}
	if secretFiles != 1 || !seen["secret-file"] {
		t.Errorf("%d settings hold a secret; want the one of secret-file", secretFiles)
	}
	if groups := documentedGroups(); groups[len(settingGroups())] != exportSettingGroup() {
		t.Error("the exporter's heading does not follow the server's")
	}
}

// fakeStaging is a deployment's S3 API that answers the exporter's two
// requests for one bucket; it judges no signature (the reader's tests do
// that against the real handler) but requires one.
type fakeStaging struct {
	mu      sync.Mutex
	objects map[string]string
	etags   map[string]string
}

func (f *fakeStaging) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKEXPORTER/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.URL.Path == "/staging" {
		var b strings.Builder
		b.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated><EncodingType>url</EncodingType>`)
		for _, key := range []string{"export/a.jpg", "export/CON.jpg", "export/d/b.txt"} {
			if body, ok := f.objects[key]; ok {
				fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><ETag>"%s"</ETag></Contents>`, key, len(body), f.etags[key])
			}
		}
		b.WriteString(`</ListBucketResult>`)
		_, _ = io.WriteString(w, b.String())
		return
	}
	// The object is found by comparing the request's key with each held,
	// so what is written back is the fake's own text, never the request's.
	key := strings.TrimPrefix(r.URL.Path, "/staging/")
	body, ok := "", false
	for held, text := range f.objects {
		if held == key {
			key, body, ok = held, text, true
		}
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
		return
	}
	w.Header().Set("ETag", `"`+f.etags[key]+`"`)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	_, _ = io.WriteString(w, body)
}

// freeLoopbackAddr returns a loopback address with a port nothing listens
// on now.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// TestExportRuns: the command mirrors the bucket into the directory over
// https, verifying the server against --ca-file; a key that makes no
// portable path is not written; the listener answers /healthz, /readyz,
// /metrics and the probe; the log is JSON and holds no secret.
func TestExportRuns(t *testing.T) {
	t.Parallel()
	staging := &fakeStaging{
		objects: map[string]string{"export/a.jpg": "alpha", "export/CON.jpg": "device", "export/d/b.txt": "bravo"},
		etags: map[string]string{
			// The MD5 of each body.
			"export/a.jpg": "2c1743a391305fbf367df8e4f069f9f9", "export/CON.jpg": "913f9c49dcb544e2087cee284f4a00b7",
			"export/d/b.txt": "fd9ab41e47a9ef4f6477a8a000bf404f",
		},
	}
	server := httptest.NewTLSServer(staging)
	defer server.Close()
	dir := t.TempDir()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeTestFile(t, caFile, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	const secret = "s3cr3t-of-the-exporter"
	secretFile := filepath.Join(t.TempDir(), "secret")
	writeTestFile(t, secretFile, secret+"\n")
	to := filepath.Join(dir, "share")
	if err := os.Mkdir(to, 0o700); err != nil {
		t.Fatal(err)
	}
	listen := freeLoopbackAddr(t)
	env := envMap(map[string]string{
		envExportEndpoint: server.URL, envExportBucket: "staging", envExportPrefix: "export/", envExportTo: to,
		envExportAccessKeyID: "AKEXPORTER", envExportKeyFile: secretFile, envExportCAFile: caFile,
		envExportListen: listen, envExportInterval: "10s",
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"export"}, &stdout, &stderr, env) }()

	// The first pass writes what it can, each file verified by its entity
	// tag.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stdout.String(), "export pass") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if code := run(t.Context(), []string{"export", "probe"}, io.Discard, io.Discard, env); code != exitOK {
		t.Errorf("probe = %d", code)
	}
	for path, want := range map[string]int{"/healthz": http.StatusOK, "/metrics": http.StatusOK} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listen+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d", path, resp.StatusCode)
		}
		if path == "/metrics" && !strings.Contains(string(body), `cactusfs_export_files_total{outcome="refused"} 1`) {
			t.Errorf("/metrics does not count the refused key:\n%s", body)
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Errorf("export = %d, stderr %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the exporter did not stop with its context")
	}

	if _, err := os.Stat(filepath.Join(to, "CON.jpg")); err == nil {
		t.Error("a key Windows reserves was written")
	}
	for path, want := range map[string]string{"a.jpg": "alpha", "d/b.txt": "bravo"} {
		if got, err := fs.ReadFile(os.DirFS(to), path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
	logs := stdout.String()
	if strings.Contains(logs, secret) || strings.Contains(stderr.String(), secret) {
		t.Error("the secret is in the output")
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !strings.HasPrefix(line, "{") {
			t.Errorf("a log line that is no JSON: %q", line)
		}
	}
	if !strings.Contains(logs, `"msg":"exporting"`) || !strings.Contains(logs, `"refused":1`) {
		t.Errorf("the log does not tell the pass:\n%s", logs)
	}
}

// TestExportOnePass: with an interval of 0 the command passes once and exits
// with whether the pass failed: a listing refused is an error.
func TestExportOnePass(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	writeTestFile(t, caFile, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	secretFile := filepath.Join(t.TempDir(), "secret")
	writeTestFile(t, secretFile, "secret")
	env := map[string]string{
		envExportEndpoint: server.URL, envExportBucket: "staging", envExportTo: t.TempDir(),
		envExportAccessKeyID: "AKEXPORTER", envExportKeyFile: secretFile, envExportCAFile: caFile,
		envExportInterval: "0", envExportListen: "",
	}
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"export"}, io.Discard, &stderr, envMap(env)); code != exitError || !strings.Contains(stderr.String(), "access denied") {
		t.Errorf("one refused pass = %d, %q", code, stderr.String())
	}
	// What cannot be read before the first request is an error too.
	for name, value := range map[string]string{
		envExportKeyFile: filepath.Join(t.TempDir(), "missing"),
		envExportCAFile:  secretFile,
		envExportTo:      filepath.Join(t.TempDir(), "not-mounted"),
	} {
		changed := map[string]string{}
		for k, v := range env {
			changed[k] = v
		}
		changed[name] = value
		stderr.Reset()
		if code := run(t.Context(), []string{"export"}, io.Discard, &stderr, envMap(changed)); code != exitError {
			t.Errorf("%s=%s: exit %d, %q", name, value, code, stderr.String())
		}
	}
	empty := filepath.Join(t.TempDir(), "empty")
	writeTestFile(t, empty, "\n")
	env[envExportKeyFile] = empty
	stderr.Reset()
	if code := run(t.Context(), []string{"export"}, io.Discard, &stderr, envMap(env)); code != exitError || !strings.Contains(stderr.String(), "holds nothing") {
		t.Errorf("an empty secret file: %d, %q", code, stderr.String())
	}
}

// syncBuffer is a buffer two goroutines may use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
