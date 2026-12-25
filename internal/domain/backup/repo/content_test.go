package repo_test

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

// TestContentSealing: a content-addressed object seals to the same bytes
// each time, under the ID of its plaintext, opens, and differs by class and
// by repository; a manifest and keys not derived are refused.
func TestContentSealing(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	other, err := repo.DeriveKeys(bytes.Repeat([]byte{9}, repo.MasterKeySize), "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f")
	if err != nil {
		t.Fatal(err)
	}
	plaintext := seq(5, 3*repo.SegmentSize+11)
	for _, tc := range []struct {
		name  string
		class repo.Class
		keys  repo.Keys
		id    func([]byte) repo.ID
		want  error
	}{
		{"chunk", repo.ClassChunk, k, k.ChunkID, nil},
		{"page", repo.ClassPage, k, k.PageID, nil},
		{"list", repo.ClassList, k, k.ListID, nil},
		{"config", repo.ClassConfig, k, k.ConfigID, nil},
		{"manifest", repo.ClassManifest, k, nil, domain.ErrInvalidArgument},
		{"no keys", repo.ClassChunk, repo.Keys{}, nil, domain.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, refA, err := tc.keys.SealContent(tc.class, plaintext)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("SealContent = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				return
			}
			if refA.ID != tc.id(plaintext) {
				t.Error("the Ref does not name the ID of the plaintext")
			}
			b, refB, err := tc.keys.SealContent(tc.class, plaintext)
			if err != nil || !bytes.Equal(a, b) || refA != refB {
				t.Fatalf("a second seal differs: %v", err)
			}
			if got, err := tc.keys.Open(tc.class, refA.ID, a); err != nil || !bytes.Equal(got, plaintext) {
				t.Errorf("Open = %d bytes, %v", len(got), err)
			}
			if err := refA.Check(a); err != nil {
				t.Errorf("Check = %v", err)
			}
			if c, _, err := other.SealContent(tc.class, plaintext); err != nil || bytes.Equal(a, c) {
				t.Errorf("another repository seals the same bytes: %v", err)
			}
		})
	}
	page, _, _ := k.SealContent(repo.ClassPage, plaintext)
	chunk, _, _ := k.SealContent(repo.ClassChunk, plaintext)
	if bytes.Equal(page, chunk) {
		t.Error("two classes seal the same bytes")
	}
}

// FuzzSealContent: what SealContent seals opens to the plaintext under its
// Ref's ID, and no single byte of it can be changed without Open refusing.
func FuzzSealContent(f *testing.F) {
	f.Add([]byte("chunk"), uint8(0), uint16(0), uint8(1))
	f.Add(seq(1, repo.SegmentSize+3), uint8(1), uint16(70), uint8(0x80))
	f.Add([]byte{}, uint8(3), uint16(5), uint8(0xff))
	k := testKeys(f)
	classes := []repo.Class{repo.ClassChunk, repo.ClassPage, repo.ClassList, repo.ClassConfig}
	f.Fuzz(func(t *testing.T, plaintext []byte, c uint8, at uint16, flip uint8) {
		if len(plaintext) > repo.ChunkSize {
			return
		}
		class := classes[int(c)%len(classes)]
		sealed, ref, err := k.SealContent(class, plaintext)
		if err != nil {
			t.Fatal(err)
		}
		got, err := k.Open(class, ref.ID, sealed)
		if err != nil || !bytes.Equal(got, plaintext) {
			t.Fatalf("Open = %v", err)
		}
		if flip == 0 {
			return
		}
		changed := bytes.Clone(sealed)
		changed[int(at)%len(changed)] ^= flip
		if _, err := k.Open(class, ref.ID, changed); err == nil {
			t.Fatalf("a byte changed at %d opened", int(at)%len(changed))
		}
	})
}

// TestContentEntropyByID: the salt and nonce prefix of different IDs never
// agree (property), and are as long as Seal reads.
func TestContentEntropyByID(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	read := func(id repo.ID) []byte {
		r, err := k.ContentEntropyForTest(repo.ClassChunk, id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if got := len(read(repo.ID{})); got != 36 {
		t.Fatalf("entropy of %d bytes, want 36", got)
	}
	if err := quick.Check(func(a, b [32]byte) bool {
		return a == b || !bytes.Equal(read(a), read(b))
	}, nil); err != nil {
		t.Error(err)
	}
}
