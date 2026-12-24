//go:build integration && !windows

package aeszip

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/test/hubmirror"
)

// toolsImage is Debian's Python image, pinned by digest - the one the
// Dockerfile pins (PYTHON_IMAGE) - into which 7-Zip (`7z`, Debian trixie's
// package 7zip, Igor Pavlov's 7-Zip; `7zz` is bookworm's name for it) and
// libarchive's `bsdtar` (libarchive-tools) are installed
// at the start of the test. They are test tools in a container: nothing of
// them is linked or shipped (open question 27). Pulled through HUB_MIRROR
// when make names one (hubmirror.Ref, PLAN BJ.8).
const toolsImage = "docker.io/library/python:3.13-slim-trixie@sha256:70729b46c69b4f1e97c4822c1af3df53a1476cf5ddc6c087c0c10bc3a5678c2f"

// TestRealToolsOpenTheArchive seals files and has real 7-Zip and bsdtar -
// readers that share no code with the sealer or with the reader of
// reader_test.go - open them with the password, and refuse them with
// another: a text, an incompressible file, an empty one, and one of more
// than 4 GiB, whose sizes are in zip64 fields. 7-Zip's test command checks
// the authentication code; the extracted bytes are compared by SHA-256.
func TestRealToolsOpenTheArchive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	ctr, err := testcontainers.Run(ctx, hubmirror.Ref(toolsImage), testcontainers.WithCmd("sleep", "infinity"))
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start the tools' container: %v", err)
	}
	run := func(t *testing.T, script string) (int, string) {
		t.Helper()
		code, out, err := ctr.Exec(ctx, []string{"bash", "-c", script}, tcexec.Multiplexed())
		if err != nil {
			t.Fatalf("exec %q: %v", script, err)
		}
		text, err := io.ReadAll(out)
		if err != nil {
			t.Fatal(err)
		}
		return code, string(text)
	}
	if code, out := run(t, "apt-get update -qq && apt-get install -y -qq --no-install-recommends 7zip libarchive-tools >/dev/null && command -v 7z bsdtar && 7z i | head -3"); code != 0 {
		t.Fatalf("install 7-Zip and bsdtar: %d\n%s", code, out)
	}

	type sample struct {
		name string
		body func() io.Reader
		size int64
	}
	text := []byte(strings.Repeat("CactusFS seals this file.\n", 4000))
	random := noise(3 << 20)
	samples := []sample{
		{"text.txt", func() io.Reader { return bytes.NewReader(text) }, int64(len(text))},
		{"random.bin", func() io.Reader { return bytes.NewReader(random) }, int64(len(random))},
		{"empty.bin", func() io.Reader { return bytes.NewReader(nil) }, 0},
		{"zip64.bin", func() io.Reader { return io.LimitReader(zeroes{}, 4<<30+4097) }, 4<<30 + 4097},
	}
	for _, s := range samples {
		t.Run(s.name, func(t *testing.T) {
			var archive bytes.Buffer
			digest := sha256.New()
			info, err := New(nil).Seal(ctx, &archive, ports.ArchiveEntry{Name: s.name, Modified: modified}, oneTime, io.TeeReader(s.body(), digest))
			if err != nil {
				t.Fatal(err)
			}
			if info.Size != s.size {
				t.Fatalf("sealed %d bytes, want %d", info.Size, s.size)
			}
			want := hex.EncodeToString(digest.Sum(nil))
			path := "/work/" + s.name + ".zip"
			if err := ctr.CopyToContainer(ctx, archive.Bytes(), path, 0o644); err != nil {
				t.Fatal(err)
			}
			if code, out := run(t, "7z t -p'"+oneTime+"' "+path); code != 0 || !strings.Contains(out, "Everything is Ok") {
				t.Errorf("7-Zip's test: %d\n%s", code, out)
			}
			if code, out := run(t, "7z l -slt "+path); code != 0 || !strings.Contains(out, "AES-256") ||
				!strings.Contains(out, "Path = "+s.name) {
				t.Errorf("7-Zip's listing: %d\n%s", code, out)
			}
			for tool, extract := range map[string]string{
				"7-Zip":  "7z x -so -p'" + oneTime + "' " + path,
				"bsdtar": "bsdtar --passphrase '" + oneTime + "' -xOf " + path,
			} {
				code, out := run(t, "set -o pipefail; "+extract+" | sha256sum | cut -d' ' -f1")
				if code != 0 || strings.TrimSpace(out) != want {
					t.Errorf("%s extracted a file whose SHA-256 is %q (exit %d), want %s", tool, strings.TrimSpace(out), code, want)
				}
			}
			if code, out := run(t, "7z t -p'7K2QD-M9X4P-HB6RT-1VZ8D' "+path); code == 0 {
				t.Errorf("7-Zip opened the archive with a wrong password:\n%s", out)
			}
		})
	}
}
