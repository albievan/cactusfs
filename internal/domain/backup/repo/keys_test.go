package repo_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

// counter is deterministic entropy for golden vectors and tests: 0, 1,
// 2, ... wrapping at 256. Never use it outside tests.
type counter struct{ next byte }

func (c *counter) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = c.next
		c.next++
	}
	return len(p), nil
}

// failing entropy fails.
type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

const repoID = "000102030405060708090a0b0c0d0e0f"

func seq(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = start + byte(i)
	}
	return b
}

func testKeys(t testing.TB) repo.Keys {
	t.Helper()
	k, err := repo.DeriveKeys(seq(0, 32), repoID)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestDeriveKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		master []byte
		id     string
		ok     bool
	}{
		{"good", seq(0, 32), repoID, true},
		{"a short key", seq(0, 31), repoID, false},
		{"a long key", seq(0, 33), repoID, false},
		{"a short ID", seq(0, 32), "0001", false},
		{"an uppercase ID", seq(0, 32), strings.ToUpper("0a0102030405060708090a0b0c0d0e0f"), false},
		{"not hex", seq(0, 32), strings.Repeat("zz", 16), false},
	}
	for _, tt := range tests {
		k, err := repo.DeriveKeys(tt.master, tt.id)
		if (err == nil) != tt.ok {
			t.Errorf("%s: DeriveKeys = %v", tt.name, err)
		}
		if err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: %v is not ErrInvalidArgument", tt.name, err)
		}
		if err == nil && k.RepoID() != tt.id {
			t.Errorf("%s: RepoID = %s", tt.name, k.RepoID())
		}
	}
	a, b := testKeys(t), testKeys(t)
	if a.ChunkID([]byte("x")) != b.ChunkID([]byte("x")) || a.ChunkID([]byte("x")) == a.ChunkID([]byte("y")) {
		t.Error("ChunkID is not a function of the plaintext")
	}
	other, _ := repo.DeriveKeys(seq(0, 32), "ff0102030405060708090a0b0c0d0e0f")
	if other.ChunkID([]byte("x")) == a.ChunkID([]byte("x")) {
		t.Error("two repositories of one master key name chunks alike")
	}
	otherMaster, _ := repo.DeriveKeys(seq(1, 32), repoID)
	if otherMaster.ChunkID([]byte("x")) == a.ChunkID([]byte("x")) {
		t.Error("two master keys name chunks alike")
	}
}

func TestDerivedKeysAreDistinct(t *testing.T) {
	t.Parallel()
	a := testKeys(t)
	b, err := repo.DeriveKeys(seq(0, 32), "ff0102030405060708090a0b0c0d0e0f")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[[32]byte]string{}
	for i, k := range append(a.AllForTest(), b.AllForTest()...) {
		if k == ([32]byte{}) {
			t.Errorf("key %d is zero", i)
		}
		if other, ok := seen[k]; ok {
			t.Errorf("key %d equals %s", i, other)
		}
		seen[k] = fmt.Sprint(i)
	}
	if len(seen) != 16 {
		t.Errorf("%d distinct keys of 16", len(seen))
	}
}

func TestZeroKeysDoNothing(t *testing.T) {
	t.Parallel()
	var zero repo.Keys
	if _, err := zero.Seal(repo.ClassChunk, repo.ID{}, []byte("x"), &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("Seal = %v", err)
	}
	sealed, _ := testKeys(t).Seal(repo.ClassChunk, repo.ID{}, []byte("x"), &counter{})
	if _, err := zero.Open(repo.ClassChunk, repo.ID{}, sealed); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("Open = %v", err)
	}
	if !zero.ChunkID([]byte("x")).IsZero() || !zero.PageID([]byte("x")).IsZero() ||
		!zero.ListID([]byte("x")).IsZero() || !zero.ConfigID([]byte("x")).IsZero() {
		t.Error("zero keys name a plaintext")
	}
	if _, err := zero.Paginate(catalogue(3)); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("Paginate = %v", err)
	}
	if _, err := zero.EncodeManifest(repo.Manifest{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("EncodeManifest = %v", err)
	}
	if _, err := zero.DecodeManifest(make([]byte, 64)); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("DecodeManifest = %v", err)
	}
	if _, err := zero.NewHeader("data", at); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("NewHeader = %v", err)
	}
	if err := zero.Verify(repo.Header{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("Verify = %v", err)
	}
}

