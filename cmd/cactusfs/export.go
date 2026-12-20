package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/exportdir"
	"github.com/albievan/cactusfs/internal/adapters/health"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/s3client"
	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// "cactusfs export" (ADR-0050, PLAN AS.11): an S3 client of a deployment
// that mirrors a staging bucket into a directory the operator mounts. It is
// a command of the one binary, not a role of a node: it holds no drive, no
// metadata and no key of the deployment's, only an API key of its own.

// The variables of "cactusfs export". Each has a flag of the command, of
// the name without CACTUSFS_EXPORT_: CACTUSFS_EXPORT_TO is --to.
const (
	envExportEndpoint    = "CACTUSFS_EXPORT_ENDPOINT"
	envExportBucket      = "CACTUSFS_EXPORT_BUCKET"
	envExportPrefix      = "CACTUSFS_EXPORT_PREFIX"
	envExportTo          = "CACTUSFS_EXPORT_TO"
	envExportAccessKeyID = "CACTUSFS_EXPORT_ACCESS_KEY_ID"
	envExportKeyFile     = "CACTUSFS_EXPORT_SECRET_FILE"
	envExportCAFile      = "CACTUSFS_EXPORT_CA_FILE"
	envExportRegion      = "CACTUSFS_EXPORT_REGION"
	envExportInterval    = "CACTUSFS_EXPORT_INTERVAL"
	envExportListen      = "CACTUSFS_EXPORT_LISTEN"
	envExportLogLevel    = "CACTUSFS_EXPORT_LOG_LEVEL"
	envExportOTLP        = "CACTUSFS_EXPORT_OTLP_ENDPOINT"

	// groupExport is the heading the exporter's settings are listed under.
	groupExport = "export"

	defaultExportInterval = time.Minute
	// minExportInterval is the shortest interval between passes, but for
	// 0, which passes once.
	minExportInterval = 10 * time.Second
	// defaultExportListen is where /healthz, /readyz and /metrics are
	// served: loopback, inside the pod, the container or the machine.
	defaultExportListen = "127.0.0.1:9004"
	// exportProbe is the argument that asks a running exporter whether it
	// is alive, for a probe of an image that has no shell and no curl.
	exportProbe        = "probe"
	exportProbeTimeout = 5 * time.Second
	// exportShutdownTimeout bounds the shutdown of the listener and of the
	// trace exporter.
	exportShutdownTimeout = 5 * time.Second
)

// exportConfig is the configuration of "cactusfs export".
type exportConfig struct {
	Endpoint, Bucket, Prefix, To string
	AccessKeyID, SecretFile      string
	CAFile, Region               string
	Interval                     time.Duration
	Listen                       string
	OTLPEndpoint                 string
	// logLevel is the level as it was given; LogLevel, once parsed.
	logLevel string
	LogLevel slog.Level
}

const exportUsage = `Usage: cactusfs export [flags]
       cactusfs export probe

Mirrors the objects of a staging bucket of a CactusFS deployment, below a
prefix, into a directory - a mounted NFS or SMB share, a volume, a mapped
drive - as an S3 client over https (ADR-0050). A key becomes a file only
when it is a portable path: ASCII letters, digits, '.', '_' and '-', no
name Windows reserves. A file is written to a temporary name, synced and
renamed into place. A file already there with the object's size is left
alone, and nothing is ever deleted, in the directory or in the bucket.

The access key should be one of its own, read-only and scoped to the
staging bucket. Its secret is read from --secret-file and never from a flag
or a variable. The directory must exist: a share that is not mounted is not
written into.

/healthz, /readyz and /metrics are served on --listen, a loopback address;
"cactusfs export probe" asks /healthz of the exporter whose settings it is
given, for the health check of a container.

Flags:
`

