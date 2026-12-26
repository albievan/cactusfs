package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// "cactusfs backup" (ADR-0058 item 16, PLAN BQ.22): a client of the admin
// API for destinations, plans, backups and restores, and two commands that
// read a repository offline - from a directory, with its recovery key -
// without the deployment. The client holds no key of the deployment's,
// only an API key; every decision is the server's. The offline commands
// only read: they never write, connect or sweep a repository.

// The variables of the admin API client. Each has a flag of the command,
// of the name without CACTUSFS_CLI_: CACTUSFS_CLI_ENDPOINT is --endpoint.
const (
	envCLIEndpoint    = "CACTUSFS_CLI_ENDPOINT"
	envCLIAccessKeyID = "CACTUSFS_CLI_ACCESS_KEY_ID"
	envCLIKeyFile     = "CACTUSFS_CLI_SECRET_FILE"
	envCLICAFile      = "CACTUSFS_CLI_CA_FILE"

	// groupCLI is the heading the client's settings are listed under.
	groupCLI = "cli"

	// cliTimeout bounds one request of the client.
	cliTimeout = time.Minute
	// maxCLIResponse bounds what the client reads of an answer, and
	// maxCLIRequest the body it reads from --file.
	maxCLIResponse = 16 << 20
	maxCLIRequest  = 1 << 20
	// maxRecoveryKeyFile bounds a recovery key file.
	maxRecoveryKeyFile = 4 << 10

	// exitCannotRead is the exit code of a command that could not read a
	// file of a secret - --secret-file or --recovery-key-file: missing,
	// unreadable, not a regular file, empty or readable by others - and of
	// an offline command that could not open or list the repository: the
	// directory, a key that does not open it. 1 is kept for a refusal of
	// the admin API and a verification that failed.
	exitCannotRead = 3
)

// cliConfig is the configuration of the admin API client.
type cliConfig struct {
	Endpoint, AccessKeyID, SecretFile, CAFile string
}

const backupUsage = `Usage: cactusfs backup <command> [flags] [arguments]

A client of the admin API for backups (ADR-0058), and two commands that
read a repository offline.

Admin API (an API key of its own: --access-key-id and --secret-file):
  destinations list | get NAME | put NAME --file F | delete NAME | test NAME
  destinations connect NAME --recovery-key-file F
  destinations import NAME     (after connect: register the backups found there; again while truncated)
  plans list | get NAME | put NAME --file F | delete NAME | run NAME
  runs list [--plan P] [--state S] | get ID | cancel ID
  runs verify ID [--mode quick|full]
  runs contents ID [--bucket B] [--prefix P] [--after A] [--limit N]
  restores list | get ID | start --file F | cancel ID

Each answer is printed as JSON. A body (--file) is the JSON the API reads
(BackupDestinationPut, BackupPlanPut, RestoreRequest). A change carries an
Idempotency-Key, random unless --idempotency-key names one, so that a
change repeated with the same key is made once. A backup is deleted from
the console, which asks the password of the session.

Offline (the repository's directory and its recovery key; nothing else):
  inspect --dir D --recovery-key-file F [--json]
  verify --offline --dir D --recovery-key-file F [--backup ID] [--mode quick|full] [--json]

--dir is the directory of a filesystem destination, as a node declares it
with --backup-dir; a repository at an s3 destination is read once copied
into a directory; the offline commands never write to it. A recovery key
is read from a file, never from a flag or a variable; like --secret-file,
the file must be readable by its owner alone (not on Windows). Without
the deployment's record, a repository that lost its newest backups cannot
be told from one that never had them (ADR-0058).

Exit codes: 0 done; 2 a usage error (a flag missing or wrong); 1 the
admin API refused or could not be reached, or an offline verification
failed; 3 a --secret-file or --recovery-key-file could not be read, holds
nothing or is not private (any command), or an offline command could not
open or list the repository.

Run "cactusfs backup <command> --help" for its flags.
`