func TestKeysAreNeverPrinted(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	type holder struct{ Keys repo.Keys }
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("keys", "k", k, "h", holder{k})
	for _, s := range []string{
		fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s %x %q", k, k, k, k, k, k), fmt.Sprintf("%+v", holder{k}),
		k.String(), k.GoString(), logged.String(),
	} {
		if strings.Contains(s, "0x") || strings.ContainsAny(s, "{[") && !strings.Contains(s, "[redacted]") {
			t.Errorf("printed: %s", s)
		}
	}
}

func TestRandomValues(t *testing.T) {
	t.Parallel()
	if m, err := repo.NewMasterKey(&counter{}); err != nil || len(m) != repo.MasterKeySize {
		t.Errorf("NewMasterKey = %x, %v", m, err)
	}
	if r, err := repo.NewRecoveryKey(&counter{}); err != nil || len(r) != repo.RecoveryKeySize {
		t.Errorf("NewRecoveryKey = %x, %v", r, err)
	}
	if id, err := repo.NewRepoID(&counter{}); err != nil || id != repoID {
		t.Errorf("NewRepoID = %s, %v", id, err)
	}
	if _, err := repo.NewMasterKey(failing{}); err == nil {
		t.Error("NewMasterKey without entropy")
	}
	if _, err := repo.NewRepoID(failing{}); err == nil {
		t.Error("NewRepoID without entropy")
	}
}

func TestRecoveryKeyText(t *testing.T) {
	t.Parallel()
	key := seq(0x20, 32)
	text, err := repo.FormatRecoveryKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "CFSRK1-") {
		t.Fatalf("text %q", text)
	}
	for _, typed := range []string{
		text, strings.ToLower(text), " " + text + "\n",
		"CFSRK1-" + strings.ReplaceAll(strings.TrimPrefix(text, "CFSRK1-"), "-", " "),
		"CFSRK1-" + strings.ReplaceAll(strings.TrimPrefix(text, "CFSRK1-"), "-", ""),
	} {
		got, err := repo.ParseRecoveryKey(typed)
		if err != nil || !bytes.Equal(got, key) {
			t.Errorf("ParseRecoveryKey(%q) = %x, %v", typed, got, err)
		}
	}
	// One character changed anywhere is caught by the checksum or the
	// decoding, never taken as another key.
	body := strings.TrimPrefix(text, "CFSRK1-")
	for i := range len(body) {
		if body[i] == '-' {
			continue
		}
		c := byte('A')
		if body[i] == 'A' {
			c = 'B'
		}
		typo := "CFSRK1-" + body[:i] + string(c) + body[i+1:]
		if got, err := repo.ParseRecoveryKey(typo); err == nil {
			t.Fatalf("a typo at %d was taken as %x", i, got)
		}
	}
	for _, bad := range []string{"", "CFSRK2-AAAA", "CFSRK1-", "CFSRK1-!!!!", text[:len(text)-3]} {
		if _, err := repo.ParseRecoveryKey(bad); err == nil {
			t.Errorf("ParseRecoveryKey(%q) succeeded", bad)
		} else if strings.Contains(err.Error(), body) {
			t.Errorf("the error repeats the key: %v", err)
		}
	}
	if _, err := repo.FormatRecoveryKey(seq(0, 31)); err == nil {
		t.Error("a short recovery key formatted")
	}
}

func TestID(t *testing.T) {
	t.Parallel()
	var id repo.ID
	if !id.IsZero() {
		t.Error("zero")
	}
	id[0] = 0xab
	parsed, err := repo.ParseID(id.String())
	if err != nil || parsed != id || id.IsZero() {
		t.Errorf("ParseID = %v, %v", parsed, err)
	}
	for _, bad := range []string{"", "ab", strings.ToUpper(id.String()), strings.Repeat("g", 64)} {
		if _, err := repo.ParseID(bad); err == nil {
			t.Errorf("ParseID(%q)", bad)
		}
	}
}
