package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// IAMService holds the use cases that manage users, groups, roles, policies
// and API keys, and that read the audit trail. Every one of them passes the
// authorizer first, and every change is written to the audit trail together
// with the change itself.
type IAMService struct {
	store   ports.IAMStore
	trail   ports.AuditLog
	authz   ports.Authorizer
	auditor *Auditor
	kms     ports.KMS
	hasher  ports.PasswordHasher
	clock   ports.Clock
	// sessions is where a change of password ends the user's sessions.
	sessions ports.SessionStore
	// sessionsEnded, when set, is told once the sessions of a user are
	// ended (WithSessionsEnded).
	sessionsEnded SessionsEnded

	entropyMu sync.Mutex
	entropy   io.Reader
}

// IAMServiceConfig lists what an IAMService depends on.
type IAMServiceConfig struct {
	Store ports.IAMStore
	Trail ports.AuditLog
	Authz ports.Authorizer
	// Sessions is where a change of password ends the sessions of the
	// user. It may be nil where there are no console sessions.
	Sessions ports.SessionStore
	// Auditor builds the records of changes.
	Auditor *Auditor
	KMS     ports.KMS
	Hasher  ports.PasswordHasher
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
}

// NewIAMService returns an IAMService.
func NewIAMService(cfg IAMServiceConfig) *IAMService {
	return &IAMService{
		store: cfg.Store, trail: cfg.Trail, authz: cfg.Authz, auditor: cfg.Auditor, kms: cfg.KMS,
		hasher: cfg.Hasher, clock: cfg.Clock, entropy: cfg.Entropy, sessions: cfg.Sessions,
	}
}

// WithSessionsEnded has what a user owns that outlives the mark which ends
// their sessions stopped for good once the mark is written: their name
// transformations (ADR-0044). It is called once, when the node is
// assembled.
func (s *IAMService) WithSessionsEnded(ended SessionsEnded) *IAMService {
	s.sessionsEnded = ended
	return s
}

// endSessions ends every session of a user: it writes the mark that ends
// them, and returns its time for stopOwned. Nothing else is waited for: an
// ended session is the stop that must hold first.
func (s *IAMService) endSessions(ctx context.Context, user string, record audit.Record) (time.Time, error) {
	now := s.clock.Now()
	return now, endSessionsRecorded(ctx, s.sessions, user, now, record)
}

// stopOwned stops for good, after the sessions of a user were ended at at,
// what they own that outlives the mark (WithSessionsEnded): their
// transformations. Meanwhile the mark keeps them from making copies, and
// asking again stops them; a failure is audited and returned.
func (s *IAMService) stopOwned(ctx context.Context, p iam.Principal, user string, at time.Time) error {
	if s.sessionsEnded == nil {
		return nil
	}
	err := s.sessionsEnded(ctx, user, at)
	if err != nil {
		s.auditor.Succeeded(ctx, s.auditor.Record(p, ActionEndSessions, iam.Resource{Admin: "user/" + user}, audit.Failed,
			map[string]string{"reason": "the sessions of the user are ended, but the transformations they set are not stopped", "error": errorKind(err)}))
	}
	return err
}

// allow asks the authorizer and, when it agrees, returns the audit record of
// the action as carried out.
func (s *IAMService) allow(ctx context.Context, p iam.Principal, action iam.Action, kind, name string, details map[string]string) (audit.Record, error) {
	resource := iam.Resource{Admin: kind}
	if name != "" {
		resource.Admin = kind + "/" + name
	}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: resource}); err != nil {
		return audit.Record{}, err
	}
	return s.auditor.Record(p, action, resource, audit.Succeeded, details), nil
}

// UserInput is what can be said about a user when making or changing one.
type UserInput struct {
	Name   string
	Groups []string
	Roles  []string
	// Disabled suspends the user.
	Disabled bool
	// Password, when not empty, sets the console password. It is hashed
	// before it is stored and never logged.
	Password string
	// Email, when not nil, sets the user's email address - where a link to
	// reset the password is sent - and "" removes it; nil keeps it as it is
	// (PLAN Goal W). It is never logged nor put in an audit record.
	Email *string
	// Policies, when not nil, are the policies the user holds directly
	// (PLAN Goal AA); nil keeps them as they are, and an empty list takes
	// them all away.
	Policies *[]string
	// MaxUploadBytes, when not nil, is the size of the largest object the
	// user may upload, in bytes, above or below the deployment's default
	// (ADR-0046): 1 to object.MaxMultipartSize. On a change 0 removes it,
	// and the user is held to the default again; nil keeps it as it is. A
	// user made without one is held to the default. Below metadata level
	// 13 one that is given makes or changes nothing (domain.ErrUnavailable).
	MaxUploadBytes *int64
	// MaxShareBytes, when not nil, is the size of the largest file the user
	// may send by email, in bytes, above or below the global setting of
	// Settings › Sharing (ADR-0053): 1 to iam.MaxShareObjectBytes.
	// MaxSharesPerDay, when not nil, is how many files the user may send
	// by email in 24 hours, 1 to iam.MaxSharesPerDay. On a change 0 removes
	// either, and the global setting holds again; nil keeps it as it is. A
	// user made without one is held to the global setting. Below metadata
	// level 17 a user who would have either is neither made nor changed
	// (a *ports.BelowLevelError, which wraps domain.ErrUnavailable).
	MaxShareBytes   *int64
	MaxSharesPerDay *int
	// IfMatch, on a change, is the version of the user (iam.User.Version)
	// the change was made from: the change is made only while the user is
	// still of that version, and is otherwise refused with
	// domain.ErrPreconditionFailed - decided in the change itself. Empty
	// changes the user whatever they are now.
	IfMatch string
}

