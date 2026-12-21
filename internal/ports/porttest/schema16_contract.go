package porttest

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Schema16 is everything the contract of files sent by email exercises
// (ADR-0051, entry schema 16): the table of shares and codes, the settings
// of sharing, the trail their changes are appended to, and the level.
type Schema16 interface {
	ports.EmailShares
	ports.SharingSettingsStore
	ports.AuditLog
	Leveled
}

// The object version, users and hashes of the contract.
var (
	sharedObject = share.ObjectRef{Bucket: "photos", Key: "2026/report.pdf", VersionID: "null"}
	otherVersion = share.ObjectRef{Bucket: "photos", Key: "2026/report.pdf", VersionID: "0123456789abcdef0123456789abcdef"}
	recipientIP  = netip.MustParseAddr("203.0.113.7")
)

// shareAudit is the record of a step of sending by email.
func shareAudit(action, id string) audit.Record {
	return audit.Record{Time: contractTime, Actor: "user/alice", Action: action, Resource: "email-share/" + id, Outcome: audit.Succeeded}
}

// newCode is a code request of user for the contract's object version.
func newCode(id, user string) share.CodeRequest {
	return share.CodeRequest{Version: share.RecordVersion, ID: id, User: user, Object: sharedObject, CodeHash: "$argon2id$code-" + id, State: share.CodePending}
}

// newShare is a share of user, made with a code of theirs.
func newShare(id, user string) share.Share {
	return share.Share{
		Version: share.RecordVersion, ID: id, SenderUser: user, SenderEmail: user + "@example.com", SenderUserCreatedAt: contractTime.Add(-time.Hour),
		Object:      sharedObject,
		ArchiveName: "report.pdf", Size: 1000, DestinationEmail: "bob@example.org",
		CodeRequestedAt: contractTime, Status: share.StatusPreparing, OTPHash: "$argon2id$otp-" + id, TokenHash: "token-" + id,
	}
}

// packageOf is the stored package of the share id: an extent whose data ID
// is made of the ID's bytes.
func packageOf(id string) ports.SharePackage {
	var dataID object.ID
	copy(dataID[:], "pkg-"+id)
	return ports.SharePackage{
		Extent:      object.Extent{DataID: dataID, Layout: object.Layout{DataShards: 2, ParityShards: 2, StripeSize: 4096, StoredSize: 1024, Shards: []object.ShardLocation{{DriveID: "d1", Size: 256}}}},
		Encryption:  object.Encryption{Scheme: object.StreamSchemeV1, KMSKeyID: "k", WrappedKey: []byte{1, 2, 3}, NoncePrefix: []byte{4}, SegmentSize: 65536},
		ArchiveSize: 900,
	}
}

