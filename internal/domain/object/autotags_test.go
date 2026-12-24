package object_test

import (
	"errors"
	"maps"
	"net/netip"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

func TestAutomaticTagKeys(t *testing.T) {
	t.Parallel()
	want := []string{"original_filepath", "original_clientuploadip", "filetype"}
	got := object.AutomaticTagKeys()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AutomaticTagKeys() = %v, want %v", got, want)
	}
	for _, key := range got {
		if err := object.ValidateTagKey(key); err != nil {
			t.Errorf("%q is no tag key: %v", key, err)
		}
	}
}

func TestIsAutomaticTag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		key  string
		want bool
	}{
		{"original_filepath", true},
		{"Original_FilePath", true},
		{"ORIGINAL_CLIENTUPLOADIP", true},
		{"filetype", true},
		{"FileType", true},
		{"original_filename", false},
		{"original_clienuploadip", false},
		{"filetype ", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := object.IsAutomaticTag(tt.key); got != tt.want {
			t.Errorf("IsAutomaticTag(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}

func TestRefuseAutomaticTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		tags map[string]string
		ok   bool
	}{
		{"none", nil, true},
		{"own", map[string]string{"project": "apollo", "original_filename": "a.txt"}, true},
		{"filetype", map[string]string{"project": "apollo", "filetype": "pdf"}, false},
		{"any case", map[string]string{"FILETYPE": "pdf"}, false},
		{"address", map[string]string{"original_clientuploadip": "10.0.0.1"}, false},
		{"path", map[string]string{"Original_Filepath": "a/b"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := object.RefuseAutomaticTags(tt.tags)
			if (err == nil) != tt.ok {
				t.Fatalf("RefuseAutomaticTags = %v, want ok %v", err, tt.ok)
			}
			if err != nil {
				if !errors.Is(err, domain.ErrInvalidTag) || !strings.Contains(err.Error(), "set by the store") {
					t.Errorf("error %v: want an ErrInvalidTag that says the store sets it", err)
				}
				for _, value := range tt.tags {
					if value != "" && strings.Contains(err.Error(), value) {
						t.Errorf("error %v names the value %q", err, value)
					}
				}
			}
		})
	}
}

func TestRefuseAutomaticChanges(t *testing.T) {
	t.Parallel()
	had := map[string]string{"filetype": "image", "original_filepath": "a/b.png", "team": "web"}
	tests := []struct {
		name    string
		given   map[string]string
		ok      bool
		dropped map[string]string
	}{
		{"own only", map[string]string{"team": "ops"}, true, map[string]string{"team": "ops"}},
		{"unchanged echo", map[string]string{"team": "ops", "filetype": "image", "original_filepath": "a/b.png"}, true, map[string]string{"team": "ops"}},
		{"changed value", map[string]string{"filetype": "pdf"}, false, map[string]string{"filetype": "pdf"}},
		{"added", map[string]string{"original_clientuploadip": "10.0.0.1"}, false, map[string]string{"original_clientuploadip": "10.0.0.1"}},
		{"other case", map[string]string{"FileType": "image"}, false, map[string]string{"FileType": "image"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := object.RefuseAutomaticChanges(tt.given, had)
			if (err == nil) != tt.ok {
				t.Fatalf("RefuseAutomaticChanges = %v, want ok %v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, domain.ErrInvalidTag) {
				t.Errorf("error %v, want ErrInvalidTag", err)
			}
			before := maps.Clone(tt.given)
			if got := object.DropUnchangedAutomatic(tt.given, had); !maps.Equal(got, tt.dropped) {
				t.Errorf("DropUnchangedAutomatic = %v, want %v", got, tt.dropped)
			}
			if !maps.Equal(before, tt.given) {
				t.Errorf("DropUnchangedAutomatic changed its argument: %v", tt.given)
			}
		})
	}
	if err := object.RefuseAutomaticChanges(map[string]string{"filetype": "image"}, nil); err == nil {
		t.Error("an automatic tag beside no version was let through")
	}
}

func TestAutomaticTagsOf(t *testing.T) {
	t.Parallel()
	if got := object.AutomaticTagsOf(map[string]string{"a": "b"}); got != nil {
		t.Errorf("AutomaticTagsOf(no automatic) = %v, want nil", got)
	}
	got := object.AutomaticTagsOf(map[string]string{"a": "b", "filetype": "pdf", "FileType": "x", "original_filepath": "p"})
	if len(got) != 3 || got["filetype"] != "pdf" || got["FileType"] != "x" || got["original_filepath"] != "p" {
		t.Errorf("AutomaticTagsOf = %v", got)
	}
}

func TestCheckTagRoom(t *testing.T) {
	t.Parallel()
	tests := []struct {
		own, automatic int
		ok             bool
		words          string
	}{
		{0, 0, true, ""},
		{7, 3, true, ""},
		{10, 0, true, ""},
		{8, 3, false, "at most 7 of your own: 3 are set by the store"},
		{9, 2, false, "at most 8 of your own: 2 are set by the store"},
		{11, 0, false, "more than 10 tags"},
	}
	for _, tt := range tests {
		err := object.CheckTagRoom(tt.own, tt.automatic)
		if (err == nil) != tt.ok {
			t.Errorf("CheckTagRoom(%d, %d) = %v, want ok %v", tt.own, tt.automatic, err, tt.ok)
			continue
		}
		if err != nil && (!errors.Is(err, domain.ErrInvalidTag) || !strings.Contains(err.Error(), tt.words)) {
			t.Errorf("CheckTagRoom(%d, %d) = %v, want an ErrInvalidTag saying %q", tt.own, tt.automatic, err, tt.words)
		}
	}
}

func TestOriginalPathTag(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 300) + "/report.pdf"
	tests := []struct {
		name, path, want string
		ok               bool
	}{
		{"empty", "", "", false},
		{"name", "report.pdf", "report.pdf", true},
		{"relative", "Holiday/2026/beach.jpg", "Holiday/2026/beach.jpg", true},
		{"windows", `C:\Users\Ann\My Files\a.txt`, "C:/Users/Ann/My Files/a.txt", true},
		{"unix", "/home/ann/a+b=c@d.txt", "/home/ann/a+b=c@d.txt", true},
		{"forbidden", "a#b?c*d|e<f>.txt", "a_b_c_d_e_f_.txt", true},
		{"control", "a\tb\nc\x00d", "a_b_c_d", true},
		{"not utf-8", "a\xffb", "a_b", true},
		{"unicode", "Données/日本語.txt", "Données/日本語.txt", true},
		{"long", long, ".../" + long[len(long)-252:], true},
		{"exactly 256", strings.Repeat("é", 256), strings.Repeat("é", 256), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := object.OriginalPathTag(tt.path)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("OriginalPathTag(%q) = %q, %v; want %q, %v", tt.path, got, ok, tt.want, tt.ok)
			}
			if ok {
				if err := object.ValidateTagValue(got); err != nil {
					t.Errorf("%q is no tag value: %v", got, err)
				}
			}
		})
	}
}