// cliSettings returns the settings of the admin API client, in the order
// the documents list them.
func cliSettings() []settingSpec {
	plain, path := cluster.SettingPlain, cluster.SettingPath
	node := cluster.ScopeNode
	return []settingSpec{
		{
			Name: "endpoint", Env: envCLIEndpoint, Flag: true, Group: groupCLI, Kind: cluster.SettingURL, Scope: node,
			DefaultNote: "required",
			Usage:       "`URL` of the deployment's admin API, an https origin such as https://cactusfs.example:9001; http on loopback only",
			bind:        func(t *settingTargets) any { return &t.cli.Endpoint },
		},
		{
			Name: "access-key-id", Env: envCLIAccessKeyID, Flag: true, Group: groupCLI, Kind: plain, Scope: node,
			DefaultNote: "required",
			Usage:       "`ID` of the API key the client signs in with",
			bind:        func(t *settingTargets) any { return &t.cli.AccessKeyID },
		},
		{
			Name: "secret-file", Env: envCLIKeyFile, Flag: true, Group: groupCLI, Kind: cluster.SettingSecretFile, Scope: node,
			DefaultNote: "required",
			Usage:       "`path` of a file holding the secret of the API key",
			bind:        func(t *settingTargets) any { return &t.cli.SecretFile },
		},
		{
			Name: "ca-file", Env: envCLICAFile, Flag: true, Group: groupCLI, Kind: path, Scope: node,
			DefaultNote: "the system's CAs",
			Usage:       "`path` of a PEM file of the CA certificates the admin API's certificate is verified against; default the system's CAs",
			bind:        func(t *settingTargets) any { return &t.cli.CAFile },
		},
	}
}

// cliSettingGroup is the heading of the client's settings in the
// documents, after the exporter's.
func cliSettingGroup() settingGroup {
	return settingGroup{
		Name:  groupCLI,
		Title: `Admin API client: "cactusfs backup" (CACTUSFS_CLI_ENDPOINT is --endpoint)`,
	}
}

// runBackupCommand runs "cactusfs backup ...".
func runBackupCommand(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, backupUsage)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		_, _ = io.WriteString(stdout, backupUsage)
		return exitOK
	case "inspect":
		return runBackupInspect(ctx, args[1:], stdout, stderr)
	case "verify":
		return runBackupVerifyOffline(ctx, args[1:], stdout, stderr)
	case "destinations", "plans", "runs", "restores":
		if len(args) < 2 {
			_, _ = fmt.Fprintf(stderr, "cactusfs backup %s: name an action\n\n%s", args[0], backupUsage)
			return exitUsage
		}
		return runBackupAPI(ctx, args[0], args[1], args[2:], stdout, stderr, getenv)
	default:
		_, _ = fmt.Fprintf(stderr, "cactusfs backup: unknown command %q\n\n%s", args[0], backupUsage)
		return exitUsage
	}
}

// apiCall is one request of the admin API a command makes.
type apiCall struct {
	method, path string
	query        url.Values
	body         []byte
	// change says the request changes something: it carries an
	// Idempotency-Key.
	change bool
}

// apiAction is an action of a group of "cactusfs backup": how many
// arguments it takes, the flags it adds, and the call it makes.
type apiAction struct {
	args  int
	flags func(fs *flag.FlagSet) func() (apiCall, error)
	call  func(args []string) apiCall
}

// noFlags is an action that adds no flag.
func noFlags(*flag.FlagSet) func() (apiCall, error) { return nil }

// esc escapes one segment of a path.
func esc(s string) string { return url.PathEscape(s) }

