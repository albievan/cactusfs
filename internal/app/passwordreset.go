package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// The actions of the audit trail for resetting a password. They are asked
// of nobody - who resets a password has not authenticated - and are not in
// the catalogue.
const (
	ActionRequestResetLink iam.Action = "auth:RequestResetLink"
	ActionRedeemResetLink  iam.Action = "auth:RedeemResetLink"
)

// Bounds of resetting passwords.
const (
	// resetQueue is how many requests wait for the worker; more are
	// dropped, and logged.
	resetQueue = 64
	// resetsPerSource is how many requests, and confirmations, one
	// address makes in resetWindow before it is told to wait.
	resetsPerSource = 5
	resetWindow     = 15 * time.Minute
	// mailsPerUserAnHour is how many links one user is sent in an hour;
	// more requests for them are dropped without a word.
	mailsPerUserAnHour = 3
	// mostUsersARequest is how many users one request mails, when they
	// share an address.
	mostUsersARequest = 5
	// mostSources is how many source addresses are remembered; while that
	// many have asked within resetWindow, another is told to wait. It bounds
	// the memory the limits take.
	mostSources = 4096
	// mostServedPerNode is how many requests one node serves in
	// resetWindow, whoever asks: each is looked up and audited through Raft.
	// More are answered as any other and dropped, and logged.
	mostServedPerNode = 300
)

// PasswordResetService resets passwords by email (PLAN Goal W, ADR-0036). A
// request names a user or an email address and is answered at once, the
// same whatever it names, before anything is looked up; a worker then finds
// the users it names, issues each a token of one use, and mails a link with
// it. Only the token's hash is kept. Redeeming it sets the new password,
// removes the user's tokens and ends their sessions, in one entry.
type PasswordResetService struct {
	users    ports.IAMStore
	authz    ports.Authorizer
	resets   ports.PasswordResets
	settings *MailSettingsService
	mailer   ports.Mailer
	hasher   ports.PasswordHasher
	auditor  *Auditor
	clock    ports.Clock
	entropy  io.Reader
	logger   *slog.Logger
	// sessionsEnded is PasswordResetServiceConfig.SessionsEnded.
	sessionsEnded SessionsEnded

	queue chan resetRequest

	mu       sync.Mutex
	bySource map[string][]time.Time
	byUser   map[string][]time.Time
}

// PasswordResetServiceConfig lists what a PasswordResetService depends on.
type PasswordResetServiceConfig struct {
	Users ports.IAMStore
	// Authz decides whether a user may grant rights, and so is kept out
	// of resetting by email as cluster-admin is.
	Authz    ports.Authorizer
	Resets   ports.PasswordResets
	Settings *MailSettingsService
	Mailer   ports.Mailer
	Hasher   ports.PasswordHasher
	Auditor  *Auditor
	Clock    ports.Clock
	Entropy  io.Reader
	Logger   *slog.Logger
	// SessionsEnded, when set, is told once a new password has ended the
	// user's sessions (IAMService.WithSessionsEnded).
	SessionsEnded SessionsEnded
}

type resetRequest struct {
	login   string
	session iam.Session
}

// NewPasswordResetService returns a PasswordResetService. Its worker is Run.
func NewPasswordResetService(cfg PasswordResetServiceConfig) *PasswordResetService {
	return &PasswordResetService{
		users: cfg.Users, authz: cfg.Authz, resets: cfg.Resets, settings: cfg.Settings, mailer: cfg.Mailer, hasher: cfg.Hasher,
		auditor: cfg.Auditor, clock: cfg.Clock, entropy: cfg.Entropy, logger: cfg.Logger, sessionsEnded: cfg.SessionsEnded,
		queue: make(chan resetRequest, resetQueue), bySource: map[string][]time.Time{}, byUser: map[string][]time.Time{},
	}
}

// Enabled reports whether passwords can be reset: whether the deployment
// has settings of email. It tells nothing of any user.
func (s *PasswordResetService) Enabled(ctx context.Context) bool {
	_, err := s.settings.store.GetMailSettings(ctx)
	return err == nil
}

// within counts the times of a key inside the window and adds now when there
// are fewer than most; it reports whether now was added. A key with no time
// left in the window is forgotten.
func within(times map[string][]time.Time, key string, now time.Time, window time.Duration, most int) bool {
	kept := recent(times[key], now, window)
	if len(kept) >= most {
		times[key] = kept
		return false
	}
	times[key] = append(kept, now)
	return true
}

