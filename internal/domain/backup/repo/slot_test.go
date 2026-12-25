package repo_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

func slots(t testing.TB) (master, dataKey, recoveryKey []byte, deployment, recovery repo.Slot) {
	t.Helper()
	master, dataKey, recoveryKey = seq(0, 32), seq(0x40, 32), seq(0x20, 32)
	var err error
	deployment, err = repo.NewDeploymentSlot("vault:backup", dataKey, []byte("wrapped-by-kms"), master, repoID, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err = repo.NewRecoverySlot(recoveryKey, master, repoID, &counter{next: 100})
	if err != nil {
		t.Fatal(err)
	}
	return master, dataKey, recoveryKey, deployment, recovery
}

func TestSlots(t *testing.T) {
	t.Parallel()
	master, dataKey, recoveryKey, deployment, recovery := slots(t)
	if got, err := deployment.OpenDeployment(dataKey, repoID); err != nil || !bytes.Equal(got, master) {
		t.Errorf("OpenDeployment = %x, %v", got, err)
	}
	if got, err := recovery.OpenRecovery(recoveryKey, repoID); err != nil || !bytes.Equal(got, master) {
		t.Errorf("OpenRecovery = %x, %v", got, err)
	}
	tests := []struct {
		name string
		open func() ([]byte, error)
		want error
	}{
		{"a wrong data key", func() ([]byte, error) { return deployment.OpenDeployment(seq(1, 32), repoID) }, repo.ErrWrongKey},
		{"a wrong recovery key", func() ([]byte, error) { return recovery.OpenRecovery(seq(1, 32), repoID) }, repo.ErrWrongKey},
		{"another repository", func() ([]byte, error) { return recovery.OpenRecovery(recoveryKey, strings.Repeat("ab", 16)) }, repo.ErrWrongKey},
		{"a recovery slot as a deployment's", func() ([]byte, error) { return recovery.OpenDeployment(dataKey, repoID) }, repo.ErrInvalid},
		{"a deployment slot as a recovery's", func() ([]byte, error) { return deployment.OpenRecovery(recoveryKey, repoID) }, repo.ErrInvalid},
		{"a short key", func() ([]byte, error) { return deployment.OpenDeployment(seq(0, 16), repoID) }, repo.ErrInvalid},
		{"a short recovery key", func() ([]byte, error) { return recovery.OpenRecovery(seq(0, 16), repoID) }, repo.ErrInvalid},
		{"a changed kind", func() ([]byte, error) {
			s := recovery
			s.Ciphertext = bytes.Clone(s.Ciphertext)
			s.Ciphertext[0] ^= 1
			return s.OpenRecovery(recoveryKey, repoID)
		}, repo.ErrWrongKey},
		{"a bad nonce", func() ([]byte, error) {
			s := deployment
			s.Nonce = s.Nonce[:4]
			return s.OpenDeployment(dataKey, repoID)
		}, repo.ErrCorrupt},
	}
	for _, tt := range tests {
		got, err := tt.open()
		if got != nil || !errors.Is(err, tt.want) {
			t.Errorf("%s: %x, %v; want %v", tt.name, got, err, tt.want)
		}
	}
	if !errors.Is(repo.ErrWrongKey, domain.ErrKeyUnavailable) {
		t.Error("ErrWrongKey is not ErrKeyUnavailable")
	}
	for name, f := range map[string]func() error{
		"no KMS key": func() error {
			_, err := repo.NewDeploymentSlot("", dataKey, []byte("w"), master, repoID, &counter{})
			return err
		},
		"no wrapped key": func() error {
			_, err := repo.NewDeploymentSlot("k", dataKey, nil, master, repoID, &counter{})
			return err
		},
		"a short master": func() error { _, err := repo.NewRecoverySlot(recoveryKey, master[:5], repoID, &counter{}); return err },
		"a bad repository": func() error {
			_, err := repo.NewRecoverySlot(recoveryKey, master, "x", &counter{})
			return err
		},
		"no entropy": func() error { _, err := repo.NewRecoverySlot(recoveryKey, master, repoID, failing{}); return err },
		"a short recovery key": func() error {
			_, err := repo.NewRecoverySlot(seq(0, 3), master, repoID, &counter{})
			return err
		},
	} {
		if f() == nil {
			t.Errorf("%s: a slot was made", name)
		}
	}
	if string(repo.DeploymentAAD(repoID)) != "cactusfs-backup-repo:"+repoID {
		t.Error("DeploymentAAD")
	}
}

func TestHeader(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	_, _, _, deployment, recovery := slots(t)
	h, err := k.NewHeader(backup.PurposeConfig, at, deployment, recovery)
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.EncodeHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.DecodeHeader(b)
	if err != nil || k.Verify(got) != nil || got.Purpose != backup.PurposeConfig {
		t.Fatalf("DecodeHeader = %+v, %v", got, err)
	}
	if s, ok := got.Slot(repo.SlotRecovery); !ok || s.Kind != repo.SlotRecovery {
		t.Error("Slot")
	}
	// A deployment that connects with the recovery key adds its own slot.
	connected := got.WithSlot(deployment)
	if len(connected.Slots) != 2 || k.Verify(connected) != nil {
		t.Errorf("WithSlot = %+v", connected)
	}
	onlyRecovery := got
	onlyRecovery.Slots = []repo.Slot{recovery}
	if _, ok := onlyRecovery.Slot(repo.SlotDeployment); ok {
		t.Error("a missing slot found")
	}
	// The HMAC binds the parameters.
	changed := got
	changed.Purpose = backup.PurposeData
	if err := k.Verify(changed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a changed purpose verified: %v", err)
	}
	other, _ := repo.DeriveKeys(seq(3, 32), repoID)
	if err := other.Verify(got); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("another key verified: %v", err)
	}

	setSlot := func(m map[string]any, i int, key string, value any) {
		list, ok := m["slots"].([]any)
		if !ok || i >= len(list) {
			t.Fatal("no slots in the header")
		}
		slot, ok := list[i].(map[string]any)
		if !ok {
			t.Fatal("a slot is not an object")
		}
		slot[key] = value
	}
	twice := func(m map[string]any) {
		list, ok := m["slots"].([]any)
		if !ok || len(list) < 2 {
			t.Fatal("no slots in the header")
		}
		m["slots"] = []any{list[1], list[1]}
	}
	mutate := func(change func(map[string]any)) []byte {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		change(m)
		out, _ := json.Marshal(m)
		return out
	}
	tests := []struct {
		name string
		b    []byte
		want error
	}{
		{"format 2", mutate(func(m map[string]any) { m["format"] = 2 }), domain.ErrUnsupportedFormat},
		{"an unknown field", mutate(func(m map[string]any) { m["extra"] = 1 }), repo.ErrCorrupt},
		{"another chunk size", mutate(func(m map[string]any) { m["chunk_size"] = 1 << 20 }), repo.ErrCorrupt},
		{"a bad repository", mutate(func(m map[string]any) { m["repo_id"] = "x" }), repo.ErrCorrupt},
		{"no slots", mutate(func(m map[string]any) { m["slots"] = []any{} }), repo.ErrCorrupt},
		{"two slots of a kind", mutate(twice), repo.ErrCorrupt},
		{"a slot of no kind", mutate(func(m map[string]any) { setSlot(m, 0, "kind", "other") }), repo.ErrCorrupt},
		{"a deployment slot with a salt", mutate(func(m map[string]any) { setSlot(m, 0, "salt", "AAAA") }), repo.ErrCorrupt},
		{"a recovery slot with a KMS key", mutate(func(m map[string]any) { setSlot(m, 1, "kms_key_id", "k") }), repo.ErrCorrupt},
		{"a short ciphertext", mutate(func(m map[string]any) { setSlot(m, 1, "ciphertext", "AAAA") }), repo.ErrCorrupt},
		{"a short MAC", mutate(func(m map[string]any) { m["mac"] = "00" }), repo.ErrCorrupt},
		{"bytes after", append(bytes.Clone(b), []byte(" {}")...), repo.ErrCorrupt},
		{"not JSON", []byte("nope"), repo.ErrCorrupt},
		{"too large", bytes.Repeat([]byte(" "), repo.MaxHeaderBytes+1), repo.ErrCorrupt},
	}
	for _, tt := range tests {
		if _, err := repo.DecodeHeader(tt.b); !errors.Is(err, tt.want) {
			t.Errorf("%s: DecodeHeader = %v, want %v", tt.name, err, tt.want)
		}
	}
	if _, err := k.NewHeader(backup.PurposeData, at); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a header without slots = %v", err)
	}
	if _, err := k.NewHeader("", at, recovery); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a header of no purpose = %v", err)
	}
	if _, err := repo.EncodeHeader(repo.Header{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("EncodeHeader of nothing = %v", err)
	}
	if h.CreatedAt != at.Truncate(time.Second) {
		t.Errorf("CreatedAt = %v", h.CreatedAt)
	}
}

