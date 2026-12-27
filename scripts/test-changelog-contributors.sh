#!/bin/sh
set -eu

# Regression tests for scripts/changelog-contributors.sh.
#
# Real git in a throwaway repository, and a fake `gh` first on PATH that applies
# the script's own --jq filter to an API answer kept in a file named after the
# commit. Needs jq (GitHub's runners have it). No network.

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
CONTRIBUTORS="$SCRIPT_DIR/changelog-contributors.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

PASSED=0

command -v jq > /dev/null || {
  printf 'FAIL: this test needs jq\n' >&2
  exit 1
}

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

ok() {
  PASSED=$((PASSED + 1))
  printf '  ok  %s\n' "$1"
}

mkdir "$WORK/bin"
cat > "$WORK/bin/gh" <<'EOF'
#!/bin/sh
# gh api repos/<owner>/<repo>/commits/<sha>/pulls --jq <filter>
sha=${2%/pulls}
sha=${sha##*/}
printf '%s\n' "$sha" >> "$FAKE_ANSWERS/calls"
# Slow, then a good answer: only a time limit keeps it out of the list.
[ ! -f "$FAKE_ANSWERS/$sha.slow" ] || sleep 20
if [ ! -f "$FAKE_ANSWERS/$sha" ]; then
  # What the real one does on an HTTP error: the body goes to stdout.
  printf '{"message":"Not Found"}\n'
  exit 1
fi
[ "$3" = --jq ] || exit 1
jq -r "$4" "$FAKE_ANSWERS/$sha"
EOF
# git, with a delay on `git log` while $SLOW_GIT_LOG is set.
REAL_GIT=$(command -v git)
export REAL_GIT
cat > "$WORK/bin/git" <<'EOF'
#!/bin/sh
if [ "$1" = log ] && [ -n "${SLOW_GIT_LOG:-}" ]; then sleep "$SLOW_GIT_LOG"; fi
exec "$REAL_GIT" "$@"
EOF
chmod +x "$WORK/bin/gh" "$WORK/bin/git"
PATH="$WORK/bin:$PATH"
export PATH

GITHUB_REPOSITORY=acme/tool
export GITHUB_REPOSITORY

setup() {
  CASE="$WORK/$1"
  FAKE_ANSWERS="$CASE/answers"
  export FAKE_ANSWERS
  mkdir -p "$CASE/repo/changelog.d" "$FAKE_ANSWERS"
  cd "$CASE/repo"
  git init -q .
  git config user.name test
  git config user.email test@example.invalid
  git config commit.gpgsign false
  printf 'readme\n' > changelog.d/README.md
  git add -A
  git commit -q -m init
}

# add_fragment <fragment> [<json>]: commit a fragment and record the API answer
# for that commit. No answer: the lookup fails.
add_fragment() {
  printf 'text\n' > "changelog.d/$1"
  git add -A
  git commit -q -m "add $1"
  [ $# -eq 1 ] || printf '%s\n' "$2" > "$FAKE_ANSWERS/$(git rev-parse HEAD)"
}

# pull <login> <type> <number> [<merged_at>]: one pull request as the API
# returns it, merged unless the last argument is null.
pull() {
  printf '{"number":%s,"merged_at":%s,"user":{"login":"%s","type":"%s"}}' \
    "$3" "${4:-\"2026-01-01T00:00:00Z\"}" "$1" "$2"
}

# merged <fragment> [<login> <type> <number>]
merged() {
  if [ $# -eq 1 ]; then
    add_fragment "$1"
  else
    add_fragment "$1" "[$(pull "$2" "$3" "$4")]"
  fi
}

assert_output() {
  sh "$CONTRIBUTORS" > "$CASE/out" 2> "$CASE/err" || fail "$1: exited non-zero"
  printf '%s' "$2" > "$CASE/expected"
  diff -u "$CASE/expected" "$CASE/out" >&2 || fail "$1: unexpected output"
}

setup outside
merged fixed-a.md helper User 12
assert_output 'case 1' '- @helper (acme/tool#12)
'
ok '1  an outside contributor is credited with the pull request'

setup excluded
merged fixed-a.md Acme User 1
merged fixed-b.md 'renovate[bot]' Bot 2
assert_output 'case 2' ''
ok '2  the owner (in any case) and bots are left out'

setup grouped
merged fixed-z.md helper User 9
merged added-a.md second User 10
merged added-b.md helper User 100
merged fixed-y.md helper User 9
assert_output 'case 3' '- @helper (acme/tool#9, acme/tool#100)
- @second (acme/tool#10)
'
ok '3  one line per person, pull requests in number order, no duplicates'

setup lookup_fails
merged fixed-a.md
merged fixed-b.md helper User 12
assert_output 'case 4' '- @helper (acme/tool#12)
'
grep -q '^::warning::.*changelog.d/fixed-a.md' "$CASE/err" || fail 'case 4: no warning'
ok '4  a failed lookup warns and does not stop the others'

setup reused_name
merged fixed-a.md first User 1
git rm -q changelog.d/fixed-a.md
git commit -q -m release
merged fixed-a.md second User 2
assert_output 'case 5' '- @second (acme/tool#2)
'
ok '5  a fragment name used again credits its newest author'

setup nothing
assert_output 'case 6' ''
ok '6  no fragments: no output'

setup bad_login
merged fixed-a.md 'x](http://evil)' User 3
assert_output 'case 7' ''
ok '7  a login that is not a GitHub login is dropped'

setup unmerged
add_fragment fixed-a.md "[$(pull stranger User 4 null),$(pull helper User 5)]"
assert_output 'case 8' '- @helper (acme/tool#5)
'
ok '8  an unmerged pull request holding the same commit is not credited'

setup deleted_account
add_fragment fixed-a.md '[{"number":6,"merged_at":"2026-01-01T00:00:00Z","user":null}]'
assert_output 'case 9' ''
[ ! -s "$CASE/err" ] || fail 'case 9: a deleted account is not a failed lookup'
ok '9  a deleted account is skipped'

setup one_commit
printf 'text\n' > changelog.d/added-b.md
merged fixed-a.md helper User 7
assert_output 'case 10' '- @helper (acme/tool#7)
'
[ "$(wc -l < "$FAKE_ANSWERS/calls")" -eq 1 ] || fail 'case 10: more than one lookup for one commit'
ok '10 fragments added by one commit cost one lookup'

setup hangs
merged fixed-a.md stuck User 8
: > "$FAKE_ANSWERS/$(git rev-parse HEAD).slow"
merged fixed-b.md helper User 9
CONTRIBUTORS_LOOKUP_TIMEOUT=1
export CONTRIBUTORS_LOOKUP_TIMEOUT
assert_output 'case 11' '- @helper (acme/tool#9)
'
unset CONTRIBUTORS_LOOKUP_TIMEOUT
grep -q '^::warning::.*changelog.d/fixed-a.md' "$CASE/err" || fail 'case 11: no warning'
ok '11 a lookup that hangs is cut off, and the others are still credited'

setup out_of_time
merged fixed-a.md helper User 9
CONTRIBUTORS_BUDGET=0
export CONTRIBUTORS_BUDGET
assert_output 'case 12' ''
unset CONTRIBUTORS_BUDGET
grep -q '^::warning::.*out of time' "$CASE/err" || fail 'case 12: no warning'
[ ! -e "$FAKE_ANSWERS/calls" ] || fail 'case 12: a lookup started after the budget was spent'
ok '12 no lookup starts once the budget is spent, and the script still succeeds'

setup slow_history
merged fixed-a.md helper User 9
SLOW_GIT_LOG=3
CONTRIBUTORS_BUDGET=2
export SLOW_GIT_LOG CONTRIBUTORS_BUDGET
assert_output 'case 13' ''
unset SLOW_GIT_LOG CONTRIBUTORS_BUDGET
[ ! -e "$FAKE_ANSWERS/calls" ] || fail 'case 13: time spent in git did not count against the budget'
ok '13 time spent reading the git history counts against the budget'

cd "$WORK"
printf '\nPASS: %s changelog-contributors checks\n' "$PASSED"
