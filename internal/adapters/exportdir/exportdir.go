// Package exportdir is the destination of the exporter (ADR-0050): a
// directory the operator mounts - an NFS or SMB share, a compose volume, a
// mapped drive - that "cactusfs export" writes files into. It implements
// ports.ExportSink.
//
// Every operation goes through an os.Root opened on the directory, which
// refuses a name with "..", an absolute name and a symbolic link that leads
// out of it; a path is also held to bucket.ValidatePortablePath before it is
// used, whatever its caller checked. A file is written as
// ".cactusfs-<random>.part" beside where it belongs, created with O_EXCL,
// synced, renamed into place and its directory synced: a reader of the share
// sees the old file or the new one, whole, and never part of one. Nothing
// but such a temporary file, left by a write that was cut off, is ever
// removed (RemoveStale).
package exportdir

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/fsutil"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// The names and modes of what the exporter makes.
const (
	// tempPrefix and tempSuffix frame the name of a file being written.
	// The leading dot keeps it out of every portable path, so that no key
	// is ever written to one.
	tempPrefix = ".cactusfs-"
	tempSuffix = ".part"
	// fileMode and dirMode are what files and directories are made with,
	// before the umask: readable by the people the share is for, which is
	// what it is for.
	fileMode = 0o644
	dirMode  = 0o755
	// maxDepth bounds the segments of a path the directory takes.
	maxDepth = bucket.MaxPortablePathBytes / 2
	// DefaultStaleAfter is how old a temporary file must be before
	// RemoveStale takes it for one left by a write that was cut off.
	DefaultStaleAfter = time.Hour
)

// Dir is a directory the exporter writes into. It is safe for concurrent
// use.
type Dir struct {
	root *os.Root
	now  func() time.Time
}

var _ ports.ExportSink = (*Dir)(nil)

// Open returns the directory at dir, which must exist: a share that is not
// mounted is an empty directory, or none, and is not to be written into
// unawares. The caller calls Close.
func Open(dir string) (*Dir, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("exportdir.Open: %w", err)
	}
	return &Dir{root: root, now: time.Now}, nil
}

// Close closes the directory.
func (d *Dir) Close() error {
	if err := d.root.Close(); err != nil {
		return fmt.Errorf("exportdir.Close: %w", err)
	}
	return nil
}

// name returns the path p as the os.Root takes it, once it has passed the
// rules of a portable path. The error wraps domain.ErrInvalidArgument and
// does not repeat p.
func name(p string) (string, error) {
	if err := bucket.ValidatePortablePath(p, maxDepth); err != nil {
		return "", err
	}
	local := filepath.FromSlash(p)
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("%w: the path is not local to the directory", domain.ErrInvalidArgument)
	}
	return local, nil
}

// Stat implements ports.ExportSink. Nothing at p, or a directory above it
// that is missing, is not found; a symbolic link is judged by what it leads
// to inside the directory, and one that leads out of it is an error.
func (d *Dir) Stat(ctx context.Context, p string) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, fmt.Errorf("exportdir.Stat: %w", err)
	}
	local, err := name(p)
	if err != nil {
		return 0, false, fmt.Errorf("exportdir.Stat: %w", err)
	}
	info, err := d.root.Stat(local)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("exportdir.Stat: %w", err)
	case !info.Mode().IsRegular():
		return -1, true, nil
	}
	return info.Size(), true, nil
}

// Write implements ports.ExportSink.
func (d *Dir) Write(ctx context.Context, p string, body io.Reader, size int64) error {
	local, err := name(p)
	if err != nil {
		return fmt.Errorf("exportdir.Write: %w", err)
	}
	if size < 0 {
		return fmt.Errorf("exportdir.Write: %w: a negative size", domain.ErrInvalidArgument)
	}
	if err := d.write(ctx, local, body, size); err != nil {
		return fmt.Errorf("exportdir.Write: %w", err)
	}
	return nil
}

func (d *Dir) write(ctx context.Context, local string, body io.Reader, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(local)
	if err := d.makeDirs(dir); err != nil {
		return err
	}
	// A rename would replace a link with the file, and not follow it; a
	// link where the file belongs is the operator's, and is left alone.
	if info, err := d.root.Lstat(local); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: a symbolic link stands where the file belongs", domain.ErrConflict)
	}
	random := make([]byte, 12)
	_, _ = rand.Read(random) // crypto/rand.Read never fails
	tmp := filepath.Join(dir, tempPrefix+hex.EncodeToString(random)+tempSuffix)
	file, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return fmt.Errorf("create the temporary file: %w", err)
	}
	if err := fill(ctx, file, body, size); err != nil {
		_ = file.Close()
		_ = d.root.Remove(tmp)
		return err
	}
	if err := file.Close(); err != nil {
		_ = d.root.Remove(tmp)
		return fmt.Errorf("close the temporary file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = d.root.Remove(tmp)
		return err
	}
	if err := d.root.Rename(tmp, local); err != nil {
		_ = d.root.Remove(tmp)
		return fmt.Errorf("rename into place: %w", err)
	}
	if err := fsutil.SyncDir(d.root, dir); err != nil {
		return err
	}
	return nil
}

// fill copies size bytes of body to file, holds body to ending there and
// syncs the file.
func fill(ctx context.Context, file *os.File, body io.Reader, size int64) error {
	n, err := io.Copy(file, io.LimitReader(contextReader{ctx: ctx, r: body}, size+1))
	switch {
	case err != nil:
		return fmt.Errorf("copy the body: %w", err)
	case n != size:
		return fmt.Errorf("%w: the body was not %d bytes", domain.ErrInvalidArgument, size)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync the file: %w", err)
	}
	return nil
}

// makeDirs makes dir and the directories above it that are missing, and
// syncs the directory of each one it made, so that a file written into it
// is reached after a power loss as well.
func (d *Dir) makeDirs(dir string) error {
	if dir == "." {
		return nil
	}
	info, err := d.root.Stat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%w: a file stands where a directory belongs", domain.ErrConflict)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("look for the directory: %w", err)
	}
	if err := d.root.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("make the directory: %w", err)
	}
	for parent := filepath.Dir(dir); ; parent = filepath.Dir(parent) {
		if err := fsutil.SyncDir(d.root, parent); err != nil {
			return err
		}
		if parent == "." {
			return nil
		}
	}
}

// RemoveStale removes the temporary files of writes that were cut off - by
// a crash, a power loss, a share that went away - that are older than
// olderThan, anywhere in the directory, and returns how many it removed. It
// removes nothing else, and follows no symbolic link.
func (d *Dir) RemoveStale(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := d.now().Add(-olderThan)
	removed := 0
	err := fs.WalkDir(d.root.FS(), ".", func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A directory that cannot be read is passed by; the rest is
			// still looked at.
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() || !Temporary(path.Base(p)) {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		if err := d.root.Remove(filepath.FromSlash(p)); err == nil {
			removed++
		}
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("exportdir.RemoveStale: %w", err)
	}
	return removed, nil
}

// Temporary reports whether name is that of a file being written.
func Temporary(name string) bool {
	return strings.HasPrefix(name, tempPrefix) && strings.HasSuffix(name, tempSuffix) && len(name) > len(tempPrefix)+len(tempSuffix)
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
	n, err := c.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("read the body: %w", err)
	}
	return n, err
}
