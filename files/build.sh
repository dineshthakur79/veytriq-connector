#!/bin/sh
# Builds the part that reads files into ../payload/files.zip, which the connector built with -tags files holds inside
# itself: one bundled program file and the two files the embedded PostgreSQL needs beside it. Run after npm ci:
#   sh build.sh          (../build.sh runs it for you when this folder is here)
set -e
cd "$(dirname "$0")"
rm -rf dist && mkdir -p dist/files
./node_modules/.bin/esbuild src/agent/main.ts --bundle --platform=node --target=node20 --format=esm \
  --outfile=dist/files/veytriq-files.mjs \
  --banner:js="import { createRequire as __cr } from 'node:module'; const require = __cr(import.meta.url);" \
  --external:pg-native --log-level=warning
cp node_modules/@electric-sql/pglite/dist/pglite.wasm node_modules/@electric-sql/pglite/dist/pglite.data dist/files/
mkdir -p ../payload
rm -f ../payload/files.zip
# Fixed file times and no extra fields, so the same source packs to the same bytes.
touch -t 202601010000 dist/files/*
(cd dist/files && zip -qrX ../../../payload/files.zip .)
ls -la ../payload/files.zip | awk '{printf "files part packed: %.1f MB\n", $5/1048576}'
