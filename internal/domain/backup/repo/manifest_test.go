package repo_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

func runID(n int) string { return fmt.Sprintf("%032x", n) }

// count is a test's small positive number as a uint64.
func count(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

func dataManifest(t testing.TB, k repo.Keys, n int, previous repo.ID) repo.Manifest {
	t.Helper()
	pages, err := k.Paginate(catalogue(3000))
	if err != nil {
		t.Fatal(err)
	}
	m := repo.Manifest{
		RepoID: k.RepoID(), Purpose: backup.PurposeData, RunID: runID(n), Sequence: count(n), Previous: previous,
		Cut: 100 * count(n), CutTime: at.Add(time.Duration(n) * time.Hour), CreatedAt: at.Add(time.Duration(n)*time.Hour + time.Minute),
		Plan: "nightly", Buckets: []string{"alpha", "beta"},
		Stats: repo.ManifestStats{Buckets: 2, Versions: 300, Bytes: 1 << 20, Chunks: 200, Pages: uint64(len(pages))},
	}
	for _, p := range pages {
		_, ref, err := k.SealPage(p, &counter{})
		if err != nil {
			t.Fatal(err)
		}
		m.Pages = append(m.Pages, ref)
	}
	return m
}

func configManifest(k repo.Keys) repo.Manifest {
	return repo.Manifest{
		RepoID: k.RepoID(), Purpose: backup.PurposeConfig, RunID: runID(1), Sequence: 1, Cut: 7, CutTime: at, CreatedAt: at,
		Plan: "nightly", AuditSequence: 42, AuditHead: repo.ID{9},
		Configs: []repo.ConfigRef{
			{Ref: repo.Ref{ID: repo.ID{1}, Size: 10}, Section: backup.SectionBuckets, Name: "bucket/photos"},
			{Ref: repo.Ref{ID: repo.ID{2}, Size: 10}, Section: backup.SectionIAM, Name: "group/admins"},
			{Ref: repo.Ref{ID: repo.ID{3}, Size: 10}, Section: backup.SectionIAM, Name: "user/alice"},
		},
	}
}

func TestManifestRoundTrip(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	for _, m := range []repo.Manifest{dataManifest(t, k, 1, repo.ID{}), dataManifest(t, k, 2, repo.ID{7}), configManifest(k)} {
		plain, err := k.EncodeManifest(m)
		if err != nil {
			t.Fatal(err)
		}
		got, err := k.DecodeManifest(plain)
		if err != nil || !reflect.DeepEqual(got, m) {
			t.Fatalf("DecodeManifest = %+v, %v", got, err)
		}
		sealed, hash, err := k.SealManifest(m, &counter{})
		if err != nil || hash != repo.ManifestHash(sealed) {
			t.Fatal(err)
		}
		opened, openedHash, err := k.OpenManifest(m.RunID, sealed)
		if err != nil || openedHash != hash || !reflect.DeepEqual(opened, m) {
			t.Fatalf("OpenManifest = %v", err)
		}
		if _, _, err := k.OpenManifest(runID(99), sealed); !errors.Is(err, repo.ErrCorrupt) {
			t.Errorf("a manifest opened as another run's = %v", err)
		}
	}
}

func TestManifestValidate(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	with := func(m repo.Manifest, change func(*repo.Manifest)) repo.Manifest {
		m.Pages = append([]repo.PageRef(nil), m.Pages...)
		m.Configs = append([]repo.ConfigRef(nil), m.Configs...)
		change(&m)
		return m
	}
	data := dataManifest(t, k, 1, repo.ID{})
	config := configManifest(k)
	tests := []struct {
		name string
		m    repo.Manifest
	}{
		{"another repository", with(data, func(m *repo.Manifest) { m.RepoID = strings.Repeat("ab", 16) })},
		{"a bad repository", with(data, func(m *repo.Manifest) { m.RepoID = "x" })},
		{"no purpose", with(data, func(m *repo.Manifest) { m.Purpose = "" })},
		{"no run", with(data, func(m *repo.Manifest) { m.RunID = "r" })},
		{"sequence 0", with(data, func(m *repo.Manifest) { m.Sequence = 0 })},
		{"the first with a previous", with(data, func(m *repo.Manifest) { m.Previous = repo.ID{1} })},
		{"a later one without", with(data, func(m *repo.Manifest) { m.Sequence = 2 })},
		{"no cut time", with(data, func(m *repo.Manifest) { m.CutTime = time.Time{} })},
		{"no plan", with(data, func(m *repo.Manifest) { m.Plan = "" })},
		{"buckets unsorted", with(data, func(m *repo.Manifest) { m.Buckets = []string{"beta", "alpha"} })},
		{"a bucket twice", with(data, func(m *repo.Manifest) { m.Buckets = []string{"alpha", "alpha"} })},
		{"pages out of order", with(data, func(m *repo.Manifest) { m.Pages[0], m.Pages[1] = m.Pages[1], m.Pages[0] })},
		{"an empty page", with(data, func(m *repo.Manifest) { m.Pages[0].Entries = 0 })},
		{"a data manifest with documents", with(data, func(m *repo.Manifest) { m.Configs = config.Configs })},
		{"a data manifest with an audit head", with(data, func(m *repo.Manifest) { m.AuditSequence = 1 })},
		{"a config manifest with pages", with(config, func(m *repo.Manifest) { m.Pages = data.Pages })},
		{"a config manifest with buckets", with(config, func(m *repo.Manifest) { m.Buckets = []string{"alpha"} })},
		{"documents unsorted", with(config, func(m *repo.Manifest) { m.Configs[1], m.Configs[2] = m.Configs[2], m.Configs[1] })},
		{"a document twice", with(config, func(m *repo.Manifest) { m.Configs[2] = m.Configs[1] })},
		{"a document of no section", with(config, func(m *repo.Manifest) { m.Configs[0].Section = "secrets" })},
	}
	for _, tt := range tests {
		if _, err := k.EncodeManifest(tt.m); !errors.Is(err, repo.ErrInvalid) {
			t.Errorf("%s: EncodeManifest = %v", tt.name, err)
		}
	}
}

// TestTamperedManifestsAreRefused: any flipped byte of a manifest's
// plaintext fails its HMAC; another repository's keys fail it too.
func TestTamperedManifestsAreRefused(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	plain, err := k.EncodeManifest(configManifest(k))
	if err != nil {
		t.Fatal(err)
	}
	for i := range plain {
		b := bytes.Clone(plain)
		b[i] ^= 0x80
		if _, err := k.DecodeManifest(b); !errors.Is(err, repo.ErrCorrupt) {
			t.Fatalf("byte %d flipped: %v", i, err)
		}
	}
	for _, n := range []int{0, 10, len(plain) - 1} {
		if _, err := k.DecodeManifest(plain[:n]); !errors.Is(err, repo.ErrCorrupt) {
			t.Errorf("cut to %d: %v", n, err)
		}
	}
	other, _ := repo.DeriveKeys(seq(5, 32), repoID)
	if _, err := other.DecodeManifest(plain); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("another master key: %v", err)
	}
	if _, err := other.EncodeManifest(configManifest(k)); err != nil {
		t.Errorf("same repository ID, another key: %v", err)
	}
	otherRepo, _ := repo.DeriveKeys(seq(0, 32), "ff0102030405060708090a0b0c0d0e0f")
	if _, err := otherRepo.EncodeManifest(configManifest(k)); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a manifest of another repository encoded: %v", err)
	}
}

