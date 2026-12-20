package aeszip

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/ports"
)

// FuzzSealRoundTrip: any body up to 1 MiB under any password the sealer
// takes reads back equal through the reader written from the
// specification; a password it does not take is refused and nothing is
// written.
func FuzzSealRoundTrip(f *testing.F) {
	f.Add([]byte{}, oneTime)
	f.Add([]byte("CactusFS"), "abcdefgh")
	f.Add(bytes.Repeat([]byte{0}, 70_000), "~!@#$%^&*()_+ spaces too")
	f.Add(noise(5000), "short")
	f.Add([]byte("x"), "pässwörd-long")
	f.Fuzz(func(t *testing.T, body []byte, password string) {
		if len(body) > 1<<20 {
			body = body[:1<<20]
		}
		var out bytes.Buffer
		info, err := New(nil).Seal(context.Background(), &out, ports.ArchiveEntry{Name: "fuzz.bin"}, password, bytes.NewReader(body))
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) || validate(ports.ArchiveEntry{Name: "fuzz.bin"}, password) == nil {
				t.Fatalf("Seal refused a password it takes: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("%d bytes written before a refusal", out.Len())
			}
			return
		}
		if info.Size != int64(len(body)) || info.ArchiveSize != int64(out.Len()) {
			t.Fatalf("info %+v for a body of %d and an archive of %d", info, len(body), out.Len())
		}
		got, err := openAE2(out.Bytes(), password)
		if err != nil {
			t.Fatalf("the archive does not open: %v", err)
		}
		if !bytes.Equal(got.body, body) {
			t.Fatal("the body read back differs")
		}
	})
}
