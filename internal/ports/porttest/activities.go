package porttest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// MemActivities is a ports.ActivityStore in memory, with the rules of the
// domain applied as the replicated state applies them, on Now's time.
// Stored says whether the cluster is at level 10.
type MemActivities struct {
	mu      sync.Mutex
	records map[string]activity.Record
	keys    map[string][]string
	Now     func() time.Time
	// Off, when set, is a cluster below level 10: nothing is stored.
	Off bool
}

// NewMemActivities returns an empty store at level 10.
func NewMemActivities(now func() time.Time) *MemActivities {
	return &MemActivities{records: map[string]activity.Record{}, keys: map[string][]string{}, Now: now}
}

// ruleError maps a refusal of the domain's rules to the errors of the port.
func ruleError(err error) error {
	switch {
	case errors.Is(err, activity.ErrNotOwner), errors.Is(err, activity.ErrEnded):
		return fmt.Errorf("%w: %w", domain.ErrConflict, err)
	case errors.Is(err, activity.ErrTooMany):
		return fmt.Errorf("%w: %w", domain.ErrTooManyRequests, err)
	case errors.Is(err, activity.ErrInvalid), errors.Is(err, activity.ErrIllegalTransition):
		return fmt.Errorf("%w: %w", domain.ErrInvalidArgument, err)
	}
	return err
}

func (m *MemActivities) off() error {
	if m.Off {
		return fmt.Errorf("%w: deletions are stored from metadata level 10", domain.ErrUnavailable)
	}
	return nil
}

// ActivitiesStored implements ports.ActivityStore.
func (m *MemActivities) ActivitiesStored(context.Context) (bool, error) {
	return !m.Off, nil
}

// CreateActivity implements ports.ActivityStore.
func (m *MemActivities) CreateActivity(_ context.Context, r activity.Record, keys []string) (activity.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.off(); err != nil {
		return activity.Record{}, err
	}
	if len(keys) > activity.MaxKeysPerRequest {
		return activity.Record{}, ruleError(activity.ErrInvalid)
	}
	// What the keys weigh is the store's to count, as the state's is.
	r.KeyBytes = 0
	for _, k := range keys {
		r.KeyBytes += len(k)
	}
	stored := make([]activity.Record, 0, len(m.records))
	for _, other := range m.records {
		stored = append(stored, other)
	}
	created, err := activity.Create(stored, r, m.Now())
	if err != nil {
		return activity.Record{}, ruleError(err)
	}
	m.records[created.ID] = created
	if len(keys) > 0 {
		m.keys[created.ID] = slices.Clone(keys)
	}
	m.prune()
	return created, nil
}

// change applies a rule to one record.
func (m *MemActivities) change(id string, rule func(activity.Record) (activity.Record, error)) (activity.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.off(); err != nil {
		return activity.Record{}, err
	}
	r, ok := m.records[id]
	if !ok {
		return activity.Record{}, fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
	}
	next, err := rule(r)
	if err != nil {
		return activity.Record{}, ruleError(err)
	}
	m.records[id] = next
	if next.State.Final() {
		delete(m.keys, id)
		m.prune()
	}
	return next, nil
}

// ClaimActivity implements ports.ActivityStore.
func (m *MemActivities) ClaimActivity(_ context.Context, id, node string, fromEpoch uint64) (activity.Record, error) {
	return m.change(id, func(r activity.Record) (activity.Record, error) { return activity.Claim(r, node, fromEpoch, m.Now()) })
}

// CheckpointActivity implements ports.ActivityStore.
func (m *MemActivities) CheckpointActivity(_ context.Context, id, node string, epoch uint64, p activity.Progress) (activity.Record, error) {
	return m.change(id, func(r activity.Record) (activity.Record, error) {
		return activity.Checkpoint(r, node, epoch, p, m.Now())
	})
}

// CancelActivity implements ports.ActivityStore.
func (m *MemActivities) CancelActivity(_ context.Context, id, by string) (activity.Record, error) {
	return m.change(id, func(r activity.Record) (activity.Record, error) { return activity.RequestCancel(r, by, m.Now()), nil })
}

// EndActivity implements ports.ActivityStore.
func (m *MemActivities) EndActivity(
	_ context.Context, id, node string, epoch uint64, final activity.State, reason string, p activity.Progress,
) (activity.Record, error) {
	return m.change(id, func(r activity.Record) (activity.Record, error) {
		return activity.End(r, node, epoch, final, reason, p, m.Now())
	})
}

// GetActivity implements ports.ActivityStore.
func (m *MemActivities) GetActivity(_ context.Context, id string) (activity.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok {
		return activity.Record{}, fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
	}
	return r, nil
}

// ListActivities implements ports.ActivityStore.
func (m *MemActivities) ListActivities(context.Context) ([]activity.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]activity.Record, 0, len(m.records))
	for _, r := range m.records {
		out = append(out, r)
	}
	slices.SortFunc(out, func(x, y activity.Record) int { return x.CreatedAt.Compare(y.CreatedAt) })
	return out, nil
}

// ActivityKeys implements ports.ActivityStore.
func (m *MemActivities) ActivityKeys(_ context.Context, id string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.keys[id]), nil
}

// prune forgets what the rules say to. m.mu is held.
func (m *MemActivities) prune() {
	stored := make([]activity.Record, 0, len(m.records))
	for _, r := range m.records {
		stored = append(stored, r)
	}
	for _, id := range activity.Prune(stored, m.Now()) {
		delete(m.records, id)
		delete(m.keys, id)
	}
}