func chain(t *testing.T, k repo.Keys, n int) []repo.Link {
	t.Helper()
	var links []repo.Link
	var prev repo.ID
	for i := 1; i <= n; i++ {
		m := dataManifest(t, k, i, prev)
		sealed, hash, err := k.SealManifest(m, &counter{next: byte(i)})
		if err != nil {
			t.Fatal(err)
		}
		opened, h, err := k.OpenManifest(m.RunID, sealed)
		if err != nil || h != hash {
			t.Fatal(err)
		}
		links = append(links, repo.Link{Manifest: opened, Hash: hash})
		prev = hash
	}
	return links
}

func TestVerifyChain(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	links := chain(t, k, 5)
	newest := links[4].Hash
	report, err := repo.VerifyChain(links, newest)
	if err != nil || report.Newest != 5 || report.NewestHash != newest || len(report.Gaps) != 0 {
		t.Fatalf("VerifyChain = %+v, %v", report, err)
	}
	if _, err := repo.VerifyChain(links, repo.ID{}); err != nil {
		t.Errorf("without a record = %v", err)
	}
	// Pruned manifests leave gaps, which are reported, not refused.
	pruned := []repo.Link{links[1], links[3], links[4]}
	report, err = repo.VerifyChain(pruned, newest)
	if err != nil || !reflect.DeepEqual(report.Gaps, []repo.Gap{{After: 0, Before: 2}, {After: 2, Before: 4}}) {
		t.Errorf("a pruned chain = %+v, %v", report, err)
	}
	if r, err := repo.VerifyChain(nil, repo.ID{}); err != nil || r.Newest != 0 {
		t.Errorf("an empty chain = %+v, %v", r, err)
	}
	swappedHash := append([]repo.Link(nil), links...)
	swappedHash[2].Hash = repo.ID{1}
	otherRepoLink := links[1]
	otherRepoLink.Manifest.RepoID = strings.Repeat("cd", 16)
	configLink := links[1]
	configLink.Manifest.Purpose, configLink.Manifest.Pages, configLink.Manifest.Buckets = backup.PurposeConfig, nil, nil
	backInTime := links[1]
	backInTime.Manifest.CutTime = links[0].Manifest.CutTime.Add(-time.Hour)
	sameCut := links[1]
	sameCut.Manifest.Cut = links[0].Manifest.Cut
	invalidLink := links[1]
	invalidLink.Manifest.Plan = ""
	tests := []struct {
		name     string
		links    []repo.Link
		recorded repo.ID
		want     error
	}{
		{"the newest rolled back", links[:4], newest, repo.ErrRolledBack},
		{"all gone", nil, newest, repo.ErrRolledBack},
		{"a link broken", swappedHash, repo.ID{}, repo.ErrCorrupt},
		{"out of sequence", []repo.Link{links[1], links[0]}, repo.ID{}, repo.ErrCorrupt},
		{"twice", []repo.Link{links[0], links[0]}, repo.ID{}, repo.ErrCorrupt},
		{"another repository", []repo.Link{links[0], otherRepoLink}, repo.ID{}, repo.ErrCorrupt},
		{"another purpose", []repo.Link{links[0], configLink}, repo.ID{}, repo.ErrCorrupt},
		{"a cut back in time", []repo.Link{links[0], backInTime}, repo.ID{}, repo.ErrCorrupt},
		{"the same cut", []repo.Link{links[0], sameCut}, repo.ID{}, repo.ErrCorrupt},
		{"an invalid manifest", []repo.Link{links[0], invalidLink}, repo.ID{}, repo.ErrCorrupt},
	}
	for _, tt := range tests {
		if _, err := repo.VerifyChain(tt.links, tt.recorded); !errors.Is(err, tt.want) {
			t.Errorf("%s: VerifyChain = %v, want %v", tt.name, err, tt.want)
		}
	}
	if repo.ManifestObjectID(runID(1)) == repo.ManifestObjectID(runID(2)) {
		t.Error("two runs share a manifest object ID")
	}
}

// FuzzManifest checks that any bytes either fail the manifest's HMAC or
// decoding, or decode to a manifest that encodes to the same bytes. The
// seeds carry valid HMACs, so the fuzzer explores the decoder behind it
// when it keeps them; flipping bytes exercises the refusal.
func FuzzManifest(f *testing.F) {
	k := testKeys(f)
	for _, m := range []repo.Manifest{dataManifest(f, k, 1, repo.ID{}), configManifest(k)} {
		plain, err := k.EncodeManifest(m)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(plain, false)
		f.Add(plain[:len(plain)-32], true)
	}
	f.Fuzz(func(t *testing.T, b []byte, resign bool) {
		if resign {
			// Treat the input as a body and give it a valid HMAC, so the
			// decoder past the HMAC is fuzzed too.
			b = k.SignForTest(b)
		}
		m, err := k.DecodeManifest(b)
		if err != nil {
			return
		}
		again, err := k.EncodeManifest(m)
		if err != nil {
			t.Fatalf("a decoded manifest does not encode: %v", err)
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("not canonical")
		}
	})
}
