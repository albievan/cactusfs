package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
)

// MailSettingsService keeps the deployment's settings of email (PLAN Goal W,
// ADR-0036): where links to reset passwords are sent through. The relay's
// password is sealed through the KMS where it is kept, and never returned,
// logged or put in an audit record.
type MailSettingsService struct {
	store   ports.MailSettingsStore
	kms     ports.KMS
	authz   ports.Authorizer
	auditor *Auditor
	mailer  ports.Mailer
	clock   ports.Clock
	entropy io.Reader

	// tests counts the test messages sent on this node, by minute.
	mu    sync.Mutex
	tests map[int64]int
}

// MailSettingsServiceConfig lists what a MailSettingsService depends on.
type MailSettingsServiceConfig struct {
	Store   ports.MailSettingsStore
	KMS     ports.KMS
	Authz   ports.Authorizer
	Auditor *Auditor
	Mailer  ports.Mailer
	Clock   ports.Clock
	// Entropy, when set, is where message IDs come from; crypto/rand when nil.
	Entropy io.Reader
}

// NewMailSettingsService returns a MailSettingsService.
func NewMailSettingsService(cfg MailSettingsServiceConfig) *MailSettingsService {
	entropy := cfg.Entropy
	if entropy == nil {
		entropy = rand.Reader
	}
	return &MailSettingsService{
		store: cfg.Store, kms: cfg.KMS, authz: cfg.Authz, auditor: cfg.Auditor, mailer: cfg.Mailer, clock: cfg.Clock,
		entropy: entropy, tests: map[int64]int{},
	}
}

// MostTestsAMinute is how many test messages one node sends in a minute.
const MostTestsAMinute = 5

// relaySealContext binds the sealed password of the relay to what it is,
// so that it cannot be taken for any other sealed secret.
const relaySealContext = "cactusfs/mail-settings/relay-password"

// ShownMailSettings are the settings as they are shown: never the password,
// only whether there is one.
type ShownMailSettings struct {
	Settings    mail.Settings
	PasswordSet bool
	UpdatedAt   time.Time
}

func (s *MailSettingsService) allow(ctx context.Context, p iam.Principal, action iam.Action, details map[string]string) (audit.Record, error) {
	resource := iam.Resource{Admin: "mail-settings"}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: resource}); err != nil {
		return audit.Record{}, err
	}
	return s.auditor.Record(p, action, resource, audit.Succeeded, details), nil
}

// Get returns the settings, without the password; domain.ErrEntityNotFound
// when there are none.
func (s *MailSettingsService) Get(ctx context.Context, p iam.Principal) (ShownMailSettings, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetMailSettings, nil); err != nil {
		return ShownMailSettings{}, fmt.Errorf("mail.Get: %w", err)
	}
	stored, err := s.store.GetMailSettings(ctx)
	if err != nil {
		return ShownMailSettings{}, fmt.Errorf("mail.Get: %w", err)
	}
	stored.Settings.Password = ""
	return ShownMailSettings{Settings: stored.Settings, PasswordSet: len(stored.Password.Ciphertext) > 0, UpdatedAt: stored.UpdatedAt}, nil
}

// MailSettingsInput is what a change of the settings says. Password, when
// nil, keeps the one there is; "" removes it.
type MailSettingsInput struct {
	Settings mail.Settings
	Password *string
}

