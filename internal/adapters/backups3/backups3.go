// Package backups3 is the repository of an s3 backup destination (ADR-0058
// items 7 and 8, PLAN BQ.11): a bucket, and a prefix in it, of any
// S3-compatible endpoint, in which the repository of format 1 lives below
// "<prefix>/cactusfs-backup-v1/". It implements ports.BackupRepository over
// the request layer of package s3client (s3client.Session): path-style,
// https only, SigV4 with every header and the payload signed, through the
// egress client of ADR-0023 (no redirect, no proxy, TLS verified, private
// addresses only with egress-allow).
//
// The destination's secret is sealed through the KMS (backup.SecretAAD) and
// opened for each signature only. Every name is one repo.ParseName reads, or
// the header: hex the repository chose, never an object key or a bucket name
// the API was given.
//
// An object is written once: it is looked for first, then sent with
// "If-None-Match: *", which a server that has it answers 412; an endpoint
// that answers 501 to a conditional write (this deployment's own S3 API
// does) is sent the object without it, once it was found absent. An object up
// to bufferBytes is sent whole, signed by its SHA-256 and with
// x-amz-checksum-sha256, which a bucket with Object Lock asks of a write
// that carries a retention; a larger one is sent as signed chunks and its
// retention put after it. A destination with a lock mode puts a retention
// of its days on everything it writes; Retain only ever extends one;
// Delete removes the versions of a name, and meets a retention that has not
// passed with domain.ErrObjectLocked.
//
// Errors wrap the sentinels the port names, and their text is the
// operation, the status and the S3 code: never the endpoint, bucket,
// prefix, name or secret. The package logs nothing.
package backups3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/s3client"
	"github.com/albievan/cactusfs/internal/adapters/sealed"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The headers and bounds of the repository.
const (
	headerIfNoneMatch    = "If-None-Match"
	headerChecksum       = "X-Amz-Checksum-Sha256"
	headerChecksumAlgo   = "X-Amz-Sdk-Checksum-Algorithm"
	headerLockMode       = "X-Amz-Object-Lock-Mode"
	headerLockUntil      = "X-Amz-Object-Lock-Retain-Until-Date"
	headerVersionID      = "X-Amz-Version-Id"
	headerLegalHold      = "X-Amz-Object-Lock-Legal-Hold"
	headerDeleteMarker   = "X-Amz-Delete-Marker"
	s3Namespace          = "http://s3.amazonaws.com/doc/2006-03-01/"
	lockDateFormat       = "2006-01-02T15:04:05.000Z"
	maxListPage          = 1000
	maxListingBytes      = 8 << 20
	maxLockDocumentBytes = 64 << 10
	// maxVersions bounds the versions of one name Delete removes: a
	// name is written once, so more are what another writer left.
	maxVersions = 16
	// defaultBufferBytes is the largest object sent whole: a chunk
	// (repo.ChunkSize) or a page with its seal, and room.
	defaultBufferBytes = 16 << 20
	// MaxObjectBytes bounds an object: the largest manifest
	// (repo.MaxManifestBytes) and room for its seal. The egress client
	// must read a body of that size (egress.Policy.MaxResponseBody).
	MaxObjectBytes = repo.MaxManifestBytes + 1<<20
)

// Config is what a Repository needs.
type Config struct {
	// Destination is the destination, of kind s3, as the store keeps it:
	// its secret sealed.
	Destination backup.Destination
	// Secrets opens the sealed secret: sealed.KMS over the KMS it was
	// sealed through.
	Secrets sealed.Opener
	// Client is the egress client made for the destination: the setting
	// egress-allow, the system's roots or the destination's CA, no
	// redirect, and a MaxResponseBody of at least MaxObjectBytes.
	Client *egress.Client
	// Clock tells the time requests are signed at and retentions are
	// counted from; nil is the system's.
	Clock ports.Clock
	// Version names the build in the User-Agent.
	Version string
}

// Repository is the repository of one s3 destination. It is safe for
// concurrent use. Every printed form of it is its destination's name.
type Repository struct {
	name     string
	session  *s3client.Session
	bucket   string
	root     string
	lock     backup.LockMode
	lockDays int
	clock    ports.Clock
	// bufferBytes is the largest object sent whole.
	bufferBytes int64
	// conditional is what the endpoint was found to make of
	// "If-None-Match: *" on a write.
	conditional atomic.Int32
}

// What an endpoint makes of a conditional write.
const (
	conditionalUnknown int32 = iota
	conditionalTaken
	conditionalRefused
)