// exportSettings returns every setting of "cactusfs export", in the order
// the documents list them.
func exportSettings() []settingSpec {
	plain, path, url := cluster.SettingPlain, cluster.SettingPath, cluster.SettingURL
	node := cluster.ScopeNode
	return []settingSpec{
		{
			Name: "endpoint", Env: envExportEndpoint, Flag: true, Group: groupExport, Kind: url, Scope: node,
			DefaultNote: "required",
			Usage:       "`URL` of the deployment's S3 API, an https origin such as https://cactusfs.example:9000",
			bind:        func(t *settingTargets) any { return &t.export.Endpoint },
		},
		{
			Name: "bucket", Env: envExportBucket, Flag: true, Group: groupExport, Kind: plain, Scope: node,
			DefaultNote: "required",
			Usage:       "staging `bucket` whose objects are exported",
			bind:        func(t *settingTargets) any { return &t.export.Bucket },
		},
		{
			Name: "prefix", Env: envExportPrefix, Flag: true, Group: groupExport, Kind: plain, Scope: node,
			Usage: "what the keys exported begin with, ending with '/'; a key is written to the path that is the rest of it; empty for every key",
			bind:  func(t *settingTargets) any { return &t.export.Prefix },
		},
		{
			Name: "to", Env: envExportTo, Flag: true, Group: groupExport, Kind: path, Scope: node,
			DefaultNote: "required",
			Usage:       "`directory` the files are written into: a mounted share; it must exist",
			bind:        func(t *settingTargets) any { return &t.export.To },
		},
		{
			Name: "access-key-id", Env: envExportAccessKeyID, Flag: true, Group: groupExport, Kind: plain, Scope: node,
			DefaultNote: "required",
			Usage:       "`ID` of the API key the exporter reads with: one of its own, read-only, scoped to the staging bucket",
			bind:        func(t *settingTargets) any { return &t.export.AccessKeyID },
		},
		{
			Name: "secret-file", Env: envExportKeyFile, Flag: true, Group: groupExport, Kind: cluster.SettingSecretFile, Scope: node,
			DefaultNote: "required",
			Usage:       "`path` of a file holding the secret of the API key",
			bind:        func(t *settingTargets) any { return &t.export.SecretFile },
		},
		{
			Name: "ca-file", Env: envExportCAFile, Flag: true, Group: groupExport, Kind: path, Scope: node,
			DefaultNote: "the system's CAs",
			Usage:       "`path` of a PEM file of the CA certificates the S3 API's certificate is verified against; default the system's CAs",
			bind:        func(t *settingTargets) any { return &t.export.CAFile },
		},
		{
			Name: "region", Env: envExportRegion, Flag: true, Default: s3client.DefaultReaderRegion, Group: groupExport, Kind: plain, Scope: node,
			Usage: "`region` requests are signed for: the deployment's --region",
			bind:  func(t *settingTargets) any { return &t.export.Region },
		},
		{
			Name: "interval", Env: envExportInterval, Flag: true, Default: durationText(defaultExportInterval), Group: groupExport, Kind: plain, Scope: node,
			Usage: "time between passes, at least " + durationText(minExportInterval) + "; 0 passes once and exits with whether the pass failed",
			bind:  func(t *settingTargets) any { return &t.export.Interval },
		},
		{
			Name: "listen", Env: envExportListen, Flag: true, Default: defaultExportListen, Group: groupExport, Kind: plain, Scope: node,
			Usage: "loopback `address` of /healthz, /readyz and /metrics, served in plain HTTP; empty serves nothing",
			bind:  func(t *settingTargets) any { return &t.export.Listen },
		},
		{
			Name: "log-level", Env: envExportLogLevel, Flag: true, Default: defaultLogLevel, Group: groupExport, Kind: plain, Scope: node,
			Usage: "minimum log `level`: debug, info, warn or error; keys are logged at debug only",
			bind:  func(t *settingTargets) any { return &t.export.logLevel },
		},
		{
			Name: "otlp-endpoint", Env: envExportOTLP, Flag: true, Group: groupExport, Kind: url, Scope: node,
			Usage: "`URL` of an OTLP/HTTP trace collector, https unless on loopback; traces are not exported when empty",
			bind:  func(t *settingTargets) any { return &t.export.OTLPEndpoint },
		},
	}
}

// exportSettingGroup is the heading of the exporter's settings in the
// documents, after the server's.
func exportSettingGroup() settingGroup {
	return settingGroup{
		Name:  groupExport,
		Title: `Exporter: "cactusfs export", which mirrors a staging bucket into a directory (CACTUSFS_EXPORT_TO is --to)`,
	}
}