// MinPasswordLength is the shortest console password accepted.
const MinPasswordLength = 12

// maxPasswordLength bounds the work of hashing what a client sends.
const maxPasswordLength = 1024

func (s *IAMService) hash(password string) (string, error) {
	if len(password) < MinPasswordLength || len(password) > maxPasswordLength {
		return "", fmt.Errorf("%w: a password must be %d to %d characters", domain.ErrInvalidArgument, MinPasswordLength, maxPasswordLength)
	}
	return s.hasher.Hash(password)
}

// The console user every new deployment begins with (ADR-0014, decided by
// Albie on 2026-10-11): the name and the password are the same everywhere
// and are public. Whoever runs the deployment is expected to change the
// password, or delete the user, before anybody else can reach the console.
const (
	DefaultAdminName     = "admin"
	DefaultAdminPassword = "admin"
)

// EnsureDefaultAdmin gives a new deployment its first console user:
// DefaultAdminName with DefaultAdminPassword and the role cluster-admin. It
// is called once, when the deployment is bootstrapped; a user of that name
// who is already there is left as it is, and so is a deployment whose
// operator has deleted the user. It reports whether the deployment now has
// the user with the default password because of this call.
//
// The password is shorter than MinPasswordLength, which holds for every
// password that is set afterwards, this user's own included.
func (s *IAMService) EnsureDefaultAdmin(ctx context.Context) (bool, error) {
	hash, err := s.hasher.Hash(DefaultAdminPassword)
	if err != nil {
		return false, fmt.Errorf("iam.EnsureDefaultAdmin: %w", err)
	}
	user := iam.User{
		Name: DefaultAdminName, Roles: []string{iam.RoleClusterAdmin}, PasswordHash: hash, CreatedAt: s.clock.Now().UTC(),
	}
	record := s.auditor.System("system:BootstrapAdmin", "user/"+DefaultAdminName, map[string]string{
		"roles": iam.RoleClusterAdmin, "password": "default",
	})
	err = s.store.PutUser(ctx, user, true, record)
	switch {
	case errors.Is(err, domain.ErrEntityExists):
		return false, nil
	case errors.Is(err, domain.ErrOutcomeUnknown):
		// The user may have been made. If it is there with the default
		// password, the caller must hear of it: a deployment must not
		// have that user without the warning that goes with it.
		stored, readErr := s.store.GetUser(ctx, DefaultAdminName)
		if readErr != nil {
			return false, fmt.Errorf("iam.EnsureDefaultAdmin: %w", err)
		}
		if ok, verifyErr := s.hasher.Verify(stored.PasswordHash, DefaultAdminPassword); verifyErr == nil && ok {
			return true, nil
		}
		return false, nil
	case err != nil:
		return false, fmt.Errorf("iam.EnsureDefaultAdmin: %w", err)
	}
	return true, nil
}

// reasonBoundedSignIn is why a principal narrowed by a policy of its own
// sets no password and no email address.
const reasonBoundedSignIn = "an API key with a policy of its own cannot set a password or an email address"

// boundedPassword refuses a principal that is narrowed by a policy of its
// own - an API key with an inline policy - setting a console password, of
// any user, its owner included: whoever holds the key could then sign in as
// that user, and a console session carries no narrowing. An email address
// is refused for the same reason: a link to reset the password is mailed to
// it (ADR-0036), so setting it is setting the password in two steps;
// removing one is not. It is the reason such a key makes no keys either
// (CreateAPIKey). The refusal is audited.
func (s *IAMService) boundedPassword(ctx context.Context, p iam.Principal, in UserInput) error {
	if !narrowsSignIn(p, in.Password != "", in.Email != nil && *in.Email != "") {
		return nil
	}
	s.auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionPutUser, Resource: iam.Resource{Admin: "user/" + in.Name}}, reasonBoundedSignIn)
	return fmt.Errorf("%w: %s", domain.ErrAccessDenied, reasonBoundedSignIn)
}

// narrowsSignIn reports whether a principal narrowed by a policy of its own
// would set what signs a user in - a password, or an email address a link
// to reset one is mailed to: boundedPassword refuses that, and so does a
// configuration restore, of a user's password hash or address.
func narrowsSignIn(p iam.Principal, setsPassword, setsEmail bool) bool {
	return p.Boundary != nil && (setsPassword || setsEmail)
}

// checkNewUser refuses what a new user cannot be given: an address, an
// upload limit or sharing limits out of their bounds. CreateUser and a
// configuration restore judge a new user by it.
func checkNewUser(in UserInput) error {
	if err := checkEmail(in.Email); err != nil {
		return err
	}
	if err := checkUploadLimit(in.MaxUploadBytes, true); err != nil {
		return err
	}
	return checkShareLimits(in, true)
}

