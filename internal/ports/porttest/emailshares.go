package porttest

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// MemEmailShares is the table of files sent by email (ADR-0051) in memory,
// with the rules of the real store: every change is judged by the
// transitions of package share at the time of its "entry" - the clock's,
// read once under the lock - and appended to its own audit trail with its
// record, or refused and appended to nothing. It depends on no Raft schema:
// Level only says what a cluster below ports.Level16 would refuse, and below
// ports.Level17 StoreSharingDefaults.
type MemEmailShares struct {
	// Level is the metadata level of the fake's cluster; 0 is
	// ports.Level17. Below ports.Level16 every call is refused.
	Level int
	// Users, when set, is where CreateShare reads the sender's own limit
	// of shares a day (ADR-0053), as the real store reads its users; nil
	// holds every sender to the settings. Set it before the fake is used.
	Users UserReader
	// FailWrites, when set, is returned by every change before it is
	// judged.
	FailWrites error

	clock    ports.Clock
	mu       sync.Mutex
	settings *share.Settings
	codes    map[string]share.CodeRequest
	shares   map[string]share.Share
	tokens   map[string]string
	// cooldowns is when each user's last code request was voided.
	cooldowns map[string]time.Time
	trail     []audit.Record
}

var (
	_ ports.EmailShares          = (*MemEmailShares)(nil)
	_ ports.SharingSettingsStore = (*MemEmailShares)(nil)
	_ ports.AuditLog             = (*MemEmailShares)(nil)
)

// UserReader reads a user, as MemIAM does.
type UserReader interface {
	GetUser(ctx context.Context, name string) (iam.User, error)
}

// NewMemEmailShares returns an empty table whose entries take their time
// from clock.
func NewMemEmailShares(clock ports.Clock) *MemEmailShares {
	return &MemEmailShares{
		clock: clock, codes: map[string]share.CodeRequest{}, shares: map[string]share.Share{},
		tokens: map[string]string{}, cooldowns: map[string]time.Time{},
	}
}

// MetadataLevel returns the level of the fake's cluster.
func (m *MemEmailShares) MetadataLevel() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.level(), nil
}

// level is Level, or ports.Level17; the caller holds mu.
func (m *MemEmailShares) level() int {
	if m.Level == 0 {
		return ports.Level17
	}
	return m.Level
}

// below refuses every call below ports.Level16; the caller holds mu.
func (m *MemEmailShares) below() error {
	if level := m.level(); level < ports.Level16 {
		return &ports.BelowLevelError{At: level, Needs: ports.Level16, What: "files are sent by email"}
	}
	return nil
}

// read runs fn under the lock above the level.
func (m *MemEmailShares) read(fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.below(); err != nil {
		return err
	}
	return fn()
}

// change is one entry: fn judges at the entry's time and changes the state
// only when it succeeds; the record is then appended.
func (m *MemEmailShares) change(record audit.Record, fn func(now time.Time) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.below(); err != nil {
		return err
	}
	if m.FailWrites != nil {
		return m.FailWrites
	}
	if record.Actor != "" {
		if err := record.Validate(); err != nil {
			return err
		}
	}
	if err := fn(m.clock.Now()); err != nil {
		return err
	}
	m.appendLocked(record)
	return nil
}

// appendLocked appends a record with an actor to the trail; the caller
// holds mu.
func (m *MemEmailShares) appendLocked(record audit.Record) {
	if record.Actor == "" {
		return
	}
	var previous audit.Record
	if len(m.trail) > 0 {
		previous = m.trail[len(m.trail)-1]
	}
	m.trail = append(m.trail, record.Seal(previous))
}

// batchRecord is the record of a batch for one thing it did: its resource
// and details, the rest of record.
func batchRecord(record audit.Record, resource string, details map[string]string) audit.Record {
	record.Resource = resource
	merged := map[string]string{}
	for k, v := range record.Details {
		merged[k] = v
	}
	for k, v := range details {
		merged[k] = v
	}
	record.Details = merged
	return record
}

// settingsNow are the settings kept, or share.Schema16Settings; the caller
// holds mu.
func (m *MemEmailShares) settingsNow() share.Settings {
	if m.settings == nil {
		return share.Schema16Settings()
	}
	return *m.settings
}

// SharingSettingsStored implements ports.SharingSettingsStore.
func (m *MemEmailShares) SharingSettingsStored(context.Context) (bool, error) {
	var stored bool
	err := m.read(func() error {
		stored = m.settings != nil
		return nil
	})
	return stored, err
}

