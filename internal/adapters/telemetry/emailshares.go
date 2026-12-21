package telemetry

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// The telemetry of files sent by email (PLAN AT.11, ADR-0051). No metric
// and no span names a sender, a recipient, an address, a bucket, a key or a
// share: who sent what to whom is the table's and the audit trail's to say.

// The ports of sending files by email.
const (
	portEmailShares     = "email_shares"
	portSharingSettings = "sharing_settings"
	portArchiveSealer   = "archive_sealer"
)

// The words of the labels of the metrics of sharing.
const (
	shareOutcomeSent      = "sent"
	shareOutcomeFailed    = "failed"
	downloadClaimed       = "claimed"
	downloadCompleted     = "completed"
	attemptCode           = "code"
	attemptSend           = "send"
	attemptClaim          = "claim"
	attemptOutcomeOK      = "ok"
	attemptOutcomeRefused = "refused"
)

// shareMetrics are the counters of sharing by email, every series there
// from the start.
type shareMetrics struct {
	shares       *prometheus.CounterVec
	downloads    *prometheus.CounterVec
	attempts     *prometheus.CounterVec
	archiveBytes prometheus.Counter
}

func newShareMetrics() *shareMetrics {
	m := &shareMetrics{
		shares: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_email_shares_total",
			Help: "Files sent by email whose build this node ended, by outcome: sent (packed, stored and mailed) or failed.",
		}, []string{"outcome"}),
		downloads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_email_share_downloads_total",
			Help: "Downloads of files sent by email through this node, by outcome: claimed (a ticket given) or completed (the one download recorded).",
		}, []string{"outcome"}),
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cactusfs_email_share_attempts_total",
			Help: "Attempts at sending and receiving files by email through this node, by kind (code, send, claim) and outcome (ok, refused); a wrong code or one-time password is a refused attempt.",
		}, []string{"kind", "outcome"}),
		archiveBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "cactusfs_share_archive_bytes_total",
			Help: "Bytes of packages this node sealed for files sent by email.",
		}),
	}
	for _, outcome := range []string{shareOutcomeSent, shareOutcomeFailed} {
		m.shares.WithLabelValues(outcome)
	}
	for _, outcome := range []string{downloadClaimed, downloadCompleted} {
		m.downloads.WithLabelValues(outcome)
	}
	for _, kind := range []string{attemptCode, attemptSend, attemptClaim} {
		for _, outcome := range []string{attemptOutcomeOK, attemptOutcomeRefused} {
			m.attempts.WithLabelValues(kind, outcome)
		}
	}
	return m
}

// collectors returns what is registered.
func (m *shareMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.shares, m.downloads, m.attempts, m.archiveBytes}
}

// attempt counts an attempt of kind by whether it was taken.
func (m *shareMetrics) attempt(kind string, err error) {
	outcome := attemptOutcomeOK
	if err != nil {
		outcome = attemptOutcomeRefused
	}
	m.attempts.WithLabelValues(kind, outcome).Inc()
}

// InstrumentEmailShares returns the table of files sent by email wrapped
// so that every call is traced and counted, and what the calls come to is
// counted (cactusfs_email_shares_total, cactusfs_email_share_downloads_total,
// cactusfs_email_share_attempts_total).
func (t *Telemetry) InstrumentEmailShares(next ports.EmailShares) ports.EmailShares {
	return &emailShares{t: t, next: next}
}

type emailShares struct {
	t    *Telemetry
	next ports.EmailShares
}

func (*emailShares) instrumented() {}

// one traces and counts a call that returns one value.
func one[T any](ctx context.Context, s *emailShares, method string, call func(context.Context) (T, error)) (T, error) {
	ctx, done := s.t.call(ctx, portEmailShares, method)
	out, err := call(ctx)
	done(err)
	return out, err
}

// IssueShareCode implements ports.EmailShares.
func (s *emailShares) IssueShareCode(ctx context.Context, code share.CodeRequest, record audit.Record) (share.CodeRequest, error) {
	out, err := one(ctx, s, "IssueShareCode", func(ctx context.Context) (share.CodeRequest, error) { return s.next.IssueShareCode(ctx, code, record) })
	s.t.share.attempt(attemptCode, err)
	return out, err
}

// GetShareCode implements ports.EmailShares.
func (s *emailShares) GetShareCode(ctx context.Context, id string) (share.CodeRequest, error) {
	return one(ctx, s, "GetShareCode", func(ctx context.Context) (share.CodeRequest, error) { return s.next.GetShareCode(ctx, id) })
}

