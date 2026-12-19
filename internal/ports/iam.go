package ports

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// IAMStore is the replicated store of users, groups, roles, policies and API
// keys. Every change is committed through Raft before the call returns, and
// carries the audit record of the change in the same entry: there is no
// change without its record and no record of a change that did not happen.
// Reads are strongly consistent.
//
// The store keeps references whole. A user can only be given groups and
// roles that exist, a role policies that exist; a group, role or policy that
// something still refers to cannot be removed (domain.ErrEntityInUse).
// Built-in roles and policies are not stored and cannot be put or removed.
//
// Put with create set adds a new entity and fails with
// domain.ErrEntityExists when the name is taken; without it, it replaces an
// existing one and fails with domain.ErrEntityNotFound when there is none.
// Get and Delete fail with domain.ErrEntityNotFound.
//
// A user with an upload limit of their own (iam.User.MaxUploadBytes, entry
// schema 13, ADR-0046) is put or replaced only from Level13: below it the
// change wraps domain.ErrUnavailable and nothing is made or changed. A user
// without one is put at every level.
//
// GetUser and ListUsers fill iam.User.LastSignInAt in the same read
// (ADR-0047): the last sign-in SessionStore.PutSignIn recorded, zero when
// there is none or it is older than the user's creation. Put and Replace
// ignore it: it is the sign-in's to write, never an administrator's.
type IAMStore interface {
	PutUser(ctx context.Context, u iam.User, create bool, record audit.Record) error
	// ReplaceUser replaces a user only while what is stored of them is of
	// version (iam.User.Version): otherwise domain.ErrPreconditionFailed,
	// decided in the change itself, so that two changes made from the
	// same version cannot both be made (PLAN Goal AA). A user who is not
	// there is domain.ErrEntityNotFound. With keepPassword the password
	// hash stored when the change is made is kept, whatever u holds: a
	// change of password made after u was read - which the version does
	// not cover - is not written over.
	ReplaceUser(ctx context.Context, u iam.User, version string, keepPassword bool, record audit.Record) error
	// ReplaceGroup is ReplaceUser for a group (iam.Group.Version).
	ReplaceGroup(ctx context.Context, g iam.Group, version string, record audit.Record) error
	// DeleteUser removes a user together with the user's API keys and
	// sessions.
	DeleteUser(ctx context.Context, name string, record audit.Record) error
	GetUser(ctx context.Context, name string) (iam.User, error)
	ListUsers(ctx context.Context) ([]iam.User, error)

	PutGroup(ctx context.Context, g iam.Group, create bool, record audit.Record) error
	DeleteGroup(ctx context.Context, name string, record audit.Record) error
	GetGroup(ctx context.Context, name string) (iam.Group, error)
	ListGroups(ctx context.Context) ([]iam.Group, error)

	PutRole(ctx context.Context, r iam.Role, create bool, record audit.Record) error
	DeleteRole(ctx context.Context, name string, record audit.Record) error
	GetRole(ctx context.Context, name string) (iam.Role, error)
	ListRoles(ctx context.Context) ([]iam.Role, error)

	PutPolicy(ctx context.Context, p iam.Policy, create bool, record audit.Record) error
	DeletePolicy(ctx context.Context, name string, record audit.Record) error
	GetPolicy(ctx context.Context, name string) (iam.Policy, error)
	ListPolicies(ctx context.Context) ([]iam.Policy, error)

	// CreateAPIKey adds a key. Its owner must exist.
	CreateAPIKey(ctx context.Context, k iam.APIKey, record audit.Record) error
	// DeleteAPIKey revokes a key. From the moment the call returns no node
	// accepts it.
	DeleteAPIKey(ctx context.Context, accessKeyID string, record audit.Record) error
	// ListAPIKeys returns the keys of a user, or of everybody when owner is
	// empty. The sealed secrets are included; they are useless without the
	// KMS.
	ListAPIKeys(ctx context.Context, owner string) ([]iam.APIKey, error)
	// TouchAPIKey records that a key was used at the given time. It is not
	// audited: it says nothing that the requests themselves do not.
	TouchAPIKey(ctx context.Context, accessKeyID string, usedAt time.Time) error

	// ResolveIdentity returns, as of one moment, an API key, its owner and
	// every policy document that applies to the owner, each policy once,
	// with the policy names: Identity.PolicyNames[i] is the name of
	// Identity.Policies[i]. A policy that cannot be found is left out,
	// its name with its document. The error wraps
	// domain.ErrCredentialNotFound when there is no such key.
	ResolveIdentity(ctx context.Context, accessKeyID string) (iam.Identity, error)
	// ResolveUser returns a user and every policy document that applies,
	// with their names as ResolveIdentity returns them, for a session that
	// acts as the user without an API key.
	ResolveUser(ctx context.Context, name string) (iam.Identity, error)
}

