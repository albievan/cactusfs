// Package backupfs is the repository of a filesystem backup destination
// (ADR-0058 items 7 and 8, PLAN BQ.10): a directory a node declares by a name
// (`--backup-dir name=/path`) - a local disk, an NFS or SMB share, a compose
// volume - in which the repository of format 1 lives, below repo.Root. It
// implements ports.BackupRepository and ports.BackupDirs.
//
// The API names a directory, never a path: where a name leads is the node's
// configuration (Dirs). Every operation goes through an os.Root opened on
// the directory, which refuses "..", an absolute name and a symbolic link
// that leads out of it, and every name is one repo.ParseName reads (or the
// header) before it is used: hex the repository chose, never an object key,
// a bucket name or a path the API was given.
//
// An object is written as ".cactusfs-<random>.part" beside where it
// belongs, created with O_EXCL and synced, then linked into place - which
// fails, and leaves what is there, when the name is taken - made read-only
// (0444) and its directory synced: a reader sees the whole object or none, and an
// object is never overwritten. Where the filesystem makes no hard links the
// object is renamed into place once its name is found free; two writers of
// one name write the same bytes, as names are content addresses or a run's.
// Read-only files are no protection against ransomware: anyone who can
// write the directory can remove them (BackupCapabilities.ReadOnlyFiles).
package backupfs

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
	"slices"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/fsutil"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
)

// The names, modes and bounds of what the repository makes.
const (
	// tempPrefix and tempSuffix frame the name of a file being written.
	// repo.ParseName reads no such name, so a listing never shows one.
	tempPrefix = ".cactusfs-"
	tempSuffix = ".part"
	// writeMode is what a file is created with while it is written;
	// fileMode what it is made once whole: read-only.
	writeMode = 0o600
	fileMode  = 0o444
	// dirMode is what a directory is made with, before the umask: the
	// repository is sealed, and only the node's user needs it.
	dirMode = 0o700
	// MaxObjectBytes bounds an object: the largest manifest
	// (repo.MaxManifestBytes) and room for its seal.
	MaxObjectBytes = repo.MaxManifestBytes + 1<<20
	// DefaultStaleAfter is how old a temporary file must be before
	// RemoveStale takes it for one left by a write that was cut off.
	DefaultStaleAfter = time.Hour
)

// Dirs is what this node declares of the directories a filesystem
// destination may name: a name and the path it leads to, from the setting
// backup-dir. It implements ports.BackupDirs. The zero Dirs declares none.
type Dirs struct {
	paths map[string]string
}

var _ ports.BackupDirs = Dirs{}

// ParseDirs reads the values of the setting backup-dir, each "name=/path":
// a name backup.ValidName takes, declared once, and an absolute path. The
// error wraps domain.ErrInvalidArgument and repeats the name only.
func ParseDirs(values []string) (Dirs, error) {
	paths := make(map[string]string, len(values))
	for _, value := range values {
		name, dir, ok := strings.Cut(value, "=")
		switch {
		case !ok || !backup.ValidName(name):
			return Dirs{}, fmt.Errorf("backupfs.ParseDirs: %w: a backup directory is name=/path, the name 1 to 63 lowercase letters, digits and hyphens", domain.ErrInvalidArgument)
		case paths[name] != "":
			return Dirs{}, fmt.Errorf("backupfs.ParseDirs: %w: the backup directory %s is declared twice", domain.ErrInvalidArgument, name)
		case !filepath.IsAbs(dir):
			return Dirs{}, fmt.Errorf("backupfs.ParseDirs: %w: the path of the backup directory %s is not absolute", domain.ErrInvalidArgument, name)
		}
		paths[name] = filepath.Clean(dir)
	}
	return Dirs{paths: paths}, nil
}

