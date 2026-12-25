package porttest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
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
