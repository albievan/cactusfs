package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/albievan/cactusfs/internal/domain/cluster"
)

// hostLocations is what the deployment told this node of where its
// directories are on its server (ADR-0042): the file of --host-locations-file,
// read again whenever it changed, at every question of the settings - so that
// a file written after the node started, as Kubernetes's is once the claims
// are bound, is shown without a restart. The node never opens a path it was
// told; it only says it.
type hostLocations struct {
	file string
	// server names the machine when the file does not: the host label.
	server string
	// hostView says that the node's directories are its server's own: a
	// process on Windows or macOS, which runs in no container of ours.
	hostView bool
	logger   *slog.Logger

	mu sync.Mutex
	// stamp is what the file was when it was last read; told what it said.
	stamp string
	told  map[string]cluster.ToldLocation
}

func newHostLocations(file, server string) *hostLocations {
	return &hostLocations{file: file, server: server, hostView: runtime.GOOS != "linux"}
}

// read returns what the file says now. A file that is not there says
// nothing; one that cannot be read says what it said before, and is logged
// once. Lines that are not locations are logged by their numbers, once for
// each change of the file, and never with what they hold.
func (h *hostLocations) read() map[string]cluster.ToldLocation {
	if h == nil || h.file == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	info, err := os.Stat(h.file)
	if errors.Is(err, fs.ErrNotExist) {
		h.stamp, h.told = "", nil
		return nil
	}
	if err != nil {
		h.warnOnce("unreadable", "the file of host locations cannot be read", slog.String("reason", errorKindOf(err)))
		return h.told
	}
	stamp := fmt.Sprintf("%d/%d", info.ModTime().UnixNano(), info.Size())
	if stamp == h.stamp {
		return h.told
	}
	// Only a file: a pipe or a device would hold every question of the
	// settings up while it is read.
	if !info.Mode().IsRegular() {
		h.warnOnce(stamp, "the file of host locations is not a regular file")
		return nil
	}
	file, err := openRegular(h.file)
	if err != nil {
		h.warnOnce(stamp, "the file of host locations cannot be read", slog.String("reason", errorKindOf(err)))
		return h.told
	}
	defer func() { _ = file.Close() }()
	told, skipped, truncated, err := cluster.ParseHostLocations(file)
	if err != nil {
		h.warnOnce(stamp, "the file of host locations cannot be read", slog.String("reason", errorKindOf(err)))
		return h.told
	}
	h.stamp, h.told = stamp, told
	if (len(skipped) > 0 || truncated) && h.logger != nil {
		h.logger.Warn("lines of the file of host locations were passed over",
			slog.Any("lines", skipped), slog.Bool("truncated", truncated), slog.Int("told", len(told)))
	}
	return told
}

// errNotRegular is a file of host locations that is no regular file.
var errNotRegular = errors.New("not a regular file")

// openRegular opens a file without waiting for a writer - a pipe put in
// place of the file after it was looked at does not hold the open up - and
// refuses what is then not a regular file.
func openRegular(name string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Clean(name), os.O_RDONLY|nonBlocking, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// warnOnce logs a failure once for each stamp it is given.
func (h *hostLocations) warnOnce(stamp, msg string, attrs ...any) {
	if h.stamp == "failed:"+stamp {
		return
	}
	h.stamp = "failed:" + stamp
	if h.logger != nil {
		h.logger.Warn(msg, attrs...)
	}
}

// locate says where dir, on fs, is on the server.
func (h *hostLocations) locate(dir string, filesystem cluster.Filesystem, told map[string]cluster.ToldLocation) cluster.HostLocation {
	server, hostView := "", runtime.GOOS != "linux"
	if h != nil {
		server, hostView = h.server, h.hostView
	}
	if _, ok := told[dir]; !ok {
		if clean := filepath.Clean(dir); clean != dir {
			if t, ok := told[clean]; ok {
				told = map[string]cluster.ToldLocation{dir: t}
			}
		}
	}
	return cluster.Locate(dir, filesystem, told, hostView, server)
}

// errorKindOf names a failure without its text, which can hold a path.
func errorKindOf(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "not there"
	default:
		return "an error"
	}
}
