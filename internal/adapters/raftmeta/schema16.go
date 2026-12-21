package raftmeta

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 16 (PLAN Goal AT, ADR-0051): files sent by email.
//
//	emailsharesettings   "settings"                         -> sharingSettingsRecord (JSON)
//	emailsharecodes      "code\x00<id>"                     -> shareCodeRecord (JSON)
//	                     "user\x00<user>\x00<t>\x00<id>"    -> "" (t: when it was requested)
//	                     "time\x00<t>\x00<id>"              -> "" (t: when it was requested)
//	                     "cooldown\x00<user>"               -> t (when the user's last request was voided)
//	emailshares          "<id>"                             -> shareRecord (JSON)
//	emailsharetokens     "<token hash>"                     -> "<id>"
//	emailsharesbysender  "<user>\x00<t>\x00<id>"            -> "" (t: when it was made)
//	emailsharesbytime    "live\x00<t>\x00<id>"              -> "" (t: its deadline, share.Share.Deadline; while it has not ended)
//	                     "ended\x00<t>\x00<id>"             -> "" (t: when it ended)
//	emailsharedata       "<data ID, 16 bytes>"              -> "<id>" (while a share that has not ended names it)
//
// Every t is 8 bytes, the Unix time in nanoseconds, big-endian, so that the
// rows sort by time.
//
// What schema 16 changes: it adds the commands below, one entry field
// (email_share) that carries all of them, and nothing else. Each is judged
// by the transitions of package share at the time of its entry - the same
// on every member - and carries its audit record, appended only when the
// change is made. The limits of the flow (codes per window, the cooldown,
// shares a day) are counted here, from the rows, so that they hold across
// nodes. Every batch is bounded: an expiry ends at most
// ports.MaxSharesExpiredAtOnce shares, a purge removes at most
// ports.MaxSharesPurgedAtOnce shares, as many code rows and as many
// cooldowns.
//
// The first entry of schema 16 a state applies marks the state as schema 16:
// the release of schema 15 refuses to open it. No record of an older schema
// holds anything 16 reads differently, so nothing is rewritten.

// stateSchema16 is the state of ADR-0051: one that may hold shares, their
// codes and the settings of sharing.
const stateSchema16 = 16

// The commands of schema 16.
const (
	cmdPutSharingSettings = "share.settings.put"
	cmdIssueShareCode     = "share.code.issue"
	cmdFailShareCode      = "share.code.fail"
	cmdCreateShare        = "share.create"
	cmdPackShare          = "share.pack"
	cmdShareSent          = "share.sent"
	cmdShareFailed        = "share.failed"
	cmdFailShareOTP       = "share.otp.fail"
	cmdClaimShare         = "share.claim"
	cmdRenewShareClaim    = "share.claim.renew"
	cmdCompleteShare      = "share.complete"
	cmdRevokeShare        = "share.revoke"
	cmdVoidShare          = "share.void"
	cmdExpireShares       = "share.expire"
	cmdPurgeShares        = "share.purge"
)

// sharesByEmail is what needs level 16, in the words of a
// ports.BelowLevelError.
const sharesByEmail = "files are sent by email"

// maxShareKeyBytes bounds the token hash and the ticket hash an entry
// gives: a hex SHA-256 is 64 bytes.
const maxShareKeyBytes = 128

// purgedCodesAge is how long a code request is kept: a day, far past its
// life, so that the limits counted from the rows are whole.
const purgedCodesAge = 24 * time.Hour

func sharingSettingsBucket() []byte { return []byte("emailsharesettings") }
func shareCodesBucket() []byte      { return []byte("emailsharecodes") }
func sharesBucket() []byte          { return []byte("emailshares") }
func shareTokensBucket() []byte     { return []byte("emailsharetokens") }
func sharesBySenderBucket() []byte  { return []byte("emailsharesbysender") }
func sharesByTimeBucket() []byte    { return []byte("emailsharesbytime") }
func shareDataBucket() []byte       { return []byte("emailsharedata") }
func sharingSettingsKey() []byte    { return []byte("settings") }

// sharingSettingsRecord is the settings of sharing as they are stored and
// replicated; the durations in whole seconds.
type sharingSettingsRecord struct {
	Enabled            bool  `json:"enabled"`
	LinkTTLSeconds     int64 `json:"link_ttl_seconds"`
	MaxObjectBytes     int64 `json:"max_object_bytes"`
	MaxSharesPerDay    int   `json:"max_shares_per_day"`
	RetentionInSeconds int64 `json:"record_retention_seconds"`
}

func sharingSettingsToRecord(s share.Settings) sharingSettingsRecord {
	return sharingSettingsRecord{
		Enabled: s.Enabled, LinkTTLSeconds: int64(s.LinkTTL / time.Second), MaxObjectBytes: s.MaxObjectBytes,
		MaxSharesPerDay: s.MaxSharesPerDay, RetentionInSeconds: int64(s.RecordRetention / time.Second),
	}
}

// toDomain returns the settings a record holds. A duration out of range is
// left at the bound Validate refuses, never wrapped around.
func (r sharingSettingsRecord) toDomain() share.Settings {
	seconds := func(n int64) time.Duration {
		return time.Duration(min(max(n, 0), math.MaxInt64/int64(time.Second))) * time.Second
	}
	return share.Settings{
		Enabled: r.Enabled, LinkTTL: seconds(r.LinkTTLSeconds), MaxObjectBytes: r.MaxObjectBytes,
		MaxSharesPerDay: r.MaxSharesPerDay, RecordRetention: seconds(r.RetentionInSeconds),
	}
}

