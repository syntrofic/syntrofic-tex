#!/usr/bin/env bash
# Restore pg_restore --exit-on-error into another database and copy the S3/image data (unless '-') and Git Bridge directories.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  printf 'usage: restore-instance.sh <backup-directory> <s3-or-image-directory|-> <git-bridge-directory|->\n' >&2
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
if [[ "$images" != "-" ]]; then
  require_directory "$backup/image-objects" "backup S3/image objects"
  require_empty_directory "$images" "S3/image data directory"
fi
if [[ "$bridge" != "-" ]]; then
  require_directory "$backup/git-bridge" "backup Git Bridge"
  require_empty_directory "$bridge" "Git Bridge directory"
fi

load_database_url
read_source_identity "$backup/source-identity"
refuse_source_database

pg_restore --exit-on-error --no-owner --no-privileges --dbname "$PGDATABASE" "$backup/database.dump"
if [[ "$images" != "-" ]]; then
  copy_tree "$backup/image-objects" "$images"
fi
if [[ "$bridge" != "-" ]]; then
  copy_tree "$backup/git-bridge" "$bridge"
fi
printf 'restored %s into %s\n' "$backup" "$PGDATABASE"
