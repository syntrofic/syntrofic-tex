#!/usr/bin/env bash
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/../.." && pwd)
destination=${SYNTROFIC_TEX_FRONTEND_BUILD_DIR:-$here/dist}
if [[ -n ${SYNTROFIC_TEX_FRONTEND_SCRATCH:-} ]]; then
  scratch=$SYNTROFIC_TEX_FRONTEND_SCRATCH
  parent=${scratch%/*}
  name=${scratch##*/}
  case "$parent" in
    /tmp|/private/tmp) ;;
    *)
      printf 'SYNTROFIC_TEX_FRONTEND_SCRATCH must be a directory directly under /tmp\n' >&2
      exit 1
      ;;
  esac
  case "$name" in
    syntrofic-tex-frontend-[A-Za-z0-9._-]*) ;;
    *)
      printf 'SYNTROFIC_TEX_FRONTEND_SCRATCH name must start with syntrofic-tex-frontend-\n' >&2
      exit 1
      ;;
  esac
  if [[ -L "$scratch" || -e "$scratch" ]]; then
    if [[ -L "$scratch" || ! -d "$scratch" || ! -O "$scratch" ]]; then
      printf 'SYNTROFIC_TEX_FRONTEND_SCRATCH exists and is not an owned directory: %s\n' "$scratch" >&2
      exit 1
    fi
    rm -rf -- "$scratch"
  fi
  mkdir -m 0700 -- "$scratch"
else
  scratch=$(mktemp -d "${TMPDIR:-/tmp}/syntrofic-tex-frontend.XXXXXX")
fi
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
node <<'NODE'
const fs = require('node:fs')
const path = require('node:path')

// Apply the pinned upstream locale overlays in the isolated source tree.
// develop/bin/i18n replaces each locale from the newest version before
// applying the added strings, matching the Ayakaleaf Pro image build.
const localeDir = path.join('services', 'web', 'locales')
const patches = path.join(localeDir, 'locales_patches')
const versions = fs.readdirSync(patches, { withFileTypes: true })
  .filter(entry => entry.isDirectory() && /^v[0-9]+(?:\.[0-9]+)*$/.test(entry.name))
  .map(entry => entry.name)
  .sort((a, b) => a.localeCompare(b, 'en', { numeric: true }))
const latestVersion = versions.at(-1)
if (latestVersion) {
  const versionDir = path.join(patches, latestVersion)
  for (const locale of fs.readdirSync(versionDir)) {
    if (locale.endsWith('.json')) {
      fs.copyFileSync(path.join(versionDir, locale), path.join(localeDir, locale))
    }
  }
}
const addedDir = path.join(patches, 'added')
for (const locale of fs.readdirSync(addedDir)) {
  if (!locale.endsWith('.json') || locale === 'added-translations.json') continue
  const original = path.join(localeDir, locale)
  const base = JSON.parse(fs.readFileSync(original, 'utf8'))
  const added = JSON.parse(fs.readFileSync(path.join(addedDir, locale), 'utf8'))
  fs.writeFileSync(original, JSON.stringify({ ...base, ...added }, null, 2) + '\n')
}

// Exclude the upstream Node filestore checksum extension from the browser
// build so Yarn does not attempt a Server CE native rebuild.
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
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' \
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