var _ ports.BackupRepository = (*Repository)(nil)

// systemClock is the clock of the system.
type systemClock struct{}

// Now implements ports.Clock.
func (systemClock) Now() time.Time { return time.Now() }

// Open returns the repository of cfg.Destination. The error wraps
// domain.ErrInvalidArgument and repeats nothing of the destination but its
// name. It connects to nothing.
func Open(cfg Config) (*Repository, error) {
	d := cfg.Destination
	switch {
	case d.Kind != backup.KindS3:
		return nil, fmt.Errorf("backups3.Open: %w: not an s3 destination", domain.ErrInvalidArgument)
	case cfg.Secrets == nil:
		return nil, fmt.Errorf("backups3.Open: %w: no opener of secrets", domain.ErrInvalidArgument)
	}
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("backups3.Open: %w", err)
	}
	clock := cfg.Clock
	if clock == nil {
		clock = systemClock{}
	}
	userAgent := "cactusfs-backup"
	if cfg.Version != "" && len(cfg.Version) <= 64 && !strings.ContainsAny(cfg.Version, " \t\r\n/") {
		userAgent += "/" + cfg.Version
	}
	secret, aad, opener := d.Secret, backup.SecretAAD(d.Name), cfg.Secrets
	session, err := s3client.NewSession(s3client.SessionConfig{
		Endpoint: d.Endpoint, Region: d.Region, AccessKeyID: d.AccessKeyID,
		OpenSecret: func(ctx context.Context) ([]byte, error) { return opener.Open(ctx, secret, aad) },
		Client:     cfg.Client, Clock: clock, UserAgent: userAgent,
	})
	if err != nil {
		return nil, fmt.Errorf("backups3.Open: destination %s: %w", d.Name, err)
	}
	root := repo.Root + "/"
	if d.Prefix != "" {
		root = strings.TrimSuffix(d.Prefix, "/") + "/" + root
	}
	return &Repository{
		name: d.Name, session: session, bucket: d.Bucket, root: root, lock: d.Lock, lockDays: d.LockDays,
		clock: clock, bufferBytes: defaultBufferBytes,
	}, nil
}

// String returns the name of the repository's destination.
func (r *Repository) String() string {
	return "s3 backup repository of destination " + r.name
}

// Format implements fmt.Formatter: no verb prints more than String does.
func (r *Repository) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(r.String()))
}

// LogValue implements slog.LogValuer: a repository in a log is its
// destination's name.
func (r *Repository) LogValue() slog.Value {
	return slog.GroupValue(slog.String("kind", string(backup.KindS3)), slog.String("destination", r.name))
}

// key returns the key of a name, once it is one the repository chose.
func (r *Repository) key(name string) (string, error) {
	if name != repo.HeaderName {
		if _, _, _, err := repo.ParseName(name); err != nil {
			return "", fmt.Errorf("%w: not a name of a repository", domain.ErrInvalidArgument)
		}
	}
	return r.root + name, nil
}

// failed returns the error of a request that got no answer: the
// sentinel of its class, its text the class only.
func failed(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	var kind error
	switch delivery.ClassOf(err) {
	case delivery.ClassAuth:
		kind = domain.ErrAccessDenied
	case delivery.ClassRejected:
		kind = domain.ErrInvalidArgument
	default:
		kind = domain.ErrUnavailable
	}
	return fmt.Errorf("backups3.%s: %w: %w", op, kind, err)
}

// refused returns the error of an answer that is not the one wanted: the
// sentinel its status and code say, and the two.
func refused(op string, status int, code string) error {
	var kind error
	switch {
	case code == "NoSuchKey" || (status == http.StatusNotFound && code == ""):
		kind = domain.ErrEntityNotFound
	case code == "NoSuchBucket":
		kind = domain.ErrUnavailable // the destination's bucket, not an object
	case code == "ObjectLocked":
		kind = domain.ErrObjectLocked
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind = domain.ErrAccessDenied
	case status == http.StatusConflict:
		kind = domain.ErrConflict
	case status >= http.StatusInternalServerError || status == http.StatusTooManyRequests:
		kind = domain.ErrUnavailable
	default:
		kind = domain.ErrInvalidArgument
	}
	return fmt.Errorf("backups3.%s: %w: status %d %s", op, kind, status, code)
}

// lockUntil returns t as a retention date: to the second, rounded up, so
// that a retention is never shorter than asked.
func lockUntil(t time.Time) time.Time {
	t = t.UTC()
	if trunc := t.Truncate(time.Second); trunc.Before(t) {
		return trunc.Add(time.Second)
	}
	return t
}

