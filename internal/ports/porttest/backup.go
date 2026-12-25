package porttest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
)

// MemBackupRepository is a ports.BackupRepository in memory, with the rules
// of the real ones: names repo reads only, objects written once, a retention
// that is only extended and that a deletion meets, listings in name order.
// Lock says whether it keeps retentions (an s3 destination with Object
// Lock); without, Retain does nothing.
type MemBackupRepository struct {
	// Lock is what Capabilities reports of Object Lock.
	Lock bool
	// Clock gives the time of writes and of the retentions' ends; nil is
	// contractTime.
	Clock ports.Clock

	mu      sync.Mutex
	objects map[string]memBackupObject
	// onGet, when set, is called with the name of each object read,
	// before it is read.
	onGet func(name string)
	// ProbeErr, when set, is what Probe fails with.
	ProbeErr error
}

// OnGet has f called with the name of each object read, before it is
// read: a test's seam to act while a reader is between objects.
func (m *MemBackupRepository) OnGet(f func(name string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onGet = f
}

type memBackupObject struct {
	data        []byte
	modTime     time.Time
	retainUntil time.Time
}

var _ ports.BackupRepository = (*MemBackupRepository)(nil)

// NewMemBackupRepository returns an empty repository.
func NewMemBackupRepository(lock bool, clock ports.Clock) *MemBackupRepository {
	return &MemBackupRepository{Lock: lock, Clock: clock, objects: map[string]memBackupObject{}}
}

// Names returns the names of the objects held, in order.
func (m *MemBackupRepository) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.objects))
}

// Corrupt flips a bit of the middle byte of an object, as bitrot at the
// destination would; it reports whether the object was there.
func (m *MemBackupRepository) Corrupt(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[name]
	if !ok || len(o.data) == 0 {
		return false
	}
	o.data = bytes.Clone(o.data)
	o.data[len(o.data)/2] ^= 1
	m.objects[name] = o
	return true
}

// Lose removes an object whatever its retention, as a destination that
// lost it would; it reports whether it was there.
func (m *MemBackupRepository) Lose(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[name]
	delete(m.objects, name)
	return ok
}

func (m *MemBackupRepository) now() time.Time {
	if m.Clock == nil {
		return contractTime
	}
	return m.Clock.Now()
}

// checkBackupName refuses a name the repository did not choose: anything
// repo.ParseName does not read, but the header.
func checkBackupName(name string) error {
	if name == repo.HeaderName {
		return nil
	}
	if _, _, _, err := repo.ParseName(name); err != nil {
		return fmt.Errorf("%w: not a name of a repository", domain.ErrInvalidArgument)
	}
	return nil
}

// Put implements ports.BackupRepository.
func (m *MemBackupRepository) Put(ctx context.Context, name string, body io.Reader, size int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := checkBackupName(name); err != nil {
		return false, err
	}
	if size < 0 {
		return false, fmt.Errorf("%w: a size below 0", domain.ErrInvalidArgument)
	}
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return false, err
	}
	if int64(len(data)) != size {
		return false, fmt.Errorf("%w: %d bytes where %d were said", domain.ErrInvalidArgument, len(data), size)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string]memBackupObject{}
	}
	if _, ok := m.objects[name]; ok {
		return false, nil
	}
	m.objects[name] = memBackupObject{data: data, modTime: m.now()}
	return true, nil
}

