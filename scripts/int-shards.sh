#!/bin/sh
# The shards of test/integration (PLAN BJ.1). Run through make:
#
#   scripts/int-shards.sh check        every test of test/integration is in
#                                      exactly one shard of
#                                      test/integration/shards.txt, every name
#                                      there is a test, and the matrices of
#                                      the CI and release workflows are the
#                                      shards and "others"
#   scripts/int-shards.sh regex <n>    go test's -run for shard <n>:
#                                      ^(<its tests>)$
#   scripts/int-shards.sh shards       the shards, one a line, "others" last
#
# A shard's -run names its tests exactly - a test name is a Go identifier,
# which holds no character a regular expression gives a meaning to - so a
# test that check finds in one shard is matched by that shard's -run and by
# no other's. The shard "others" is the integration build of every package
# but test/integration (make test-int INT_SHARD=others); together the shards
# run what `go test -tags=integration ./...` runs, which `make check` still
# runs in one go.
set -eu
LC_ALL=C
export LC_ALL

cd "$(dirname -- "$0")/.."

SHARDS=test/integration/shards.txt
PACKAGE=./test/integration/
WORKFLOWS=".github/workflows/ci.yml .github/workflows/release.yml"
OTHERS=others

fail() {
	echo "int-shards: FAIL - $*" >&2
	exit 1
}

[ -f "$SHARDS" ] || fail "no $SHARDS"

# oneline <lines>: the lines, separated by spaces.
oneline() {
	printf '%s\n' "$1" | paste -sd ' ' -
}

# entries: the lines of the shards file that are neither blank nor comments.
entries() {
	grep -v -e '^[[:space:]]*#' -e '^[[:space:]]*$' "$SHARDS" || :
}

# well_formed: every entry is "<shard> <test>", the shard lower-case letters
# and digits and not "others", the test a Go identifier.
well_formed() {
	bad=$(entries | awk -v others="$OTHERS" '
		!/^[a-z0-9]+ [A-Za-z_][A-Za-z0-9_]*$/ || $1 == others { print }')
	[ -z "$bad" ] || fail "$SHARDS: lines that are not '<shard> <test>' (a shard of a-z and 0-9, not '$OTHERS'): $bad"
	[ -n "$(entries)" ] || fail "$SHARDS names no test"
}

# shard_ids: the shards of the file, then "others".
shard_ids() {
	entries | awk '{ print $1 }' | awk '!seen[$0]++'
	echo "$OTHERS"
}

check() {
	well_formed
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT

	go test -tags=integration -list '.*' "$PACKAGE" >"$work/list" ||
		fail "go test -list could not list the tests of $PACKAGE"
	grep -E '^(Test|Fuzz|Example)[A-Za-z0-9_]*$' "$work/list" | sort >"$work/tests" || :
	[ -s "$work/tests" ] || fail "go test -list found no test in $PACKAGE"

	entries | awk '{ print $2 }' | sort >"$work/named"
	twice=$(uniq -d "$work/named")
	if [ -n "$twice" ]; then
		for name in $twice; do
			echo "int-shards: $name is in shards $(entries | awk -v n="$name" '$2 == n { printf "%s ", $1 }')" >&2
		done
		fail "tests in more than one shard, or twice in one: $(oneline "$twice")"
	fi
	missing=$(comm -23 "$work/tests" "$work/named")
	[ -z "$missing" ] || fail "tests in no shard of $SHARDS - put each in one: $(oneline "$missing")"
	stale=$(comm -13 "$work/tests" "$work/named")
	[ -z "$stale" ] || fail "$SHARDS names what is no test of $PACKAGE: $(oneline "$stale")"

	want=$(shard_ids | sort | tr '\n' ' ')
	for wf in $WORKFLOWS; do
		[ -f "$wf" ] || fail "no $wf"
		lines=$(grep -E '^[[:space:]]*shard:[[:space:]]*\[' "$wf" || :)
		[ "$(printf '%s\n' "$lines" | grep -c .)" = 1 ] ||
			fail "$wf has not exactly one matrix line 'shard: [...]' (the shards of test-int): '$lines'"
		got=$(printf '%s\n' "$lines" | sed -e 's/^[^[]*\[//' -e 's/\].*$//' | tr ',' '\n' |
			sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/" |
			grep . | sort | tr '\n' ' ')
		[ "$got" = "$want" ] || fail "$wf runs the shards '$got', not the shards '$want' of $SHARDS and '$OTHERS'"
	done

	echo "int-shards: PASS ($(wc -l <"$work/tests" | tr -d ' ') tests of $PACKAGE in the shards $(shard_ids | grep -vx "$OTHERS" | tr '\n' ' ')- each in one; and $OTHERS)"
}

regex() {
	well_formed
	[ "$1" != "$OTHERS" ] || fail "the shard $OTHERS is the other packages, not tests of $PACKAGE: it has no -run"
	names=$(entries | awk -v s="$1" '$1 == s { print $2 }')
	[ -n "$names" ] || fail "no shard '$1' in $SHARDS (the shards: $(shard_ids | tr '\n' ' '))"
	printf '^(%s)$\n' "$(printf '%s\n' "$names" | paste -sd '|' -)"
}

case "${1:-}" in
check) check ;;
regex)
	[ $# -eq 2 ] || fail "usage: $0 regex <shard>"
	regex "$2"
	;;
shards) shard_ids ;;
*) fail "usage: $0 check | regex <shard> | shards" ;;
esac
