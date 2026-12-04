#!/bin/sh
# Checks that the connector for databases builds to the same bytes from the same source (spec 34.5: builds can be
# repeated). It builds each program twice: once here, and once from a copy of the source in another folder with an
# empty build cache, then compares their SHA-256. Anyone can run it on the published source and compare the sums
# with those published beside a release (dist/SHA256SUMS, written by build.sh).
#
# What it covers: the Go programs for each machine, as build.sh makes them. Not covered: the Mac .zip (a zip keeps
# times, and the Mac's ad-hoc mark is added after), and the connector for files (its Node part is packed by npm
# tooling). Same bytes needs the same Go version (go.mod) on both sides. The copy fetches its Go modules afresh, each
# checked against go.sum.
#
#   sh reproduce.sh
set -e
cd "$(dirname "$0")"
# The same Go for every build, wherever it runs: the same source gives the same bytes only from the same toolchain
# (checked between a Mac and a Linux machine on 2026-12-04: all six programs the same). It is go.mod's toolchain line,
# a patch release with no known vulnerability reached by the door (govulncheck, with and without -tags files).
export GOTOOLCHAIN="$(sed -n 's/^toolchain //p' go.mod)"
here=$(pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/veytriq-reproduce.XXXXXX")
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
mkdir -p "$work/source" "$work/a" "$work/b" "$work/cache" "$work/modcache"
# The copy: only what the program is built from.
cp go.mod go.sum *.go page.html "$work/source/"
cp -R payload "$work/source/"

sum() { shasum -a 256 "$1" 2>/dev/null | cut -d' ' -f1 || sha256sum "$1" | cut -d' ' -f1; }
same=0
differ=0
published=0
unlike=0
for target in windows/amd64 windows/arm64 darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os=${target%/*}; arch=${target#*/}
  flags="-s -w"
  [ "$os" = windows ] && flags="-s -w -H=windowsgui"
  out="veytriq-connector-$os-$arch"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false -ldflags "$flags" -o "$work/a/$out" .
  (cd "$work/source" && GOFLAGS=-mod=mod GOCACHE="$work/cache" GOMODCACHE="$work/modcache" CGO_ENABLED=0 GOOS=$os GOARCH=$arch \
    go build -trimpath -buildvcs=false -ldflags "$flags" -o "$work/b/$out" .)
  a=$(sum "$work/a/$out"); b=$(sum "$work/b/$out")
  if [ "$a" = "$b" ]; then
    echo "same      $a  $out"
    same=$((same + 1))
  else
    echo "DIFFERENT $a  $b  $out"
    differ=$((differ + 1))
  fi
  # The sums published with this source (CHECKSUMS.txt), where there are any.
  if [ -f "$here/CHECKSUMS.txt" ]; then
    if grep -q "^$a  $out\$" "$here/CHECKSUMS.txt"; then published=$((published + 1)); else echo "NOT AS PUBLISHED  $out"; unlike=$((unlike + 1)); fi
  fi
done
echo "$same built to the same bytes, $differ did not."
[ -f "$here/CHECKSUMS.txt" ] && echo "$published as published in CHECKSUMS.txt, $unlike not."
[ "$differ" -eq 0 ] && [ "$unlike" -eq 0 ]