// StoreSharingDefaults implements ports.SharingSettingsStore: the settings
// are kept only while none are, and the record appended only then.
func (m *MemEmailShares) StoreSharingDefaults(_ context.Context, settings share.Settings, record audit.Record) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if level := m.level(); level < ports.Level17 {
		return false, &ports.BelowLevelError{At: level, Needs: ports.Level17, What: "the defaults of sharing are stored"}
	}
	if m.FailWrites != nil {
		return false, m.FailWrites
	}
	if record.Actor != "" {
		if err := record.Validate(); err != nil {
			return false, err
		}
	}
	if err := settings.Validate(); err != nil {
		return false, err
	}
	if m.settings != nil {
		return false, nil
	}
	m.settings = &settings
	m.appendLocked(record)
	return true, nil
}

// GetSharingSettings implements ports.SharingSettingsStore.
func (m *MemEmailShares) GetSharingSettings(context.Context) (share.Settings, error) {
	var s share.Settings
	err := m.read(func() error {
		s = m.settingsNow()
		return nil
	})
	return s, err
}

// PutSharingSettings implements ports.SharingSettingsStore.
func (m *MemEmailShares) PutSharingSettings(_ context.Context, settings share.Settings, record audit.Record) error {
	return m.change(record, func(time.Time) error {
		if err := settings.Validate(); err != nil {
			return err
		}
		m.settings = &settings
		return nil
	})
}

// cloneShare copies the slices a share holds, so that no caller shares
// them with the table.
func cloneShare(s share.Share) share.Share {
	e := &s.Encryption
	e.WrappedKey, e.NoncePrefix, e.Context, e.KeyCheck = bytes.Clone(e.WrappedKey), bytes.Clone(e.NoncePrefix), bytes.Clone(e.Context), bytes.Clone(e.KeyCheck)
	s.Extent.Layout.Shards = slices.Clone(s.Extent.Layout.Shards)
	return s
}

func notFound(what, id string) error {
	return fmt.Errorf("%w: %s %s", domain.ErrEntityNotFound, what, id)
}

// IssueShareCode implements ports.EmailShares.
func (m *MemEmailShares) IssueShareCode(_ context.Context, code share.CodeRequest, record audit.Record) (share.CodeRequest, error) {
	err := m.change(record, func(now time.Time) error {
		if err := code.ValidateNew(); err != nil {
			return err
		}
		if _, taken := m.codes[code.ID]; taken {
			return fmt.Errorf("%w: code request %s", domain.ErrEntityExists, code.ID)
		}
		if share.CoolingDown(now, m.cooldowns[code.User]) {
			return fmt.Errorf("%w: %s may ask for a code after %s", domain.ErrTooManyAttempts, code.User, m.cooldowns[code.User].Add(share.CodeCooldown).Format(time.RFC3339))
		}
		if m.codesSince(code.User, now.Add(-share.CodeWindow).Add(time.Nanosecond)) >= share.CodesPerWindow {
			return fmt.Errorf("%w: %s asked for %d codes in %s", domain.ErrTooManyAttempts, code.User, share.CodesPerWindow, share.CodeWindow)
		}
		code.RequestedAt, code.ExpiresAt = now, now.Add(share.CodeLife)
		m.codes[code.ID] = code
		return nil
	})
	if err != nil {
		return share.CodeRequest{}, err
	}
	return code, nil
}

// codesSince counts the code requests of user at or after t; the caller
// holds mu.
func (m *MemEmailShares) codesSince(user string, t time.Time) int {
	n := 0
	for _, c := range m.codes {
		if c.User == user && !c.RequestedAt.Before(t) {
			n++
		}
	}
	return n
}

// sharesSince counts the shares of user made at or after t; the caller
// holds mu.
func (m *MemEmailShares) sharesSince(user string, t time.Time) int {
	n := 0
	for _, s := range m.shares {
		if s.SenderUser == user && !s.CreatedAt.Before(t) {
			n++
		}
	}
	return n
}

// GetShareCode implements ports.EmailShares.
func (m *MemEmailShares) GetShareCode(_ context.Context, id string) (share.CodeRequest, error) {
	var c share.CodeRequest
	err := m.read(func() error {
		found, ok := m.codes[id]
		if !ok {
			return notFound("code request", id)
		}
		c = found
		return nil
	})
	return c, err
}

