package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// DefaultShareBuilders is how many packages one node builds at once when
// EmailShareServiceConfig.Builders is 0.
const DefaultShareBuilders = 2

// failTimeout bounds how long recording a failed build may take.
const failTimeout = 10 * time.Second

// shareRefusal is the one answer to a send whose password or code is not
// right: it does not say which (ADR-0051 item 2); the audit trail does.
const shareRefusal = "the password or the security code is not right"

// EmailShareService sends files by email (PLAN Goal AT, ADR-0051): a
// console user asks for a security code, mailed to their own address; then
// sends the object version to any address with their password and the code,
// judged together. The version is sealed into a package under a one-time
// password, stored encrypted as an ownerless extent and committed on its
// share; then the recipient is mailed a one-time link and, apart, the
// password. It also lists, reads and revokes shares. Every decision about
// who may is the single authorizer's; the one-time password, the link's
// token and the code are made here, mailed, and forgotten - only their
// hashes are kept, and none is logged or audited.
type EmailShareService struct {
	cfg    EmailShareServiceConfig
	builds chan struct{}
	wg     sync.WaitGroup
	// decoy is the hash of a random value nobody knows, made once: a send
	// naming a request that is not there, or not the caller's, is checked
	// against it so that its answer takes about as long as a wrong code's.
	decoy string

	entropyMu sync.Mutex
}

// EmailShareServiceConfig lists what an EmailShareService depends on.
type EmailShareServiceConfig struct {
	Shares   ports.EmailShares
	Settings ports.SharingSettingsStore
	// Objects reads the version sent and writes, opens and discards
	// packages.
	Objects *ObjectService
	Users   ports.IAMStore
	// Sessions judges the password typed with a send.
	Sessions PasswordConfirmer
	// Hasher makes and checks the Argon2id hashes of the code and the
	// one-time password.
	Hasher ports.PasswordHasher
	// Mail gives the settings messages are sent with; Mailer sends them.
	Mail   *MailSettingsService
	Mailer ports.Mailer
	Sealer ports.ArchiveSealer
	Authz  ports.Authorizer
	// Auditor builds the records of every step; without one nothing is
	// sent.
	Auditor *Auditor
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
	// Brand is the product, its version and its mark, for the messages.
	Brand mail.Brand
	// Lifetime is the context the work after an answer runs under: the
	// mail of a code, the building and mailing of a package.
	Lifetime context.Context
	// Builders is how many packages are built at once; 0 is
	// DefaultShareBuilders.
	Builders int
}

// NewEmailShareService returns an EmailShareService.
func NewEmailShareService(cfg EmailShareServiceConfig) (*EmailShareService, error) {
	if cfg.Shares == nil || cfg.Settings == nil || cfg.Objects == nil || cfg.Users == nil || cfg.Sessions == nil ||
		cfg.Hasher == nil || cfg.Mail == nil || cfg.Mailer == nil || cfg.Sealer == nil || cfg.Authz == nil ||
		cfg.Auditor == nil || cfg.Clock == nil || cfg.Entropy == nil || cfg.Logger == nil || cfg.Lifetime == nil {
		return nil, fmt.Errorf("app.NewEmailShareService: %w: a dependency is missing", domain.ErrInvalidArgument)
	}
	if cfg.Builders == 0 {
		cfg.Builders = DefaultShareBuilders
	}
	if cfg.Builders < 1 {
		return nil, fmt.Errorf("app.NewEmailShareService: %w: %d builders", domain.ErrInvalidArgument, cfg.Builders)
	}
	value, err := randomHex(cfg.Entropy, 32)
	if err != nil {
		return nil, fmt.Errorf("app.NewEmailShareService: %w", err)
	}
	decoy, err := cfg.Hasher.Hash(value)
	if err != nil {
		return nil, fmt.Errorf("app.NewEmailShareService: %w", err)
	}
	return &EmailShareService{cfg: cfg, builds: make(chan struct{}, cfg.Builders), decoy: decoy}, nil
}

// waste checks the password and the code of a send against the decoy hash,
// as judge would check them, and forgets the outcome: a request that is
// not there or not the caller's is answered after about as much work as a
// wrong code, so the time of the answer does not tell them apart. Nothing
// is counted - no wrong code, no failed password.
func (s *EmailShareService) waste(in SendInput) {
	_, _ = s.cfg.Hasher.Verify(s.decoy, in.Password)
	if share.ValidateCode(in.Code) == nil {
		_, _ = s.cfg.Hasher.Verify(s.decoy, in.Code)
	}
}

// Wait returns once the work begun after answers - mails and builds - has
// ended. It is for tests and for an orderly stop.
func (s *EmailShareService) Wait() {
	s.wg.Wait()
}