// backupActions returns the actions of each group of "cactusfs backup".
func backupActions() map[string]map[string]apiAction {
	get := func(prefix string) apiAction {
		return apiAction{args: 1, flags: noFlags, call: func(a []string) apiCall { return apiCall{method: http.MethodGet, path: prefix + "/" + esc(a[0])} }}
	}
	list := func(path string) apiAction {
		return apiAction{flags: noFlags, call: func([]string) apiCall { return apiCall{method: http.MethodGet, path: path} }}
	}
	post := func(prefix, suffix string) apiAction {
		return apiAction{args: 1, flags: noFlags, call: func(a []string) apiCall {
			return apiCall{method: http.MethodPost, path: prefix + "/" + esc(a[0]) + suffix, change: true}
		}}
	}
	remove := func(prefix string) apiAction {
		return apiAction{args: 1, flags: noFlags, call: func(a []string) apiCall {
			return apiCall{method: http.MethodDelete, path: prefix + "/" + esc(a[0]), change: true}
		}}
	}
	put := func(prefix string) apiAction {
		return apiAction{args: 1, flags: bodyFlag, call: func(a []string) apiCall {
			return apiCall{method: http.MethodPut, path: prefix + "/" + esc(a[0]), change: true}
		}}
	}
	return map[string]map[string]apiAction{
		"destinations": {
			"list": list("/backup/destinations"), "get": get("/backup/destinations"), "put": put("/backup/destinations"),
			"delete": remove("/backup/destinations"), "test": post("/backup/destinations", "/test"),
			"import": post("/backup/destinations", "/import"),
			"connect": {args: 1, flags: connectFlags, call: func(a []string) apiCall {
				return apiCall{method: http.MethodPost, path: "/backup/destinations/" + esc(a[0]) + "/connect", change: true}
			}},
		},
		"plans": {
			"list": list("/backup/plans"), "get": get("/backup/plans"), "put": put("/backup/plans"),
			"delete": remove("/backup/plans"), "run": post("/backup/plans", "/run"),
		},
		"runs": {
			"list": {flags: queryFlags("plan", "state"), call: func([]string) apiCall { return apiCall{method: http.MethodGet, path: "/backups"} }},
			"get":  get("/backups"), "cancel": post("/backups", "/cancel"),
			"verify": {args: 1, flags: verifyFlags, call: func(a []string) apiCall {
				return apiCall{method: http.MethodPost, path: "/backups/" + esc(a[0]) + "/verify", change: true}
			}},
			"contents": {args: 1, flags: queryFlags("bucket", "prefix", "after", "limit"), call: func(a []string) apiCall {
				return apiCall{method: http.MethodGet, path: "/backups/" + esc(a[0]) + "/contents"}
			}},
		},
		"restores": {
			"list": list("/restores"), "get": get("/restores"), "cancel": post("/restores", "/cancel"),
			"start": {flags: bodyFlag, call: func([]string) apiCall {
				return apiCall{method: http.MethodPost, path: "/restores", change: true}
			}},
		},
	}
}

// bodyFlag adds --file, the JSON body of the request.
func bodyFlag(fs *flag.FlagSet) func() (apiCall, error) {
	file := fs.String("file", "", "`path` of the JSON body of the request")
	return func() (apiCall, error) {
		if *file == "" {
			return apiCall{}, errors.New("--file is required")
		}
		body, err := readSmallFile(*file, maxCLIRequest, "--file")
		if err != nil {
			return apiCall{}, err
		}
		if !json.Valid(body) {
			return apiCall{}, errors.New("--file holds no JSON document")
		}
		return apiCall{body: body}, nil
	}
}

// connectFlags adds --recovery-key-file; the key goes in the body, and in
// nothing printed.
func connectFlags(fs *flag.FlagSet) func() (apiCall, error) {
	file := fs.String("recovery-key-file", "", "`path` of a file holding the repository's recovery key")
	return func() (apiCall, error) {
		key, err := readRecoveryKey(*file)
		if err != nil {
			return apiCall{}, err
		}
		body, err := json.Marshal(map[string]string{"recovery_key": key})
		return apiCall{body: body}, err
	}
}

// verifyFlags adds --mode.
func verifyFlags(fs *flag.FlagSet) func() (apiCall, error) {
	mode := fs.String("mode", string(backup.VerifyQuick), "`mode` of the verification: quick or full")
	return func() (apiCall, error) {
		if !backup.VerifyMode(*mode).Valid() {
			return apiCall{}, fmt.Errorf("--mode %q: want quick or full", *mode)
		}
		body, err := json.Marshal(map[string]string{"mode": *mode})
		return apiCall{body: body}, err
	}
}