// Names implements ports.BackupDirs.
func (d Dirs) Names() []string {
	names := make([]string, 0, len(d.paths))
	for name := range d.paths {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Has implements ports.BackupDirs.
func (d Dirs) Has(name string) bool {
	_, ok := d.paths[name]
	return ok
}

// Open returns the repository in the directory this node declares by name.
// A name it does not declare wraps domain.ErrNotSupported: another node
// may. The directory must exist: a share that is not mounted is not written
// into unawares. The caller calls Close.
func (d Dirs) Open(ctx context.Context, name string) (*Repository, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("backupfs.Open: %w", err)
	}
	dir, ok := d.paths[name]
	if !ok {
		return nil, fmt.Errorf("backupfs.Open: %w: this node declares no backup directory %s", domain.ErrNotSupported, name)
	}
	r, err := Open(dir)
	if err != nil {
		return nil, fmt.Errorf("backupfs.Open: the backup directory %s: %w", name, err)
	}
	return r, nil
}

// Repository is the repository in one directory. It is safe for concurrent
// use.
type Repository struct {
	root *os.Root
	now  func() time.Time
}

var _ ports.BackupRepository = (*Repository)(nil)

// Open returns the repository in dir, which must exist. Nothing is written
// until an object is. The error wraps domain.ErrUnavailable for a directory
// that cannot be opened, and does not repeat its path. The caller calls
// Close.
func Open(dir string) (*Repository, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: the directory cannot be opened: %w", domain.ErrUnavailable, pathless(err))
	}
	return &Repository{root: root, now: time.Now}, nil
}

// Close closes the directory.
func (r *Repository) Close() error {
	if err := r.root.Close(); err != nil {
		return fmt.Errorf("backupfs.Close: %w", pathless(err))
	}
	return nil
}

// String names the repository without its path.
func (r *Repository) String() string {
	return "filesystem backup repository"
}

// pathless returns err without the paths an *fs.PathError or a
// *os.LinkError names: what is left is the operation and the cause.
func pathless(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return fmt.Errorf("%s: %w", linkErr.Op, linkErr.Err)
	}
	return err
}

// checkName refuses a name the repository did not choose: anything
// repo.ParseName does not read, but the header. It returns the name as the
// os.Root takes it, below repo.Root.
func checkName(name string) (string, error) {
	if name != repo.HeaderName {
		if _, _, _, err := repo.ParseName(name); err != nil {
			return "", fmt.Errorf("%w: not a name of a repository", domain.ErrInvalidArgument)
		}
	}
	return filepath.FromSlash(repo.Root + "/" + name), nil
}

// HasMarker reports whether the directory holds a repository: whether its
// header (repo.HeaderName) is there. A node runs a filesystem destination
// only where it finds the marker (ADR-0058 item 7).
func (r *Repository) HasMarker(ctx context.Context) (bool, error) {
	if _, err := r.Stat(ctx, repo.HeaderName); err != nil {
		if errors.Is(err, domain.ErrEntityNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Put implements ports.BackupRepository.
func (r *Repository) Put(ctx context.Context, name string, body io.Reader, size int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("backupfs.Put: %w", err)
	}
	local, err := checkName(name)
	if err != nil {
		return false, fmt.Errorf("backupfs.Put: %w", err)
	}
	if size < 0 || size > MaxObjectBytes {
		return false, fmt.Errorf("backupfs.Put: %w: a size of 0 to %d bytes", domain.ErrInvalidArgument, int64(MaxObjectBytes))
	}
	created, err := r.put(ctx, local, body, size)
	if err != nil {
		return false, fmt.Errorf("backupfs.Put: %w", err)
	}
	return created, nil
}

func (r *Repository) put(ctx context.Context, local string, body io.Reader, size int64) (bool, error) {
	if there, err := r.present(local); err != nil || there {
		return false, err
	}
	dir := filepath.Dir(local)
	if err := r.makeDirs(dir); err != nil {
		return false, err
	}
	random := make([]byte, 12)
	_, _ = rand.Read(random) // crypto/rand.Read never fails
	tmp := filepath.Join(dir, tempPrefix+hex.EncodeToString(random)+tempSuffix)
	file, err := r.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, writeMode)
	if err != nil {
		return false, fmt.Errorf("create the temporary file: %w", pathless(err))
	}
	discard := func() { _ = r.root.Remove(tmp) }
	if err := fill(ctx, file, body, size); err != nil {
		_ = file.Close()
		discard()
		return false, err
	}
	if err := file.Close(); err != nil {
		discard()
		return false, fmt.Errorf("close the temporary file: %w", pathless(err))
	}
	if err := ctx.Err(); err != nil {
		discard()
		return false, err
	}
	created, err := r.place(tmp, local)
	// Once linked, tmp is a second name of the object, still writable:
	// it is removed before the object is made read-only, which on Windows
	// is a mark of the file and not of the name.
	discard()
	if err != nil || !created {
		return false, err
	}
	if err := r.root.Chmod(local, fileMode); err != nil {
		return false, fmt.Errorf("make the object read-only: %w", pathless(err))
	}
	if err := fsutil.SyncDir(r.root, dir); err != nil {
		return false, err
	}
	return true, nil
}

// present reports whether an object is at local. Anything but a regular
// file there is an error, which is left as it is.
func (r *Repository) present(local string) (bool, error) {
	info, err := r.root.Lstat(local)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("look for the object: %w", pathless(err))
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("%w: something other than a file stands where an object belongs", domain.ErrConflict)
	}
	return true, nil
}