// random returns n random bytes as hexadecimal.
func (s *EmailShareService) random(n int) (string, error) {
	s.entropyMu.Lock()
	defer s.entropyMu.Unlock()
	return randomHex(s.cfg.Entropy, n)
}

// secret draws a secret with draw from the service's entropy.
func (s *EmailShareService) secret(draw func(io.Reader) (string, error)) (string, error) {
	s.entropyMu.Lock()
	defer s.entropyMu.Unlock()
	return draw(s.cfg.Entropy)
}

// Availability says whether files can be sent by email now, and why not.
type Availability struct {
	Enabled bool
	// SenderEmailMasked is the caller's address, masked (share.MaskEmail),
	// where a code would be mailed; empty when they have none.
	SenderEmailMasked string
	// Reason is why not: AvailabilitySharingOff, AvailabilityNoMail or
	// AvailabilityBelowLevel; empty when Enabled.
	Reason string
	// Settings are the settings as they hold for the caller
	// (share.Settings.ForUser, ADR-0053): the largest file and the files of
	// a day are the caller's own when they have them.
	Settings share.Settings
}

// The reasons files cannot be sent by email.
const (
	AvailabilitySharingOff = "sharing-off"
	AvailabilityNoMail     = "no-mail"
	AvailabilityBelowLevel = "below-level"
)

// Availability reports whether files can be sent by email: sharing on,
// mail configured, and every member at metadata level 16; the caller's own
// address, masked, where a code would be mailed; and the settings as they
// hold for the caller - their own limits, when they have them. It tells
// nothing of what the caller may send, nor of any other user, and is for
// any caller who authenticated.
func (s *EmailShareService) Availability(ctx context.Context, p iam.Principal) (Availability, error) {
	masked := ""
	var own iam.User
	if p.User != "" && p.Share == "" {
		// The caller's own address, masked, where a code would go, and
		// their own limits: of the user who is the caller, and nobody
		// else.
		if user, err := s.cfg.Users.GetUser(ctx, p.User); err == nil && (p.UserCreatedAt.IsZero() || p.UserCreatedAt.Equal(user.CreatedAt)) {
			own = user
			if user.Email != "" {
				masked = share.MaskEmail(user.Email)
			}
		}
	}
	settings, err := s.cfg.Settings.GetSharingSettings(ctx)
	settings = settings.ForUser(own.MaxShareBytes, own.MaxSharesPerDay)
	var below *ports.BelowLevelError
	switch {
	case errors.As(err, &below):
		return Availability{Reason: AvailabilityBelowLevel, SenderEmailMasked: masked}, nil
	case err != nil:
		return Availability{}, fmt.Errorf("emailshare.Availability: %w", err)
	case !settings.Enabled:
		return Availability{Reason: AvailabilitySharingOff, Settings: settings, SenderEmailMasked: masked}, nil
	}
	if _, err := s.cfg.Mail.Opened(ctx); err != nil {
		return Availability{Reason: AvailabilityNoMail, Settings: settings, SenderEmailMasked: masked}, nil
	}
	return Availability{Enabled: true, Settings: settings, SenderEmailMasked: masked}, nil
}

// ready returns the settings of sharing and of mail when files can be sent
// by email; otherwise the error wraps domain.ErrUnavailable.
func (s *EmailShareService) ready(ctx context.Context) (share.Settings, mail.Settings, error) {
	settings, err := s.cfg.Settings.GetSharingSettings(ctx)
	if err != nil {
		return share.Settings{}, mail.Settings{}, err
	}
	if !settings.Enabled {
		return share.Settings{}, mail.Settings{}, fmt.Errorf("%w: sending files by email is turned off", domain.ErrUnavailable)
	}
	mailSettings, err := s.cfg.Mail.Opened(ctx)
	if err != nil {
		return share.Settings{}, mail.Settings{}, fmt.Errorf("%w: mail is not configured", domain.ErrUnavailable)
	}
	return settings, mailSettings, nil
}

// The reasons a code cannot be issued for a sender or an object
// (ShareCodeRefusal).
const (
	// RefusedSSEC: the object is under a customer's key, which the server
	// cannot read to send.
	RefusedSSEC = "sse-c"
	// RefusedNoEmail: the sender has no email address to mail a code to.
	RefusedNoEmail = "no-email"
	// RefusedNoPassword: the sender has no password of this deployment to
	// type again.
	RefusedNoPassword = "no-password"
)

// ShareCodeRefusal is why a code cannot be issued: one of the Refused*
// reasons, which the inbound adapter tells apart. It wraps
// domain.ErrInvalidArgument.
type ShareCodeRefusal struct {
	Reason string
	detail string
}

