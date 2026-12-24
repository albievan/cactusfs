#!/bin/sh
# The tests of scripts/int-shards.sh (PLAN BJ.4): each way its check and its
# list of the shard "others" must fail, tried. Run through `make int-shards`,
# before the check of the real tree.
#
# Each case copies the script into a throw-away tree of fixtures - a go.mod,
# test/integration/shards.txt, .github/workflows/ci.yml and release.yml - and
# runs it with a fake go first on PATH, which prints the fixture's list of
# tests (go test -list) and of packages (go list), or fails as told. The
# fixtures start as a tree that passes, each case changes one thing, and the
# case passes when the script fails (or passes) and says why.
set -eu
LC_ALL=C
export LC_ALL

script="$(cd "$(dirname -- "$0")" && pwd)/int-shards.sh"
[ -f "$script" ] || {
	echo "int-shards-test: FAIL - no $script" >&2
	exit 1
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
repo="$tmp/repo"
fake="$tmp/fake"
mkdir -p "$tmp/bin"

cat >"$tmp/bin/go" <<'EOF'
#!/bin/sh
# The fake go of scripts/int-shards-test.sh.
# It refuses a call without the integration tag (and, for go test, -list),
# so that a script that drops either fails here.
case " $* " in
*" -tags=integration "*) ;;
*)
	echo "fake go: no -tags=integration in: $*" >&2
	exit 2
	;;
esac
case "${1:-}" in
test)
	case " $* " in
	*" -list "*) ;;
	*)
		echo "fake go: go test without -list: $*" >&2
		exit 2
		;;
	esac
	cat "$FAKE_DIR/list"
	[ ! -f "$FAKE_DIR/list.fail" ] || exit 1
	;;
list)
	if [ -f "$FAKE_DIR/golist.fail" ]; then
		echo "go: the fake go list fails" >&2
		exit 1
	fi
	cat "$FAKE_DIR/packages"
	;;
*)
	echo "fake go: unexpected $*" >&2
	exit 2
	;;
esac
EOF
chmod +x "$tmp/bin/go"

# ci_yml / release_yml: workflows whose job "int" is as it must be.
ci_yml() {
	cat <<'EOF'
name: ci
on: [push]
jobs:
  check:
    name: make check
    runs-on: ubuntu-latest
    steps:
      - run: make check-without-int

  # The shards.
  int:
    name: make test-int (shard ${{ matrix.shard }})
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        shard: [1, 2, others]
    steps:
      - uses: actions/checkout@v0
        with:
          persist-credentials: false
      - run: make test-int INT_SHARD=${{ matrix.shard }}

  chaos:
    name: make test-chaos
    runs-on: ubuntu-latest
    steps:
      - run: make test-chaos
EOF
}

release_yml() {
	cat <<'EOF'
name: release
on:
  push:
    tags: ["v*"]
jobs:
  check:
    name: make check
    runs-on: ubuntu-latest
    steps:
      - run: make check-without-int

  int:
    name: make test-int (shard ${{ matrix.shard }})
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        shard: [1, 2, others]
    steps:
      - uses: actions/checkout@v0
      - run: make test-int INT_SHARD=${{ matrix.shard }}

  release:
    name: publish
    needs: [check, int]
    runs-on: ubuntu-latest
    steps:
      - run: make release
EOF
}

# fresh: the tree of fixtures that passes.
fresh() {
	rm -rf "$repo" "$fake"
	mkdir -p "$repo/scripts" "$repo/test/integration" "$repo/.github/workflows" "$fake"
	cp "$script" "$repo/scripts/int-shards.sh"
	printf 'module example.com/m\n\ngo 1.0\n' >"$repo/go.mod"
	cat >"$repo/test/integration/shards.txt" <<'EOF'
# A comment.

1 TestA
1 TestB
2 TestC
2 FuzzD
EOF
	ci_yml >"$repo/.github/workflows/ci.yml"
	release_yml >"$repo/.github/workflows/release.yml"
	printf 'TestA\nTestB\nTestC\nFuzzD\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
	printf 'example.com/m/a\nexample.com/m/test/integration\nexample.com/m/z\n' >"$fake/packages"
}

# edit <file> <sed program>: the file, changed by sed.
edit() {
	sed "$2" "$1" >"$1.new"
	mv "$1.new" "$1"
}

