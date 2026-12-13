package porttest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// The settings of email and the tokens that reset a password, in memory, as
// the metadata store keeps them (PLAN Goal W).

var (
	_ ports.MailSettingsStore = (*MemIAM)(nil)
	_ ports.PasswordResets    = (*MemIAM)(nil)
)

// GetMailSettings implements ports.MailSettingsStore.
func (m *MemIAM) GetMailSettings(_ context.Context) (ports.StoredMailSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mail == nil {
		return ports.StoredMailSettings{}, fmt.Errorf("%w: mail settings", domain.ErrEntityNotFound)
	}
	return *m.mail, nil
}

// PutMailSettings implements ports.MailSettingsStore.
func (m *MemIAM) PutMailSettings(_ context.Context, s ports.StoredMailSettings, record audit.Record) error {
	if err := s.Settings.Validate(); err != nil {
		return err
	}
	return m.change(record, func() error {
		m.mail = &s
		return nil
	})
}

// DeleteMailSettings implements ports.MailSettingsStore.
func (m *MemIAM) DeleteMailSettings(_ context.Context, record audit.Record) error {
	return m.change(record, func() error {
		if m.mail == nil {
			return fmt.Errorf("%w: mail settings", domain.ErrEntityNotFound)
		}
		m.mail = nil
		return nil
	})
}

func (m *MemIAM) dropResets(user string) {
	for hash, token := range m.resets {
		if token.User == user {
			delete(m.resets, hash)
		}
	}
}

func (m *MemIAM) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// IssueReset implements ports.PasswordResets.
func (m *MemIAM) IssueReset(_ context.Context, token ports.ResetToken, record audit.Record) error {
	return m.change(record, func() error {
		u, ok := m.users[token.User]
		if !ok || u.Disabled || u.PasswordHash == "" {
			return fmt.Errorf("%w: user %s who can sign in", domain.ErrEntityNotFound, token.User)
		}
		if m.resets == nil {
			m.resets = map[string]ports.ResetToken{}
		}
		m.dropResets(token.User)
		m.resets[token.TokenHash] = token
		return nil
	})
}

// LookupReset implements ports.PasswordResets.
func (m *MemIAM) LookupReset(_ context.Context, tokenHash string) (ports.ResetToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	token, ok := m.resets[tokenHash]
	if !ok {
		return ports.ResetToken{}, domain.ErrInvalidResetToken
	}
	return token, nil
}

// RedeemReset implements ports.PasswordResets.
func (m *MemIAM) RedeemReset(_ context.Context, tokenHash, user, passwordHash string, mark ports.Session, record audit.Record) error {
	var invalid bool
	err := m.change(record, func() error {
		token, ok := m.resets[tokenHash]
		switch {
		case !ok || token.User != user:
			invalid = true
		case !m.now().Before(token.ExpiresAt):
			delete(m.resets, tokenHash)
			invalid = true
		}
		u, found := m.users[user]
		if !invalid && (!found || u.Disabled || u.PasswordHash == "") {
			m.dropResets(user)
			invalid = true
		}
		if invalid {
			return domain.ErrInvalidResetToken
		}
		u.PasswordHash = passwordHash
		m.users[user] = u
		m.dropResets(user)
		m.sessions[mark.TokenHash] = mark
		return nil
	})
	return err
}

// Mailer is a ports.Mailer that keeps what it is given to send.
type Mailer struct {
	mu   sync.Mutex
	sent []mail.Message
	// Fail, when set, is returned by every send.
	Fail error
}

var _ ports.Mailer = (*Mailer)(nil)

// FailWith makes every send from now on return err (nil: send again).
func (m *Mailer) FailWith(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Fail = err
}

// Send implements ports.Mailer.
func (m *Mailer) Send(_ context.Context, settings mail.Settings, message mail.Message) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return m.Fail
	}
	m.sent = append(m.sent, message)
	return nil
}

// Sent returns what was sent, in order.
func (m *Mailer) Sent() []mail.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]mail.Message(nil), m.sent...)
}
