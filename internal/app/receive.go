package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Bounds of receiving a file sent by email (ADR-0051 items 7 and 12).
const (
	// receiveAttempts is how many inspections and claims one address (an
	// IPv6 /64) makes in receiveWindow on one node before it is told to
	// wait.
	receiveAttempts = 20
	receiveWindow   = 15 * time.Minute
	// DefaultRenewEvery is how often a download in progress renews its
	// claim.
	DefaultRenewEvery = time.Minute
)

// The actions of the audit trail for receiving a file. They are asked of
// nobody - the recipient has not authenticated yet - and are not in the
// catalogue.
const (
	ActionInspectShare iam.Action = "share:Inspect"
	ActionClaimShare   iam.Action = "share:Claim"
)

// ReceiveService is the recipient's side of a file sent by email (ADR-0051
// items 6, 7 and 12): the link's token tells what the file is; the token and
// the one-time password together authenticate a share principal, which the
// single authorizer allows share:Receive on that share alone; the claim
// through Raft gives one download ticket at a time across the cluster; the
// download streams the package once and ends the link when its last byte is
// written. Every attempt is audited with its source address and limited
// per address on this node. The sender's right to send the object is judged
// again at the claim.
type ReceiveService struct {
	cfg ReceiveServiceConfig

	entropyMu sync.Mutex
	mu        sync.Mutex
	bySource  map[string][]time.Time
}

// ReceiveServiceConfig lists what a ReceiveService depends on.
type ReceiveServiceConfig struct {
	Shares ports.EmailShares
	// Objects opens and discards packages.
	Objects *ObjectService
	// Users resolves the sender, whose right is judged again at a claim.
	Users ports.IAMStore
	// Hasher checks the one-time password against its Argon2id hash.
	Hasher  ports.PasswordHasher
	Authz   ports.Authorizer
	Auditor *Auditor
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
	// RenewEvery is how often a download renews its claim; 0 is
	// DefaultRenewEvery. It must be well under share.RenewLease.
	RenewEvery time.Duration
}

// NewReceiveService returns a ReceiveService.
func NewReceiveService(cfg ReceiveServiceConfig) (*ReceiveService, error) {
	if cfg.Shares == nil || cfg.Objects == nil || cfg.Users == nil || cfg.Hasher == nil || cfg.Authz == nil ||
		cfg.Auditor == nil || cfg.Clock == nil || cfg.Entropy == nil || cfg.Logger == nil {
		return nil, fmt.Errorf("app.NewReceiveService: %w: a dependency is missing", domain.ErrInvalidArgument)
	}
	if cfg.RenewEvery == 0 {
		cfg.RenewEvery = DefaultRenewEvery
	}
	if cfg.RenewEvery < 0 || cfg.RenewEvery >= share.RenewLease {
		return nil, fmt.Errorf("app.NewReceiveService: %w: a claim is renewed within its lease", domain.ErrInvalidArgument)
	}
	return &ReceiveService{cfg: cfg, bySource: map[string][]time.Time{}}, nil
}

// admit applies the limit of an address: receiveAttempts in receiveWindow.
// While mostSources addresses are remembered, those with nothing left in
// the window are forgotten; if as many remain, a new one waits.
func (s *ReceiveService) admit(ctx context.Context, action iam.Action, session iam.Session) error {
	s.mu.Lock()
	now := s.cfg.Clock.Now()
	key := sourceOf(session)
	allowed := true
	if _, known := s.bySource[key]; !known && len(s.bySource) >= mostSources {
		forget(s.bySource, now, receiveWindow)
		allowed = len(s.bySource) < mostSources
	}
	allowed = allowed && within(s.bySource, key, now, receiveWindow, receiveAttempts)
	s.mu.Unlock()
	if !allowed {
		s.cfg.Auditor.AuthenticationFailed(ctx, string(action), "", session, "too many attempts from this address")
		return fmt.Errorf("%w: too many attempts from this address; wait a while", domain.ErrTooManyAttempts)
	}
	return nil
}