# after <file> <line> <text>: <text> as a line of its own after the first
# line that is <line>.
after() {
	awk -v l="$2" -v t="$3" '{ print } !done && $0 == l { print t; done = 1 }' "$1" >"$1.new"
	mv "$1.new" "$1"
}

ci="$repo/.github/workflows/ci.yml"
rel="$repo/.github/workflows/release.yml"
step='      - run: make test-int INT_SHARD=${{ matrix.shard }}'
matrix='        shard: [1, 2, others]'

passed=0
failed=0

# run <command>: the script's <command> in the fixture tree; its output in
# $tmp/out, its status in $status.
run() {
	status=0
	(cd "$repo" && PATH="$tmp/bin:$PATH" FAKE_DIR="$fake" sh scripts/int-shards.sh "$1") \
		>"$tmp/out" 2>&1 || status=$?
}

# want_fail <name> <command> <text>: the script's <command> fails, saying <text>.
want_fail() {
	run "$2"
	if [ "$status" -ne 0 ] && grep -qF -- "$3" "$tmp/out"; then
		passed=$((passed + 1))
	else
		failed=$((failed + 1))
		echo "int-shards-test: FAIL - $1: want a failure saying '$3', got status $status:" >&2
		sed 's/^/    /' "$tmp/out" >&2
	fi
}

