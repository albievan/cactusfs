#!/bin/sh
# The shards of test/integration (PLAN BJ.1). Run through make:
#
#   scripts/int-shards.sh check        every test of test/integration is in
#                                      exactly one shard of
#                                      test/integration/shards.txt, every name
#                                      there is a test, and the job "int" of
#                                      the CI and release workflows runs the
#                                      shards and "others", all of them, each
#                                      with make test-int INT_SHARD=<shard>;
#                                      the release's publish needs it
#   scripts/int-shards.sh regex <n>    go test's -run for shard <n>:
#                                      ^(<its tests>)$
#   scripts/int-shards.sh shards       the shards, one a line, "others" last
#   scripts/int-shards.sh others       the packages of the shard "others":
#                                      every package but test/integration
#
# scripts/int-shards-test.sh tries each way check and others must fail
# (PLAN BJ.4); make int-shards runs it before check.
#
# A shard's -run names its tests exactly - a test name is a Go identifier,
# which holds no character a regular expression gives a meaning to - so a
# test that check finds in one shard is matched by that shard's -run and by
# no other's. The shard "others" is the integration build of every package
# but test/integration (make test-int INT_SHARD=others); together the shards
# run what `go test -tags=integration ./...` runs; `make check` runs them one
# after another, each with its own 30 minutes (PLAN BJ.10).
set -eu
LC_ALL=C
export LC_ALL

cd "$(dirname -- "$0")/.."

SHARDS=test/integration/shards.txt
PACKAGE=./test/integration/
RELEASE=.github/workflows/release.yml
WORKFLOWS=".github/workflows/ci.yml $RELEASE"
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

