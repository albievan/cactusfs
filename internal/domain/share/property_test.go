package share

import (
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// splitMix64 is a seeded source of the property tests' samples (gosec
// refuses math/rand).
type splitMix64 uint64

func (s *splitMix64) next() uint64 {
	*s += 0x9e3779b97f4a7c15
	z := uint64(*s)
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb
	return z ^ z>>31
}

// intn is a number from 0 to n-1, for an n of at most 65536.
func (s *splitMix64) intn(n int) int {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], s.next())
	return int(binary.BigEndian.Uint16(b[:2])) % n
}

// TestPropertyAtMostOneDownload: two nodes serve one share. Each step of a
// random sequence - one node claims with a ticket of its own, renews,
// completes, a wrong password is given, the sweeper expires, the time moves
// on - is applied in one log order to the one replicated share, as the
// store applies its entries. Whatever the sequence: at most one download
// completes, only by the ticket holding the claim, never two claims hold at
// once, and a final share never changes again.
func TestPropertyAtMostOneDownload(t *testing.T) {
	t.Parallel()
	for seed := range uint64(2000) {
		rng := splitMix64(seed)
		s, err := packed().Sent(t0, time.Duration(5+rng.intn(60))*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := t0
		completions := 0
		tickets := [2]string{}
		for step := range 60 {
			node := rng.intn(2)
			before := s
			var next Share
			var err error
			switch op := rng.intn(7); op {
			case 0, 1:
				ticket := fmt.Sprintf("n%d-%d", node, step)
				next, err = s.Claim(now, ticket, ClaimLease)
				if err == nil {
					tickets[node] = ticket
				}
			case 2:
				next, err = s.Renew(now, tickets[node], RenewLease, false)
			case 3:
				next, err = s.Complete(now, tickets[node], ip)
				if err == nil {
					completions++
					if before.Lease.TicketHash != tickets[node] {
						t.Fatalf("seed %d: a download completed by a ticket that did not hold the claim", seed)
					}
				}
			case 4:
				next, err = s.FailOTP(now)
			case 5:
				next, err = s.Expire(now)
			case 6:
				now = now.Add(time.Duration(rng.intn(150)) * time.Second)
				continue
			}
			if err != nil {
				if !errors.Is(err, domain.ErrShareGone) && !errors.Is(err, domain.ErrShareClaimed) &&
					!errors.Is(err, ErrNotDue) && !errors.Is(err, domain.ErrInvalidArgument) {
					t.Fatalf("seed %d: an unexpected refusal %v", seed, err)
				}
				continue
			}
			if before.Status.Final() {
				t.Fatalf("seed %d: the final status %s changed to %s", seed, before.Status, next.Status)
			}
			if before.Claimed(now) && next.Lease.TicketHash != before.Lease.TicketHash && !next.Status.Final() {
				t.Fatalf("seed %d: a claim was taken while another held", seed)
			}
			s = next
		}
		if completions > 1 {
			t.Fatalf("seed %d: %d downloads completed", seed, completions)
		}
		if (completions == 1) != (s.Status == StatusDownloaded) {
			t.Fatalf("seed %d: %d completions and the status %s", seed, completions, s.Status)
		}
	}
}