// checksumHeader sets the SHA-256 of data as x-amz-checksum-sha256, which
// a write with a retention needs (Content-MD5 or a checksum).
func checksumHeader(header http.Header, data []byte) {
	sum := sha256.Sum256(data)
	header.Set(headerChecksum, base64.StdEncoding.EncodeToString(sum[:]))
	header.Set(headerChecksumAlgo, "SHA256")
}

// Put implements ports.BackupRepository.
func (r *Repository) Put(ctx context.Context, name string, body io.Reader, size int64) (bool, error) {
	const op = "Put"
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("backups3.%s: %w", op, err)
	}
	key, err := r.key(name)
	if err != nil {
		return false, fmt.Errorf("backups3.%s: %w", op, err)
	}
	if size < 0 || size > MaxObjectBytes {
		return false, fmt.Errorf("backups3.%s: %w: a size of 0 to %d bytes", op, domain.ErrInvalidArgument, int64(MaxObjectBytes))
	}
	until := time.Time{}
	if r.lock != backup.LockNone {
		until = lockUntil(r.clock.Now().Add(time.Duration(r.lockDays) * 24 * time.Hour))
	}
	if info, err := r.head(ctx, op, key); err == nil {
		// Written before: by an earlier Put whose retention, put after a
		// stream, did not take - which it is given now (retain asks
		// nothing of a retention already in place).
		if !until.IsZero() && info.retainUntil.IsZero() {
			if err := r.retain(ctx, op, key, until); err != nil {
				return false, err
			}
		}
		return false, nil
	} else if !errors.Is(err, domain.ErrEntityNotFound) {
		return false, err
	}
	header := http.Header{}
	header.Set("Content-Type", "application/octet-stream")
	rq := s3client.Request{Op: op, Method: http.MethodPut, Bucket: r.bucket, Key: key, Header: header}
	whole := size <= r.bufferBytes
	if whole {
		data, err := readWhole(ctx, body, size)
		if err != nil {
			return false, fmt.Errorf("backups3.%s: %w", op, err)
		}
		rq.Body = data
		checksumHeader(header, data)
		if !until.IsZero() {
			header.Set(headerLockMode, string(r.lock))
			header.Set(headerLockUntil, until.Format(lockDateFormat))
		}
	} else {
		rq.Stream, rq.Size = body, size
	}
	// A whole body can be sent again, so it asks for a conditional write
	// unless the endpoint is known to refuse one; a stream, only where it
	// is known to take one.
	conditional := r.conditional.Load()
	if (whole && conditional != conditionalRefused) || conditional == conditionalTaken {
		header.Set(headerIfNoneMatch, "*")
	}
	resp, err := r.session.Do(ctx, rq, 0)
	if err == nil && whole && resp.Status == http.StatusNotImplemented && header.Get(headerIfNoneMatch) != "" {
		// An endpoint that implements no conditional write, and says so
		// rather than ignoring it (this deployment's own S3 API among
		// them): the name was looked for above, and two writers of one
		// name write the same bytes.
		r.conditional.Store(conditionalRefused)
		header.Del(headerIfNoneMatch)
		resp, err = r.session.Do(ctx, rq, 0)
	}
	if err != nil {
		return false, failed(op, err)
	}
	if resp.Status == http.StatusOK && header.Get(headerIfNoneMatch) != "" {
		r.conditional.Store(conditionalTaken)
	}
	switch {
	case resp.Status == http.StatusPreconditionFailed:
		return false, nil
	case resp.Status != http.StatusOK:
		return false, refused(op, resp.Status, resp.Code)
	}
	if !whole && !until.IsZero() {
		if err := r.retain(ctx, op, key, until); err != nil {
			return true, err
		}
	}
	return true, nil
}

// readWhole reads exactly size bytes of body, and refuses a body that is
// shorter or longer.
func readWhole(ctx context.Context, body io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size+1)
	n, err := io.ReadFull(contextReader{ctx: ctx, r: body}, data)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return nil, err
	case int64(n) == size && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)):
		return data[:size], nil
	case err == nil:
		return nil, fmt.Errorf("%w: the body is longer than %d bytes", domain.ErrInvalidArgument, size)
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return nil, fmt.Errorf("%w: the body was not %d bytes", domain.ErrInvalidArgument, size)
	default:
		return nil, fmt.Errorf("read the body: %w", err)
	}
}