# job <workflow> <key>: the lines of the job <key> of the workflow, its
# key line left out - a job is a key indented by two spaces, under jobs:, and
# runs to the next such key or the next key of the workflow itself.
job() {
	awk -v key="$2" '
		on && /^([^ #]|  [^ #])/ { exit }
		on { print }
		$0 ~ "^  " key ":[[:space:]]*(#.*)?$" { on = 1 }' "$1"
}

# publish_key <workflow>: the key of each job named "publish".
publish_key() {
	awk '
		/^  [^ #]/ { key = $1; sub(/:.*$/, "", key) }
		/^    name:[[:space:]]*["\047]?publish["\047]?[[:space:]]*$/ { print key }' "$1"
}

# needs: the jobs the needs: of the job on stdin names, one a line - a flow
# list (needs: [a, b]), one job (needs: a) or a block list (- a, a line each).
needs() {
	awk '
		list && /^      -/ { v = $0; sub(/^ *- */, "", v); sub(/[[:space:]]*#.*$/, "", v); print v; next }
		list { list = 0 }
		/^    needs:/ {
			v = $0
			sub(/^    needs:[[:space:]]*/, "", v)
			sub(/[[:space:]]*#.*$/, "", v)
			if (v == "") { list = 1; next }
			gsub(/[][]/, "", v)
			n = split(v, a, ",")
			for (i = 1; i <= n; i++) print a[i]
		}' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/" | grep . || :
}

# int_job <workflow>: the job "int" runs every shard as it is, and fails
# when one does. Nowhere in it (job or step) a key that drops or adds a
# shard the shard: line does not show (exclude:, include:), skips it or what
# it runs (if:, and needs:, since a job whose needed job is skipped is skipped
# and counts as a success), lets a failure pass (continue-on-error:), or
# changes what its run: does (shell:, defaults:, env: - MAKEFLAGS=-n, say -,
# working-directory:, container:); none of these is in the job today. And
# one step that runs a command, exactly make test-int INT_SHARD=${{ matrix.shard }}.
int_job() {
	wf=$1
	block=$(job "$wf" int)
	[ -n "$block" ] || fail "$wf has no job 'int' (the shards of test-int)"
	odd=$(printf '%s\n' "$block" | grep -E '^[[:space:]]*(-[[:space:]]*)?(exclude|include|if|needs|continue-on-error|shell|defaults|env|working-directory|container):' || :)
	[ -z "$odd" ] || fail "$wf: the job 'int' has what changes which shards run, what they run or whether they count (exclude:, include:, if:, needs:, continue-on-error:, shell:, defaults:, env:, working-directory:, container:): $(oneline "$odd")"
	runs=$(printf '%s\n' "$block" | grep -E '^[[:space:]]*(-[[:space:]]*)?run:' || :)
	[ "$(printf '%s\n' "$runs" | grep -c .)" = 1 ] ||
		fail "$wf: the job 'int' has not exactly one step run: (make test-int INT_SHARD=\${{ matrix.shard }}): '$(oneline "$runs")'"
	step=$(printf '%s\n' "$runs" | sed -e 's/^[[:space:]]*//' -e 's/^-[[:space:]]*//' -e 's/[[:space:]]*$//')
	want_step="run: make test-int INT_SHARD=\${{ matrix.shard }}"
	[ "$step" = "$want_step" ] || fail "$wf: the job 'int' runs '$step', not '$want_step' (unquoted, on one line, nothing more)"
	shard_lines=$(printf '%s\n' "$block" | grep -E '^[[:space:]]*shard:[[:space:]]*\[' || :)
	[ -n "$shard_lines" ] || fail "$wf: the matrix line 'shard: [...]' is not in the job 'int'"
}

# workflow_level <workflow>: nothing at the top of the workflow changes what
# every job's run: does - no defaults: (its run: shell: and
# working-directory:) and no env: at all (make's flags, the shell, a file
# the shell reads first, or GOFLAGS -run=^$ would each leave a shard green
# that ran nothing; a list of names is easily got round by quoting one).
# Neither is in the workflows today.
workflow_level() {
	wf=$1
	defaults=$(grep -E '^defaults:' "$wf" || :)
	[ -z "$defaults" ] || fail "$wf: a workflow-level defaults: changes the run: of the job 'int': $defaults"
	env=$(grep -E '^env:' "$wf" || :)
	[ -z "$env" ] || fail "$wf: a workflow-level env: could change the run: of the job 'int' - set it in the jobs that need it: $env"
}

# publish_needs_int <workflow>: the release's job "publish" needs the job
# "int" and has no if: of its own, so that a shard that fails, or did not
# run, stops the release (if: always() would publish after a failed shard).
publish_needs_int() {
	wf=$1
	keys=$(publish_key "$wf")
	[ "$(printf '%s\n' "$keys" | grep -c .)" = 1 ] ||
		fail "$wf has not exactly one job named 'publish': '$(oneline "$keys")'"
	cond=$(job "$wf" "$keys" | grep -E '^    if:' || :)
	[ -z "$cond" ] || fail "$wf: the job 'publish' ($keys) has an if: of its own, which could publish after a shard of test-int failed: $cond"
	named=$(job "$wf" "$keys" | needs)
	printf '%s\n' "$named" | grep -qx int ||
		fail "$wf: the job 'publish' ($keys) does not need 'int' (needs: '$(oneline "$named")'): a release could be published with a shard of test-int failed"
}

# list: the tests of the package, sorted. Every line go test -list prints
# but its last, "ok <package> <time>", is a name: one it cannot read as a
# test, a benchmark, a fuzz test or an example - a Go identifier of ASCII
# letters, digits and _ - fails, so that no test is dropped unseen (a test
# whose name has a non-ASCII letter could be in no shard, and the shards'
# -run, which names tests exactly, holds only such names). Benchmarks are
# read and left out: go test runs none without -bench.
list() {
	go test -tags=integration -list '.*' "$PACKAGE" >"$work/list" ||
		fail "go test -list could not list the tests of $PACKAGE"
	tail -n 1 "$work/list" | grep -q '^ok[[:space:]]' ||
		fail "go test -list did not end with 'ok <package>': '$(tail -n 1 "$work/list")'"
	sed '$d' "$work/list" >"$work/names"
	unread=$(grep -nvE '^(Test|Benchmark|Fuzz|Example)[A-Za-z0-9_]*$' "$work/names" || :)
	[ -z "$unread" ] || fail "go test -list printed what is not a test name of ASCII letters, digits and _ (rename the test) - <line>:<text>: $(oneline "$unread")"
	grep -v '^Benchmark' "$work/names" | sort >"$work/tests" || :
	[ -s "$work/tests" ] || fail "go test -list found no test in $PACKAGE"
}

check() {
	well_formed
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT

	list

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
		workflow_level "$wf"
		int_job "$wf"
	done
	publish_needs_int "$RELEASE"

	echo "int-shards: PASS ($(wc -l <"$work/tests" | tr -d ' ') tests of $PACKAGE in the shards $(shard_ids | grep -vx "$OTHERS" | tr '\n' ' ')- each in one; and $OTHERS)"
}

regex() {
	well_formed
	[ "$1" != "$OTHERS" ] || fail "the shard $OTHERS is the other packages, not tests of $PACKAGE: it has no -run"
	names=$(entries | awk -v s="$1" '$1 == s { print $2 }')
	[ -n "$names" ] || fail "no shard '$1' in $SHARDS (the shards: $(shard_ids | tr '\n' ' '))"
	printf '^(%s)$\n' "$(printf '%s\n' "$names" | paste -sd '|' -)"
}

# others: the packages of the shard "others", one a line - every package of
# the integration build but test/integration. A go list that fails fails
# this, rather than leaving a list that is empty or short.
others() {
	module=$(awk '$1 == "module" { print $2; exit }' go.mod)
	[ -n "$module" ] || fail "go.mod names no module"
	all=$(go list -tags=integration ./...) || fail "go list could not list the packages"
	printf '%s\n' "$all" | grep -qx "$module/test/integration" ||
		fail "go list did not list $module/test/integration: the shards would not be the rest"
	pkgs=$(printf '%s\n' "$all" | grep -vx "$module/test/integration" || :)
	[ -n "$pkgs" ] || fail "go list listed no package but test/integration"
	printf '%s\n' "$pkgs"
}

case "${1:-}" in
check) check ;;
regex)
	[ $# -eq 2 ] || fail "usage: $0 regex <shard>"
	regex "$2"
	;;
shards) shard_ids ;;
others) others ;;
*) fail "usage: $0 check | regex <shard> | shards | others" ;;
esac