// Get implements ports.BackupRepository.
func (m *MemBackupRepository) Get(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if err := checkBackupName(name); err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	onGet := m.onGet
	m.mu.Unlock()
	if onGet != nil {
		onGet(name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[name]
	if !ok {
		return nil, 0, fmt.Errorf("%w: no such object", domain.ErrEntityNotFound)
	}
	return io.NopCloser(bytes.NewReader(slices.Clone(o.data))), int64(len(o.data)), nil
}

// Stat implements ports.BackupRepository.
func (m *MemBackupRepository) Stat(ctx context.Context, name string) (ports.BackupObject, error) {
	if err := ctx.Err(); err != nil {
		return ports.BackupObject{}, err
	}
	if err := checkBackupName(name); err != nil {
		return ports.BackupObject{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[name]
	if !ok {
		return ports.BackupObject{}, fmt.Errorf("%w: no such object", domain.ErrEntityNotFound)
	}
	return ports.BackupObject{Name: name, Size: int64(len(o.data)), ModTime: o.modTime, RetainUntil: o.retainUntil}, nil
}

// List implements ports.BackupRepository.
func (m *MemBackupRepository) List(ctx context.Context, prefix, after string, limit int) ([]ports.BackupObject, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("%w: a limit below 1", domain.ErrInvalidArgument)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for name := range m.objects {
		if strings.HasPrefix(name, prefix) && name > after {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	more := len(names) > limit
	if more {
		names = names[:limit]
	}
	out := make([]ports.BackupObject, 0, len(names))
	for _, name := range names {
		o := m.objects[name]
		out = append(out, ports.BackupObject{Name: name, Size: int64(len(o.data)), ModTime: o.modTime, RetainUntil: o.retainUntil})
	}
	return out, more, nil
}

// Delete implements ports.BackupRepository.
func (m *MemBackupRepository) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkBackupName(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[name]
	if !ok {
		return nil
	}
	if m.now().Before(o.retainUntil) {
		return fmt.Errorf("%w: retained until %s", domain.ErrObjectLocked, o.retainUntil.Format(time.RFC3339))
	}
	delete(m.objects, name)
	return nil
}

// Retain implements ports.BackupRepository.
func (m *MemBackupRepository) Retain(ctx context.Context, name string, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkBackupName(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[name]
	if !ok {
		return fmt.Errorf("%w: no such object", domain.ErrEntityNotFound)
	}
	if m.Lock && until.After(o.retainUntil) {
		o.retainUntil = until
		m.objects[name] = o
	}
	return nil
}

// Capabilities implements ports.BackupRepository.
func (m *MemBackupRepository) Capabilities() ports.BackupCapabilities {
	return ports.BackupCapabilities{ObjectLock: m.Lock}
}

// Probe implements ports.BackupRepository: what Capabilities says, or
// ProbeErr when it is set.
func (m *MemBackupRepository) Probe(ctx context.Context) (ports.BackupCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return ports.BackupCapabilities{}, err
	}
	m.mu.Lock()
	err := m.ProbeErr
	m.mu.Unlock()
	if err != nil {
		return ports.BackupCapabilities{}, err
	}
	return m.Capabilities(), nil
}

// ReplaceHeader implements ports.BackupRepository.
func (m *MemBackupRepository) ReplaceHeader(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) > repo.MaxHeaderBytes {
		return fmt.Errorf("%w: a header is at most %d bytes", domain.ErrInvalidArgument, repo.MaxHeaderBytes)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string]memBackupObject{}
	}
	m.objects[repo.HeaderName] = memBackupObject{data: slices.Clone(data), modTime: m.now()}
	return nil
}

// MemBackupRepositories is a ports.BackupRepositories over repositories in
// memory, one per place a destination names - its directory, or its
// endpoint, bucket and prefix - so that two destinations of one place, as
// of two deployments, open one repository. Lock is given to each new
// repository; Missing names the directories this node does not declare
// (Open wraps domain.ErrNotSupported); Err, when set, is what Open fails
// with.
type MemBackupRepositories struct {
	Lock    bool
	Clock   ports.Clock
	Missing map[string]bool
	Err     error

	mu    sync.Mutex
	repos map[string]*MemBackupRepository
}

var (
	_ ports.BackupRepositories = (*MemBackupRepositories)(nil)
	_ ports.BackupDirs         = (*MemBackupRepositories)(nil)
)

// Has implements ports.BackupDirs: every directory but those Missing names
// is declared.
func (m *MemBackupRepositories) Has(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return name != "" && !m.Missing[name]
}

// Names implements ports.BackupDirs: the directories of the repositories
// made so far, but those Missing names.
func (m *MemBackupRepositories) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.repos {
		if dir, ok := strings.CutPrefix(p, "dir:"); ok && !m.Missing[dir] {
			out = append(out, dir)
		}
	}
	slices.Sort(out)
	return out
}

// NewMemBackupRepositories returns repositories that are all empty.
func NewMemBackupRepositories(lock bool, clock ports.Clock) *MemBackupRepositories {
	return &MemBackupRepositories{Lock: lock, Clock: clock}
}

// place is where a destination keeps its repository.
func place(d backup.Destination) string {
	if d.Kind == backup.KindFilesystem {
		return "dir:" + d.Dir
	}
	return "s3:" + d.Endpoint + "/" + d.Bucket + "/" + d.Prefix
}

// Open implements ports.BackupRepositories.
func (m *MemBackupRepositories) Open(ctx context.Context, d backup.Destination) (ports.BackupRepository, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.At(d)
}

// At returns the repository at a destination's place, made when it is
// first asked for.
func (m *MemBackupRepositories) At(d backup.Destination) (*MemBackupRepository, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return nil, m.Err
	}
	if d.Kind == backup.KindFilesystem && m.Missing[d.Dir] {
		return nil, fmt.Errorf("%w: this node declares no directory %s", domain.ErrNotSupported, d.Dir)
	}
	if m.repos == nil {
		m.repos = map[string]*MemBackupRepository{}
	}
	r := m.repos[place(d)]
	if r == nil {
		r = NewMemBackupRepository(m.Lock, m.Clock)
		m.repos[place(d)] = r
	}
	return r, nil
}
