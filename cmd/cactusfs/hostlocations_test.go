package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// hostLocationsMark is in what the file says that must never reach the log.
const hostLocationsMark = "MARK-host-path-must-not-be-logged"

// TestHostLocations: what the deployment told is read when it changed and
// not otherwise; a file that goes away says nothing; one that cannot be read
// keeps the last answer and is logged once; lines that are none are logged
// by their numbers and never with what they hold (PLAN Goal AI, ADR-0042).
func TestHostLocations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "locations")
	logs := &lockedBuffer{buf: &bytes.Buffer{}}
	logText := func() string {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		return logs.buf.String()
	}
	h := newHostLocations(file, "host-a")
	h.logger = slog.New(slog.NewTextHandler(logs, nil))
	write := func(text string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	if got := h.read(); got != nil {
		t.Fatalf("no file told %v", got)
	}

	write("/var/lib/cactusfs/data1\tk3s-1\t/data/pvc-1\nnot a line "+hostLocationsMark+"\n", start)
	got := h.read()
	if got["/var/lib/cactusfs/data1"] != (cluster.ToldLocation{Server: "k3s-1", Path: "/data/pvc-1"}) || len(got) != 1 {
		t.Fatalf("read = %v", got)
	}
	if log := logText(); !strings.Contains(log, "lines=[2]") || strings.Contains(log, hostLocationsMark) {
		t.Errorf("the log of a skipped line: %s", log)
	}

	// Unchanged: not read again, and not logged again.
	before := logText()
	if again := h.read(); again["/var/lib/cactusfs/data1"].Path != "/data/pvc-1" || logText() != before {
		t.Errorf("an unchanged file read again: %v, log %q", again, logText())
	}

	// Changed: read again.
	write("/var/lib/cactusfs/data1\tk3s-2\t/data/pvc-9\n", start.Add(time.Minute))
	if changed := h.read(); changed["/var/lib/cactusfs/data1"] != (cluster.ToldLocation{Server: "k3s-2", Path: "/data/pvc-9"}) {
		t.Errorf("a changed file = %v", changed)
	}

	// A directory where the file was: not read, logged once.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	if odd := h.read(); odd != nil {
		t.Errorf("a directory told %v", odd)
	}
	_ = h.read()
	if n := strings.Count(logText(), "not a regular file"); n != 1 {
		t.Errorf("a file that is none was logged %d times: %s", n, logText())
	}

	// Gone: nothing told.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if gone := h.read(); gone != nil {
		t.Errorf("a file that went away told %v", gone)
	}
	if strings.Contains(logText(), dir) {
		t.Errorf("the log names the path of the file: %s", logText())
	}
}

// TestHostLocationsLocate: a directory is found as configured or cleaned,
// and the host label names the server when the file does not.
func TestHostLocationsLocate(t *testing.T) {
	t.Parallel()
	h := newHostLocations("", "host-a")
	h.hostView = false
	// A directory as this system names it, configured with a separator
	// at its end.
	dir := filepath.Join(string(filepath.Separator)+"var", "lib", "cactusfs", "data1")
	told := map[string]cluster.ToldLocation{dir: {Path: "/data/pvc-1"}}
	if got := h.locate(dir+string(filepath.Separator), cluster.Filesystem{}, told); got != (cluster.HostLocation{Source: cluster.HostFromDeployment, Server: "host-a", Path: "/data/pvc-1"}) {
		t.Errorf("a configured directory with a slash = %+v", got)
	}
	if got := h.read(); got != nil {
		t.Errorf("no file named told %v", got)
	}
	var nobody *hostLocations
	if got := nobody.read(); got != nil {
		t.Errorf("a node with no locations told %v", got)
	}
}

// TestHostLocationsAtOnce: questions of the settings at once read the file
// safely (-race).
func TestHostLocationsAtOnce(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "locations")
	if err := os.WriteFile(file, []byte("/d\ts\t/p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHostLocations(file, "")
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 50 {
				if got := h.read(); got["/d"].Path != "/p" {
					t.Errorf("read = %v", got)
					return
				}
			}
		})
	}
	wg.Wait()
}
