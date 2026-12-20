package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// The exporter (ADR-0050, PLAN AS.10): "cactusfs export" mirrors the objects
// of a staging bucket, below a prefix, into a directory the operator mounts -
// an NFS or SMB share, a compose volume, a mapped drive. It is an S3 client
// of the deployment: the server never writes to a share, and never makes a
// path of a key. The exporter makes one, of the part of a key below the
// prefix, only when bucket.ValidatePortablePath takes it.
//
// A pass is additive: a file already there with the object's size is left
// alone, a new one is written whole or not at all, and nothing is ever
// deleted - neither at the destination nor in the store.

// MaxExportDepth is the most segments the path of an exported file has:
// directories and the file's name together.
const MaxExportDepth = 32

// ExportOutcome is what became of one object of a pass.
type ExportOutcome string

// The outcomes of an object, the values of the outcome label of
// cactusfs_export_files_total.
const (
	// ExportWritten is an object written to the destination.
	ExportWritten ExportOutcome = "written"
	// ExportPresent is an object whose file was there already, with its
	// size.
	ExportPresent ExportOutcome = "present"
	// ExportRefused is an object whose key makes no portable path below
	// the prefix, or one that a file system that ignores case would take
	// for the path of another key of the pass. It is never written.
	ExportRefused ExportOutcome = "refused"
	// ExportFailed is an object that could not be read, verified or
	// written. The next pass tries it again.
	ExportFailed ExportOutcome = "failed"
)

// ExportOutcomes returns every outcome, in the order they are counted.
func ExportOutcomes() []ExportOutcome {
	return []ExportOutcome{ExportWritten, ExportPresent, ExportRefused, ExportFailed}
}

// ExportPass is what one pass came to: how many objects had each outcome.
type ExportPass struct {
	Written, Present, Refused, Failed int
}

// count adds one object of outcome o.
func (p *ExportPass) count(o ExportOutcome) {
	switch o {
	case ExportWritten:
		p.Written++
	case ExportPresent:
		p.Present++
	case ExportRefused:
		p.Refused++
	case ExportFailed:
		p.Failed++
	}
}

// ExporterConfig lists what an Exporter depends on.
type ExporterConfig struct {
	// Source reads the staging bucket; Sink writes the destination.
	Source ports.ExportSource
	Sink   ports.ExportSink
	// Bucket is the staging bucket, and Prefix what the keys exported
	// begin with: empty for every key, or one that ends with '/'. A key
	// is exported to the path that is the rest of it.
	Bucket, Prefix string
	// Logger receives one line per pass. Keys are logged at DEBUG level
	// only, and nothing of an object's bytes ever. Nil logs nothing.
	Logger *slog.Logger
	// ETagHash returns the hash behind the entity tag of an object of one
	// part - MD5, as S3 defines it (s3api.NewETagHash) - which a body read
	// is held to. An entity tag of another form, an object of parts, is
	// not; its size is.
	ETagHash func() hash.Hash
	// OnOutcome, when not nil, is called for every object a pass judged.
	OnOutcome func(ExportOutcome)
	// OnPass, when not nil, is called after every pass, with what it came
	// to and its error.
	OnPass func(ExportPass, error)
}

// Exporter mirrors a staging bucket into a directory, a pass at a time.
type Exporter struct {
	cfg ExporterConfig
}