// Error implements error.
func (e *ShareCodeRefusal) Error() string {
	return domain.ErrInvalidArgument.Error() + ": " + e.detail
}

// Unwrap returns domain.ErrInvalidArgument.
func (e *ShareCodeRefusal) Unwrap() error { return domain.ErrInvalidArgument }

// consoleUser reports whether p is the user of a console session, who can
// type a password again; token is the session's.
func consoleUser(p iam.Principal, token string) bool {
	return token != "" && p.User != "" && p.AccessKeyID == "" && !p.Root && p.NodeID == "" && p.Service == "" && p.Share == "" &&
		!p.Session.Presigned
}

// ShareCodeInput names the object version to send.
type ShareCodeInput struct {
	Bucket string
	Key    string
	// VersionID names a version as clients do; empty is the current one.
	VersionID string
}

// ShareCodeIssued is what a sender is told of the code mailed to them.
type ShareCodeIssued struct {
	RequestID string
	ExpiresAt time.Time
	// SentTo is the sender's address, masked.
	SentTo string
}

// shareActions are what sending an object needs: reading the version sent
// - pinned when the code is issued, and read by its ID from then on - and
// sending it. Pinning the current version reads it as s3:GetObject besides.
var shareActions = []iam.Action{iam.ActionShareByEmail, iam.ActionGetObjectVersion}

// authorizeShare asks the authorizer whether p may send the object.
func (s *EmailShareService) authorizeShare(ctx context.Context, p iam.Principal, ref share.ObjectRef) error {
	resource := iam.Resource{Bucket: ref.Bucket, Key: ref.Key}
	for _, action := range shareActions {
		if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: resource}); err != nil {
			return err
		}
	}
	return nil
}

// refuseNonConsole refuses, and audits, a caller who is not the user of a
// console session.
func (s *EmailShareService) refuseNonConsole(ctx context.Context, p iam.Principal, ref share.ObjectRef) error {
	const reason = "only a console session can send a file by email"
	s.cfg.Auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionShareByEmail, Resource: iam.Resource{Bucket: ref.Bucket, Key: ref.Key}}, reason)
	return fmt.Errorf("%w: %s", domain.ErrAccessDenied, reason)
}

// sender returns the sender's record, refused for one who cannot send:
// disabled, without a local password or without an email address.
func (s *EmailShareService) sender(ctx context.Context, name string) (iam.User, error) {
	user, err := s.cfg.Users.GetUser(ctx, name)
	if err != nil {
		return iam.User{}, err
	}
	switch {
	case user.Disabled:
		return iam.User{}, fmt.Errorf("%w: the user is disabled", domain.ErrAccessDenied)
	case user.PasswordHash == "":
		return iam.User{}, &ShareCodeRefusal{Reason: RefusedNoPassword, detail: "a user without a password of this deployment cannot send files by email"}
	case user.Email == "":
		return iam.User{}, &ShareCodeRefusal{Reason: RefusedNoEmail, detail: "the user has no email address to send a security code to"}
	}
	return user, nil
}

// version returns the version to send, read as p, judged sendable under
// the settings: not under SSE-C, not over the largest size.
func (s *EmailShareService) version(ctx context.Context, p iam.Principal, bucketName, key, versionID string, settings share.Settings) (object.Version, error) {
	var version object.Version
	var err error
	if versionID == "" {
		version, err = s.cfg.Objects.Head(ctx, p, bucketName, key)
	} else {
		ref, perr := object.ParseVersionRef(versionID)
		if perr != nil {
			return object.Version{}, perr
		}
		version, err = s.cfg.Objects.HeadVersion(ctx, p, bucketName, key, ref)
	}
	if err != nil {
		return object.Version{}, err
	}
	switch {
	case version.Encryption.Mode == object.SSEC:
		return object.Version{}, &ShareCodeRefusal{Reason: RefusedSSEC, detail: "an object under a customer's key (SSE-C) cannot be read by the server to be sent"}
	case version.Size > settings.MaxObjectBytes:
		return object.Version{}, fmt.Errorf("%w: the object is %d bytes; at most %d can be sent", domain.ErrEntityTooLarge, version.Size, settings.MaxObjectBytes)
	}
	return version, nil
}

// forSender returns the settings as they hold for the sender (ADR-0053):
// their own limits (share.Settings.ForUser) when user is the user the
// principal's session began as, the settings otherwise. The day's count is
// judged by the store, where the share is made, by the same rule.
func forSender(settings share.Settings, p iam.Principal, user iam.User) share.Settings {
	if !p.UserCreatedAt.IsZero() && !p.UserCreatedAt.Equal(user.CreatedAt) {
		return settings
	}
	return settings.ForUser(user.MaxShareBytes, user.MaxSharesPerDay)
}

