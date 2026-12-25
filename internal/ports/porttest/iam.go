package porttest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// MemIAM is an in-memory ports.IAMStore, ports.AuditLog and
// ports.SessionStore with the rules of the real one.
type MemIAM struct {
	mu          sync.Mutex
	users       map[string]iam.User
	groups      map[string]iam.Group
	roles       map[string]iam.Role
	policies    map[string]iam.Policy
	keys        map[string]iam.APIKey
	idempotency map[string]ports.IdempotencyRecord
	sessions    map[string]ports.Session
	trail       []audit.Record
	// mail and resets are of schema 7 (mail.go).
	mail   *ports.StoredMailSettings
	resets map[string]ports.ResetToken
	// uploadSettings are of schema 13 (schema13.go); nil while none were
	// set.
	uploadSettings *object.UploadSettings
	// signIns are the last sign-ins of users, of schema 14 (schema14.go).
	signIns map[string]time.Time
	// IAMLevel, when set, is the metadata level of the fake's cluster as
	// its identities see it, in place of the newest (ports.Level17). Below
	// ports.Level13 the settings of uploads and a user with an upload
	// limit are domain.ErrUnavailable, as in the real store; below
	// ports.Level14 a sign-in records no time; below ports.Level17 a user
	// with sharing limits of their own is a *ports.BelowLevelError. Set it
	// before the fake is used.
	IAMLevel int
	// Now is the time a redemption is decided at; time.Now when nil.
	Now func() time.Time

	// FailWrites, when set, is returned by every change.
	FailWrites error
}

var (
	_ ports.IAMStore     = (*MemIAM)(nil)
	_ ports.AuditLog     = (*MemIAM)(nil)
	_ ports.SessionStore = (*MemIAM)(nil)
)

// NewMemIAM returns an empty MemIAM.
func NewMemIAM() *MemIAM {
	return &MemIAM{
		users: map[string]iam.User{}, groups: map[string]iam.Group{}, roles: map[string]iam.Role{},
		policies: map[string]iam.Policy{}, keys: map[string]iam.APIKey{}, sessions: map[string]ports.Session{},
		signIns: map[string]time.Time{},
	}
}

// change runs a change and, when it took effect, appends its audit record.
func (m *MemIAM) change(record audit.Record, fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites != nil {
		return m.FailWrites
	}
	if record.Actor != "" {
		if err := record.Validate(); err != nil {
			return err
		}
	}
	if err := fn(); err != nil {
		return err
	}
	if record.Actor != "" {
		var previous audit.Record
		if len(m.trail) > 0 {
			previous = m.trail[len(m.trail)-1]
		}
		m.trail = append(m.trail, record.Seal(previous))
	}
	return nil
}

func put[V any](entities map[string]V, name, what string, create bool, value V) error {
	_, present := entities[name]
	switch {
	case create && present:
		return fmt.Errorf("%w: %s %s", domain.ErrEntityExists, what, name)
	case !create && !present:
		return fmt.Errorf("%w: %s %s", domain.ErrEntityNotFound, what, name)
	}
	entities[name] = value
	return nil
}

func sorted[V any](entities map[string]V) []V {
	names := make([]string, 0, len(entities))
	for name := range entities {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]V, len(names))
	for i, name := range names {
		out[i] = entities[name]
	}
	return out
}

func (m *MemIAM) rolesExist(names []string) error {
	for _, name := range names {
		if _, ok := m.roles[name]; !ok && !iam.IsBuiltIn(name) {
			return fmt.Errorf("%w: role %s", domain.ErrEntityNotFound, name)
		}
	}
	return nil
}

// PutUser implements ports.IAMStore.
func (m *MemIAM) PutUser(_ context.Context, u iam.User, create bool, record audit.Record) error {
	return m.putUser(u, create, "", false, record)
}