# want_pass <name> <command> [<text>]: the script's <command> passes, saying
# <text> when one is given.
want_pass() {
	run "$2"
	if [ "$status" -eq 0 ] && { [ $# -lt 3 ] || grep -qF -- "$3" "$tmp/out"; }; then
		passed=$((passed + 1))
	else
		failed=$((failed + 1))
		echo "int-shards-test: FAIL - $1: want a pass${3:+ saying '$3'}, got status $status:" >&2
		sed 's/^/    /' "$tmp/out" >&2
	fi
}

# The tree as it must be passes.
fresh
want_pass "the fixtures" check "int-shards: PASS (4 tests"

# BJ.1: what check has failed on from the start.
fresh
printf '3 TestE\n' >>"$repo/test/integration/shards.txt"
want_fail "a name that is no test" check "names what is no test"
fresh
edit "$repo/test/integration/shards.txt" '/^2 TestC$/d'
want_fail "a test in no shard" check "tests in no shard"
fresh
printf '2 TestA\n' >>"$repo/test/integration/shards.txt"
want_fail "a test in two shards" check "tests in more than one shard"
fresh
printf '2 Test-E\n' >>"$repo/test/integration/shards.txt"
want_fail "a malformed line" check "lines that are not"
fresh
edit "$ci" 's/shard: \[1, 2, others\]/shard: [1, others]/'
want_fail "a matrix that is not the shards" check "runs the shards '1 others '"

# (a) a matrix exclude: or include: in a job "int".
fresh
after "$ci" "$matrix" '        exclude:'
after "$ci" '        exclude:' '          - shard: 2'
want_fail "exclude: in ci.yml's int" check "ci.yml: the job 'int' has what changes which shards run"
fresh
after "$rel" "$matrix" '        include:'
after "$rel" '        include:' '          - shard: 3'
want_fail "include: in release.yml's int" check "release.yml: the job 'int' has what changes which shards run"
fresh
after "$ci" '    name: make test-int (shard ${{ matrix.shard }})' '    continue-on-error: true'
want_fail "continue-on-error: in int" check "the job 'int' has what changes"
fresh
after "$ci" "$step" '        if: false'
want_fail "if: on the step of int" check "the job 'int' has what changes"
fresh
after "$ci" '    name: make test-int (shard ${{ matrix.shard }})' '    needs: check'
want_fail "needs: on int" check "the job 'int' has what changes"
fresh
after "$rel" "$step" '        shell: "true {0}"'
want_fail "shell: on the step of int" check "the job 'int' has what changes"
fresh
after "$ci" '    name: make test-int (shard ${{ matrix.shard }})' '    defaults:'
after "$ci" '    defaults:' '      run:'
after "$ci" '      run:' '        shell: "true {0}"'
want_fail "defaults: on int" check "the job 'int' has what changes"
fresh
after "$ci" '    name: make test-int (shard ${{ matrix.shard }})' '    env:'
after "$ci" '    env:' '      MAKEFLAGS: -n'
want_fail "env: on int" check "the job 'int' has what changes"
fresh
after "$ci" "$step" '        env:'
after "$ci" '        env:' '          MAKEFLAGS: -n'
want_fail "env: on the step of int" check "the job 'int' has what changes"
fresh
after "$rel" "$step" '        working-directory: docs'
want_fail "working-directory: on the step of int" check "the job 'int' has what changes"
fresh
after "$ci" '    name: make test-int (shard ${{ matrix.shard }})' '    container: busybox'
want_fail "container: on int" check "the job 'int' has what changes"
fresh
after "$ci" 'on: [push]' 'defaults:'
after "$ci" 'defaults:' '  run:'
after "$ci" '  run:' '    shell: "true {0}"'
want_fail "a workflow-level defaults:" check "ci.yml: a workflow-level defaults:"
fresh
after "$rel" '    tags: ["v*"]' 'env:'
after "$rel" 'env:' '  GOFLAGS: -mod=mod'
after "$rel" '  GOFLAGS: -mod=mod' '  MAKEFLAGS: -n'
want_fail "a workflow-level env: with MAKEFLAGS" check "release.yml: a workflow-level env: could change"
fresh
after "$ci" 'on: [push]' 'env: { BASH_ENV: /x }'
want_fail "a workflow-level env: with BASH_ENV, a flow map" check "a workflow-level env: could change"
fresh
after "$ci" 'on: [push]' 'env:'
after "$ci" 'env:' '  GOFLAGS: -mod=mod'
want_fail "a workflow-level env: of anything, GOFLAGS included" check "ci.yml: a workflow-level env: could change"
fresh
after "$ci" 'on: [push]' 'env:'
after "$ci" 'env:' '  "MAKEFLAGS": -n'
want_fail "a workflow-level env: with a quoted name" check "a workflow-level env: could change"
fresh
edit "$ci" 's/^      - run: make test-int INT_SHARD=\${{ matrix.shard }}$/      - run: "make test-int INT_SHARD=${{ matrix.shard }}"/'
want_fail "a quoted step" check "(unquoted, on one line, nothing more)"
# A job int that is the last job, followed by a top-level key: what follows
# is not the job.
fresh
edit "$ci" '/^  chaos:$/,$d'
printf 'concurrency:\n    if: x\n' >>"$ci"
want_pass "a top-level key after the last job" check
# An include: in another job is no concern of the shards.
fresh
after "$ci" '      - run: make test-chaos' '        include: x'
want_pass "include: in another job" check

# (b) the step of a job "int" is exactly make test-int INT_SHARD=${{ matrix.shard }}.
fresh
edit "$ci" 's/INT_SHARD=\${{ matrix.shard }}/INT_SHARD=1/'
want_fail "a fixed shard" check "ci.yml: the job 'int' runs 'run: make test-int INT_SHARD=1'"
fresh
edit "$rel" 's/^      - run: make test-int INT_SHARD=\${{ matrix.shard }}$/      - run: make test-int INT_SHARD=${{ matrix.shard }} || true/'
want_fail "a step that cannot fail" check "release.yml: the job 'int' runs"
fresh
edit "$ci" 's/^      - run: make test-int INT_SHARD=\${{ matrix.shard }}$/      - run: make test-int/'
want_fail "no shard at all" check "the job 'int' runs 'run: make test-int'"
fresh
after "$ci" "$step" '      - run: echo more'
want_fail "a second step that runs" check "not exactly one step run:"
fresh
edit "$ci" '/^      - run: make test-int INT_SHARD=/d'
want_fail "no step that runs" check "not exactly one step run:"
fresh
edit "$ci" 's/^  int:$/  integration:/'
want_fail "no job int" check "ci.yml has no job 'int'"
fresh
edit "$ci" '/^        shard: \[/d'
after "$ci" '      - run: make test-chaos' '        shard: [1, 2, others]'
want_fail "the matrix outside the job int" check "the matrix line 'shard: [...]' is not in the job 'int'"
# A named step is the same step.
fresh
edit "$ci" 's/^      - run: make test-int INT_SHARD=\${{ matrix.shard }}$/      - name: the shard\
        run: make test-int INT_SHARD=${{ matrix.shard }}/'
want_pass "a named step" check

# (c) the release's publish needs int.
fresh
edit "$rel" 's/needs: \[check, int\]/needs: [check]/'
want_fail "publish without int" check "the job 'publish' (release) does not need 'int'"
fresh
edit "$rel" 's/needs: \[check, int\]/needs: check/'
want_fail "publish needs one job, not int" check "does not need 'int'"
fresh
edit "$rel" 's/needs: \[check, int\]/needs: [check, integration]/'
want_fail "publish needs a job like int" check "does not need 'int'"
fresh
edit "$rel" 's/needs: \[check, int\]/needs:\
      - check\
      - int # the shards/'
want_pass "publish needs int, a block list" check
fresh
edit "$rel" 's/needs: \[check, int\]/needs:\
      - check/'
want_fail "publish without int, a block list" check "does not need 'int'"
fresh
edit "$rel" 's/needs: \[check, int\]/needs: ["check", "int"]/'
want_pass "publish needs int, quoted" check
fresh
edit "$rel" 's/name: publish/name: ship/'
want_fail "no job publish" check "has not exactly one job named 'publish'"
fresh
after "$rel" '    needs: [check, int]' '    if: always()'
want_fail "publish if: always()" check "the job 'publish' (release) has an if: of its own"
fresh
after "$rel" '    needs: [check, int]' "    if: startsWith(github.ref, 'refs/tags/')"
want_fail "publish with any if:" check "has an if: of its own"
fresh
after "$rel" '      - run: make release' '        if: always()'
want_pass "an if: on a step of publish" check

# (d) every line of go test -list but the last "ok" is a test name.
fresh
printf 'TestA\nTestB\nTestC\nFuzzD\nTest\303\211tat\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_fail "a test name with a non-ASCII letter" check "not a test name of ASCII letters"
fresh
printf 'TestA\nTestB\nTestC\nFuzzD\nwarning: something\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_fail "a line that is no name" check "warning: something"
fresh
printf 'TestA\nTestB\nTestC\nFuzzD\n\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_fail "a blank line" check "not a test name"
fresh
printf 'TestA\nTestB\nTestC\nFuzzD\n' >"$fake/list"
want_fail "no ok at the end" check "did not end with 'ok <package>'"
fresh
printf 'ok  \texample.com/m/test/integration\t0.1s\nTestA\nTestB\nTestC\nFuzzD\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_fail "an ok that is not last" check "not a test name"
fresh
touch "$fake/list.fail"
want_fail "go test -list fails" check "go test -list could not list"
fresh
printf 'TestA\nTestB\nTestC\nFuzzD\nExampleE\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_fail "an example in no shard" check "tests in no shard of test/integration/shards.txt - put each in one: ExampleE"
fresh
printf 'TestA\nTestB\nBenchmarkE\nTestC\nFuzzD\nok  \texample.com/m/test/integration\t0.1s\n' >"$fake/list"
want_pass "a benchmark, which go test does not run" check "int-shards: PASS (4 tests"

# (e) others: every package but test/integration, and a failing go list fails.
fresh
want_pass "the packages of others" others
if [ "$status" -eq 0 ] && [ "$(cat "$tmp/out")" = "$(printf 'example.com/m/a\nexample.com/m/z')" ]; then
	passed=$((passed + 1))
else
	failed=$((failed + 1))
	echo "int-shards-test: FAIL - others printed something else:" >&2
	sed 's/^/    /' "$tmp/out" >&2
fi
fresh
touch "$fake/golist.fail"
want_fail "go list fails" others "go list could not list the packages"
if grep -q '^example\.com/' "$tmp/out"; then
	failed=$((failed + 1))
	echo "int-shards-test: FAIL - others printed packages when go list failed" >&2
else
	passed=$((passed + 1))
fi
fresh
printf 'example.com/m/a\n' >"$fake/packages"
want_fail "go list without test/integration" others "did not list example.com/m/test/integration"
fresh
printf 'example.com/m/test/integration\n' >"$fake/packages"
want_fail "no package but test/integration" others "listed no package but test/integration"

if [ "$failed" -ne 0 ]; then
	echo "int-shards-test: FAIL - $failed of $((passed + failed)) cases" >&2
	exit 1
fi
echo "int-shards-test: PASS ($passed cases)"