// found returns the share of a link's token. Whatever is wrong with the
// token it is domain.ErrEntityNotFound, and audited.
func (s *ReceiveService) found(ctx context.Context, action iam.Action, token string, session iam.Session) (share.Share, error) {
	if share.ValidateToken(token) != nil {
		s.cfg.Auditor.AuthenticationFailed(ctx, string(action), "", session, "a link that names no file")
		return share.Share{}, fmt.Errorf("%w: no file has this link", domain.ErrEntityNotFound)
	}
	found, err := s.cfg.Shares.ShareByTokenHash(ctx, hashToken(token))
	if errors.Is(err, domain.ErrEntityNotFound) {
		s.cfg.Auditor.AuthenticationFailed(ctx, string(action), "", session, "a link that names no file")
		return share.Share{}, fmt.Errorf("%w: no file has this link", domain.ErrEntityNotFound)
	}
	return found, err
}

// recipient is the principal of a share's recipient.
func recipient(id string, session iam.Session) iam.Principal {
	return iam.Principal{Share: id, Session: session}
}

// Inspect returns the share a link's token stands for: what the recipient's
// page shows, all of it in the email already. A token that names no share
// is domain.ErrEntityNotFound; an address that keeps trying
// domain.ErrTooManyAttempts. Each inspection is audited.
func (s *ReceiveService) Inspect(ctx context.Context, token string, session iam.Session) (share.Share, error) {
	if err := s.admit(ctx, ActionInspectShare, session); err != nil {
		return share.Share{}, fmt.Errorf("receive.Inspect: %w", err)
	}
	found, err := s.found(ctx, ActionInspectShare, token, session)
	if err != nil {
		return share.Share{}, fmt.Errorf("receive.Inspect: %w", err)
	}
	s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(recipient(found.ID, session), ActionInspectShare, iam.Resource{Share: found.ID},
		audit.Succeeded, map[string]string{"status": string(found.Status)}))
	return found, nil
}

// Ticket is a download held for its holder: posted once to Download, until
// ExpiresAt unless the download renews it.
type Ticket struct {
	Value     string
	ExpiresAt time.Time
}

// Claim gives the download of a share to whoever holds its link's token and
// its one-time password (in any case, dashes optional). It is judged in this
// order: the address's limit (domain.ErrTooManyAttempts); the token
// (domain.ErrEntityNotFound); the link, which must work
// (domain.ErrShareGone); the password - a wrong one is counted through the
// store, the fifth voids the link, and is domain.ErrAccessDenied; the
// sender, who must still be enabled and allowed to send the object, or the
// link is voided (domain.ErrShareGone); the file sent, whose version and
// key must still be there, or the link is voided (domain.ErrShareGone,
// open question 115); the share principal, which the
// authorizer must allow share:Receive; and the claim through Raft, which a
// download in progress refuses (domain.ErrShareClaimed). Every attempt is
// audited with its address; no secret is.
func (s *ReceiveService) Claim(ctx context.Context, token, otp string, session iam.Session) (Ticket, error) {
	if err := s.admit(ctx, ActionClaimShare, session); err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	found, err := s.found(ctx, ActionClaimShare, token, session)
	if err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	principal := recipient(found.ID, session)
	resource := iam.Resource{Share: found.ID}
	refused := func(reason string) {
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Failed, map[string]string{"reason": reason}))
	}
	now := s.cfg.Clock.Now()
	if !found.Live(now) {
		refused("the link is " + string(found.Status) + " or expired")
		return Ticket{}, fmt.Errorf("receive.Claim: %w: the link no longer works", domain.ErrShareGone)
	}
	if err := s.checkOTP(ctx, found, otp, principal, resource); err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	if err := s.senderMaySend(ctx, found); err != nil {
		if !errors.Is(err, errSenderMayNot) {
			return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
		}
		record := s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Failed,
			map[string]string{"reason": "the sender may no longer send the file: the link is voided"})
		if voided, verr := s.cfg.Shares.VoidShare(ctx, found.ID, share.VoidSenderNotAllowed, record); verr == nil {
			s.cfg.Objects.DiscardPackage(ctx, voided.Extent)
		} else {
			// The record went with the entry that was not made.
			refused("the sender may no longer send the file; the link could not be voided: " + errorKind(verr))
		}
		return Ticket{}, fmt.Errorf("receive.Claim: %w: the link no longer works", domain.ErrShareGone)
	}
	present, err := s.cfg.Objects.sourcePresent(ctx, found.Object.Bucket, found.Object.Key, found.Object.VersionID, found.SentAt)
	if err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	if !present {
		record := s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Failed,
			map[string]string{"reason": "the file sent was deleted: the link is voided"})
		if voided, verr := s.cfg.Shares.VoidShare(ctx, found.ID, share.VoidSourceDeleted, record); verr == nil {
			s.cfg.Objects.DiscardPackage(ctx, voided.Extent)
		} else {
			// The record went with the entry that was not made.
			refused("the file sent was deleted; the link could not be voided: " + errorKind(verr))
		}
		return Ticket{}, fmt.Errorf("receive.Claim: %w: the link no longer works", domain.ErrShareGone)
	}
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionReceiveShare, Resource: resource}); err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	secret, err := s.secret()
	if err != nil {
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	ticket := found.ID + "." + secret
	record := s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Succeeded, map[string]string{"step": "download claimed"})
	claimed, err := s.cfg.Shares.ClaimShare(ctx, found.ID, hashToken(ticket), record)
	if err != nil {
		refused("the download could not be claimed: " + errorKind(err))
		return Ticket{}, fmt.Errorf("receive.Claim: %w", err)
	}
	return Ticket{Value: ticket, ExpiresAt: claimed.Lease.Until}, nil
}