// headInfo is what HEAD said of an object.
type headInfo struct {
	size        int64
	modTime     time.Time
	retainUntil time.Time
	lockMode    string
	versionID   string
	legalHold   bool
	// deleteMarker is set when the current version is a delete marker
	// (HEAD answered 404 and said so); versionID is then the marker's.
	deleteMarker bool
}

// head asks for the object at key; one that is not there wraps
// domain.ErrEntityNotFound, with the delete marker that hides it, if HEAD
// named one.
func (r *Repository) head(ctx context.Context, op, key string) (headInfo, error) {
	resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodHead, Bucket: r.bucket, Key: key}, 0)
	if err != nil {
		return headInfo{}, failed(op, err)
	}
	if resp.Status != http.StatusOK {
		var marker headInfo
		if resp.Status == http.StatusNotFound && resp.Header.Get(headerDeleteMarker) == "true" {
			marker = headInfo{deleteMarker: true, versionID: resp.Header.Get(headerVersionID)}
		}
		return marker, refused(op, resp.Status, resp.Code)
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || size < 0 {
		return headInfo{}, fmt.Errorf("backups3.%s: %w: an answer without a length", op, domain.ErrUnavailable)
	}
	info := headInfo{
		size: size, versionID: resp.Header.Get(headerVersionID), lockMode: resp.Header.Get(headerLockMode),
		legalHold: strings.EqualFold(resp.Header.Get(headerLegalHold), "ON"),
	}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		info.modTime = t
	}
	if text := resp.Header.Get(headerLockUntil); text != "" {
		t, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return headInfo{}, fmt.Errorf("backups3.%s: %w: a retention date that does not read", op, domain.ErrUnavailable)
		}
		info.retainUntil = t.UTC()
	}
	return info, nil
}

// Get implements ports.BackupRepository: the body as it arrives.
func (r *Repository) Get(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	const op = "Get"
	key, err := r.key(name)
	if err != nil {
		return nil, 0, fmt.Errorf("backups3.%s: %w", op, err)
	}
	resp, err := r.session.Open(ctx, s3client.Request{Op: op, Method: http.MethodGet, Bucket: r.bucket, Key: key})
	if err != nil {
		return nil, 0, failed(op, err)
	}
	if resp.StatusCode != http.StatusOK {
		code := s3client.ErrorCode(resp.Body)
		_ = egress.Discard(resp)
		return nil, 0, refused(op, resp.StatusCode, code)
	}
	if resp.ContentLength < 0 || resp.ContentLength > MaxObjectBytes {
		_ = egress.Discard(resp)
		return nil, 0, fmt.Errorf("backups3.%s: %w: an answer without a length, or too long", op, domain.ErrUnavailable)
	}
	return resp.Body, resp.ContentLength, nil
}

// Stat implements ports.BackupRepository.
func (r *Repository) Stat(ctx context.Context, name string) (ports.BackupObject, error) {
	const op = "Stat"
	key, err := r.key(name)
	if err != nil {
		return ports.BackupObject{}, fmt.Errorf("backups3.%s: %w", op, err)
	}
	info, err := r.head(ctx, op, key)
	if err != nil {
		return ports.BackupObject{}, err
	}
	return ports.BackupObject{Name: name, Size: info.size, ModTime: info.modTime, RetainUntil: info.retainUntil}, nil
}

