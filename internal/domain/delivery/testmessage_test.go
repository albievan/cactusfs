package delivery_test

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
)

// testMessageGolden is the body of the test message of ADR-0056 as it is
// pinned: a receiver may read it, so other bytes are a change of contract.
//
//go:embed testdata/testmessage.golden.json
var testMessageGolden []byte

// TestTheTestMessageIsPinned: the body of the message of a test is the bytes
// of testdata/testmessage.golden.json - the shape of S3's s3:TestEvent, the
// fields of TargetTestEvent in api/asyncapi/events.yaml, in their order -
// and holds nothing but its five fields.
func TestTheTestMessageIsPinned(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 24, 10, 30, 0, 125000000, time.FixedZone("SAST", 2*60*60))
	body, err := delivery.TestMessage("hook", "0123456789abcdef0123456789abcdef", at)
	if err != nil {
		t.Fatal(err)
	}
	want := testMessageGolden
	if !bytes.Equal(body, bytes.TrimSpace(want)) {
		t.Errorf("the test message is\n%s\nthe golden file says\n%s", body, want)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil || len(fields) != 5 {
		t.Errorf("the test message has the fields %v, %v", fields, err)
	}
}

func TestTestMessageRefuses(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 24, 10, 30, 0, 0, time.UTC)
	for name, tt := range map[string]struct{ target, id string }{
		"a name that is no target's":      {"Hook!", "0123456789abcdef0123456789abcdef"},
		"no name":                         {"", "0123456789abcdef0123456789abcdef"},
		"an ID in upper case":             {"hook", "0123456789ABCDEF0123456789ABCDEF"},
		"an ID that is short":             {"hook", "0123456789abcdef"},
		"an ID that is long":              {"hook", "0123456789abcdef0123456789abcdef00"},
		"an ID that is not hexadecimal":   {"hook", "0123456789abcdef0123456789abcdeg"},
		"an ID that would break the JSON": {"hook", `0123456789abcdef0123456789abcd"}`},
	} {
		if _, err := delivery.TestMessage(tt.target, tt.id, at); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTestIDs(t *testing.T) {
	t.Parallel()
	random := bytes.Repeat([]byte{0xab}, delivery.TestIDBytes)
	id, err := delivery.NewTestID(random)
	if err != nil || id != strings.Repeat("ab", delivery.TestIDBytes) || !delivery.ValidTestID(id) {
		t.Errorf("NewTestID = %q, %v", id, err)
	}
	if got := delivery.TestEventID(id); got != "test-"+id {
		t.Errorf("TestEventID = %q", got)
	}
	for _, n := range []int{0, delivery.TestIDBytes - 1, delivery.TestIDBytes + 1} {
		if _, err := delivery.NewTestID(make([]byte, n)); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("NewTestID of %d bytes: %v", n, err)
		}
	}
}

// FuzzTestMessage: a message is made only of a valid name and ID, is valid
// JSON of exactly its five fields, and says them back as they were given.
func FuzzTestMessage(f *testing.F) {
	f.Add("hook", "0123456789abcdef0123456789abcdef", int64(0))
	f.Add("a", "ffffffffffffffffffffffffffffffff", int64(1e18))
	f.Add("bad name", "x", int64(-1))
	f.Fuzz(func(t *testing.T, target, id string, nanos int64) {
		at := time.Unix(0, nanos)
		body, err := delivery.TestMessage(target, id, at)
		valid := delivery.ValidateTargetName(target) == nil && delivery.ValidTestID(id)
		if (err == nil) != valid {
			t.Fatalf("TestMessage(%q, %q) = %v, valid %v", target, id, err, valid)
		}
		if err != nil {
			return
		}
		var got map[string]string
		if err := json.Unmarshal(body, &got); err != nil || len(got) != 5 {
			t.Fatalf("%s: %v", body, err)
		}
		if got["Target"] != target || got["TestId"] != id || got["Event"] != delivery.TestEventName || got["Service"] != delivery.TestService {
			t.Fatalf("the message says %v", got)
		}
		if when, err := time.Parse(time.RFC3339Nano, got["Time"]); err != nil || !when.Equal(at) {
			t.Fatalf("Time %q, %v", got["Time"], err)
		}
	})
}
