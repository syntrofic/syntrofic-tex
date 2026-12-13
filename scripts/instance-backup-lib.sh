# Shared by backup-instance.sh and restore-instance.sh.
# A backup directory contains:
#   database.dump    custom-format output of pg_dump
#   image-objects/   optional copy of the S3/s3lite or SYNTROFIC_TEX_IMAGE_STORE_DIR directory
#   git-bridge/      contents of the Git Bridge directory
#   source-identity  host, port, and database name of the dump
set -euo pipefail

require_tool() {
  if ! command -v "$1" >/dev/null 2>&1; then
    printf 'required tool is not on PATH: %s\n' "$1" >&2
    exit 1
  fi
}

require_directory() {
  if [[ ! -d "$1" ]]; then
    printf '%s is not a directory: %s\n' "$2" "$1" >&2
    exit 1
  fi
}

require_empty_directory() {
  require_directory "$1" "$2"
  if [[ -n "$(find "$1" -mindepth 1 -print -quit)" ]]; then
    printf '%s is not empty: %s\n' "$2" "$1" >&2
    exit 1
  fi
}

load_database_url() {
  if [[ -z "${SYNTROFIC_TEX_DATABASE_URL:-}" ]]; then
    printf 'SYNTROFIC_TEX_DATABASE_URL is required\n' >&2
    exit 1
  fi
  require_tool python3
  local exports
  exports=$(python3 - "$SYNTROFIC_TEX_DATABASE_URL" <<'PY'
import re, shlex, sys
from urllib.parse import parse_qs, unquote, urlparse

raw = sys.argv[1]
if "\n" in raw or "\r" in raw:
    raise SystemExit("SYNTROFIC_TEX_DATABASE_URL contains a newline")

def fail(message):
    raise SystemExit(message)

def emit(host, port, user, password, database, sslmode):
    for label, value in (
        ("host", host),
        ("port", port),
        ("user", user),
        ("database", database),
        ("sslmode", sslmode),
    ):
        if value is None or "\n" in value or "\r" in value:
            fail(f"invalid database {label}")
    if host == "" or user == "" or database == "":
        fail("SYNTROFIC_TEX_DATABASE_URL needs a host, user, and database name")
    if re.fullmatch(r"[A-Za-z_][A-Za-z0-9_-]*", database) is None:
        fail("database name must start with a letter or underscore and use only letters, digits, underscores, and hyphens")
    fields = {
        "PGHOST": host,
        "PGPORT": port or "5432",
        "PGUSER": user,
        "PGDATABASE": database,
        "PGSSLMODE": sslmode or "prefer",
        "PGAPPNAME": "syntrofic-tex-instance-backup",
    }
    if password:
        fields["PGPASSWORD"] = password
    for key, value in fields.items():
        print(f"export {key}={shlex.quote(value)}")

if "://" in raw:
    parsed = urlparse(raw)
    query = parse_qs(parsed.query, keep_blank_values=True)

    def first(name):
        values = query.get(name)
        if not values:
            return ""
        return unquote(values[0])

    host = first("host") or (parsed.hostname or "")
    port = first("port") or (str(parsed.port) if parsed.port else "")
    user = unquote(parsed.username) if parsed.username else first("user")
    password = unquote(parsed.password) if parsed.password else first("password")
    database = unquote(parsed.path[1:]) if parsed.path.startswith("/") else unquote(parsed.path)
    if database == "":
        database = first("dbname")
    if "/" in database:
        fail("database name must be a single path segment")
    emit(host, port, user, password, database, first("sslmode"))
else:
    fields = {}
    for token in raw.split():
        key, separator, value = token.partition("=")
        if separator != "=" or key == "":
            fail("keyword connection string is not key=value")
        fields[key] = value
    emit(
        fields.get("host", ""),
        fields.get("port", ""),
        fields.get("user", ""),
        fields.get("password", ""),
        fields.get("dbname") or fields.get("database", ""),
        fields.get("sslmode", ""),
    )
PY
) || exit 1
  eval "$exports"
}

copy_tree() {
  local src=$1 dest=$2
  require_directory "$src" "source tree"
  require_directory "$dest" "destination tree"
  tar -C "$src" -cf - . | tar -C "$dest" -xf -
}

write_source_identity() {
  printf 'host=%s\nport=%s\ndatabase=%s\n' "$PGHOST" "$PGPORT" "$PGDATABASE" >"$1"
}

read_source_identity() {
  local file=$1 line key value
  source_host=""
  source_port=""
  source_database=""
  while IFS= read -r line || [[ -n "$line" ]]; do
    key=${line%%=*}
    value=${line#*=}
    case "$key" in
      host) source_host=$value ;;
      port) source_port=$value ;;
      database) source_database=$value ;;
      *)
        printf 'unrecognized source identity field: %s\n' "$key" >&2
        exit 1
        ;;
    esac
  done <"$file"
  if [[ -z "$source_host" || -z "$source_port" || -z "$source_database" ]]; then
    printf 'source identity is incomplete: %s\n' "$file" >&2
    exit 1
  fi
}

refuse_source_database() {
  if [[ "$PGHOST" == "$source_host" && "$PGPORT" == "$source_port" && "$PGDATABASE" == "$source_database" ]]; then
    printf 'refusing to restore into the source database %s on %s:%s\n' "$PGDATABASE" "$PGHOST" "$PGPORT" >&2
    exit 1
  fi
}