// queryFlags adds a flag for each parameter of the query; one left empty
// is not sent.
func queryFlags(names ...string) func(fs *flag.FlagSet) func() (apiCall, error) {
	return func(fs *flag.FlagSet) func() (apiCall, error) {
		values := make([]*string, len(names))
		for i, name := range names {
			values[i] = fs.String(name, "", "the `"+name+"` parameter of the query")
		}
		return func() (apiCall, error) {
			q := url.Values{}
			for i, name := range names {
				if *values[i] != "" {
					q.Set(name, *values[i])
				}
			}
			return apiCall{query: q}, nil
		}
	}
}

// runBackupAPI runs an action of a group against the admin API.
func runBackupAPI(ctx context.Context, group, action string, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	name := "cactusfs backup " + group + " " + action
	a, ok := backupActions()[group][action]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "cactusfs backup %s: unknown action %q\n\n%s", group, action, backupUsage)
		return exitUsage
	}
	var cfg cliConfig
	targets := settingTargets{cli: &cfg}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	for _, spec := range cliSettings() {
		if _, err := spec.declare(fs, &targets, getenv); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return exitUsage
		}
	}
	idempotency := fs.String("idempotency-key", "", "`key` the change carries as Idempotency-Key; random when empty")
	extra := a.flags(fs)
	if code, done := parseCommandFlags(fs, args); done {
		return code
	}
	if fs.NArg() != a.args {
		_, _ = fmt.Fprintf(stderr, "%s: want %d argument(s), got %d\n", name, a.args, fs.NArg())
		return exitUsage
	}
	call := a.call(fs.Args())
	if extra != nil {
		more, err := extra()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return exitFor(err)
		}
		call.body, call.query = more.body, more.query
	}
	client, err := newAdminClient(cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitFor(err)
	}
	defer client.close()
	if call.change {
		key := *idempotency
		if key == "" {
			key = randomIdempotencyKey()
		}
		client.idempotencyKey = key
	}
	answer, err := client.do(ctx, call)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitError
	}
	if group == "destinations" && bytes.Contains(answer, []byte(`"recovery_key"`)) {
		_, _ = fmt.Fprintln(stderr, "The recovery key below is shown once: keep it safe and apart from the destination.")
	}
	if len(answer) > 0 {
		var out bytes.Buffer
		if json.Indent(&out, answer, "", "  ") != nil {
			_, _ = fmt.Fprintf(stderr, "%s: the answer is not JSON\n", name)
			return exitError
		}
		out.WriteByte('\n')
		_, _ = stdout.Write(out.Bytes())
	}
	return exitOK
}

// parseCommandFlags parses the flags of a command, before and after its
// arguments; done says the command ends now, with code. The arguments are
// commandArgs.
func parseCommandFlags(fs *flag.FlagSet, args []string) (code int, done bool) {
	positional, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK, true
		}
		return exitUsage, true
	}
	// Parse once more with nothing but the arguments, so that fs.Args
	// names them.
	if err := fs.Parse(append([]string{"--"}, positional...)); err != nil {
		return exitUsage, true
	}
	return exitOK, false
}

// parseInterspersed parses flags wherever they are among the arguments,
// up to a "--", and returns the arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if len(args) > len(rest) && args[len(args)-len(rest)-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// randomIdempotencyKey is 32 random hex digits.
func randomIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// adminClient makes requests of the admin API with an API key as a bearer
// credential: https with TLS 1.3 - the admin API speaks it - (http on
// loopback only), no
// proxy, no redirect - the credential goes to the endpoint named and
// nowhere else.
type adminClient struct {
	base           *url.URL
	bearer         []byte
	http           *http.Client
	idempotencyKey string
}

