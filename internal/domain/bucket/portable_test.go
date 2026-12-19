package bucket_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

func TestValidatePortableName(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{
		"0231231.jpg":                  true,
		"023123_0007.JPG":              true,
		"a":                            true,
		"a.b.c":                        true,
		"-x":                           true,
		"con_1.txt":                    true,
		"console":                      true,
		"com10":                        true,
		"lpt":                          true,
		strings.Repeat("x", 255):       true,
		strings.Repeat("x", 256):       false,
		"":                             false,
		".":                            false,
		"..":                           false,
		".hidden":                      false,
		"trailing.":                    false,
		"a b":                          false,
		"trailing ":                    false,
		"a/b":                          false,
		`a\b`:                          false,
		"a:b":                          false,
		"a*b":                          false,
		"é.jpg":                        false,
		"a\x00b":                       false,
		"CON":                          false,
		"con.txt":                      false,
		"Nul.tar.gz":                   false,
		"aux":                          false,
		"PRN.jpg":                      false,
		"COM1":                         false,
		"com0.x":                       false,
		"LpT9.png":                     false,
		"0b9e1c4a-55d2-8f3e-9a01.jpeg": true,
	} {
		err := bucket.ValidatePortableName(name)
		if ok && err != nil {
			t.Errorf("ValidatePortableName(%q) = %v", name, err)
		}
		if !ok && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("ValidatePortableName(%q) = %v, want ErrInvalidArgument", name, err)
		}
		if err != nil && strings.Contains(err.Error(), name) && name != "" && name != "." && name != ".." {
			t.Errorf("the error repeats the name: %v", err)
		}
	}
}

func TestValidatePortablePath(t *testing.T) {
	t.Parallel()
	long := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 100)+"/", 11), "/")
	tests := []struct {
		path  string
		depth int
		ok    bool
	}{
		{"photos/023123/023123_0007.jpg", 3, true},
		{"photos/023123/023123_0007.jpg", 2, false},
		{"file.txt", 0, true},
		{"a/b", 0, false},
		{"a/b", 2, true},
		{long, 11, false},
		{long[:1024], 11, true},
		{long[:1023] + "/a", 12, false},
		{strings.Repeat("a/", 10) + "b", 11, true},
		{"", 1, false},
		{"/a", 2, false},
		{"a/", 2, false},
		{"a//b", 3, false},
		{"../a", 2, false},
		{"a/../b", 3, false},
		{"./a", 2, false},
		{"a/CON/b", 3, false},
		{"a/.git/b", 3, false},
		{`a\..\b`, 1, false},
		{"C:/x", 2, false},
	}
	for _, tt := range tests {
		err := bucket.ValidatePortablePath(tt.path, tt.depth)
		if tt.ok && err != nil {
			t.Errorf("ValidatePortablePath(%q, %d) = %v", tt.path, tt.depth, err)
		}
		if !tt.ok && !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("ValidatePortablePath(%q, %d) = %v, want ErrInvalidArgument", tt.path, tt.depth, err)
		}
	}
}

// FuzzPortablePath holds a portable path to what a file system needs of it
// on every platform: segments that are names, none of them "." or "..", no
// separator but '/', nothing a shell or Windows reads otherwise, and no more
// segments than asked.
func FuzzPortablePath(f *testing.F) {
	for _, seed := range []string{"photos/023123/023123_0007.jpg", "../etc/passwd", "a/./b", "CON.txt", "a\\b", "C:x", ".git", "a/b/", "x"} {
		f.Add(seed, 3)
	}
	f.Fuzz(func(t *testing.T, path string, depth int) {
		if bucket.ValidatePortablePath(path, depth) != nil {
			if bucket.ValidatePortableName(path) == nil {
				t.Fatalf("%q is a portable name and no portable path", path)
			}
			return
		}
		if len(path) > bucket.MaxPortablePathBytes {
			t.Fatalf("%q: %d bytes", path, len(path))
		}
		segments := strings.Split(path, "/")
		if len(segments) > max(depth, 1) {
			t.Fatalf("%q: %d segments, at most %d were asked", path, len(segments), depth)
		}
		for _, segment := range segments {
			switch {
			case segment == "", segment == ".", segment == "..":
				t.Fatalf("%q has the segment %q", path, segment)
			case strings.HasPrefix(segment, "."), strings.HasSuffix(segment, "."):
				t.Fatalf("%q has the segment %q", path, segment)
			case strings.ContainsAny(segment, "\\:*?\"<>| \x00"):
				t.Fatalf("%q has the segment %q", path, segment)
			case len(segment) > bucket.MaxPortableNameBytes:
				t.Fatalf("%q has a segment of %d bytes", path, len(segment))
			}
			if err := bucket.ValidatePortableName(segment); err != nil {
				t.Fatalf("%q has the segment %q: %v", path, segment, err)
			}
		}
	})
}
