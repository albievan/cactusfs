package telemetry_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// shareSealer seals by copying, and fails when told.
type shareSealer struct{ fail error }

func (s shareSealer) Seal(_ context.Context, w io.Writer, _ ports.ArchiveEntry, _ string, body io.Reader) (ports.SealedInfo, error) {
	if s.fail != nil {
		return ports.SealedInfo{}, s.fail
	}
	n, err := io.Copy(w, body)
	return ports.SealedInfo{Size: n, ArchiveSize: n}, err
}

// TestEmailSharesAreInstrumented: the table of shares, the settings of
// sharing and the sealer pass every call through, errors included; every
// method is counted under its port; what the calls came to is counted; and
// no span names a user, an address or a share.
func TestEmailSharesAreInstrumented(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	clock := porttest.NewClock(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	mem := porttest.NewMemEmailShares(clock)
	shares := tel.InstrumentEmailShares(mem)
	settings := tel.InstrumentSharingSettings(mem)
	ref := share.ObjectRef{Bucket: "photos", Key: "secret-plans.pdf", VersionID: "null"}
	code := share.CodeRequest{Version: share.RecordVersion, ID: "c1", User: "alice", Object: ref, CodeHash: "h", State: share.CodePending}
	if _, err := shares.IssueShareCode(ctx, code, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.IssueShareCode(ctx, code, audit.Record{}); !errors.Is(err, domain.ErrEntityExists) {
		t.Errorf("error not passed through: %v", err)
	}
	if _, err := shares.FailShareCode(ctx, "c1", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	made := share.Share{
		Version: share.RecordVersion, ID: "s1", SenderUser: "alice", SenderUserCreatedAt: clock.Now(), Object: ref, ArchiveName: "secret-plans.pdf",
		DestinationEmail: "bob@example.org", Status: share.StatusPreparing, OTPHash: "o", TokenHash: "t",
	}
	if _, err := shares.CreateShare(ctx, made, "c1", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.PackShare(ctx, "s1", ports.SharePackage{Extent: object.Extent{DataID: object.ID{1}}}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.MarkShareSent(ctx, "s1", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	for _, call := range []func() error{
		func() error { _, err := shares.GetShareCode(ctx, "c1"); return err },
		func() error { _, err := shares.ShareByTokenHash(ctx, "t"); return err },
		func() error { _, err := shares.GetShare(ctx, "s1"); return err },
		func() error { _, _, err := shares.ListShares(ctx, ports.ShareFilter{}); return err },
		func() error { _, err := shares.FailShareOTP(ctx, "s1", audit.Record{}); return err },
		func() error { _, err := shares.ClaimShare(ctx, "s1", "ticket", audit.Record{}); return err },
		func() error { _, err := shares.RenewShareClaim(ctx, "s1", "ticket", true, audit.Record{}); return err },
		func() error { _, _, err := shares.SharesDue(ctx, clock.Now()); return err },
		func() error {
			_, err := shares.CompleteShare(ctx, "s1", "ticket", netip.MustParseAddr("198.51.100.9"), audit.Record{})
			return err
		},
		func() error { _, err := shares.SharesSentSince(ctx, "alice", time.Time{}); return err },
		func() error { _, err := shares.CodesRequestedSince(ctx, "alice", time.Time{}); return err },
		func() error { _, err := shares.ExpireShares(ctx, 1, audit.Record{}); return err },
		func() error { _, err := shares.PurgeShares(ctx, 1, audit.Record{}); return err },
		func() error { return settings.PutSharingSettings(ctx, share.DefaultSettings(), audit.Record{}) },
		func() error { _, err := settings.GetSharingSettings(ctx); return err },
		func() error { _, err := settings.SharingSettingsStored(ctx); return err },
		func() error {
			_, err := settings.StoreSharingDefaults(ctx, share.DefaultSettings(), audit.Record{})
			return err
		},
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := shares.RevokeShare(ctx, "s1", audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
		t.Errorf("error not passed through: %v", err)
	}
	if _, err := shares.VoidShare(ctx, "s1", share.VoidSenderNotAllowed, audit.Record{}); !errors.Is(err, domain.ErrShareGone) {
		t.Errorf("error not passed through: %v", err)
	}
	if _, err := shares.MarkShareFailed(ctx, "nothing", audit.Record{}); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("error not passed through: %v", err)
	}
	sealer := tel.InstrumentArchiveSealer(shareSealer{})
	var out bytes.Buffer
	if info, err := sealer.Seal(ctx, &out, ports.ArchiveEntry{Name: "secret-plans.pdf"}, "PASSWORD", strings.NewReader("12345")); err != nil || info.ArchiveSize != 5 {
		t.Fatalf("Seal = %+v, %v", info, err)
	}
	if _, err := tel.InstrumentArchiveSealer(shareSealer{fail: errors.New("full")}).Seal(ctx, io.Discard, ports.ArchiveEntry{}, "", nil); err == nil {
		t.Error("the sealer's error was not passed through")
	}
	for _, span := range recorder.Ended() {
		for _, attribute := range span.Attributes() {
			for _, named := range []string{"alice", "bob@example.org", "secret-plans.pdf", "s1", "198.51.100.9", "PASSWORD"} {
				if strings.Contains(attribute.Value.String(), named) {
					t.Errorf("span %s names %q", span.Name(), named)
				}
			}
		}
	}
	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "email_shares", methodsOf[ports.EmailShares]())
	wantEveryMethod(t, metrics, "sharing_settings", methodsOf[ports.SharingSettingsStore]())
	wantEveryMethod(t, metrics, "archive_sealer", methodsOf[ports.ArchiveSealer]())
	if got := counts(t, tel, "cactusfs_email_shares_total"); got["sent"] != 1 || got["failed"] != 0 {
		t.Errorf("shares = %v", got)
	}
	if got := counts(t, tel, "cactusfs_email_share_downloads_total"); got["claimed"] != 1 || got["completed"] != 1 {
		t.Errorf("downloads = %v", got)
	}
	attempts := series(t, tel, "cactusfs_email_share_attempts_total")
	for labels, want := range map[string]float64{
		"kind=code outcome=ok": 1, "kind=code outcome=refused": 1, "kind=send outcome=ok": 1, "kind=send outcome=refused": 1,
		"kind=claim outcome=ok": 1, "kind=claim outcome=refused": 1,
	} {
		if attempts[labels] != want {
			t.Errorf("attempts %s = %v, want %v (%v)", labels, attempts[labels], want, attempts)
		}
	}
	if got := series(t, tel, "cactusfs_share_archive_bytes_total"); got[""] != 5 {
		t.Errorf("archive bytes = %v", got)
	}
}

// series returns the values of a counter by its labels, as "name=value"
// joined by spaces in the order the registry gives them.
func series(t *testing.T, tel *telemetry.Telemetry, name string) map[string]float64 {
	t.Helper()
	families, err := tel.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			var labels []string
			for _, label := range metric.GetLabel() {
				labels = append(labels, label.GetName()+"="+label.GetValue())
			}
			out[strings.Join(labels, " ")] = metric.GetCounter().GetValue()
		}
	}
	return out
}
