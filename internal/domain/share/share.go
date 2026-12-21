// Package share is a file sent by email (PLAN Goal AT, ADR-0051): the
// security code a sender is mailed to prove the request is theirs, the
// share - the object sealed in a package under a one-time password and
// reachable through a one-time link - and the settings that bound both.
//
// Each change of a share or a code is a pure transition here: given the
// value and the time of the entry that asks for it, it returns the new
// value or a typed refusal. The replicated store applies them in its log's
// order and the fakes of the tests apply the same functions, so every node
// decides a claim, a download and an expiry alike, and once. Nothing here
// is stored, sent or logged; the secrets it makes are returned to the
// caller and only their hashes are put in a share.
package share

import (
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// RecordVersion is the version of the record of a share and of a code
// request: 1 from the first release that has them (entry schema 16).
const RecordVersion = 1

// Bounds of the flow, fixed by ADR-0051.
const (
	// CodeLife is how long a security code can be used.
	CodeLife = 10 * time.Minute
	// MaxCodeFailures is how many wrong codes void a code request.
	MaxCodeFailures = 5
	// CodesPerWindow is how many codes a user may ask for in CodeWindow.
	CodesPerWindow = 3
	// CodeWindow is the window CodesPerWindow is counted over.
	CodeWindow = 15 * time.Minute
	// CodeCooldown is how long a user may ask for no code after a request
	// was voided by wrong codes.
	CodeCooldown = 15 * time.Minute
	// MaxOTPFailures is how many wrong one-time passwords void a share.
	MaxOTPFailures = 5
	// ClaimLease is how long a claim holds a download before its first
	// renewal; RenewLease is how long each renewal holds it.
	ClaimLease = 2 * time.Minute
	RenewLease = 3 * time.Minute
	// BuildTimeout is how long a share may stay preparing before the
	// sweeper takes its build for failed, besides the time its size takes
	// at BuildRate (BuildDeadline): a large file read, sealed and stored
	// while other builds wait for a slot is not cut short.
	BuildTimeout = time.Hour
	// BuildRate is the slowest a build is taken to read, seal and store,
	// in bytes a second.
	BuildRate = 1 << 20
	// MaxPastExpiry is the longest a download that holds its claim may go
	// on past the link's expiry: no renewal is taken after it, so a
	// download that stalls cannot hold a share for ever.
	MaxPastExpiry = 6 * time.Hour
)

// Status is where a share stands.
type Status string

// The statuses of a share. Preparing and sent are live; the others are
// final.
const (
	// StatusPreparing: the share is recorded and its package is being
	// built; no email is sent yet.
	StatusPreparing Status = "preparing"
	// StatusSent: the package is stored and the two emails are sent; the
	// link works until ExpiresAt.
	StatusSent Status = "sent"
	// StatusDownloaded: the one successful download is complete.
	StatusDownloaded Status = "downloaded"
	// StatusExpired: the link's time ran out without a download.
	StatusExpired Status = "expired"
	// StatusVoided: wrong one-time passwords, or a sender who may no
	// longer share the object, ended the share.
	StatusVoided Status = "voided"
	// StatusRevoked: the sender or an administrator ended the share.
	StatusRevoked Status = "revoked"
	// StatusFailed: the package could not be built or the emails could
	// not be sent.
	StatusFailed Status = "failed"
)

// Final reports whether nothing more happens to a share in this status.
func (s Status) Final() bool {
	switch s {
	case StatusPreparing, StatusSent:
		return false
	}
	return true
}

// Valid reports whether s is one of the statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusPreparing, StatusSent, StatusDownloaded, StatusExpired, StatusVoided, StatusRevoked, StatusFailed:
		return true
	}
	return false
}

// Reasons a share is voided.
const (
	// VoidWrongPasswords: MaxOTPFailures wrong one-time passwords.
	VoidWrongPasswords = "wrong-passwords"
	// VoidSenderNotAllowed: at a claim the sender was disabled or no
	// longer allowed to share the object.
	VoidSenderNotAllowed = "sender-not-allowed"
	// VoidSourceDeleted: at a claim the version sent, or its key, was no
	// longer there - deleted, under a delete marker, or its bucket gone
	// (Albie, 2026-12-21, open question 115).
	VoidSourceDeleted = "source-deleted"
)

// ObjectRef names the object version a code is issued for and a share is
// made of.
type ObjectRef struct {
	Bucket string
	Key    string
	// VersionID is the version as clients name it: "null" or 32
	// hexadecimal characters. It is never empty in a code request: the
	// version is pinned when the code is issued.
	VersionID string
}

