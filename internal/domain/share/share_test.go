package share

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

var (
	t0  = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ip  = netip.MustParseAddr("203.0.113.7")
	ref = ObjectRef{Bucket: "photos", Key: "2026/report.pdf", VersionID: "null"}
)

func preparing() Share {
	return Share{
		Version: RecordVersion, ID: "s1", SenderUser: "alice", SenderEmail: "alice@example.com", Object: ref,
		ArchiveName: "report.pdf", DestinationEmail: "bob@example.org", CodeRequestedAt: t0.Add(-time.Minute),
		SenderUserCreatedAt: t0.Add(-time.Hour), CreatedAt: t0, BuildBy: t0.Add(BuildTimeout), Status: StatusPreparing, OTPHash: "$argon2id$...", TokenHash: "ab",
	}
}

// pack is the stored package of the tests' shares.
var pack = object.Extent{DataID: object.ID{1}}

// packed is a share whose package is stored, as Packed leaves it.
func packed() Share {
	s := preparing()
	s.Extent, s.Encryption, s.ArchiveSize = pack, object.Encryption{Scheme: "test"}, 900
	return s
}

func sent(t *testing.T) Share {
	t.Helper()
	s, err := packed().Sent(t0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// must returns a function that returns the share a transition made, and
// fails the test on its error.
func must(t *testing.T) func(Share, error) Share {
	return func(s Share, err error) Share {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}

// TestShareTransitions: every transition from every status, at times
// before and after the link's expiry and a claim's lease.
func TestShareTransitions(t *testing.T) {
	t.Parallel()
	ended := func(status Status) Share {
		s := sent(t)
		s.Status, s.EndedAt = status, t0.Add(time.Minute)
		return s
	}
	claimed := func(t *testing.T) Share {
		return must(t)(sent(t).Claim(t0.Add(time.Minute), "ticket-a", ClaimLease))
	}
	type result struct {
		status Status
		err    error
	}
	cases := []struct {
		name string
		do   func(t *testing.T) (Share, error)
		want result
	}{
		{"preparing is packed", func(*testing.T) (Share, error) { return preparing().Packed(pack, object.Encryption{}, 1) }, result{StatusPreparing, nil}},
		{"packed once", func(*testing.T) (Share, error) { return packed().Packed(pack, object.Encryption{}, 1) }, result{"", domain.ErrInvalidArgument}},
		{"a package without data", func(*testing.T) (Share, error) { return preparing().Packed(object.Extent{}, object.Encryption{}, 1) }, result{"", domain.ErrInvalidArgument}},
		{"a package of a negative size", func(*testing.T) (Share, error) { return preparing().Packed(pack, object.Encryption{}, -1) }, result{"", domain.ErrInvalidArgument}},
		{"a sent share is not packed", func(t *testing.T) (Share, error) { return sent(t).Packed(pack, object.Encryption{}, 1) }, result{"", domain.ErrShareGone}},
		{"packed is sent", func(*testing.T) (Share, error) { return packed().Sent(t0, time.Hour) }, result{StatusSent, nil}},
		{"no link without a package", func(*testing.T) (Share, error) { return preparing().Sent(t0, time.Hour) }, result{"", domain.ErrInvalidArgument}},
		{"sent is not sent twice", func(t *testing.T) (Share, error) { return sent(t).Sent(t0, time.Hour) }, result{"", domain.ErrShareGone}},
		{"a link of a minute", func(*testing.T) (Share, error) { return packed().Sent(t0, time.Minute) }, result{"", domain.ErrInvalidArgument}},
		{"a link of two days", func(*testing.T) (Share, error) { return packed().Sent(t0, 48*time.Hour) }, result{"", domain.ErrInvalidArgument}},
		{"a build fails", func(*testing.T) (Share, error) { return preparing().BuildFailed(t0) }, result{StatusFailed, nil}},
		{"a sent share's emails fail", func(t *testing.T) (Share, error) { return sent(t).BuildFailed(t0) }, result{StatusFailed, nil}},
		{"a claimed share's emails cannot fail", func(t *testing.T) (Share, error) {
			return claimed(t).BuildFailed(t0.Add(2 * time.Minute))
		}, result{"", domain.ErrShareGone}},
		{"a downloaded share's build cannot fail", func(*testing.T) (Share, error) { return ended(StatusDownloaded).BuildFailed(t0) }, result{"", domain.ErrShareGone}},
		{"a download opened", func(t *testing.T) (Share, error) {
			return claimed(t).Renew(t0.Add(2*time.Minute), "ticket-a", RenewLease, true)
		}, result{StatusSent, nil}},
		{"a second download of one ticket", func(t *testing.T) (Share, error) {
			s := must(t)(claimed(t).Renew(t0.Add(2*time.Minute), "ticket-a", RenewLease, true))
			return s.Renew(t0.Add(3*time.Minute), "ticket-a", RenewLease, true)
		}, result{"", domain.ErrShareClaimed}},
		{"a renewal past the longest download", func(t *testing.T) (Share, error) {
			s := must(t)(sent(t).Claim(t0.Add(59*time.Minute), "ticket-a", ClaimLease))
			for at := t0.Add(60 * time.Minute); at.Before(t0.Add(time.Hour + MaxPastExpiry)); at = at.Add(time.Minute) {
				s = must(t)(s.Renew(at, "ticket-a", RenewLease, false))
			}
			// The last renewal held it to the longest download, and no more.
			if !s.Lease.Until.Equal(t0.Add(time.Hour + MaxPastExpiry)) {
				t.Fatalf("the lease runs to %v", s.Lease.Until)
			}
			return s.Renew(t0.Add(time.Hour+MaxPastExpiry), "ticket-a", RenewLease, false)
		}, result{"", domain.ErrShareClaimed}},
		{"a wrong password is counted", func(t *testing.T) (Share, error) { return sent(t).FailOTP(t0) }, result{StatusSent, nil}},
		{"a wrong password after expiry", func(t *testing.T) (Share, error) { return sent(t).FailOTP(t0.Add(time.Hour)) }, result{"", domain.ErrShareGone}},
		{"a wrong password while preparing", func(*testing.T) (Share, error) { return preparing().FailOTP(t0) }, result{"", domain.ErrShareGone}},
		{"a claim", func(t *testing.T) (Share, error) { return sent(t).Claim(t0, "ticket-a", ClaimLease) }, result{StatusSent, nil}},
		{"a claim without a ticket", func(t *testing.T) (Share, error) { return sent(t).Claim(t0, "", ClaimLease) }, result{"", domain.ErrInvalidArgument}},
		{"a claim without a lease", func(t *testing.T) (Share, error) { return sent(t).Claim(t0, "x", 0) }, result{"", domain.ErrInvalidArgument}},
		{"a claim while preparing", func(*testing.T) (Share, error) { return preparing().Claim(t0, "x", ClaimLease) }, result{"", domain.ErrShareGone}},
		{"a claim at expiry", func(t *testing.T) (Share, error) { return sent(t).Claim(t0.Add(time.Hour), "x", ClaimLease) }, result{"", domain.ErrShareGone}},
		{"a second claim", func(t *testing.T) (Share, error) {
			return claimed(t).Claim(t0.Add(2*time.Minute), "ticket-b", ClaimLease)
		}, result{"", domain.ErrShareClaimed}},
		{"a claim once the first lapsed", func(t *testing.T) (Share, error) {
			return claimed(t).Claim(t0.Add(4*time.Minute), "ticket-b", ClaimLease)
		}, result{StatusSent, nil}},
		{"a renewal", func(t *testing.T) (Share, error) {
			return claimed(t).Renew(t0.Add(2*time.Minute), "ticket-a", RenewLease, false)
		}, result{StatusSent, nil}},
		{"a renewal after the link's expiry", func(t *testing.T) (Share, error) {
			s := must(t)(sent(t).Claim(t0.Add(59*time.Minute), "ticket-a", ClaimLease))
			return s.Renew(t0.Add(60*time.Minute), "ticket-a", RenewLease, false)
		}, result{StatusSent, nil}},
		{"a renewal by another ticket", func(t *testing.T) (Share, error) {
			return claimed(t).Renew(t0.Add(2*time.Minute), "ticket-b", RenewLease, false)
		}, result{"", domain.ErrShareClaimed}},
		{"a renewal of a lapsed claim", func(t *testing.T) (Share, error) {
			return claimed(t).Renew(t0.Add(3*time.Minute), "ticket-a", RenewLease, false)
		}, result{"", domain.ErrShareClaimed}},
		{"a renewal without a lease", func(t *testing.T) (Share, error) {
			return claimed(t).Renew(t0.Add(2*time.Minute), "ticket-a", 0, false)
		}, result{"", domain.ErrInvalidArgument}},
		{"a download completes", func(t *testing.T) (Share, error) {
			return claimed(t).Complete(t0.Add(2*time.Minute), "ticket-a", ip)
		}, result{StatusDownloaded, nil}},
		{"a download by another ticket", func(t *testing.T) (Share, error) {
			return claimed(t).Complete(t0.Add(2*time.Minute), "ticket-b", ip)
		}, result{"", domain.ErrShareClaimed}},
		{"a download without a claim", func(t *testing.T) (Share, error) { return sent(t).Complete(t0, "", ip) }, result{"", domain.ErrShareClaimed}},
		{"a download of a lapsed claim", func(t *testing.T) (Share, error) {
			return claimed(t).Complete(t0.Add(3*time.Minute), "ticket-a", ip)
		}, result{"", domain.ErrShareClaimed}},
		{"a second download", func(t *testing.T) (Share, error) {
			s := must(t)(claimed(t).Complete(t0.Add(2*time.Minute), "ticket-a", ip))
			return s.Complete(t0.Add(2*time.Minute), "ticket-a", ip)
		}, result{"", domain.ErrShareGone}},
		{"a revocation", func(t *testing.T) (Share, error) { return sent(t).Revoke(t0) }, result{StatusRevoked, nil}},
		{"a revocation while preparing", func(*testing.T) (Share, error) { return preparing().Revoke(t0) }, result{StatusRevoked, nil}},
		{"a revocation of a downloaded share", func(*testing.T) (Share, error) { return ended(StatusDownloaded).Revoke(t0) }, result{"", domain.ErrShareGone}},
		{"a void", func(t *testing.T) (Share, error) { return claimed(t).Void(t0, VoidSenderNotAllowed) }, result{StatusVoided, nil}},
		{"a void of a revoked share", func(*testing.T) (Share, error) { return ended(StatusRevoked).Void(t0, "x") }, result{"", domain.ErrShareGone}},
		{"an expiry", func(t *testing.T) (Share, error) { return sent(t).Expire(t0.Add(time.Hour)) }, result{StatusExpired, nil}},
		{"an expiry too early", func(t *testing.T) (Share, error) { return sent(t).Expire(t0.Add(59 * time.Minute)) }, result{"", ErrNotDue}},
		{"an expiry while a download holds it", func(t *testing.T) (Share, error) {
			s := must(t)(sent(t).Claim(t0.Add(59*time.Minute), "ticket-a", ClaimLease))
			return s.Expire(t0.Add(60 * time.Minute))
		}, result{"", ErrNotDue}},
		{"an expiry after the claim lapsed", func(t *testing.T) (Share, error) {
			s := must(t)(sent(t).Claim(t0.Add(59*time.Minute), "ticket-a", ClaimLease))
			return s.Expire(t0.Add(61 * time.Minute))
		}, result{StatusExpired, nil}},
		{"a build that never ends", func(*testing.T) (Share, error) { return preparing().Expire(t0.Add(BuildTimeout)) }, result{StatusFailed, nil}},
		{"a build still running", func(*testing.T) (Share, error) { return preparing().Expire(t0.Add(time.Minute)) }, result{"", ErrNotDue}},
		{"an expiry of an expired share", func(*testing.T) (Share, error) { return ended(StatusExpired).Expire(t0.Add(48 * time.Hour)) }, result{"", domain.ErrShareGone}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.do(t)
			if c.want.err != nil {
				if !errors.Is(err, c.want.err) {
					t.Fatalf("err = %v, want %v", err, c.want.err)
				}
				return
			}
			if err != nil || got.Status != c.want.status {
				t.Fatalf("got %s, %v; want %s", got.Status, err, c.want.status)
			}
			if got.Status.Final() && (got.EndedAt.IsZero() || got.Lease != (Claim{})) {
				t.Errorf("a final share keeps its claim %+v or has no end", got.Lease)
			}
		})
	}
}

// TestShareFacts: what each transition records.
func TestShareFacts(t *testing.T) {
	t.Parallel()
	s := sent(t)
	if !s.SentAt.Equal(t0) || !s.ExpiresAt.Equal(t0.Add(time.Hour)) || !s.Live(t0) || s.Live(t0.Add(time.Hour)) {
		t.Errorf("sent: %+v", s)
	}
	s = must(t)(s.Claim(t0, "t", ClaimLease))
	if !s.Claimed(t0) || s.Claimed(t0.Add(ClaimLease)) || !s.Lease.Until.Equal(t0.Add(ClaimLease)) {
		t.Errorf("claimed: %+v", s.Lease)
	}
	s = must(t)(s.Renew(t0.Add(time.Minute), "t", RenewLease, false))
	if !s.Lease.Until.Equal(t0.Add(time.Minute + RenewLease)) {
		t.Errorf("renewed until %v", s.Lease.Until)
	}
	done := must(t)(s.Complete(t0.Add(2*time.Minute), "t", ip))
	if !done.DownloadedAt.Equal(t0.Add(2*time.Minute)) || done.RecipientIP != ip || !done.EndedAt.Equal(done.DownloadedAt) {
		t.Errorf("completed: %+v", done)
	}
	if done.Purgeable(done.EndedAt.Add(DefaultRecordRetention-time.Second), DefaultRecordRetention) ||
		!done.Purgeable(done.EndedAt.Add(DefaultRecordRetention), DefaultRecordRetention) || sent(t).Purgeable(t0.Add(1e6*time.Hour), time.Hour) {
		t.Error("purge is not judged by the end and the retention")
	}
	if !sent(t).Due(t0.Add(time.Hour)) || sent(t).Due(t0) {
		t.Error("Due does not follow Expire")
	}

	// The fifth wrong password voids the share.
	s = sent(t)
	for i := 1; i <= MaxOTPFailures; i++ {
		s = must(t)(s.FailOTP(t0))
		if s.OTPFailures != i || (i < MaxOTPFailures) != (s.Status == StatusSent) {
			t.Fatalf("after %d wrong passwords: %d failures, %s", i, s.OTPFailures, s.Status)
		}
	}
	if s.VoidReason != VoidWrongPasswords {
		t.Errorf("void reason %q", s.VoidReason)
	}
	if v := must(t)(sent(t).Void(t0, VoidSenderNotAllowed)); v.VoidReason != VoidSenderNotAllowed {
		t.Errorf("void reason %q", v.VoidReason)
	}
	for _, status := range []Status{StatusPreparing, StatusSent, StatusDownloaded, StatusExpired, StatusVoided, StatusRevoked, StatusFailed} {
		if !status.Valid() || status.Final() == (status == StatusPreparing || status == StatusSent) {
			t.Errorf("status %s", status)
		}
	}
	if Status("lost").Valid() {
		t.Error("an unknown status is valid")
	}
}

// TestCodeRequest: a code is used once, before it expires, for its
// version only; the fifth wrong code voids it; a cooldown follows.
func TestCodeRequest(t *testing.T) {
	t.Parallel()
	pending := CodeRequest{Version: RecordVersion, ID: "c1", User: "alice", Object: ref, CodeHash: "h", RequestedAt: t0, ExpiresAt: t0.Add(CodeLife), State: CodePending}
	other := ref
	other.VersionID = "0123456789abcdef0123456789abcdef"
	consumed := pending
	consumed.State = CodeConsumed
	for _, c := range []struct {
		name  string
		do    func() (CodeRequest, error)
		state CodeState
		err   error
	}{
		{"consumed", func() (CodeRequest, error) { return pending.Consume(t0, ref) }, CodeConsumed, nil},
		{"consumed twice", func() (CodeRequest, error) { return consumed.Consume(t0, ref) }, "", domain.ErrCodeSpent},
		{"consumed after expiry", func() (CodeRequest, error) { return pending.Consume(t0.Add(CodeLife), ref) }, "", domain.ErrCodeSpent},
		{"consumed for another version", func() (CodeRequest, error) { return pending.Consume(t0, other) }, "", domain.ErrCodeSpent},
		{"a wrong code", func() (CodeRequest, error) { return pending.Fail(t0) }, CodePending, nil},
		{"a wrong code after expiry", func() (CodeRequest, error) { return pending.Fail(t0.Add(CodeLife)) }, "", domain.ErrCodeSpent},
		{"a wrong code once consumed", func() (CodeRequest, error) { return consumed.Fail(t0) }, "", domain.ErrCodeSpent},
	} {
		got, err := c.do()
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("%s: %v, want %v", c.name, err, c.err)
			}
			continue
		}
		if err != nil || got.State != c.state {
			t.Errorf("%s: %s, %v; want %s", c.name, got.State, err, c.state)
		}
	}
	r := pending
	for i := 1; i <= MaxCodeFailures; i++ {
		var err error
		if r, err = r.Fail(t0); err != nil {
			t.Fatal(err)
		}
	}
	if r.State != CodeVoided || r.Failures != MaxCodeFailures {
		t.Errorf("after %d wrong codes: %+v", MaxCodeFailures, r)
	}
	if _, err := r.Consume(t0, ref); !errors.Is(err, domain.ErrCodeSpent) {
		t.Errorf("a voided code is consumed: %v", err)
	}
	if !CoolingDown(t0, t0) || CoolingDown(t0.Add(CodeCooldown), t0) || CoolingDown(t0, time.Time{}) {
		t.Error("the cooldown is not 15 minutes from the void")
	}
}