// FuzzOriginalPathTag holds OriginalPathTag to its promises: its value is
// always one a tag may hold, of at most 256 characters, and ends with the
// end of the path as it was sanitized.
func FuzzOriginalPathTag(f *testing.F) {
	for _, seed := range []string{"", "a.txt", `C:\x\y.doc`, "a\x00b", strings.Repeat("ü/", 200), "\xff\xfe", "a#b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, path string) {
		got, ok := object.OriginalPathTag(path)
		if ok != (path != "") {
			t.Fatalf("OriginalPathTag(%q) ok = %v", path, ok)
		}
		if !ok {
			return
		}
		if err := object.ValidateTagValue(got); err != nil {
			t.Fatalf("OriginalPathTag(%q) = %q, no tag value: %v", path, got, err)
		}
		if n := utf8.RuneCountInString(got); n > 256 {
			t.Fatalf("OriginalPathTag(%q) has %d characters", path, n)
		}
		// The whole path, sanitized, with at most a cut at its front.
		full := sanitized(path)
		if utf8.RuneCountInString(full) <= 256 {
			if got != full {
				t.Fatalf("OriginalPathTag(%q) = %q, want %q", path, got, full)
			}
			return
		}
		if !strings.HasPrefix(got, ".../") || !strings.HasSuffix(full, strings.TrimPrefix(got, ".../")) {
			t.Fatalf("OriginalPathTag(%q) = %q, not the end of %q", path, got, full)
		}
	})
}

// sanitized is the path as OriginalPathTag sanitizes it, before a cut: in
// the test's own words, a character at a time.
func sanitized(path string) string {
	var b strings.Builder
	for _, r := range path {
		switch {
		case r == '\\':
			b.WriteByte('/')
		case r != utf8.RuneError && object.ValidateTagValue(string(r)) == nil:
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func TestClientIPTag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		addr netip.Addr
		want string
		ok   bool
	}{
		{"unknown", netip.Addr{}, "", false},
		{"ipv4", netip.MustParseAddr("192.0.2.7"), "192.0.2.7", true},
		{"ipv6", netip.MustParseAddr("2001:DB8:0:0:0:0:0:1"), "2001:db8::1", true},
		{"mapped", netip.MustParseAddr("::ffff:192.0.2.7"), "192.0.2.7", true},
		{"zone", netip.MustParseAddr("fe80::1%eth0"), "fe80::1", true},
		{"loopback", netip.MustParseAddr("::1"), "::1", true},
	}
	for _, tt := range tests {
		got, ok := object.ClientIPTag(tt.addr)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: ClientIPTag = %q, %v; want %q, %v", tt.name, got, ok, tt.want, tt.ok)
		}
		if ok {
			if err := object.ValidateTagValue(got); err != nil {
				t.Errorf("%s: %q is no tag value: %v", tt.name, got, err)
			}
		}
	}
}