// FailShareCode implements ports.EmailShares: a wrong code is a refused
// send.
func (s *emailShares) FailShareCode(ctx context.Context, id string, record audit.Record) (share.CodeRequest, error) {
	out, err := one(ctx, s, "FailShareCode", func(ctx context.Context) (share.CodeRequest, error) { return s.next.FailShareCode(ctx, id, record) })
	if err == nil {
		s.t.share.attempts.WithLabelValues(attemptSend, attemptOutcomeRefused).Inc()
	}
	return out, err
}

// CreateShare implements ports.EmailShares.
func (s *emailShares) CreateShare(ctx context.Context, made share.Share, codeID string, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "CreateShare", func(ctx context.Context) (share.Share, error) { return s.next.CreateShare(ctx, made, codeID, record) })
	s.t.share.attempt(attemptSend, err)
	return out, err
}

// PackShare implements ports.EmailShares.
func (s *emailShares) PackShare(ctx context.Context, id string, pkg ports.SharePackage, record audit.Record) (share.Share, error) {
	return one(ctx, s, "PackShare", func(ctx context.Context) (share.Share, error) { return s.next.PackShare(ctx, id, pkg, record) })
}

// MarkShareSent implements ports.EmailShares.
func (s *emailShares) MarkShareSent(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "MarkShareSent", func(ctx context.Context) (share.Share, error) { return s.next.MarkShareSent(ctx, id, record) })
	if err == nil {
		s.t.share.shares.WithLabelValues(shareOutcomeSent).Inc()
	}
	return out, err
}

// MarkShareFailed implements ports.EmailShares.
func (s *emailShares) MarkShareFailed(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "MarkShareFailed", func(ctx context.Context) (share.Share, error) { return s.next.MarkShareFailed(ctx, id, record) })
	if err == nil {
		s.t.share.shares.WithLabelValues(shareOutcomeFailed).Inc()
	}
	return out, err
}

// ShareByTokenHash implements ports.EmailShares.
func (s *emailShares) ShareByTokenHash(ctx context.Context, tokenHash string) (share.Share, error) {
	return one(ctx, s, "ShareByTokenHash", func(ctx context.Context) (share.Share, error) { return s.next.ShareByTokenHash(ctx, tokenHash) })
}

// GetShare implements ports.EmailShares.
func (s *emailShares) GetShare(ctx context.Context, id string) (share.Share, error) {
	return one(ctx, s, "GetShare", func(ctx context.Context) (share.Share, error) { return s.next.GetShare(ctx, id) })
}

// ListShares implements ports.EmailShares.
func (s *emailShares) ListShares(ctx context.Context, filter ports.ShareFilter) ([]share.Share, string, error) {
	ctx, done := s.t.call(ctx, portEmailShares, "ListShares")
	shares, next, err := s.next.ListShares(ctx, filter)
	done(err)
	return shares, next, err
}

// FailShareOTP implements ports.EmailShares: a wrong one-time password is a
// refused claim.
func (s *emailShares) FailShareOTP(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "FailShareOTP", func(ctx context.Context) (share.Share, error) { return s.next.FailShareOTP(ctx, id, record) })
	if err == nil {
		s.t.share.attempts.WithLabelValues(attemptClaim, attemptOutcomeRefused).Inc()
	}
	return out, err
}

// ClaimShare implements ports.EmailShares.
func (s *emailShares) ClaimShare(ctx context.Context, id, ticketHash string, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "ClaimShare", func(ctx context.Context) (share.Share, error) { return s.next.ClaimShare(ctx, id, ticketHash, record) })
	s.t.share.attempt(attemptClaim, err)
	if err == nil {
		s.t.share.downloads.WithLabelValues(downloadClaimed).Inc()
	}
	return out, err
}

// RenewShareClaim implements ports.EmailShares.
func (s *emailShares) RenewShareClaim(ctx context.Context, id, ticketHash string, open bool, record audit.Record) (share.Share, error) {
	return one(ctx, s, "RenewShareClaim", func(ctx context.Context) (share.Share, error) {
		return s.next.RenewShareClaim(ctx, id, ticketHash, open, record)
	})
}

// CompleteShare implements ports.EmailShares.
func (s *emailShares) CompleteShare(ctx context.Context, id, ticketHash string, ip netip.Addr, record audit.Record) (share.Share, error) {
	out, err := one(ctx, s, "CompleteShare", func(ctx context.Context) (share.Share, error) {
		return s.next.CompleteShare(ctx, id, ticketHash, ip, record)
	})
	if err == nil {
		s.t.share.downloads.WithLabelValues(downloadCompleted).Inc()
	}
	return out, err
}

// RevokeShare implements ports.EmailShares.
func (s *emailShares) RevokeShare(ctx context.Context, id string, record audit.Record) (share.Share, error) {
	return one(ctx, s, "RevokeShare", func(ctx context.Context) (share.Share, error) { return s.next.RevokeShare(ctx, id, record) })
}

