#!/bin/bash
set -euo pipefail

export APP_PROFILE="${APP_PROFILE:-standard}"
export DB_DRIVER="${DB_DRIVER:-postgres}"
export DB_HOST="${DB_HOST:-127.0.0.1}"
export DB_PORT="${DB_PORT:-5432}"
export DB_USER="${DB_USER:-novelbuilder}"
export DB_PASSWORD="${DB_PASSWORD:-}"
export DB_NAME="${DB_NAME:-novelbuilder}"
export REDIS_ADDR="${REDIS_ADDR:-127.0.0.1:6379}"

# ── Password auto-generation helper ──────────────────────
_ensure_password() {
    local var_name="$1"
    local persist_file="$2"
    local current_val
    local env_val

    env_val="${!var_name-}"

    # 1. Persisted file is the source of truth — always use it if it exists.
    #    This prevents env var changes from silently breaking DB connectivity.
    if [ -f "$persist_file" ] && [ -s "$persist_file" ]; then
        current_val=$(cat "$persist_file")
        printf -v "$var_name" '%s' "$current_val"
        export "$var_name"
        if [ -n "$env_val" ] && [ "$env_val" != "$current_val" ]; then
            echo "======================================================================" >&2
            echo "WARNING: ${var_name} in environment differs from persisted value." >&2
            echo "Using persisted password (what the database expects)." >&2
            echo "To change: update password in the database first, then remove ${persist_file}." >&2
            echo "======================================================================" >&2
        else
            echo "==> Loaded ${var_name} from persistent storage (${persist_file})." >&2
        fi
        return 0
    fi

    # 2. No persisted file — use env var as seed (first run with .env)
    if [ -n "$env_val" ]; then
        return 0
    fi

    # 3. No persisted file, no env var — auto-generate a strong random password
    current_val=$(openssl rand -base64 32 2>/dev/null | tr -dc 'A-Za-z0-9' | head -c 32) || true
    if [ -z "$current_val" ]; then
        current_val=$(cat /dev/urandom 2>/dev/null | tr -dc 'A-Za-z0-9' | head -c 32) || true
    fi
    if [ -z "$current_val" ]; then
        current_val=$(date +%s 2>/dev/null | sha256sum 2>/dev/null | head -c 32) || true
    fi
    if [ -z "$current_val" ]; then
        echo "ERROR: Failed to auto-generate a password for ${var_name}." >&2
        exit 64
    fi

    printf -v "$var_name" '%s' "$current_val"
    export "$var_name"
    echo "======================================================================" >&2
    echo "WARNING: ${var_name} was not set. Auto-generated a random password." >&2
    echo "The generated value will be saved and reused; it is intentionally not printed to logs." >&2
    echo "Set ${var_name} in .env to suppress this warning and use your own." >&2
    echo "======================================================================" >&2
}

_persist_password() {
    local var_name="$1"
    local persist_file="$2"
    local current_val

    current_val="${!var_name-}"
    if [ -n "$current_val" ] && [ ! -f "$persist_file" ]; then
        mkdir -p "$(dirname "$persist_file")" 2>/dev/null || true
        umask 077
        echo "$current_val" > "$persist_file" 2>/dev/null || true
        chmod 600 "$persist_file" 2>/dev/null || true
    fi
}

_ensure_password DB_PASSWORD "/var/lib/postgresql/data/.db_password"

PGDATA="/var/lib/postgresql/data"
PG_BIN="/usr/lib/postgresql/16/bin"

if [ ! -d "$PGDATA/base" ]; then
    echo "==> Initialising PostgreSQL 16..."
    mkdir -p "$PGDATA"
    chown -R postgres:postgres "$PGDATA"
    chmod 700 "$PGDATA"

    # Remove leftover .db_password from previous failed initdb runs (initdb requires empty dir)
    rm -f "$PGDATA/.db_password"

    gosu postgres "$PG_BIN/initdb" -D "$PGDATA"

    # Persist auto-generated password for future runs (after initdb so the dir is clean)
    _persist_password DB_PASSWORD "/var/lib/postgresql/data/.db_password"

    cat >> "$PGDATA/pg_hba.conf" <<'HBA'
host  all  all  127.0.0.1/32  trust
local all  all               trust
HBA

    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" -l /tmp/pg_init.log start -w
    gosu postgres psql -v ON_ERROR_STOP=1 \
        -v db_user="$DB_USER" \
        -v db_password="$DB_PASSWORD" \
        -v db_name="$DB_NAME" <<'SQL'
CREATE USER :"db_user" WITH PASSWORD :'db_password';
CREATE DATABASE :"db_name" OWNER :"db_user";
ALTER USER :"db_user" CREATEDB;
SQL
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS vector;'
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS "uuid-ossp";'
    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" stop -w
    echo "==> PostgreSQL ready. Go backend will run GORM AutoMigrate."
else
    echo "==> Existing PostgreSQL data found. Ensuring PostgreSQL extensions..."

    # Ensure password is persisted (covers upgrade from older images)
    _persist_password DB_PASSWORD "/var/lib/postgresql/data/.db_password"

    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" -l /tmp/pg_extensions.log start -w
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS vector;' 2>/dev/null || true
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS "uuid-ossp";' 2>/dev/null || true
    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" stop -w
    echo "==> PostgreSQL extensions ensured."
fi

mkdir -p /var/lib/redis
chown redis:redis /var/lib/redis 2>/dev/null || chmod 777 /var/lib/redis

for helper in /app/docker/wait-for-port.sh /app/docker/wait-for-pg.sh; do
    if [ ! -f "$helper" ]; then
        echo "ERROR: required helper script missing: $helper" >&2
        exit 1
    fi
    chmod +x "$helper" 2>/dev/null || true
done

echo "==> Starting standard services via supervisord..."
exec /usr/bin/supervisord -c /etc/supervisor/conf.d/supervisord.conf
