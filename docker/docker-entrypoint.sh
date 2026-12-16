#!/bin/bash
set -euo pipefail

# ============================================================
# NovelBuilder docker-entrypoint.sh
# Initialises: PostgreSQL, Neo4j, Qdrant, Redis, then hands
# off to supervisord which starts all processes.
# ============================================================

# ── Defaults ─────────────────────────────────────────────
export DB_HOST="${DB_HOST:-127.0.0.1}"
export DB_PORT="${DB_PORT:-5432}"
export DB_USER="${DB_USER:-novelbuilder}"
export DB_PASSWORD="${DB_PASSWORD:-}"
export DB_NAME="${DB_NAME:-novelbuilder}"
export REDIS_ADDR="${REDIS_ADDR:-127.0.0.1:6379}"
export NEO4J_USER="${NEO4J_USER:-neo4j}"
export NEO4J_PASSWORD="${NEO4J_PASSWORD:-}"
export NEO4J_HOME="${NEO4J_HOME:-/opt/neo4j}"

# ── Password auto-generation helper ──────────────────────
# Tries to load a persisted password from file; generates a new one if missing.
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

# Persist a password to disk for future runs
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

# Resolve passwords early so they are available throughout the script.
# Persistence files live inside the data volumes so they survive rebuilds.
_ensure_password DB_PASSWORD     "/var/lib/postgresql/data/.db_password"
NEO4J_PACKAGED=false
if [ -x "${NEO4J_HOME}/bin/neo4j-admin" ] && id neo4j >/dev/null 2>&1; then
    NEO4J_PACKAGED=true
    _ensure_password NEO4J_PASSWORD "${NEO4J_HOME}/data/.neo4j_password"

    # Ensure Neo4j runtime directories exist as real directories.
    for d in "${NEO4J_HOME}/data" "${NEO4J_HOME}/logs" "${NEO4J_HOME}/run" "${NEO4J_HOME}/import"; do
        if [ -L "$d" ] || { [ -e "$d" ] && [ ! -d "$d" ]; }; then
            rm -rf "$d"
        fi
        mkdir -p "$d"
    done
    chown -R neo4j:neo4j "${NEO4J_HOME}/data" "${NEO4J_HOME}/logs" "${NEO4J_HOME}/run" "${NEO4J_HOME}/import"
else
    echo "==> Neo4j is not packaged in this profile; skipping Neo4j initialization."
fi

# ── PostgreSQL init ──────────────────────────────────────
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

    # Trust local connections
    cat >> "$PGDATA/pg_hba.conf" <<'HBA'
host  all  all  127.0.0.1/32  trust
local all  all               trust
HBA

    # Bring up temporarily for initial setup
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
    echo "==> PostgreSQL ready. Go backend will create schema with GORM AutoMigrate."
else
    # DB already initialised — start PG briefly to ensure required extensions.
    # The Go backend owns schema creation through GORM AutoMigrate.
    echo "==> Existing PostgreSQL data found. Ensuring PostgreSQL extensions..."

    # Ensure password is persisted (covers upgrade from older images)
    _persist_password DB_PASSWORD "/var/lib/postgresql/data/.db_password"

    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" -l /tmp/pg_extensions.log start -w
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS vector;' 2>/dev/null || true
    gosu postgres psql -v ON_ERROR_STOP=1 -d "$DB_NAME" -c 'CREATE EXTENSION IF NOT EXISTS "uuid-ossp";' 2>/dev/null || true
    gosu postgres "$PG_BIN/pg_ctl" -D "$PGDATA" stop -w
    echo "==> PostgreSQL extensions ensured."
fi

# ── Neo4j init ───────────────────────────────────────────
if [ "$NEO4J_PACKAGED" = true ]; then
    NEO4J_DATA="${NEO4J_HOME}/data"
    if [ ! -d "$NEO4J_DATA/databases/neo4j" ]; then
        echo "==> Initialising Neo4j 5..."
        chown -R neo4j:neo4j "${NEO4J_HOME}"

        # Persist auto-generated password for future runs
        _persist_password NEO4J_PASSWORD "${NEO4J_HOME}/data/.neo4j_password"

        # Set initial password via neo4j-admin (Neo4j 5.x syntax)
        if ! gosu neo4j "${NEO4J_HOME}/bin/neo4j-admin" dbms set-initial-password "${NEO4J_PASSWORD}" 2>/dev/null; then
            echo "ERROR: failed to set initial Neo4j password." >&2
            exit 1
        fi

        echo "==> Neo4j password set."
    fi

    # Ensure Neo4j password is persisted on upgrade from older versions too.
    _persist_password NEO4J_PASSWORD "${NEO4J_HOME}/data/.neo4j_password"
fi

# ── Qdrant init ──────────────────────────────────────────
if [ -x /usr/local/bin/qdrant ] && [ ! -d /usr/local/bin/qdrant ]; then
    QDRANT_STORAGE="/var/lib/qdrant/storage"
    if [ ! -d "$QDRANT_STORAGE" ]; then
        echo "==> Creating Qdrant storage directory..."
        mkdir -p "$QDRANT_STORAGE"
        chmod 755 /var/lib/qdrant "$QDRANT_STORAGE"
    fi
    if ! /usr/local/bin/qdrant --version >/dev/null 2>&1; then
        echo "ERROR: qdrant is packaged but cannot execute. Rebuild the image." >&2
        exit 1
    fi
else
    echo "==> Qdrant is not packaged in this profile; skipping Qdrant initialization."
fi

# ── Redis data dir ────────────────────────────────────────
mkdir -p /var/lib/redis
chown redis:redis /var/lib/redis 2>/dev/null || chmod 777 /var/lib/redis

# ── Docker helper scripts dir ───────────────────────────
mkdir -p /app/docker
if [ ! -w /app/docker ]; then
    echo "ERROR: /app/docker is not writable." >&2
    exit 1
fi

for helper in /app/docker/wait-for-port.sh /app/docker/wait-for-pg.sh; do
    if [ ! -f "$helper" ]; then
        echo "ERROR: required helper script missing: $helper" >&2
        exit 1
    fi
    chmod +x "$helper" 2>/dev/null || true
    if [ ! -x "$helper" ]; then
        echo "ERROR: helper script is not executable: $helper" >&2
        exit 1
    fi
done

# ── Wait helper (used post-startup if needed) ─────────────
wait_for_port() {
    local host="$1" port="$2" name="$3" retries="${4:-30}"
    echo "==> Waiting for $name on $host:$port..."
    for _ in $(seq 1 "$retries"); do
        if nc -z "$host" "$port" 2>/dev/null; then
            echo "   $name is up."
            return 0
        fi
        sleep 2
    done
    echo "WARNING: $name did not become available in time." >&2
    return 0   # non-fatal — supervisord will restart the process
}

# ── Start all services via supervisord ────────────────────
echo "==> Starting all services via supervisord..."
exec /usr/bin/supervisord -c /etc/supervisor/conf.d/supervisord.conf
