package share

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// TestValidateNew: a new share and a new code request are recorded only
// as made, with everything a later step needs and nothing a later step
// records.
func TestValidateNew(t *testing.T) {
	t.Parallel()
	fresh := func() Share {
		s := preparing()
		s.CreatedAt, s.BuildBy = time.Time{}, time.Time{}
		return s
	}
	if err := fresh().ValidateNew(); err != nil {
		t.Fatalf("a new share: %v", err)
	}
	for name, change := range map[string]func(*Share){
		"another version":    func(s *Share) { s.Version = 2 },
		"no ID":              func(s *Share) { s.ID = "" },
		"a long ID":          func(s *Share) { s.ID = string(make([]byte, MaxIDBytes+1)) },
		"no sender":          func(s *Share) { s.SenderUser = "" },
		"no destination":     func(s *Share) { s.DestinationEmail = "" },
		"no entry name":      func(s *Share) { s.ArchiveName = "" },
		"no version":         func(s *Share) { s.Object.VersionID = "" },
		"no key":             func(s *Share) { s.Object.Key = "" },
		"no password hash":   func(s *Share) { s.OTPHash = "" },
		"no token hash":      func(s *Share) { s.TokenHash = "" },
		"sent":               func(s *Share) { s.Status = StatusSent },
		"a failure":          func(s *Share) { s.OTPFailures = 1 },
		"a claim":            func(s *Share) { s.Lease = Claim{TicketHash: "x"} },
		"an expiry":          func(s *Share) { s.ExpiresAt = t0 },
		"a download":         func(s *Share) { s.DownloadedAt = t0 },
		"an address":         func(s *Share) { s.RecipientIP = netip.MustParseAddr("192.0.2.1") },
		"a reason":           func(s *Share) { s.VoidReason = "x" },
		"an end":             func(s *Share) { s.EndedAt = t0 },
		"a sending":          func(s *Share) { s.SentAt = t0 },
		"a negative size":    func(s *Share) { s.Size = -1 },
		"a negative package": func(s *Share) { s.ArchiveSize = -1 },
		"no sender's making": func(s *Share) { s.SenderUserCreatedAt = time.Time{} },
		"a time of making":   func(s *Share) { s.CreatedAt = t0 },
		"a build's deadline": func(s *Share) { s.BuildBy = t0 },
		"a package":          func(s *Share) { s.Extent = pack },
		"an encryption":      func(s *Share) { s.Encryption.WrappedKey = []byte{1} },
		"a package's size":   func(s *Share) { s.ArchiveSize = 1 },
	} {
		s := fresh()
		change(&s)
		if err := s.ValidateNew(); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}

	code := CodeRequest{Version: RecordVersion, ID: "c1", User: "alice", Object: ref, CodeHash: "h", RequestedAt: t0, ExpiresAt: t0.Add(time.Minute), State: CodePending}
	if err := code.ValidateNew(); err != nil {
		t.Fatalf("a new code request: %v", err)
	}
	for name, change := range map[string]func(*CodeRequest){
		"another version": func(c *CodeRequest) { c.Version = 0 },
		"no ID":           func(c *CodeRequest) { c.ID = "" },
		"no user":         func(c *CodeRequest) { c.User = "" },
		"no hash":         func(c *CodeRequest) { c.CodeHash = "" },
		"no bucket":       func(c *CodeRequest) { c.Object.Bucket = "" },
		"consumed":        func(c *CodeRequest) { c.State = CodeConsumed },
		"a failure":       func(c *CodeRequest) { c.Failures = 1 },
	} {
		c := code
		change(&c)
		if err := c.ValidateNew(); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