// fileName is the object's name as the messages give it: the last segment
// of its key, or the package's entry name when that is not a name.
func fileName(key string) string {
	name := key[strings.LastIndexByte(strings.TrimRight(key, "/"), '/')+1:]
	name = strings.TrimRight(name, "/")
	if name == "" || len(name) > 255 || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f || r == 0xfffd }) {
		return share.ArchiveEntryName(key)
	}
	return name
}

// RequestCode mails the sender a security code for an object version - the
// one named, or the current one, pinned now. The caller must be the user of
// a console session (sessionToken is its token), enabled, with a password
// of this deployment and an email address, and be allowed
// s3:GetObjectVersion and s3:ShareByEmail on the object (shareActions), and
// s3:GetObject when no version is named. The code is issued
// through the store, which limits how many a user gets, and mailed after the
// answer; only its hash is kept.
//
// The error wraps domain.ErrAccessDenied (not a console session, not
// allowed, disabled), domain.ErrInvalidArgument (SSE-C, no password, no
// email address), domain.ErrEntityTooLarge, domain.ErrTooManyAttempts,
// domain.ErrUnavailable (sharing off, no mail, below level 16) and the
// errors of reading the object.
func (s *EmailShareService) RequestCode(ctx context.Context, p iam.Principal, sessionToken string, in ShareCodeInput) (ShareCodeIssued, error) {
	ref := share.ObjectRef{Bucket: in.Bucket, Key: in.Key, VersionID: in.VersionID}
	if err := s.authorizeShare(ctx, p, ref); err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	if !consoleUser(p, sessionToken) {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", s.refuseNonConsole(ctx, p, ref))
	}
	settings, mailSettings, err := s.ready(ctx)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	user, err := s.sender(ctx, p.User)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	version, err := s.version(ctx, p, in.Bucket, in.Key, in.VersionID, forSender(settings, p, user))
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	ref.VersionID = version.Ref().String()
	code, err := s.secret(share.NewCode)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	hash, err := s.cfg.Hasher.Hash(code)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	id, err := s.random(16)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, iam.Resource{Bucket: ref.Bucket, Key: ref.Key}, audit.Succeeded,
		map[string]string{"step": "security code issued", "request": id, "version": ref.VersionID})
	issued, err := s.cfg.Shares.IssueShareCode(ctx, share.CodeRequest{
		Version: share.RecordVersion, ID: id, User: p.User, Object: ref, CodeHash: hash, State: share.CodePending,
	}, record)
	if err != nil {
		return ShareCodeIssued{}, fmt.Errorf("emailshare.RequestCode: %w", err)
	}
	s.later(func(ctx context.Context) { s.mailCode(ctx, p, mailSettings, user, code, fileName(ref.Key), issued) })
	return ShareCodeIssued{RequestID: issued.ID, ExpiresAt: issued.ExpiresAt, SentTo: share.MaskEmail(user.Email)}, nil
}

// later runs work after the answer, under the service's lifetime.
func (s *EmailShareService) later(work func(ctx context.Context)) {
	s.wg.Go(func() { work(s.cfg.Lifetime) })
}

// mailCode mails a sender their code. A failure is audited and logged by
// its kind; the code is not.
func (s *EmailShareService) mailCode(ctx context.Context, p iam.Principal, settings mail.Settings, user iam.User, code, name string, issued share.CodeRequest) {
	messageID, err := s.random(16)
	if err == nil {
		var message mail.Message
		message, err = mail.ShareCodeMessage(settings, s.cfg.Brand, user.Name, user.Email, code, name, messageID, s.cfg.Clock.Now().UTC())
		if err == nil {
			err = s.cfg.Mailer.Send(ctx, settings, message)
		}
	}
	if err != nil {
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(p, iam.ActionShareByEmail, iam.Resource{Bucket: issued.Object.Bucket, Key: issued.Object.Key},
			audit.Failed, map[string]string{"step": "security code not mailed", "request": issued.ID, "error": errorKind(err)}))
		s.cfg.Logger.WarnContext(ctx, "a security code could not be mailed", slog.String("user", user.Name), slog.String("error", errorKind(err)))
	}
}

// SendInput is what a sender gives to send a file: the code request, the
// destination, their password and the code.
type SendInput struct {
	RequestID   string
	Destination string
	// Message is what the sender writes to the recipient, if anything
	// (share.NormaliseMessage). It is mailed with the link and kept nowhere.
	Message  string
	Password string
	Code     string
}

