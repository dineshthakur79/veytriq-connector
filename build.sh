#!/bin/sh
# Builds the connector for each kind of machine, in two kinds of download:
#
#   The connector for databases (SQL Server, PostgreSQL, MySQL): one Go program, nothing else, never any Node.
#     dist/veytriq-connector-windows-amd64.exe       Windows 64-bit: one program, no window of its own
#     dist/veytriq-connector-windows-arm64.exe       Windows on ARM
#     dist/veytriq-connector-mac-arm64.zip           Mac with an Apple chip: "Veytriq connector.app" inside
#     dist/veytriq-connector-mac-amd64.zip           Mac with an Intel chip
#     dist/veytriq-connector-linux-amd64, -arm64     Linux: one program
#
#   The connector for files (Access, Excel, FoxPro/dBASE, CSV): the same Go program built with `-tags files`, which
#   also holds the part that reads those files (Node, packed into payload/files.zip by Veytriq's own repository).
#   Same names with "files-" after "connector":
#     dist/veytriq-connector-files-windows-amd64.exe, ...-files-mac-arm64.zip, ...-files-linux-amd64 and so on.
#   Only this download carries a Node part. Its source is not published yet, so outside Veytriq's own repository
#   only the connector for databases is built.
#
# Needs Go; the files variant also needs Node and Veytriq's repository with its packages installed. Nothing is
# downloaded. Run from anywhere:
#   sh build.sh              both kinds (the connector for databases only, where the files part is not here)
#   FILES=no sh build.sh     the connector for databases only (Go alone)
#   SKIP_PACK=yes ...                       use the payload/files.zip that is already there
#
# Node itself, for the files variant only: if a folder of runtimes is given, the right one is put inside each files
# build and nothing is needed on the person's machine:
#   NODE_RUNTIMES=/some/folder sh build.sh
# holding node-windows-amd64.exe, node-windows-arm64.exe, node-darwin-arm64, node-darwin-amd64, node-linux-amd64 and
# node-linux-arm64 (the "node" program from nodejs.org for each). This script never downloads one. Without it the
# files builds look for Node on the machine and the page says plainly what to do when it is not there.
#
# Nothing is signed: there are no certificates.
set -e
cd "$(dirname "$0")"
# The same Go for every build, wherever it runs: the same source gives the same bytes only from the same toolchain
# (checked between a Mac and a Linux machine on 2026-12-04: all six programs the same). It is go.mod's toolchain line,
# a patch release with no known vulnerability reached by the door (govulncheck, with and without -tags files).
export GOTOOLCHAIN="$(sed -n 's/^toolchain //p' go.mod)"
go test ./...
rm -rf dist && mkdir -p dist
VERSION=$(sed -n 's/^const version = "\(.*\)"/\1/p' agent.go)
# The part that reads files is packed from its source: files/ in the published source (after `npm ci` there), or
# Veytriq's own repository. With neither, the connector for databases is built alone.
PACK=""
[ -f files/build.sh ] && [ -d files/node_modules ] && PACK=files/build.sh
[ -z "$PACK" ] && [ -f ../agent/pack.sh ] && PACK=../agent/pack.sh
if [ "$FILES" != no ] && [ "$SKIP_PACK" != yes ] && [ -z "$PACK" ]; then
  echo "The part that reads files is not ready here (in files/, run npm ci first): building the connector for databases only."
  FILES=no
fi
if [ "$FILES" != no ]; then
  # SKIP_PACK=yes when payload/files.zip was made already.
  [ "$SKIP_PACK" = yes ] || sh "$PACK"
  go test -tags files ./...
fi

# build <os> <arch> <variant: "" or "files">
build() {
  os=$1; arch=$2; variant=$3; ext=""; tags=""; name="veytriq-connector"
  [ "$os" = windows ] && ext=".exe"
  [ -n "$variant" ] && { tags="-tags $variant"; name="veytriq-connector-$variant"; }
  flags="-s -w"
  [ "$os" = windows ] && flags="-s -w -H=windowsgui"
  rm -f payload/node.bin
  if [ -n "$variant" ] && [ -n "$NODE_RUNTIMES" ] && [ -f "$NODE_RUNTIMES/node-$os-$arch$ext" ]; then
    cp "$NODE_RUNTIMES/node-$os-$arch$ext" payload/node.bin
  fi
  if [ "$os" = darwin ]; then
    stage="dist/stage-$variant-$arch"
    app="$stage/Veytriq connector.app"
    mkdir -p "$app/Contents/MacOS"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build $tags -trimpath -buildvcs=false -ldflags "$flags" -o "$app/Contents/MacOS/veytriq-connector" .
    cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Veytriq connector</string>
<key>CFBundleDisplayName</key><string>Veytriq connector</string>
<key>CFBundleIdentifier</key><string>com.veytriq.connector</string>
<key>CFBundleExecutable</key><string>veytriq-connector</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleVersion</key><string>$VERSION</string>
<key>CFBundleShortVersionString</key><string>$VERSION</string>
<key>LSUIElement</key><true/>
<key>LSMinimumSystemVersion</key><string>11.0</string>
</dict></plist>
PLIST
    # An ad-hoc mark, not a certificate: it lets an Apple-chip Mac run it at all. It does not satisfy Gatekeeper.
    command -v codesign >/dev/null 2>&1 && codesign --force --deep -s - "$app" >/dev/null 2>&1 || true
    (cd "$stage" && zip -qry "../$name-mac-$arch.zip" "Veytriq connector.app")
    rm -rf "$stage"
  else
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build $tags -trimpath -buildvcs=false -ldflags "$flags" -o "dist/$name-$os-$arch$ext" .
  fi
  rm -f payload/node.bin
}

for target in windows/amd64 windows/arm64 darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os=${target%/*}; arch=${target#*/}
  build "$os" "$arch" ""
  [ "$FILES" != no ] && build "$os" "$arch" files
done
# The sums of what was built, for anyone repeating the build from the same source (reproduce.sh).
(cd dist && for f in veytriq-connector-*; do shasum -a 256 "$f" 2>/dev/null || sha256sum "$f"; done > SHA256SUMS)
ls -la dist | awk 'NR>1 && $9 != "." && $9 != ".." {printf "%-48s %.1f MB\n", $9, $5/1048576}'
