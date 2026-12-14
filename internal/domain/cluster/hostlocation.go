package cluster

import (
	"bytes"
	"io"
	"strings"
	"unicode"
)

// Where a node's directories are on the server that holds them (PLAN Goal
// AI, ADR-0042). A node sees its directories as its container shows them;
// what lies behind them on the server is known to whoever made the volume -
// the deployment script, which reads it from the engine or from Kubernetes -
// and is told to the node in a file of lines
//
//	directory<TAB>server<TAB>path
//
// Without a word from the deployment the node says what it can see itself:
// the device a directory is on and the path on that device, from its table
// of mounts; or, where its directories are the server's own, the directory.

// The sources of a host location: whose word it is.
const (
	// HostFromDeployment is a location the deployment told the node.
	HostFromDeployment = "deployment"
	// HostFromMount is the device and the path on it, from the node's own
	// table of mounts: where the device is mounted on the server is not
	// known to the node.
	HostFromMount = "mount"
	// HostFromDirectory is the directory itself: the node runs on the
	// server, in no container.
	HostFromDirectory = "directory"
	// HostFromContainerLayer is a directory on no volume - the container's
	// own layer, gone with the container.
	HostFromContainerLayer = "container-layer"
)

// The bounds of what a node is told and says.
const (
	// MaxHostLocationsBytes and MaxHostLocationsLines bound the file.
	MaxHostLocationsBytes = 64 << 10
	MaxHostLocationsLines = 256
	// MaxHostPathBytes bounds a path; MaxHostServerBytes a server's name.
	MaxHostPathBytes   = 4096
	MaxHostServerBytes = 253
)

// HostLocation is where a directory of a node is on the server that holds
// it, and whose word that is.
type HostLocation struct {
	// Source is one of the HostFrom words; a newer release may add others.
	Source string
	// Server names the machine - the Kubernetes node, the engine, the host
	// label - when it is known.
	Server string
	// Path is the directory on the server, or on Device for HostFromMount.
	Path string
	// Device is what is mounted, for HostFromMount and
	// HostFromContainerLayer.
	Device string
}

// Known reports whether anything is known of the location.
func (h HostLocation) Known() bool { return h.Source != "" }

// ToldLocation is what the deployment told of one directory.
type ToldLocation struct {
	Server, Path string
}

// ParseHostLocations reads what a deployment told a node: by directory, the
// server and the path. Blank lines and lines that begin with "#" are passed
// over; a line that is not three fields, with an absolute directory and path
// within the bounds and no control character, is passed over too and its
// number returned among the skipped - never its text, which is the
// operator's. Of a directory told twice the last line counts. What is past
// MaxHostLocationsBytes or MaxHostLocationsLines is not read, and counted as
// truncated.
func ParseHostLocations(r io.Reader) (told map[string]ToldLocation, skipped []int, truncated bool, err error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxHostLocationsBytes+1))
	if err != nil {
		return nil, nil, false, err
	}
	if len(raw) > MaxHostLocationsBytes {
		// What is past the bound is not read, and neither is the line the
		// bound cut: a path cut short is a wrong place, not a shorter one.
		truncated = true
		raw = raw[:MaxHostLocationsBytes]
		if cut := bytes.LastIndexByte(raw, '\n'); cut >= 0 {
			raw = raw[:cut+1]
		} else {
			raw = nil
		}
	}
	told = map[string]ToldLocation{}
	for line, text := range strings.Split(string(raw), "\n") {
		if line >= MaxHostLocationsLines {
			if strings.TrimSpace(text) != "" {
				truncated = true
			}
			break
		}
		text = strings.TrimRight(text, "\r")
		if trimmed := strings.TrimSpace(text); trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(text, "\t")
		if len(fields) != 3 || !validHostPath(fields[0]) || !validHostPath(fields[2]) || !validServer(fields[1]) {
			skipped = append(skipped, line+1)
			continue
		}
		told[fields[0]] = ToldLocation{Server: fields[1], Path: fields[2]}
	}
	return told, skipped, truncated, nil
}

// validHostPath reports whether p is an absolute path - "/..." or a Windows
// "C:\..." - within MaxHostPathBytes and without a control character.
func validHostPath(p string) bool {
	if p == "" || len(p) > MaxHostPathBytes || strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	if strings.HasPrefix(p, "/") {
		return true
	}
	return len(p) >= 3 && isDriveLetter(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isDriveLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

// validServer reports whether s may name a server: empty, or at most
// MaxHostServerBytes without a space or control character.
func validServer(s string) bool {
	return len(s) <= MaxHostServerBytes && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) })
}

// Locate says where dir is on its server: what the deployment told first;
// then, on a volume of the node's table of mounts, the device and the path
// on it; a directory on the container's own layer as such; then, where the
// node's directories are the server's own (hostView), the directory. server
// names the machine when nothing told does - the node's host label - and may
// be empty. A directory of which nothing is known has the zero value.
func Locate(dir string, fs Filesystem, told map[string]ToldLocation, hostView bool, server string) HostLocation {
	if t, ok := told[dir]; ok {
		if t.Server == "" {
			t.Server = server
		}
		return HostLocation{Source: HostFromDeployment, Server: t.Server, Path: t.Path}
	}
	if fs.MountPoint != "" && !hostView {
		if fs.MountPoint == "/" && (fs.Type == "overlay" || fs.Type == "tmpfs") {
			return HostLocation{Source: HostFromContainerLayer, Server: server, Device: fs.Device}
		}
		if fs.SourcePath != "" {
			return HostLocation{Source: HostFromMount, Server: server, Path: fs.SourcePath, Device: fs.Device}
		}
	}
	if hostView && dir != "" {
		return HostLocation{Source: HostFromDirectory, Server: server, Path: dir}
	}
	return HostLocation{}
}