// Send sends the object version of a code request to a destination. The
// caller must be the user of the console session of sessionToken, the user
// the code was issued to, and still be allowed to send the object. A
// locked session is refused domain.ErrSessionLocked before the request is
// looked at. On a request of the caller the password and the code are both judged; any
// refusal of either is the one domain.ErrAccessDenied (shareRefusal) and
// the audit trail says which. A request that is not there, or is another
// user's, gets the same answer after as much hashing - the password and
// the code checked against a decoy hash - and counts nothing: no wrong
// code, no failed password. A wrong code is counted through the store (the
// fifth voids the request). The password is judged by
// SessionService.Confirm: an address that keeps failing gets
// domain.ErrTooManyAttempts and a session ended by it
// domain.ErrCredentialNotFound, as at an unlock.
//
// On success the share is recorded, preparing, consuming the code in the
// same entry (domain.ErrCodeSpent when it cannot be used,
// domain.ErrTooManyAttempts past the day's limit), and returned at once; it
// is then built, stored, mailed and marked sent after the answer.
func (s *EmailShareService) Send(ctx context.Context, p iam.Principal, sessionToken string, in SendInput) (share.Share, error) {
	destination := strings.TrimSpace(in.Destination)
	if err := iam.ValidateEmail(destination); err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	message, err := share.NormaliseMessage(in.Message)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	if err := s.refuseLocked(ctx, p); err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	code, err := s.cfg.Shares.GetShareCode(ctx, in.RequestID)
	if errors.Is(err, domain.ErrEntityNotFound) {
		// A request that is not there - never issued, or purged - is a
		// wrong code all the same: the one answer, after as much work,
		// and a record.
		s.waste(in)
		s.cfg.Auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionShareByEmail, Resource: emailSharesResource()},
			"a security code request that is not there")
		return share.Share{}, fmt.Errorf("emailshare.Send: %w: %s", domain.ErrAccessDenied, shareRefusal)
	}
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	resource := iam.Resource{Bucket: code.Object.Bucket, Key: code.Object.Key}
	if code.User != p.User {
		// Another user's request is answered as a wrong code, after as
		// much work, and recorded - before the authorizer is asked, so
		// whether the caller may send its object is not told either. It
		// counts no wrong code against its owner.
		s.waste(in)
		s.cfg.Auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionShareByEmail, Resource: resource},
			"a security code request of another user")
		return share.Share{}, fmt.Errorf("emailshare.Send: %w: %s", domain.ErrAccessDenied, shareRefusal)
	}
	if err := s.authorizeShare(ctx, p, code.Object); err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	if !consoleUser(p, sessionToken) {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", s.refuseNonConsole(ctx, p, code.Object))
	}
	settings, mailSettings, err := s.ready(ctx)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	if err := s.judge(ctx, p, sessionToken, in, code, resource); err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	user, err := s.sender(ctx, p.User)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	if !p.UserCreatedAt.IsZero() && !p.UserCreatedAt.Equal(user.CreatedAt) {
		// The user was made again under the name since the session began.
		return share.Share{}, fmt.Errorf("emailshare.Send: %w: the session is of another user of the name", domain.ErrAccessDenied)
	}
	version, err := s.version(ctx, p, code.Object.Bucket, code.Object.Key, code.Object.VersionID, forSender(settings, p, user))
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	secrets, made, err := s.newShare(p, user, destination, code, version)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	secrets.message = message
	details := map[string]string{
		"step": "sent by email", "share": made.ID, "request": code.ID, "version": code.Object.VersionID, "destination": destination,
	}
	if message != "" {
		// That there was one, and how long: never what it said.
		details["message_characters"] = strconv.Itoa(utf8.RuneCountInString(message))
	}
	record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Succeeded, details)
	created, err := s.cfg.Shares.CreateShare(ctx, made, code.ID, record)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Send: %w", err)
	}
	s.later(func(ctx context.Context) { s.build(ctx, p, created, secrets, mailSettings) })
	return created, nil
}

// refuseLocked returns the authorizer's refusal of a locked session
// (domain.ErrSessionLocked, ADR-0027), asked about sending on no object in
// particular, before anything of a code request is looked at: a locked
// session is told that it is locked whatever request it names, and nothing
// about the request or the object. Any other answer is nil here; the
// object's own decision is asked later, of the caller's own request.
func (s *EmailShareService) refuseLocked(ctx context.Context, p iam.Principal) error {
	err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionShareByEmail, Resource: emailSharesResource()})
	if errors.Is(err, domain.ErrSessionLocked) {
		return err
	}
	return nil
}

