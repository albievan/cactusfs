package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// The package of a file sent by email (ADR-0051 item 4) is an ownerless
// extent: written by the write path of objects - a fresh data key wrapped by
// the KMS (SSE-S3), AES-256-GCM segments, erasure-coded, durable on a write
// quorum - and committed by the entry that records it on its share
// (ports.EmailShares.PackShare), which is then what keeps it from the
// collector. No bucket, key or version names it. These are the write path's
// three doors for it; who may use them is decided by the callers, which ask
// the authorizer first.

// WritePackage writes body as a package of at most limit bytes and calls
// commit with what was stored once it is durable on a write quorum. The
// package is the commit's to record: when commit fails definitely the
// shards are removed; when its outcome is unknown they are left to the
// collector, which removes them once no share names them. Nothing is
// acknowledged before commit returns.
func (s *ObjectService) WritePackage(ctx context.Context, body io.Reader, limit int64, commit func(ports.SharePackage) error) (ports.SharePackage, error) {
	if limit < 1 {
		return ports.SharePackage{}, fmt.Errorf("object.WritePackage: %w: a package has room for a byte", domain.ErrInvalidArgument)
	}
	var version object.Version
	keys, err := s.newVersionKeys(ctx, &version, object.SSE{})
	if err != nil {
		return ports.SharePackage{}, fmt.Errorf("object.WritePackage: %w", err)
	}
	defer keys.tag.forget()
	var stored ports.SharePackage
	err = s.write(ctx, version.DataID, keys.stream, body, -1, capOf(limit, limit), nil, func(w written) (object.Extent, error) {
		stored = ports.SharePackage{
			Extent: object.Extent{DataID: version.DataID, Layout: w.layout}, Encryption: version.Encryption, ArchiveSize: w.size,
		}
		// A package is not healed by version (ADR-0051 item 4): one that
		// was written degraded is read around its missing shards.
		return stored.Extent, commit(stored)
	})
	if err != nil {
		return ports.SharePackage{}, fmt.Errorf("object.WritePackage: %w", err)
	}
	return stored, nil
}

// OpenPackage opens a stored package for reading, for principal - a share
// principal whose download the caller has authorized. Every byte the body
// yields is authenticated, the first segment before it is returned; a read
// of damaged data fails rather than return it. The download is counted as
// a foreground load until the body is closed. A package is not healed: a
// read that worked around a missing shard is not queued.
func (s *ObjectService) OpenPackage(ctx context.Context, principal iam.Principal, pkg ports.SharePackage) (io.ReadCloser, error) {
	release := s.governor.Foreground(principal, LoadDownload)
	body, err := s.openPackage(ctx, pkg)
	if err != nil {
		release()
		return nil, fmt.Errorf("object.OpenPackage: %w", err)
	}
	return &releasedBody{ReadCloser: body, release: release}, nil
}

// openPackage opens the whole of a stored package.
func (s *ObjectService) openPackage(ctx context.Context, pkg ports.SharePackage) (io.ReadCloser, error) {
	version := object.Version{
		DataID: pkg.Extent.DataID, Encryption: pkg.Encryption, Layout: pkg.Extent.Layout, Size: pkg.ArchiveSize,
	}
	if pkg.Encryption.Mode != object.SSES3 {
		return nil, fmt.Errorf("%w: a package is stored under SSE-S3", domain.ErrUnsupportedFormat)
	}
	stream, err := s.openVersionKeys(ctx, version, nil)
	if err != nil {
		return nil, err
	}
	if version.Layout.StoredSize != stream.CiphertextSize(version.Size) {
		return nil, fmt.Errorf("%w: stored size %d does not match package size %d", domain.ErrIntegrity, version.Layout.StoredSize, version.Size)
	}
	shard, err := s.storage.open(ctx, version.Extent())
	if err != nil {
		return nil, err
	}
	span := object.Range{Offset: 0, Length: version.Size}
	section := stream.Locate(span, version.Size)
	plain := bufio.NewReaderSize(
		stream.Decrypt(io.NewSectionReader(shard, section.Offset, section.Length), section, version.Size),
		version.Encryption.SegmentSize,
	)
	if _, err := plain.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		_ = shard.Close()
		return nil, err
	}
	return &packageBody{Reader: io.LimitReader(plain, version.Size), shards: shard}, nil
}

// packageBody is a package being read.
type packageBody struct {
	io.Reader
	shards *streamReader
}

// Close releases the shards.
func (b *packageBody) Close() error { return b.shards.Close() }

// DiscardPackage removes the stored data of a package that no share names
// any more: the index is asked first, and data still referenced, or about
// which it cannot say, stays for the collector.
func (s *ObjectService) DiscardPackage(ctx context.Context, extent object.Extent) {
	if extent.DataID.IsZero() {
		return
	}
	s.discardData(ctx, extent)
}