// NewExporter returns an Exporter. The error wraps domain.ErrInvalidArgument
// for a configuration it cannot work with.
func NewExporter(cfg ExporterConfig) (*Exporter, error) {
	switch {
	case cfg.Source == nil || cfg.Sink == nil || cfg.ETagHash == nil:
		return nil, fmt.Errorf("app.NewExporter: %w: no source, no sink or no hash of entity tags", domain.ErrInvalidArgument)
	case cfg.Prefix != "" && !strings.HasSuffix(cfg.Prefix, "/"):
		return nil, fmt.Errorf("app.NewExporter: %w: a prefix ends with '/'", domain.ErrInvalidArgument)
	case len(cfg.Prefix) >= object.MaxKeyLength || strings.HasPrefix(cfg.Prefix, "/"):
		return nil, fmt.Errorf("app.NewExporter: %w: a prefix is shorter than a key and does not begin with '/'", domain.ErrInvalidArgument)
	}
	if err := bucket.ValidateName(cfg.Bucket); err != nil {
		return nil, fmt.Errorf("app.NewExporter: %w: %w", domain.ErrInvalidArgument, err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Exporter{cfg: cfg}, nil
}

// ExportPath returns the path an object of key is exported to, below prefix:
// the rest of the key, when it is a portable path (bucket.ValidatePortablePath)
// of at most MaxExportDepth segments. A key that does not begin with prefix,
// or whose rest is no portable path, has none: the error wraps
// domain.ErrInvalidArgument and does not repeat the key.
func ExportPath(prefix, key string) (string, error) {
	rest, below := strings.CutPrefix(key, prefix)
	if !below {
		return "", fmt.Errorf("app.ExportPath: %w: the key is not below the prefix", domain.ErrInvalidArgument)
	}
	if err := bucket.ValidatePortablePath(rest, MaxExportDepth); err != nil {
		return "", fmt.Errorf("app.ExportPath: %w", err)
	}
	return rest, nil
}

// Run passes over the bucket, waits for interval and passes again, until ctx
// ends; then it returns nil. With an interval of zero or less it passes once
// and returns that pass's error.
func (e *Exporter) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		_, err := e.Pass(ctx)
		return err
	}
	for ctx.Err() == nil {
		_, _ = e.Pass(ctx)
		sleep(ctx, interval)
	}
	return nil
}

// Pass lists the bucket below the prefix once, in key order, and gives every
// object its outcome. A failure of one object is counted and the pass goes
// on; a listing that fails ends the pass with what it had come to and the
// error, as the end of ctx does.
func (e *Exporter) Pass(ctx context.Context) (ExportPass, error) {
	pass, err := e.pass(ctx)
	if e.cfg.OnPass != nil {
		e.cfg.OnPass(pass, err)
	}
	attrs := []any{
		slog.Int("written", pass.Written), slog.Int("present", pass.Present),
		slog.Int("refused", pass.Refused), slog.Int("failed", pass.Failed),
	}
	switch {
	case err != nil:
		e.cfg.Logger.ErrorContext(ctx, "export pass failed", append(attrs, slog.Any("error", err))...)
	case pass.Failed > 0 || pass.Refused > 0:
		e.cfg.Logger.WarnContext(ctx, "export pass done, not everything exported", attrs...)
	default:
		e.cfg.Logger.InfoContext(ctx, "export pass done", attrs...)
	}
	return pass, err
}

func (e *Exporter) pass(ctx context.Context) (ExportPass, error) {
	var pass ExportPass
	// The paths of the pass so far, in lower case: on a share that ignores
	// case, as SMB and the file systems of Windows and macOS do, two keys
	// that differ in case alone are one file. The first in key order has
	// it, in every pass.
	taken := map[string]bool{}
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return pass, fmt.Errorf("export.Pass: %w", err)
		}
		page, next, err := e.cfg.Source.List(ctx, e.cfg.Bucket, e.cfg.Prefix, after)
		if err != nil {
			return pass, fmt.Errorf("export.Pass: list: %w", err)
		}
		for _, o := range page {
			outcome, err := e.export(ctx, o, taken)
			if err != nil {
				// Only the end of ctx ends a pass from here.
				return pass, err
			}
			if outcome == "" {
				continue
			}
			pass.count(outcome)
			if e.cfg.OnOutcome != nil {
				e.cfg.OnOutcome(outcome)
			}
		}
		// A next key that does not move forward would list the same page
		// again for ever.
		if next == "" || next <= after {
			return pass, nil
		}
		after = next
	}
}