// VoidShare implements ports.EmailShares.
func (s *emailShares) VoidShare(ctx context.Context, id, reason string, record audit.Record) (share.Share, error) {
	return one(ctx, s, "VoidShare", func(ctx context.Context) (share.Share, error) { return s.next.VoidShare(ctx, id, reason, record) })
}

// ExpireShares implements ports.EmailShares.
func (s *emailShares) ExpireShares(ctx context.Context, limit int, record audit.Record) ([]share.Share, error) {
	return one(ctx, s, "ExpireShares", func(ctx context.Context) ([]share.Share, error) { return s.next.ExpireShares(ctx, limit, record) })
}

// PurgeShares implements ports.EmailShares.
func (s *emailShares) PurgeShares(ctx context.Context, limit int, record audit.Record) (int, error) {
	return one(ctx, s, "PurgeShares", func(ctx context.Context) (int, error) { return s.next.PurgeShares(ctx, limit, record) })
}

// SharesSentSince implements ports.EmailShares.
func (s *emailShares) SharesSentSince(ctx context.Context, user string, at time.Time) (int, error) {
	return one(ctx, s, "SharesSentSince", func(ctx context.Context) (int, error) { return s.next.SharesSentSince(ctx, user, at) })
}

// CodesRequestedSince implements ports.EmailShares.
func (s *emailShares) CodesRequestedSince(ctx context.Context, user string, at time.Time) (int, error) {
	return one(ctx, s, "CodesRequestedSince", func(ctx context.Context) (int, error) { return s.next.CodesRequestedSince(ctx, user, at) })
}

// SharesDue implements ports.EmailShares.
func (s *emailShares) SharesDue(ctx context.Context, now time.Time) (bool, bool, error) {
	ctx, done := s.t.call(ctx, portEmailShares, "SharesDue")
	expire, purge, err := s.next.SharesDue(ctx, now)
	done(err)
	return expire, purge, err
}

// InstrumentSharingSettings returns the store of Settings › Sharing
// wrapped so that every call is traced and counted.
func (t *Telemetry) InstrumentSharingSettings(next ports.SharingSettingsStore) ports.SharingSettingsStore {
	return &sharingSettings{t: t, next: next}
}

type sharingSettings struct {
	t    *Telemetry
	next ports.SharingSettingsStore
}

func (*sharingSettings) instrumented() {}

// GetSharingSettings implements ports.SharingSettingsStore.
func (s *sharingSettings) GetSharingSettings(ctx context.Context) (share.Settings, error) {
	ctx, done := s.t.call(ctx, portSharingSettings, "GetSharingSettings")
	settings, err := s.next.GetSharingSettings(ctx)
	done(err)
	return settings, err
}

// PutSharingSettings implements ports.SharingSettingsStore.
func (s *sharingSettings) PutSharingSettings(ctx context.Context, settings share.Settings, record audit.Record) error {
	ctx, done := s.t.call(ctx, portSharingSettings, "PutSharingSettings")
	err := s.next.PutSharingSettings(ctx, settings, record)
	done(err)
	return err
}

// SharingSettingsStored implements ports.SharingSettingsStore.
func (s *sharingSettings) SharingSettingsStored(ctx context.Context) (bool, error) {
	ctx, done := s.t.call(ctx, portSharingSettings, "SharingSettingsStored")
	stored, err := s.next.SharingSettingsStored(ctx)
	done(err)
	return stored, err
}

// StoreSharingDefaults implements ports.SharingSettingsStore.
func (s *sharingSettings) StoreSharingDefaults(ctx context.Context, settings share.Settings, record audit.Record) (bool, error) {
	ctx, done := s.t.call(ctx, portSharingSettings, "StoreSharingDefaults")
	kept, err := s.next.StoreSharingDefaults(ctx, settings, record)
	done(err)
	return kept, err
}

// InstrumentArchiveSealer returns the sealer of packages wrapped so that
// every package is traced and counted, and its bytes added to
// cactusfs_share_archive_bytes_total. Neither the entry's name nor the
// password is put on a span.
func (t *Telemetry) InstrumentArchiveSealer(next ports.ArchiveSealer) ports.ArchiveSealer {
	return &archiveSealer{t: t, next: next}
}

type archiveSealer struct {
	t    *Telemetry
	next ports.ArchiveSealer
}

func (*archiveSealer) instrumented() {}

// Seal implements ports.ArchiveSealer.
func (a *archiveSealer) Seal(ctx context.Context, w io.Writer, entry ports.ArchiveEntry, password string, body io.Reader) (ports.SealedInfo, error) {
	ctx, done := a.t.call(ctx, portArchiveSealer, "Seal")
	info, err := a.next.Seal(ctx, w, entry, password, body)
	done(err)
	if err == nil {
		a.t.share.archiveBytes.Add(float64(info.ArchiveSize))
	}
	return info, err
}