// CreateUser adds a user.
func (s *IAMService) CreateUser(ctx context.Context, p iam.Principal, in UserInput) (iam.User, error) {
	if err := s.boundedPassword(ctx, p, in); err != nil {
		return iam.User{}, fmt.Errorf("iam.CreateUser: %w", err)
	}
	record, err := s.allow(ctx, p, iam.ActionPutUser, "user", in.Name, userDetails("create", in))
	if err != nil {
		return iam.User{}, fmt.Errorf("iam.CreateUser: %w", err)
	}
	if err := checkNewUser(in); err != nil {
		return iam.User{}, fmt.Errorf("iam.CreateUser: %w", err)
	}
	user := iam.User{Name: in.Name, Groups: in.Groups, Roles: in.Roles, Disabled: in.Disabled, CreatedAt: s.clock.Now().UTC()}
	if in.MaxUploadBytes != nil {
		user.MaxUploadBytes = *in.MaxUploadBytes
	}
	user = withShareLimits(user, in)
	if in.Policies != nil {
		user.Policies = *in.Policies
	}
	if in.Email != nil {
		user.Email = *in.Email
	}
	if in.Password != "" {
		if user.PasswordHash, err = s.hash(in.Password); err != nil {
			return iam.User{}, fmt.Errorf("iam.CreateUser: %w", err)
		}
	}
	if err := s.store.PutUser(ctx, user, true, record); err != nil {
		return iam.User{}, fmt.Errorf("iam.CreateUser: %w", err)
	}
	return redact(user), nil
}

// UpdateUser replaces a user's groups, roles and state, and the password
// when one is given. A new password ends every console session of the user,
// that of the caller included when the caller changes their own; so does
// disabling the user, so that enabling them again revives no session.
func (s *IAMService) UpdateUser(ctx context.Context, p iam.Principal, in UserInput) (iam.User, error) {
	if err := s.boundedPassword(ctx, p, in); err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	if err := checkEmail(in.Email); err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	record, err := s.allow(ctx, p, iam.ActionPutUser, "user", in.Name, userDetails("update", in))
	if err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	if err := checkUploadLimit(in.MaxUploadBytes, false); err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	if err := checkShareLimits(in, false); err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	user, err := s.store.GetUser(ctx, in.Name)
	if err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	user.Groups, user.Roles, user.Disabled = in.Groups, in.Roles, in.Disabled
	if in.Policies != nil {
		user.Policies = *in.Policies
	}
	if in.Email != nil {
		user.Email = *in.Email
	}
	// Naming none keeps the limit read above: with IfMatch it is the one
	// stored when the change is made, for the version covers it.
	if in.MaxUploadBytes != nil {
		user.MaxUploadBytes = *in.MaxUploadBytes
	}
	// And so the sharing limits (ADR-0053).
	user = withShareLimits(user, in)
	if in.Password != "" {
		if user.PasswordHash, err = s.hash(in.Password); err != nil {
			return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
		}
	}
	if in.IfMatch != "" {
		// Naming no password, the change keeps the one stored when it is
		// made - not the one read above, which may have changed since.
		err = s.store.ReplaceUser(ctx, user, in.IfMatch, in.Password == "", record)
	} else {
		err = s.store.PutUser(ctx, user, false, record)
	}
	if err != nil {
		return iam.User{}, fmt.Errorf("iam.UpdateUser: %w", err)
	}
	if (in.Password != "" || in.Disabled) && s.sessions != nil {
		// Whoever holds a session of the user proved the old password:
		// every one of them ends, active or locked, on every node
		// (ADR-0027). After the password, so that no session begun with
		// the old one comes after the mark. A user who is disabled loses
		// their sessions the same way: a disabled user's session is
		// refused while the user is disabled, and without the mark it
		// would work again once the user is enabled - the cookie of a
		// session its user was suspended from would outlive the
		// suspension. Should this fail, the change is made and the
		// sessions are not ended: the caller is told, the audit trail
		// says so, and the same request again ends them.
		ended, err := s.endSessions(ctx, user.Name, audit.Record{})
		if err != nil {
			// Not the change of the user, which is recorded with it: what
			// did not follow. The error says nothing of the password.
			s.auditor.Succeeded(ctx, s.auditor.Record(p, ActionEndSessions, iam.Resource{Admin: "user/" + user.Name}, audit.Failed,
				map[string]string{"reason": "the user is changed, but the sessions of the user are not ended", "error": err.Error()}))
			return iam.User{}, fmt.Errorf("iam.UpdateUser: the user is changed, but the sessions of the user are not ended: %w", err)
		}
		if err := s.stopOwned(ctx, p, user.Name, ended); err != nil {
			return iam.User{}, fmt.Errorf("iam.UpdateUser: the user is changed and their sessions ended, but the transformations they set are not stopped: %w: %w", domain.ErrOwnedNotStopped, err)
		}
	}
	return redact(user), nil
}

// change names a put in the audit trail.
func change(create bool) string {
	if create {
		return "create"
	}
	return "update"
}

