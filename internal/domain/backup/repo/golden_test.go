package repo_test

import (
	"bytes"
	"embed"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

// goldenFiles pin format 1 byte for byte, from a fixed master key, repository
// ID and entropy (testdata/format-v1.golden.json). A change that makes this
// release write other bytes for the same inputs is a new format: it needs a
// new FormatVersion, an ADR and a migration (ADR-0058 item 4).
//
//go:embed testdata/format-v1.golden.json
var goldenFiles embed.FS

// vectors are the values pinned.
type vectors struct {
	RepoID        string `json:"repo_id"`
	Master        string `json:"master"`
	ChunkID       string `json:"chunk_id_of_cactusfs"`
	SealedChunk   string `json:"sealed_chunk"`
	PageID        string `json:"page_id"`
	PagePlaintext string `json:"page_plaintext"`
	ConfigID      string `json:"config_id"`
	SealedConfig  string `json:"sealed_config"`
	Manifest      string `json:"manifest_plaintext"`
	ManifestHash  string `json:"sealed_manifest_hash"`
	RecoveryKey   string `json:"recovery_key"`
	Header        string `json:"header"`
}

func computeVectors(t *testing.T) vectors {
	t.Helper()
	k := testKeys(t)
	v := vectors{RepoID: repoID, Master: hex.EncodeToString(seq(0, 32))}
	v.ChunkID = k.ChunkID([]byte("cactusfs")).String()
	sealed, _, err := k.SealChunk([]byte("golden chunk"), &counter{})
	if err != nil {
		t.Fatal(err)
	}
	v.SealedChunk = hex.EncodeToString(sealed)
	page, err := repo.EncodePage([]repo.Entry{
		bucketEntry("photos"),
		version("photos", "a.jpg", 5),
		{Kind: repo.EntryVersion, Bucket: "photos", Key: "b.jpg", VersionID: "v2", DeleteMarker: true, Latest: true, ModifiedAt: at},
	})
	if err != nil {
		t.Fatal(err)
	}
	v.PagePlaintext, v.PageID = hex.EncodeToString(page), k.PageID(page).String()
	sealedConfig, ref, err := k.SealConfig(repo.ConfigDocument{Section: backup.SectionIAM, Name: "user/alice", Schema: 1, Body: []byte(`{}`)}, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	v.ConfigID, v.SealedConfig = ref.ID.String(), hex.EncodeToString(sealedConfig)
	m := configManifest(k)
	m.Configs = []repo.ConfigRef{ref}
	plain, err := k.EncodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	v.Manifest = hex.EncodeToString(plain)
	_, hash, err := k.SealManifest(m, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	v.ManifestHash = hash.String()
	if v.RecoveryKey, err = repo.FormatRecoveryKey(seq(0x20, 32)); err != nil {
		t.Fatal(err)
	}
	_, _, _, deployment, recovery := slots(t)
	h, err := k.NewHeader(backup.PurposeConfig, at, deployment, recovery)
	if err != nil {
		t.Fatal(err)
	}
	header, err := repo.EncodeHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	v.Header = string(header)
	return v
}

func TestGoldenVectors(t *testing.T) {
	t.Parallel()
	got := computeVectors(t)
	content, err := goldenFiles.ReadFile("testdata/format-v1.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want vectors
	if err := json.Unmarshal(content, &want); err != nil {
		t.Fatal(err)
	}
	if got != want {
		out, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("format 1 no longer writes its golden bytes; this release computes:\n%s", out)
	}
	// And the pinned bytes still read.
	k := testKeys(t)
	sealed, _ := hex.DecodeString(want.SealedChunk)
	chunkID := k.ChunkID([]byte("golden chunk"))
	if plain, err := k.Open(repo.ClassChunk, chunkID, sealed); err != nil || !bytes.Equal(plain, []byte("golden chunk")) {
		t.Errorf("the golden chunk does not open: %v", err)
	}
	page, _ := hex.DecodeString(want.PagePlaintext)
	if entries, err := repo.DecodePage(page); err != nil || len(entries) != 3 {
		t.Errorf("the golden page does not decode: %v", err)
	}
	manifest, _ := hex.DecodeString(want.Manifest)
	if m, err := k.DecodeManifest(manifest); err != nil || m.AuditSequence != 42 {
		t.Errorf("the golden manifest does not decode: %v", err)
	}
	h, err := repo.DecodeHeader([]byte(want.Header))
	if err != nil || k.Verify(h) != nil {
		t.Fatalf("the golden header: %v", err)
	}
	s, _ := h.Slot(repo.SlotRecovery)
	key, err := repo.ParseRecoveryKey(want.RecoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	if master, err := s.OpenRecovery(key, repoID); err != nil || !bytes.Equal(master, seq(0, 32)) {
		t.Errorf("the golden recovery slot does not open: %v", err)
	}
}