// parseExportSettings builds the exporter's configuration as the server's
// is built: each setting has its default, then its variable, then its
// flag. validate is false for the probe, which needs the listener alone.
func parseExportSettings(args []string, getenv func(string) string, stderr io.Writer, validate bool) (exportConfig, error) {
	var cfg exportConfig
	targets := settingTargets{export: &cfg}
	fs := flag.NewFlagSet("cactusfs export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = io.WriteString(stderr, exportUsage)
		fs.PrintDefaults()
	}
	for _, spec := range exportSettings() {
		if _, err := spec.declare(fs, &targets, getenv); err != nil {
			return cfg, err
		}
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cfg, err
		}
		return cfg, errFlagParse
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := cfg.LogLevel.UnmarshalText([]byte(cfg.logLevel)); err != nil {
		return cfg, fmt.Errorf("log level %q: want debug, info, warn or error", cfg.logLevel)
	}
	if err := validateExportListen(cfg.Listen); err != nil {
		return cfg, err
	}
	if !validate {
		return cfg, nil
	}
	return cfg, cfg.validate()
}

// validateExportListen requires a loopback IP address, or nothing: the
// listener is plain HTTP, and plain HTTP is served on loopback alone.
func validateExportListen(listen string) error {
	if listen == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("--listen %q: %w", listen, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--listen %q: the listener is plain HTTP and binds to a loopback IP address only (127.0.0.1 or ::1)", listen)
	}
	return nil
}

// validate checks what the exporter needs before it reads a file or
// connects to anything. No error repeats the secret file's content.
func (c *exportConfig) validate() error {
	var missing []string
	for flagName, value := range map[string]string{
		"--endpoint": c.Endpoint, "--bucket": c.Bucket, "--to": c.To, "--access-key-id": c.AccessKeyID, "--secret-file": c.SecretFile,
	} {
		if value == "" {
			missing = append(missing, flagName)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%s required", strings.Join(missing, ", "))
	}
	endpoint, err := url.Parse(c.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return fmt.Errorf("--endpoint %q: want an https origin, such as https://cactusfs.example:9000: "+
			"the exporter speaks TLS only, and the key's secret goes nowhere else", cluster.RedactURL(c.Endpoint))
	}
	if err := bucket.ValidateName(c.Bucket); err != nil {
		return fmt.Errorf("--bucket: %w", err)
	}
	if c.Prefix != "" && (!strings.HasSuffix(c.Prefix, "/") || strings.HasPrefix(c.Prefix, "/")) {
		return fmt.Errorf("--prefix %q: want empty, or a prefix that ends with '/' and does not begin with one", c.Prefix)
	}
	if c.Interval < 0 || (c.Interval > 0 && c.Interval < minExportInterval) {
		return fmt.Errorf("--interval %s: want 0 (one pass) or at least %s", durationText(c.Interval), durationText(minExportInterval))
	}
	if c.Region == "" {
		c.Region = s3client.DefaultReaderRegion
	}
	return nil
}

// runExportCommand implements "cactusfs export" and "cactusfs export probe".
func runExportCommand(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	probe := len(args) > 0 && args[0] == exportProbe
	if probe {
		args = args[1:]
	}
	cfg, err := parseExportSettings(args, getenv, stderr, !probe)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.Is(err, errFlagParse):
		return exitUsage
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "cactusfs export: %v\n", err)
		return exitUsage
	}
	if probe {
		if err := probeExporter(ctx, cfg.Listen); err != nil {
			_, _ = fmt.Fprintf(stderr, "cactusfs export probe: %v\n", err)
			return exitError
		}
		return exitOK
	}
	if err := runExport(ctx, cfg, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "cactusfs export: %v\n", err)
		return exitError
	}
	return exitOK
}

// probeExporter asks GET /healthz of the exporter listening at listen.
func probeExporter(ctx context.Context, listen string) error {
	if listen == "" {
		return errors.New("--listen is empty: the exporter serves nothing to ask")
	}
	ctx, cancel := context.WithTimeout(ctx, exportProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listen+"/healthz", http.NoBody)
	if err != nil {
		return fmt.Errorf("the request: %w", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("no answer from %s: %w", listen, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", listen, resp.StatusCode)
	}
	return nil
}

// exportState is what /readyz says of the exporter: ready once a pass has
// finished, for as long as the last did not fail.
type exportState struct {
	mu   sync.Mutex
	done bool
	err  error
}

func (s *exportState) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done, s.err = true, err
}

// Readiness implements health.Reporter.
func (s *exportState) Readiness(context.Context) cluster.Readiness {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.done:
		return cluster.Readiness{Checks: []cluster.CheckResult{{Name: "export", Err: errors.New("no pass has finished yet")}}}
	case s.err != nil:
		return cluster.Readiness{Checks: []cluster.CheckResult{{Name: "export", Err: s.err}}}
	}
	return cluster.Readiness{Checks: []cluster.CheckResult{{Name: "export"}}}
}