// judge checks the password and the code of a send, both always; a wrong
// code is counted. Its refusal is the one answer, and the audit says which
// was wrong.
func (s *EmailShareService) judge(ctx context.Context, p iam.Principal, sessionToken string, in SendInput, code share.CodeRequest, resource iam.Resource) error {
	user, passwordErr := s.cfg.Sessions.Confirm(ctx, sessionToken, in.Password, p.Session)
	if passwordErr == nil && user != p.User {
		passwordErr = fmt.Errorf("%w: the session is not the caller's", domain.ErrAccessDenied)
	}
	codeOK := false
	if share.ValidateCode(in.Code) == nil {
		ok, err := s.cfg.Hasher.Verify(code.CodeHash, in.Code)
		if err != nil {
			return err
		}
		codeOK = ok
	}
	spent := false
	if !codeOK {
		record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Failed,
			map[string]string{"step": "wrong security code", "request": code.ID})
		if _, err := s.cfg.Shares.FailShareCode(ctx, code.ID, record); err != nil {
			if !errors.Is(err, domain.ErrCodeSpent) && !errors.Is(err, domain.ErrEntityNotFound) {
				return err
			}
			// The request is used, expired or void: the wrong code is
			// counted by no entry, and is audited below, with the one
			// answer, all the same.
			spent = true
		}
	}
	if errors.Is(passwordErr, domain.ErrTooManyAttempts) || errors.Is(passwordErr, domain.ErrCredentialNotFound) {
		// What the session use case says of the session, not of the code.
		return passwordErr
	}
	if passwordErr != nil || !codeOK {
		wrong := map[bool]string{true: "password and security code", false: "password"}[!codeOK]
		if passwordErr == nil {
			wrong = "security code"
		}
		if spent {
			wrong += " (the request was used, expired or void)"
		}
		s.cfg.Auditor.Denied(ctx, iam.Request{Principal: p, Action: iam.ActionShareByEmail, Resource: resource}, "wrong "+wrong)
		return fmt.Errorf("%w: %s", domain.ErrAccessDenied, shareRefusal)
	}
	return nil
}

// shareSecrets are what the recipient is mailed and nothing keeps: the
// one-time password, the link's token and what the sender wrote to them.
type shareSecrets struct {
	otp     string
	token   string
	message string
}

// newShare makes the secrets and the record of a share.
func (s *EmailShareService) newShare(p iam.Principal, user iam.User, destination string, code share.CodeRequest, version object.Version) (shareSecrets, share.Share, error) {
	otp, err := s.secret(share.NewOTP)
	if err != nil {
		return shareSecrets{}, share.Share{}, err
	}
	token, err := s.secret(share.NewToken)
	if err != nil {
		return shareSecrets{}, share.Share{}, err
	}
	otpHash, err := s.cfg.Hasher.Hash(otp)
	if err != nil {
		return shareSecrets{}, share.Share{}, err
	}
	id, err := s.random(16)
	if err != nil {
		return shareSecrets{}, share.Share{}, err
	}
	made := share.Share{
		Version: share.RecordVersion, ID: id, SenderUser: p.User, SenderEmail: user.Email, SenderUserCreatedAt: user.CreatedAt, Object: code.Object,
		ArchiveName: share.ArchiveEntryName(code.Object.Key), Size: version.Size, DestinationEmail: destination,
		CodeRequestedAt: code.RequestedAt, Status: share.StatusPreparing, OTPHash: otpHash, TokenHash: hashToken(token),
	}
	return shareSecrets{otp: otp, token: token}, made, nil
}

// packageRoom is the most a package of an object of size bytes may take:
// Deflate stores what it cannot shrink in blocks of 64 KiB with 5 bytes
// each, and the archive adds headers.
func packageRoom(size int64) int64 {
	return size + size/1024 + 1<<20
}

// build seals, stores and mails a share, after the answer, one of
// Builders at a time on this node. Any failure marks the share failed and
// discards what was stored.
func (s *EmailShareService) build(ctx context.Context, p iam.Principal, sh share.Share, secrets shareSecrets, mailSettings mail.Settings) {
	select {
	case s.builds <- struct{}{}:
	case <-ctx.Done():
		s.fail(ctx, p, sh, "the node stopped", ctx.Err())
		return
	}
	defer func() { <-s.builds }()
	resource := iam.Resource{Bucket: sh.Object.Bucket, Key: sh.Object.Key}
	pkg, err := s.pack(ctx, p, sh, secrets.otp, resource)
	if err != nil {
		s.fail(ctx, p, sh, "the package could not be made", err)
		return
	}
	sh.Extent, sh.Encryption, sh.ArchiveSize = pkg.Extent, pkg.Encryption, pkg.ArchiveSize
	// The package is committed; the link's expiry is fixed by the entry
	// that marks the share sent, and the emails state it as stored.
	record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Succeeded,
		map[string]string{"step": "marked sent", "share": sh.ID})
	marked, err := s.cfg.Shares.MarkShareSent(ctx, sh.ID, record)
	if err != nil {
		// Revoked meanwhile, or not recorded: no email names the link.
		s.fail(ctx, p, sh, "the share could not be marked sent", err)
		return
	}
	now := s.cfg.Clock.Now().UTC()
	facts := mail.ShareFacts{
		Sender: sh.SenderUser, SenderEmail: sh.SenderEmail, FileName: fileName(sh.Object.Key), ArchiveName: share.ArchiveFileName(sh.Object.Key),
		Size: sh.Size, ArchiveSize: sh.ArchiveSize, ExpiresAt: marked.ExpiresAt, Life: marked.ExpiresAt.Sub(marked.SentAt),
		Message: secrets.message,
	}
	if err := s.mailRecipient(ctx, mailSettings, sh.DestinationEmail, secrets, facts, now); err != nil {
		s.fail(ctx, p, sh, "the emails could not be sent", err)
		return
	}
	s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Succeeded,
		map[string]string{"step": "link and password mailed", "share": sh.ID}))
}

