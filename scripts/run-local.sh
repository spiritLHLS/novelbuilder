#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ -d "${SCRIPT_DIR}/python-sidecar" || -d "${SCRIPT_DIR}/frontend" ]]; then
  ROOT_DIR="${SCRIPT_DIR}"
else
  ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
fi
cd "${ROOT_DIR}"

PYTHON_BIN="${PYTHON_BIN:-python3}"
SIDECAR_HOST="${SIDECAR_HOST:-127.0.0.1}"
SIDECAR_PORT="${SIDECAR_PORT:-8081}"
SERVER_HOST="${SERVER_HOST:-0.0.0.0}"
SERVER_PORT="${SERVER_PORT:-8080}"

export APP_PROFILE="${APP_PROFILE:-minimal}"
case "${APP_PROFILE}" in
  minimal)
    PROFILE_DB_DRIVER=sqlite
    PROFILE_REDIS_ENABLED=false
    PROFILE_REDIS_URL=""
    PROFILE_NEO4J_URI=""
    PROFILE_QDRANT_URL=""
    PROFILE_REQUIREMENTS=requirements-base.txt
    PROFILE_DEPENDENCY_SET=core
    ;;
  standard)
    PROFILE_DB_DRIVER=postgres
    PROFILE_REDIS_ENABLED=true
    PROFILE_REDIS_URL="redis://127.0.0.1:6379"
    PROFILE_NEO4J_URI=""
    PROFILE_QDRANT_URL=""
    PROFILE_REQUIREMENTS=requirements-base.txt
    PROFILE_DEPENDENCY_SET=core
    ;;
  heavy|complete)
    PROFILE_DB_DRIVER=postgres
    PROFILE_REDIS_ENABLED=true
    PROFILE_REDIS_URL="redis://127.0.0.1:6379"
    PROFILE_NEO4J_URI="bolt://127.0.0.1:7687"
    PROFILE_QDRANT_URL="http://127.0.0.1:6333"
    PROFILE_REQUIREMENTS=requirements.txt
    PROFILE_DEPENDENCY_SET=full
    ;;
  *)
    echo "Unsupported APP_PROFILE=${APP_PROFILE}; use minimal, standard, heavy, or complete." >&2
    exit 64
    ;;
esac
export SERVER_HOST SERVER_PORT
export SIDECAR_URL="${SIDECAR_URL:-http://${SIDECAR_HOST}:${SIDECAR_PORT}}"
export DB_DRIVER="${DB_DRIVER:-${PROFILE_DB_DRIVER}}"
export DB_HOST="${DB_HOST:-127.0.0.1}"
export DB_PORT="${DB_PORT:-5432}"
export DB_USER="${DB_USER:-novelbuilder}"
export DB_PASSWORD="${DB_PASSWORD:-}"
export DB_NAME="${DB_NAME:-novelbuilder}"
export DB_SSLMODE="${DB_SSLMODE:-disable}"
export SQLITE_PATH="${SQLITE_PATH:-${ROOT_DIR}/data/novelbuilder.db}"
export UPLOAD_DIR="${UPLOAD_DIR:-${ROOT_DIR}/data/uploads}"
export REDIS_ENABLED="${REDIS_ENABLED:-${PROFILE_REDIS_ENABLED}}"
export REDIS_URL="${REDIS_URL:-${PROFILE_REDIS_URL}}"
export NEO4J_URI="${NEO4J_URI:-${PROFILE_NEO4J_URI}}"
export QDRANT_URL="${QDRANT_URL:-${PROFILE_QDRANT_URL}}"

normalized_db_driver="$(printf '%s' "${DB_DRIVER}" | tr '[:upper:]' '[:lower:]')"
if [[ "${normalized_db_driver}" == "sqlite3" ]]; then
  normalized_db_driver=sqlite
fi
if [[ "${normalized_db_driver}" != "${PROFILE_DB_DRIVER}" ]]; then
  echo "DB_DRIVER does not match APP_PROFILE=${APP_PROFILE}; expected ${PROFILE_DB_DRIVER}." >&2
  exit 64
fi

normalized_redis_enabled="$(printf '%s' "${REDIS_ENABLED}" | tr '[:upper:]' '[:lower:]')"
case "${normalized_redis_enabled}" in
  1|true|yes|on) normalized_redis_enabled=true ;;
  0|false|no|off) normalized_redis_enabled=false ;;
  *)
    echo "REDIS_ENABLED must be a boolean." >&2
    exit 64
    ;;
esac
if [[ "${normalized_redis_enabled}" != "${PROFILE_REDIS_ENABLED}" ]]; then
  echo "REDIS_ENABLED does not match APP_PROFILE=${APP_PROFILE}; expected ${PROFILE_REDIS_ENABLED}." >&2
  exit 64
fi

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "missing command: $1" >&2
    exit 1
  fi
}

need "${PYTHON_BIN}"

