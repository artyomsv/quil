#!/bin/sh
# Print the outside contributors to credit in the next release, one markdown
# bullet each:
#
#   - @login (owner/repo#12, owner/repo#15)
#
# release.yml runs this before scripts/promote-changelog.sh, which appends the
# output to the new version section as `### Contributors`. The published release
# notes are extracted from that section, so this one place feeds both. The
# exception is a release with only `none-*` fragments: release.yml publishes
# GitHub's generated notes for it, so its list is in CHANGELOG.md alone.
#
# The pull requests come from the pending fragments: whichever commit added a
# fragment belongs to the pull request the fragment describes. So the list
# credits exactly the changes the section describes.
#
# The repository owner and bots are left out. A lookup that fails prints a
# warning and is skipped: a missing name can be added later, while a release
# stopped halfway needs manual repair. For the same reason each lookup has a time
# limit, and no new one starts once the budget is spent: what was found by then is
# still printed, ahead of the 60 seconds release.yml allows the whole script.
#
# Kept apart from promote-changelog.sh, which needs neither git nor network.
#
# Needs GITHUB_REPOSITORY (owner/repo), an authenticated `gh` and `timeout`. Works on the
# git repository of the current directory. Writes nothing to it.

set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
REPO="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must name the repository as owner/repo}"

# Seconds. Overridable for scripts/test-changelog-contributors.sh.
LOOKUP_TIMEOUT="${CONTRIBUTORS_LOOKUP_TIMEOUT:-10}"
BUDGET="${CONTRIBUTORS_BUDGET:-45}"
# Taken before the git work, which counts against the same 60 seconds.
started=$(date +%s)

warn() {
  printf '::warning::changelog contributors: %s\n' "$1" >&2
}

cd "$(git rev-parse --show-toplevel)"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The promoter owns the fragment-name grammar, so it does the filtering.
git ls-files -- changelog.d > "$work/files"
sh "$SCRIPT_DIR/promote-changelog.sh" --filter-names < "$work/files" > "$work/fragments"

: > "$work/added"
while IFS= read -r path; do
  # -1: a name used again after an earlier release means its newest addition.
  sha=$(git log -1 --no-renames --diff-filter=A --format=%H -- "$path")
  if [ -z "$sha" ]; then
    warn "no commit adds $path"
    continue
  fi
  printf '%s %s\n' "$sha" "$path" >> "$work/added"
done < "$work/fragments"

# One lookup per commit: a squash-merged pull request adds all its fragments in one.
awk '!seen[$1]++' "$work/added" > "$work/commits"

: > "$work/pulls"
while read -r sha path; do
  if [ $(($(date +%s) - started)) -ge "$BUDGET" ]; then
    warn "out of time before looking up $path and any after it"
    break
  fi
  # Through a file, not straight into the list: on an HTTP error gh prints the
  # error body to stdout.
  if timeout "$LOOKUP_TIMEOUT" gh api "repos/$REPO/commits/$sha/pulls" \
    --jq '.[] | select(.merged_at != null and .user != null) | [.user.login, .user.type, .number] | @tsv' \
    < /dev/null > "$work/answer"; then
    cat "$work/answer" >> "$work/pulls"
  else
    warn "could not find the pull request that added $path"
  fi
done < "$work/commits"

# One line per pull request, oldest first, then one bullet per person. The
# login is checked because it goes into CHANGELOG.md as it is.
LC_ALL=C sort -n -u -k3,3 "$work/pulls" | tr -d '\r' | awk -v repo="$REPO" '
  BEGIN { split(repo, part, "/"); owner = tolower(part[1]) }
  $2 != "User" || tolower($1) == owner { next }
  $1 !~ /^[A-Za-z0-9_-]+$/ || $3 !~ /^[0-9]+$/ { next }
  {
    if (!($1 in refs)) { order[++n] = $1; refs[$1] = repo "#" $3 }
    else refs[$1] = refs[$1] ", " repo "#" $3
  }
  END { for (i = 1; i <= n; i++) printf "- @%s (%s)\n", order[i], refs[order[i]] }
'