// recent returns the times inside the window, in place.
func recent(times []time.Time, now time.Time, window time.Duration) []time.Time {
	kept := times[:0]
	for _, at := range times {
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	return kept
}

// forget drops the keys with no time left in the window.
func forget(times map[string][]time.Time, now time.Time, window time.Duration) {
	for key, at := range times {
		if kept := recent(at, now, window); len(kept) == 0 {
			delete(times, key)
		} else {
			times[key] = kept
		}
	}
}

// sourceOf is what the limit of an address counts by: the address, or for
// IPv6 its /64, which one client commonly holds whole.
func sourceOf(session iam.Session) string {
	addr := session.SourceIP.Unmap()
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

// sourceAllowed applies the limit of an address. While mostSources
// addresses are remembered, those that have nothing left in the window are
// forgotten; if as many remain, a new one is told to wait.
func (s *PasswordResetService) sourceAllowed(session iam.Session, op string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	key := op + "\x00" + sourceOf(session)
	if _, known := s.bySource[key]; !known && len(s.bySource) >= mostSources {
		forget(s.bySource, now, resetWindow)
		if len(s.bySource) >= mostSources {
			return false
		}
	}
	return within(s.bySource, key, now, resetWindow, resetsPerSource)
}

// Sources returns how many source addresses the limits remember; for tests.
func (s *PasswordResetService) Sources() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bySource)
}

// Request asks for a link to reset the password of the user a login names:
// a user name or an email address. It is answered the same whatever the
// login names, before anything is looked up, and the work is done by the
// worker; only too many requests from one address are told
// (domain.ErrTooManyRequests).
func (s *PasswordResetService) Request(_ context.Context, login string, session iam.Session) error {
	if !s.sourceAllowed(session, "request") {
		return fmt.Errorf("passwordreset.Request: %w: too many requests from this address; wait a while", domain.ErrTooManyRequests)
	}
	if len(login) > iam.MaxEmailLength || login == "" {
		// Nothing can be named so: answered as anything else is.
		return nil
	}
	select {
	case s.queue <- resetRequest{login: login, session: session}:
	default:
		s.logger.Warn("a request to reset a password was dropped: too many are waiting")
	}
	return nil
}

// Run serves the requests until ctx ends.
func (s *PasswordResetService) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-s.queue:
			s.serve(ctx, r)
		}
	}
}

// Drain serves the requests waiting now, and returns. It is for tests: a
// node runs Run alone. Served beside Run it is as safe - the limits are
// locked and every change goes through Raft - only not in order.
func (s *PasswordResetService) Drain(ctx context.Context) {
	for {
		select {
		case r := <-s.queue:
			s.serve(ctx, r)
		default:
			return
		}
	}
}

// serve finds the users a request names and mails each a link.
func (s *PasswordResetService) serve(ctx context.Context, r resetRequest) {
	s.mu.Lock()
	served := within(s.byUser, "\x00node", s.clock.Now(), resetWindow, mostServedPerNode)
	if len(s.byUser) >= mostSources {
		forget(s.byUser, s.clock.Now(), time.Hour)
	}
	s.mu.Unlock()
	if !served {
		s.logger.WarnContext(ctx, "a request to reset a password was dropped: this node serves at most 300 in 15 minutes")
		return
	}
	anonymous := iam.Principal{Session: r.session}
	fail := func(reason string) {
		s.auditor.Succeeded(ctx, s.auditor.Record(anonymous, ActionRequestResetLink, iam.Resource{Admin: "user"}, audit.Failed,
			map[string]string{"reason": reason}))
	}
	settings, err := s.settings.Opened(ctx)
	if err != nil {
		fail("no mail settings, or they cannot be read")
		return
	}
	users, err := s.users.ListUsers(ctx)
	if err != nil {
		s.logger.ErrorContext(ctx, "a request to reset a password could not be served", slog.Any("error", err))
		return
	}
	var named []iam.User
	for _, u := range users {
		if (u.Name == r.login || iam.SameEmail(u.Email, r.login)) && len(named) < mostUsersARequest {
			named = append(named, u)
		}
	}
	sent := false
	for _, u := range named {
		if u.Disabled || u.PasswordHash == "" || u.Email == "" {
			continue
		}
		// No link for whoever holds cluster-admin (Albie, 2026-12-10): a
		// mailbox is no way into the deployment's every right.
		if admin, err := s.isClusterAdmin(ctx, u.Name); err != nil || admin {
			continue
		}
		s.mu.Lock()
		allowed := within(s.byUser, u.Name, s.clock.Now(), time.Hour, mailsPerUserAnHour)
		s.mu.Unlock()
		if !allowed {
			continue
		}
		if s.issueAndMail(ctx, anonymous, settings, u) {
			sent = true
		}
	}
	if !sent {
		fail("no link was sent")
	}
}