// newAdminClient checks the configuration, reads the secret and makes the
// client. No error repeats the secret.
func newAdminClient(cfg cliConfig) (*adminClient, error) {
	var missing []string
	for flagName, value := range map[string]string{"--endpoint": cfg.Endpoint, "--access-key-id": cfg.AccessKeyID, "--secret-file": cfg.SecretFile} {
		if value == "" {
			missing = append(missing, flagName)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("%s required", strings.Join(missing, ", "))
	}
	base, err := adminEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	roots, err := loadExportRoots(cfg.CAFile)
	if err != nil {
		return nil, err
	}
	secret, err := readPrivateFile(cfg.SecretFile, maxRootSecretFile, "--secret-file")
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(secret)
	defer clear(secret)
	secret = trimmed
	if len(secret) == 0 {
		return nil, &privateFileError{err: errors.New("--secret-file holds nothing")}
	}
	bearer := make([]byte, 0, len("Bearer ")+len(cfg.AccessKeyID)+1+len(secret))
	bearer = append(append(append(append(bearer, "Bearer "...), cfg.AccessKeyID...), ':'), secret...)
	clear(secret)
	transport := &http.Transport{
		Proxy:             nil,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots},
		ForceAttemptHTTP2: true,
	}
	return &adminClient{
		base:   base,
		bearer: bearer,
		http: &http.Client{
			Transport: transport,
			Timeout:   cliTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// adminEndpoint reads the endpoint: an https origin, or an http one on a
// loopback IP literal (a development node's plaintext listener) - never a
// name such as localhost, which a resolver may send elsewhere.
func adminEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("--endpoint %q: want an origin such as https://cactusfs.example:9001", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("--endpoint %q: plain http only to a loopback address such as 127.0.0.1 or [::1]; use https", raw)
		}
	default:
		return nil, fmt.Errorf("--endpoint %q: want https", raw)
	}
	u.Path = "/api/v1"
	return u, nil
}

// close forgets the credential.
func (c *adminClient) close() {
	clear(c.bearer)
	c.http.CloseIdleConnections()
}

// apiProblem is what the API answers when it does not carry a request out
// (RFC 9457).
type apiProblem struct {
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Code   string `json:"code"`
}

// do makes a call and returns the body of a 2xx answer; any other is an
// error that says the status, the problem's code and its detail.
func (c *adminClient) do(ctx context.Context, call apiCall) ([]byte, error) {
	u := *c.base
	// call.path is escaped already, segment by segment.
	u.RawPath = c.base.Path + call.path
	path, err := url.PathUnescape(u.RawPath)
	if err != nil {
		return nil, fmt.Errorf("the request: %w", err)
	}
	u.Path = path
	if len(call.query) > 0 {
		u.RawQuery = call.query.Encode()
	}
	var body io.Reader = http.NoBody
	if call.body != nil {
		body = bytes.NewReader(call.body)
	}
	req, err := http.NewRequestWithContext(ctx, call.method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("the request: %w", err)
	}
	req.Header.Set("Authorization", string(c.bearer))
	req.Header.Set("Accept", "application/json")
	if call.method != http.MethodGet {
		// What the API reads is JSON, a body or none.
		req.Header.Set("Content-Type", "application/json")
	}
	if call.change && c.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", c.idempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("no answer from the admin API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCLIResponse+1))
	if err != nil {
		return nil, fmt.Errorf("the answer: %w", err)
	}
	if len(data) > maxCLIResponse {
		return nil, fmt.Errorf("the answer is larger than %d bytes", maxCLIResponse)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return data, nil
	}
	var p apiProblem
	if json.Unmarshal(data, &p) != nil || p.Code == "" {
		return nil, fmt.Errorf("the admin API answered %d", resp.StatusCode)
	}
	code := printableText(p.Code)
	if p.Detail != "" {
		return nil, fmt.Errorf("%d %s: %s", resp.StatusCode, code, printableText(p.Detail))
	}
	return nil, fmt.Errorf("%d %s: %s", resp.StatusCode, code, printableText(p.Title))
}

// printableText is the server's text without control characters, so that
// an answer cannot move the cursor or rewrite the terminal it is printed to.
func printableText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
}