// export gives one object of a listing its outcome: "" for what is not an
// object to export - a folder's marker, an object gone since the listing. The
// error is the end of ctx, and nothing else.
func (e *Exporter) export(ctx context.Context, o ports.ExportObject, taken map[string]bool) (ExportOutcome, error) {
	if strings.HasSuffix(o.Key, "/") && o.Size == 0 {
		return "", nil
	}
	path, err := ExportPath(e.cfg.Prefix, o.Key)
	if err != nil {
		e.cfg.Logger.DebugContext(ctx, "export: a key that makes no portable path", slog.String("key", o.Key), slog.Any("error", err))
		return ExportRefused, nil
	}
	folded := strings.ToLower(path)
	if taken[folded] {
		e.cfg.Logger.DebugContext(ctx, "export: a key whose path differs from another's in case alone", slog.String("key", o.Key))
		return ExportRefused, nil
	}
	taken[folded] = true

	size, found, err := e.cfg.Sink.Stat(ctx, path)
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("export.Pass: %w", ctx.Err())
	case err != nil:
		e.cfg.Logger.DebugContext(ctx, "export: the destination cannot be read", slog.String("key", o.Key), slog.Any("error", err))
		return ExportFailed, nil
	case found && size == o.Size:
		return ExportPresent, nil
	}

	body, got, err := e.cfg.Source.Get(ctx, e.cfg.Bucket, o.Key)
	switch {
	case ctx.Err() != nil:
		if err == nil {
			_ = body.Close()
		}
		return "", fmt.Errorf("export.Pass: %w", ctx.Err())
	case errors.Is(err, domain.ErrObjectNotFound):
		return "", nil
	case err != nil:
		e.cfg.Logger.DebugContext(ctx, "export: the object cannot be read", slog.String("key", o.Key), slog.Any("error", err))
		return ExportFailed, nil
	}
	defer func() { _ = body.Close() }()
	if got.Size < 0 || got.Size > object.MaxSize {
		return ExportFailed, nil
	}
	err = e.cfg.Sink.Write(ctx, path, newExportVerifier(body, got, e.cfg.ETagHash()), got.Size)
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("export.Pass: %w", ctx.Err())
	case err != nil:
		e.cfg.Logger.DebugContext(ctx, "export: the object cannot be written", slog.String("key", o.Key), slog.Any("error", err))
		return ExportFailed, nil
	}
	return ExportWritten, nil
}

// errExportVerify is a body that is not what its read said it is.
var errExportVerify = fmt.Errorf("%w: the object read is not the size or the entity tag it was answered with", domain.ErrIntegrity)

// exportVerifier reads an object's body and, in place of its end, fails
// when the body was not the size, or - for an object of one part - not the
// hash, that the read answered: the sink then keeps nothing of it.
type exportVerifier struct {
	body io.Reader
	want ports.ExportObject
	// sum is the hash of what was read, nil when the entity tag is not
	// one.
	sum  hash.Hash
	read int64
}

func newExportVerifier(body io.Reader, want ports.ExportObject, sum hash.Hash) *exportVerifier {
	v := &exportVerifier{body: body, want: want}
	if singlePartETag(want.ETag, sum) {
		v.sum = sum
	}
	return v
}

// singlePartETag reports whether etag is a sum of the kind of h: as many
// hexadecimal digits as it has, and nothing else - which an entity tag of
// parts, "<hex>-<parts>", is not.
func singlePartETag(etag string, h hash.Hash) bool {
	if len(etag) != 2*h.Size() {
		return false
	}
	_, err := hex.DecodeString(etag)
	return err == nil
}

// Read implements io.Reader.
func (v *exportVerifier) Read(p []byte) (int, error) {
	n, err := v.body.Read(p)
	v.read += int64(n)
	if v.read > v.want.Size {
		return 0, errExportVerify
	}
	if v.sum != nil {
		_, _ = v.sum.Write(p[:n])
	}
	if !errors.Is(err, io.EOF) {
		return n, err
	}
	if v.read != v.want.Size {
		return n, errExportVerify
	}
	if v.sum != nil && !strings.EqualFold(hex.EncodeToString(v.sum.Sum(nil)), v.want.ETag) {
		return n, errExportVerify
	}
	return n, io.EOF
}