// ReplaceUser implements ports.IAMStore.
func (m *MemIAM) ReplaceUser(_ context.Context, u iam.User, version string, keepPassword bool, record audit.Record) error {
	if version == "" {
		return fmt.Errorf("%w: no version to match", domain.ErrInvalidArgument)
	}
	return m.putUser(u, false, version, keepPassword, record)
}

// putUser checks in the order the state machine of raftmeta does: what the
// user names, then the version.
func (m *MemIAM) putUser(u iam.User, create bool, version string, keepPassword bool, record audit.Record) error {
	if err := u.Validate(); err != nil {
		return err
	}
	return m.change(record, func() error {
		if u.MaxUploadBytes != 0 {
			// A limit is of schema 13 (ADR-0046).
			if err := m.belowLevel13(); err != nil {
				return err
			}
		}
		if u.MaxShareBytes != 0 || u.MaxSharesPerDay != 0 {
			// Sharing limits are of schema 17 (ADR-0053).
			if err := m.belowLevel17(); err != nil {
				return err
			}
		}
		for _, name := range u.Policies {
			if _, ok := m.policies[name]; !ok && !iam.IsBuiltIn(name) {
				return fmt.Errorf("%w: policy %s", domain.ErrEntityNotFound, name)
			}
		}
		for _, name := range u.Groups {
			if _, ok := m.groups[name]; !ok {
				return fmt.Errorf("%w: group %s", domain.ErrEntityNotFound, name)
			}
		}
		if err := m.rolesExist(u.Roles); err != nil {
			return err
		}
		if version != "" {
			stored, ok := m.users[u.Name]
			if !ok {
				return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, u.Name)
			}
			if stored.Version() != version {
				return fmt.Errorf("%w: user %s was changed since it was read", domain.ErrPreconditionFailed, u.Name)
			}
			if keepPassword {
				u.PasswordHash = stored.PasswordHash
			}
		}
		// A change of password or of email address, or a user disabled,
		// makes their reset tokens go.
		if stored, ok := m.users[u.Name]; ok && (stored.PasswordHash != u.PasswordHash || stored.Email != u.Email || u.Disabled) {
			m.dropResets(u.Name)
		}
		// The last sign-in is the sign-in's to write (ADR-0047).
		u.LastSignInAt = time.Time{}
		return put(m.users, u.Name, "user", create, u)
	})
}

// DeleteUser implements ports.IAMStore.
func (m *MemIAM) DeleteUser(_ context.Context, name string, record audit.Record) error {
	return m.change(record, func() error {
		if _, ok := m.users[name]; !ok {
			return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, name)
		}
		for id, key := range m.keys {
			if key.Owner == name {
				delete(m.keys, id)
			}
		}
		for hash, session := range m.sessions {
			if session.User == name {
				delete(m.sessions, hash)
			}
		}
		delete(m.signIns, name)
		delete(m.users, name)
		return nil
	})
}

// GetUser implements ports.IAMStore.
func (m *MemIAM) GetUser(_ context.Context, name string) (iam.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user, ok := m.users[name]
	if !ok {
		return iam.User{}, fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, name)
	}
	return m.withSignIn(user), nil
}

// ListUsers implements ports.IAMStore.
func (m *MemIAM) ListUsers(context.Context) ([]iam.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	users := sorted(m.users)
	for i, u := range users {
		users[i] = m.withSignIn(u)
	}
	return users, nil
}

// PutGroup implements ports.IAMStore.
func (m *MemIAM) PutGroup(_ context.Context, g iam.Group, create bool, record audit.Record) error {
	return m.putGroup(g, create, "", record)
}

// ReplaceGroup implements ports.IAMStore.
func (m *MemIAM) ReplaceGroup(_ context.Context, g iam.Group, version string, record audit.Record) error {
	if version == "" {
		return fmt.Errorf("%w: no version to match", domain.ErrInvalidArgument)
	}
	return m.putGroup(g, false, version, record)
}