// FuzzKeySlot checks that a header of any bytes either is refused or
// decodes to one that encodes and decodes alike, and that no key but the
// right one opens a slot made of fuzzed keys.
func FuzzKeySlot(f *testing.F) {
	k := testKeys(f)
	_, _, _, deployment, recovery := slots(f)
	h, err := k.NewHeader(backup.PurposeData, at, deployment, recovery)
	if err != nil {
		f.Fatal(err)
	}
	b, err := repo.EncodeHeader(h)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b, seq(0x20, 32), seq(0x21, 32))
	f.Add([]byte(`{"format":1}`), seq(0, 32), seq(0, 32))
	f.Fuzz(func(t *testing.T, header, recoveryKey, wrongKey []byte) {
		if got, err := repo.DecodeHeader(header); err == nil {
			again, err := repo.EncodeHeader(got)
			if err != nil {
				t.Fatalf("a decoded header does not encode: %v", err)
			}
			back, err := repo.DecodeHeader(again)
			if err != nil || back.RepoID != got.RepoID || len(back.Slots) != len(got.Slots) || back.MAC != got.MAC {
				t.Fatalf("a header changed on its way round: %v", err)
			}
			for _, s := range got.Slots {
				if m, err := s.OpenRecovery(wrongKey, got.RepoID); err == nil && s.Kind == repo.SlotRecovery && len(m) != repo.MasterKeySize {
					t.Fatal("a slot opened to a master key of the wrong size")
				}
			}
		}
		if len(recoveryKey) != repo.RecoveryKeySize {
			return
		}
		slot, err := repo.NewRecoverySlot(recoveryKey, seq(7, 32), repoID, &counter{})
		if err != nil {
			t.Fatal(err)
		}
		if m, err := slot.OpenRecovery(recoveryKey, repoID); err != nil || !bytes.Equal(m, seq(7, 32)) {
			t.Fatalf("the right key does not open its slot: %v", err)
		}
		if !bytes.Equal(wrongKey, recoveryKey) {
			if _, err := slot.OpenRecovery(wrongKey, repoID); err == nil {
				t.Fatal("another key opened the slot")
			}
		}
	})
}

// TestSlotFingerprint: a slot written again under a new data key or nonce
// has another fingerprint; the same slot, decoded again, the same one.
func TestSlotFingerprint(t *testing.T) {
	t.Parallel()
	master, dataKey, _, deployment, recovery := slots(t)
	again, err := repo.NewDeploymentSlot("vault:backup", dataKey, []byte("wrapped-by-kms"), master, repoID, &counter{next: 50})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(deployment)
	if err != nil {
		t.Fatal(err)
	}
	var decoded repo.Slot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	shifted := deployment
	shifted.KMSKeyID, shifted.WrappedKey = "vault:backu", append([]byte("p"), deployment.WrappedKey...)
	for _, tc := range []struct {
		name string
		a, b repo.Slot
		same bool
	}{
		{"decoded again", deployment, decoded, true},
		{"written again", deployment, again, false},
		{"another kind", deployment, recovery, false},
		{"a byte moved between fields", deployment, shifted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fa, fb := tc.a.Fingerprint(), tc.b.Fingerprint()
			if (fa == fb) != tc.same || len(fa) != 64 {
				t.Errorf("fingerprints %s and %s, same %v", fa, fb, tc.same)
			}
		})
	}
}
