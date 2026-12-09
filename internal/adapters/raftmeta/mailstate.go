package raftmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 7 (PLAN Goal W, ADR-0036): the deployment's settings of
// email, a user's email address, and the tokens that reset a password. One
// rise for all three, so that no binary knows a part of it. Every command of
// it is an IAM command, written with its audit record in the same entry.
//
//	mail            "settings" -> mailSettingsRecord (JSON)
//	passwordresets  <SHA-256 of the token, hex> -> resetRecord (JSON)
//
// The buckets are made by the first entry that writes them, and the state is
// marked as schema 7 by the first entry of schema 7: the release of schema 6
// then refuses the state rather than misread it.

func mailBucket() []byte   { return []byte("mail") }
func resetsBucket() []byte { return []byte("passwordresets") }
func mailSettingsKey() []byte {
	return []byte("settings")
}

// stateSchema7 is the state of ADR-0036.
const stateSchema7 = 7

// Commands of schema 7.
const (
	cmdPutMailSettings    = "mail.settings.put"
	cmdDeleteMailSettings = "mail.settings.delete"
	cmdIssueReset         = "iam.reset.issue"
	cmdRedeemReset        = "iam.reset.redeem"
)

// mailSettingsRecord is the settings of email as they are stored: never the
// relay's password in the clear.
type mailSettingsRecord struct {
	Host       string    `json:"host"`
	Port       int       `json:"port"`
	TLS        string    `json:"tls"`
	Username   string    `json:"username,omitempty"`
	From       string    `json:"from"`
	ConsoleURL string    `json:"console_url"`
	CAPEM      string    `json:"ca_pem,omitempty"`
	KMSKeyID   string    `json:"kms_key_id,omitempty"`
	WrappedKey []byte    `json:"wrapped_key,omitempty"`
	Nonce      []byte    `json:"nonce,omitempty"`
	Ciphertext []byte    `json:"ciphertext,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// resetRecord is a token that resets a user's password, by its hash.
type resetRecord struct {
	TokenHash string    `json:"token_hash"`
	User      string    `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// redeemCmd redeems a token: the new password's hash, and the mark that ends
// the user's sessions (the iamCmd's Session).
type redeemCmd struct {
	TokenHash    string `json:"token_hash"`
	User         string `json:"user"`
	PasswordHash string `json:"password_hash"`
}

func mailSettingsToRecord(s ports.StoredMailSettings) *mailSettingsRecord {
	return &mailSettingsRecord{
		Host: s.Settings.Host, Port: s.Settings.Port, TLS: string(s.Settings.TLS), Username: s.Settings.Username,
		From: s.Settings.From, ConsoleURL: s.Settings.ConsoleURL, CAPEM: s.Settings.CAPEM,
		KMSKeyID: s.Password.KMSKeyID, WrappedKey: s.Password.WrappedKey, Nonce: s.Password.Nonce, Ciphertext: s.Password.Ciphertext,
		UpdatedAt: s.UpdatedAt.UTC(),
	}
}

func (r mailSettingsRecord) toDomain() ports.StoredMailSettings {
	return ports.StoredMailSettings{
		Settings: mail.Settings{
			Host: r.Host, Port: r.Port, TLS: mail.TLSMode(r.TLS), Username: r.Username, From: r.From,
			ConsoleURL: r.ConsoleURL, CAPEM: r.CAPEM,
		},
		Password:  iam.SealedSecret{KMSKeyID: r.KMSKeyID, WrappedKey: r.WrappedKey, Nonce: r.Nonce, Ciphertext: r.Ciphertext},
		UpdatedAt: r.UpdatedAt,
	}
}

// deleteResetsOf removes every token of a user; a state without tokens has
// nothing to remove.
func deleteResetsOf(tx *bbolt.Tx, user string) error {
	if tx.Bucket(resetsBucket()) == nil {
		return nil
	}
	return deleteWhere(tx, resetsBucket(), func(raw []byte) bool {
		var r resetRecord
		return json.Unmarshal(raw, &r) == nil && r.User == user
	})
}

// applyMailAndResets applies the IAM commands of schema 7.
func applyMailAndResets(tx *bbolt.Tx, kind string, c iamCmd, now applied) (applyResult, error) {
	switch kind {
	case cmdPutMailSettings:
		if c.Mail == nil {
			return refuse(domain.ErrInvalidArgument, "mail settings")
		}
		settings := c.Mail.toDomain().Settings
		// The password is not in the record: the rest is what is checked.
		if err := settings.Validate(); err != nil {
			return applyResult{err: err}, nil
		}
		b, err := tx.CreateBucketIfNotExists(mailBucket())
		if err != nil {
			return applyResult{}, err
		}
		data, err := json.Marshal(c.Mail)
		if err != nil {
			return applyResult{}, err
		}
		return applyResult{}, b.Put(mailSettingsKey(), data)
	case cmdDeleteMailSettings:
		b := tx.Bucket(mailBucket())
		if b == nil || b.Get(mailSettingsKey()) == nil {
			return refuse(domain.ErrEntityNotFound, "mail settings")
		}
		return applyResult{}, b.Delete(mailSettingsKey())
	case cmdIssueReset:
		r := c.Reset
		if r == nil || r.TokenHash == "" || r.User == "" {
			return refuse(domain.ErrInvalidArgument, "reset token")
		}
		var u userRecord
		found, err := getJSON(tx, usersBucket(), r.User, &u)
		if err != nil {
			return applyResult{}, err
		}
		if !found || u.Disabled || u.PasswordHash == "" {
			return refuse(domain.ErrEntityNotFound, "user %s who can sign in", r.User)
		}
		if err := deleteResetsOf(tx, r.User); err != nil {
			return applyResult{}, err
		}
		if _, err := tx.CreateBucketIfNotExists(resetsBucket()); err != nil {
			return applyResult{}, err
		}
		return applyResult{}, putJSON(tx, resetsBucket(), r.TokenHash, *r)
	case cmdRedeemReset:
		return applyRedeem(tx, c, now)
	}
	return applyResult{}, fmt.Errorf("%w: IAM command %q", domain.ErrUnsupportedFormat, kind)
}

// applyRedeem sets the password of a token's user, in one transaction with
// the removal of their tokens and the mark that ends their sessions.
func applyRedeem(tx *bbolt.Tx, c iamCmd, now applied) (applyResult, error) {
	d := c.Redeem
	if d == nil || d.PasswordHash == "" || c.Session == nil {
		return refuse(domain.ErrInvalidArgument, "redemption")
	}
	invalid := applyResult{err: domain.ErrInvalidResetToken}
	if tx.Bucket(resetsBucket()) == nil {
		return invalid, nil
	}
	var r resetRecord
	found, err := getJSON(tx, resetsBucket(), d.TokenHash, &r)
	if err != nil || !found {
		return invalid, err
	}
	if r.User != d.User {
		return invalid, nil
	}
	if !now.at.Before(r.ExpiresAt) {
		// Expired by the time of the entry, which every member agrees on:
		// gone, and refused.
		return invalid, tx.Bucket(resetsBucket()).Delete([]byte(d.TokenHash))
	}
	var u userRecord
	if found, err = getJSON(tx, usersBucket(), d.User, &u); err != nil {
		return applyResult{}, err
	}
	if !found || u.Disabled || u.PasswordHash == "" {
		return invalid, deleteResetsOf(tx, d.User)
	}
	u.PasswordHash = d.PasswordHash
	if err := putJSON(tx, usersBucket(), u.Name, u); err != nil {
		return applyResult{}, err
	}
	if err := deleteResetsOf(tx, d.User); err != nil {
		return applyResult{}, err
	}
	return applyResult{}, putJSON(tx, sessionsBucket(), c.Session.TokenHash, *c.Session)
}

// expireResets removes the tokens that expired by a time.
func expireResets(tx *bbolt.Tx, at time.Time) error {
	if tx.Bucket(resetsBucket()) == nil {
		return nil
	}
	return deleteWhere(tx, resetsBucket(), func(raw []byte) bool {
		var r resetRecord
		return json.Unmarshal(raw, &r) == nil && !at.Before(r.ExpiresAt)
	})
}

// GetMailSettings implements ports.MailSettingsStore.
func (s *Store) GetMailSettings(ctx context.Context) (ports.StoredMailSettings, error) {
	var record mailSettingsRecord
	found := false
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		b := tx.Bucket(mailBucket())
		if b == nil {
			return nil
		}
		raw := b.Get(mailSettingsKey())
		if raw == nil {
			return nil
		}
		found = true
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("%w: stored mail settings: %w", domain.ErrIntegrity, err)
		}
		return nil
	})
	if err != nil {
		return ports.StoredMailSettings{}, fmt.Errorf("raftmeta.GetMailSettings: %w", err)
	}
	if !found {
		return ports.StoredMailSettings{}, fmt.Errorf("raftmeta.GetMailSettings: %w: mail settings", domain.ErrEntityNotFound)
	}
	return record.toDomain(), nil
}

