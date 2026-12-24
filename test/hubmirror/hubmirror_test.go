package hubmirror

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const d = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRefThrough(t *testing.T) {
	cases := []struct {
		name, mirror, image, want string
	}{
		{"official, short", "mirror.gcr.io", "alpine:3.22" + d, "mirror.gcr.io/library/alpine:3.22" + d},
		{"official, digest only", "mirror.gcr.io", "alpine" + d, "mirror.gcr.io/library/alpine" + d},
		{"official, docker.io", "mirror.gcr.io", "docker.io/library/python:3.13" + d, "mirror.gcr.io/library/python:3.13" + d},
		{"official, docker.io without library", "mirror.gcr.io", "docker.io/golang:1" + d, "mirror.gcr.io/library/golang:1" + d},
		{"organisation", "mirror.gcr.io", "hashicorp/vault:1.20" + d, "mirror.gcr.io/hashicorp/vault:1.20" + d},
		{"organisation, docker.io", "mirror.gcr.io", "docker.io/alpine/helm:4.3.0" + d, "mirror.gcr.io/alpine/helm:4.3.0" + d},
		{"no mirror", "", "alpine:3.22" + d, "alpine:3.22" + d},
		{"not pinned", "mirror.gcr.io", "alpine:3.22", "alpine:3.22"},
		{"another registry", "mirror.gcr.io", "gcr.io/distroless/static" + d, "gcr.io/distroless/static" + d},
		{"a registry with a port", "mirror.gcr.io", "localhost:5000/x" + d, "localhost:5000/x" + d},
		{"localhost", "mirror.gcr.io", "localhost/x" + d, "localhost/x" + d},
		{"already through the mirror", "mirror.gcr.io", "mirror.gcr.io/library/alpine" + d, "mirror.gcr.io/library/alpine" + d},
		{"another mirror", "hub.example.test", "rancher/k3s:v1" + d, "hub.example.test/rancher/k3s:v1" + d},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := refThrough(c.mirror, c.image); got != c.want {
				t.Errorf("refThrough(%q, %q) = %q, want %q", c.mirror, c.image, got, c.want)
			}
		})
	}
}

func TestBuildArgsThrough(t *testing.T) {
	dockerfile := []byte("# ARG X_IMAGE=alpine" + d + "\n" +
		"ARG GO_IMAGE=docker.io/library/golang:1" + d + "\n" +
		"ARG RUNTIME_IMAGE=gcr.io/distroless/static" + d + "\n" +
		"ARG HELM_IMAGE=alpine/helm:4" + d + "\n" +
		"ARG LOOSE_IMAGE=alpine:3\n" +
		"ARG VERSION=1.0.0\n" +
		"FROM ${GO_IMAGE}\n")
	cases := []struct {
		name, mirror string
		want         []string
	}{
		{"mirror", "mirror.gcr.io", []string{
			"--build-arg", "GO_IMAGE=mirror.gcr.io/library/golang:1" + d,
			"--build-arg", "HELM_IMAGE=mirror.gcr.io/alpine/helm:4" + d,
		}},
		{"no mirror", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := buildArgsThrough(c.mirror, dockerfile); !slices.Equal(got, c.want) {
				t.Errorf("buildArgsThrough = %q, want %q", got, c.want)
			}
		})
	}
}

// TestDockerfileImagesMove holds the Dockerfile to what the mirror is for:
// every image it pins that is not of gcr.io is a Docker Hub image pinned by
// digest, and so is moved to the mirror, at the same digest.
func TestDockerfileImagesMove(t *testing.T) {
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	args := buildArgsThrough("mirror.gcr.io", dockerfile)
	if len(args) == 0 {
		t.Fatal("no image of the Dockerfile is moved to the mirror")
	}
	moved := map[string]string{}
	for i := 1; i < len(args); i += 2 {
		name, ref, _ := strings.Cut(args[i], "=")
		moved[name] = ref
	}
	for line := range strings.Lines(string(dockerfile)) {
		m := argLine.FindStringSubmatch(strings.TrimRight(line, "\n"))
		if m == nil || strings.HasPrefix(m[2], "gcr.io/") {
			continue
		}
		ref, ok := moved[m[1]]
		if !ok {
			t.Errorf("%s=%s is not moved to the mirror", m[1], m[2])
			continue
		}
		if _, digest, _ := strings.Cut(m[2], "@"); !strings.HasSuffix(ref, "@"+digest) {
			t.Errorf("%s moves to %s, not at its digest %s", m[1], ref, digest)
		}
	}
}
