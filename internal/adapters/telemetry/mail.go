package telemetry

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// Email and resetting passwords by it (PLAN Goal W): a span and the
// counters of every call. Nothing a call carries - a password, a token, an
// address - is put on a span.

const (
	portMailer         = "mailer"
	portMailSettings   = "mail_settings"
	portPasswordResets = "password_resets"
)

// InstrumentMailer wraps the sender of email.
func (t *Telemetry) InstrumentMailer(next ports.Mailer) ports.Mailer {
	return &mailer{t: t, next: next}
}

type mailer struct {
	t    *Telemetry
	next ports.Mailer
}

func (*mailer) instrumented() {}

// Send implements ports.Mailer.
func (m *mailer) Send(ctx context.Context, settings mail.Settings, message mail.Message) error {
	ctx, done := m.t.call(ctx, portMailer, "Send")
	err := m.next.Send(ctx, settings, message)
	done(err)
	return err
}

// MailStore is the store of the settings of email and of the tokens that
// reset passwords: both are kept by the metadata store.
type MailStore interface {
	ports.MailSettingsStore
	ports.PasswordResets
}

// InstrumentMail wraps the store of the settings of email and of the tokens
// that reset passwords.
func (t *Telemetry) InstrumentMail(next MailStore) MailStore {
	return &mailStore{t: t, next: next}
}

type mailStore struct {
	t    *Telemetry
	next MailStore
}

func (*mailStore) instrumented() {}

// GetMailSettings implements ports.MailSettingsStore.
func (s *mailStore) GetMailSettings(ctx context.Context) (ports.StoredMailSettings, error) {
	ctx, done := s.t.call(ctx, portMailSettings, "GetMailSettings")
	settings, err := s.next.GetMailSettings(ctx)
	done(err)
	return settings, err
}

// PutMailSettings implements ports.MailSettingsStore.
func (s *mailStore) PutMailSettings(ctx context.Context, settings ports.StoredMailSettings, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMailSettings, "PutMailSettings")
	err := s.next.PutMailSettings(ctx, settings, record)
	done(err)
	return err
}

// DeleteMailSettings implements ports.MailSettingsStore.
func (s *mailStore) DeleteMailSettings(ctx context.Context, record audit.Record) error {
	ctx, done := s.t.call(ctx, portMailSettings, "DeleteMailSettings")
	err := s.next.DeleteMailSettings(ctx, record)
	done(err)
	return err
}

// IssueReset implements ports.PasswordResets.
func (s *mailStore) IssueReset(ctx context.Context, token ports.ResetToken, record audit.Record) error {
	ctx, done := s.t.call(ctx, portPasswordResets, "IssueReset")
	err := s.next.IssueReset(ctx, token, record)
	done(err)
	return err
}

// LookupReset implements ports.PasswordResets.
func (s *mailStore) LookupReset(ctx context.Context, tokenHash string) (ports.ResetToken, error) {
	ctx, done := s.t.call(ctx, portPasswordResets, "LookupReset")
	token, err := s.next.LookupReset(ctx, tokenHash)
	done(err)
	return token, err
}

// RedeemReset implements ports.PasswordResets.
func (s *mailStore) RedeemReset(ctx context.Context, tokenHash, user, passwordHash string, mark ports.Session, record audit.Record) error {
	ctx, done := s.t.call(ctx, portPasswordResets, "RedeemReset")
	err := s.next.RedeemReset(ctx, tokenHash, user, passwordHash, mark, record)
	done(err)
	return err
}
