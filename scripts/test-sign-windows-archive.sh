#!/bin/sh
set -eu

# Regression tests for scripts/sign-windows-archive.sh. The release job runs it
# between building and publishing, where a mistake ships an unsigned program or
# a checksums.txt that fails every update. Plain text stands in for the
# programs: the script never looks inside them.

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SIGN="$SCRIPT_DIR/sign-windows-archive.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

ZIP=quil_1.2.3_windows_amd64.zip
OTHER="0000000000000000000000000000000000000000000000000000000000000000  quil_1.2.3_linux_amd64.tar.gz"
PASSED=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

ok() {
  PASSED=$((PASSED + 1))
  printf '  ok  %s\n' "$1"
}

# A refusal is exit 1 from `die`. A shell parse error exits 2 and must not
# read as one.
expect_die() {
  label=$1
  shift
  set +e
  "$@" > /dev/null 2>&1
  rc=$?
  set -e
  [ "$rc" -eq 1 ] || fail "$label: expected exit 1 (refusal), got $rc"
}

# fixture <name>: a fresh case directory holding a release zip, its
# checksums.txt and a folder of signed programs. Enters it.
fixture() {
  mkdir "$WORK/$1"
  cd "$WORK/$1"
  mkdir src signed
  for n in quil.exe quild.exe quil-activate.exe; do
    echo "unsigned $n" > "src/$n"
    echo "signed $n" > "signed/$n"
  done
  echo "the licence" > src/LICENSE
  (cd src && zip -q "../$ZIP" ./*)
  printf '%s\n' "$OTHER" > checksums.txt
  sha256sum "$ZIP" >> checksums.txt
}

# refuses <label> [checksum file]: repack refuses and changes nothing.
refuses() {
  cp "$ZIP" before.zip
  cp checksums.txt before.txt
  expect_die "$1" sh "$SIGN" repack "$ZIP" signed checksums.txt
  cmp -s "$ZIP" before.zip || fail "$1: the archive changed"
  cmp -s checksums.txt before.txt || fail "$1: checksums.txt changed"
  [ -z "$(find . -name '.repack.*')" ] || fail "$1: left a work folder behind"
  ok "$1"
}

fixture extract
sh "$SIGN" extract "$ZIP" out/unsigned
[ "$(find out/unsigned -type f | wc -l)" -eq 3 ] || fail "extract: want exactly three files"
for n in quil.exe quild.exe quil-activate.exe; do
  cmp -s "src/$n" "out/unsigned/$n" || fail "extract: $n differs"
done
ok "extract writes exactly the three programs"
expect_die "extract into an existing folder" sh "$SIGN" extract "$ZIP" out/unsigned
ok "extract refuses an existing folder"

fixture extract-missing
zip -q -d "$ZIP" quild.exe
expect_die "extract without quild.exe" sh "$SIGN" extract "$ZIP" out
ok "extract refuses an archive without quild.exe"

fixture repack
unzip -Z1 "$ZIP" | sort > names.before
sh "$SIGN" repack "$ZIP" signed checksums.txt
mkdir after
unzip -q "$ZIP" -d after
for n in quil.exe quild.exe quil-activate.exe; do
  cmp -s "signed/$n" "after/$n" || fail "repack: $n is not the signed one"
done
cmp -s src/LICENSE after/LICENSE || fail "repack: LICENSE changed"
unzip -Z1 "$ZIP" | sort > names.after
cmp -s names.before names.after || fail "repack: the list of files changed"
ok "repack replaces the three programs and nothing else"
[ "$(sed -n 1p checksums.txt)" = "$OTHER" ] || fail "repack: another archive's line changed"
[ "$(sed -n 2p checksums.txt)" = "$(sha256sum "$ZIP")" ] || fail "repack: wrong hash for the new archive"
[ "$(wc -l < checksums.txt)" -eq 2 ] || fail "repack: checksums.txt has another number of lines"
ok "repack rewrites one checksum line"

fixture signed-missing
rm signed/quil-activate.exe
refuses "repack refuses when a signed program is missing"

fixture not-signed
cp src/quild.exe signed/quild.exe
refuses "repack refuses a program that came back unchanged"

fixture no-checksum-line
printf '%s\n' "$OTHER" > checksums.txt
refuses "repack refuses a checksums.txt without the archive"

expect_die "no arguments" sh "$SIGN"
ok "no arguments is a usage error"

printf '%s checks passed\n' "$PASSED"
