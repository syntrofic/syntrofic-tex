#!/usr/bin/env bash
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/../.." && pwd)
destination=${SYNTROFIC_TEX_FRONTEND_BUILD_DIR:-$here/dist}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/syntrofic-tex-frontend.XXXXXX")
scratch=$(cd -- "$scratch" && pwd -P)
trap 'rm -rf -- "$scratch"' EXIT
cp -- "$here/webpack-project-list.cjs" "$here/render-project-list.cjs" "$scratch/"
yarn=(npm exec --yes --package=@yarnpkg/cli-dist@4.18.0 -- yarn)
export CYPRESS_INSTALL_BINARY=0
export YARN_ENABLE_SCRIPTS=false
export OVERLEAF_APP_NAME="${OVERLEAF_APP_NAME:-Syntrofic TeX}"

git -C "$repo" ls-files -z -- package.json yarn.lock .yarnrc.yml .pnp.register.mjs tsconfig.backend.json .yarn libraries services tools server-ce/config/settings.js |
  tar -C "$repo" --null -T - -cf - |
  tar -C "$scratch" -xf -

cd "$scratch"
# This native checksum extension is used by the upstream Node
# filestore and is outside the browser bundle. Keep it out of the
# isolated build graph so Yarn does not attempt a Server CE native rebuild.
node <<'NODE'
const fs = require('node:fs')
const filename = 'libraries/object-persistor/package.json'
const manifest = JSON.parse(fs.readFileSync(filename, 'utf8'))
delete manifest.dependencies['fast-crc32c']
fs.writeFileSync(filename, JSON.stringify(manifest, null, 2) + '\n')

// Use the fork and version pinned by the upstream real-time service.
const realtime = JSON.parse(fs.readFileSync('services/real-time/package.json', 'utf8'))
const webFile = 'services/web/package.json'
const web = JSON.parse(fs.readFileSync(webFile, 'utf8'))
web.devDependencies['socket.io-client'] = realtime.dependencies['socket.io-client']
fs.writeFileSync(webFile, JSON.stringify(web, null, 2) + '\n')
NODE
YARN_ENABLE_IMMUTABLE_INSTALLS=false "${yarn[@]}" workspaces focus @overleaf/web overleaf

export OVERLEAF_CONFIG="$scratch/server-ce/config/settings.js"
cd "$scratch/services/web"
"${yarn[@]}" run extract-translations
"${yarn[@]}" exec webpack --config "$scratch/webpack-project-list.cjs"
"${yarn[@]}" node "$scratch/render-project-list.cjs" "$PWD" "$scratch/dist"

# Build the shared Go collaboration runtime beside the original browser assets.
wasm_assets="$scratch/dist/public/static/syntrofic-tex"
mkdir -p -- "$wasm_assets"
cd "$repo/backend"
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' \
  -o "$wasm_assets/editor.wasm" ./cmd/editor-wasm
cp -- "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$wasm_assets/wasm_exec.js"

# Replace only after all builds and template generation succeed.
case "$destination" in
  /*) ;;
  *) destination="$here/$destination" ;;
esac
if [[ -e "$destination" ]]; then
  if [[ "$destination" != "$here/dist" && ! -f "$destination/editor.gohtml" ]]; then
    printf 'Frontend build output already exists: %s\n' "$destination" >&2
    exit 1
  fi
  rm -rf -- "$destination"
fi
mv "$scratch/dist" "$destination"
