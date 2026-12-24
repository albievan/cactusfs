#!/bin/sh
# Docker Hub images through Docker Hub's anonymous mirror, for what make
# builds and pulls (PLAN BJ.8):
#
#   scripts/hub-mirror-args.sh < Dockerfile
#       prints, one a line, --build-arg <NAME>=<mirror>/<name>@sha256:<digest>
#       for every "ARG <NAME>_IMAGE=" of the Dockerfile on its standard input
#       whose value is an image of Docker Hub pinned by digest: a name with no
#       registry host (golang:..., alpine/helm:...) or one under docker.io/.
#   scripts/hub-mirror-args.sh --ref <image>
#       prints <image> as it is pulled: through the mirror when it is such an
#       image, else as it is.
#
# An image of another registry (gcr.io/distroless/...), one already named
# through the mirror and one not pinned by digest are left alone.
#
# The Dockerfile names Docker Hub - the default of a plain `docker build .`
# and of the deployment script's helm image, which operators preload and
# allow through their egress - and make, and so CI, whose runners reach
# Docker Hub's limit on anonymous pulls, pulls the same images through the
# mirror. The mirror serves Docker Hub's images under the same names
# (library/<name> for an official image) and the same digests, and the
# engine checks the digest of what it pulls, so the image is the one pinned.
# It works on the Dockerfiles of earlier commits too, which make test-rolling
# builds. test/hubmirror does the same for the tests: keep the two in step.
#
# HUB_MIRROR names the mirror (make sets it, default mirror.gcr.io); unset or
# empty, the arguments are none and a reference is printed as it is.
set -eu
LC_ALL=C
export LC_ALL

mirror=${HUB_MIRROR:-}
mirror=${mirror%/}

# through <image>: the image through the mirror, or as it is.
through() {
	ref=$1
	[ -n "$mirror" ] || {
		printf '%s\n' "$ref"
		return
	}
	case $ref in
	*@sha256:*) ;;
	*)
		printf '%s\n' "$ref"
		return
		;;
	esac
	case $ref in
	docker.io/*) path=${ref#docker.io/} ;;
	"$mirror"/*)
		printf '%s\n' "$ref"
		return
		;;
	*)
		# A first part with a dot or a colon, or "localhost", is a
		# registry host; anything else is a name on Docker Hub.
		first=${ref%%/*}
		if [ "$first" != "$ref" ]; then
			case $first in
			*.* | *:* | localhost)
				printf '%s\n' "$ref"
				return
				;;
			esac
		fi
		path=$ref
		;;
	esac
	case ${path%%[:@]*} in
	*/*) ;;
	*) path=library/$path ;;
	esac
	printf '%s/%s\n' "$mirror" "$path"
}

if [ "${1:-}" = --ref ]; then
	[ $# -eq 2 ] || {
		echo "usage: $0 --ref <image>" >&2
		exit 2
	}
	through "$2"
	exit 0
fi
[ $# -eq 0 ] || {
	echo "usage: $0 < Dockerfile, or $0 --ref <image>" >&2
	exit 2
}
[ -n "$mirror" ] || exit 0

sed -n 's/^ARG \([A-Z][A-Z0-9_]*_IMAGE\)=\([^[:space:]]*\)[[:space:]]*$/\1 \2/p' |
	while read -r name value; do
		moved=$(through "$value")
		[ "$moved" = "$value" ] || printf -- '--build-arg %s=%s\n' "$name" "$moved"
	done
