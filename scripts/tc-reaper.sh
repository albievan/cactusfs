#!/bin/sh
# Puts the reaper image of testcontainers-go on the engine before the tests
# that start containers run, pulled through Docker Hub's anonymous mirror
# (PLAN BJ.8). Run through make (test-int, s3-compat, test-chaos,
# test-rolling and test-k8s run it first).
#
# testcontainers-go starts its reaper, Ryuk, from an image of Docker Hub that
# it names itself (ReaperDefaultImage, testcontainers/ryuk:<version>) and
# that no setting of it moves to another registry, except a prefix for every
# image without a registry - which would move this tree's own images
# (cactusfs-test:<tag>) too. It pulls the image only when the engine does not
# have it. So this pulls <mirror>/<that name> - the mirror serves Docker
# Hub's images under the same names and digests - and tags it with the name
# testcontainers-go asks for. The name is read from the module that go.mod pins,
# so it follows an upgrade of testcontainers-go.
#
# It never fails the target: when the image is there already, or the mirror
# cannot be reached, testcontainers-go does what it did before (the image as
# it is, or a pull from Docker Hub), and this says which.
#
# HUB_MIRROR names the mirror (make sets it, default mirror.gcr.io); unset or
# empty, this does nothing.
set -eu
LC_ALL=C
export LC_ALL

mirror=${HUB_MIRROR:-}
mirror=${mirror%/}
[ -n "$mirror" ] || exit 0

dir=$(go mod download -json github.com/testcontainers/testcontainers-go 2>/dev/null |
	sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p') || dir=
image=
if [ -n "$dir" ] && [ -f "$dir/internal/config/config.go" ]; then
	image=$(sed -n 's/^const ReaperDefaultImage = "\([^"]*\)"$/\1/p' "$dir/internal/config/config.go")
fi
if [ -z "$image" ]; then
	echo "tc-reaper: the reaper image of testcontainers-go was not found in its module; it is pulled as testcontainers-go pulls it" >&2
	exit 0
fi

if docker image inspect "$image" >/dev/null 2>&1; then
	echo "tc-reaper: $image is on the engine"
	exit 0
fi
if docker pull --quiet "$mirror/$image" >/dev/null && docker tag "$mirror/$image" "$image"; then
	# The mirror's name only: the image stays under the name just given.
	docker image rm "$mirror/$image" >/dev/null 2>&1 || :
	echo "tc-reaper: $image pulled through $mirror"
else
	echo "tc-reaper: $image could not be pulled through $mirror; testcontainers-go pulls it from Docker Hub" >&2
fi