// Put sets the settings. The password is sealed through the KMS; when none is
// given the one there was is kept - but only for the same relay: a change of
// host, port, TLS mode or user name without the password again is refused,
// so that the kept password is never sent to a relay it was not given for. Below metadata level 7 it is refused with
// domain.ErrUnavailable: a member of an older release remains.
func (s *MailSettingsService) Put(ctx context.Context, p iam.Principal, in MailSettingsInput) (ShownMailSettings, error) {
	details := map[string]string{"host": in.Settings.Host, "tls": string(in.Settings.TLS)}
	if in.Password != nil {
		details["password"] = "set"
		if *in.Password == "" {
			details["password"] = "removed"
		}
	}
	record, err := s.allow(ctx, p, iam.ActionPutMailSettings, details)
	if err != nil {
		return ShownMailSettings{}, fmt.Errorf("mail.Put: %w", err)
	}
	settings := in.Settings
	settings.Password = ""
	if err := settings.Validate(); err != nil {
		return ShownMailSettings{}, fmt.Errorf("mail.Put: %w", err)
	}
	stored := ports.StoredMailSettings{Settings: settings, UpdatedAt: s.clock.Now().UTC()}
	switch {
	case in.Password == nil:
		previous, err := s.store.GetMailSettings(ctx)
		switch {
		case err == nil:
			if len(previous.Password.Ciphertext) > 0 && !sameRelay(previous.Settings, settings) {
				return ShownMailSettings{}, fmt.Errorf("mail.Put: %w: the relay changed: give its password again, or an empty one for none", domain.ErrInvalidArgument)
			}
			stored.Password = previous.Password
		case !errors.Is(err, domain.ErrEntityNotFound):
			return ShownMailSettings{}, fmt.Errorf("mail.Put: %w", err)
		}
	case *in.Password != "":
		if len(*in.Password) > 1024 {
			return ShownMailSettings{}, fmt.Errorf("mail.Put: %w: the password of the mail relay is at most 1024 bytes", domain.ErrInvalidArgument)
		}
		if stored.Password, err = s.seal(ctx, *in.Password); err != nil {
			return ShownMailSettings{}, fmt.Errorf("mail.Put: %w", err)
		}
	}
	if err := s.store.PutMailSettings(ctx, stored, record); err != nil {
		return ShownMailSettings{}, fmt.Errorf("mail.Put: %w", err)
	}
	return ShownMailSettings{Settings: settings, PasswordSet: len(stored.Password.Ciphertext) > 0, UpdatedAt: stored.UpdatedAt}, nil
}

// sameRelay reports whether two settings name the same relay, reached the
// same way, as the same user: what a kept password was given for.
func sameRelay(a, b mail.Settings) bool {
	return a.Host == b.Host && a.Port == b.Port && a.TLS == b.TLS && a.Username == b.Username && a.CAPEM == b.CAPEM
}

// Delete removes the settings: no link to reset a password is sent from then
// on. domain.ErrEntityNotFound when there are none.
func (s *MailSettingsService) Delete(ctx context.Context, p iam.Principal) error {
	record, err := s.allow(ctx, p, iam.ActionPutMailSettings, map[string]string{"change": "delete"})
	if err != nil {
		return fmt.Errorf("mail.Delete: %w", err)
	}
	if err := s.store.DeleteMailSettings(ctx, record); err != nil {
		return fmt.Errorf("mail.Delete: %w", err)
	}
	return nil
}

// Opened returns the settings with the password unsealed, for a sender; it
// authorizes nobody, and is for use cases only.
func (s *MailSettingsService) Opened(ctx context.Context) (mail.Settings, error) {
	stored, err := s.store.GetMailSettings(ctx)
	if err != nil {
		return mail.Settings{}, err
	}
	settings := stored.Settings
	if len(stored.Password.Ciphertext) > 0 {
		password, err := s.open(ctx, stored.Password)
		if err != nil {
			return mail.Settings{}, fmt.Errorf("the password of the mail relay cannot be unsealed: %w", err)
		}
		settings.Password = string(password)
	}
	return settings, nil
}

// MailTestError is a test message the relay did not take, and the kind of
// failure: whoever sends a test may set the relay up, and is told what to
// look at (PLAN Goal AF). Password-reset mail is never answered with it.
type MailTestError struct {
	// Failure is why the relay did not take the message.
	Failure mail.Failure
	// Err is what failed, for the log; it holds domain.ErrUnavailable.
	Err error
}

