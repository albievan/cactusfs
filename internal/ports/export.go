package ports

import (
	"context"
	"io"
)

// The ports of the exporter (ADR-0050, PLAN AS.10): "cactusfs export" reads
// a staging bucket as an S3 client (ExportSource) and writes what it reads
// under a directory the operator mounts (ExportSink). The server takes no
// part in it beyond answering the client's requests.

// ExportObject is one object of the staging bucket, as a listing or a read
// gives it.
type ExportObject struct {
	// Key is the object's key, whole.
	Key string
	// Size is its length in bytes.
	Size int64
	// ETag is its entity tag without the quotes: the MD5 of its bytes in
	// hexadecimal for an object of one part, "<hex>-<parts>" for one of
	// parts.
	ETag string
}

// ExportSource is the staging bucket as the exporter reads it.
type ExportSource interface {
	// List returns, in key order, a page of the objects of bucket whose
	// keys begin with prefix and come after after, and the key to give as
	// after for the next page - "" when there is none.
	List(ctx context.Context, bucket, prefix, after string) ([]ExportObject, string, error)
	// Get returns the bytes of the object key of bucket and what it is: its
	// size and entity tag as the read answered them, which may differ from
	// the listing's when the object was replaced in between. The caller
	// closes the body. The error wraps domain.ErrObjectNotFound when the
	// object is gone.
	Get(ctx context.Context, bucket, key string) (io.ReadCloser, ExportObject, error)
}

// ExportSink is the directory the exporter writes to. A path is relative,
// its segments joined by '/', and has passed bucket.ValidatePortablePath;
// a sink still refuses any path that would leave its directory.
type ExportSink interface {
	// Stat reports whether a regular file is at path, and its size. A
	// directory or anything else at path is found with a size of -1.
	Stat(ctx context.Context, path string) (size int64, found bool, err error)
	// Write puts size bytes of body at path, creating the directories
	// above it. It reads body to its end, which is io.EOF after exactly
	// size bytes; when body fails, or ends early or late, it leaves path
	// as it was. A file already at path is replaced in one step. When
	// Write returns nil, the file and its name are durable.
	Write(ctx context.Context, path string, body io.Reader, size int64) error
}