// userDetails says, in the audit record of a change to a user, what the
// user was given: the record of a grant must show the grant.
func userDetails(kind string, in UserInput) map[string]string {
	details := map[string]string{
		"change": kind, "roles": strings.Join(in.Roles, ","), "groups": strings.Join(in.Groups, ","),
		"disabled": strconv.FormatBool(in.Disabled),
	}
	if in.Policies != nil {
		details["policies"] = strings.Join(*in.Policies, ",")
	}
	if in.Password != "" {
		details["password"] = "changed"
	}
	// What became of the address, never the address.
	if in.Email != nil {
		details["email"] = "set"
		if *in.Email == "" {
			details["email"] = "removed"
		}
	}
	// The upload limit in bytes (ADR-0046), or that it was removed.
	if in.MaxUploadBytes != nil {
		details["max_upload_bytes"] = strconv.FormatInt(*in.MaxUploadBytes, 10)
		if *in.MaxUploadBytes == 0 {
			details["max_upload_bytes"] = "removed"
		}
	}
	// The sharing limits (ADR-0053), or that they were removed.
	if in.MaxShareBytes != nil {
		details["max_share_bytes"] = strconv.FormatInt(*in.MaxShareBytes, 10)
		if *in.MaxShareBytes == 0 {
			details["max_share_bytes"] = "removed"
		}
	}
	if in.MaxSharesPerDay != nil {
		details["max_shares_per_day"] = strconv.Itoa(*in.MaxSharesPerDay)
		if *in.MaxSharesPerDay == 0 {
			details["max_shares_per_day"] = "removed"
		}
	}
	return details
}

// checkShareLimits refuses sharing limits a user cannot be given
// (iam.ValidateShareLimits): on a creation 0 is no limit to give and is
// refused, as a limit out of the bounds is; on a change 0 removes one. nil
// names none.
func checkShareLimits(in UserInput, creating bool) error {
	var bytes int64
	var perDay int
	if in.MaxShareBytes != nil {
		if bytes = *in.MaxShareBytes; bytes == 0 && creating {
			return fmt.Errorf("%w: the largest file a user sends by email is 1 byte to %d GiB", domain.ErrInvalidArgument, iam.MaxShareObjectBytes>>30)
		}
	}
	if in.MaxSharesPerDay != nil {
		if perDay = *in.MaxSharesPerDay; perDay == 0 && creating {
			return fmt.Errorf("%w: a user may send 1 to %d files a day by email", domain.ErrInvalidArgument, iam.MaxSharesPerDay)
		}
	}
	return iam.ValidateShareLimits(bytes, perDay)
}

// withShareLimits returns user with the sharing limits in names: each that
// is not nil is set, 0 removing it; each that is nil is kept.
func withShareLimits(user iam.User, in UserInput) iam.User {
	if in.MaxShareBytes != nil {
		user.MaxShareBytes = *in.MaxShareBytes
	}
	if in.MaxSharesPerDay != nil {
		user.MaxSharesPerDay = *in.MaxSharesPerDay
	}
	return user
}

// checkUploadLimit refuses an upload limit a user cannot be given: one out
// of 1 byte to object.MaxMultipartSize - or 0, which on a change removes
// the limit and on a creation means nothing. nil names none.
func checkUploadLimit(limit *int64, creating bool) error {
	if limit == nil || (*limit == 0 && !creating) {
		return nil
	}
	return object.ValidateUploadLimit("the maximum upload size of a user", *limit)
}

// checkEmail refuses an address a user cannot have; nil and "" are no address.
func checkEmail(email *string) error {
	if email == nil || *email == "" {
		return nil
	}
	return iam.ValidateEmail(*email)
}

// redact removes what must not leave the use cases.
func redact(u iam.User) iam.User {
	if u.PasswordHash != "" {
		u.PasswordHash = "set"
	}
	return u
}

// DeleteUser removes a user with the user's API keys and sessions.
func (s *IAMService) DeleteUser(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeleteUser, "user", name, nil)
	if err == nil {
		err = s.store.DeleteUser(ctx, name, record)
	}
	if err != nil {
		return fmt.Errorf("iam.DeleteUser: %w", err)
	}
	return nil
}

// GetUser returns a user. The password hash is never returned: PasswordHash
// only says whether one is set.
func (s *IAMService) GetUser(ctx context.Context, p iam.Principal, name string) (iam.User, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetUser, "user", name, nil); err != nil {
		return iam.User{}, fmt.Errorf("iam.GetUser: %w", err)
	}
	user, err := s.store.GetUser(ctx, name)
	if err != nil {
		return iam.User{}, fmt.Errorf("iam.GetUser: %w", err)
	}
	return redact(user), nil
}

// ListUsers returns every user, by name.
func (s *IAMService) ListUsers(ctx context.Context, p iam.Principal) ([]iam.User, error) {
	if _, err := s.allow(ctx, p, iam.ActionListUsers, "user", "", nil); err != nil {
		return nil, fmt.Errorf("iam.ListUsers: %w", err)
	}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("iam.ListUsers: %w", err)
	}
	for i := range users {
		users[i] = redact(users[i])
	}
	return users, nil
}

// PutGroup adds a group, or replaces its roles.
func (s *IAMService) PutGroup(ctx context.Context, p iam.Principal, g iam.Group, create bool) error {
	record, err := s.allow(ctx, p, iam.ActionPutGroup, "group", g.Name,
		map[string]string{"change": change(create), "roles": strings.Join(g.Roles, ",")})
	if err != nil {
		return fmt.Errorf("iam.PutGroup: %w", err)
	}
	if create {
		g.CreatedAt = s.clock.Now().UTC()
	} else if existing, err := s.store.GetGroup(ctx, g.Name); err == nil {
		g.CreatedAt = existing.CreatedAt
	}
	if err := s.store.PutGroup(ctx, g, create, record); err != nil {
		return fmt.Errorf("iam.PutGroup: %w", err)
	}
	return nil
}