func (m *MemIAM) putGroup(g iam.Group, create bool, version string, record audit.Record) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return m.change(record, func() error {
		if err := m.rolesExist(g.Roles); err != nil {
			return err
		}
		if version != "" {
			stored, ok := m.groups[g.Name]
			if !ok {
				return fmt.Errorf("%w: group %s", domain.ErrEntityNotFound, g.Name)
			}
			if stored.Version() != version {
				return fmt.Errorf("%w: group %s was changed since it was read", domain.ErrPreconditionFailed, g.Name)
			}
		}
		return put(m.groups, g.Name, "group", create, g)
	})
}

// DeleteGroup implements ports.IAMStore.
func (m *MemIAM) DeleteGroup(_ context.Context, name string, record audit.Record) error {
	return m.change(record, func() error {
		if _, ok := m.groups[name]; !ok {
			return fmt.Errorf("%w: group %s", domain.ErrEntityNotFound, name)
		}
		for _, user := range m.users {
			if slices.Contains(user.Groups, name) {
				return fmt.Errorf("%w: group %s has members", domain.ErrEntityInUse, name)
			}
		}
		delete(m.groups, name)
		return nil
	})
}

// GetGroup implements ports.IAMStore.
func (m *MemIAM) GetGroup(_ context.Context, name string) (iam.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	group, ok := m.groups[name]
	if !ok {
		return iam.Group{}, fmt.Errorf("%w: group %s", domain.ErrEntityNotFound, name)
	}
	return group, nil
}

// ListGroups implements ports.IAMStore.
func (m *MemIAM) ListGroups(context.Context) ([]iam.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sorted(m.groups), nil
}

// PutRole implements ports.IAMStore.
func (m *MemIAM) PutRole(_ context.Context, r iam.Role, create bool, record audit.Record) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if iam.IsBuiltIn(r.Name) {
		return fmt.Errorf("%w: %s is a built-in role", domain.ErrInvalidArgument, r.Name)
	}
	return m.change(record, func() error {
		for _, name := range r.Policies {
			if _, ok := m.policies[name]; !ok && !iam.IsBuiltIn(name) {
				return fmt.Errorf("%w: policy %s", domain.ErrEntityNotFound, name)
			}
		}
		return put(m.roles, r.Name, "role", create, r)
	})
}

// DeleteRole implements ports.IAMStore.
func (m *MemIAM) DeleteRole(_ context.Context, name string, record audit.Record) error {
	if iam.IsBuiltIn(name) {
		return fmt.Errorf("%w: %s is a built-in role", domain.ErrInvalidArgument, name)
	}
	return m.change(record, func() error {
		if _, ok := m.roles[name]; !ok {
			return fmt.Errorf("%w: role %s", domain.ErrEntityNotFound, name)
		}
		for _, user := range m.users {
			if slices.Contains(user.Roles, name) {
				return fmt.Errorf("%w: role %s is held by a user", domain.ErrEntityInUse, name)
			}
		}
		for _, group := range m.groups {
			if slices.Contains(group.Roles, name) {
				return fmt.Errorf("%w: role %s is held by a group", domain.ErrEntityInUse, name)
			}
		}
		delete(m.roles, name)
		return nil
	})
}

// GetRole implements ports.IAMStore.
func (m *MemIAM) GetRole(_ context.Context, name string) (iam.Role, error) {
	if role, ok := iam.BuiltInRoles()[name]; ok {
		return role, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	role, ok := m.roles[name]
	if !ok {
		return iam.Role{}, fmt.Errorf("%w: role %s", domain.ErrEntityNotFound, name)
	}
	return role, nil
}

// ListRoles implements ports.IAMStore.
func (m *MemIAM) ListRoles(context.Context) ([]iam.Role, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append(sorted(iam.BuiltInRoles()), sorted(m.roles)...), nil
}

// PutPolicy implements ports.IAMStore.
func (m *MemIAM) PutPolicy(_ context.Context, p iam.Policy, create bool, record audit.Record) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if iam.IsBuiltIn(p.Name) {
		return fmt.Errorf("%w: %s is a built-in policy", domain.ErrInvalidArgument, p.Name)
	}
	return m.change(record, func() error { return put(m.policies, p.Name, "policy", create, p) })
}