// place puts the whole file tmp at local, unless an object is there
// already, and reports whether it did. tmp is left for the caller to
// remove: once linked it is a second name of the object.
func (r *Repository) place(tmp, local string) (bool, error) {
	err := r.root.Link(tmp, local)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrExist):
		return false, nil
	}
	// No hard links here (a FAT or SMB volume, some NFS servers): the
	// name is looked at, and the file renamed onto it while free.
	if there, err := r.present(local); err != nil || there {
		return false, err
	}
	if err := r.root.Rename(tmp, local); err != nil {
		return false, fmt.Errorf("rename into place: %w", pathless(err))
	}
	return true, nil
}

// fill copies size bytes of body to file, holds body to ending there and
// syncs it.
func fill(ctx context.Context, file *os.File, body io.Reader, size int64) error {
	n, err := io.Copy(file, io.LimitReader(contextReader{ctx: ctx, r: body}, size+1))
	switch {
	case err != nil:
		return fmt.Errorf("copy the body: %w", pathless(err))
	case n != size:
		return fmt.Errorf("%w: the body was not %d bytes", domain.ErrInvalidArgument, size)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync the file: %w", pathless(err))
	}
	return nil
}

// makeDirs makes dir and the directories above it that are missing, and
// syncs the directory of each one it made, so that a file written into it
// is reached after a power loss as well.
func (r *Repository) makeDirs(dir string) error {
	info, err := r.root.Stat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%w: a file stands where a directory belongs", domain.ErrConflict)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("look for the directory: %w", pathless(err))
	}
	if err := r.root.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("make the directory: %w", pathless(err))
	}
	for parent := filepath.Dir(dir); ; parent = filepath.Dir(parent) {
		if err := fsutil.SyncDir(r.root, parent); err != nil {
			return err
		}
		if parent == "." {
			return nil
		}
	}
}

// Get implements ports.BackupRepository.
func (r *Repository) Get(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("backupfs.Get: %w", err)
	}
	local, err := checkName(name)
	if err != nil {
		return nil, 0, fmt.Errorf("backupfs.Get: %w", err)
	}
	if there, err := r.present(local); err != nil {
		return nil, 0, fmt.Errorf("backupfs.Get: %w", err)
	} else if !there {
		return nil, 0, fmt.Errorf("backupfs.Get: %w: no such object", domain.ErrEntityNotFound)
	}
	file, err := r.root.Open(local)
	if err != nil {
		return nil, 0, fmt.Errorf("backupfs.Get: %w", notFound(err))
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, fmt.Errorf("backupfs.Get: %w: the object cannot be read", domain.ErrConflict)
	}
	return file, info.Size(), nil
}

// notFound returns err as domain.ErrEntityNotFound when it says nothing is
// there, and without its path otherwise.
func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: no such object", domain.ErrEntityNotFound)
	}
	return pathless(err)
}

// Stat implements ports.BackupRepository.
func (r *Repository) Stat(ctx context.Context, name string) (ports.BackupObject, error) {
	if err := ctx.Err(); err != nil {
		return ports.BackupObject{}, fmt.Errorf("backupfs.Stat: %w", err)
	}
	local, err := checkName(name)
	if err != nil {
		return ports.BackupObject{}, fmt.Errorf("backupfs.Stat: %w", err)
	}
	info, err := r.root.Lstat(local)
	switch {
	case err != nil:
		return ports.BackupObject{}, fmt.Errorf("backupfs.Stat: %w", notFound(err))
	case !info.Mode().IsRegular():
		return ports.BackupObject{}, fmt.Errorf("backupfs.Stat: %w: something other than a file stands where an object belongs", domain.ErrConflict)
	}
	return ports.BackupObject{Name: name, Size: info.Size(), ModTime: info.ModTime()}, nil
}

