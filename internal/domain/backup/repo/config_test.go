package repo_test

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

func TestConfigDocuments(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	doc := repo.ConfigDocument{Section: backup.SectionIAM, Name: "user/alice", Schema: 3, Body: []byte(`{"groups":["admins"]}`)}
	sealed, ref, err := k.SealConfig(doc, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Section != doc.Section || ref.Name != doc.Name {
		t.Errorf("ref = %+v", ref)
	}
	got, err := k.OpenConfig(ref, sealed)
	if err != nil || !reflect.DeepEqual(got, doc) {
		t.Fatalf("OpenConfig = %+v, %v", got, err)
	}
	// The same document has the same ID; another has another.
	plain := plainOf(t, doc)
	if k.ConfigID(plain) != ref.ID {
		t.Error("ConfigID")
	}
	other := doc
	other.Body = []byte(`{"groups":[]}`)
	_, otherRef, _ := k.SealConfig(other, &counter{})
	if otherRef.ID == ref.ID {
		t.Error("two documents share an ID")
	}
	// A document is never opened as a page of the same ID: the class is
	// bound into the associated data.
	if _, err := k.Open(repo.ClassPage, ref.ID, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a document opened as a page: %v", err)
	}
	renamed := ref
	renamed.Name = "user/mallory"
	if _, err := k.OpenConfig(renamed, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a document opened under another name: %v", err)
	}
	moved := ref
	moved.Section = backup.SectionSettings
	if _, err := k.OpenConfig(moved, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a document opened in another section: %v", err)
	}
	badHash := ref
	badHash.SealedHash[0] ^= 1
	if _, err := k.OpenConfig(badHash, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong hash: %v", err)
	}
	forged, _ := k.Seal(repo.ClassConfig, ref.ID, plainOf(t, other), &counter{})
	forgedRef := repo.ConfigRef{Ref: repo.RefOf(ref.ID, 0, forged), Section: doc.Section, Name: doc.Name}
	if _, err := k.OpenConfig(forgedRef, forged); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a forged document: %v", err)
	}
	if _, _, err := k.SealConfig(repo.ConfigDocument{}, &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("an invalid document sealed: %v", err)
	}
	if _, _, err := k.SealConfig(doc, failing{}); err == nil {
		t.Error("a document sealed without entropy")
	}
}

func plainOf(t *testing.T, d repo.ConfigDocument) []byte {
	t.Helper()
	b, err := repo.EncodeConfig(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConfigDocumentBounds(t *testing.T) {
	t.Parallel()
	good := repo.ConfigDocument{Section: backup.SectionSettings, Name: "uploads", Schema: 1}
	with := func(change func(*repo.ConfigDocument)) repo.ConfigDocument {
		d := good
		change(&d)
		return d
	}
	tests := []struct {
		name string
		d    repo.ConfigDocument
		ok   bool
	}{
		{"good", good, true},
		{"no section", with(func(d *repo.ConfigDocument) { d.Section = "secrets" }), false},
		{"no name", with(func(d *repo.ConfigDocument) { d.Name = "" }), false},
		{"a long name", with(func(d *repo.ConfigDocument) { d.Name = strings.Repeat("n", 1025) }), false},
		{"a control character", with(func(d *repo.ConfigDocument) { d.Name = "a\nb" }), false},
		{"a backslash", with(func(d *repo.ConfigDocument) { d.Name = `a\b` }), false},
		{"schema 0", with(func(d *repo.ConfigDocument) { d.Schema = 0 }), false},
		{"too large", with(func(d *repo.ConfigDocument) { d.Body = make([]byte, repo.MaxPageBytes) }), false},
	}
	for _, tt := range tests {
		if err := tt.d.Validate(); (err == nil) != tt.ok {
			t.Errorf("%s: Validate = %v", tt.name, err)
		}
		if _, err := repo.EncodeConfig(tt.d); (err == nil) != tt.ok {
			t.Errorf("%s: EncodeConfig = %v", tt.name, err)
		}
	}
	plain := plainOf(t, good)
	for name, b := range map[string][]byte{
		"another format": append([]byte{2}, plain[1:]...),
		"bytes after":    append(bytes.Clone(plain), 0),
		"cut short":      plain[:len(plain)-1],
		"no section":     {1, 0, 1, 'n', 1, 0},
	} {
		if _, err := repo.DecodeConfig(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if d, err := repo.DecodeConfig(plain); err != nil || d.Body != nil {
		t.Errorf("DecodeConfig = %+v, %v", d, err)
	}
}

func TestLayout(t *testing.T) {
	t.Parallel()
	id := repo.ID{0xab, 0xcd}
	for _, c := range []repo.Class{repo.ClassChunk, repo.ClassPage, repo.ClassList, repo.ClassConfig, repo.ClassProbe} {
		name, err := repo.ObjectName(c, id)
		if err != nil || !strings.HasSuffix(name, "/ab/"+id.String()) {
			t.Fatalf("ObjectName(%s) = %q, %v", c, name, err)
		}
		class, got, run, err := repo.ParseName(name)
		if err != nil || class != c || got != id || run != "" {
			t.Errorf("ParseName(%q) = %v %v %q %v", name, class, got, run, err)
		}
	}
	if _, err := repo.ObjectName(repo.ClassManifest, id); err == nil {
		t.Error("a manifest named by an ID")
	}
	if _, err := testKeys(t).Seal(repo.ClassProbe, id, []byte("probe"), bytes.NewReader(make([]byte, 64))); err == nil {
		t.Error("a probe sealed")
	}
	name, err := repo.ManifestName(runID(5))
	if err != nil || name != "manifests/"+runID(5) {
		t.Errorf("ManifestName = %q, %v", name, err)
	}
	if class, _, run, err := repo.ParseName(name); err != nil || class != repo.ClassManifest || run != runID(5) {
		t.Errorf("ParseName(%q) = %v %q %v", name, class, run, err)
	}
	if _, err := repo.ManifestName("../x"); err == nil {
		t.Error("a manifest of a bad run named")
	}
	for _, bad := range []string{
		"", "repo.json", "chunks/" + id.String(), "chunks/cd/" + id.String(), "chunks/ab/" + strings.ToUpper(id.String()),
		"other/ab/" + id.String(), "manifests/x", "manifests/" + runID(1) + "/x", "../chunks/ab/" + id.String(),
	} {
		if _, _, _, err := repo.ParseName(bad); err == nil {
			t.Errorf("ParseName(%q) accepted", bad)
		}
	}
}