// secret draws the random part of a ticket.
func (s *ReceiveService) secret() (string, error) {
	s.entropyMu.Lock()
	defer s.entropyMu.Unlock()
	return share.NewToken(s.cfg.Entropy)
}

// checkOTP judges a one-time password; a wrong one is counted.
func (s *ReceiveService) checkOTP(ctx context.Context, found share.Share, otp string, principal iam.Principal, resource iam.Resource) error {
	right := false
	if normal, err := share.NormaliseOTP(otp); err == nil {
		ok, err := s.cfg.Hasher.Verify(found.OTPHash, normal)
		if err != nil {
			return err
		}
		right = ok
	}
	if right {
		return nil
	}
	record := s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Failed, map[string]string{"reason": "a wrong one-time password"})
	after, err := s.cfg.Shares.FailShareOTP(ctx, found.ID, record)
	if errors.Is(err, domain.ErrShareGone) {
		// The link ended between the look and the count - another wrong
		// password, an expiry, a download - and the entry wrote nothing:
		// the attempt is audited here.
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(principal, ActionClaimShare, resource, audit.Failed,
			map[string]string{"reason": "a wrong one-time password for a link that no longer works"}))
		return fmt.Errorf("%w: the link no longer works", domain.ErrShareGone)
	}
	if err != nil {
		return err
	}
	if after.Status == share.StatusVoided {
		s.cfg.Objects.DiscardPackage(ctx, after.Extent)
		return fmt.Errorf("%w: too many wrong passwords: the link no longer works", domain.ErrShareGone)
	}
	return fmt.Errorf("%w: the one-time password is not right", domain.ErrAccessDenied)
}

// errSenderMayNot says that the sender of a share may no longer send it.
var errSenderMayNot = errors.New("the sender may no longer send the file")