// ReplaceGroup changes a group only while it is of version (iam.Group.Version):
// otherwise domain.ErrPreconditionFailed, decided in the change itself
// (PLAN Goal AA). A group that is not there is domain.ErrEntityNotFound.
func (s *IAMService) ReplaceGroup(ctx context.Context, p iam.Principal, g iam.Group, version string) error {
	record, err := s.allow(ctx, p, iam.ActionPutGroup, "group", g.Name,
		map[string]string{"change": "replace", "roles": strings.Join(g.Roles, ",")})
	if err != nil {
		return fmt.Errorf("iam.ReplaceGroup: %w", err)
	}
	existing, err := s.store.GetGroup(ctx, g.Name)
	if err != nil {
		return fmt.Errorf("iam.ReplaceGroup: %w", err)
	}
	g.CreatedAt = existing.CreatedAt
	if err := s.store.ReplaceGroup(ctx, g, version, record); err != nil {
		return fmt.Errorf("iam.ReplaceGroup: %w", err)
	}
	return nil
}

// DeleteGroup removes a group that has no members.
func (s *IAMService) DeleteGroup(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeleteGroup, "group", name, nil)
	if err == nil {
		err = s.store.DeleteGroup(ctx, name, record)
	}
	if err != nil {
		return fmt.Errorf("iam.DeleteGroup: %w", err)
	}
	return nil
}

// GetGroup returns a group.
func (s *IAMService) GetGroup(ctx context.Context, p iam.Principal, name string) (iam.Group, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetGroup, "group", name, nil); err != nil {
		return iam.Group{}, fmt.Errorf("iam.GetGroup: %w", err)
	}
	group, err := s.store.GetGroup(ctx, name)
	if err != nil {
		return iam.Group{}, fmt.Errorf("iam.GetGroup: %w", err)
	}
	return group, nil
}

// ListGroups returns every group, by name.
func (s *IAMService) ListGroups(ctx context.Context, p iam.Principal) ([]iam.Group, error) {
	if _, err := s.allow(ctx, p, iam.ActionListGroups, "group", "", nil); err != nil {
		return nil, fmt.Errorf("iam.ListGroups: %w", err)
	}
	groups, err := s.store.ListGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("iam.ListGroups: %w", err)
	}
	return groups, nil
}

// PutRole adds a role, or replaces its policies. Built-in roles cannot be
// put.
func (s *IAMService) PutRole(ctx context.Context, p iam.Principal, r iam.Role, create bool) error {
	record, err := s.allow(ctx, p, iam.ActionPutRole, "role", r.Name,
		map[string]string{"change": change(create), "policies": strings.Join(r.Policies, ",")})
	if err != nil {
		return fmt.Errorf("iam.PutRole: %w", err)
	}
	if create {
		r.CreatedAt = s.clock.Now().UTC()
	} else if existing, err := s.store.GetRole(ctx, r.Name); err == nil {
		r.CreatedAt = existing.CreatedAt
	}
	if err := s.store.PutRole(ctx, r, create, record); err != nil {
		return fmt.Errorf("iam.PutRole: %w", err)
	}
	return nil
}

// DeleteRole removes a role nobody holds.
func (s *IAMService) DeleteRole(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeleteRole, "role", name, nil)
	if err == nil {
		err = s.store.DeleteRole(ctx, name, record)
	}
	if err != nil {
		return fmt.Errorf("iam.DeleteRole: %w", err)
	}
	return nil
}

// GetRole returns a role, built-in ones included.
func (s *IAMService) GetRole(ctx context.Context, p iam.Principal, name string) (iam.Role, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetRole, "role", name, nil); err != nil {
		return iam.Role{}, fmt.Errorf("iam.GetRole: %w", err)
	}
	role, err := s.store.GetRole(ctx, name)
	if err != nil {
		return iam.Role{}, fmt.Errorf("iam.GetRole: %w", err)
	}
	return role, nil
}

// ListRoles returns every role: the built-in ones first.
func (s *IAMService) ListRoles(ctx context.Context, p iam.Principal) ([]iam.Role, error) {
	if _, err := s.allow(ctx, p, iam.ActionListRoles, "role", "", nil); err != nil {
		return nil, fmt.Errorf("iam.ListRoles: %w", err)
	}
	roles, err := s.store.ListRoles(ctx)
	if err != nil {
		return nil, fmt.Errorf("iam.ListRoles: %w", err)
	}
	return roles, nil
}

// PutPolicy adds a policy, or replaces its document. document is the policy
// in the IAM policy language; it is parsed strictly. A document the parser
// refuses is an error wrapping domain.ErrInvalidArgument and the parser's
// *iam.PolicyError, which holds every fault of the document with where it
// is (PolicyFaults).
func (s *IAMService) PutPolicy(ctx context.Context, p iam.Principal, name string, document []byte, create bool) error {
	// The record names the document by its hash: which policy text was put
	// can be proven later without the trail holding every version of it.
	digest := sha256.Sum256(document)
	record, err := s.allow(ctx, p, iam.ActionPutPolicy, "policy", name,
		map[string]string{"change": change(create), "document_sha256": hex.EncodeToString(digest[:])})
	if err != nil {
		return fmt.Errorf("iam.PutPolicy: %w", err)
	}
	doc, err := iam.ParsePolicy(document)
	if err != nil {
		return fmt.Errorf("iam.PutPolicy: %w", err)
	}
	policy := iam.Policy{Name: name, Document: doc, CreatedAt: s.clock.Now().UTC()}
	if !create {
		if existing, err := s.store.GetPolicy(ctx, name); err == nil {
			policy.CreatedAt = existing.CreatedAt
		}
	}
	if err := s.store.PutPolicy(ctx, policy, create, record); err != nil {
		return fmt.Errorf("iam.PutPolicy: %w", err)
	}
	return nil
}