// Claim is a download in progress: the hash of the ticket that holds it,
// and until when it holds it.
type Claim struct {
	TicketHash string
	Until      time.Time
	// Opened says that a download was opened with the ticket: one ticket
	// opens one download, and a second is refused while the first holds
	// the claim.
	Opened bool
}

// heldAt reports whether the claim holds the download at now.
func (c Claim) heldAt(now time.Time) bool {
	return c.TicketHash != "" && now.Before(c.Until)
}

// Share is one file sent by email: the record Albie asked for - who sent
// what to whom, when the code was asked for and when the download was
// completed, from which address - and the state of its link.
type Share struct {
	Version int
	ID      string
	// SenderUser is the user who sent the file; SenderEmail their address
	// when they did.
	SenderUser  string
	SenderEmail string
	// SenderUserCreatedAt is when the sender's user was made: it tells
	// them apart from a user made again under the same name, who owns
	// none of their shares.
	SenderUserCreatedAt time.Time
	// Object is the version sent; ArchiveName the name of the package's
	// one entry (ArchiveEntryName).
	Object      ObjectRef
	ArchiveName string
	// Size is the file's size; ArchiveSize the package's.
	Size        int64
	ArchiveSize int64
	// DestinationEmail is the recipient's address.
	DestinationEmail string
	CodeRequestedAt  time.Time
	CreatedAt        time.Time
	// BuildBy is when a share still preparing is taken for failed: set
	// once, when it is made (Made), and stored with it, so that what the
	// constants of a later release say never moves a share made before.
	BuildBy      time.Time
	SentAt       time.Time
	ExpiresAt    time.Time
	DownloadedAt time.Time
	// EndedAt is when the share reached a final status; the record is
	// purged a retention after it.
	EndedAt time.Time
	// RecipientIP is the address the completed download was made from.
	RecipientIP netip.Addr
	Status      Status
	VoidReason  string
	OTPFailures int
	// OTPHash is the Argon2id hash of the one-time password (the
	// package's password); TokenHash the SHA-256 of the link's token, in
	// hexadecimal. Neither secret is kept.
	OTPHash   string
	TokenHash string
	// Lease is the download in progress, if any.
	Lease Claim
	// Extent and Encryption are the stored package: an ownerless extent
	// written by the object write path, referenced while the share lives.
	Extent     object.Extent
	Encryption object.Encryption
}

// gone is the refusal of a share that is over.
func gone(s Share) error {
	return fmt.Errorf("%w: share %s is %s", domain.ErrShareGone, s.ID, s.Status)
}

// Live reports whether the link can be used at now: sent and not expired.
func (s Share) Live(now time.Time) bool {
	return s.Status == StatusSent && now.Before(s.ExpiresAt)
}

// Claimed reports whether a download holds the share at now.
func (s Share) Claimed(now time.Time) bool {
	return s.Status == StatusSent && s.Lease.heldAt(now)
}

// end moves the share to a final status at now.
func (s Share) end(now time.Time, status Status) Share {
	s.Status, s.EndedAt, s.Lease = status, now, Claim{}
	return s
}

// Packed records the package of a share still preparing once it is stored
// on a write quorum: its extent, its encryption and its size. The record
// is then what keeps the package (the collector asks whether a share names
// it), before any email names the link. A share is packed once.
func (s Share) Packed(extent object.Extent, encryption object.Encryption, archiveSize int64) (Share, error) {
	if s.Status != StatusPreparing {
		return Share{}, gone(s)
	}
	switch {
	case s.IsPacked():
		return Share{}, fmt.Errorf("%w: share %s is packed once", domain.ErrInvalidArgument, s.ID)
	case extent.DataID.IsZero() || archiveSize < 0:
		return Share{}, fmt.Errorf("%w: a package has stored data and a size", domain.ErrInvalidArgument)
	}
	s.Extent, s.Encryption, s.ArchiveSize = extent, encryption, archiveSize
	return s, nil
}

// IsPacked reports whether the share's package is stored.
func (s Share) IsPacked() bool {
	return !s.Extent.DataID.IsZero()
}

// Sent records that the emails are sent at now: the link works for ttl
// from now. Only a packed share is sent: no link is mailed before its
// package is committed.
func (s Share) Sent(now time.Time, ttl time.Duration) (Share, error) {
	if s.Status != StatusPreparing {
		return Share{}, gone(s)
	}
	if !s.IsPacked() {
		return Share{}, fmt.Errorf("%w: share %s has no package yet", domain.ErrInvalidArgument, s.ID)
	}
	if ttl < MinLinkTTL || ttl > MaxLinkTTL {
		return Share{}, fmt.Errorf("%w: a link lives %s to %s", domain.ErrInvalidArgument, MinLinkTTL, MaxLinkTTL)
	}
	s.Status, s.SentAt, s.ExpiresAt = StatusSent, now, now.Add(ttl)
	return s, nil
}