// listDocument is the answer of ListObjectsV2.
type listDocument struct {
	XMLName      xml.Name `xml:"ListBucketResult"`
	IsTruncated  bool     `xml:"IsTruncated"`
	EncodingType string   `xml:"EncodingType"`
	Contents     []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// List implements ports.BackupRepository: ListObjectsV2 below the
// repository's root, start-after for the pages after the first, keys
// URL-encoded in the answer. What the repository did not write is left
// out; a listing names no retention (Stat does).
func (r *Repository) List(ctx context.Context, prefix, after string, limit int) ([]ports.BackupObject, bool, error) {
	const op = "List"
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("backups3.%s: %w", op, err)
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("backups3.%s: %w: a limit below 1", op, domain.ErrInvalidArgument)
	}
	start := ""
	if after != "" {
		start = r.root + after
	}
	var out []ports.BackupObject
	for {
		page := min(limit-len(out)+1, maxListPage)
		query := [][2]string{{"encoding-type", "url"}, {"list-type", "2"}, {"max-keys", strconv.Itoa(page)}, {"prefix", r.root + prefix}}
		if start != "" {
			query = append(query, [2]string{"start-after", start})
		}
		resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodGet, Bucket: r.bucket, Query: query}, maxListingBytes)
		if err != nil {
			return nil, false, failed(op, err)
		}
		if resp.Status != http.StatusOK {
			return nil, false, refused(op, resp.Status, resp.Code)
		}
		var doc listDocument
		if err := xml.NewDecoder(bytes.NewReader(resp.Body)).Decode(&doc); err != nil {
			return nil, false, fmt.Errorf("backups3.%s: %w: no listing", op, domain.ErrUnavailable)
		}
		for _, entry := range doc.Contents {
			key := entry.Key
			if doc.EncodingType == "url" {
				if key, err = url.QueryUnescape(entry.Key); err != nil {
					return nil, false, fmt.Errorf("backups3.%s: %w: a key that does not decode", op, domain.ErrUnavailable)
				}
			}
			if !strings.HasPrefix(key, r.root+prefix) || key <= start || entry.Size < 0 {
				return nil, false, fmt.Errorf("backups3.%s: %w: an entry that is not of the page asked for", op, domain.ErrUnavailable)
			}
			start = key
			name := strings.TrimPrefix(key, r.root)
			if _, err := r.key(name); err != nil {
				continue // not the repository's
			}
			if len(out) == limit {
				return out, true, nil
			}
			modTime, _ := time.Parse(time.RFC3339Nano, entry.LastModified)
			out = append(out, ports.BackupObject{Name: name, Size: entry.Size, ModTime: modTime})
		}
		if !doc.IsTruncated || len(doc.Contents) == 0 {
			return out, false, nil
		}
	}
}

// Delete implements ports.BackupRepository: every version of the name, the
// newest first, each by its version ID where the bucket keeps versions - a
// delete marker that hides older versions included. A version under a
// retention that has not passed is not asked to go; one the endpoint
// refuses under a retention or a legal hold wraps domain.ErrObjectLocked.
func (r *Repository) Delete(ctx context.Context, name string) error {
	const op = "Delete"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	key, err := r.key(name)
	if err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	for range maxVersions {
		info, err := r.head(ctx, op, key)
		switch {
		case errors.Is(err, domain.ErrEntityNotFound) && info.deleteMarker && info.versionID != "":
			// A marker that hides older versions: it goes, and they after.
		case errors.Is(err, domain.ErrEntityNotFound):
			return nil
		case err != nil:
			return err
		case r.clock.Now().Before(info.retainUntil):
			return fmt.Errorf("backups3.%s: %w: retained until %s", op, domain.ErrObjectLocked, info.retainUntil.Format(time.RFC3339))
		}
		var query [][2]string
		if info.versionID != "" {
			query = [][2]string{{"versionId", info.versionID}}
		}
		resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodDelete, Bucket: r.bucket, Key: key, Query: query}, 0)
		if err != nil {
			return failed(op, err)
		}
		switch {
		case resp.Status == http.StatusForbidden && (!info.retainUntil.IsZero() || info.legalHold):
			return fmt.Errorf("backups3.%s: %w: status %d %s", op, domain.ErrObjectLocked, resp.Status, resp.Code)
		case resp.Status != http.StatusNoContent && resp.Status != http.StatusOK:
			return refused(op, resp.Status, resp.Code)
		case info.versionID == "":
			// A bucket without versions: the object is gone.
			return nil
		}
	}
	return fmt.Errorf("backups3.%s: %w: more than %d versions of one name", op, domain.ErrConflict, maxVersions)
}

// retentionDocument is the body of PutObjectRetention.
type retentionDocument struct {
	XMLName         xml.Name `xml:"Retention"`
	XMLNS           string   `xml:"xmlns,attr"`
	Mode            string   `xml:"Mode"`
	RetainUntilDate string   `xml:"RetainUntilDate"`
}

// Retain implements ports.BackupRepository: PutObjectRetention of the
// current version, in the mode it has (or the destination's), when until is
// after its retention. A destination without a lock mode keeps none.
func (r *Repository) Retain(ctx context.Context, name string, until time.Time) error {
	const op = "Retain"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	key, err := r.key(name)
	if err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	if r.lock == backup.LockNone {
		return nil
	}
	return r.retain(ctx, op, key, lockUntil(until))
}

