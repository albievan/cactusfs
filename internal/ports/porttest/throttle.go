package porttest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// MemThrottleSettings is a ports.ThrottleSettingsStore in memory with the
// rules of the real store (ADR-0059 item 34): one document, replaced whole
// when the revision it names is the one stored, validated, audited with
// the change. Its local copy is the document itself: no node is behind.
type MemThrottleSettings struct {
	// Below makes every put refused as below metadata level 20.
	Below bool
	// Fail, when set, is returned by every call.
	Fail error

	mu       sync.Mutex
	settings *throttle.Settings
	audited  []audit.Record
	reads    int
}

var _ ports.ThrottleSettingsStore = (*MemThrottleSettings)(nil)

// now is the document, or the built-in one; the caller holds mu.
func (m *MemThrottleSettings) now() throttle.Settings {
	if m.settings == nil {
		return throttle.DefaultSettings()
	}
	return cloneThrottleSettings(*m.settings)
}

// cloneThrottleSettings copies a document, so that a caller that changes
// what it was given changes nothing kept.
func cloneThrottleSettings(s throttle.Settings) throttle.Settings {
	s.Entries = slices.Clone(s.Entries)
	if s.Entries == nil {
		s.Entries = []throttle.Entry{}
	}
	return s
}

// GetThrottleSettings implements ports.ThrottleSettingsStore.
func (m *MemThrottleSettings) GetThrottleSettings(context.Context) (throttle.Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return throttle.Settings{}, m.Fail
	}
	return m.now(), nil
}

// LocalThrottleSettings implements ports.ThrottleSettingsStore.
func (m *MemThrottleSettings) LocalThrottleSettings(context.Context) (throttle.Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.Fail != nil {
		return throttle.Settings{}, m.Fail
	}
	return m.now(), nil
}

// PutThrottleSettings implements ports.ThrottleSettingsStore.
func (m *MemThrottleSettings) PutThrottleSettings(_ context.Context, settings throttle.Settings, record audit.Record) (throttle.Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return throttle.Settings{}, m.Fail
	}
	if m.Below {
		return throttle.Settings{}, &ports.BelowLevelError{At: ports.Level19, Needs: ports.Level20, What: "request throttling is kept"}
	}
	if err := settings.Validate(); err != nil {
		return throttle.Settings{}, err
	}
	if stored := m.now().Revision; settings.Revision != stored {
		return throttle.Settings{}, fmt.Errorf("%w: the throttling settings are at revision %d, not %d", domain.ErrConflict, stored, settings.Revision)
	}
	next := cloneThrottleSettings(settings)
	next.Revision++
	m.settings = &next
	if record.Actor != "" {
		m.audited = append(m.audited, record)
	}
	return cloneThrottleSettings(next), nil
}

// Audited returns the records of the changes made.
func (m *MemThrottleSettings) Audited() []audit.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.audited)
}

// LocalReads counts the calls to LocalThrottleSettings.
func (m *MemThrottleSettings) LocalReads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

// Timers is a ports.Timers that tests move by hand: Wait returns once the
// clock was advanced to the time waited for. It embeds a Clock.
type Timers struct {
	*Clock

	mu      sync.Mutex
	waiters []timerWaiter
	// changed is closed and replaced each time a waiter comes.
	changed chan struct{}
}

type timerWaiter struct {
	until time.Time
	done  chan struct{}
}

var _ ports.Timers = (*Timers)(nil)

// NewTimers returns Timers whose clock reports now.
func NewTimers(now time.Time) *Timers {
	return &Timers{Clock: NewClock(now), changed: make(chan struct{})}
}

// Wait implements ports.Timers.
func (t *Timers) Wait(ctx context.Context, until time.Time) error {
	t.mu.Lock()
	if !until.After(t.Now()) {
		t.mu.Unlock()
		return ctx.Err()
	}
	w := timerWaiter{until: until, done: make(chan struct{})}
	t.waiters = append(t.waiters, w)
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		t.mu.Lock()
		t.waiters = slices.DeleteFunc(t.waiters, func(o timerWaiter) bool { return o.done == w.done })
		t.mu.Unlock()
		return ctx.Err()
	}
}

// Advance moves the clock forward by d and releases every wait it reaches.
func (t *Timers) Advance(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Clock.Advance(d)
	now := t.Now()
	t.waiters = slices.DeleteFunc(t.waiters, func(w timerWaiter) bool {
		if w.until.After(now) {
			return false
		}
		close(w.done)
		return true
	})
}

// Waiting returns how many calls of Wait are waiting.
func (t *Timers) Waiting() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiters)
}

// AwaitWaiting returns once n calls of Wait are waiting, or ctx's error.
func (t *Timers) AwaitWaiting(ctx context.Context, n int) error {
	for {
		t.mu.Lock()
		got, changed := len(t.waiters), t.changed
		t.mu.Unlock()
		if got >= n {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return fmt.Errorf("porttest.Timers: %d of %d waiting: %w", got, n, ctx.Err())
		}
	}
}

// ThrottlePeers is a ports.ThrottlePeers in memory: each node answers the
// status it was given, or the error it was given.
type ThrottlePeers struct {
	mu       sync.Mutex
	statuses map[string]throttle.NodeStatus
	errs     map[string]error
	asked    []bool
}

var _ ports.ThrottlePeers = (*ThrottlePeers)(nil)

// Set has node answer status, or fail with err when it is not nil.
func (p *ThrottlePeers) Set(node string, status throttle.NodeStatus, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.statuses == nil {
		p.statuses, p.errs = map[string]throttle.NodeStatus{}, map[string]error{}
	}
	p.statuses[node], p.errs[node] = status, err
}

// NodeThrottleStatus implements ports.ThrottlePeers.
func (p *ThrottlePeers) NodeThrottleStatus(_ context.Context, node string, top bool) (throttle.NodeStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, top)
	status, ok := p.statuses[node]
	if !ok {
		return throttle.NodeStatus{}, fmt.Errorf("%w: node %s", domain.ErrUnavailable, node)
	}
	if err := p.errs[node]; err != nil {
		return throttle.NodeStatus{}, err
	}
	if !top {
		status.Top = nil
	}
	return status, nil
}

// Asked returns the top flag of every question asked.
func (p *ThrottlePeers) Asked() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}
