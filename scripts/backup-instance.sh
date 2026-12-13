#!/usr/bin/env bash
# Save pg_dump --format=custom plus the S3/image data directory (or '-' if backed up externally) and Git Bridge directory.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  printf 'usage: backup-instance.sh <backup-directory> <s3-or-image-directory|-> <git-bridge-directory|->\n' >&2
  exit 1
fi

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=instance-backup-lib.sh
source "$here/instance-backup-lib.sh"

backup=$1
images=$2
bridge=$3

require_tool pg_dump
if [[ "$images" != "-" ]]; then
  require_directory "$images" "S3/image data directory"
fi
if [[ "$bridge" != "-" ]]; then
  require_directory "$bridge" "Git Bridge directory"
fi
if [[ -e "$backup" ]]; then
  printf 'backup directory already exists: %s\n' "$backup" >&2
  exit 1
fi

load_database_url
work=$(mktemp -d "${TMPDIR:-/tmp}/syntrofic-tex-backup.XXXXXX") || exit 1
cleanup() {
  if [[ -n ${work:-} ]]; then
    rm -rf -- "$work"
  fi
}
trap cleanup EXIT

pg_dump --format=custom --no-owner --no-privileges --file "$work/database.dump"
if [[ "$images" != "-" ]]; then
  mkdir -p "$work/image-objects"
  copy_tree "$images" "$work/image-objects"
fi
if [[ "$bridge" != "-" ]]; then
  mkdir -p "$work/git-bridge"
  copy_tree "$bridge" "$work/git-bridge"
fi
write_source_identity "$work/source-identity"
chmod 700 "$work"

mkdir -p -- "$(dirname -- "$backup")"
mv -- "$work" "$backup"
work=
trap - EXIT
printf 'backed up %s to %s\n' "$PGDATABASE" "$backup"
