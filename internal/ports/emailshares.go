package ports

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
)

// Level16 is the first metadata level at which files can be sent by email
// (PLAN Goal AT, ADR-0051): the settings of sharing, the code requests and
// the shares are replicated state of entry schema 16. Below it every call
// of SharingSettingsStore and EmailShares is refused with a
// *BelowLevelError, which wraps domain.ErrUnavailable, and nothing is
// changed.
const Level16 = 16

// Level17 is the first metadata level at which a user may have sharing
// limits of their own (PLAN Goal AY, ADR-0053): iam.User.MaxShareBytes and
// MaxSharesPerDay are fields of the replicated user of entry schema 17.
// Below it IAMStore.PutUser and ReplaceUser refuse a user with either with
// a *BelowLevelError, and nothing is made or changed; and the share sweeper
// does not store the defaults of sharing (StoreSharingDefaults).
const Level17 = 17

// MaxSharesExpiredAtOnce bounds how many shares one ExpireShares ends, and
// MaxSharesPurgedAtOnce how many records one PurgeShares removes: each is
// one replicated entry.
const (
	MaxSharesExpiredAtOnce = 100
	MaxSharesPurgedAtOnce  = 1000
)

// MaxSharesListed is the most shares one page of ListShares holds.
const MaxSharesListed = 1000

// SharingSettingsStore is the replicated store of the deployment's settings
// of sharing by email (ADR-0051 item 10, the ADR-0046 pattern). A change is
// committed through Raft before the call returns and carries its audit
// record in the same entry; a record without an actor is not appended.
type SharingSettingsStore interface {
	// GetSharingSettings returns the settings, or share.Schema16Settings
	// while none were set.
	GetSharingSettings(ctx context.Context) (share.Settings, error)
	// PutSharingSettings replaces the settings. The error wraps
	// domain.ErrInvalidArgument for settings that cannot be kept
	// (share.Settings.Validate); nothing is changed then.
	PutSharingSettings(ctx context.Context, settings share.Settings, record audit.Record) error
	// SharingSettingsStored reports whether settings were stored - by an
	// administrator, or by StoreSharingDefaults - so that the sweeper
	// proposes nothing that would change nothing.
	SharingSettingsStored(ctx context.Context) (bool, error)
	// StoreSharingDefaults keeps settings only while none are stored,
	// decided in the one entry that keeps them, and reports whether it
	// did (PLAN AY.3): settings stored before - an administrator's - are
	// never replaced, and the record is appended only when the settings
	// were kept. Below Level17 it is refused with a *BelowLevelError, and
	// nothing is proposed. The error wraps domain.ErrInvalidArgument for
	// settings that cannot be kept.
	StoreSharingDefaults(ctx context.Context, settings share.Settings, record audit.Record) (bool, error)
}

// ShareFilter chooses the shares ListShares returns. Every field that is
// set must hold; the zero value is every share.
type ShareFilter struct {
	// Sender is the user who sent them; SenderCreatedAt, when not zero,
	// when that user was made: the shares of a user of the same name made
	// before or after are left out.
	Sender          string
	SenderCreatedAt time.Time
	// Status is where they stand.
	Status share.Status
	// Bucket is the bucket of the object they were made of.
	Bucket string
	// From and To bound when they were made: From <= CreatedAt < To.
	From, To time.Time
	// After is the cursor a page before returned: the page holds the
	// shares after it, newest first.
	After string
	// Limit is how many shares a page holds, 1 to MaxSharesListed; 0 is
	// MaxSharesListed.
	Limit int
}