// BuildFailed records that the package could not be built or the emails
// could not be sent: of a share preparing, or of one marked sent - its
// expiry is what the emails state - whose emails then failed, which no
// download holds.
func (s Share) BuildFailed(now time.Time) (Share, error) {
	if s.Status != StatusPreparing && (s.Status != StatusSent || s.Lease.heldAt(now)) {
		return Share{}, gone(s)
	}
	return s.end(now, StatusFailed), nil
}

// BuildDeadline is when a share still preparing is taken for failed: the
// stored BuildBy, fixed when it was made.
func (s Share) BuildDeadline() time.Time {
	return s.BuildBy
}

// BuildDeadlineOf is the build's deadline of a share of size bytes made at
// now: BuildTimeout, and the time its size takes at BuildRate.
func BuildDeadlineOf(now time.Time, size int64) time.Time {
	return now.Add(BuildTimeout + time.Duration(max(size, 0)/BuildRate)*time.Second)
}

// Made records that a new share was made at now: its time of making and
// its build's deadline, both stored with it from then on.
func (s Share) Made(now time.Time) Share {
	s.CreatedAt, s.BuildBy = now, BuildDeadlineOf(now, s.Size)
	return s
}

// Deadline is when the sweeper looks at a share that has not ended: the
// build's deadline while it prepares, the link's expiry once it is sent;
// zero for a share that ended.
func (s Share) Deadline() time.Time {
	switch s.Status {
	case StatusPreparing:
		return s.BuildDeadline()
	case StatusSent:
		return s.ExpiresAt
	}
	return time.Time{}
}

// FailOTP counts a wrong one-time password given at now; the
// MaxOTPFailures-th voids the share. A share whose link cannot be used is
// refused: there is nothing left to guess.
func (s Share) FailOTP(now time.Time) (Share, error) {
	if !s.Live(now) {
		return Share{}, gone(s)
	}
	s.OTPFailures++
	if s.OTPFailures >= MaxOTPFailures {
		s = s.end(now, StatusVoided)
		s.VoidReason = VoidWrongPasswords
	}
	return s, nil
}

// Claim gives the download to the ticket whose hash is ticketHash, for
// lease from now. Only a live share that no other ticket holds can be
// claimed: of two claims in one log, the second is refused.
func (s Share) Claim(now time.Time, ticketHash string, lease time.Duration) (Share, error) {
	if ticketHash == "" || lease <= 0 {
		return Share{}, fmt.Errorf("%w: a claim has a ticket and a lease", domain.ErrInvalidArgument)
	}
	if !s.Live(now) {
		return Share{}, gone(s)
	}
	if s.Lease.heldAt(now) {
		return Share{}, fmt.Errorf("%w: share %s", domain.ErrShareClaimed, s.ID)
	}
	s.Lease = Claim{TicketHash: ticketHash, Until: now.Add(lease)}
	return s, nil
}

// holder checks that ticketHash holds the download at now. A download
// that holds its claim may go on after the link's expiry.
func (s Share) holder(now time.Time, ticketHash string) error {
	if s.Status != StatusSent {
		return gone(s)
	}
	if ticketHash == "" || s.Lease.TicketHash != ticketHash || !s.Lease.heldAt(now) {
		return fmt.Errorf("%w: the ticket does not hold share %s", domain.ErrShareClaimed, s.ID)
	}
	return nil
}

// Renew extends the claim of the ticket whose hash is ticketHash to lease
// from now, while it still holds the download, and never past
// MaxPastExpiry after the link's expiry. open says that the renewal opens
// the download: refused when one was opened with the ticket already.
func (s Share) Renew(now time.Time, ticketHash string, lease time.Duration, open bool) (Share, error) {
	if lease <= 0 {
		return Share{}, fmt.Errorf("%w: a renewal has a lease", domain.ErrInvalidArgument)
	}
	if err := s.holder(now, ticketHash); err != nil {
		return Share{}, err
	}
	if open && s.Lease.Opened {
		return Share{}, fmt.Errorf("%w: a download of share %s was opened with the ticket", domain.ErrShareClaimed, s.ID)
	}
	last := s.ExpiresAt.Add(MaxPastExpiry)
	if !now.Before(last) {
		return Share{}, fmt.Errorf("%w: share %s may be downloaded no longer", domain.ErrShareGone, s.ID)
	}
	s.Lease.Until = now.Add(lease)
	if s.Lease.Until.After(last) {
		s.Lease.Until = last
	}
	s.Lease.Opened = s.Lease.Opened || open
	return s, nil
}