// shareCodeRecord is a code request as it is stored and replicated.
type shareCodeRecord struct {
	Version     int       `json:"version"`
	ID          string    `json:"id"`
	User        string    `json:"user"`
	Bucket      string    `json:"bucket"`
	Key         string    `json:"key"`
	VersionID   string    `json:"version_id"`
	CodeHash    string    `json:"code_hash"`
	RequestedAt time.Time `json:"requested_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	Failures    int       `json:"failures,omitempty"`
	State       string    `json:"state"`
}

func shareCodeToRecord(c share.CodeRequest) *shareCodeRecord {
	return &shareCodeRecord{
		Version: c.Version, ID: c.ID, User: c.User, Bucket: c.Object.Bucket, Key: c.Object.Key, VersionID: c.Object.VersionID,
		CodeHash: c.CodeHash, RequestedAt: c.RequestedAt.UTC(), ExpiresAt: c.ExpiresAt.UTC(), Failures: c.Failures, State: string(c.State),
	}
}

func (r shareCodeRecord) toDomain() share.CodeRequest {
	return share.CodeRequest{
		Version: r.Version, ID: r.ID, User: r.User, Object: share.ObjectRef{Bucket: r.Bucket, Key: r.Key, VersionID: r.VersionID},
		CodeHash: r.CodeHash, RequestedAt: r.RequestedAt, ExpiresAt: r.ExpiresAt, Failures: r.Failures, State: share.CodeState(r.State),
	}
}

// shareLeaseRecord is the download in progress of a share.
type shareLeaseRecord struct {
	TicketHash string    `json:"ticket_hash"`
	Until      time.Time `json:"until"`
	Opened     bool      `json:"opened,omitempty"`
}

// shareRecord is a share as it is stored and replicated: the table Albie
// asked for, and the state of the link.
type shareRecord struct {
	Version          int               `json:"version"`
	ID               string            `json:"id"`
	SenderUser       string            `json:"sender_user"`
	SenderEmail      string            `json:"sender_email,omitempty"`
	SenderCreatedAt  time.Time         `json:"sender_user_created_at,omitzero"`
	Bucket           string            `json:"bucket"`
	Key              string            `json:"key"`
	VersionID        string            `json:"version_id"`
	ArchiveName      string            `json:"archive_name"`
	Size             int64             `json:"size"`
	ArchiveSize      int64             `json:"archive_size"`
	DestinationEmail string            `json:"destination_email"`
	CodeRequestedAt  time.Time         `json:"code_requested_at,omitzero"`
	CreatedAt        time.Time         `json:"created_at,omitzero"`
	BuildBy          time.Time         `json:"build_by,omitzero"`
	SentAt           time.Time         `json:"sent_at,omitzero"`
	ExpiresAt        time.Time         `json:"expires_at,omitzero"`
	DownloadedAt     time.Time         `json:"downloaded_at,omitzero"`
	EndedAt          time.Time         `json:"ended_at,omitzero"`
	RecipientIP      string            `json:"recipient_ip,omitempty"`
	Status           string            `json:"status"`
	VoidReason       string            `json:"void_reason,omitempty"`
	OTPFailures      int               `json:"otp_failures,omitempty"`
	OTPHash          string            `json:"otp_hash"`
	TokenHash        string            `json:"token_hash"`
	Lease            *shareLeaseRecord `json:"lease,omitempty"`
	DataID           string            `json:"data_id,omitempty"`
	Layout           *layoutRecord     `json:"layout,omitempty"`
	Encryption       *encryptionRecord `json:"encryption,omitempty"`
}

// zeroEncryption reports whether e holds nothing.
func zeroEncryption(e object.Encryption) bool {
	return e.Scheme == "" && e.KMSKeyID == "" && len(e.WrappedKey) == 0 && len(e.NoncePrefix) == 0 && e.SegmentSize == 0 &&
		e.Mode == "" && len(e.Context) == 0 && len(e.KeyCheck) == 0 && e.KeyMode == ""
}

// zeroLayout reports whether l holds nothing.
func zeroLayout(l object.Layout) bool {
	return l.DataShards == 0 && l.ParityShards == 0 && l.StripeSize == 0 && l.StoredSize == 0 && len(l.Shards) == 0
}

func shareToRecord(s share.Share) *shareRecord {
	r := &shareRecord{
		Version: s.Version, ID: s.ID, SenderUser: s.SenderUser, SenderEmail: s.SenderEmail, SenderCreatedAt: s.SenderUserCreatedAt.UTC(),
		Bucket: s.Object.Bucket, Key: s.Object.Key, VersionID: s.Object.VersionID, ArchiveName: s.ArchiveName,
		Size: s.Size, ArchiveSize: s.ArchiveSize, DestinationEmail: s.DestinationEmail,
		CodeRequestedAt: s.CodeRequestedAt.UTC(), CreatedAt: s.CreatedAt.UTC(), BuildBy: s.BuildBy.UTC(), SentAt: s.SentAt.UTC(), ExpiresAt: s.ExpiresAt.UTC(),
		DownloadedAt: s.DownloadedAt.UTC(), EndedAt: s.EndedAt.UTC(), Status: string(s.Status), VoidReason: s.VoidReason,
		OTPFailures: s.OTPFailures, OTPHash: s.OTPHash, TokenHash: s.TokenHash,
	}
	if s.RecipientIP.IsValid() {
		r.RecipientIP = s.RecipientIP.String()
	}
	if s.Lease != (share.Claim{}) {
		r.Lease = &shareLeaseRecord{TicketHash: s.Lease.TicketHash, Until: s.Lease.Until.UTC(), Opened: s.Lease.Opened}
	}
	if !s.Extent.DataID.IsZero() {
		r.DataID = s.Extent.DataID.String()
	}
	if !zeroLayout(s.Extent.Layout) {
		layout := layoutToRecord(s.Extent.Layout)
		r.Layout = &layout
	}
	if !zeroEncryption(s.Encryption) {
		encryption := encryptionToRecord(s.Encryption)
		r.Encryption = &encryption
	}
	return r
}

// toDomain returns the share a record holds. A data ID or an address that
// does not parse was never stored by an entry: the state is damaged.
func (r shareRecord) toDomain() (share.Share, error) {
	s := share.Share{
		Version: r.Version, ID: r.ID, SenderUser: r.SenderUser, SenderEmail: r.SenderEmail, SenderUserCreatedAt: r.SenderCreatedAt,
		Object: share.ObjectRef{Bucket: r.Bucket, Key: r.Key, VersionID: r.VersionID}, ArchiveName: r.ArchiveName,
		Size: r.Size, ArchiveSize: r.ArchiveSize, DestinationEmail: r.DestinationEmail,
		CodeRequestedAt: r.CodeRequestedAt, CreatedAt: r.CreatedAt, BuildBy: r.BuildBy, SentAt: r.SentAt, ExpiresAt: r.ExpiresAt,
		DownloadedAt: r.DownloadedAt, EndedAt: r.EndedAt, Status: share.Status(r.Status), VoidReason: r.VoidReason,
		OTPFailures: r.OTPFailures, OTPHash: r.OTPHash, TokenHash: r.TokenHash,
	}
	if r.RecipientIP != "" {
		ip, err := netip.ParseAddr(r.RecipientIP)
		if err != nil {
			return share.Share{}, fmt.Errorf("%w: the address of share %s: %w", domain.ErrIntegrity, r.ID, err)
		}
		s.RecipientIP = ip
	}
	if r.Lease != nil {
		s.Lease = share.Claim{TicketHash: r.Lease.TicketHash, Until: r.Lease.Until, Opened: r.Lease.Opened}
	}
	if r.DataID != "" {
		id, err := object.ParseID(r.DataID)
		if err != nil {
			return share.Share{}, fmt.Errorf("%w: the package of share %s: %w", domain.ErrIntegrity, r.ID, err)
		}
		s.Extent.DataID = id
	}
	if r.Layout != nil {
		s.Extent.Layout = r.Layout.toDomain()
	}
	if r.Encryption != nil {
		s.Encryption = r.Encryption.toDomain()
	}
	return s, nil
}

// sharePackageRecord is the stored package a share.pack records.
type sharePackageRecord struct {
	DataID      string           `json:"data_id"`
	Layout      layoutRecord     `json:"layout"`
	Encryption  encryptionRecord `json:"encryption"`
	ArchiveSize int64            `json:"archive_size"`
}

// shareCmd is every command of schema 16; each sets what it needs
// (shareCmdFits).
type shareCmd struct {
	// Settings are those share.settings.put keeps.
	Settings *sharingSettingsRecord `json:"settings,omitempty"`
	// IfNone, of schema 17 (ADR-0053), keeps the settings of a
	// share.settings.put only while none are stored (schema17.go).
	IfNone bool `json:"if_none,omitempty"`
	// Code is the request share.code.issue keeps.
	Code *shareCodeRecord `json:"code,omitempty"`
	// Share is the share share.create keeps, consuming the code CodeID.
	Share  *shareRecord `json:"share,omitempty"`
	CodeID string       `json:"code_id,omitempty"`
	// ID names the code (share.code.fail) or the share every other
	// command changes.
	ID string `json:"id,omitempty"`
	// Package is what share.pack records.
	Package *sharePackageRecord `json:"package,omitempty"`
	// TicketHash holds a download (share.claim, .claim.renew, .complete);
	// IP is where share.complete says it was made from.
	TicketHash string `json:"ticket_hash,omitempty"`
	IP         string `json:"ip,omitempty"`
	// Open says that share.claim.renew opens the download.
	Open bool `json:"open,omitempty"`
	// Reason is why share.void ends a share.
	Reason string `json:"reason,omitempty"`
	// Limit bounds share.expire and share.purge.
	Limit int `json:"limit,omitempty"`
	// Audit is the record of the change, appended in the same transaction
	// when the change is made.
	Audit *auditRecord `json:"audit,omitempty"`
}

// isShareCommand reports whether a command is of schema 16.
func isShareCommand(kind string) bool {
	switch kind {
	case cmdPutSharingSettings, cmdIssueShareCode, cmdFailShareCode, cmdCreateShare, cmdPackShare, cmdShareSent, cmdShareFailed,
		cmdFailShareOTP, cmdClaimShare, cmdRenewShareClaim, cmdCompleteShare, cmdRevokeShare, cmdVoidShare, cmdExpireShares, cmdPurgeShares:
		return true
	}
	return false
}

// shareCmdFits reports whether a command of schema 16 carries what its
// type needs.
func shareCmdFits(kind string, c shareCmd) bool {
	switch kind {
	case cmdPutSharingSettings:
		return c.Settings != nil
	case cmdIssueShareCode:
		return c.Code != nil
	case cmdCreateShare:
		return c.Share != nil && c.CodeID != ""
	case cmdPackShare:
		return c.ID != "" && c.Package != nil
	case cmdClaimShare, cmdRenewShareClaim:
		return c.ID != "" && c.TicketHash != ""
	case cmdCompleteShare:
		return c.ID != "" && c.TicketHash != "" && c.IP != ""
	case cmdVoidShare:
		return c.ID != "" && c.Reason != ""
	case cmdExpireShares, cmdPurgeShares:
		return c.Limit > 0
	case cmdFailShareCode, cmdShareSent, cmdShareFailed, cmdFailShareOTP, cmdRevokeShare:
		return c.ID != ""
	}
	return false
}

// ofSchema16 reports whether an entry says what only schema 16 can: one of
// the commands of files sent by email.
func ofSchema16(e entry) bool {
	return isShareCommand(e.Type) || e.EmailShare != nil
}

// timeRow is t as 8 bytes that sort as the times do. Entry times are not
// before 1970 (stampState).
func timeRow(t time.Time) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(max(t.UnixNano(), 0)))
}

// row joins the parts of a key with \x00.
func row(parts ...[]byte) []byte {
	return bytes.Join(parts, []byte{0})
}

// The keys of the rows of codes.
func codeRow(id string) []byte { return row([]byte("code"), []byte(id)) }

func codeUserRow(user string, at time.Time, id string) []byte {
	return row([]byte("user"), []byte(user), timeRow(at), []byte(id))
}

func codeTimeRow(at time.Time, id string) []byte { return row([]byte("time"), timeRow(at), []byte(id)) }
func cooldownRow(user string) []byte             { return row([]byte("cooldown"), []byte(user)) }

// The keys of the indexes of shares.
func senderRow(user string, at time.Time, id string) []byte {
	return row([]byte(user), timeRow(at), []byte(id))
}

func liveRow(deadline time.Time, id string) []byte {
	return row([]byte("live"), timeRow(deadline), []byte(id))
}

func endedRow(ended time.Time, id string) []byte {
	return row([]byte("ended"), timeRow(ended), []byte(id))
}

// shareBuckets creates the buckets of schema 16 in a write transaction.
func shareBuckets(tx *bbolt.Tx) error {
	for _, name := range [][]byte{
		sharingSettingsBucket(), shareCodesBucket(), sharesBucket(), shareTokensBucket(), sharesBySenderBucket(),
		sharesByTimeBucket(), shareDataBucket(),
	} {
		if _, err := tx.CreateBucketIfNotExists(name); err != nil {
			return err
		}
	}
	return nil
}

// readSharingSettings returns the settings in the state, or
// share.Schema16Settings while none were kept: frozen, for a purge is
// judged by them where it is applied (PLAN AY.3).
func readSharingSettings(tx *bbolt.Tx) (share.Settings, error) {
	holder := tx.Bucket(sharingSettingsBucket())
	if holder == nil {
		return share.Schema16Settings(), nil
	}
	raw := holder.Get(sharingSettingsKey())
	if raw == nil {
		return share.Schema16Settings(), nil
	}
	var record sharingSettingsRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return share.Settings{}, fmt.Errorf("%w: stored settings of sharing: %w", domain.ErrIntegrity, err)
	}
	return record.toDomain(), nil
}

// readShareCode returns a code request, or nil when there is none.
func readShareCode(tx *bbolt.Tx, id string) (*share.CodeRequest, error) {
	holder := tx.Bucket(shareCodesBucket())
	if holder == nil {
		return nil, nil
	}
	raw := holder.Get(codeRow(id))
	if raw == nil {
		return nil, nil
	}
	var record shareCodeRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("%w: stored code request %s: %w", domain.ErrIntegrity, id, err)
	}
	code := record.toDomain()
	return &code, nil
}

// readShare returns a share, or nil when there is none.
func readShare(tx *bbolt.Tx, id string) (*share.Share, error) {
	holder := tx.Bucket(sharesBucket())
	if holder == nil {
		return nil, nil
	}
	raw := holder.Get([]byte(id))
	if raw == nil {
		return nil, nil
	}
	var record shareRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("%w: stored share %s: %w", domain.ErrIntegrity, id, err)
	}
	s, err := record.toDomain()
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// countRows counts the rows of holder under prefix whose time, the 8 bytes
// after it, is at or after since.
func countRows(holder *bbolt.Bucket, prefix []byte, since time.Time) int {
	if holder == nil {
		return 0
	}
	n := 0
	c := holder.Cursor()
	for k, _ := c.Seek(append(bytes.Clone(prefix), timeRow(since)...)); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		n++
	}
	return n
}

// codesSince counts the code requests of user at or after t.
func codesSince(tx *bbolt.Tx, user string, t time.Time) int {
	return countRows(tx.Bucket(shareCodesBucket()), row([]byte("user"), []byte(user), nil), t)
}

// sharesSince counts the shares user made at or after t.
func sharesSince(tx *bbolt.Tx, user string, t time.Time) int {
	return countRows(tx.Bucket(sharesBySenderBucket()), row([]byte(user), nil), t)
}

// putShareCode stores a code request.
func putShareCode(tx *bbolt.Tx, c share.CodeRequest) error {
	data, err := json.Marshal(shareCodeToRecord(c))
	if err != nil {
		return err
	}
	return tx.Bucket(shareCodesBucket()).Put(codeRow(c.ID), data)
}

// saveShare stores a share as a transition left it, and keeps its indexes:
// a share that has not ended is listed by its deadline, moved when the
// deadline moves (sent: from the build's to the link's); a share that ended
// leaves the live rows and the reference of its package, and is listed by
// when it ended; a share that names a package while it lives references it.
func saveShare(tx *bbolt.Tx, before *share.Share, after share.Share) error {
	data, err := json.Marshal(shareToRecord(after))
	if err != nil {
		return err
	}
	if err := tx.Bucket(sharesBucket()).Put([]byte(after.ID), data); err != nil {
		return err
	}
	byTime, refs := tx.Bucket(sharesByTimeBucket()), tx.Bucket(shareDataBucket())
	if before != nil && !before.Status.Final() {
		if err := byTime.Delete(liveRow(before.Deadline(), before.ID)); err != nil {
			return err
		}
	}
	if after.Status.Final() {
		if before == nil || !before.Status.Final() {
			if err := byTime.Put(endedRow(after.EndedAt, after.ID), nil); err != nil {
				return err
			}
		}
		if !after.Extent.DataID.IsZero() {
			return refs.Delete(after.Extent.DataID[:])
		}
		return nil
	}
	if err := byTime.Put(liveRow(after.Deadline(), after.ID), nil); err != nil {
		return err
	}
	if !after.Extent.DataID.IsZero() {
		return refs.Put(after.Extent.DataID[:], []byte(after.ID))
	}
	return nil
}

// shareAnswer is what an entry of schema 16 answers: the code or the share
// it left, the shares an expiry ended, how many records a purge removed.
type shareAnswer struct {
	Code   *shareCodeRecord `json:"code,omitempty"`
	Share  *shareRecord     `json:"share,omitempty"`
	Shares []shareRecord    `json:"shares,omitempty"`
	Purged int              `json:"purged,omitempty"`
	// Kept says that a share.settings.put with if_none kept its settings
	// (schema 17).
	Kept bool `json:"kept,omitempty"`
}

// applyShare is every command of schema 16, at the entry's time at.
func applyShare(tx *bbolt.Tx, kind string, cmd shareCmd, at time.Time) (applyResult, error) {
	if err := shareBuckets(tx); err != nil {
		return applyResult{}, err
	}
	switch kind {
	case cmdPutSharingSettings:
		settings := cmd.Settings.toDomain()
		if err := settings.Validate(); err != nil {
			return applyResult{err: err}, nil
		}
		data, err := json.Marshal(sharingSettingsToRecord(settings))
		if err != nil {
			return applyResult{}, err
		}
		return applyResult{}, tx.Bucket(sharingSettingsBucket()).Put(sharingSettingsKey(), data)
	case cmdIssueShareCode:
		return applyIssueShareCode(tx, cmd.Code.toDomain(), at)
	case cmdFailShareCode:
		return applyFailShareCode(tx, cmd.ID, at)
	case cmdCreateShare:
		return applyCreateShare(tx, *cmd.Share, cmd.CodeID, at)
	case cmdExpireShares:
		return applyExpireShares(tx, cmd.Limit, cmd.Audit, at)
	case cmdPurgeShares:
		return applyPurgeShares(tx, cmd.Limit, cmd.Audit, at)
	}
	step, err := shareStep(kind, cmd)
	if err != nil {
		return applyResult{err: err}, nil
	}
	return applyShareStep(tx, cmd.ID, at, step)
}

// shareStep returns the transition a command of one share makes.
func shareStep(kind string, cmd shareCmd) (func(share.Share, time.Time) (share.Share, error), error) {
	switch kind {
	case cmdPackShare:
		id, err := object.ParseID(cmd.Package.DataID)
		if err != nil {
			return nil, fmt.Errorf("%w: the data of a package: %w", domain.ErrInvalidArgument, err)
		}
		extent := object.Extent{DataID: id, Layout: cmd.Package.Layout.toDomain()}
		return func(s share.Share, _ time.Time) (share.Share, error) {
			return s.Packed(extent, cmd.Package.Encryption.toDomain(), cmd.Package.ArchiveSize)
		}, nil
	case cmdShareFailed:
		return share.Share.BuildFailed, nil
	case cmdFailShareOTP:
		return share.Share.FailOTP, nil
	case cmdRevokeShare:
		return share.Share.Revoke, nil
	case cmdVoidShare:
		return func(s share.Share, at time.Time) (share.Share, error) { return s.Void(at, cmd.Reason) }, nil
	case cmdClaimShare, cmdRenewShareClaim, cmdCompleteShare:
		if len(cmd.TicketHash) > maxShareKeyBytes {
			return nil, fmt.Errorf("%w: a ticket's hash of %d bytes", domain.ErrInvalidArgument, len(cmd.TicketHash))
		}
	}
	switch kind {
	case cmdClaimShare:
		return func(s share.Share, at time.Time) (share.Share, error) {
			return s.Claim(at, cmd.TicketHash, share.ClaimLease)
		}, nil
	case cmdRenewShareClaim:
		return func(s share.Share, at time.Time) (share.Share, error) {
			return s.Renew(at, cmd.TicketHash, share.RenewLease, cmd.Open)
		}, nil
	case cmdCompleteShare:
		ip, err := netip.ParseAddr(cmd.IP)
		if err != nil {
			return nil, fmt.Errorf("%w: the address of a download: %w", domain.ErrInvalidArgument, err)
		}
		return func(s share.Share, at time.Time) (share.Share, error) { return s.Complete(at, cmd.TicketHash, ip) }, nil
	}
	// share.sent: the link's life is the settings' at the entry's time,
	// read where it is applied.
	return nil, nil
}

// applyShareStep moves one share by step at the entry's time; share.sent,
// which has no step of its own, by the settings of the state.
func applyShareStep(tx *bbolt.Tx, id string, at time.Time, step func(share.Share, time.Time) (share.Share, error)) (applyResult, error) {
	before, err := readShare(tx, id)
	if err != nil {
		return applyResult{}, err
	}
	if before == nil {
		return refuse(domain.ErrEntityNotFound, "share %s", id)
	}
	if step == nil {
		settings, err := readSharingSettings(tx)
		if err != nil {
			return applyResult{}, err
		}
		step = func(s share.Share, at time.Time) (share.Share, error) { return s.Sent(at, settings.LinkTTL) }
	}
	after, err := step(*before, at)
	if err != nil {
		return applyResult{err: err}, nil
	}
	if err := saveShare(tx, before, after); err != nil {
		return applyResult{}, err
	}
	return applyResult{emailShare: &shareAnswer{Share: shareToRecord(after)}}, nil
}

// applyIssueShareCode is share.code.issue.
func applyIssueShareCode(tx *bbolt.Tx, code share.CodeRequest, at time.Time) (applyResult, error) {
	if err := code.ValidateNew(); err != nil {
		return applyResult{err: err}, nil
	}
	holder := tx.Bucket(shareCodesBucket())
	if holder.Get(codeRow(code.ID)) != nil {
		return refuse(domain.ErrEntityExists, "code request %s", code.ID)
	}
	if raw := holder.Get(cooldownRow(code.User)); len(raw) == 8 {
		voided := time.Unix(0, int64(min(binary.BigEndian.Uint64(raw), math.MaxInt64))).UTC()
		if share.CoolingDown(at, voided) {
			return refuse(domain.ErrTooManyAttempts, "%s may ask for a code after %s", code.User, voided.Add(share.CodeCooldown).Format(time.RFC3339))
		}
	}
	if codesSince(tx, code.User, at.Add(-share.CodeWindow).Add(time.Nanosecond)) >= share.CodesPerWindow {
		return refuse(domain.ErrTooManyAttempts, "%s asked for %d codes in %s", code.User, share.CodesPerWindow, share.CodeWindow)
	}
	code.RequestedAt, code.ExpiresAt = at, at.Add(share.CodeLife)
	if err := putShareCode(tx, code); err != nil {
		return applyResult{}, err
	}
	if err := holder.Put(codeUserRow(code.User, at, code.ID), nil); err != nil {
		return applyResult{}, err
	}
	if err := holder.Put(codeTimeRow(at, code.ID), nil); err != nil {
		return applyResult{}, err
	}
	return applyResult{emailShare: &shareAnswer{Code: shareCodeToRecord(code)}}, nil
}

// applyFailShareCode is share.code.fail: the request voided by it begins
// its user's cooldown.
func applyFailShareCode(tx *bbolt.Tx, id string, at time.Time) (applyResult, error) {
	code, err := readShareCode(tx, id)
	if err != nil {
		return applyResult{}, err
	}
	if code == nil {
		return refuse(domain.ErrEntityNotFound, "code request %s", id)
	}
	next, err := code.Fail(at)
	if err != nil {
		return applyResult{err: err}, nil
	}
	if next.State == share.CodeVoided {
		if err := tx.Bucket(shareCodesBucket()).Put(cooldownRow(next.User), timeRow(at)); err != nil {
			return applyResult{}, err
		}
	}
	if err := putShareCode(tx, next); err != nil {
		return applyResult{}, err
	}
	return applyResult{emailShare: &shareAnswer{Code: shareCodeToRecord(next)}}, nil
}

// applyCreateShare is share.create: the share is kept and its code consumed
// in one entry, or neither.
func applyCreateShare(tx *bbolt.Tx, record shareRecord, codeID string, at time.Time) (applyResult, error) {
	s, err := record.toDomain()
	if err != nil {
		return applyResult{err: fmt.Errorf("%w: %w", domain.ErrInvalidArgument, err)}, nil
	}
	if err := s.ValidateNew(); err != nil {
		return applyResult{err: err}, nil
	}
	if len(s.TokenHash) > maxShareKeyBytes {
		return refuse(domain.ErrInvalidArgument, "a token's hash of %d bytes", len(s.TokenHash))
	}
	code, err := readShareCode(tx, codeID)
	if err != nil {
		return applyResult{}, err
	}
	if code == nil || code.User != s.SenderUser {
		return refuse(domain.ErrCodeSpent, "code request %s", codeID)
	}
	consumed, err := code.Consume(at, s.Object)
	if err != nil {
		return applyResult{err: err}, nil
	}
	if tx.Bucket(sharesBucket()).Get([]byte(s.ID)) != nil {
		return refuse(domain.ErrEntityExists, "share %s", s.ID)
	}
	if tx.Bucket(shareTokensBucket()).Get([]byte(s.TokenHash)) != nil {
		return refuse(domain.ErrEntityExists, "the token of share %s", s.ID)
	}
	settings, err := readSharingSettings(tx)
	if err != nil {
		return applyResult{}, err
	}
	// The sender's own limit, when the user of the name is the sender
	// (schema 17, ADR-0053); below 17 no user has one.
	if settings, err = senderSettings(tx, settings, s); err != nil {
		return applyResult{}, err
	}
	if sharesSince(tx, s.SenderUser, at.Add(-24*time.Hour).Add(time.Nanosecond)) >= settings.MaxSharesPerDay {
		return refuse(domain.ErrTooManyAttempts, "%s sent %d files in 24 hours", s.SenderUser, settings.MaxSharesPerDay)
	}
	s = s.Made(at)
	if err := putShareCode(tx, consumed); err != nil {
		return applyResult{}, err
	}
	if err := saveShare(tx, nil, s); err != nil {
		return applyResult{}, err
	}
	if err := tx.Bucket(shareTokensBucket()).Put([]byte(s.TokenHash), []byte(s.ID)); err != nil {
		return applyResult{}, err
	}
	if err := tx.Bucket(sharesBySenderBucket()).Put(senderRow(s.SenderUser, at, s.ID), nil); err != nil {
		return applyResult{}, err
	}
	return applyResult{emailShare: &shareAnswer{Share: shareToRecord(s)}}, nil
}

// idOfRow returns the ID at the end of an index row: what follows the 8
// bytes of time and its separator after prefix.
func idOfRow(k, prefix []byte) (string, bool) {
	rest := k[len(prefix):]
	if len(rest) < 9 || rest[8] != 0 {
		return "", false
	}
	return string(rest[9:]), true
}

// auditBatch appends, in the entry's transaction, the record of one thing
// a batch did: the batch's record with its resource and details.
func auditBatch(tx *bbolt.Tx, record *auditRecord, resource string, details map[string]string) (ports.Event, bool, error) {
	if record == nil {
		return ports.Event{}, false, nil
	}
	one := *record
	one.Resource = resource
	one.Details = map[string]string{}
	for k, v := range record.Details {
		one.Details[k] = v
	}
	for k, v := range details {
		one.Details[k] = v
	}
	event, err := appendAudit(tx, one)
	return event, err == nil, err
}

// dueShares returns up to limit shares due at at, the earliest deadline
// first: it walks the live rows in the order of their deadlines and stops
// at the first past at, so it reads no more than the shares whose deadline
// has come (those a download still holds among them) and one row.
func dueShares(tx *bbolt.Tx, limit int, at time.Time) ([]share.Share, error) {
	holder := tx.Bucket(sharesByTimeBucket())
	if holder == nil {
		return nil, nil
	}
	prefix := row([]byte("live"), nil)
	past := timeRow(at)
	var due []share.Share
	c := holder.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(due) < limit; k, _ = c.Next() {
		if len(k) < len(prefix)+8 || bytes.Compare(k[len(prefix):len(prefix)+8], past) > 0 {
			break
		}
		id, ok := idOfRow(k, prefix)
		if !ok {
			return nil, fmt.Errorf("%w: a row of live shares %q", domain.ErrIntegrity, k)
		}
		s, err := readShare(tx, id)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, fmt.Errorf("%w: a live row of no share %s", domain.ErrIntegrity, id)
		}
		if s.Due(at) {
			due = append(due, *s)
		}
	}
	return due, nil
}

// applyExpireShares is share.expire: up to limit shares due at the entry's
// time end, the earliest deadline first, each audited in the entry.
func applyExpireShares(tx *bbolt.Tx, limit int, record *auditRecord, at time.Time) (applyResult, error) {
	if limit < 1 || limit > ports.MaxSharesExpiredAtOnce {
		return refuse(domain.ErrInvalidArgument, "an expiry ends 1 to %d shares", ports.MaxSharesExpiredAtOnce)
	}
	due, err := dueShares(tx, limit, at)
	if err != nil {
		return applyResult{}, err
	}
	result := applyResult{emailShare: &shareAnswer{Shares: []shareRecord{}}}
	for _, s := range due {
		ended, err := s.Expire(at)
		if err != nil {
			return applyResult{}, err
		}
		if err := saveShare(tx, &s, ended); err != nil {
			return applyResult{}, err
		}
		result.emailShare.Shares = append(result.emailShare.Shares, *shareToRecord(ended))
		event, appended, err := auditBatch(tx, record, "email-share/"+ended.ID, map[string]string{"status": string(ended.Status)})
		if err != nil {
			return applyResult{}, err
		}
		if appended {
			result.events = append(result.events, event)
		}
	}
	return result, nil
}

// applyPurgeShares is share.purge: up to limit records of shares that ended
// a retention before the entry's time are removed, oldest first, and as
// many code requests issued a day before it and cooldowns that are over.
func applyPurgeShares(tx *bbolt.Tx, limit int, record *auditRecord, at time.Time) (applyResult, error) {
	if limit < 1 || limit > ports.MaxSharesPurgedAtOnce {
		return refuse(domain.ErrInvalidArgument, "a purge removes 1 to %d records", ports.MaxSharesPurgedAtOnce)
	}
	settings, err := readSharingSettings(tx)
	if err != nil {
		return applyResult{}, err
	}
	byTime := tx.Bucket(sharesByTimeBucket())
	prefix := row([]byte("ended"), nil)
	var doomed [][]byte
	c := byTime.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(doomed) < limit; k, _ = c.Next() {
		doomed = append(doomed, bytes.Clone(k))
	}
	purged := 0
	for _, k := range doomed {
		id, ok := idOfRow(k, prefix)
		if !ok {
			return applyResult{}, fmt.Errorf("%w: a row of ended shares %q", domain.ErrIntegrity, k)
		}
		s, err := readShare(tx, id)
		if err != nil {
			return applyResult{}, err
		}
		if s == nil {
			return applyResult{}, fmt.Errorf("%w: an ended row of no share %s", domain.ErrIntegrity, id)
		}
		if !s.Purgeable(at, settings.RecordRetention) {
			break
		}
		for _, del := range []struct {
			bucket []byte
			key    []byte
		}{
			{sharesBucket(), []byte(s.ID)},
			{shareTokensBucket(), []byte(s.TokenHash)},
			{sharesBySenderBucket(), senderRow(s.SenderUser, s.CreatedAt, s.ID)},
			{sharesByTimeBucket(), k},
		} {
			if err := tx.Bucket(del.bucket).Delete(del.key); err != nil {
				return applyResult{}, err
			}
		}
		purged++
	}
	if err := purgeShareCodes(tx, limit, at); err != nil {
		return applyResult{}, err
	}
	result := applyResult{emailShare: &shareAnswer{Purged: purged}}
	if purged > 0 && record != nil {
		event, _, err := auditBatch(tx, record, record.Resource, map[string]string{"purged": strconv.Itoa(purged)})
		if err != nil {
			return applyResult{}, err
		}
		result.events = append(result.events, event)
	}
	return result, nil
}

// purgeShareCodes removes up to limit code requests issued purgedCodesAge
// before at, oldest first, and up to limit cooldowns that are over.
func purgeShareCodes(tx *bbolt.Tx, limit int, at time.Time) error {
	holder := tx.Bucket(shareCodesBucket())
	prefix := row([]byte("time"), nil)
	before := timeRow(at.Add(-purgedCodesAge))
	var doomed [][]byte
	c := holder.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(doomed) < limit; k, _ = c.Next() {
		if len(k) < len(prefix)+8 || bytes.Compare(k[len(prefix):len(prefix)+8], before) >= 0 {
			break
		}
		doomed = append(doomed, bytes.Clone(k))
	}
	for _, k := range doomed {
		id, ok := idOfRow(k, prefix)
		if !ok {
			return fmt.Errorf("%w: a row of codes %q", domain.ErrIntegrity, k)
		}
		code, err := readShareCode(tx, id)
		if err != nil {
			return err
		}
		if code != nil {
			if err := holder.Delete(codeRow(id)); err != nil {
				return err
			}
			if err := holder.Delete(codeUserRow(code.User, code.RequestedAt, id)); err != nil {
				return err
			}
		}
		if err := holder.Delete(k); err != nil {
			return err
		}
	}
	prefix = row([]byte("cooldown"), nil)
	var over [][]byte
	c = holder.Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(over) < limit; k, v = c.Next() {
		if len(v) != 8 || !share.CoolingDown(at, time.Unix(0, int64(min(binary.BigEndian.Uint64(v), math.MaxInt64)))) {
			over = append(over, bytes.Clone(k))
		}
	}
	for _, k := range over {
		if err := holder.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// belowLevel16 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 16.
func (s *Store) belowLevel16() error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema16 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level16, What: sharesByEmail}
	}
	return nil
}

var (
	_ ports.EmailShares          = (*Store)(nil)
	_ ports.SharingSettingsStore = (*Store)(nil)
)

// proposeShare commits one command of schema 16 with its audit record and
// returns what it answered.
func (s *Store) proposeShare(ctx context.Context, kind string, cmd shareCmd, record audit.Record) (*shareAnswer, error) {
	if err := s.belowLevel16(); err != nil {
		return nil, err
	}
	trail, err := auditOf(record)
	if err != nil {
		return nil, err
	}
	cmd.Audit = trail
	result, err := s.propose(ctx, entry{Type: kind, EmailShare: &cmd})
	if err != nil {
		return nil, err
	}
	if result.emailShare == nil {
		return &shareAnswer{}, nil
	}
	return result.emailShare, nil
}

// proposeShareStep commits a command that changes one share and returns the
// share it left.
func (s *Store) proposeShareStep(ctx context.Context, op, kind string, cmd shareCmd, record audit.Record) (share.Share, error) {
	answer, err := s.proposeShare(ctx, kind, cmd, record)
	if err != nil {
		return share.Share{}, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if answer.Share == nil {
		return share.Share{}, fmt.Errorf("raftmeta.%s: %w: the leader answered no share", op, domain.ErrOutcomeUnknown)
	}
	got, err := answer.Share.toDomain()
	if err != nil {
		return share.Share{}, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	return got, nil
}

// proposeCodeStep commits a command that changes one code request and
// returns the request it left.
func (s *Store) proposeCodeStep(ctx context.Context, op, kind string, cmd shareCmd, record audit.Record) (share.CodeRequest, error) {
	answer, err := s.proposeShare(ctx, kind, cmd, record)
	if err != nil {
		return share.CodeRequest{}, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if answer.Code == nil {
		return share.CodeRequest{}, fmt.Errorf("raftmeta.%s: %w: the leader answered no code request", op, domain.ErrOutcomeUnknown)
	}
	return answer.Code.toDomain(), nil
}

// viewShares runs fn in a consistent read of the state, at level 16.
func (s *Store) viewShares(ctx context.Context, op string, fn func(tx *bbolt.Tx) error) error {
	if err := s.belowLevel16(); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if err := s.view(ctx, fn); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	return nil
}

// GetSharingSettings implements ports.SharingSettingsStore.
func (s *Store) GetSharingSettings(ctx context.Context) (share.Settings, error) {
	var settings share.Settings
	err := s.viewShares(ctx, "GetSharingSettings", func(tx *bbolt.Tx) (err error) {
		settings, err = readSharingSettings(tx)
		return err
	})
	return settings, err
}

// PutSharingSettings implements ports.SharingSettingsStore.
func (s *Store) PutSharingSettings(ctx context.Context, settings share.Settings, record audit.Record) error {
	// The level first, as the fake answers: below it the settings are not
	// there to be judged.
	if err := s.belowLevel16(); err != nil {
		return fmt.Errorf("raftmeta.PutSharingSettings: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("raftmeta.PutSharingSettings: %w", err)
	}
	stored := sharingSettingsToRecord(settings)
	if _, err := s.proposeShare(ctx, cmdPutSharingSettings, shareCmd{Settings: &stored}, record); err != nil {
		return fmt.Errorf("raftmeta.PutSharingSettings: %w", err)
	}
	return nil
}

// IssueShareCode implements ports.EmailShares.
func (s *Store) IssueShareCode(ctx context.Context, code share.CodeRequest, record audit.Record) (share.CodeRequest, error) {
	if err := s.belowLevel16(); err != nil {
		return share.CodeRequest{}, fmt.Errorf("raftmeta.IssueShareCode: %w", err)
	}
	if err := code.ValidateNew(); err != nil {
		return share.CodeRequest{}, fmt.Errorf("raftmeta.IssueShareCode: %w", err)
	}
	return s.proposeCodeStep(ctx, "IssueShareCode", cmdIssueShareCode, shareCmd{Code: shareCodeToRecord(code)}, record)
}

// GetShareCode implements ports.EmailShares.
func (s *Store) GetShareCode(ctx context.Context, id string) (share.CodeRequest, error) {
	var code *share.CodeRequest
	err := s.viewShares(ctx, "GetShareCode", func(tx *bbolt.Tx) (err error) {
		code, err = readShareCode(tx, id)
		return err
	})
	if err != nil {
		return share.CodeRequest{}, err
	}
	if code == nil {
		return share.CodeRequest{}, fmt.Errorf("raftmeta.GetShareCode: %w: code request %s", domain.ErrEntityNotFound, id)
	}
	return *code, nil
}

// FailShareCode implements ports.EmailShares.
func (s *Store) FailShareCode(ctx context.Context, id string, record audit.Record) (share.CodeRequest, error) {
	return s.proposeCodeStep(ctx, "FailShareCode", cmdFailShareCode, shareCmd{ID: id}, record)
}

// CreateShare implements ports.EmailShares.
func (s *Store) CreateShare(ctx context.Context, made share.Share, codeID string, record audit.Record) (share.Share, error) {
	if err := s.belowLevel16(); err != nil {
		return share.Share{}, fmt.Errorf("raftmeta.CreateShare: %w", err)
	}
	if err := made.ValidateNew(); err != nil {
		return share.Share{}, fmt.Errorf("raftmeta.CreateShare: %w", err)
	}
	return s.proposeShareStep(ctx, "CreateShare", cmdCreateShare, shareCmd{Share: shareToRecord(made), CodeID: codeID}, record)
}

// PackShare implements ports.EmailShares.
func (s *Store) PackShare(ctx context.Context, id string, pkg ports.SharePackage, record audit.Record) (share.Share, error) {
	if err := s.belowLevel16(); err != nil {
		return share.Share{}, fmt.Errorf("raftmeta.PackShare: %w", err)
	}
	if pkg.Extent.DataID.IsZero() {
		return share.Share{}, fmt.Errorf("raftmeta.PackShare: %w: a package has stored data", domain.ErrInvalidArgument)
	}
	stored := &sharePackageRecord{
		DataID: pkg.Extent.DataID.String(), Layout: layoutToRecord(pkg.Extent.Layout),
		Encryption: encryptionToRecord(pkg.Encryption), ArchiveSize: pkg.ArchiveSize,
	}
	return s.proposeShareStep(ctx, "PackShare", cmdPackShare, shareCmd{ID: id, Package: stored}, record)
}

// MarkShareSent implements ports.EmailShares.
func (s *Store) MarkShareSent(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "MarkShareSent", cmdShareSent, shareCmd{ID: id}, record)
}

// MarkShareFailed implements ports.EmailShares.
func (s *Store) MarkShareFailed(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "MarkShareFailed", cmdShareFailed, shareCmd{ID: id}, record)
}

// ShareByTokenHash implements ports.EmailShares.
func (s *Store) ShareByTokenHash(ctx context.Context, tokenHash string) (share.Share, error) {
	var found *share.Share
	err := s.viewShares(ctx, "ShareByTokenHash", func(tx *bbolt.Tx) error {
		holder := tx.Bucket(shareTokensBucket())
		if holder == nil {
			return nil
		}
		id := holder.Get([]byte(tokenHash))
		if id == nil {
			return nil
		}
		var err error
		found, err = readShare(tx, string(id))
		if err == nil && found == nil {
			err = fmt.Errorf("%w: a token of no share", domain.ErrIntegrity)
		}
		return err
	})
	if err != nil {
		return share.Share{}, err
	}
	if found == nil {
		// The hash is not repeated: it is as good as the token.
		return share.Share{}, fmt.Errorf("raftmeta.ShareByTokenHash: %w: no share of the token given", domain.ErrEntityNotFound)
	}
	return *found, nil
}

// GetShare implements ports.EmailShares.
func (s *Store) GetShare(ctx context.Context, id string) (share.Share, error) {
	var found *share.Share
	err := s.viewShares(ctx, "GetShare", func(tx *bbolt.Tx) (err error) {
		found, err = readShare(tx, id)
		return err
	})
	if err != nil {
		return share.Share{}, err
	}
	if found == nil {
		return share.Share{}, fmt.Errorf("raftmeta.GetShare: %w: share %s", domain.ErrEntityNotFound, id)
	}
	return *found, nil
}

// newestFirst orders shares by when they were made, newest first, and by
// ID among those made at once: the order of ListShares and its cursor.
func newestFirst(a, b share.Share) int {
	if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(b.ID, a.ID)
}

// ListShares implements ports.EmailShares. A sender's shares are read
// through their index; every share otherwise. The cursor is the ID of the
// last share of the page before.
func (s *Store) ListShares(ctx context.Context, f ports.ShareFilter) ([]share.Share, string, error) {
	if f.Limit < 0 || f.Limit > ports.MaxSharesListed {
		return nil, "", fmt.Errorf("raftmeta.ListShares: %w: a page holds 1 to %d shares", domain.ErrInvalidArgument, ports.MaxSharesListed)
	}
	limit := cmp.Or(f.Limit, ports.MaxSharesListed)
	var chosen []share.Share
	err := s.viewShares(ctx, "ListShares", func(tx *bbolt.Tx) error {
		var after *share.Share
		if f.After != "" {
			found, err := readShare(tx, f.After)
			if err != nil {
				return err
			}
			if found == nil {
				return fmt.Errorf("%w: the cursor names no share", domain.ErrInvalidArgument)
			}
			after = found
		}
		keep := func(sh share.Share) {
			switch {
			case f.Sender != "" && sh.SenderUser != f.Sender,
				!f.SenderCreatedAt.IsZero() && !sh.SenderUserCreatedAt.Equal(f.SenderCreatedAt),
				f.Status != "" && sh.Status != f.Status,
				f.Bucket != "" && sh.Object.Bucket != f.Bucket,
				!f.From.IsZero() && sh.CreatedAt.Before(f.From),
				!f.To.IsZero() && !sh.CreatedAt.Before(f.To),
				after != nil && newestFirst(sh, *after) <= 0:
				return
			}
			chosen = append(chosen, sh)
		}
		if f.Sender != "" {
			holder := tx.Bucket(sharesBySenderBucket())
			if holder == nil {
				return nil
			}
			prefix := row([]byte(f.Sender), nil)
			c := holder.Cursor()
			for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
				id, ok := idOfRow(k, prefix)
				if !ok {
					return fmt.Errorf("%w: a row of a sender's shares %q", domain.ErrIntegrity, k)
				}
				found, err := readShare(tx, id)
				if err != nil {
					return err
				}
				if found != nil {
					keep(*found)
				}
			}
			return nil
		}
		holder := tx.Bucket(sharesBucket())
		if holder == nil {
			return nil
		}
		return holder.ForEach(func(k, v []byte) error {
			var record shareRecord
			if err := json.Unmarshal(v, &record); err != nil {
				return fmt.Errorf("%w: stored share %s: %w", domain.ErrIntegrity, k, err)
			}
			found, err := record.toDomain()
			if err != nil {
				return err
			}
			keep(found)
			return nil
		})
	})
	if err != nil {
		return nil, "", err
	}
	slices.SortFunc(chosen, newestFirst)
	next := ""
	if len(chosen) > limit {
		chosen = chosen[:limit]
		next = chosen[limit-1].ID
	}
	return chosen, next, nil
}

// FailShareOTP implements ports.EmailShares.
func (s *Store) FailShareOTP(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "FailShareOTP", cmdFailShareOTP, shareCmd{ID: id}, record)
}

// ClaimShare implements ports.EmailShares.
func (s *Store) ClaimShare(ctx context.Context, id, ticketHash string, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "ClaimShare", cmdClaimShare, shareCmd{ID: id, TicketHash: ticketHash}, record)
}

// RenewShareClaim implements ports.EmailShares.
func (s *Store) RenewShareClaim(ctx context.Context, id, ticketHash string, open bool, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "RenewShareClaim", cmdRenewShareClaim, shareCmd{ID: id, TicketHash: ticketHash, Open: open}, record)
}

// CompleteShare implements ports.EmailShares.
func (s *Store) CompleteShare(ctx context.Context, id, ticketHash string, ip netip.Addr, record audit.Record) (share.Share, error) {
	if !ip.IsValid() {
		return share.Share{}, fmt.Errorf("raftmeta.CompleteShare: %w: a download is made from an address", domain.ErrInvalidArgument)
	}
	return s.proposeShareStep(ctx, "CompleteShare", cmdCompleteShare, shareCmd{ID: id, TicketHash: ticketHash, IP: ip.String()}, record)
}

// RevokeShare implements ports.EmailShares.
func (s *Store) RevokeShare(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	return s.proposeShareStep(ctx, "RevokeShare", cmdRevokeShare, shareCmd{ID: id}, record)
}

// VoidShare implements ports.EmailShares.
func (s *Store) VoidShare(ctx context.Context, id, reason string, record audit.Record) (share.Share, error) {
	if reason == "" {
		return share.Share{}, fmt.Errorf("raftmeta.VoidShare: %w: a share is voided for a reason", domain.ErrInvalidArgument)
	}
	return s.proposeShareStep(ctx, "VoidShare", cmdVoidShare, shareCmd{ID: id, Reason: reason}, record)
}

// ExpireShares implements ports.EmailShares.
func (s *Store) ExpireShares(ctx context.Context, limit int, record audit.Record) ([]share.Share, error) {
	if err := s.belowLevel16(); err != nil {
		return nil, fmt.Errorf("raftmeta.ExpireShares: %w", err)
	}
	if limit < 1 || limit > ports.MaxSharesExpiredAtOnce {
		return nil, fmt.Errorf("raftmeta.ExpireShares: %w: an expiry ends 1 to %d shares", domain.ErrInvalidArgument, ports.MaxSharesExpiredAtOnce)
	}
	answer, err := s.proposeShare(ctx, cmdExpireShares, shareCmd{Limit: limit}, record)
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ExpireShares: %w", err)
	}
	ended := make([]share.Share, 0, len(answer.Shares))
	for _, r := range answer.Shares {
		got, err := r.toDomain()
		if err != nil {
			return nil, fmt.Errorf("raftmeta.ExpireShares: %w", err)
		}
		ended = append(ended, got)
	}
	return ended, nil
}

// PurgeShares implements ports.EmailShares.
func (s *Store) PurgeShares(ctx context.Context, limit int, record audit.Record) (int, error) {
	if err := s.belowLevel16(); err != nil {
		return 0, fmt.Errorf("raftmeta.PurgeShares: %w", err)
	}
	if limit < 1 || limit > ports.MaxSharesPurgedAtOnce {
		return 0, fmt.Errorf("raftmeta.PurgeShares: %w: a purge removes 1 to %d records", domain.ErrInvalidArgument, ports.MaxSharesPurgedAtOnce)
	}
	answer, err := s.proposeShare(ctx, cmdPurgeShares, shareCmd{Limit: limit}, record)
	if err != nil {
		return 0, fmt.Errorf("raftmeta.PurgeShares: %w", err)
	}
	return answer.Purged, nil
}

// SharesSentSince implements ports.EmailShares.
func (s *Store) SharesSentSince(ctx context.Context, user string, t time.Time) (int, error) {
	n := 0
	err := s.viewShares(ctx, "SharesSentSince", func(tx *bbolt.Tx) error {
		n = sharesSince(tx, user, t)
		return nil
	})
	return n, err
}

// CodesRequestedSince implements ports.EmailShares.
func (s *Store) CodesRequestedSince(ctx context.Context, user string, t time.Time) (int, error) {
	n := 0
	err := s.viewShares(ctx, "CodesRequestedSince", func(tx *bbolt.Tx) error {
		n = codesSince(tx, user, t)
		return nil
	})
	return n, err
}

// shareReferences reports whether a share that has not ended names the
// extent dataID.
func shareReferences(tx *bbolt.Tx, dataID object.ID) bool {
	holder := tx.Bucket(shareDataBucket())
	return holder != nil && holder.Get(dataID[:]) != nil
}

// SharesDue implements ports.EmailShares: whether a share is due at now -
// read from the live rows of the deadlines come - and whether a record,
// a code request or a cooldown would be purged.
func (s *Store) SharesDue(ctx context.Context, now time.Time) (bool, bool, error) {
	var expire, purge bool
	err := s.viewShares(ctx, "SharesDue", func(tx *bbolt.Tx) error {
		due, err := dueShares(tx, 1, now)
		if err != nil {
			return err
		}
		expire = len(due) > 0
		settings, err := readSharingSettings(tx)
		if err != nil {
			return err
		}
		if byTime := tx.Bucket(sharesByTimeBucket()); byTime != nil {
			prefix := row([]byte("ended"), nil)
			if k, _ := byTime.Cursor().Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(k) >= len(prefix)+8 {
				ended := time.Unix(0, int64(min(binary.BigEndian.Uint64(k[len(prefix):len(prefix)+8]), math.MaxInt64))).UTC()
				purge = !now.Before(ended.Add(settings.RecordRetention))
			}
		}
		if codes := tx.Bucket(shareCodesBucket()); codes != nil && !purge {
			prefix := row([]byte("time"), nil)
			if k, _ := codes.Cursor().Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(k) >= len(prefix)+8 {
				purge = bytes.Compare(k[len(prefix):len(prefix)+8], timeRow(now.Add(-purgedCodesAge))) < 0
			}
			prefix = row([]byte("cooldown"), nil)
			c := codes.Cursor()
			for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && !purge; k, v = c.Next() {
				purge = len(v) != 8 || !share.CoolingDown(now, time.Unix(0, int64(min(binary.BigEndian.Uint64(v), math.MaxInt64))))
			}
		}
		return nil
	})
	return expire, purge, err
}
