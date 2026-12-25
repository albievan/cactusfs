package delivery

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// The test of a target (ADR-0056): one message, in the shape of S3's
// s3:TestEvent, sent to a target that is defined when an administrator asks.
// It tells of no bucket and no object, is never put in the outbox and is
// never sent again.
const (
	// TestService is what the message says sent it.
	TestService = "CactusFS"
	// TestEventName is the event S3 sends when notifications are configured,
	// which a receiver written for S3 recognises and passes by.
	TestEventName = "s3:TestEvent"
	// TestIDBytes is how many random bytes a test is named by; its ID is
	// them in lower-case hexadecimal.
	TestIDBytes = 16
	// TestEventIDPrefix begins the ID of the message of a test (the header
	// X-Cactusfs-Event-Id of a webhook, Nats-Msg-Id of NATS): it is followed
	// by the test's ID, so it is never the ID of a notification or of a
	// record of the audit trail.
	TestEventIDPrefix = "test-"
)

// TestResult is the word of the outcome of a test.
type TestResult string

// The outcomes of a test.
const (
	// TestOK says that the target took the message.
	TestOK TestResult = "ok"
	// TestFailed says that it did not; the class says how.
	TestFailed TestResult = "failed"
)

// testEvent is the body of the message of a test, as
// api/asyncapi/events.yaml defines TargetTestEvent. The order of the fields
// is the order they are written in.
type testEvent struct {
	Service string `json:"Service"`
	Event   string `json:"Event"`
	Time    string `json:"Time"`
	Target  string `json:"Target"`
	TestID  string `json:"TestId"`
}

// ValidTestID reports whether id is the ID of a test: TestIDBytes in
// lower-case hexadecimal.
func ValidTestID(id string) bool {
	if len(id) != 2*TestIDBytes {
		return false
	}
	for _, c := range []byte(id) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NewTestID returns the ID of a test made of TestIDBytes random bytes, which
// the caller takes from a cryptographically secure source. The error wraps
// domain.ErrInvalidArgument for another number of bytes.
func NewTestID(random []byte) (string, error) {
	if len(random) != TestIDBytes {
		return "", fmt.Errorf("delivery.NewTestID: %w: %d random bytes, want %d", domain.ErrInvalidArgument, len(random), TestIDBytes)
	}
	return hex.EncodeToString(random), nil
}

// TestEventID returns the ID the message of a test is sent with.
func TestEventID(testID string) string { return TestEventIDPrefix + testID }

// TestMessage returns the body of the message that tests the target named,
// made at the time given: its name and the test's ID, and nothing of a
// bucket, an object, the endpoint or a credential. The error wraps
// domain.ErrInvalidArgument for a name that is no target's or an ID that is
// no test's.
func TestMessage(target, testID string, at time.Time) ([]byte, error) {
	if err := ValidateTargetName(target); err != nil {
		return nil, fmt.Errorf("delivery.TestMessage: %w", err)
	}
	if !ValidTestID(testID) {
		return nil, fmt.Errorf("delivery.TestMessage: %w: the ID of a test is %d bytes in lower-case hexadecimal", domain.ErrInvalidArgument, TestIDBytes)
	}
	body, err := json.Marshal(testEvent{
		Service: TestService, Event: TestEventName, Time: at.UTC().Format(time.RFC3339Nano), Target: target, TestID: testID,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery.TestMessage: %w", err)
	}
	return body, nil
}