// readSmallFile reads a file of at most limit bytes.
func readSmallFile(path string, limit int64, what string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("read %s: larger than %d bytes", what, limit)
	}
	return data, nil
}

// privateFileError is the error of a file of a secret that could not be
// read, holds nothing or is not private: every command exits
// exitCannotRead for it.
type privateFileError struct{ err error }

// Error implements error.
func (e *privateFileError) Error() string { return e.err.Error() }

// Unwrap returns the cause.
func (e *privateFileError) Unwrap() error { return e.err }

// exitFor is the exit code of an error of a command's flags or files:
// exitCannotRead for a file of a secret, otherwise exitUsage.
func exitFor(err error) int {
	var private *privateFileError
	if errors.As(err, &private) {
		return exitCannotRead
	}
	return exitUsage
}

// readPrivateFile reads a file of at most limit bytes that holds a secret:
// a regular file, which - except on Windows, whose permissions are not
// these bits - neither its group nor others may read or write. It is
// opened without waiting (privateOpenFlags: O_NONBLOCK except on Windows),
// so that a FIFO in its place does not hold the open, and then looked at
// through the open file (fstat), so that what is checked is what is read:
// anything but a regular file, or one others may read, is refused before a
// byte is read. What it holds is in no error, and every error is a
// privateFileError.
func readPrivateFile(path string, limit int64, what string) ([]byte, error) {
	data, err := readPrivate(path, limit, what)
	if err != nil {
		return nil, &privateFileError{err: err}
	}
	return data, nil
}

// readPrivate is readPrivateFile without the error's type.
func readPrivate(path string, limit int64, what string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	defer func() { _ = root.Close() }()
	// Opened without waiting (privateOpenFlags): a FIFO in its place
	// opens at once, and is refused by what the open file is.
	file, err := root.OpenFile(filepath.Base(path), privateOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	if err := checkPrivate(info, what); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	if int64(len(data)) > limit {
		clear(data)
		return nil, fmt.Errorf("read %s: larger than %d bytes", what, limit)
	}
	return data, nil
}

// checkPrivate refuses a file of a secret that is not a regular file, or -
// except on Windows - that its group or others may read or write.
func checkPrivate(info os.FileInfo, what string) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("read %s: not a regular file", what)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("read %s: its group or others may read or write it (mode %v); chmod 600 it", what, info.Mode().Perm())
	}
	return nil
}

// readRecoveryKey reads a recovery key from a file; the key is in no error.
func readRecoveryKey(path string) (string, error) {
	if path == "" {
		return "", errors.New("--recovery-key-file is required")
	}
	data, err := readPrivateFile(path, maxRecoveryKeyFile, "--recovery-key-file")
	if err != nil {
		return "", err
	}
	defer clear(data)
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", &privateFileError{err: errors.New("--recovery-key-file holds nothing")}
	}
	return key, nil
}

// offlineFlags are the flags of the offline commands.
type offlineFlags struct {
	dir, keyFile *string
	asJSON       *bool
}

func declareOfflineFlags(fs *flag.FlagSet) offlineFlags {
	return offlineFlags{
		dir:     fs.String("dir", "", "`directory` of the filesystem destination: the directory a node declares with --backup-dir"),
		keyFile: fs.String("recovery-key-file", "", "`path` of a file holding the repository's recovery key"),
		asJSON:  fs.Bool("json", false, "print JSON rather than a table"),
	}
}

// usage says what is missing from the flags, before anything is opened;
// nil when nothing is.
func (f offlineFlags) usage() error {
	switch {
	case *f.dir == "":
		return errors.New("--dir is required")
	case *f.keyFile == "":
		return errors.New("--recovery-key-file is required")
	}
	return nil
}

// openOffline opens the repository in the directory with the recovery key.
// The caller closes the directory with the returned function, which is
// never nil; on an error it is closed already.
func (f offlineFlags) openOffline(ctx context.Context) (*app.OfflineRepository, func(), error) {
	key, err := readRecoveryKey(*f.keyFile)
	if err != nil {
		return nil, func() {}, err
	}
	store, err := backupfs.Open(*f.dir)
	if err != nil {
		return nil, func() {}, fmt.Errorf("--dir: %w", err)
	}
	done := func() { _ = store.Close() }
	r, err := app.OpenOfflineRepository(ctx, store, key)
	if err != nil {
		done()
		return nil, func() {}, err
	}
	return r, done, nil
}