// DeletePolicy implements ports.IAMStore.
func (m *MemIAM) DeletePolicy(_ context.Context, name string, record audit.Record) error {
	if iam.IsBuiltIn(name) {
		return fmt.Errorf("%w: %s is a built-in policy", domain.ErrInvalidArgument, name)
	}
	return m.change(record, func() error {
		if _, ok := m.policies[name]; !ok {
			return fmt.Errorf("%w: policy %s", domain.ErrEntityNotFound, name)
		}
		for _, role := range m.roles {
			if slices.Contains(role.Policies, name) {
				return fmt.Errorf("%w: policy %s is part of a role", domain.ErrEntityInUse, name)
			}
		}
		for _, user := range m.users {
			if slices.Contains(user.Policies, name) {
				return fmt.Errorf("%w: policy %s is held by a user", domain.ErrEntityInUse, name)
			}
		}
		delete(m.policies, name)
		return nil
	})
}

// GetPolicy implements ports.IAMStore.
func (m *MemIAM) GetPolicy(_ context.Context, name string) (iam.Policy, error) {
	if doc, ok := iam.BuiltInPolicies()[name]; ok {
		return iam.Policy{Name: name, Document: doc, BuiltIn: true}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	policy, ok := m.policies[name]
	if !ok {
		return iam.Policy{}, fmt.Errorf("%w: policy %s", domain.ErrEntityNotFound, name)
	}
	return policy, nil
}

// ListPolicies implements ports.IAMStore.
func (m *MemIAM) ListPolicies(context.Context) ([]iam.Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	builtIn := map[string]iam.Policy{}
	for name, doc := range iam.BuiltInPolicies() {
		builtIn[name] = iam.Policy{Name: name, Document: doc, BuiltIn: true}
	}
	return append(sorted(builtIn), sorted(m.policies)...), nil
}

// CreateAPIKey implements ports.IAMStore.
func (m *MemIAM) CreateAPIKey(_ context.Context, k iam.APIKey, record audit.Record) error {
	if err := k.Validate(); err != nil {
		return err
	}
	return m.change(record, func() error {
		if _, ok := m.users[k.Owner]; !ok {
			return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, k.Owner)
		}
		return put(m.keys, k.AccessKeyID, "API key", true, k)
	})
}

// DeleteAPIKey implements ports.IAMStore.
func (m *MemIAM) DeleteAPIKey(_ context.Context, accessKeyID string, record audit.Record) error {
	return m.change(record, func() error {
		if _, ok := m.keys[accessKeyID]; !ok {
			return fmt.Errorf("%w: API key %s", domain.ErrEntityNotFound, accessKeyID)
		}
		delete(m.keys, accessKeyID)
		return nil
	})
}

