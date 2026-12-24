// Package hubmirror moves the Docker Hub images the tests pull, and the
// Docker Hub base images of the Dockerfile they build, to Docker Hub's
// anonymous mirror when HUB_MIRROR names one (PLAN BJ.8).
//
// make sets HUB_MIRROR (default mirror.gcr.io) for the gates it runs, and so
// for CI, whose runners reach Docker Hub's limit on anonymous pulls. The
// mirror serves Docker Hub's images under the same names (library/<name> for
// an official image) and the same digests, and the engine checks the digest
// of what it pulls, so an image pinned by digest is the same image either
// way. A test run without HUB_MIRROR (plain go test) pulls from Docker Hub,
// as the references are written.
//
// It follows scripts/hub-mirror-args.sh, which does the same for make's own
// builds: keep the two in step.
package hubmirror

import (
	"bufio"
	"bytes"
	"os"
	"regexp"
	"strings"
)

// Env is the environment variable that names the mirror.
const Env = "HUB_MIRROR"

// Mirror is the mirror HUB_MIRROR names, or "" when it is unset or empty.
func Mirror() string { return strings.TrimSuffix(strings.TrimSpace(os.Getenv(Env)), "/") }

// Ref returns image pulled through the mirror when one is named and image is
// a Docker Hub image pinned by digest; otherwise image as it is.
func Ref(image string) string { return refThrough(Mirror(), image) }

// BuildArgs returns, for the Dockerfile's text, the docker build arguments
// ("--build-arg", "<NAME>=<ref>", ...) that move each "ARG <NAME>_IMAGE="
// whose value is a Docker Hub image pinned by digest to the mirror; nil when
// no mirror is named.
func BuildArgs(dockerfile []byte) []string { return buildArgsThrough(Mirror(), dockerfile) }

var argLine = regexp.MustCompile(`^ARG ([A-Z][A-Z0-9_]*_IMAGE)=(\S+)\s*$`)

func buildArgsThrough(mirror string, dockerfile []byte) []string {
	if mirror == "" {
		return nil
	}
	var args []string
	sc := bufio.NewScanner(bytes.NewReader(dockerfile))
	for sc.Scan() {
		m := argLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if ref := refThrough(mirror, m[2]); ref != m[2] {
			args = append(args, "--build-arg", m[1]+"="+ref)
		}
	}
	return args
}

func refThrough(mirror, image string) string {
	if mirror == "" || !strings.Contains(image, "@sha256:") {
		return image
	}
	var path string
	switch {
	case strings.HasPrefix(image, "docker.io/"):
		path = strings.TrimPrefix(image, "docker.io/")
	case strings.HasPrefix(image, mirror+"/"):
		return image
	default:
		// A first part with a dot or a colon, or "localhost", is a
		// registry host; anything else is a name on Docker Hub.
		if first, _, ok := strings.Cut(image, "/"); ok &&
			(strings.ContainsAny(first, ".:") || first == "localhost") {
			return image
		}
		path = image
	}
	if name, _, _ := strings.Cut(strings.SplitN(path, "@", 2)[0], ":"); !strings.Contains(name, "/") {
		path = "library/" + path
	}
	return mirror + "/" + path
}