// loadExportRoots returns the CA certificates of the file at path, or nil -
// the system's - when path is empty.
func loadExportRoots(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("--ca-file: %w", err)
	}
	defer func() { _ = root.Close() }()
	pem, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("--ca-file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("--ca-file %s: no PEM certificate in it", path)
	}
	return roots, nil
}

// runExport runs the exporter until ctx ends - or, with an interval of 0,
// for one pass. Logs are JSON lines on logOutput.
func runExport(ctx context.Context, cfg exportConfig, logOutput io.Writer) error {
	logger := slog.New(slog.NewJSONHandler(&lineWriter{out: logOutput}, &slog.HandlerOptions{Level: cfg.LogLevel}))
	build := buildinfo.Get()

	secret, err := readSecretFile(cfg.SecretFile, "--secret-file")
	if err != nil {
		return err
	}
	if len(secret) == 0 {
		return errors.New("--secret-file holds nothing")
	}
	roots, err := loadExportRoots(cfg.CAFile)
	if err != nil {
		clear(secret)
		return err
	}
	tel, err := telemetry.NewExport(ctx, telemetry.ExportConfig{Version: build.Tag(), OTLPEndpoint: cfg.OTLPEndpoint, Logger: logger})
	if err != nil {
		clear(secret)
		return err
	}
	defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
	reader, err := s3client.NewReader(cfg.Endpoint, cfg.AccessKeyID, secret, roots, s3client.ReaderOptions{
		Region: cfg.Region, Version: build.Version, Transport: tel.Transport,
	})
	// The reader keeps a copy of its own until it is closed.
	clear(secret)
	if err != nil {
		return err
	}
	defer reader.Close()
	dir, err := exportdir.Open(cfg.To)
	if err != nil {
		return fmt.Errorf("--to: %w", err)
	}
	defer func() { _ = dir.Close() }()

	tidy := func() {
		if removed, err := dir.RemoveStale(ctx, exportdir.DefaultStaleAfter); err != nil {
			logger.WarnContext(ctx, "export: temporary files of writes cut off could not all be removed", slog.Any("error", err))
		} else if removed > 0 {
			logger.InfoContext(ctx, "export: temporary files of writes cut off removed", slog.Int("removed", removed))
		}
	}
	tidy()
	state := &exportState{}
	exporter, err := app.NewExporter(app.ExporterConfig{
		Source: tel.InstrumentExportSource(reader), Sink: tel.InstrumentExportSink(dir),
		Bucket: cfg.Bucket, Prefix: cfg.Prefix, Logger: logger, ETagHash: s3api.NewETagHash,
		OnOutcome: tel.ObserveOutcome,
		OnPass: func(pass app.ExportPass, err error) {
			tel.ObservePass(pass, err)
			state.record(err)
			tidy()
		},
	})
	if err != nil {
		return err
	}

	stopListener, err := serveExportListener(ctx, cfg.Listen, tel, state, logger)
	if err != nil {
		return err
	}
	defer stopListener()

	logger.InfoContext(ctx, "exporting",
		slog.String("version", build.Version), slog.String("endpoint", cluster.RedactURL(cfg.Endpoint)),
		slog.String("bucket", cfg.Bucket), slog.String("prefix", cfg.Prefix), slog.String("to", cfg.To),
		slog.String("interval", durationText(cfg.Interval)), slog.String("listen", cfg.Listen), slog.Bool("traces", tel.Exporting()))
	err = exporter.Run(ctx, cfg.Interval)
	logger.InfoContext(context.WithoutCancel(ctx), "export stopped")
	return err
}

// serveExportListener serves /healthz, /readyz and /metrics on listen, when
// it is not empty, until the function it returns is called.
func serveExportListener(ctx context.Context, listen string, tel *telemetry.Export, state *exportState, logger *slog.Logger) (func(), error) {
	if listen == "" {
		return func() {}, nil
	}
	mux := http.NewServeMux()
	health.NewHandler(state, logger, time.Second).Register(mux)
	mux.Handle("GET /metrics", tel.MetricsHandler(logger))
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("--listen: %w", err)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.With(slog.String("listener", "export")).Handler(), slog.LevelWarn),
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorContext(ctx, "export listener failed", slog.Any("error", err))
		}
	}()
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exportShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
		<-served
	}, nil
}