// TestSettingsValidate: the defaults, of now and of schema 16, are valid;
// each bound is held.
func TestSettingsValidate(t *testing.T) {
	t.Parallel()
	d := DefaultSettings()
	if err := d.Validate(); err != nil || !d.Enabled || d.LinkTTL != time.Hour || d.MaxObjectBytes != 2<<30 ||
		d.MaxSharesPerDay != 20 || d.RecordRetention != 120*24*time.Hour {
		t.Fatalf("defaults %+v: %v", d, err)
	}
	old := Schema16Settings()
	if err := old.Validate(); err != nil || old.RecordRetention != 90*24*time.Hour {
		t.Fatalf("the defaults of schema 16 %+v: %v", old, err)
	}
	with := func(f func(*Settings)) Settings {
		s := DefaultSettings()
		f(&s)
		return s
	}
	for name, c := range map[string]struct {
		s  Settings
		ok bool
	}{
		"5 minutes":           {with(func(s *Settings) { s.LinkTTL = 5 * time.Minute }), true},
		"24 hours":            {with(func(s *Settings) { s.LinkTTL = 24 * time.Hour }), true},
		"4 minutes":           {with(func(s *Settings) { s.LinkTTL = 4 * time.Minute }), false},
		"24 hours and 1 min":  {with(func(s *Settings) { s.LinkTTL = 24*time.Hour + time.Minute }), false},
		"part of a minute":    {with(func(s *Settings) { s.LinkTTL = 10*time.Minute + time.Second }), false},
		"off":                 {with(func(s *Settings) { s.Enabled = false }), true},
		"1 byte":              {with(func(s *Settings) { s.MaxObjectBytes = 1 }), true},
		"64 GiB":              {with(func(s *Settings) { s.MaxObjectBytes = 64 << 30 }), true},
		"0 bytes":             {with(func(s *Settings) { s.MaxObjectBytes = 0 }), false},
		"64 GiB and a byte":   {with(func(s *Settings) { s.MaxObjectBytes = 64<<30 + 1 }), false},
		"1 a day":             {with(func(s *Settings) { s.MaxSharesPerDay = 1 }), true},
		"1000 a day":          {with(func(s *Settings) { s.MaxSharesPerDay = 1000 }), true},
		"0 a day":             {with(func(s *Settings) { s.MaxSharesPerDay = 0 }), false},
		"1001 a day":          {with(func(s *Settings) { s.MaxSharesPerDay = 1001 }), false},
		"1 day":               {with(func(s *Settings) { s.RecordRetention = 24 * time.Hour }), true},
		"3650 days":           {with(func(s *Settings) { s.RecordRetention = 3650 * 24 * time.Hour }), true},
		"no retention":        {with(func(s *Settings) { s.RecordRetention = 0 }), false},
		"3651 days":           {with(func(s *Settings) { s.RecordRetention = 3651 * 24 * time.Hour }), false},
		"part of a day":       {with(func(s *Settings) { s.RecordRetention = 36 * time.Hour }), false},
		"a negative lifetime": {with(func(s *Settings) { s.LinkTTL = -time.Hour }), false},
	} {
		err := c.s.Validate()
		if c.ok != (err == nil) || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("%s: Validate = %v", name, err)
		}
	}
}