// DeletePolicy removes a policy no role contains.
func (s *IAMService) DeletePolicy(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeletePolicy, "policy", name, nil)
	if err == nil {
		err = s.store.DeletePolicy(ctx, name, record)
	}
	if err != nil {
		return fmt.Errorf("iam.DeletePolicy: %w", err)
	}
	return nil
}

// GetPolicy returns a policy, built-in ones included.
func (s *IAMService) GetPolicy(ctx context.Context, p iam.Principal, name string) (iam.Policy, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetPolicy, "policy", name, nil); err != nil {
		return iam.Policy{}, fmt.Errorf("iam.GetPolicy: %w", err)
	}
	policy, err := s.store.GetPolicy(ctx, name)
	if err != nil {
		return iam.Policy{}, fmt.Errorf("iam.GetPolicy: %w", err)
	}
	return policy, nil
}

// ListPolicies returns every policy: the built-in ones first.
func (s *IAMService) ListPolicies(ctx context.Context, p iam.Principal) ([]iam.Policy, error) {
	if _, err := s.allow(ctx, p, iam.ActionListPolicies, "policy", "", nil); err != nil {
		return nil, fmt.Errorf("iam.ListPolicies: %w", err)
	}
	policies, err := s.store.ListPolicies(ctx)
	if err != nil {
		return nil, fmt.Errorf("iam.ListPolicies: %w", err)
	}
	return policies, nil
}

// APIKeyInput describes an API key to make.
type APIKeyInput struct {
	// Owner is the user the key acts as.
	Owner       string
	Description string
	// InlinePolicy, when not empty, is a policy document that narrows what
	// the key may do.
	InlinePolicy []byte
	// ExpiresAt, when not zero, is when the key stops working.
	ExpiresAt time.Time
}

// CreateAPIKey makes an API key for a user and returns its credentials. This
// is the only time the secret can be had: it is stored sealed through the
// KMS and is never shown, returned or logged again.
//
// The authorizer is asked whether the caller may make keys for that user
// (admin:CreateAPIKey on user/<owner>). Whatever the answer, the key can do
// no more than its owner. An inline policy the parser refuses is an error
// wrapping domain.ErrInvalidArgument and the parser's *iam.PolicyError, with
// every fault of the document (PolicyFaults).
func (s *IAMService) CreateAPIKey(ctx context.Context, p iam.Principal, in APIKeyInput) (Credentials, iam.APIKey, error) {
	// A key that is narrowed by a policy of its own makes no keys: the new
	// key would not carry the narrowing, and would be a way around it.
	if p.Boundary != nil {
		const reason = "an API key with a policy of its own cannot make keys"
		s.auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionCreateKey, Resource: iam.Resource{Admin: "user/" + in.Owner}}, reason)
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w: %s", domain.ErrAccessDenied, reason)
	}
	record, err := s.allow(ctx, p, iam.ActionCreateKey, "user", in.Owner, nil)
	if err != nil {
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w", err)
	}
	now := s.clock.Now().UTC()
	key := iam.APIKey{Owner: in.Owner, Description: in.Description, ExpiresAt: in.ExpiresAt, CreatedAt: now}
	if !in.ExpiresAt.IsZero() && !in.ExpiresAt.After(now) {
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w: the key would have expired already", domain.ErrInvalidArgument)
	}
	if len(in.InlinePolicy) > 0 {
		doc, err := iam.ParsePolicy(in.InlinePolicy)
		if err != nil {
			return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w", err)
		}
		key.InlinePolicy = &doc
	}

	s.entropyMu.Lock()
	id, err := iam.GenerateAccessKeyID(s.entropy)
	var secret string
	if err == nil {
		secret, err = iam.GenerateSecret(s.entropy)
	}
	s.entropyMu.Unlock()
	if err != nil {
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w", err)
	}
	key.AccessKeyID = id
	if key.Secret, err = s.seal(ctx, id, secret); err != nil {
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w", err)
	}
	record.Details = map[string]string{
		"access_key_id": id, "inline_policy": strconv.FormatBool(key.InlinePolicy != nil),
		"expires": strconv.FormatBool(!key.ExpiresAt.IsZero()),
	}
	if err := s.store.CreateAPIKey(ctx, key, record); err != nil {
		return Credentials{}, iam.APIKey{}, fmt.Errorf("iam.CreateAPIKey: %w", err)
	}
	key.Secret = iam.SealedSecret{}
	return Credentials{AccessKeyID: id, SecretKey: secret}, key, nil
}

// seal encrypts a secret under a fresh data key from the KMS, bound to the
// access key ID.
func (s *IAMService) seal(ctx context.Context, accessKeyID, secret string) (iam.SealedSecret, error) {
	aad := []byte(accessKeyID)
	key, err := s.kms.GenerateDataKey(ctx, aad)
	if err != nil {
		return iam.SealedSecret{}, err
	}
	defer clear(key.Plaintext)
	s.entropyMu.Lock()
	sealed, err := iam.Seal(key.Plaintext, s.entropy, []byte(secret), aad)
	s.entropyMu.Unlock()
	if err != nil {
		return iam.SealedSecret{}, err
	}
	sealed.KMSKeyID = s.kms.KeyID()
	sealed.WrappedKey = key.Wrapped
	return sealed, nil
}