// issueAndMail issues a token for a user and mails it; it reports whether
// the link was sent.
func (s *PasswordResetService) issueAndMail(ctx context.Context, anonymous iam.Principal, settings mail.Settings, u iam.User) bool {
	token, err := randomHex(s.entropy, 32)
	if err != nil {
		return false
	}
	id, err := randomHex(s.entropy, 16)
	if err != nil {
		return false
	}
	now := s.clock.Now().UTC()
	record := s.auditor.Record(anonymous, ActionRequestResetLink, iam.Resource{Admin: "user/" + u.Name}, audit.Succeeded, nil)
	issued := ports.ResetToken{TokenHash: hashToken(token), User: u.Name, CreatedAt: now, ExpiresAt: now.Add(mail.ResetLife)}
	if err := s.resets.IssueReset(ctx, issued, record); err != nil {
		s.logger.WarnContext(ctx, "a link to reset a password could not be issued", slog.String("user", u.Name), slog.String("error", errorKind(err)))
		return false
	}
	message, err := mail.ResetMessage(settings, u.Name, u.Email, token, id, now)
	if err == nil {
		err = s.mailer.Send(ctx, settings, message)
	}
	if err != nil {
		s.auditor.Succeeded(ctx, s.auditor.Record(anonymous, ActionRequestResetLink, iam.Resource{Admin: "user/" + u.Name}, audit.Failed,
			map[string]string{"reason": "the link could not be sent"}))
		// What a relay answers often names the address it refused: only
		// the kind of failure is logged.
		s.logger.WarnContext(ctx, "a link to reset a password could not be sent", slog.String("user", u.Name), slog.String("error", errorKind(err)))
		return false
	}
	return true
}

// Confirm sets a new password with a token from a link. Whatever is wrong
// with the token - not there, used, expired, of a user who cannot have it -
// it is refused the same way (domain.ErrInvalidResetToken). On success the
// user's sessions end and their tokens go, in the entry that sets the
// password.
func (s *PasswordResetService) Confirm(ctx context.Context, token, password string, session iam.Session) error {
	if !s.sourceAllowed(session, "confirm") {
		return fmt.Errorf("passwordreset.Confirm: %w: too many attempts from this address; wait a while", domain.ErrTooManyRequests)
	}
	if len(password) < MinPasswordLength || len(password) > maxPasswordLength {
		return fmt.Errorf("passwordreset.Confirm: %w: a password must be %d to %d characters", domain.ErrInvalidArgument, MinPasswordLength, maxPasswordLength)
	}
	if !isHexToken(token) {
		s.auditor.AuthenticationFailed(ctx, string(ActionRedeemResetLink), "", session, "an invalid link")
		return fmt.Errorf("passwordreset.Confirm: %w", domain.ErrInvalidResetToken)
	}
	hash := hashToken(token)
	found, err := s.resets.LookupReset(ctx, hash)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidResetToken) {
			s.auditor.AuthenticationFailed(ctx, string(ActionRedeemResetLink), "", session, "an invalid link")
		}
		return fmt.Errorf("passwordreset.Confirm: %w", err)
	}
	// Whoever holds cluster-admin now - given it since the link was sent -
	// cannot use one: refused as any link that is no good is.
	if admin, err := s.isClusterAdmin(ctx, found.User); err != nil || admin {
		if err == nil {
			s.auditor.AuthenticationFailed(ctx, string(ActionRedeemResetLink), "", session, "a link of a cluster-admin")
			err = domain.ErrInvalidResetToken
		}
		return fmt.Errorf("passwordreset.Confirm: %w", err)
	}
	encoded, err := s.hasher.Hash(password)
	if err != nil {
		return fmt.Errorf("passwordreset.Confirm: %w", err)
	}
	now := s.clock.Now().UTC()
	mark := ports.Session{TokenHash: passwordChangeKey(found.User), User: found.User, CreatedAt: now, ExpiresAt: now.Add(SessionsEndHorizon)}
	user := iam.Principal{User: found.User, Session: session}
	record := s.auditor.Record(user, ActionRedeemResetLink, iam.Resource{Admin: "user/" + found.User}, audit.Succeeded,
		map[string]string{"password": "changed"})
	if err := s.resets.RedeemReset(ctx, hash, found.User, encoded, mark, record); err != nil {
		if errors.Is(err, domain.ErrInvalidResetToken) {
			s.auditor.AuthenticationFailed(ctx, string(ActionRedeemResetLink), "", session, "an invalid link")
		}
		return fmt.Errorf("passwordreset.Confirm: %w", err)
	}
	// The password is set and the sessions are ended; then what the user
	// set that outlives the mark is stopped. Meanwhile the mark keeps it
	// from acting, and a failure is audited and said.
	if s.sessionsEnded != nil {
		if err := s.sessionsEnded(ctx, found.User, now); err != nil {
			s.auditor.Succeeded(ctx, s.auditor.Record(user, ActionEndSessions, iam.Resource{Admin: "user/" + found.User}, audit.Failed,
				map[string]string{"reason": "the password is set, but the transformations the user set are not stopped", "error": errorKind(err)}))
			return fmt.Errorf("passwordreset.Confirm: the password is set, but the transformations the user set are not stopped yet; "+
				"they are tried again: %w: %w", domain.ErrOwnedNotStopped, err)
		}
	}
	return nil
}