// Complete records the one successful download, by the ticket that holds
// it, from ip, at now: the link ends.
func (s Share) Complete(now time.Time, ticketHash string, ip netip.Addr) (Share, error) {
	if err := s.holder(now, ticketHash); err != nil {
		return Share{}, err
	}
	s = s.end(now, StatusDownloaded)
	s.DownloadedAt, s.RecipientIP = now, ip
	return s, nil
}

// Revoke ends a share that is not over, at its sender's or an
// administrator's word.
func (s Share) Revoke(now time.Time) (Share, error) {
	if s.Status.Final() {
		return Share{}, gone(s)
	}
	return s.end(now, StatusRevoked), nil
}

// Void ends a share that is not over for reason, one of the Void*
// constants.
func (s Share) Void(now time.Time, reason string) (Share, error) {
	if s.Status.Final() {
		return Share{}, gone(s)
	}
	s = s.end(now, StatusVoided)
	s.VoidReason = reason
	return s, nil
}

// ErrNotDue is the refusal of an expiry asked for too early: the link
// still works, a download holds it, or its build may still finish. The
// sweeper that asked judged on an older state.
var ErrNotDue = errors.New("share: not due to expire")

// Due reports whether the sweeper should expire the share at now.
func (s Share) Due(now time.Time) bool {
	_, err := s.Expire(now)
	return err == nil
}

// Expire ends a share whose time is over at now: a sent share past
// ExpiresAt that no download holds, or a share still preparing
// BuildDeadline, whose build is taken for failed.
func (s Share) Expire(now time.Time) (Share, error) {
	switch s.Status {
	case StatusSent:
		if now.Before(s.ExpiresAt) || s.Lease.heldAt(now) {
			return Share{}, fmt.Errorf("%w: share %s", ErrNotDue, s.ID)
		}
		return s.end(now, StatusExpired), nil
	case StatusPreparing:
		if now.Before(s.BuildDeadline()) {
			return Share{}, fmt.Errorf("%w: share %s", ErrNotDue, s.ID)
		}
		return s.end(now, StatusFailed), nil
	}
	return Share{}, gone(s)
}

// Purgeable reports whether the record of an ended share may be removed
// at now, retention after it ended.
func (s Share) Purgeable(now time.Time, retention time.Duration) bool {
	return s.Status.Final() && !s.EndedAt.IsZero() && !now.Before(s.EndedAt.Add(retention))
}

// CodeState is where a code request stands.
type CodeState string

// The states of a code request.
const (
	CodePending  CodeState = "pending"
	CodeConsumed CodeState = "consumed"
	CodeVoided   CodeState = "voided"
)

// CodeRequest is a security code mailed to a sender, bound to the object
// version they asked to send.
type CodeRequest struct {
	Version int
	ID      string
	User    string
	Object  ObjectRef
	// CodeHash is the Argon2id hash of the code; the code is not kept.
	CodeHash    string
	RequestedAt time.Time
	ExpiresAt   time.Time
	Failures    int
	State       CodeState
}

// spent is the refusal of a code that cannot be used.
func spent(c CodeRequest) error {
	return fmt.Errorf("%w: code request %s", domain.ErrCodeSpent, c.ID)
}

// usable reports whether the code can be used at now.
func (c CodeRequest) usable(now time.Time) bool {
	return c.State == CodePending && now.Before(c.ExpiresAt)
}

// Fail counts a wrong code given at now; the MaxCodeFailures-th voids the
// request.
func (c CodeRequest) Fail(now time.Time) (CodeRequest, error) {
	if !c.usable(now) {
		return CodeRequest{}, spent(c)
	}
	c.Failures++
	if c.Failures >= MaxCodeFailures {
		c.State = CodeVoided
	}
	return c, nil
}

// Consume uses the code at now for the object version ref: once, before
// it expires, and for the version it was issued for only.
func (c CodeRequest) Consume(now time.Time, ref ObjectRef) (CodeRequest, error) {
	if !c.usable(now) || c.Object != ref {
		return CodeRequest{}, spent(c)
	}
	c.State = CodeConsumed
	return c, nil
}

// CoolingDown reports whether a user whose last voided request ended at
// voidedAt may ask for no code at now.
func CoolingDown(now, voidedAt time.Time) bool {
	return !voidedAt.IsZero() && now.Before(voidedAt.Add(CodeCooldown))
}