// senderMaySend judges the sender again (ADR-0040: an activity stops when
// its initiator loses their rights): enabled, and allowed what sending the
// object needs. A sender who was deleted may not.
func (s *ReceiveService) senderMaySend(ctx context.Context, found share.Share) error {
	identity, err := s.cfg.Users.ResolveUser(ctx, found.SenderUser)
	if errors.Is(err, domain.ErrEntityNotFound) {
		return errSenderMayNot
	}
	if err != nil {
		return err
	}
	if identity.User.Disabled || !identity.User.CreatedAt.Equal(found.SenderUserCreatedAt) {
		// Disabled, or another user made under the name since.
		return errSenderMayNot
	}
	sender := iam.Principal{User: found.SenderUser, UserCreatedAt: identity.User.CreatedAt, Policies: identity.Policies, PolicyNames: identity.PolicyNames}
	resource := iam.Resource{Bucket: found.Object.Bucket, Key: found.Object.Key}
	for _, action := range shareActions {
		allowed, err := s.cfg.Authz.Allowed(ctx, iam.Request{Principal: sender, Action: action, Resource: resource})
		if err != nil {
			return err
		}
		if !allowed {
			return errSenderMayNot
		}
	}
	return nil
}

// Download is a package being downloaded by the holder of its ticket. Read
// it to its end, then Complete it, then Close it; a download that is closed
// before it is complete leaves the link working once its claim lapses.
type Download struct {
	// Share is the share, as the download found it.
	Share share.Share
	// Name is the package's file name; Size its size.
	Name string
	Size int64

	svc        *ReceiveService
	body       io.ReadCloser
	ticketHash string
	session    iam.Session
	stop       context.CancelFunc
	renewed    chan struct{}

	mu       sync.Mutex
	read     int64
	eof      bool
	lost     error
	complete bool
}

// Download opens the package of the share a ticket holds. The ticket is
// "<share ID>.<secret>"; it must hold the download, which its renewal - an
// entry through Raft, made now - proves (domain.ErrShareClaimed when it
// does not, domain.ErrShareGone for a link that ended). The share principal
// must be allowed share:Receive. While it is read the download renews its
// claim every RenewEvery; a renewal that is refused stops it.
func (s *ReceiveService) Download(ctx context.Context, ticket string, session iam.Session) (*Download, error) {
	if err := s.admit(ctx, iam.ActionReceiveShare, session); err != nil {
		return nil, fmt.Errorf("receive.Download: %w", err)
	}
	id, secret, ok := strings.Cut(ticket, ".")
	if !ok || id == "" || len(id) > share.MaxIDBytes || share.ValidateToken(secret) != nil {
		s.cfg.Auditor.AuthenticationFailed(ctx, string(iam.ActionReceiveShare), "", session, "a ticket that holds no download")
		return nil, fmt.Errorf("receive.Download: %w: the ticket holds no download", domain.ErrShareClaimed)
	}
	principal := recipient(id, session)
	resource := iam.Resource{Share: id}
	ticketHash := hashToken(ticket)
	found, err := s.cfg.Shares.GetShare(ctx, id)
	if errors.Is(err, domain.ErrEntityNotFound) || err == nil && subtle.ConstantTimeCompare([]byte(found.Lease.TicketHash), []byte(ticketHash)) != 1 {
		s.cfg.Auditor.AuthenticationFailed(ctx, string(iam.ActionReceiveShare), "", session, "a ticket that holds no download")
		return nil, fmt.Errorf("receive.Download: %w: the ticket holds no download", domain.ErrShareClaimed)
	}
	if err != nil {
		return nil, fmt.Errorf("receive.Download: %w", err)
	}
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionReceiveShare, Resource: resource}); err != nil {
		return nil, fmt.Errorf("receive.Download: %w", err)
	}
	held, err := s.cfg.Shares.RenewShareClaim(ctx, id, ticketHash, true, s.cfg.Auditor.Record(principal, iam.ActionReceiveShare, resource,
		audit.Succeeded, map[string]string{"step": "download begun"}))
	if err != nil {
		return nil, fmt.Errorf("receive.Download: %w", err)
	}
	body, err := s.cfg.Objects.OpenPackage(ctx, principal, ports.SharePackage{Extent: held.Extent, Encryption: held.Encryption, ArchiveSize: held.ArchiveSize})
	if err != nil {
		return nil, fmt.Errorf("receive.Download: %w", err)
	}
	renewing, stop := context.WithCancel(context.WithoutCancel(ctx))
	d := &Download{
		Share: held, Name: share.ArchiveFileName(held.Object.Key), Size: held.ArchiveSize,
		svc: s, body: body, ticketHash: ticketHash, session: session, stop: stop, renewed: make(chan struct{}),
	}
	go d.renew(renewing)
	return d, nil
}

