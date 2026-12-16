#!/bin/bash
# Wait for configured external services; blank/disabled URLs are skipped.

set -e

profile="$(printf '%s' "${APP_PROFILE:-heavy}" | tr '[:upper:]' '[:lower:]')"
case "$profile" in
    minimal)
        expected_db=sqlite
        expected_redis=false
        expected_graph=false
        expected_vector=false
        ;;
    standard)
        expected_db=postgres
        expected_redis=true
        expected_graph=false
        expected_vector=false
        ;;
    heavy|complete)
        expected_db=postgres
        expected_redis=true
        expected_graph=true
        expected_vector=true
        ;;
    *)
        echo "ERROR: APP_PROFILE must be minimal, standard, heavy, or complete." >&2
        exit 64
        ;;
esac

actual_db="$(printf '%s' "${DB_DRIVER:-$expected_db}" | tr '[:upper:]' '[:lower:]')"
if [ "$actual_db" = sqlite3 ]; then
    actual_db=sqlite
fi
if [ "$actual_db" != "$expected_db" ]; then
    echo "ERROR: DB_DRIVER does not match APP_PROFILE=${profile}; expected ${expected_db}." >&2
    exit 64
fi

redis_raw="$(printf '%s' "${REDIS_ENABLED:-$expected_redis}" | tr '[:upper:]' '[:lower:]')"
case "$redis_raw" in
    1|true|yes|on) actual_redis=true ;;
    0|false|no|off) actual_redis=false ;;
    *)
        echo "ERROR: REDIS_ENABLED must be a boolean." >&2
        exit 64
        ;;
esac
if [ "$actual_redis" != "$expected_redis" ]; then
    echo "ERROR: REDIS_ENABLED does not match APP_PROFILE=${profile}; expected ${expected_redis}." >&2
    exit 64
fi

wait_url() {
    local env_name="$1"
    local default_port="$2"
    local service_name="$3"
    local value="${!env_name:-}"
    local normalized
    normalized="$(printf '%s' "$value" | tr '[:upper:]' '[:lower:]')"
    case "$normalized" in
        ""|0|false|off|none|disabled) return 0 ;;
    esac

    local endpoint host port
    endpoint="$(python - "$value" "$default_port" <<'PY'
import sys
from urllib.parse import urlparse

raw, default_port = sys.argv[1], int(sys.argv[2])
parsed = urlparse(raw if "://" in raw else "tcp://" + raw)
print(parsed.hostname or "127.0.0.1", parsed.port or default_port)
PY
)"
    host="${endpoint% *}"
    port="${endpoint##* }"

    local retries="${WAIT_RETRIES:-60}"
    local sleep_seconds="${WAIT_SLEEP:-2}"
    echo "==> Waiting for ${service_name} at ${host}:${port}..."
    for i in $(seq 1 "$retries"); do
        if nc -z "$host" "$port" 2>/dev/null; then
            echo "==> ${service_name} is ready (attempt ${i})."
            return 0
        fi
        sleep "$sleep_seconds"
    done
    echo "ERROR: ${service_name} did not become ready after $((retries * sleep_seconds))s" >&2
    return 1
}

if [ "$expected_db" != sqlite ]; then
    wait_url "DB_HOST" "${DB_PORT:-5432}" "postgres"
fi
if [ "$expected_redis" = true ]; then
    wait_url "REDIS_URL" 6379 "redis"
fi
if [ "$expected_vector" = true ]; then
    wait_url "QDRANT_URL" 6333 "qdrant"
fi
if [ "$expected_graph" = true ]; then
    wait_url "NEO4J_URI" 7687 "neo4j"
fi

exec "$@"