if [[ "${normalized_db_driver}" == "sqlite" ]]; then
  mkdir -p "$(dirname "${SQLITE_PATH}")" "${UPLOAD_DIR}"
elif [[ "${normalized_db_driver}" == "postgres" && "${SKIP_DB_CHECK:-0}" != "1" ]]; then
  if ! timeout 3 bash -c "cat < /dev/null > /dev/tcp/${DB_HOST}/${DB_PORT}" 2>/dev/null; then
    echo "PostgreSQL is not reachable at ${DB_HOST}:${DB_PORT}." >&2
    echo "Set DB_HOST/DB_PORT/DB_USER/DB_PASSWORD/DB_NAME, or start docker compose first." >&2
    exit 65
  fi
elif [[ "${normalized_db_driver}" != "postgres" ]]; then
  echo "Unsupported DB_DRIVER=${DB_DRIVER}; use sqlite or postgres." >&2
  exit 64
fi

VENV_DIR="${PYTHON_VENV_DIR:-python-sidecar/.venv-${PROFILE_DEPENDENCY_SET}}"
if [[ ! -d "${VENV_DIR}" ]]; then
  "${PYTHON_BIN}" -m venv "${VENV_DIR}"
fi

# shellcheck disable=SC1091
source "${VENV_DIR}/bin/activate"
pip install -q --upgrade pip
pip install -q -r "python-sidecar/${PROFILE_REQUIREMENTS}"
if [[ -f "python-sidecar/novel-downloader/pyproject.toml" ]]; then
  pip install -q ./python-sidecar/novel-downloader
fi

if [[ -f "python-sidecar/runtime_capabilities.py" ]]; then
  (
    cd python-sidecar
    python - <<'PY'
from runtime_capabilities import detect_accelerators
caps = detect_accelerators()
print(f"accelerator={caps.get('selected_accelerator', 'cpu')}")
PY
  )
fi

BACKEND_BIN="${BACKEND_BIN:-${ROOT_DIR}/novelbuilder}"
if [[ "${BACKEND_BIN}" != /* ]]; then
  BACKEND_BIN="${ROOT_DIR}/${BACKEND_BIN#./}"
fi
backend_needs_build=false
if [[ ! -x "${BACKEND_BIN}" ]]; then
  backend_needs_build=true
elif [[ "${BACKEND_BIN}" == "${ROOT_DIR}/novelbuilder" && -d "${ROOT_DIR}/backend" ]] \
  && find backend -type f \( -name '*.go' -o -name go.mod -o -name go.sum \) \
    -newer "${BACKEND_BIN}" -print -quit | grep -q .; then
  backend_needs_build=true
fi
if [[ "${backend_needs_build}" == true ]]; then
  if [[ -d "${ROOT_DIR}/backend" ]]; then
    need go
    echo "building backend binary..."
    (cd backend && go build -trimpath -ldflags "-s -w -buildid= -X main.version=${VERSION:-local}" -o "${BACKEND_BIN}" ./cmd/server)
  elif [[ -x "${ROOT_DIR}/novelbuilder.exe" ]]; then
    BACKEND_BIN="${ROOT_DIR}/novelbuilder.exe"
  else
    echo "backend binary not found: ${BACKEND_BIN}" >&2
    exit 66
  fi
fi

frontend_needs_build=false
if [[ ! -f "frontend/dist/index.html" ]]; then
  frontend_needs_build=true
elif [[ -d "frontend/src" ]] \
  && find frontend/src frontend/index.html frontend/vite.config.ts frontend/package.json frontend/package-lock.json \
    -type f -newer frontend/dist/index.html -print -quit | grep -q .; then
  frontend_needs_build=true
fi
if [[ "${frontend_needs_build}" == true ]]; then
  if [[ -f "frontend/package.json" ]]; then
    need npm
    (cd frontend && npm ci --legacy-peer-deps && npm run build)
  else
    echo "frontend/dist is missing or stale and frontend source is unavailable" >&2
    exit 67
  fi
fi

sidecar_pid=""
backend_pid=""
cleanup() {
  if [[ -n "${backend_pid}" ]]; then
    kill "${backend_pid}" >/dev/null 2>&1 || true
    wait "${backend_pid}" >/dev/null 2>&1 || true
  fi
  if [[ -n "${sidecar_pid}" ]]; then
    kill "${sidecar_pid}" >/dev/null 2>&1 || true
    wait "${sidecar_pid}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

(
  cd python-sidecar
  exec uvicorn main:app --host "${SIDECAR_HOST}" --port "${SIDECAR_PORT}"
) &
sidecar_pid="$!"

echo "NovelBuilder setup page: http://127.0.0.1:${SERVER_PORT}/setup"
# Keep the supervisor alive: replacing it with the backend discards the EXIT
# trap and leaves the sidecar running against the previous database/settings.
"${BACKEND_BIN}" &
backend_pid="$!"
wait "${backend_pid}"
