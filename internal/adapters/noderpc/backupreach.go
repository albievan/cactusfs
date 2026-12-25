package noderpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// What needs the repository of a backup destination (ADR-0058): a
// filesystem destination is reached only by the nodes that declare its
// directory, so a node that does not asks one that does to test it, or to
// read what a backup there holds. The node that asks has authorized its
// caller and audits; the one that answers authorizes nothing more.

// maxBrowseBuckets bounds the buckets an answer of BrowseBackup may name.
const maxBrowseBuckets = 100_000

// maxBrowseVersions bounds the versions an answer of BrowseBackup may list:
// the most a page holds.
const maxBrowseVersions = 1000

// maxBrowseText bounds a prefix, a cursor, a version ID and an ETag, either
// way.
const (
	maxBrowsePrefix  = object.MaxKeyLength
	maxBrowseCursor  = 2048
	maxBrowseVersion = 128
	maxBrowseETag    = 256
)

// errBackupReachFailed is the message of an answer of a node that could
// not do what it was asked: why is in its codes and in its log.
var errBackupReachFailed = errors.New("this node could not reach the backup destination")

// TestBackupDestination implements nodev1.NodeServiceServer: this node tests
// the destination named (ServerConfig.Backups). A node that cannot reach it
// - it does not declare the directory - answers with the error
// "unavailable"; one with no such destination with "entity_not_found".
//
// A node that was given no reach answers as a release without the call
// does - the RPC fails with UNIMPLEMENTED. Neither an address, a path nor
// the text of an error is sent.
func (s *Server) TestBackupDestination(ctx context.Context, req *nodev1.TestBackupDestinationRequest) (*nodev1.TestBackupDestinationResponse, error) {
	if s.cfg.Backups == nil {
		return nil, status.Error(codes.Unimplemented, "the test of a backup destination is not served by this node")
	}
	name, caller := req.GetDestination(), req.GetCaller()
	if !backup.ValidName(name) {
		return &nodev1.TestBackupDestinationResponse{Error: toWire(fmt.Errorf("%w: no destination of that name", domain.ErrEntityNotFound))}, nil
	}
	if caller == "" || len(caller) > maxTestCaller {
		return &nodev1.TestBackupDestinationResponse{Error: toWire(fmt.Errorf("%w: who asked is 1 to %d bytes", domain.ErrInvalidArgument, maxTestCaller))}, nil
	}
	result, err := s.cfg.Backups.TestBackupDestination(ctx, name, caller)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		return &nodev1.TestBackupDestinationResponse{Error: s.backupReachError(ctx, "a backup destination could not be tested for another node", err)}, nil
	}
	result = shownBackupProbe(result)
	return &nodev1.TestBackupDestinationResponse{
		Ok: result.OK, Class: string(result.Class), ObjectLock: result.Capabilities.ObjectLock,
		ReadOnlyFiles: result.Capabilities.ReadOnlyFiles, Node: result.Node,
	}, nil
}

// BrowseBackup implements nodev1.NodeServiceServer: this node lists a page
// of what a backup holds (ServerConfig.Backups). A node that cannot reach
// the backup's destination answers with the error "unavailable"; one with
// no such backup with "entity_not_found". A node that was given no reach
// answers as a release without the call does.
func (s *Server) BrowseBackup(ctx context.Context, req *nodev1.BrowseBackupRequest) (*nodev1.BrowseBackupResponse, error) {
	if s.cfg.Backups == nil {
		return nil, status.Error(codes.Unimplemented, "the contents of a backup are not served by this node")
	}
	q, err := browseQueryFromWire(req)
	if err != nil {
		return &nodev1.BrowseBackupResponse{Error: toWire(err)}, nil
	}
	page, err := s.cfg.Backups.BrowseBackup(ctx, q)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		return &nodev1.BrowseBackupResponse{Error: s.backupReachError(ctx, "the contents of a backup could not be read for another node", err)}, nil
	}
	page = shownBackupPage(page)
	out := &nodev1.BrowseBackupResponse{Next: page.Next}
	for _, b := range page.Buckets {
		out.Buckets = append(out.Buckets, &nodev1.BackupBucket{Name: b.Name, Versions: b.Versions, Bytes: b.Bytes})
	}
	for _, v := range page.Versions {
		out.Versions = append(out.Versions, &nodev1.BackupVersionEntry{
			Key: v.Key, VersionId: v.VersionID, Latest: v.Latest, DeleteMarker: v.DeleteMarker, Size: v.Size, Etag: v.ETag,
			ModifiedUnixNano: v.ModifiedAt.UnixNano(),
		})
	}
	return out, nil
}