// ListAPIKeys implements ports.IAMStore.
func (m *MemIAM) ListAPIKeys(_ context.Context, owner string) ([]iam.APIKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []iam.APIKey
	for _, key := range sorted(m.keys) {
		if owner == "" || key.Owner == owner {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// TouchAPIKey implements ports.IAMStore.
func (m *MemIAM) TouchAPIKey(_ context.Context, accessKeyID string, usedAt time.Time) error {
	return m.change(audit.Record{}, func() error {
		if key, ok := m.keys[accessKeyID]; ok && usedAt.After(key.LastUsedAt) {
			key.LastUsedAt = usedAt.UTC()
			m.keys[accessKeyID] = key
		}
		return nil
	})
}

// resolve returns a user, the documents of every policy that applies and
// their names, in the same order.
func (m *MemIAM) resolve(name string) (iam.User, []iam.Document, []string, error) {
	user, ok := m.users[name]
	if !ok {
		return iam.User{}, nil, nil, fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, name)
	}
	var groups []iam.Group
	for _, groupName := range user.Groups {
		if group, ok := m.groups[groupName]; ok {
			groups = append(groups, group)
		}
	}
	// The user's own policies (PLAN Goal AA), then those of their roles.
	policyNames := slices.Clone(user.Policies)
	for _, roleName := range iam.RoleNames(user, groups) {
		if iam.IsBuiltIn(roleName) {
			policyNames = append(policyNames, roleName)
		} else if role, ok := m.roles[roleName]; ok {
			policyNames = append(policyNames, role.Policies...)
		}
	}
	slices.Sort(policyNames)
	var documents []iam.Document
	var names []string
	for _, policyName := range slices.Compact(policyNames) {
		if doc, ok := iam.BuiltInPolicies()[policyName]; ok {
			documents, names = append(documents, doc), append(names, policyName)
		} else if policy, ok := m.policies[policyName]; ok {
			documents, names = append(documents, policy.Document), append(names, policyName)
		}
	}
	return user, documents, names, nil
}

// ResolveIdentity implements ports.IAMStore.
func (m *MemIAM) ResolveIdentity(_ context.Context, accessKeyID string) (iam.Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.keys[accessKeyID]
	if !ok {
		return iam.Identity{}, domain.ErrCredentialNotFound
	}
	user, documents, names, err := m.resolve(key.Owner)
	if err != nil {
		return iam.Identity{}, err
	}
	return iam.Identity{Key: key, User: user, Policies: documents, PolicyNames: names}, nil
}

// ResolveUser implements ports.IAMStore.
func (m *MemIAM) ResolveUser(_ context.Context, name string) (iam.Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user, documents, names, err := m.resolve(name)
	if err != nil {
		return iam.Identity{}, err
	}
	return iam.Identity{User: user, Policies: documents, PolicyNames: names}, nil
}

// AppendAudit implements ports.AuditLog.
func (m *MemIAM) AppendAudit(_ context.Context, record audit.Record) error {
	if record.Actor == "" {
		return fmt.Errorf("%w: an audit record needs an actor", domain.ErrInvalidArgument)
	}
	return m.change(record, func() error { return nil })
}

// ListAudit implements ports.AuditLog.
func (m *MemIAM) ListAudit(_ context.Context, after uint64, limit int) ([]audit.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > ports.MaxAuditPage {
		limit = ports.MaxAuditPage
	}
	var records []audit.Record
	for _, record := range m.trail {
		if record.Sequence > after && len(records) < limit {
			records = append(records, record)
		}
	}
	return records, nil
}

// LatestAuditSequence implements ports.AuditLog.
func (m *MemIAM) LatestAuditSequence(_ context.Context) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.trail) == 0 {
		return 0, nil
	}
	return m.trail[len(m.trail)-1].Sequence, nil
}

// Tamper changes a stored audit record in place, as an attacker with access
// to the state would.
func (m *MemIAM) Tamper(sequence uint64, change func(*audit.Record)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.trail {
		if m.trail[i].Sequence == sequence {
			change(&m.trail[i])
		}
	}
}

// PutSession implements ports.SessionStore.
func (m *MemIAM) PutSession(_ context.Context, s ports.Session, record audit.Record) error {
	return m.change(record, func() error {
		if _, ok := m.users[s.User]; !ok {
			return fmt.Errorf("%w: user %s", domain.ErrEntityNotFound, s.User)
		}
		m.sessions[s.TokenHash] = s
		return nil
	})
}

// GetSession implements ports.SessionStore.
func (m *MemIAM) GetSession(_ context.Context, tokenHash string) (ports.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[tokenHash]
	if !ok {
		return ports.Session{}, fmt.Errorf("%w: session", domain.ErrEntityNotFound)
	}
	return session, nil
}

// DeleteSession implements ports.SessionStore.
func (m *MemIAM) DeleteSession(_ context.Context, tokenHash string, record audit.Record) error {
	return m.change(record, func() error {
		delete(m.sessions, tokenHash)
		return nil
	})
}