// EmailShares is the replicated table of files sent by email and the
// security codes their senders were mailed (ADR-0051 items 2, 7, 9 and 11).
//
// Every change is one entry, committed through Raft before the call
// returns, with its audit record; a record without an actor is not
// appended, and a refused change appends none. Every time a change judges -
// when a code or a link expires, how long a claim holds, when a download
// completed - is the time of its entry, the same on every replica; the
// transitions are those of package share, applied in the log's order, so
// that of two claims of one share, or two uses of one code, exactly one
// succeeds on every node. Reads are strongly consistent and return copies.
//
// A share or a code that is not there is domain.ErrEntityNotFound. A
// transition that may not happen is the refusal package share gives it:
// domain.ErrShareGone, domain.ErrShareClaimed, domain.ErrCodeSpent.
type EmailShares interface {
	// IssueShareCode keeps a new code request (share.CodeRequest.ValidateNew)
	// whose RequestedAt and ExpiresAt the entry sets: its time and
	// share.CodeLife after it. It is refused with domain.ErrTooManyAttempts
	// when the user has share.CodesPerWindow requests made less than
	// share.CodeWindow before it, or a request of theirs was voided less
	// than share.CodeCooldown before it; with domain.ErrEntityExists for an
	// ID that is taken.
	IssueShareCode(ctx context.Context, code share.CodeRequest, record audit.Record) (share.CodeRequest, error)
	// GetShareCode returns a code request.
	GetShareCode(ctx context.Context, id string) (share.CodeRequest, error)
	// FailShareCode counts a wrong code (share.CodeRequest.Fail); the
	// share.MaxCodeFailures-th voids the request and begins the user's
	// cooldown.
	FailShareCode(ctx context.Context, id string, record audit.Record) (share.CodeRequest, error)
	// CreateShare keeps a new share (share.Share.ValidateNew) whose
	// CreatedAt the entry sets, and consumes the code request codeID in the
	// same entry (share.CodeRequest.Consume for the share's object version):
	// only the code's own user may use it, once. It is refused with
	// domain.ErrCodeSpent for a code that cannot be used, with
	// domain.ErrTooManyAttempts when the sender has made
	// share.Settings.MaxSharesPerDay shares less than 24 hours before it -
	// the sender's own (share.Settings.ForUser of their record) when the
	// stored user's CreatedAt is the share's SenderUserCreatedAt
	// (ADR-0053), the global one otherwise - and
	// with domain.ErrEntityExists for an ID or a token hash that is taken.
	CreateShare(ctx context.Context, s share.Share, codeID string, record audit.Record) (share.Share, error)
	// PackShare records the stored package of a share still preparing
	// (share.Share.Packed): from this entry on the share names the extent,
	// and the extent is referenced (ObjectIndex.IsDataReferenced) until the
	// share ends. It is the commit of the package: no email names the link
	// before it.
	PackShare(ctx context.Context, id string, pkg SharePackage, record audit.Record) (share.Share, error)
	// MarkShareSent records that the emails are sent (share.Share.Sent),
	// with the link's life of the settings at the entry's time.
	MarkShareSent(ctx context.Context, id string, record audit.Record) (share.Share, error)
	// MarkShareFailed records that the package or the emails failed
	// (share.Share.BuildFailed).
	MarkShareFailed(ctx context.Context, id string, record audit.Record) (share.Share, error)
	// ShareByTokenHash returns the share whose link's token hashes to
	// tokenHash.
	ShareByTokenHash(ctx context.Context, tokenHash string) (share.Share, error)
	// GetShare returns a share.
	GetShare(ctx context.Context, id string) (share.Share, error)
	// ListShares returns a page of the shares filter chooses, newest first,
	// and the cursor of the next page, empty after the last.
	ListShares(ctx context.Context, filter ShareFilter) ([]share.Share, string, error)
	// FailShareOTP counts a wrong one-time password (share.Share.FailOTP).
	FailShareOTP(ctx context.Context, id string, record audit.Record) (share.Share, error)
	// ClaimShare gives the download to the ticket whose hash is ticketHash
	// for share.ClaimLease (share.Share.Claim).
	ClaimShare(ctx context.Context, id, ticketHash string, record audit.Record) (share.Share, error)
	// RenewShareClaim holds the download for share.RenewLease more
	// (share.Share.Renew); open says that the renewal opens the download,
	// which one ticket does once.
	RenewShareClaim(ctx context.Context, id, ticketHash string, open bool, record audit.Record) (share.Share, error)
	// CompleteShare records the one successful download, from ip
	// (share.Share.Complete).
	CompleteShare(ctx context.Context, id, ticketHash string, ip netip.Addr, record audit.Record) (share.Share, error)
	// RevokeShare ends a share at its sender's or an administrator's word
	// (share.Share.Revoke).
	RevokeShare(ctx context.Context, id string, record audit.Record) (share.Share, error)
	// VoidShare ends a share whose sender may no longer send its object
	// (share.Share.Void).
	VoidShare(ctx context.Context, id, reason string, record audit.Record) (share.Share, error)
	// ExpireShares ends, in one entry, up to limit shares that are due at
	// the entry's time (share.Share.Expire), at most
	// MaxSharesExpiredAtOnce, the earliest deadline first, and returns them
	// as they ended: their packages may be discarded. The record, when it
	// has an actor, is appended in the entry once for each share ended,
	// naming it ("email-share/<id>") and the status it ended in; none when
	// none ended.
	ExpireShares(ctx context.Context, limit int, record audit.Record) ([]share.Share, error)
	// PurgeShares removes, in one entry, up to limit records of shares that
	// ended share.Settings.RecordRetention before the entry's time
	// (share.Share.Purgeable), at most MaxSharesPurgedAtOnce, together with
	// the code requests issued more than 24 hours before it, and returns
	// how many shares it removed. The record, when it has an actor, is
	// appended in the entry with the count, when it removed a share. The
	// audit trail keeps every step.
	PurgeShares(ctx context.Context, limit int, record audit.Record) (int, error)
	// SharesDue reports, from this node's state, whether an expiry would
	// end a share at now, and whether a purge would remove a record, so
	// that the sweeper proposes no entry that changes nothing.
	SharesDue(ctx context.Context, now time.Time) (expire, purge bool, err error)
	// SharesSentSince returns how many shares user made at or after t.
	SharesSentSince(ctx context.Context, user string, t time.Time) (int, error)
	// CodesRequestedSince returns how many code requests user was issued at
	// or after t.
	CodesRequestedSince(ctx context.Context, user string, t time.Time) (int, error)
}

// SharePackage is a share's package as the object write path stored it: an
// ownerless extent, the encryption of its stream and the package's size.
type SharePackage struct {
	Extent      object.Extent
	Encryption  object.Encryption
	ArchiveSize int64
}

// ArchiveEntry is the one file a package holds.
type ArchiveEntry struct {
	// Name is the file's name in the package: a portable name
	// (share.ArchiveEntryName), one segment.
	Name string
	// Modified is the file's time of last modification, as the package
	// records it.
	Modified time.Time
}

// SealedInfo is what was sealed: the file's size and the package's.
type SealedInfo struct {
	Size        int64
	ArchiveSize int64
}

// ArchiveSealer seals one file into a package under a password (ADR-0051
// item 3: a ZIP of Deflate at level 9 and WinZip AE-2 with AES-256). It
// reads body to its end and writes the package to w as a stream; the
// password is not kept. What was written to w on an error is not a
// package.
type ArchiveSealer interface {
	Seal(ctx context.Context, w io.Writer, entry ArchiveEntry, password string, body io.Reader) (SealedInfo, error)
}