func (r *Repository) retain(ctx context.Context, op, key string, until time.Time) error {
	info, err := r.head(ctx, op, key)
	if err != nil {
		return err
	}
	if !until.After(info.retainUntil) {
		return nil
	}
	mode := string(r.lock)
	if info.lockMode == string(backup.LockGovernance) || info.lockMode == string(backup.LockCompliance) {
		mode = info.lockMode
	}
	doc, err := xml.Marshal(retentionDocument{XMLNS: s3Namespace, Mode: mode, RetainUntilDate: until.Format(lockDateFormat)})
	if err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	header := http.Header{}
	header.Set("Content-Type", "application/xml")
	checksumHeader(header, doc)
	query := [][2]string{{"retention", ""}}
	if info.versionID != "" {
		query = append(query, [2]string{"versionId", info.versionID})
	}
	resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodPut, Bucket: r.bucket, Key: key, Query: query, Header: header, Body: doc}, 0)
	if err != nil {
		return failed(op, err)
	}
	if resp.Status != http.StatusOK && resp.Status != http.StatusNoContent {
		return refused(op, resp.Status, resp.Code)
	}
	return nil
}

// Capabilities implements ports.BackupRepository: Object Lock when the
// destination has a lock mode. Probe asks the bucket whether it has it.
func (r *Repository) Capabilities() ports.BackupCapabilities {
	return ports.BackupCapabilities{ObjectLock: r.lock != backup.LockNone}
}

// objectLockDocument is the answer of GetObjectLockConfiguration.
type objectLockDocument struct {
	XMLName           xml.Name `xml:"ObjectLockConfiguration"`
	ObjectLockEnabled string   `xml:"ObjectLockEnabled"`
}

// Probe asks the destination's bucket what it can do: whether it has
// Object Lock (GetObjectLockConfiguration). A destination with a lock mode
// whose bucket has none wraps domain.ErrLockNotConfigured, with what was
// found.
func (r *Repository) Probe(ctx context.Context) (ports.BackupCapabilities, error) {
	const op = "Probe"
	resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodGet, Bucket: r.bucket, Query: [][2]string{{"object-lock", ""}}}, maxLockDocumentBytes)
	if err != nil {
		return ports.BackupCapabilities{}, failed(op, err)
	}
	var caps ports.BackupCapabilities
	switch {
	case resp.Status == http.StatusOK:
		var doc objectLockDocument
		if xml.NewDecoder(bytes.NewReader(resp.Body)).Decode(&doc) != nil {
			return ports.BackupCapabilities{}, fmt.Errorf("backups3.%s: %w: no Object Lock configuration", op, domain.ErrUnavailable)
		}
		caps.ObjectLock = doc.ObjectLockEnabled == "Enabled"
	case resp.Status == http.StatusNotFound && resp.Code != "NoSuchBucket":
		// ObjectLockConfigurationNotFoundError: a bucket without it.
	default:
		return ports.BackupCapabilities{}, refused(op, resp.Status, resp.Code)
	}
	if r.lock != backup.LockNone && !caps.ObjectLock {
		return caps, fmt.Errorf("backups3.%s: %w: the destination puts Object Lock on what it writes and its bucket has none", op, domain.ErrLockNotConfigured)
	}
	return caps, nil
}

// ReplaceHeader implements ports.BackupRepository: an unconditional PUT of
// the header, whole, with its checksum and the destination's retention. In
// a bucket that keeps versions - every bucket with Object Lock - the header
// it replaces stays as an older version, under its own retention.
func (r *Repository) ReplaceHeader(ctx context.Context, data []byte) error {
	const op = "ReplaceHeader"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	if len(data) > repo.MaxHeaderBytes {
		return fmt.Errorf("backups3.%s: %w: a header is at most %d bytes", op, domain.ErrInvalidArgument, repo.MaxHeaderBytes)
	}
	key, err := r.key(repo.HeaderName)
	if err != nil {
		return fmt.Errorf("backups3.%s: %w", op, err)
	}
	header := http.Header{}
	header.Set("Content-Type", "application/octet-stream")
	checksumHeader(header, data)
	if r.lock != backup.LockNone {
		until := lockUntil(r.clock.Now().Add(time.Duration(r.lockDays) * 24 * time.Hour))
		header.Set(headerLockMode, string(r.lock))
		header.Set(headerLockUntil, until.Format(lockDateFormat))
	}
	resp, err := r.session.Do(ctx, s3client.Request{Op: op, Method: http.MethodPut, Bucket: r.bucket, Key: key, Header: header, Body: data}, 0)
	if err != nil {
		return failed(op, err)
	}
	if resp.Status != http.StatusOK {
		return refused(op, resp.Status, resp.Code)
	}
	return nil
}

// contextReader is r that fails once ctx has ended.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

// Read implements io.Reader.
func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
