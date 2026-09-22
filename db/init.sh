#!/usr/bin/env bash
set -euo pipefail

for v in DB_USER DB_PASS DB_NAME VOIP_DB_NAME VOIP_DB_USER VOIP_DB_PASS VOIP_GITEA_RO_USER VOIP_GITEA_RO_PASS; do
  if [[ -z "${!v:-}" ]]; then
    echo "missing required env: $v" >&2
    exit 1
  fi
done

for ident in "$DB_USER" "$DB_NAME" "$VOIP_DB_NAME" "$VOIP_DB_USER" "$VOIP_GITEA_RO_USER"; do
  if [[ ! "$ident" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
    echo "unsafe PostgreSQL identifier: $ident" >&2
    exit 1
  fi
done

# SQL-literal escaping for role passwords. Identifiers are separately validated above.
VOIP_DB_PASS_SQL=${VOIP_DB_PASS//\'/\'\'}
VOIP_GITEA_RO_PASS_SQL=${VOIP_GITEA_RO_PASS//\'/\'\'}

export PGPASSWORD="$DB_PASS"
PG=(psql -v ON_ERROR_STOP=1 -h db -U "$DB_USER")

until "${PG[@]}" -d "$DB_NAME" -Atqc 'select 1' >/dev/null 2>&1; do
  sleep 2
done

role_exists() {
  "${PG[@]}" -d "$DB_NAME" -Atqc "select 1 from pg_roles where rolname='$1'" | grep -qx 1
}

if ! role_exists "$VOIP_DB_USER"; then
  "${PG[@]}" -d "$DB_NAME" -c "CREATE ROLE \"$VOIP_DB_USER\" LOGIN PASSWORD '$VOIP_DB_PASS_SQL'"
else
  "${PG[@]}" -d "$DB_NAME" -c "ALTER ROLE \"$VOIP_DB_USER\" LOGIN PASSWORD '$VOIP_DB_PASS_SQL'"
fi

if ! role_exists "$VOIP_GITEA_RO_USER"; then
  "${PG[@]}" -d "$DB_NAME" -c "CREATE ROLE \"$VOIP_GITEA_RO_USER\" LOGIN PASSWORD '$VOIP_GITEA_RO_PASS_SQL'"
else
  "${PG[@]}" -d "$DB_NAME" -c "ALTER ROLE \"$VOIP_GITEA_RO_USER\" LOGIN PASSWORD '$VOIP_GITEA_RO_PASS_SQL'"
fi

if ! "${PG[@]}" -d "$DB_NAME" -Atqc "select 1 from pg_database where datname='$VOIP_DB_NAME'" | grep -qx 1; then
  "${PG[@]}" -d "$DB_NAME" -c "CREATE DATABASE \"$VOIP_DB_NAME\" OWNER \"$VOIP_DB_USER\""
fi

"${PG[@]}" -d "$VOIP_DB_NAME" -c "ALTER DATABASE \"$VOIP_DB_NAME\" OWNER TO \"$VOIP_DB_USER\""
"${PG[@]}" -d "$VOIP_DB_NAME" -c "GRANT CONNECT ON DATABASE \"$VOIP_DB_NAME\" TO \"$VOIP_DB_USER\""

# Read-only view of Gitea identity data. No Gitea password/hash columns are granted.
"${PG[@]}" -d "$DB_NAME" <<SQL
GRANT CONNECT ON DATABASE "$DB_NAME" TO "$VOIP_GITEA_RO_USER";
GRANT USAGE ON SCHEMA public TO "$VOIP_GITEA_RO_USER";
GRANT SELECT (id, name, lower_name, type, is_active, prohibit_login)
  ON TABLE public."user" TO "$VOIP_GITEA_RO_USER";
SQL

export PGPASSWORD="$VOIP_DB_PASS"
psql -v ON_ERROR_STOP=1 -h db -U "$VOIP_DB_USER" -d "$VOIP_DB_NAME" -f /voip-db/schema.sql

echo "VoIP database initialized"