// MaxAuditPage is the largest limit that ListAudit must honour in full: the
// largest page of the management API and one record more, by which a page
// tells whether another follows. An implementation may bound limit, but
// never below this.
const MaxAuditPage = 1001

// AuditLog is the replicated, append-only, hash-chained audit trail.
type AuditLog interface {
	// AppendAudit adds a record. The store numbers it and links it to the
	// one before; Sequence, PreviousHash and Hash of the argument are
	// ignored.
	AppendAudit(ctx context.Context, record audit.Record) error
	// ListAudit returns up to limit records with a sequence number greater
	// than after, in order. A limit that is not positive, or larger than
	// MaxAuditPage, may be taken as MaxAuditPage.
	ListAudit(ctx context.Context, after uint64, limit int) ([]audit.Record, error)
	// LatestAuditSequence returns the sequence number of the newest record,
	// 0 when there is none: where a reading of the trail newest first
	// begins (PLAN Goal Z).
	LatestAuditSequence(ctx context.Context) (uint64, error)
}

// Session is a signed-in console user, as it is stored. The token itself is
// not stored, only its hash, so that a copy of the state signs nobody in.
type Session struct {
	// TokenHash identifies the session: the SHA-256 of its token, in hex.
	TokenHash string
	User      string
	// CSRFHash is the SHA-256, in hex, of the token a browser must send
	// back with every request that changes something.
	CSRFHash  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// SessionStore is the replicated store of console sessions.
type SessionStore interface {
	PutSession(ctx context.Context, s Session, record audit.Record) error
	// PutSignIn is PutSession for the session a successful sign-in opens:
	// from Level14 (ADR-0047) the same entry records that the user signed
	// in at at, as IAMStore reads it back in iam.User.LastSignInAt - never
	// moving it back in time, and never later than the store's own time of
	// the change (a caller's clock that runs ahead is held to it). Below
	// Level14 it is PutSession and records no time.
	PutSignIn(ctx context.Context, s Session, at time.Time, record audit.Record) error
	// GetSession fails with domain.ErrEntityNotFound for an unknown hash.
	GetSession(ctx context.Context, tokenHash string) (Session, error)
	// DeleteSession ends a session. Ending one that does not exist is not
	// an error.
	DeleteSession(ctx context.Context, tokenHash string, record audit.Record) error
	// DeleteExpiredSessions removes the sessions that ended before now and
	// returns how many there were.
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int, error)
}

// PasswordHasher turns console passwords into hashes that are slow to guess
// from, and checks a password against one.
type PasswordHasher interface {
	// Hash returns an encoded hash that carries its own parameters and salt.
	Hash(password string) (string, error)
	// Verify reports whether password is the one encoded was made from. It
	// takes as long for a wrong password as for the right one. An encoded
	// hash it cannot read is an error.
	Verify(encoded, password string) (bool, error)
	// Conceal returns what stands for value where a request has to be
	// recognised again and the value - a password, a secret - must not be
	// kept: a hash of it under salt, slow to guess from, at a cost fixed by
	// the implementation and not by its configuration. The same value and
	// salt give the same result, every time and on every node. It never
	// waits long, and never for what Hash and Verify need: when it is busy
	// the error wraps domain.ErrTooManyRequests, and when ctx ends, the
	// error of ctx.
	Conceal(ctx context.Context, value, salt []byte) ([]byte, error)
}

// IdentityProvider says who somebody is from what they present at sign-in.
// The local provider checks a password; an OIDC provider will check a token.
type IdentityProvider interface {
	// Authenticate returns the name of the user the credentials belong to.
	// The error wraps domain.ErrAccessDenied when they are not accepted,
	// without saying whether the user exists.
	Authenticate(ctx context.Context, username, password string) (string, error)
}
