#!/bin/sh
set -eu

mkdir -p dist
go_bin=${GO:-go}
GOOS=js GOARCH=wasm "$go_bin" build -trimpath -ldflags='-s -w' -o dist/collaboration.wasm ./cmd/wasm
cp "$("$go_bin" env GOROOT)/lib/wasm/wasm_exec.js" dist/wasm_exec.js
cp web/index.html dist/index.html
./node_modules/.bin/esbuild web/app.js --bundle --format=esm --minify --outfile=dist/app.js