// errStalled is why a download that took no byte for a whole renewal
// period is stopped.
var errStalled = errors.New("the download took no byte for a whole renewal period")

// renew holds the claim while the download moves: at each tick it renews
// only when bytes were read since the tick before, or every byte was read
// and the download is not completed yet - the last writes and the flush
// may take a while. A download that stalls
// is stopped and its claim left to lapse; a renewal that is refused -
// revoked, voided, past the longest download, or the lease lost - stops it
// too.
func (d *Download) renew(ctx context.Context) {
	defer close(d.renewed)
	ticker := time.NewTicker(d.svc.cfg.RenewEvery)
	defer ticker.Stop()
	var last int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		d.mu.Lock()
		read, done, complete := d.read, d.eof, d.complete
		d.mu.Unlock()
		if complete {
			return
		}
		var err error
		if read == last && !done {
			err = errStalled
		} else {
			// Bytes moved, or every byte was read and the last writes
			// and the flush are under way: the claim is held until the
			// download is completed or closed.
			_, err = d.svc.cfg.Shares.RenewShareClaim(ctx, d.Share.ID, d.ticketHash, false, audit.Record{})
		}
		last = read
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			d.mu.Lock()
			d.lost = fmt.Errorf("%w: the download no longer holds the file: %w", domain.ErrShareClaimed, err)
			d.mu.Unlock()
			d.svc.cfg.Logger.WarnContext(ctx, "a download of a file sent by email lost its claim", slog.String("share", d.Share.ID),
				slog.String("error", errorKind(err)))
			return
		}
	}
}

// Read reads the package. Once the claim is lost it fails.
func (d *Download) Read(p []byte) (int, error) {
	d.mu.Lock()
	lost := d.lost
	d.mu.Unlock()
	if lost != nil {
		return 0, lost
	}
	n, err := d.body.Read(p)
	d.mu.Lock()
	d.read += int64(n)
	if errors.Is(err, io.EOF) {
		d.eof = true
	}
	d.mu.Unlock()
	return n, err
}

// Complete records the one successful download, from the session's
// address: the link ends, and the package is discarded. It is refused
// unless the package was read to its end, every byte of it, and the claim
// still holds (domain.ErrShareClaimed).
func (d *Download) Complete(ctx context.Context) error {
	d.mu.Lock()
	whole := d.eof && d.read == d.Size && d.lost == nil
	d.mu.Unlock()
	if !whole {
		return fmt.Errorf("receive.Complete: %w: the package was not read to its end", domain.ErrShareClaimed)
	}
	principal := recipient(d.Share.ID, d.session)
	record := d.svc.cfg.Auditor.Record(principal, iam.ActionReceiveShare, iam.Resource{Share: d.Share.ID}, audit.Succeeded,
		map[string]string{"step": "download completed", "bytes": fmt.Sprint(d.read)})
	from := d.session.SourceIP
	if !from.IsValid() {
		// No address was known: recorded as the unspecified one, not
		// left out.
		from = netip.IPv6Unspecified()
	}
	done, err := d.svc.cfg.Shares.CompleteShare(ctx, d.Share.ID, d.ticketHash, from, record)
	if err != nil {
		return fmt.Errorf("receive.Complete: %w", err)
	}
	d.mu.Lock()
	d.complete = true
	d.mu.Unlock()
	d.svc.cfg.Objects.DiscardPackage(ctx, done.Extent)
	return nil
}

// Close stops the renewals and releases the package. A download closed
// before Complete is not one: its claim lapses, and the link may be claimed
// again while it lives.
func (d *Download) Close() error {
	d.stop()
	<-d.renewed
	return d.body.Close()
}