// FailShareCode implements ports.EmailShares.
func (m *MemEmailShares) FailShareCode(_ context.Context, id string, record audit.Record) (share.CodeRequest, error) {
	var out share.CodeRequest
	err := m.change(record, func(now time.Time) error {
		c, ok := m.codes[id]
		if !ok {
			return notFound("code request", id)
		}
		next, err := c.Fail(now)
		if err != nil {
			return err
		}
		if next.State == share.CodeVoided {
			m.cooldowns[next.User] = now
		}
		m.codes[id], out = next, next
		return nil
	})
	return out, err
}

// CreateShare implements ports.EmailShares.
func (m *MemEmailShares) CreateShare(ctx context.Context, s share.Share, codeID string, record audit.Record) (share.Share, error) {
	var out share.Share
	err := m.change(record, func(now time.Time) error {
		if err := s.ValidateNew(); err != nil {
			return err
		}
		code, ok := m.codes[codeID]
		if !ok || code.User != s.SenderUser {
			return fmt.Errorf("%w: code request %s", domain.ErrCodeSpent, codeID)
		}
		consumed, err := code.Consume(now, s.Object)
		if err != nil {
			return err
		}
		if _, taken := m.shares[s.ID]; taken {
			return fmt.Errorf("%w: share %s", domain.ErrEntityExists, s.ID)
		}
		if _, taken := m.tokens[s.TokenHash]; taken {
			return fmt.Errorf("%w: the token of share %s", domain.ErrEntityExists, s.ID)
		}
		if limit := m.perDayOf(ctx, s).MaxSharesPerDay; m.sharesSince(s.SenderUser, now.Add(-24*time.Hour).Add(time.Nanosecond)) >= limit {
			return fmt.Errorf("%w: %s sent %d files in 24 hours", domain.ErrTooManyAttempts, s.SenderUser, limit)
		}
		s = s.Made(now)
		m.codes[codeID] = consumed
		m.shares[s.ID], m.tokens[s.TokenHash] = cloneShare(s), s.ID
		out = cloneShare(s)
		return nil
	})
	return out, err
}

// perDayOf returns the settings as they hold for the sender of s: their own
// limits when Users has the user and the user is the one of the share's
// SenderUserCreatedAt, the settings otherwise; the caller holds mu.
func (m *MemEmailShares) perDayOf(ctx context.Context, s share.Share) share.Settings {
	settings := m.settingsNow()
	if m.Users == nil {
		return settings
	}
	user, err := m.Users.GetUser(ctx, s.SenderUser)
	if err != nil || !user.CreatedAt.Equal(s.SenderUserCreatedAt) {
		return settings
	}
	return settings.ForUser(user.MaxShareBytes, user.MaxSharesPerDay)
}

// transition is one entry that moves a share by step.
func (m *MemEmailShares) transition(id string, record audit.Record, step func(s share.Share, now time.Time) (share.Share, error)) (share.Share, error) {
	var out share.Share
	err := m.change(record, func(now time.Time) error {
		s, ok := m.shares[id]
		if !ok {
			return notFound("share", id)
		}
		next, err := step(s, now)
		if err != nil {
			return err
		}
		m.shares[id] = cloneShare(next)
		out = cloneShare(next)
		return nil
	})
	return out, err
}

// PackShare implements ports.EmailShares.
func (m *MemEmailShares) PackShare(_ context.Context, id string, pkg ports.SharePackage, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, _ time.Time) (share.Share, error) {
		return s.Packed(pkg.Extent, pkg.Encryption, pkg.ArchiveSize)
	})
}

// IsDataReferenced reports whether a share that has not ended names the
// extent dataID, as the real store answers it through
// ObjectIndex.IsDataReferenced.
func (m *MemEmailShares) IsDataReferenced(dataID object.ID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.shares {
		if !s.Status.Final() && s.Extent.DataID == dataID {
			return true
		}
	}
	return false
}

// MarkShareSent implements ports.EmailShares.
func (m *MemEmailShares) MarkShareSent(_ context.Context, id string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, now time.Time) (share.Share, error) {
		return s.Sent(now, m.settingsNow().LinkTTL)
	})
}

// MarkShareFailed implements ports.EmailShares.
func (m *MemEmailShares) MarkShareFailed(_ context.Context, id string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, share.Share.BuildFailed)
}

// ShareByTokenHash implements ports.EmailShares.
func (m *MemEmailShares) ShareByTokenHash(_ context.Context, tokenHash string) (share.Share, error) {
	var out share.Share
	err := m.read(func() error {
		id, ok := m.tokens[tokenHash]
		if !ok {
			// The hash is not repeated: it is as good as the token.
			return notFound("share of the token", "given")
		}
		out = cloneShare(m.shares[id])
		return nil
	})
	return out, err
}