// DeleteAPIKey revokes an API key. From the moment it returns, no node
// accepts the key.
func (s *IAMService) DeleteAPIKey(ctx context.Context, p iam.Principal, accessKeyID string) error {
	identity, err := s.store.ResolveIdentity(ctx, accessKeyID)
	owner := identity.Key.Owner
	if err != nil {
		// Whether the key exists is not told to somebody who may not ask:
		// the authorizer is asked about a key of nobody.
		owner = ""
	}
	record, authErr := s.allow(ctx, p, iam.ActionDeleteKey, "user", owner, map[string]string{"access_key_id": bound(accessKeyID)})
	if errors.Is(authErr, domain.ErrSessionLocked) {
		// A locked session is told that it is locked, which is no denial
		// (ADR-0027) - and, like one, nothing about the key.
		return fmt.Errorf("iam.DeleteAPIKey: %w", domain.ErrSessionLocked)
	}
	if authErr != nil {
		// The refusal says nothing about the key: not whether it exists,
		// not whose it is.
		return fmt.Errorf("iam.DeleteAPIKey: %w", domain.ErrAccessDenied)
	}
	if err != nil {
		return fmt.Errorf("iam.DeleteAPIKey: %w: API key %s", domain.ErrEntityNotFound, bound(accessKeyID))
	}
	if err := s.store.DeleteAPIKey(ctx, accessKeyID, record); err != nil {
		return fmt.Errorf("iam.DeleteAPIKey: %w", err)
	}
	return nil
}

// UserRevocation is what RevokeUser did.
type UserRevocation struct {
	// SessionsEnded says that every console session of the user is ended.
	SessionsEnded bool
	// KeysRevoked are the API keys deleted, by access key ID.
	KeysRevoked []string
	// KeysLeft are the keys that could not be deleted: asking again
	// deletes them.
	KeysLeft []string
}

// RevokeUser ends every console session of a user and deletes every API key
// of theirs (PLAN Goal Y): what is left of their access is a new sign-in
// with their password. The user itself is not changed - disabling is the
// stop that holds at once and for good. It needs admin:PutUser and
// admin:DeleteAPIKey on the user, both asked first: a refusal of either is
// audited and nothing is done. It is not one change: the sessions are ended
// in one entry, recorded with it, and each key is deleted with a record of
// its own; a key made meanwhile, or one that could not be deleted, is said
// to be left, and asking again deletes it.
func (s *IAMService) RevokeUser(ctx context.Context, p iam.Principal, name string) (UserRevocation, error) {
	record, err := s.allow(ctx, p, iam.ActionPutUser, "user", name, map[string]string{"change": "revoke sessions and keys"})
	if err != nil {
		return UserRevocation{}, fmt.Errorf("iam.RevokeUser: %w", err)
	}
	if _, err := s.allow(ctx, p, iam.ActionDeleteKey, "user", name, nil); err != nil {
		return UserRevocation{}, fmt.Errorf("iam.RevokeUser: %w", err)
	}
	if _, err := s.store.GetUser(ctx, name); err != nil {
		return UserRevocation{}, fmt.Errorf("iam.RevokeUser: %w", err)
	}
	var done UserRevocation
	if s.sessions == nil {
		// No sessions to end: the keys go, and what the user owns is
		// stopped all the same.
		keysErr := s.revokeKeys(ctx, p, name, &done)
		if err := s.stopOwned(ctx, p, name, s.clock.Now()); err != nil {
			return done, errors.Join(keysErr,
				fmt.Errorf("iam.RevokeUser: the transformations the user set are not stopped: %w: %w", domain.ErrOwnedNotStopped, err))
		}
		return done, keysErr
	}
	ended, err := s.endSessions(ctx, name, record)
	if err != nil {
		return done, fmt.Errorf("iam.RevokeUser: the sessions of the user are not ended: %w", err)
	}
	done.SessionsEnded = true
	// The keys go whether or not the rules can be stopped, and the rules
	// are stopped whether or not every key could go.
	keysErr := s.revokeKeys(ctx, p, name, &done)
	if err := s.stopOwned(ctx, p, name, ended); err != nil {
		return done, errors.Join(keysErr,
			fmt.Errorf("iam.RevokeUser: the sessions are ended, the transformations the user set are not stopped: %w: %w", domain.ErrOwnedNotStopped, err))
	}
	return done, keysErr
}

// revokeKeys deletes every API key of a user for RevokeUser, saying in done
// which went and which are left.
func (s *IAMService) revokeKeys(ctx context.Context, p iam.Principal, name string, done *UserRevocation) error {
	// The keys are listed again after each round: a key made while the
	// others were deleted is deleted too, and whatever is still there at the
	// end - made after the last round, or refused - is said in KeysLeft.
	failed := map[string]bool{}
	for round := 0; ; round++ {
		keys, err := s.store.ListAPIKeys(ctx, name)
		if err != nil {
			return fmt.Errorf("iam.RevokeUser: the keys could not be listed: %w", err)
		}
		var left []string
		for _, key := range keys {
			if failed[key.AccessKeyID] {
				left = append(left, key.AccessKeyID)
			}
		}
		pending := len(keys) - len(left)
		if pending == 0 || round == revokeRounds {
			for _, key := range keys {
				if !failed[key.AccessKeyID] && pending > 0 {
					left = append(left, key.AccessKeyID)
				}
			}
			done.KeysLeft = left
			return nil
		}
		for _, key := range keys {
			if failed[key.AccessKeyID] {
				continue
			}
			resource := iam.Resource{Admin: "user/" + name}
			details := map[string]string{"access_key_id": bound(key.AccessKeyID), "change": "revoke"}
			deletion := s.auditor.Record(p, iam.ActionDeleteKey, resource, audit.Succeeded, details)
			if err := s.store.DeleteAPIKey(ctx, key.AccessKeyID, deletion); err != nil && !errors.Is(err, domain.ErrEntityNotFound) {
				failed[key.AccessKeyID] = true
				details["reason"] = "the key could not be deleted: " + errorKind(err)
				s.auditor.Succeeded(ctx, s.auditor.Record(p, iam.ActionDeleteKey, resource, audit.Failed, details))
				continue
			}
			done.KeysRevoked = append(done.KeysRevoked, key.AccessKeyID)
		}
	}
}