// backupReachError is the error an answer carries: its codes, never its
// words; a destination this node cannot reach is "unavailable".
func (s *Server) backupReachError(ctx context.Context, what string, err error) *nodev1.Error {
	if errors.Is(err, domain.ErrNotSupported) {
		err = fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	quiet := errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrEntityNotFound) || errors.Is(err, domain.ErrInvalidArgument)
	if !quiet && s.cfg.Logger != nil {
		s.cfg.Logger.WarnContext(ctx, what, slog.Any("error", err))
	}
	return &nodev1.Error{Codes: domain.Codes(err), Message: errBackupReachFailed.Error()}
}

// browseQueryFromWire is the query of a BrowseBackup, within its bounds.
func browseQueryFromWire(req *nodev1.BrowseBackupRequest) (ports.BackupBrowseQuery, error) {
	q := ports.BackupBrowseQuery{Backup: req.GetBackup(), Bucket: req.GetBucket(), Prefix: req.GetPrefix(), After: req.GetAfter()}
	if !backup.ValidID(q.Backup) {
		return q, fmt.Errorf("%w: no backup of that ID", domain.ErrEntityNotFound)
	}
	if req.GetLimit() > maxBrowseVersions || len(q.Prefix) > maxBrowsePrefix || len(q.After) > maxBrowseCursor ||
		(q.Bucket != "" && bucket.ValidateName(q.Bucket) != nil) {
		return q, fmt.Errorf("%w: the page asked for is out of bounds", domain.ErrInvalidArgument)
	}
	q.Limit = int(req.GetLimit())
	return q, nil
}

// shownBackupProbe returns what came of a test as it may cross the wire or
// be handed on: a class that is a word only when the test failed, and a node
// that is a node's ID.
func shownBackupProbe(p ports.BackupProbe) ports.BackupProbe {
	if p.OK {
		p.Class = ""
	} else if !p.Class.Valid() {
		p.Class = backup.ClassInternal
	}
	if cluster.ValidateNodeID(p.Node) != nil {
		p.Node = ""
	}
	return p
}

// shownBackupPage returns a page of what a backup holds as it may cross the
// wire or be handed on: within its bounds, without what no backup holds.
func shownBackupPage(p ports.BackupPage) ports.BackupPage {
	out := ports.BackupPage{Buckets: []ports.BackedUpBucket{}, Versions: []ports.BackedUpVersion{}}
	for _, b := range p.Buckets {
		if len(out.Buckets) == maxBrowseBuckets {
			break
		}
		if bucket.ValidateName(b.Name) != nil {
			continue
		}
		out.Buckets = append(out.Buckets, ports.BackedUpBucket{Name: b.Name, Versions: max(b.Versions, 0), Bytes: max(b.Bytes, 0)})
	}
	for _, v := range p.Versions {
		if len(out.Versions) == maxBrowseVersions {
			break
		}
		if v.Key == "" || len(v.Key) > object.MaxKeyLength || !utf8.ValidString(v.Key) || v.VersionID == "" || len(v.VersionID) > maxBrowseVersion {
			continue
		}
		if len(v.ETag) > maxBrowseETag {
			v.ETag = ""
		}
		v.Size = max(v.Size, 0)
		out.Versions = append(out.Versions, v)
	}
	if len(p.Next) <= maxBrowseCursor {
		out.Next = p.Next
	}
	return out
}