// GetShare implements ports.EmailShares.
func (m *MemEmailShares) GetShare(_ context.Context, id string) (share.Share, error) {
	var out share.Share
	err := m.read(func() error {
		s, ok := m.shares[id]
		if !ok {
			return notFound("share", id)
		}
		out = cloneShare(s)
		return nil
	})
	return out, err
}

// newestFirst orders shares by when they were made, newest first, and by
// ID among those made at once: the order of ListShares and of its cursor.
func newestFirst(a, b share.Share) int {
	if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(b.ID, a.ID)
}

// ListShares implements ports.EmailShares. The cursor is the ID of the
// last share of the page before.
func (m *MemEmailShares) ListShares(_ context.Context, f ports.ShareFilter) ([]share.Share, string, error) {
	if f.Limit < 0 || f.Limit > ports.MaxSharesListed {
		return nil, "", fmt.Errorf("%w: a page holds 1 to %d shares", domain.ErrInvalidArgument, ports.MaxSharesListed)
	}
	limit := cmp.Or(f.Limit, ports.MaxSharesListed)
	var page []share.Share
	next := ""
	err := m.read(func() error {
		var after *share.Share
		if f.After != "" {
			s, ok := m.shares[f.After]
			if !ok {
				return fmt.Errorf("%w: the cursor names no share", domain.ErrInvalidArgument)
			}
			after = &s
		}
		var chosen []share.Share
		for _, s := range m.shares {
			switch {
			case f.Sender != "" && s.SenderUser != f.Sender,
				!f.SenderCreatedAt.IsZero() && !s.SenderUserCreatedAt.Equal(f.SenderCreatedAt),
				f.Status != "" && s.Status != f.Status,
				f.Bucket != "" && s.Object.Bucket != f.Bucket,
				!f.From.IsZero() && s.CreatedAt.Before(f.From),
				!f.To.IsZero() && !s.CreatedAt.Before(f.To),
				after != nil && newestFirst(s, *after) <= 0:
				continue
			}
			chosen = append(chosen, s)
		}
		slices.SortFunc(chosen, newestFirst)
		if len(chosen) > limit {
			chosen = chosen[:limit]
			next = chosen[limit-1].ID
		}
		for _, s := range chosen {
			page = append(page, cloneShare(s))
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return page, next, nil
}

// FailShareOTP implements ports.EmailShares.
func (m *MemEmailShares) FailShareOTP(_ context.Context, id string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, share.Share.FailOTP)
}

// ClaimShare implements ports.EmailShares.
func (m *MemEmailShares) ClaimShare(_ context.Context, id, ticketHash string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, now time.Time) (share.Share, error) {
		return s.Claim(now, ticketHash, share.ClaimLease)
	})
}

// RenewShareClaim implements ports.EmailShares.
func (m *MemEmailShares) RenewShareClaim(_ context.Context, id, ticketHash string, open bool, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, now time.Time) (share.Share, error) {
		return s.Renew(now, ticketHash, share.RenewLease, open)
	})
}

// CompleteShare implements ports.EmailShares.
func (m *MemEmailShares) CompleteShare(_ context.Context, id, ticketHash string, ip netip.Addr, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, now time.Time) (share.Share, error) {
		return s.Complete(now, ticketHash, ip)
	})
}

// RevokeShare implements ports.EmailShares.
func (m *MemEmailShares) RevokeShare(_ context.Context, id string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, share.Share.Revoke)
}

// VoidShare implements ports.EmailShares.
func (m *MemEmailShares) VoidShare(_ context.Context, id, reason string, record audit.Record) (share.Share, error) {
	return m.transition(id, record, func(s share.Share, now time.Time) (share.Share, error) {
		return s.Void(now, reason)
	})
}

// boundedLimit holds a batch to 1..most.
func boundedLimit(limit, most int) (int, error) {
	if limit < 1 || limit > most {
		return 0, fmt.Errorf("%w: a batch is 1 to %d", domain.ErrInvalidArgument, most)
	}
	return limit, nil
}