// revokeRounds is how many times RevokeUser lists the keys of a user again
// to delete one made meanwhile.
const revokeRounds = 3

// ListAPIKeys returns the keys of a user. Secrets are not part of the
// answer in any form.
func (s *IAMService) ListAPIKeys(ctx context.Context, p iam.Principal, owner string) ([]iam.APIKey, error) {
	if _, err := s.allow(ctx, p, iam.ActionListKeys, "user", owner, nil); err != nil {
		return nil, fmt.Errorf("iam.ListAPIKeys: %w", err)
	}
	if owner == "" {
		return nil, fmt.Errorf("iam.ListAPIKeys: %w: name the user whose keys to list", domain.ErrInvalidArgument)
	}
	keys, err := s.store.ListAPIKeys(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("iam.ListAPIKeys: %w", err)
	}
	for i := range keys {
		keys[i].Secret = iam.SealedSecret{}
	}
	return keys, nil
}

// ListAllAPIKeys returns every API key of the deployment, each with its
// owner and never its secret, sorted by owner and then by access key ID
// (ADR-0047). It is decided once, as iam.ActionListKeys on the users as a
// whole: a caller allowed the keys of some users only is refused, and the
// refusal audited - there is no filtering per owner.
func (s *IAMService) ListAllAPIKeys(ctx context.Context, p iam.Principal) ([]iam.APIKey, error) {
	if _, err := s.allow(ctx, p, iam.ActionListKeys, "user", "", nil); err != nil {
		return nil, fmt.Errorf("iam.ListAllAPIKeys: %w", err)
	}
	keys, err := s.store.ListAPIKeys(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("iam.ListAllAPIKeys: %w", err)
	}
	for i := range keys {
		keys[i].Secret = iam.SealedSecret{}
	}
	slices.SortFunc(keys, func(a, b iam.APIKey) int {
		return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.AccessKeyID, b.AccessKeyID))
	})
	return keys, nil
}

// AuditLog returns up to limit records of the audit trail after the given
// sequence number, verified against the hash chain. The error wraps
// domain.ErrIntegrity when the trail has been tampered with.
func (s *IAMService) AuditLog(ctx context.Context, p iam.Principal, after uint64, limit int) ([]audit.Record, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetAuditLog, "audit", "", nil); err != nil {
		return nil, fmt.Errorf("iam.AuditLog: %w", err)
	}
	records, err := ReadAudit(ctx, s.trail, after, limit)
	if err != nil {
		return nil, fmt.Errorf("iam.AuditLog: %w", err)
	}
	return records, nil
}

// AuditNewest returns up to limit records of the audit trail newest first:
// those numbered below before, or the newest when before is 0 (PLAN Goal Z).
// The page is the window of the trail it covers, read and verified against
// the hash chain as AuditLog reads it, then turned round. It also returns
// the number of the newest record there is, 0 for an empty trail, so that a
// console can tell what is new since. The error wraps domain.ErrIntegrity
// when the trail has been tampered with.
func (s *IAMService) AuditNewest(ctx context.Context, p iam.Principal, before uint64, limit int) ([]audit.Record, uint64, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetAuditLog, "audit", "", nil); err != nil {
		return nil, 0, fmt.Errorf("iam.AuditNewest: %w", err)
	}
	if limit <= 0 || limit > ports.MaxAuditPage {
		return nil, 0, fmt.Errorf("iam.AuditNewest: %w: limit must be 1 to %d", domain.ErrInvalidArgument, ports.MaxAuditPage)
	}
	latest, err := s.trail.LatestAuditSequence(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("iam.AuditNewest: %w", err)
	}
	top := latest
	if before != 0 && before-1 < top {
		top = before - 1
	}
	if top == 0 {
		return []audit.Record{}, latest, nil
	}
	after := uint64(0)
	if top > uint64(limit) {
		after = top - uint64(limit)
	}
	records, err := ReadAudit(ctx, s.trail, after, countOf(top-after))
	if err != nil {
		return nil, 0, fmt.Errorf("iam.AuditNewest: %w", err)
	}
	// A record appended since the newest was read is not part of this page.
	kept := records[:0]
	for _, r := range records {
		if r.Sequence <= top {
			kept = append(kept, r)
		}
	}
	slices.Reverse(kept)
	return kept, latest, nil
}

// countOf is a number of records as an int; one past what an int holds, as
// none can be, is the most an int holds.
func countOf(n uint64) int {
	if n > math.MaxInt {
		return math.MaxInt
	}
	return int(n)
}