// pack reads the version as the sender, seals it under the one-time password
// and stores it, committed on its share.
func (s *EmailShareService) pack(ctx context.Context, p iam.Principal, sh share.Share, otp string, resource iam.Resource) (ports.SharePackage, error) {
	ref, err := object.ParseVersionRef(sh.Object.VersionID)
	if err != nil {
		return ports.SharePackage{}, err
	}
	source, err := s.cfg.Objects.Get(ctx, p, GetInput{Bucket: sh.Object.Bucket, Key: sh.Object.Key, Version: &ref})
	if err != nil {
		return ports.SharePackage{}, err
	}
	reader, writer := io.Pipe()
	sealed := make(chan error, 1)
	go func() {
		defer func() { _ = source.Body.Close() }()
		entry := ports.ArchiveEntry{Name: sh.ArchiveName, Modified: source.Version.ModifiedAt}
		_, err := s.cfg.Sealer.Seal(ctx, writer, entry, otp, source.Body)
		_ = writer.CloseWithError(err)
		sealed <- err
	}()
	record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Succeeded,
		map[string]string{"step": "package stored", "share": sh.ID})
	pkg, err := s.cfg.Objects.WritePackage(ctx, reader, packageRoom(sh.Size), func(pkg ports.SharePackage) error {
		_, err := s.cfg.Shares.PackShare(ctx, sh.ID, pkg, record)
		return err
	})
	_ = reader.CloseWithError(errors.New("the package is no longer read"))
	if sealErr := <-sealed; err == nil && sealErr != nil {
		err = sealErr
	}
	if err != nil {
		return ports.SharePackage{}, err
	}
	return pkg, nil
}

// mailRecipient mails the link, then - apart - the one-time password.
func (s *EmailShareService) mailRecipient(ctx context.Context, settings mail.Settings, to string, secrets shareSecrets, facts mail.ShareFacts, now time.Time) error {
	for _, build := range []func(messageID string) (mail.Message, error){
		func(messageID string) (mail.Message, error) {
			return mail.ShareLinkMessage(settings, s.cfg.Brand, to, secrets.token, facts, messageID, now)
		},
		func(messageID string) (mail.Message, error) {
			return mail.SharePasswordMessage(settings, s.cfg.Brand, to, secrets.otp, facts, messageID, now)
		},
	} {
		messageID, err := s.random(16)
		if err != nil {
			return err
		}
		message, err := build(messageID)
		if err != nil {
			return err
		}
		if err := s.cfg.Mailer.Send(ctx, settings, message); err != nil {
			return err
		}
	}
	return nil
}

// fail marks a share whose build failed, discards its package and audits
// it; err is told by its kind only.
func (s *EmailShareService) fail(ctx context.Context, p iam.Principal, sh share.Share, reason string, err error) {
	// Recorded even when the node is stopping, within a bound: the store
	// closes after the builds are waited for.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failTimeout)
	defer cancel()
	resource := iam.Resource{Bucket: sh.Object.Bucket, Key: sh.Object.Key}
	record := s.cfg.Auditor.Record(p, iam.ActionShareByEmail, resource, audit.Failed,
		map[string]string{"step": reason, "share": sh.ID, "error": errorKind(err)})
	if _, markErr := s.cfg.Shares.MarkShareFailed(ctx, sh.ID, record); markErr != nil {
		// The sweeper takes a build that never ended for failed.
		s.cfg.Logger.WarnContext(ctx, "a file sent by email could not be marked failed", slog.String("share", sh.ID), slog.String("error", errorKind(markErr)))
	}
	if current, getErr := s.cfg.Shares.GetShare(ctx, sh.ID); getErr == nil {
		s.cfg.Objects.DiscardPackage(ctx, current.Extent)
	}
	s.cfg.Logger.WarnContext(ctx, "a file could not be sent by email", slog.String("share", sh.ID), slog.String("reason", reason),
		slog.String("error", errorKind(err)))
}