// ExpireShares implements ports.EmailShares. The due shares are taken
// earliest deadline first; each ended is audited in the "entry".
func (m *MemEmailShares) ExpireShares(_ context.Context, limit int, record audit.Record) ([]share.Share, error) {
	limit, err := boundedLimit(limit, ports.MaxSharesExpiredAtOnce)
	if err != nil {
		return nil, err
	}
	if record.Actor != "" {
		if err := record.Validate(); err != nil {
			return nil, err
		}
	}
	var ended []share.Share
	err = m.change(audit.Record{}, func(now time.Time) error {
		due := m.due(now)
		for _, s := range due[:min(limit, len(due))] {
			next, err := s.Expire(now)
			if err != nil {
				return err
			}
			m.shares[s.ID] = next
			ended = append(ended, cloneShare(next))
			m.appendLocked(batchRecord(record, "email-share/"+s.ID, map[string]string{"status": string(next.Status)}))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ended, nil
}

// due returns the shares due at now, earliest deadline first; the caller
// holds mu.
func (m *MemEmailShares) due(now time.Time) []share.Share {
	var due []share.Share
	for _, s := range m.shares {
		if s.Due(now) {
			due = append(due, s)
		}
	}
	slices.SortFunc(due, func(a, b share.Share) int {
		if c := a.Deadline().Compare(b.Deadline()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return due
}

// purgeable returns the records of shares that may be purged at now,
// oldest end first; the caller holds mu.
func (m *MemEmailShares) purgeable(now time.Time) []share.Share {
	retention := m.settingsNow().RecordRetention
	var old []share.Share
	for _, s := range m.shares {
		if s.Purgeable(now, retention) {
			old = append(old, s)
		}
	}
	slices.SortFunc(old, func(a, b share.Share) int { return a.EndedAt.Compare(b.EndedAt) })
	return old
}

// PurgeShares implements ports.EmailShares.
func (m *MemEmailShares) PurgeShares(_ context.Context, limit int, record audit.Record) (int, error) {
	limit, err := boundedLimit(limit, ports.MaxSharesPurgedAtOnce)
	if err != nil {
		return 0, err
	}
	if record.Actor != "" {
		if err := record.Validate(); err != nil {
			return 0, err
		}
	}
	purged := 0
	err = m.change(audit.Record{}, func(now time.Time) error {
		old := m.purgeable(now)
		for _, s := range old[:min(limit, len(old))] {
			delete(m.shares, s.ID)
			delete(m.tokens, s.TokenHash)
			purged++
		}
		for id, c := range m.codes {
			if c.RequestedAt.Before(now.Add(-24 * time.Hour)) {
				delete(m.codes, id)
			}
		}
		for user, at := range m.cooldowns {
			if !share.CoolingDown(now, at) {
				delete(m.cooldowns, user)
			}
		}
		if purged > 0 {
			m.appendLocked(batchRecord(record, record.Resource, map[string]string{"purged": strconv.Itoa(purged)}))
		}
		return nil
	})
	return purged, err
}

// SharesDue implements ports.EmailShares.
func (m *MemEmailShares) SharesDue(_ context.Context, now time.Time) (bool, bool, error) {
	var expire, purge bool
	err := m.read(func() error {
		expire, purge = len(m.due(now)) > 0, len(m.purgeable(now)) > 0
		for _, c := range m.codes {
			purge = purge || c.RequestedAt.Before(now.Add(-24*time.Hour))
		}
		for _, at := range m.cooldowns {
			purge = purge || !share.CoolingDown(now, at)
		}
		return nil
	})
	return expire, purge, err
}

// SharesSentSince implements ports.EmailShares.
func (m *MemEmailShares) SharesSentSince(_ context.Context, user string, t time.Time) (int, error) {
	n := 0
	err := m.read(func() error {
		n = m.sharesSince(user, t)
		return nil
	})
	return n, err
}

// CodesRequestedSince implements ports.EmailShares.
func (m *MemEmailShares) CodesRequestedSince(_ context.Context, user string, t time.Time) (int, error) {
	n := 0
	err := m.read(func() error {
		n = m.codesSince(user, t)
		return nil
	})
	return n, err
}

// AppendAudit implements ports.AuditLog.
func (m *MemEmailShares) AppendAudit(_ context.Context, record audit.Record) error {
	return m.change(record, func(time.Time) error { return nil })
}

// ListAudit implements ports.AuditLog.
func (m *MemEmailShares) ListAudit(_ context.Context, after uint64, limit int) ([]audit.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > ports.MaxAuditPage {
		limit = ports.MaxAuditPage
	}
	var out []audit.Record
	for _, r := range m.trail {
		if r.Sequence > after && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

// LatestAuditSequence implements ports.AuditLog.
func (m *MemEmailShares) LatestAuditSequence(context.Context) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.trail) == 0 {
		return 0, nil
	}
	return m.trail[len(m.trail)-1].Sequence, nil
}