// PutMailSettings implements ports.MailSettingsStore.
func (s *Store) PutMailSettings(ctx context.Context, settings ports.StoredMailSettings, record audit.Record) error {
	return s.proposeIAM(ctx, "PutMailSettings", cmdPutMailSettings, iamCmd{Mail: mailSettingsToRecord(settings)}, record)
}

// DeleteMailSettings implements ports.MailSettingsStore.
func (s *Store) DeleteMailSettings(ctx context.Context, record audit.Record) error {
	return s.proposeIAM(ctx, "DeleteMailSettings", cmdDeleteMailSettings, iamCmd{}, record)
}

// IssueReset implements ports.PasswordResets.
func (s *Store) IssueReset(ctx context.Context, token ports.ResetToken, record audit.Record) error {
	r := &resetRecord{TokenHash: token.TokenHash, User: token.User, CreatedAt: token.CreatedAt.UTC(), ExpiresAt: token.ExpiresAt.UTC()}
	return s.proposeIAM(ctx, "IssueReset", cmdIssueReset, iamCmd{Reset: r}, record)
}

// LookupReset implements ports.PasswordResets.
func (s *Store) LookupReset(ctx context.Context, tokenHash string) (ports.ResetToken, error) {
	var r resetRecord
	found := false
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		if tx.Bucket(resetsBucket()) == nil {
			return nil
		}
		var err error
		found, err = getJSON(tx, resetsBucket(), tokenHash, &r)
		return err
	})
	if err != nil {
		return ports.ResetToken{}, fmt.Errorf("raftmeta.LookupReset: %w", err)
	}
	if !found {
		return ports.ResetToken{}, fmt.Errorf("raftmeta.LookupReset: %w", domain.ErrInvalidResetToken)
	}
	return ports.ResetToken{TokenHash: r.TokenHash, User: r.User, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt}, nil
}

// RedeemReset implements ports.PasswordResets.
func (s *Store) RedeemReset(ctx context.Context, tokenHash, user, passwordHash string, mark ports.Session, record audit.Record) error {
	c := iamCmd{
		Redeem: &redeemCmd{TokenHash: tokenHash, User: user, PasswordHash: passwordHash},
		Session: &sessionRecord{
			TokenHash: mark.TokenHash, User: mark.User, CSRFHash: mark.CSRFHash,
			CreatedAt: mark.CreatedAt.UTC(), ExpiresAt: mark.ExpiresAt.UTC(),
		},
	}
	err := s.proposeIAM(ctx, "RedeemReset", cmdRedeemReset, c, record)
	if errors.Is(err, domain.ErrInvalidResetToken) {
		return fmt.Errorf("raftmeta.RedeemReset: %w", domain.ErrInvalidResetToken)
	}
	return err
}
