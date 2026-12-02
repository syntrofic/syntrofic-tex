#!/usr/bin/env bash
# Restore pg_restore --exit-on-error into another database and copy both directories.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  printf 'usage: restore-instance.sh <backup-directory> <image-object-directory> <git-bridge-directory>\n' >&2
  exit 1
fi

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=instance-backup-lib.sh
source "$here/instance-backup-lib.sh"

backup=$1
images=$2
bridge=$3

require_tool pg_restore
require_directory "$backup" "backup directory"
if [[ ! -f "$backup/database.dump" || ! -f "$backup/source-identity" ]]; then
  printf 'backup directory is missing database.dump or source-identity: %s\n' "$backup" >&2
  exit 1
fi
require_directory "$backup/image-objects" "backup image objects"
require_directory "$backup/git-bridge" "backup Git Bridge"
require_empty_directory "$images" "image object directory"
require_empty_directory "$bridge" "Git Bridge directory"

load_database_url
read_source_identity "$backup/source-identity"
refuse_source_database

pg_restore --exit-on-error --no-owner --no-privileges --dbname "$PGDATABASE" "$backup/database.dump"
copy_tree "$backup/image-objects" "$images"
copy_tree "$backup/git-bridge" "$bridge"
printf 'restored %s into %s\n' "$backup" "$PGDATABASE"