// DeleteExpiredSessions implements ports.SessionStore.
func (m *MemIAM) DeleteExpiredSessions(_ context.Context, now time.Time) (int, error) {
	removed := 0
	err := m.change(audit.Record{}, func() error {
		for hash, session := range m.sessions {
			if session.ExpiresAt.Before(now) {
				delete(m.sessions, hash)
				removed++
			}
		}
		return nil
	})
	return removed, err
}

// Sessions returns the number of stored sessions.
func (m *MemIAM) Sessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

var _ ports.IdempotencyStore = (*MemIAM)(nil)

// BeginIdempotent implements ports.IdempotencyStore.
func (m *MemIAM) BeginIdempotent(_ context.Context, r ports.IdempotencyRecord) error {
	return m.change(audit.Record{}, func() error {
		if _, ok := m.idempotency[r.ID]; ok {
			return fmt.Errorf("%w: idempotency record", domain.ErrEntityExists)
		}
		if m.idempotency == nil {
			m.idempotency = map[string]ports.IdempotencyRecord{}
		}
		r.Done = false
		m.idempotency[r.ID] = r
		return nil
	})
}

// GetIdempotent implements ports.IdempotencyStore.
func (m *MemIAM) GetIdempotent(_ context.Context, id string) (ports.IdempotencyRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.idempotency[id]
	if !ok {
		return ports.IdempotencyRecord{}, fmt.Errorf("%w: idempotency record", domain.ErrEntityNotFound)
	}
	return record, nil
}

// CompleteIdempotent implements ports.IdempotencyStore.
func (m *MemIAM) CompleteIdempotent(_ context.Context, r ports.IdempotencyRecord) error {
	return m.change(audit.Record{}, func() error {
		current, ok := m.idempotency[r.ID]
		if !ok || current.Done || !current.CreatedAt.Equal(r.CreatedAt) {
			return nil
		}
		r.Done = true
		m.idempotency[r.ID] = r
		return nil
	})
}

// DeleteIdempotent implements ports.IdempotencyStore.
func (m *MemIAM) DeleteIdempotent(_ context.Context, id string, createdAt time.Time) error {
	return m.change(audit.Record{}, func() error {
		if current, ok := m.idempotency[id]; ok && current.CreatedAt.Equal(createdAt) {
			delete(m.idempotency, id)
		}
		return nil
	})
}

// DeleteIdempotentBefore implements ports.IdempotencyStore.
func (m *MemIAM) DeleteIdempotentBefore(_ context.Context, before time.Time) (int, error) {
	removed := 0
	err := m.change(audit.Record{}, func() error {
		for id, record := range m.idempotency {
			if record.CreatedAt.Before(before) {
				delete(m.idempotency, id)
				removed++
			}
		}
		return nil
	})
	return removed, err
}

// IdempotentIDs returns the IDs of the stored idempotency records.
func (m *MemIAM) IdempotentIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.idempotency))
	for id := range m.idempotency {
		ids = append(ids, id)
	}
	return ids
}

// CutConfig returns what a cut of a backup holds of the fake's IAM and
// trail now (ports.CutConfig, without targets): what MemBackupStore.IAM
// copies at each cut.
func (m *MemIAM) CutConfig() ports.CutConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out ports.CutConfig
	out.Users = sortedValues(m.users, func(u iam.User) string { return u.Name })
	out.Keys = sortedValues(m.keys, func(k iam.APIKey) string { return k.AccessKeyID })
	out.Groups = sortedValues(m.groups, func(g iam.Group) string { return g.Name })
	out.Roles = sortedValues(m.roles, func(r iam.Role) string { return r.Name })
	out.Policies = sortedValues(m.policies, func(p iam.Policy) string { return p.Name })
	if n := len(m.trail); n > 0 {
		out.AuditSequence, out.AuditHash = m.trail[n-1].Sequence, m.trail[n-1].Hash
	}
	return out
}
