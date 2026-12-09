package telemetry_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestMailIsInstrumented: the sender of email and the store of its settings
// and tokens pass every call through, and answer as what they wrap does.
func TestMailIsInstrumented(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	sent := &porttest.Mailer{}
	mailer := tel.InstrumentMailer(sent)
	settings := mail.Settings{Host: "smtp.example.com", Port: 587, TLS: mail.TLSStartTLS, From: "f@example.com", ConsoleURL: "https://c.example.com"}
	if err := mailer.Send(ctx, settings, mail.Message{To: "a@example.com"}); err != nil || len(sent.Sent()) != 1 {
		t.Fatalf("Send = %v, sent %d", err, len(sent.Sent()))
	}
	mem := porttest.NewMemIAM()
	store := tel.InstrumentMail(mem)
	if _, err := store.GetMailSettings(ctx); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("GetMailSettings of none = %v", err)
	}
	if err := store.PutMailSettings(ctx, ports.StoredMailSettings{Settings: settings}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetMailSettings(ctx); err != nil || got.Settings.Host != settings.Host {
		t.Errorf("GetMailSettings = %+v, %v", got, err)
	}
	if _, err := store.LookupReset(ctx, "none"); !errors.Is(err, domain.ErrInvalidResetToken) {
		t.Errorf("LookupReset of none = %v", err)
	}
	if err := store.DeleteMailSettings(ctx, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	var _ telemetry.MailStore = mem
	spans := map[string]bool{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = true
		for _, attribute := range span.Attributes() {
			if attribute.Value.AsString() == "a@example.com" {
				t.Errorf("span %s carries an address", span.Name())
			}
		}
	}
	for _, want := range []string{"mailer.Send", "mail_settings.GetMailSettings", "mail_settings.PutMailSettings", "password_resets.LookupReset"} {
		if !spans[want] {
			t.Errorf("no span %s in %v", want, spans)
		}
	}
	if metrics := scrape(t, tel); !strings.Contains(metrics, "port=mailer") {
		t.Errorf("no metrics of the mailer")
	}
}