// Schema16Contract is the behaviour every store of files sent by email
// must have. open returns a new, empty store every member of whose cluster
// knows entry schema 16, and the clock its entries take their time from,
// which the contract moves forward.
func Schema16Contract(t *testing.T, open func(t *testing.T) (Schema16, *Clock)) {
	t.Helper()
	ctx := context.Background()
	opened := func(t *testing.T) (Schema16, *Clock) {
		t.Helper()
		s, clock := open(t)
		if level := levelOf(t, s); level < ports.Level16 {
			t.Fatalf("the store is at metadata level %d: this contract is of level %d", level, ports.Level16)
		}
		return s, clock
	}
	// sent makes a share of alice and sends it.
	sent := func(t *testing.T, s Schema16, id string) share.Share {
		t.Helper()
		if _, err := s.IssueShareCode(ctx, newCode("code-"+id, "alice"), audit.Record{}); err != nil {
			t.Fatalf("IssueShareCode: %v", err)
		}
		if _, err := s.CreateShare(ctx, newShare(id, "alice"), "code-"+id, audit.Record{}); err != nil {
			t.Fatalf("CreateShare: %v", err)
		}
		if _, err := s.PackShare(ctx, id, packageOf(id), audit.Record{}); err != nil {
			t.Fatalf("PackShare: %v", err)
		}
		got, err := s.MarkShareSent(ctx, id, audit.Record{})
		if err != nil {
			t.Fatalf("MarkShareSent: %v", err)
		}
		return got
	}

	t.Run("the settings of sharing", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		if got, err := s.GetSharingSettings(ctx); err != nil || got != share.Schema16Settings() {
			t.Fatalf("the settings before any were kept = %+v, %v", got, err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		changed := share.DefaultSettings()
		changed.LinkTTL, changed.MaxSharesPerDay = 24*time.Hour, 2
		if err := s.PutSharingSettings(ctx, changed, shareAudit("admin:PutSharingSettings", "settings")); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetSharingSettings(ctx); err != nil || got != changed {
			t.Errorf("GetSharingSettings = %+v, %v", got, err)
		}
		bad := changed
		bad.LinkTTL = 25 * time.Hour
		if err := s.PutSharingSettings(ctx, bad, shareAudit("admin:PutSharingSettings", "settings")); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a link of 25 hours = %v", err)
		}
		if records, err := s.ListAudit(ctx, before, 10); err != nil || len(records) != 1 || records[0].Action != "admin:PutSharingSettings" {
			t.Errorf("the trail = %+v, %v: one record of the change, none of the refusal", records, err)
		}
	})

	t.Run("a code is issued at the entry's time and used once", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		issued, err := s.IssueShareCode(ctx, newCode("c1", "alice"), shareAudit("s3:ShareByEmail", "c1"))
		if err != nil {
			t.Fatal(err)
		}
		if !issued.RequestedAt.Equal(clock.Now()) || !issued.ExpiresAt.Equal(clock.Now().Add(share.CodeLife)) {
			t.Errorf("issued at %v, expires %v; the entry's time is %v", issued.RequestedAt, issued.ExpiresAt, clock.Now())
		}
		if got, err := s.GetShareCode(ctx, "c1"); err != nil || got != issued {
			t.Errorf("GetShareCode = %+v, %v", got, err)
		}
		if _, err := s.IssueShareCode(ctx, newCode("c1", "alice"), audit.Record{}); !errors.Is(err, domain.ErrEntityExists) {
			t.Errorf("an ID taken = %v", err)
		}
		bad := newCode("c2", "alice")
		bad.State = share.CodeConsumed
		if _, err := s.IssueShareCode(ctx, bad, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a code issued consumed = %v", err)
		}
		if _, err := s.GetShareCode(ctx, "nothing"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a code that is not there = %v", err)
		}
		// Bob may not use alice's code, nor may it be used for another version.
		bobs := newShare("s-bob", "bob")
		if _, err := s.CreateShare(ctx, bobs, "c1", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("another user's code = %v", err)
		}
		other := newShare("s-other", "alice")
		other.Object = otherVersion
		if _, err := s.CreateShare(ctx, other, "c1", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("a code for another version = %v", err)
		}
		clock.Advance(time.Minute)
		made, err := s.CreateShare(ctx, newShare("s1", "alice"), "c1", shareAudit("s3:ShareByEmail", "s1"))
		if err != nil {
			t.Fatal(err)
		}
		if !made.CreatedAt.Equal(clock.Now()) || made.Status != share.StatusPreparing {
			t.Errorf("made at %v as %s", made.CreatedAt, made.Status)
		}
		if got, _ := s.GetShareCode(ctx, "c1"); got.State != share.CodeConsumed {
			t.Errorf("the code after its use is %s", got.State)
		}
		if _, err := s.CreateShare(ctx, newShare("s2", "alice"), "c1", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("a code used twice = %v", err)
		}
		if _, err := s.GetShare(ctx, "s2"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the refused share was kept: %v", err)
		}
		// A code past its life.
		if _, err := s.IssueShareCode(ctx, newCode("c3", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(share.CodeLife)
		if _, err := s.CreateShare(ctx, newShare("s3", "alice"), "c3", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("an expired code = %v", err)
		}
		if _, err := s.FailShareCode(ctx, "c3", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("a wrong expired code = %v", err)
		}
	})

	t.Run("wrong codes void a request, and the user cools down", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		if _, err := s.IssueShareCode(ctx, newCode("c1", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= share.MaxCodeFailures; i++ {
			got, err := s.FailShareCode(ctx, "c1", audit.Record{})
			if err != nil || got.Failures != i || (got.State == share.CodeVoided) != (i == share.MaxCodeFailures) {
				t.Fatalf("wrong code %d: %+v, %v", i, got, err)
			}
		}
		if _, err := s.FailShareCode(ctx, "c1", audit.Record{}); !errors.Is(err, domain.ErrCodeSpent) {
			t.Errorf("a wrong code after the void = %v", err)
		}
		if _, err := s.IssueShareCode(ctx, newCode("c2", "alice"), audit.Record{}); !errors.Is(err, domain.ErrTooManyAttempts) {
			t.Errorf("a code during the cooldown = %v", err)
		}
		if _, err := s.IssueShareCode(ctx, newCode("c3", "bob"), audit.Record{}); err != nil {
			t.Errorf("another user's code during alice's cooldown = %v", err)
		}
		clock.Advance(share.CodeCooldown)
		if _, err := s.IssueShareCode(ctx, newCode("c4", "alice"), audit.Record{}); err != nil {
			t.Errorf("a code after the cooldown = %v", err)
		}
	})

	t.Run("at most three codes in fifteen minutes", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		start := clock.Now()
		for i := range share.CodesPerWindow {
			if _, err := s.IssueShareCode(ctx, newCode(fmt.Sprintf("c%d", i), "alice"), audit.Record{}); err != nil {
				t.Fatal(err)
			}
			clock.Advance(time.Minute)
		}
		if n, err := s.CodesRequestedSince(ctx, "alice", start); err != nil || n != share.CodesPerWindow {
			t.Errorf("CodesRequestedSince = %d, %v", n, err)
		}
		if _, err := s.IssueShareCode(ctx, newCode("c-more", "alice"), audit.Record{}); !errors.Is(err, domain.ErrTooManyAttempts) {
			t.Errorf("a fourth code = %v", err)
		}
		clock.Advance(share.CodeWindow - time.Duration(share.CodesPerWindow-1)*time.Minute)
		if _, err := s.IssueShareCode(ctx, newCode("c-later", "alice"), audit.Record{}); err != nil {
			t.Errorf("a code once the first left the window = %v", err)
		}
	})

	t.Run("a share is sent, claimed once and downloaded once", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		got := sent(t, s, "s1")
		if got.Status != share.StatusSent || !got.SentAt.Equal(clock.Now()) || !got.ExpiresAt.Equal(clock.Now().Add(share.DefaultLinkTTL)) {
			t.Fatalf("sent: %+v", got)
		}
		if found, err := s.ShareByTokenHash(ctx, "token-s1"); err != nil || found.ID != "s1" {
			t.Errorf("ShareByTokenHash = %+v, %v", found, err)
		}
		if _, err := s.ShareByTokenHash(ctx, "token-none"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a token of no share = %v", err)
		}
		if _, err := s.MarkShareSent(ctx, "s1", audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
			t.Errorf("sent twice = %v", err)
		}
		claimed, err := s.ClaimShare(ctx, "s1", "ticket-a", shareAudit("share:Receive", "s1"))
		if err != nil || !claimed.Lease.Until.Equal(clock.Now().Add(share.ClaimLease)) {
			t.Fatalf("ClaimShare = %+v, %v", claimed.Lease, err)
		}
		if _, err := s.ClaimShare(ctx, "s1", "ticket-b", audit.Record{}); !errors.Is(err, domain.ErrShareClaimed) {
			t.Errorf("a second claim = %v", err)
		}
		clock.Advance(time.Minute)
		renewed, err := s.RenewShareClaim(ctx, "s1", "ticket-a", false, audit.Record{})
		if err != nil || !renewed.Lease.Until.Equal(clock.Now().Add(share.RenewLease)) {
			t.Errorf("RenewShareClaim = %+v, %v", renewed.Lease, err)
		}
		if _, err := s.CompleteShare(ctx, "s1", "ticket-b", recipientIP, audit.Record{}); !errors.Is(err, domain.ErrShareClaimed) {
			t.Errorf("a download by another ticket = %v", err)
		}
		clock.Advance(time.Minute)
		done, err := s.CompleteShare(ctx, "s1", "ticket-a", recipientIP, shareAudit("share:Receive", "s1"))
		if err != nil || done.Status != share.StatusDownloaded || !done.DownloadedAt.Equal(clock.Now()) || done.RecipientIP != recipientIP {
			t.Fatalf("CompleteShare = %+v, %v", done, err)
		}
		if _, err := s.CompleteShare(ctx, "s1", "ticket-a", recipientIP, audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
			t.Errorf("a second download = %v", err)
		}
		if _, err := s.ClaimShare(ctx, "s1", "ticket-c", audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
			t.Errorf("a claim after the download = %v", err)
		}
		if got, err := s.GetShare(ctx, "s1"); err != nil || got.Status != share.StatusDownloaded {
			t.Errorf("GetShare = %+v, %v", got, err)
		}
		if _, err := s.ClaimShare(ctx, "nothing", "t", audit.Record{}); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a claim of no share = %v", err)
		}
	})

	t.Run("a package is recorded once, before the link is sent", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		if _, err := s.IssueShareCode(ctx, newCode("code-s1", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateShare(ctx, newShare("s1", "alice"), "code-s1", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MarkShareSent(ctx, "s1", audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a link sent before its package = %v", err)
		}
		pkg := packageOf("s1")
		got, err := s.PackShare(ctx, "s1", pkg, shareAudit("s3:ShareByEmail", "s1"))
		if err != nil || got.Status != share.StatusPreparing || got.Extent.DataID != pkg.Extent.DataID || got.ArchiveSize != pkg.ArchiveSize ||
			got.Encryption.KMSKeyID != pkg.Encryption.KMSKeyID || len(got.Extent.Layout.Shards) != 1 {
			t.Fatalf("PackShare = %+v, %v", got, err)
		}
		if _, err := s.PackShare(ctx, "s1", pkg, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("packed twice = %v", err)
		}
		if _, err := s.PackShare(ctx, "nothing", pkg, audit.Record{}); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a package of no share = %v", err)
		}
		if got, err := s.MarkShareSent(ctx, "s1", audit.Record{}); err != nil || got.Extent.DataID != pkg.Extent.DataID {
			t.Errorf("MarkShareSent = %+v, %v", got, err)
		}
	})

	t.Run("a lapsed claim lets the link be claimed again", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		sent(t, s, "s1")
		if _, err := s.ClaimShare(ctx, "s1", "ticket-a", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(share.ClaimLease)
		if _, err := s.RenewShareClaim(ctx, "s1", "ticket-a", false, audit.Record{}); !errors.Is(err, domain.ErrShareClaimed) {
			t.Errorf("a renewal of a lapsed claim = %v", err)
		}
		if _, err := s.ClaimShare(ctx, "s1", "ticket-b", audit.Record{}); err != nil {
			t.Errorf("a claim after the lapse = %v", err)
		}
	})

	t.Run("wrong passwords, a revocation, a void and a failed build end a share", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		sent(t, s, "s1")
		for i := 1; i <= share.MaxOTPFailures; i++ {
			got, err := s.FailShareOTP(ctx, "s1", audit.Record{})
			if err != nil || got.OTPFailures != i {
				t.Fatalf("wrong password %d: %+v, %v", i, got, err)
			}
		}
		if got, _ := s.GetShare(ctx, "s1"); got.Status != share.StatusVoided || got.VoidReason != share.VoidWrongPasswords {
			t.Errorf("after the wrong passwords: %s, %q", got.Status, got.VoidReason)
		}
		sent(t, s, "s2")
		if got, err := s.RevokeShare(ctx, "s2", shareAudit("admin:RevokeEmailShare", "s2")); err != nil || got.Status != share.StatusRevoked {
			t.Errorf("RevokeShare = %s, %v", got.Status, err)
		}
		if _, err := s.RevokeShare(ctx, "s2", audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
			t.Errorf("revoked twice = %v", err)
		}
		sent(t, s, "s3")
		if got, err := s.VoidShare(ctx, "s3", share.VoidSenderNotAllowed, audit.Record{}); err != nil || got.VoidReason != share.VoidSenderNotAllowed {
			t.Errorf("VoidShare = %+v, %v", got, err)
		}
		// A fourth code, once the first three left the window.
		clock.Advance(share.CodeWindow)
		if _, err := s.IssueShareCode(ctx, newCode("code-s4", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateShare(ctx, newShare("s4", "alice"), "code-s4", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.MarkShareFailed(ctx, "s4", audit.Record{}); err != nil || got.Status != share.StatusFailed {
			t.Errorf("MarkShareFailed = %s, %v", got.Status, err)
		}
	})

	t.Run("the sweeper expires what is due at the entry's time, and purges", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		sent(t, s, "s1")
		sent(t, s, "s2")
		if ended, err := s.ExpireShares(ctx, 10, audit.Record{}); err != nil || len(ended) != 0 {
			t.Fatalf("nothing is due yet: %d ended, %v", len(ended), err)
		}
		// A download begun a minute before the link's end holds it.
		clock.Advance(share.DefaultLinkTTL - time.Minute)
		if _, err := s.ClaimShare(ctx, "s2", "ticket", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Minute)
		ended, err := s.ExpireShares(ctx, 10, shareAudit("admin:RevokeEmailShare", "sweep"))
		if err != nil || len(ended) != 1 || ended[0].ID != "s1" || ended[0].Status != share.StatusExpired {
			t.Fatalf("the due share = %+v, %v; the claimed one waits for its download", ended, err)
		}
		for _, limit := range []int{0, ports.MaxSharesExpiredAtOnce + 1} {
			if _, err := s.ExpireShares(ctx, limit, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("a batch of %d = %v", limit, err)
			}
		}
		if _, err := s.PurgeShares(ctx, 0, audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a purge of 0 = %v", err)
		}
		clock.Advance(share.Schema16RecordRetention - time.Second)
		if n, err := s.PurgeShares(ctx, 10, audit.Record{}); err != nil || n != 0 {
			t.Errorf("a purge before the retention = %d, %v", n, err)
		}
		clock.Advance(time.Second)
		if n, err := s.PurgeShares(ctx, 10, audit.Record{}); err != nil || n != 1 {
			t.Errorf("a purge at the retention = %d, %v", n, err)
		}
		if _, err := s.GetShare(ctx, "s1"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the purged share = %v", err)
		}
		if _, err := s.ShareByTokenHash(ctx, "token-s1"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the purged share's token = %v", err)
		}
		if _, err := s.GetShareCode(ctx, "code-s1"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("a code issued long ago = %v", err)
		}
		if got, err := s.GetShare(ctx, "s2"); err != nil || got.Status != share.StatusSent {
			t.Errorf("the claimed share is purged or changed: %+v, %v", got, err)
		}
	})

	t.Run("the daily limit of a sender", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		start := clock.Now()
		settings := share.DefaultSettings()
		settings.MaxSharesPerDay = 2
		if err := s.PutSharingSettings(ctx, settings, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			id := fmt.Sprintf("s%d", i)
			if _, err := s.IssueShareCode(ctx, newCode("code-"+id, "alice"), audit.Record{}); err != nil {
				t.Fatal(err)
			}
			_, err := s.CreateShare(ctx, newShare(id, "alice"), "code-"+id, audit.Record{})
			if (i < 2) != (err == nil) || (err != nil && !errors.Is(err, domain.ErrTooManyAttempts)) {
				t.Errorf("share %d of the day = %v", i+1, err)
			}
			clock.Advance(share.CodeWindow)
		}
		if n, err := s.SharesSentSince(ctx, "alice", start); err != nil || n != 2 {
			t.Errorf("SharesSentSince = %d, %v", n, err)
		}
		if got, err := s.GetShareCode(ctx, "code-s2"); err != nil || got.State != share.CodePending {
			t.Errorf("the code of the refused share was used: %+v, %v", got, err)
		}
		clock.Advance(24 * time.Hour)
		if _, err := s.IssueShareCode(ctx, newCode("code-s3", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateShare(ctx, newShare("s3", "alice"), "code-s3", audit.Record{}); err != nil {
			t.Errorf("a share the next day = %v", err)
		}
	})

	t.Run("lists, newest first, filtered and paged", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		start := clock.Now()
		for i, user := range []string{"alice", "bob", "alice", "carol"} {
			id := fmt.Sprintf("s%d", i)
			if _, err := s.IssueShareCode(ctx, newCode("code-"+id, user), audit.Record{}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateShare(ctx, newShare(id, user), "code-"+id, audit.Record{}); err != nil {
				t.Fatal(err)
			}
			clock.Advance(time.Minute)
		}
		if _, err := s.PackShare(ctx, "s2", packageOf("s2"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MarkShareSent(ctx, "s2", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		ids := func(page []share.Share) string {
			out := ""
			for _, s := range page {
				out += s.ID + " "
			}
			return out
		}
		for name, c := range map[string]struct {
			filter ports.ShareFilter
			want   string
		}{
			"all":        {ports.ShareFilter{}, "s3 s2 s1 s0 "},
			"of alice":   {ports.ShareFilter{Sender: "alice"}, "s2 s0 "},
			"sent":       {ports.ShareFilter{Status: share.StatusSent}, "s2 "},
			"a bucket":   {ports.ShareFilter{Bucket: "photos"}, "s3 s2 s1 s0 "},
			"no bucket":  {ports.ShareFilter{Bucket: "other"}, ""},
			"from s1":    {ports.ShareFilter{From: start.Add(time.Minute)}, "s3 s2 s1 "},
			"before s2":  {ports.ShareFilter{To: start.Add(2 * time.Minute)}, "s1 s0 "},
			"after s2":   {ports.ShareFilter{After: "s2"}, "s1 s0 "},
			"one a page": {ports.ShareFilter{Limit: 1}, "s3 "},
		} {
			page, _, err := s.ListShares(ctx, c.filter)
			if err != nil || ids(page) != c.want {
				t.Errorf("%s: %q, %v; want %q", name, ids(page), err, c.want)
			}
		}
		var all string
		for after := ""; ; {
			page, next, err := s.ListShares(ctx, ports.ShareFilter{Limit: 3, After: after})
			if err != nil {
				t.Fatal(err)
			}
			all += ids(page)
			if next == "" {
				break
			}
			after = next
		}
		if all != "s3 s2 s1 s0 " {
			t.Errorf("paged: %q", all)
		}
		if _, _, err := s.ListShares(ctx, ports.ShareFilter{Limit: ports.MaxSharesListed + 1}); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a page too large = %v", err)
		}
	})

	t.Run("one ticket opens one download", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		sent(t, s, "s1")
		if _, err := s.ClaimShare(ctx, "s1", "ticket-a", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		got, err := s.RenewShareClaim(ctx, "s1", "ticket-a", true, audit.Record{})
		if err != nil || !got.Lease.Opened {
			t.Fatalf("the opening renewal = %+v, %v", got.Lease, err)
		}
		if _, err := s.RenewShareClaim(ctx, "s1", "ticket-a", true, audit.Record{}); !errors.Is(err, domain.ErrShareClaimed) {
			t.Errorf("a second opening = %v", err)
		}
		if _, err := s.RenewShareClaim(ctx, "s1", "ticket-a", false, audit.Record{}); err != nil {
			t.Errorf("a renewal of the open download = %v", err)
		}
	})

	t.Run("a new share comes without its time or package", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		if _, err := s.IssueShareCode(ctx, newCode("code-s1", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(*share.Share){
			"a time of making":   func(sh *share.Share) { sh.CreatedAt = contractTime },
			"a package":          func(sh *share.Share) { sh.Extent = packageOf("s1").Extent },
			"an encryption":      func(sh *share.Share) { sh.Encryption.WrappedKey = []byte{1} },
			"no sender's making": func(sh *share.Share) { sh.SenderUserCreatedAt = time.Time{} },
		} {
			made := newShare("s1", "alice")
			change(&made)
			if _, err := s.CreateShare(ctx, made, "code-s1", audit.Record{}); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s = %v", name, err)
			}
		}
	})

	t.Run("a list is held to the sender made at a time", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		sent(t, s, "s1")
		clock.Advance(share.CodeWindow)
		if _, err := s.IssueShareCode(ctx, newCode("code-s2", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		again := newShare("s2", "alice")
		again.SenderUserCreatedAt = contractTime.Add(time.Hour)
		if _, err := s.CreateShare(ctx, again, "code-s2", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		for when, want := range map[time.Time]string{contractTime.Add(-time.Hour): "s1", contractTime.Add(time.Hour): "s2"} {
			page, _, err := s.ListShares(ctx, ports.ShareFilter{Sender: "alice", SenderCreatedAt: when})
			if err != nil || len(page) != 1 || page[0].ID != want || !page[0].SenderUserCreatedAt.Equal(when) {
				t.Errorf("alice made at %v: %+v, %v; want %s", when, page, err, want)
			}
		}
	})

	t.Run("what is due is said, and each expiry audited in its entry", func(t *testing.T) {
		t.Parallel()
		s, clock := opened(t)
		sent(t, s, "s1")
		if expire, purge, err := s.SharesDue(ctx, clock.Now()); err != nil || expire || purge {
			t.Fatalf("SharesDue at once = %v, %v, %v", expire, purge, err)
		}
		clock.Advance(share.DefaultLinkTTL)
		if expire, _, err := s.SharesDue(ctx, clock.Now()); err != nil || !expire {
			t.Fatalf("SharesDue at the expiry = %v, %v", expire, err)
		}
		before, err := s.LatestAuditSequence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sweep := audit.Record{Time: contractTime, Actor: "system", Action: "share:Sweep", Resource: "email-shares", Outcome: audit.Succeeded}
		if ended, err := s.ExpireShares(ctx, 10, sweep); err != nil || len(ended) != 1 {
			t.Fatalf("ExpireShares = %+v, %v", ended, err)
		}
		if ended, err := s.ExpireShares(ctx, 10, sweep); err != nil || len(ended) != 0 {
			t.Fatalf("ExpireShares of nothing = %+v, %v", ended, err)
		}
		records, err := s.ListAudit(ctx, before, 10)
		if err != nil || len(records) != 1 || records[0].Resource != "email-share/s1" || records[0].Details["status"] != string(share.StatusExpired) {
			t.Errorf("the trail of the expiries = %+v, %v: one record, of s1", records, err)
		}
		clock.Advance(share.Schema16RecordRetention)
		if _, purge, err := s.SharesDue(ctx, clock.Now()); err != nil || !purge {
			t.Fatalf("SharesDue at the retention = %v, %v", purge, err)
		}
		if n, err := s.PurgeShares(ctx, 10, sweep); err != nil || n != 1 {
			t.Fatalf("PurgeShares = %d, %v", n, err)
		}
		if expire, purge, err := s.SharesDue(ctx, clock.Now()); err != nil || expire || purge {
			t.Errorf("SharesDue after the purge = %v, %v, %v", expire, purge, err)
		}
		records, err = s.ListAudit(ctx, before, 10)
		if err != nil || len(records) != 2 || records[1].Details["purged"] != "1" {
			t.Errorf("the trail of the purge = %+v, %v", records, err)
		}
	})

	t.Run("a share read is a copy", func(t *testing.T) {
		t.Parallel()
		s, _ := opened(t)
		if _, err := s.IssueShareCode(ctx, newCode("code-s1", "alice"), audit.Record{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateShare(ctx, newShare("s1", "alice"), "code-s1", audit.Record{}); err != nil {
			t.Fatal(err)
		}
		pkg := packageOf("s1")
		if _, err := s.PackShare(ctx, "s1", pkg, audit.Record{}); err != nil {
			t.Fatal(err)
		}
		pkg.Encryption.WrappedKey[0] = 9
		got, err := s.GetShare(ctx, "s1")
		if err != nil || got.Encryption.WrappedKey[0] != 1 {
			t.Fatalf("the kept share changed with the caller's: %v, %v", got.Encryption.WrappedKey, err)
		}
		got.Encryption.WrappedKey[0] = 8
		if again, _ := s.GetShare(ctx, "s1"); again.Encryption.WrappedKey[0] != 1 {
			t.Error("a share read shares its bytes with the table")
		}
	})
}

// BelowLevel16Contract is the behaviour of a store whose cluster does not
// know entry schema 16: every call of the ports of sharing by email is
// definitely domain.ErrUnavailable - a *ports.BelowLevelError that names
// level 16 - and changes nothing. open returns a new, empty store of a
// cluster at a level below 16.
func BelowLevel16Contract(t *testing.T, open func(t *testing.T) Schema16) {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	before := levelOf(t, s)
	if before >= ports.Level16 {
		t.Fatalf("the store is at metadata level %d: this contract is of a level below %d", before, ports.Level16)
	}
	refused := func(name string, err error) {
		t.Helper()
		var below *ports.BelowLevelError
		if !definitelyUnavailable(err) || !errors.As(err, &below) || below.Needs != ports.Level16 {
			t.Errorf("%s below level 16 = %v, want a definite *ports.BelowLevelError of level 16", name, err)
		}
	}
	record := shareAudit("s3:ShareByEmail", "x")
	_, err := s.GetSharingSettings(ctx)
	refused("GetSharingSettings", err)
	refused("PutSharingSettings", s.PutSharingSettings(ctx, share.DefaultSettings(), record))
	_, err = s.IssueShareCode(ctx, newCode("c1", "alice"), record)
	refused("IssueShareCode", err)
	_, err = s.GetShareCode(ctx, "c1")
	refused("GetShareCode", err)
	_, err = s.FailShareCode(ctx, "c1", record)
	refused("FailShareCode", err)
	_, err = s.CreateShare(ctx, newShare("s1", "alice"), "c1", record)
	refused("CreateShare", err)
	_, err = s.PackShare(ctx, "s1", packageOf("s1"), record)
	refused("PackShare", err)
	_, err = s.MarkShareSent(ctx, "s1", record)
	refused("MarkShareSent", err)
	_, err = s.MarkShareFailed(ctx, "s1", record)
	refused("MarkShareFailed", err)
	_, err = s.ShareByTokenHash(ctx, "token-s1")
	refused("ShareByTokenHash", err)
	_, err = s.GetShare(ctx, "s1")
	refused("GetShare", err)
	_, _, err = s.ListShares(ctx, ports.ShareFilter{})
	refused("ListShares", err)
	_, err = s.FailShareOTP(ctx, "s1", record)
	refused("FailShareOTP", err)
	_, err = s.ClaimShare(ctx, "s1", "t", record)
	refused("ClaimShare", err)
	_, err = s.RenewShareClaim(ctx, "s1", "t", false, record)
	refused("RenewShareClaim", err)
	_, err = s.CompleteShare(ctx, "s1", "t", recipientIP, record)
	refused("CompleteShare", err)
	_, err = s.RevokeShare(ctx, "s1", record)
	refused("RevokeShare", err)
	_, err = s.VoidShare(ctx, "s1", share.VoidSenderNotAllowed, record)
	refused("VoidShare", err)
	_, err = s.ExpireShares(ctx, 10, record)
	refused("ExpireShares", err)
	_, _, err = s.SharesDue(ctx, contractTime)
	refused("SharesDue", err)
	_, err = s.PurgeShares(ctx, 10, record)
	refused("PurgeShares", err)
	_, err = s.SharesSentSince(ctx, "alice", contractTime)
	refused("SharesSentSince", err)
	_, err = s.CodesRequestedSince(ctx, "alice", contractTime)
	refused("CodesRequestedSince", err)
	if records, err := s.ListAudit(ctx, 0, 10); err != nil || len(records) != 0 {
		t.Errorf("a refusal was audited: %d records, %v", len(records), err)
	}
	if level := levelOf(t, s); level != before {
		t.Errorf("after the refusals the store is at metadata level %d, was %d", level, before)
	}
}