// List implements ports.BackupRepository. It walks the repository in name
// order, passing by every directory that holds no name of the prefix or
// none after after, and leaves out what the repository did not write.
func (r *Repository) List(ctx context.Context, prefix, after string, limit int) ([]ports.BackupObject, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("backupfs.List: %w", err)
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("backupfs.List: %w: a limit below 1", domain.ErrInvalidArgument)
	}
	var out []ports.BackupObject
	more := false
	err := fs.WalkDir(r.root.FS(), repo.Root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			if p == repo.Root && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll // nothing written yet
			}
			return pathless(err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == repo.Root {
			return nil
		}
		name := strings.TrimPrefix(p, repo.Root+"/")
		if entry.IsDir() {
			if !reaches(name+"/", prefix, after) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, prefix) || name <= after {
			return nil
		}
		if _, err := checkName(name); err != nil {
			return nil
		}
		if len(out) == limit {
			more = true
			return fs.SkipAll
		}
		info, err := entry.Info()
		if err != nil {
			return nil // removed since the directory was read
		}
		out = append(out, ports.BackupObject{Name: name, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("backupfs.List: %w", err)
	}
	return out, more, nil
}

// reaches reports whether the directory dir (ending in "/") may hold a name
// that begins with prefix and sorts after after. Names are of hex digits,
// lowercase letters and one dot, all above "/", so a directory's names sort
// together, and in the order a walk finds them.
func reaches(dir, prefix, after string) bool {
	if !strings.HasPrefix(dir, prefix) && !strings.HasPrefix(prefix, dir) {
		return false
	}
	return dir > after || strings.HasPrefix(after, dir)
}

// Delete implements ports.BackupRepository. A file is made writable first,
// which Windows asks before it removes one.
func (r *Repository) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("backupfs.Delete: %w", err)
	}
	local, err := checkName(name)
	if err != nil {
		return fmt.Errorf("backupfs.Delete: %w", err)
	}
	if there, err := r.present(local); err != nil {
		return fmt.Errorf("backupfs.Delete: %w", err)
	} else if !there {
		return nil
	}
	if err := r.root.Chmod(local, writeMode); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backupfs.Delete: %w", pathless(err))
	}
	if err := r.root.Remove(local); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backupfs.Delete: %w", pathless(err))
	}
	if err := fsutil.SyncDir(r.root, filepath.Dir(local)); err != nil {
		return fmt.Errorf("backupfs.Delete: %w", err)
	}
	return nil
}

// Retain implements ports.BackupRepository: a directory keeps no
// retention, so it checks the name and does nothing.
func (r *Repository) Retain(ctx context.Context, name string, _ time.Time) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("backupfs.Retain: %w", err)
	}
	if _, err := checkName(name); err != nil {
		return fmt.Errorf("backupfs.Retain: %w", err)
	}
	return nil
}

// Capabilities implements ports.BackupRepository: read-only files, and no
// Object Lock.
func (r *Repository) Capabilities() ports.BackupCapabilities {
	return ports.BackupCapabilities{ReadOnlyFiles: true}
}

// RemoveStale removes the temporary files of writes that were cut off - by
// a crash, a power loss, a share that went away - older than olderThan, in
// the repository, and returns how many it removed. It removes nothing else,
// and follows no symbolic link.
func (r *Repository) RemoveStale(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := r.now().Add(-olderThan)
	removed := 0
	err := fs.WalkDir(r.root.FS(), repo.Root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A directory that cannot be read, or a repository not
			// written yet, is passed by.
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() || !temporary(path.Base(p)) {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		// Not made writable first: a temporary file left after its link
		// is the object's second name, and the object stays read-only.
		if err := r.root.Remove(filepath.FromSlash(p)); err == nil {
			removed++
		}
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("backupfs.RemoveStale: %w", err)
	}
	return removed, nil
}

// temporary reports whether name is that of a file being written.
func temporary(name string) bool {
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