// runBackupInspect runs "cactusfs backup inspect".
func runBackupInspect(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const name = "cactusfs backup inspect"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := declareOfflineFlags(fs)
	if code, done := parseCommandFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return exitUsage
	}
	if err := f.usage(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitUsage
	}
	r, done, err := f.openOffline(ctx)
	defer done()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitCannotRead
	}
	got, err := r.Inspect(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitCannotRead
	}
	if *f.asJSON {
		return printJSON(stdout, stderr, name, got)
	}
	_, _ = fmt.Fprintf(stdout, "repository %s, %s, format %d, made %s\n", got.RepoID, got.Purpose, got.Format, got.CreatedAt.UTC().Format(time.RFC3339))
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SEQUENCE\tBACKUP\tPLAN\tCUT TIME\tVERSIONS\tBYTES")
	for _, b := range got.Backups {
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%d\n", b.Sequence, b.ID, b.Plan, b.CutTime.UTC().Format(time.RFC3339), b.Stats.Versions, b.Stats.Bytes)
	}
	_ = tw.Flush()
	for _, run := range got.Unreadable {
		_, _ = fmt.Fprintf(stdout, "unreadable manifest: %s\n", run)
	}
	return exitOK
}

// runBackupVerifyOffline runs "cactusfs backup verify --offline". It exits
// 1 when a backup fails its verification, 3 when the recovery key file
// cannot be read or the repository opened or listed, 2 for a flag missing
// or wrong - an ID that is not one included, before anything is opened.
func runBackupVerifyOffline(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const name = "cactusfs backup verify"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := declareOfflineFlags(fs)
	offline := fs.Bool("offline", false, "verify from the directory alone (required: an online verification is \"cactusfs backup runs verify\")")
	id := fs.String("backup", "", "`ID` of the backup to verify; every backup when empty")
	mode := fs.String("mode", string(backup.VerifyQuick), "`mode`: quick (every object there, of its size) or full (every object read and decrypted)")
	if code, done := parseCommandFlags(fs, args); done {
		return code
	}
	switch {
	case fs.NArg() != 0:
		_, _ = fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return exitUsage
	case !*offline:
		_, _ = fmt.Fprintf(stderr, "%s: --offline is required; a verification through the deployment is \"cactusfs backup runs verify ID\"\n", name)
		return exitUsage
	case !backup.VerifyMode(*mode).Valid():
		_, _ = fmt.Fprintf(stderr, "%s: --mode %q: want quick or full\n", name, *mode)
		return exitUsage
	case *id != "" && !backup.ValidID(*id):
		_, _ = fmt.Fprintf(stderr, "%s: --backup %q is not the ID of a backup\n", name, printableText(*id))
		return exitUsage
	}
	if err := f.usage(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitUsage
	}
	r, done, err := f.openOffline(ctx)
	defer done()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitCannotRead
	}
	got, err := r.Verify(ctx, *id, backup.VerifyMode(*mode))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitCannotRead
	}
	failed := slices.ContainsFunc(got, func(v app.OfflineVerification) bool { return v.Class != "" })
	if *f.asJSON {
		if code := printJSON(stdout, stderr, name, got); code != exitOK {
			return code
		}
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "BACKUP\tMODE\tCHAIN\tRESULT")
		for _, v := range got {
			result := "ok"
			if v.Class != "" {
				result = "failed: " + string(v.Class)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", v.ID, v.Mode, strconv.Itoa(v.Chain), result)
		}
		_ = tw.Flush()
	}
	if failed {
		return exitError
	}
	return exitOK
}

// printJSON prints v as indented JSON.
func printJSON(stdout, stderr io.Writer, name string, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitError
	}
	return exitOK
}