// emailSharesResource is what listing every share is asked on, and
// emailShareResource what one share is.
func emailSharesResource() iam.Resource { return iam.Resource{Admin: "email-shares"} }

func emailShareResource(id string) iam.Resource {
	return iam.Resource{Admin: "email-share/" + id}
}

// senderOf is who sent a share, in the words of iam.Request.ShareSender,
// when the caller is that user - the same name and the same creation time,
// so that a user made again under the name owns nothing of the one before
// - and empty otherwise. A time that is not known owns nothing.
func senderOf(p iam.Principal, user string, createdAt time.Time) string {
	if p.User == "" || p.Share != "" || p.User != user || p.UserCreatedAt.IsZero() || !p.UserCreatedAt.Equal(createdAt) {
		return ""
	}
	return "user/" + p.User
}

// List returns a page of shares, newest first: every share the filter
// chooses for who holds admin:ListEmailShares, and otherwise the caller's
// own - by name and by when their user was made - whatever the filter's
// sender says, as the authorizer allows the sender their own
// (iam.Request.ShareSender): an API key's own policy and a policy's Deny
// hold. Every refusal is the authorizer's, and audited.
func (s *EmailShareService) List(ctx context.Context, p iam.Principal, filter ports.ShareFilter) ([]share.Share, string, error) {
	req := iam.Request{Principal: p, Action: iam.ActionListEmailShares, Resource: emailSharesResource()}
	allowed, err := s.cfg.Authz.Allowed(ctx, req)
	if err != nil {
		return nil, "", fmt.Errorf("emailshare.List: %w", err)
	}
	if !allowed {
		req.ShareSender = senderOf(p, p.User, p.UserCreatedAt)
		if err := s.cfg.Authz.Authorize(ctx, req); err != nil {
			return nil, "", fmt.Errorf("emailshare.List: %w", err)
		}
		filter.Sender, filter.SenderCreatedAt = p.User, p.UserCreatedAt
	}
	shares, next, err := s.cfg.Shares.ListShares(ctx, filter)
	if err != nil {
		return nil, "", fmt.Errorf("emailshare.List: %w", err)
	}
	return shares, next, nil
}

// owned returns a share the authorizer lets the caller have for action:
// its sender by ownership (iam.Request.ShareSender), anybody by the admin
// action. A refusal is domain.ErrEntityNotFound, as a share that is not
// there - but for a locked session, which is told so.
func (s *EmailShareService) owned(ctx context.Context, p iam.Principal, id string, action iam.Action) (share.Share, error) {
	found, err := s.cfg.Shares.GetShare(ctx, id)
	if err != nil {
		return share.Share{}, err
	}
	req := iam.Request{
		Principal: p, Action: action, Resource: emailShareResource(id),
		ShareSender: senderOf(p, found.SenderUser, found.SenderUserCreatedAt),
	}
	if err := s.cfg.Authz.Authorize(ctx, req); err != nil {
		if errors.Is(err, domain.ErrSessionLocked) {
			return share.Share{}, err
		}
		return share.Share{}, fmt.Errorf("%w: share %s", domain.ErrEntityNotFound, id)
	}
	return found, nil
}

// Get returns a share of the caller's own, or any share for who holds
// admin:GetEmailShare.
func (s *EmailShareService) Get(ctx context.Context, p iam.Principal, id string) (share.Share, error) {
	found, err := s.owned(ctx, p, id, iam.ActionGetEmailShare)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Get: %w", err)
	}
	return found, nil
}

// Revoke ends a share that is preparing or sent - the caller's own, or any
// for who holds admin:RevokeEmailShare - and discards its package. A share
// that has ended wraps domain.ErrShareGone.
func (s *EmailShareService) Revoke(ctx context.Context, p iam.Principal, id string) (share.Share, error) {
	if _, err := s.owned(ctx, p, id, iam.ActionRevokeEmailShare); err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Revoke: %w", err)
	}
	record := s.cfg.Auditor.Record(p, iam.ActionRevokeEmailShare, emailShareResource(id), audit.Succeeded, nil)
	revoked, err := s.cfg.Shares.RevokeShare(ctx, id, record)
	if err != nil {
		return share.Share{}, fmt.Errorf("emailshare.Revoke: %w", err)
	}
	s.cfg.Objects.DiscardPackage(ctx, revoked.Extent)
	return revoked, nil
}
