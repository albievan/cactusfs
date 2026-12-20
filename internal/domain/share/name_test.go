package share

import (
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// TestArchiveEntryName: the key's last segment, made portable.
func TestArchiveEntryName(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 300)
	for key, want := range map[string]string{
		"report.pdf":                 "report.pdf",
		"2026/q4/report.pdf":         "report.pdf",
		"2026/q4/Report (final).pdf": "Report_final_.pdf",
		"photos/été 2026.jpg":        "t_2026.jpg",
		"photos/.hidden":             "hidden",
		"photos/trailing.":           "trailing",
		"photos/..":                  "file",
		"photos/":                    "file",
		"":                           "file",
		"日本語":                        "file",
		"a/../../etc/passwd":         "passwd",
		`dir\file.txt`:               "dir_file.txt",
		"CON.txt":                    "file-CON.txt",
		"x/nul":                      "file-nul",
		"x/" + long + ".tar.gz":      strings.Repeat("a", MaxEntryNameBytes-len(".gz")) + ".gz",
		"x/" + long:                  strings.Repeat("a", MaxEntryNameBytes),
		"x/" + long + ".averylongextensionindeed": strings.Repeat("a", MaxEntryNameBytes),
		"x/" + strings.Repeat(".", 300) + "a":     "a",
	} {
		got := ArchiveEntryName(key)
		if got != want {
			t.Errorf("ArchiveEntryName(%q) = %q, want %q", key, got, want)
		}
		if ArchiveFileName(key) != got+".zip" {
			t.Errorf("ArchiveFileName(%q) = %q", key, ArchiveFileName(key))
		}
	}
}

// FuzzArchiveEntryName: whatever the key, the entry's name and the
// package's file name are portable, the name is at most
// MaxEntryNameBytes, and a portable last segment that fits is kept as it
// is.
func FuzzArchiveEntryName(f *testing.F) {
	for _, key := range []string{"report.pdf", "a/b/c.txt", "CON", "../..", "é", "a\x00b", strings.Repeat("x.", 200)} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		name := ArchiveEntryName(key)
		if err := bucket.ValidatePortableName(name); err != nil || len(name) > MaxEntryNameBytes {
			t.Fatalf("ArchiveEntryName(%q) = %q: %v", key, name, err)
		}
		if err := bucket.ValidatePortableName(ArchiveFileName(key)); err != nil {
			t.Fatalf("ArchiveFileName(%q) = %q: %v", key, ArchiveFileName(key), err)
		}
		segment := key[strings.LastIndexByte(key, '/')+1:]
		if bucket.ValidatePortableName(segment) == nil && len(segment) <= MaxEntryNameBytes && name != segment {
			t.Fatalf("the portable segment %q became %q", segment, name)
		}
		if ArchiveEntryName(key) != name {
			t.Fatal("ArchiveEntryName is not deterministic")
		}
	})
}
