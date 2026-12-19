#!/bin/sh
set -eu

# Take the Windows programs out of a release zip for signing, and put the
# signed ones back.
#
#   sign-windows-archive.sh extract <zip> <out-dir>
#   sign-windows-archive.sh repack  <zip> <signed-dir> <checksums.txt>
#
# repack also rewrites the zip's line in checksums.txt. The self-updater and
# scripts/install.sh both verify that file, so an old hash there would make
# every update fail. All checks run before either file changes.
#
# It does not judge the signatures: the code-signing root certificates are not
# in a Linux CA bundle. release.yml does that on Windows, before it publishes.

PROGRAMS="quil.exe quild.exe quil-activate.exe"

die() {
  printf 'sign-windows-archive: %s\n' "$1" >&2
  exit 1
}

# extract_programs <zip> <dir>: exactly the three programs, or a refusal.
extract_programs() {
  # shellcheck disable=SC2086 # the list is three fixed words
  unzip -q "$1" $PROGRAMS -d "$2" || die "$1 does not hold all of: $PROGRAMS"
  for name in $PROGRAMS; do
    [ -s "$2/$name" ] || die "$1 has no $name"
  done
}

cmd_extract() {
  [ ! -e "$2" ] || die "$2 exists already"
  mkdir -p "$2"
  extract_programs "$1" "$2"
}

cmd_repack() {
  zip_file=$1
  signed=$2
  sums=$3
  [ -f "$zip_file" ] || die "no archive $zip_file"
  [ -f "$sums" ] || die "no checksum file $sums"
  base=$(basename "$zip_file")

  lines=$(awk -v f="$base" '$2 == f { n++ } END { print n + 0 }' "$sums")
  [ "$lines" -eq 1 ] || die "$sums has $lines lines for $base, want 1"

  # Beside the archive, so the final moves are renames.
  work=$(mktemp -d "$(dirname "$zip_file")/.repack.XXXXXX")
  work=$(CDPATH='' cd -- "$work" && pwd)
  trap 'rm -rf "$work"' EXIT

  mkdir "$work/unsigned"
  extract_programs "$zip_file" "$work/unsigned"
  for name in $PROGRAMS; do
    [ -s "$signed/$name" ] || die "no signed $name in $signed"
    if cmp -s "$signed/$name" "$work/unsigned/$name"; then
      die "$name came back unchanged, so it is not signed"
    fi
  done

  cp "$zip_file" "$work/$base"
  # shellcheck disable=SC2086 # the list is three fixed words
  (cd "$signed" && zip -q -X "$work/$base" $PROGRAMS) || die "cannot update $base"
  hash=$(sha256sum "$work/$base" | cut -d' ' -f1)
  awk -v f="$base" -v h="$hash" '$2 == f { print h "  " f; next } { print }' "$sums" > "$work/checksums"

  mv "$work/$base" "$zip_file"
  mv "$work/checksums" "$sums"
}

case "${1:-}:$#" in
  extract:3) cmd_extract "$2" "$3" ;;
  repack:4) cmd_repack "$2" "$3" "$4" ;;
  *) die "usage: extract <zip> <out-dir> | repack <zip> <signed-dir> <checksums.txt>" ;;
esac