// Error implements error.
func (e *MailTestError) Error() string { return e.Err.Error() }

// Unwrap returns what failed.
func (e *MailTestError) Unwrap() error { return e.Err }

// SendTest sends a test message to an address with the settings kept, at
// most MostTestsAMinute a minute on this node. The address is not recorded.
func (s *MailSettingsService) SendTest(ctx context.Context, p iam.Principal, to string) error {
	if err := iam.ValidateEmail(to); err != nil {
		return fmt.Errorf("mail.SendTest: %w", err)
	}
	if _, err := s.allow(ctx, p, iam.ActionPutMailSettings, nil); err != nil {
		return fmt.Errorf("mail.SendTest: %w", err)
	}
	now := s.clock.Now()
	s.mu.Lock()
	minute := now.Unix() / 60
	for m := range s.tests {
		if m != minute {
			delete(s.tests, m)
		}
	}
	if s.tests[minute] >= MostTestsAMinute {
		s.mu.Unlock()
		return fmt.Errorf("mail.SendTest: %w: at most %d test messages a minute", domain.ErrTooManyRequests, MostTestsAMinute)
	}
	s.tests[minute]++
	s.mu.Unlock()
	settings, err := s.Opened(ctx)
	if err != nil {
		return fmt.Errorf("mail.SendTest: %w", err)
	}
	id, err := randomHex(s.entropy, 16)
	if err != nil {
		return fmt.Errorf("mail.SendTest: %w", err)
	}
	message, err := mail.TestMessage(settings, to, id, now)
	if err != nil {
		return fmt.Errorf("mail.SendTest: %w", err)
	}
	if err := s.mailer.Send(ctx, settings, message); err != nil {
		s.auditor.Succeeded(ctx, s.auditor.Record(p, iam.ActionPutMailSettings, iam.Resource{Admin: "mail-settings"}, audit.Failed,
			map[string]string{"change": "test", "reason": "the relay did not take the message"}))
		return fmt.Errorf("mail.SendTest: %w", &MailTestError{Failure: mail.FailureOf(err), Err: fmt.Errorf("%w: %w", domain.ErrUnavailable, err)})
	}
	s.auditor.Succeeded(ctx, s.auditor.Record(p, iam.ActionPutMailSettings, iam.Resource{Admin: "mail-settings"}, audit.Succeeded,
		map[string]string{"change": "test"}))
	return nil
}

// seal seals the relay's password through the KMS, bound to what it is.
func (s *MailSettingsService) seal(ctx context.Context, password string) (iam.SealedSecret, error) {
	aad := []byte(relaySealContext)
	key, err := s.kms.GenerateDataKey(ctx, aad)
	if err != nil {
		return iam.SealedSecret{}, err
	}
	defer clear(key.Plaintext)
	sealed, err := iam.Seal(key.Plaintext, s.entropy, []byte(password), aad)
	if err != nil {
		return iam.SealedSecret{}, err
	}
	sealed.KMSKeyID = s.kms.KeyID()
	sealed.WrappedKey = key.Wrapped
	return sealed, nil
}

// open unseals the relay's password.
func (s *MailSettingsService) open(ctx context.Context, sealed iam.SealedSecret) ([]byte, error) {
	aad := []byte(relaySealContext)
	if sealed.KMSKeyID != s.kms.KeyID() {
		return nil, fmt.Errorf("%w: sealed with KMS key %s, this node has %s", domain.ErrKeyUnavailable, sealed.KMSKeyID, s.kms.KeyID())
	}
	key, err := s.kms.UnwrapDataKey(ctx, sealed.WrappedKey, aad)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return sealed.Open(key, aad)
}

// randomHex returns n random bytes as hexadecimal.
func randomHex(entropy io.Reader, n int) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(entropy, b); err != nil {
		return "", fmt.Errorf("%w: no randomness: %w", domain.ErrUnavailable, err)
	}
	return hex.EncodeToString(b), nil
}