// TestBackupDestination asks the node nodeID to test the destination named
// for caller. What it answers is taken as shownBackupProbe has it, whatever
// the node sent.
//
// The error wraps domain.ErrNotSupported when the node's release has no such
// call, context.DeadlineExceeded when it was reached and did not answer in
// the time of ctx, domain.ErrUnavailable when it could not be reached or
// cannot reach the destination, and what the node said otherwise
// (domain.ErrEntityNotFound).
func (c *Client) TestBackupDestination(ctx context.Context, nodeID, destination, caller string) (ports.BackupProbe, error) {
	conn, err := c.ready(ctx, nodeID)
	if err != nil {
		return ports.BackupProbe{}, fmt.Errorf("noderpc.TestBackupDestination: %w", err)
	}
	// A test takes at most its own time, and a little more to answer.
	ctx, cancel := context.WithTimeout(ctx, backupTestTimeout)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).TestBackupDestination(ctx, &nodev1.TestBackupDestinationRequest{Destination: destination, Caller: caller})
	if err != nil {
		return ports.BackupProbe{}, fmt.Errorf("noderpc.TestBackupDestination: %w", settingsCallError(nodeID, err))
	}
	if err := fromWire(nodeID, resp.GetError()); err != nil {
		return ports.BackupProbe{}, fmt.Errorf("noderpc.TestBackupDestination: %w", err)
	}
	return shownBackupProbe(ports.BackupProbe{
		OK: resp.GetOk(), Class: backup.Class(resp.GetClass()), Node: resp.GetNode(),
		Capabilities: ports.BackupCapabilities{ObjectLock: resp.GetObjectLock(), ReadOnlyFiles: resp.GetReadOnlyFiles()},
	}), nil
}

// backupTestTimeout bounds a call of TestBackupDestination: the 30 seconds
// a test takes at most (ADR-0058), and a little more to answer.
const backupTestTimeout = 35 * time.Second

// BrowseBackup asks the node nodeID for a page of what a backup holds. What
// it answers is taken as shownBackupPage has it, whatever the node sent.
// The errors are those of TestBackupDestination.
func (c *Client) BrowseBackup(ctx context.Context, nodeID string, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	conn, err := c.ready(ctx, nodeID)
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("noderpc.BrowseBackup: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).BrowseBackup(ctx, &nodev1.BrowseBackupRequest{
		Backup: q.Backup, Bucket: q.Bucket, Prefix: q.Prefix, After: q.After, Limit: uint32(min(max(q.Limit, 0), maxBrowseVersions)),
	})
	if err != nil {
		return ports.BackupPage{}, fmt.Errorf("noderpc.BrowseBackup: %w", settingsCallError(nodeID, err))
	}
	if err := fromWire(nodeID, resp.GetError()); err != nil {
		return ports.BackupPage{}, fmt.Errorf("noderpc.BrowseBackup: %w", err)
	}
	page := ports.BackupPage{Next: resp.GetNext()}
	for _, b := range resp.GetBuckets() {
		page.Buckets = append(page.Buckets, ports.BackedUpBucket{Name: b.GetName(), Versions: b.GetVersions(), Bytes: b.GetBytes()})
	}
	for _, v := range resp.GetVersions() {
		page.Versions = append(page.Versions, ports.BackedUpVersion{
			Key: v.GetKey(), VersionID: v.GetVersionId(), Latest: v.GetLatest(), DeleteMarker: v.GetDeleteMarker(), Size: v.GetSize(),
			ETag: v.GetEtag(), ModifiedAt: time.Unix(0, v.GetModifiedUnixNano()).UTC(),
		})
	}
	return shownBackupPage(page), nil
}