// TestDeadlines: a build has an hour and the time its size takes at
// BuildRate; a sent share is looked at when its link expires; an ended one
// never.
func TestDeadlines(t *testing.T) {
	t.Parallel()
	big := preparing()
	big.Size = 3600 * BuildRate
	big = big.Made(t0)
	for name, c := range map[string]struct {
		s    Share
		want time.Time
	}{
		"an empty build": {preparing(), t0.Add(BuildTimeout)},
		"a large build":  {big, t0.Add(BuildTimeout + time.Hour)},
		"a sent share":   {sent(t), t0.Add(time.Hour)},
		"an ended share": {must(t)(sent(t).Revoke(t0)), time.Time{}},
	} {
		if got := c.s.Deadline(); !got.Equal(c.want) {
			t.Errorf("%s: deadline %v, want %v", name, got, c.want)
		}
	}
	if _, err := big.Expire(t0.Add(BuildTimeout)); !errors.Is(err, ErrNotDue) {
		t.Errorf("a large build at an hour = %v", err)
	}
}

// TestMadeFixesTheBuildsDeadline: the deadline of a build is fixed when the
// share is made and read from the share from then on.
func TestMadeFixesTheBuildsDeadline(t *testing.T) {
	t.Parallel()
	s := preparing()
	s.Size = 7200 * BuildRate
	made := s.Made(t0)
	if !made.CreatedAt.Equal(t0) || !made.BuildBy.Equal(t0.Add(BuildTimeout+2*time.Hour)) || !made.Deadline().Equal(made.BuildBy) {
		t.Errorf("made: %v, build by %v, deadline %v", made.CreatedAt, made.BuildBy, made.Deadline())
	}
	// A share whose stored deadline is another reads it, whatever the
	// constants say now.
	made.BuildBy = t0.Add(time.Minute)
	if !made.Deadline().Equal(t0.Add(time.Minute)) || !made.Due(t0.Add(time.Minute)) {
		t.Errorf("the stored deadline is not the one read: %v", made.Deadline())
	}
}
