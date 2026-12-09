package ports

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
)

// StoredMailSettings are the deployment's settings of email as they are
// kept (PLAN Goal W, ADR-0036): the settings without the relay's password,
// and the password sealed through the KMS - the zero value when there is
// none.
type StoredMailSettings struct {
	Settings  mail.Settings
	Password  iam.SealedSecret
	UpdatedAt time.Time
}

// MailSettingsStore keeps the deployment's settings of email, replicated
// with the rest of the metadata (entry schema 7). Every change is written
// with its audit record in one entry; below metadata level 7 a change is
// refused with domain.ErrUnavailable.
type MailSettingsStore interface {
	// GetMailSettings returns the settings; domain.ErrEntityNotFound when
	// there are none.
	GetMailSettings(ctx context.Context) (StoredMailSettings, error)
	PutMailSettings(ctx context.Context, settings StoredMailSettings, record audit.Record) error
	// DeleteMailSettings removes them; domain.ErrEntityNotFound when there
	// are none.
	DeleteMailSettings(ctx context.Context, record audit.Record) error
}

// ResetToken is a token that resets a user's password, as it is kept: only
// the SHA-256 of the token, hex-encoded, never the token.
type ResetToken struct {
	TokenHash string
	User      string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// PasswordResets keeps the tokens that reset passwords (entry schema 7).
type PasswordResets interface {
	// IssueReset keeps a token for a user and removes every earlier one of
	// theirs, with the audit record in the same entry. It is refused with
	// domain.ErrEntityNotFound when the user is gone, disabled or has no
	// password.
	IssueReset(ctx context.Context, token ResetToken, record audit.Record) error
	// LookupReset returns the token of a hash; domain.ErrInvalidResetToken
	// when there is none.
	LookupReset(ctx context.Context, tokenHash string) (ResetToken, error)
	// RedeemReset sets the password of the token's user to passwordHash,
	// removes every token of theirs and keeps the session mark that ends
	// their sessions (mark), with the audit record - all in one entry, and
	// only when the token is there, is the user's, has not expired at the
	// time of the entry, and the user is enabled with a password: otherwise
	// domain.ErrInvalidResetToken, and nothing is changed but the removal
	// of an expired token, or of every token of a user who is disabled,
	// gone or without a password.
	RedeemReset(ctx context.Context, tokenHash, user, passwordHash string, mark Session, record audit.Record) error
}

// Mailer sends a message through the relay of the settings.
type Mailer interface {
	Send(ctx context.Context, settings mail.Settings, message mail.Message) error
}