// grantsRights are what makes a user cluster-admin in all but name: who
// may change any user, group, role or policy, or make a key for another
// user - or change themselves, a group they are in, a role or a policy
// they hold - can give themselves every right.
func grantsRights(identity iam.Identity, roles []string) []iam.Request {
	requests := []iam.Request{
		{Action: iam.ActionPutUser, Resource: iam.Resource{Admin: "user/*"}},
		{Action: iam.ActionPutUser, Resource: iam.Resource{Admin: "user/" + identity.User.Name}},
		{Action: iam.ActionPutGroup, Resource: iam.Resource{Admin: "group/*"}},
		{Action: iam.ActionPutRole, Resource: iam.Resource{Admin: "role/*"}},
		{Action: iam.ActionPutPolicy, Resource: iam.Resource{Admin: "policy/*"}},
		{Action: iam.ActionCreateKey, Resource: iam.Resource{Admin: "user/*"}},
	}
	for _, group := range identity.User.Groups {
		requests = append(requests, iam.Request{Action: iam.ActionPutGroup, Resource: iam.Resource{Admin: "group/" + group}})
	}
	for _, role := range roles {
		requests = append(requests, iam.Request{Action: iam.ActionPutRole, Resource: iam.Resource{Admin: "role/" + role}})
	}
	for _, policy := range identity.PolicyNames {
		requests = append(requests, iam.Request{Action: iam.ActionPutPolicy, Resource: iam.Resource{Admin: "policy/" + policy}})
	}
	return requests
}

// isClusterAdmin reports whether a user is kept out of resetting by email
// (Albie, 2026-12-10, "cluster-admin excluded"), in the stricter reading of
// CLAUDE.md section 3: who holds the built-in cluster-admin policy - through
// a role, a group or as a policy of their own - or who may, by any policy,
// grant rights (grantsRights), and so make themselves cluster-admin. It is
// the authorizer that decides, with the user's own policies.
func (s *PasswordResetService) isClusterAdmin(ctx context.Context, user string) (bool, error) {
	identity, err := s.users.ResolveUser(ctx, user)
	if err != nil {
		return false, err
	}
	if slices.Contains(identity.PolicyNames, iam.RoleClusterAdmin) {
		return true, nil
	}
	var groups []iam.Group
	for _, name := range identity.User.Groups {
		group, err := s.users.GetGroup(ctx, name)
		if err != nil && !errors.Is(err, domain.ErrEntityNotFound) {
			return false, err
		}
		groups = append(groups, group)
	}
	principal := iam.Principal{User: user, Policies: identity.Policies}
	for _, request := range grantsRights(identity, iam.RoleNames(identity.User, groups)) {
		request.Principal = principal
		allowed, err := s.authz.Allowed(ctx, request)
		if err != nil {
			return false, err
		}
		if allowed {
			return true, nil
		}
	}
	return false, nil
}

func isHexToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}
