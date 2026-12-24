package repo_test

import (
	"bytes"
	"errors"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

func TestSealOpen(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	sizes := []int{0, 1, repo.SegmentSize - 1, repo.SegmentSize, repo.SegmentSize + 1, 3*repo.SegmentSize + 5, repo.ChunkSize}
	for _, class := range []repo.Class{repo.ClassChunk, repo.ClassPage, repo.ClassList, repo.ClassConfig, repo.ClassManifest} {
		for _, size := range sizes {
			if size > repo.MaxPageBytes && (class == repo.ClassPage || class == repo.ClassList || class == repo.ClassConfig) {
				continue
			}
			plaintext := seq(3, size)
			id := k.ChunkID(plaintext)
			sealed, err := k.Seal(class, id, plaintext, &counter{})
			if err != nil {
				t.Fatalf("%s of %d: %v", class, size, err)
			}
			if len(sealed) != repo.HeaderSize+size+16*max(1, (size+repo.SegmentSize-1)/repo.SegmentSize) {
				t.Errorf("%s of %d: %d sealed bytes", class, size, len(sealed))
			}
			got, err := k.Open(class, id, sealed)
			if err != nil || !bytes.Equal(got, plaintext) {
				t.Errorf("%s of %d: Open = %d bytes, %v", class, size, len(got), err)
			}
		}
	}
	// Two seals of one plaintext differ: each has its own salt and key.
	a, _ := k.Seal(repo.ClassChunk, repo.ID{}, []byte("x"), &counter{})
	b, _ := k.Seal(repo.ClassChunk, repo.ID{}, []byte("x"), &counter{next: 7})
	if bytes.Equal(a, b) {
		t.Error("two seals are equal")
	}
}

func TestSealBounds(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	if _, err := k.Seal(repo.ClassChunk, repo.ID{}, make([]byte, repo.ChunkSize+1), &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a chunk too large = %v", err)
	}
	if _, err := k.Seal(repo.ClassPage, repo.ID{}, make([]byte, repo.MaxPageBytes+1), &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a page too large = %v", err)
	}
	if _, err := k.Seal(repo.Class(9), repo.ID{}, nil, &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("no class = %v", err)
	}
	if _, err := k.Open(repo.Class(9), repo.ID{}, nil); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("Open of no class = %v", err)
	}
	if _, err := k.Seal(repo.ClassChunk, repo.ID{}, nil, failing{}); err == nil {
		t.Error("a seal without entropy")
	}
	if repo.Class(9).String() != "class(9)" || repo.ClassManifest.String() != "manifest" {
		t.Error("Class.String")
	}
}

// TestTamperedObjectsDoNotOpen is the property of sealing: a sealed object
// with any byte flipped, cut short anywhere, lengthened, with two segments
// swapped, or opened under another ID, class or repository, does not open,
// and the error is an integrity error.
func TestTamperedObjectsDoNotOpen(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	plaintext := seq(3, 2*repo.SegmentSize+100)
	id := k.ChunkID(plaintext)
	sealed, err := k.Seal(repo.ClassChunk, id, plaintext, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(what string, b []byte, class repo.Class, id repo.ID, keys repo.Keys) {
		t.Helper()
		got, err := keys.Open(class, id, b)
		if err == nil || got != nil {
			t.Fatalf("%s: opened", what)
		}
		if !errors.Is(err, domain.ErrIntegrity) && !errors.Is(err, domain.ErrUnsupportedFormat) {
			t.Fatalf("%s: %v is no integrity error", what, err)
		}
	}
	flip := func(i int) []byte {
		b := bytes.Clone(sealed)
		b[i] ^= 0x01
		return b
	}
	// Every byte of the header, and bytes all through the stream.
	for i := 0; i < len(sealed); i += max(1, i/64) {
		refuse("a flipped byte", flip(i), repo.ClassChunk, id, k)
	}
	refuse("the last byte", flip(len(sealed)-1), repo.ClassChunk, id, k)
	for _, n := range []int{0, 3, repo.HeaderSize - 1, repo.HeaderSize, repo.HeaderSize + 1, repo.HeaderSize + repo.SegmentSize + 16, len(sealed) - 1} {
		refuse("cut short", sealed[:n], repo.ClassChunk, id, k)
	}
	refuse("lengthened", append(bytes.Clone(sealed), 0), repo.ClassChunk, id, k)
	seg := repo.SegmentSize + 16
	swapped := bytes.Clone(sealed)
	copy(swapped[repo.HeaderSize:], sealed[repo.HeaderSize+seg:repo.HeaderSize+2*seg])
	copy(swapped[repo.HeaderSize+seg:], sealed[repo.HeaderSize:repo.HeaderSize+seg])
	refuse("segments swapped", swapped, repo.ClassChunk, id, k)
	other := id
	other[0] ^= 1
	refuse("another ID", sealed, repo.ClassChunk, other, k)
	refuse("another class", sealed, repo.ClassPage, id, k)
	otherRepo, _ := repo.DeriveKeys(seq(0, 32), "ff0102030405060708090a0b0c0d0e0f")
	refuse("another repository", sealed, repo.ClassChunk, id, otherRepo)

	property := func(at uint32, by byte) bool {
		if by == 0 {
			return true
		}
		b := bytes.Clone(sealed)
		b[int(at)%len(b)] ^= by
		got, err := k.Open(repo.ClassChunk, id, b)
		return err != nil && got == nil
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 300}); err != nil {
		t.Error(err)
	}
}

func TestChunks(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	plaintext := []byte("a chunk of an object")
	sealed, ref, err := k.SealChunk(plaintext, &counter{})
	if err != nil || ref.ID != k.ChunkID(plaintext) || int(ref.Size) != len(plaintext) || int(ref.SealedSize) != len(sealed) {
		t.Fatalf("SealChunk = %+v, %v", ref, err)
	}
	if err := ref.Check(sealed); err != nil {
		t.Errorf("Check = %v", err)
	}
	got, err := k.OpenChunk(ref, sealed)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Errorf("OpenChunk = %q, %v", got, err)
	}
	wrongHash := ref
	wrongHash.SealedHash[0] ^= 1
	if _, err := k.OpenChunk(wrongHash, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong hash = %v", err)
	}
	wrongSize := ref
	wrongSize.Size++
	if _, err := k.OpenChunk(wrongSize, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong size = %v", err)
	}
	// A chunk sealed under the ID of other bytes opens, and is refused
	// because its plaintext is not its ID's.
	liar, _ := k.Seal(repo.ClassChunk, k.ChunkID([]byte("other")), plaintext, &counter{})
	liarRef := repo.RefOf(k.ChunkID([]byte("other")), len(plaintext), liar)
	if _, err := k.OpenChunk(liarRef, liar); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a chunk not of its ID = %v", err)
	}
	if _, _, err := k.SealChunk(make([]byte, repo.ChunkSize+1), &counter{}); err == nil {
		t.Error("a chunk too large sealed")
	}
}
