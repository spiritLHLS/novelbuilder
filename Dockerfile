# ===========================================================
# NovelBuilder - heavy Docker image
#
# Services inside the container
#   PostgreSQL 16  :5432   — relational + pgvector
#   Redis 7        :6379   — session, queue, rate-limit and continuity cache
#   Neo4j 5 CE     :7687   — knowledge graph (Graphiti/LangGraph)
#   Qdrant 1.16    :6333   — vector store (hybrid retrieval)
#   Python sidecar :8081   — LangGraph agent + FastAPI
#   Go backend     :8080   — Gin API gateway + Vue static
# ===========================================================

# ── Build arguments used by multiple stages ─────────────
ARG CAMOUFOX_CACHE_IMAGE=python:3.11.14-slim@sha256:c8271b1f627d0068857dce5b53e14a9558603b527e46f1f901722f935b786a39
ARG PLAYWRIGHT_CACHE_IMAGE=python:3.11.14-slim@sha256:c8271b1f627d0068857dce5b53e14a9558603b527e46f1f901722f935b786a39

# ── Stage 1: Go backend ─────────────────────────────────
ARG FRONTEND_BUILD_IMAGE=node:24-bookworm-slim@sha256:01d566e8d94d8c619591d78652babfccd3c6992a3dffa9ed5ab39e11cf6c70e9

FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS go-builder

RUN apk add --no-cache git gcc musl-dev
ARG SERVER_VERSION=dev
ARG UPX_ENABLED=false
ARG GOPROXY=https://proxy.golang.org|direct

WORKDIR /build/backend
COPY backend/go.mod backend/go.sum ./
RUN attempt=1; until GOPROXY="${GOPROXY}" go mod download; do \
      if [ "$attempt" -ge 3 ]; then exit 1; fi; \
      echo "Go module download failed (attempt ${attempt}/3); retrying..." >&2; \
      sleep $((attempt * 5)); \
      attempt=$((attempt + 1)); \
    done

COPY backend/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -buildid= -X main.version=${SERVER_VERSION}" \
      -o /build/server ./cmd/server \
    && if [ "${UPX_ENABLED}" = "true" ]; then \
      (apk add --no-cache upx && upx -9 /build/server) || true; \
    fi

# ── Stage 2: Vue frontend ────────────────────────────────
FROM ${FRONTEND_BUILD_IMAGE} AS vue-builder

WORKDIR /build/frontend
COPY frontend/package.json frontend/package-lock.json* ./
RUN if [ "$(uname -m)" != "s390x" ]; then npm ci --legacy-peer-deps; fi

COPY frontend/ ./
RUN if [ "$(uname -m)" = "s390x" ]; then \
      node scripts/bundle-fingerprint.mjs verify; \
    else \
      npm run build; \
    fi

# ── Stage 3: Pull Qdrant binary ──────────────────────────
FROM qdrant/qdrant:v1.16.2@sha256:dab6de32f7b2cc599985a7c764db3e8b062f70508fb85ca074aa856f829bf335 AS qdrant-source

# ── Stage 4: Pull Neo4j distribution ────────────────────
FROM neo4j:5.24-community@sha256:2e7e4eea5bc1eec581a3097c018dfeb3747f3638e67a963c10554825c31c1425 AS neo4j-source

FROM ${CAMOUFOX_CACHE_IMAGE} AS camoufox-cache
RUN mkdir -p /root/.cache/camoufox

FROM ${PLAYWRIGHT_CACHE_IMAGE} AS playwright-cache
RUN mkdir -p /root/.cache/ms-playwright

# ── Stage 6: Runtime ─────────────────────────────────────
# novel-downloader>=3.1.0 requires Python>=3.11.  Python 3.11 narrowed
# importlib.resources MultiplexedPath.joinpath() from variadic (*descendants)
# to a single positional arg, which breaks novel-downloader at import time.
# The runtime patch in python-sidecar/main.py restores the variadic form
# before novel-downloader is first imported.
FROM python:3.11.14-slim@sha256:c8271b1f627d0068857dce5b53e14a9558603b527e46f1f901722f935b786a39
ENV PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

# ---- System packages ----
RUN apt-get update && apt-get install -y --no-install-recommends \
    # PostgreSQL 16
    gnupg curl lsb-release ca-certificates \
    && install -d /usr/share/postgresql-common/pgdg \
    && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc \
       -o /usr/share/postgresql-common/pgdg/apt.postgresql.org.asc \
    && echo "deb [signed-by=/usr/share/postgresql-common/pgdg/apt.postgresql.org.asc] \
       https://apt.postgresql.org/pub/repos/apt $(lsb_release -cs)-pgdg main" \
       > /etc/apt/sources.list.d/pgdg.list \
    && apt-get update && apt-get install -y --no-install-recommends \
       postgresql-16 postgresql-16-pgvector postgresql-client-16 \
       redis-server \
       supervisor \
       # Qdrant runtime deps (binary is glibc-based)
       libunwind8 libgcc-s1 \
       # libgomp needed by Qdrant HNSW index builds
       libgomp1 \
       # netcat for wait-for-port.sh TCP readiness checks
       netcat-openbsd \
       # gosu for privilege dropping
       gosu \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

# ---- Java 21 (for Neo4j) ----
# The pinned Neo4j source image carries its matching Temurin JRE.
COPY --from=neo4j-source /opt/java/openjdk /opt/java/openjdk
ENV JAVA_HOME=/opt/java/openjdk
ENV PATH="${JAVA_HOME}/bin:${PATH}"

# ---- Neo4j (copy from neo4j-source image) ----
ENV NEO4J_HOME=/opt/neo4j
COPY --from=neo4j-source /var/lib/neo4j ${NEO4J_HOME}
# Neo4j needs its bin dir on PATH
ENV PATH="${NEO4J_HOME}/bin:${PATH}"

# Create neo4j user and fix permissions.
# The neo4j source image ships data/logs/import as symlinks that would
# break mkdir-p; remove them unconditionally and recreate as real dirs.
RUN if ! getent group neo4j >/dev/null; then groupadd -r neo4j; fi \
    && if ! id -u neo4j >/dev/null 2>&1; then useradd -r -g neo4j -d ${NEO4J_HOME} neo4j; fi \
    && rm -rf ${NEO4J_HOME}/data ${NEO4J_HOME}/logs ${NEO4J_HOME}/run ${NEO4J_HOME}/import \
    && mkdir -p ${NEO4J_HOME}/data ${NEO4J_HOME}/logs ${NEO4J_HOME}/run ${NEO4J_HOME}/import \
    && chown -R neo4j:neo4j ${NEO4J_HOME}

# ---- Qdrant (copy binary) ----
# In the official qdrant image the executable is /qdrant/qdrant (inside a /qdrant dir)
COPY --from=qdrant-source /qdrant/qdrant /usr/local/bin/qdrant
RUN chmod +x /usr/local/bin/qdrant
# Qdrant data directory
RUN mkdir -p /var/lib/qdrant && chmod 755 /var/lib/qdrant

# ---- Python sidecar ----
ARG PIP_INDEX_URL=https://pypi.org/simple
WORKDIR /app/python-sidecar
# Install torch before the rest of the vector stack so Docker can cache the
# largest wheel layer separately. NB_ACCELERATOR=cpu uses the CPU wheel index;
# NB_ACCELERATOR=cuda uses the default PyPI wheel on amd64.
ARG TARGETARCH
ARG NB_ACCELERATOR=cpu
ARG TORCH_VERSION=2.13.0
ENV NB_ACCELERATOR=${NB_ACCELERATOR}
RUN case "${NB_ACCELERATOR}" in \
      cpu|auto) \
        pip install --no-cache-dir --no-compile "torch==${TORCH_VERSION}+cpu" --index-url https://download.pytorch.org/whl/cpu ;; \
      cuda|gpu) \
        if [ "$TARGETARCH" != "amd64" ]; then \
          echo "CUDA torch wheels are only supported for linux/amd64 in this image" >&2; exit 64; \
        fi; \
        pip install --no-cache-dir --no-compile "torch==${TORCH_VERSION}" ;; \
      *) echo "Unsupported NB_ACCELERATOR=${NB_ACCELERATOR}; use cpu or cuda" >&2; exit 64 ;; \
    esac
ARG PIP_VERSION=26.2.0
ARG SETUPTOOLS_VERSION=84.2.1
ARG WHEEL_VERSION=0.47.0
RUN python -m pip install --no-cache-dir --upgrade \
      "pip==${PIP_VERSION}" \
      "setuptools==${SETUPTOOLS_VERSION}" \
      "wheel==${WHEEL_VERSION}"
COPY python-sidecar/requirements*.txt ./
RUN pip install --no-cache-dir --no-compile -r requirements.txt
# Install Playwright Chromium and the additional GTK runtime used by the
# Firefox-based Camoufox browser for Fanqie auto-upload.
RUN python -m playwright install-deps chromium \
    && rm -rf /var/lib/apt/lists/*
RUN apt-get update \
    && apt-get install -y --no-install-recommends libgtk-3-0 libdbus-glib-1-2 \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
COPY --from=playwright-cache /root/.cache/ms-playwright /tmp/playwright-cache
RUN mkdir -p /root/.cache \
    && if find /tmp/playwright-cache -path '*/chrome-linux/chrome' -type f -perm /111 -print -quit | grep -q . \
      && find /tmp/playwright-cache -path '*/chrome-linux/headless_shell' -type f -perm /111 -print -quit | grep -q .; then \
      rm -rf /root/.cache/ms-playwright \
      && mv /tmp/playwright-cache /root/.cache/ms-playwright; \
    else \
      rm -rf /tmp/playwright-cache /root/.cache/ms-playwright \
      && python -m playwright install chromium; \
    fi \
    && python -c 'import os; from playwright.sync_api import sync_playwright; playwright = sync_playwright().start(); executable = playwright.chromium.executable_path; assert os.access(executable, os.X_OK); playwright.stop()'
COPY --from=camoufox-cache /root/.cache/camoufox /tmp/camoufox-cache
RUN rm -rf /root/.cache/camoufox \
    && if [ -s /tmp/camoufox-cache/config.json ]; then \
      mv /tmp/camoufox-cache /root/.cache/camoufox; \
    else \
      rm -rf /tmp/camoufox-cache; \
    fi \
    && if ! python -c 'import os; from camoufox.pkgman import camoufox_path; executable = camoufox_path(download_if_missing=False) / "camoufox"; assert os.access(executable, os.X_OK)'; then \
      rm -rf /root/.cache/camoufox; \
      attempt=1; \
      until timeout 600 python -m camoufox fetch \
          && python -c 'import os; from camoufox.pkgman import camoufox_path; executable = camoufox_path(download_if_missing=False) / "camoufox"; assert os.access(executable, os.X_OK)'; do \
        rm -rf /root/.cache/camoufox; \
        if [ "$attempt" -ge 3 ]; then exit 1; fi; \
        echo "Camoufox download failed (attempt ${attempt}/3); retrying..." >&2; \
        sleep $((attempt * 5)); \
        attempt=$((attempt + 1)); \
      done; \
    fi \
    && python -c 'import os; from camoufox.pkgman import camoufox_path, installed_verstr; executable = camoufox_path(download_if_missing=False) / "camoufox"; assert installed_verstr() and os.access(executable, os.X_OK)' \
    && python -c 'from camoufox.addons import DefaultAddons, maybe_download_addons; addons = []; maybe_download_addons(list(DefaultAddons), addons); assert addons' \
    && rm -rf /var/lib/apt/lists/*
ARG NOVEL_DOWNLOADER_REF=21c2c42eb7c4ee48358390caf1c306013456fe13
ARG NOVEL_DOWNLOADER_SHA256=d380bcddea674c3e3bffe30b795dcce1a92138feaf0485d3affea78d23810906
# Prefer the checked-out submodule. The fallback is pinned to the same commit
# and checksum so a shallow clone cannot execute a moving upstream branch.
COPY python-sidecar/novel-downloader ./novel-downloader
RUN if [ -f "./novel-downloader/pyproject.toml" ]; then \
        pip install --no-cache-dir --no-compile ./novel-downloader; \
    else \
        echo "WARNING: novel-downloader submodule is empty; downloading pinned commit from GitHub..." \
        && curl -fsSL --retry 3 \
           "https://github.com/spiritLHLS/novel-downloader/archive/${NOVEL_DOWNLOADER_REF}.tar.gz" \
           -o /tmp/novel-downloader.tar.gz \
        && echo "${NOVEL_DOWNLOADER_SHA256}  /tmp/novel-downloader.tar.gz" | sha256sum -c - \
        && mkdir -p /tmp/novel-downloader-fallback \
        && tar -xzf /tmp/novel-downloader.tar.gz --strip-components=1 -C /tmp/novel-downloader-fallback \
        && pip install --no-cache-dir --no-compile /tmp/novel-downloader-fallback \
        && rm -rf /tmp/novel-downloader.tar.gz /tmp/novel-downloader-fallback; \
    fi
COPY python-sidecar/ ./

# ---- Go backend ----
COPY --from=go-builder /build/server /app/server

# ---- Vue frontend ----
COPY --from=vue-builder /build/frontend/dist /app/frontend/dist
COPY harness/deepseek /app/harness/deepseek

# ---- Supervisord ----
COPY docker/supervisord.conf /etc/supervisor/conf.d/supervisord.conf

# ---- Helper scripts ----
COPY docker/wait-for-pg.sh /app/docker/wait-for-pg.sh
RUN chmod +x /app/docker/wait-for-pg.sh

COPY docker/wait-for-port.sh /app/docker/wait-for-port.sh
RUN chmod +x /app/docker/wait-for-port.sh

# ---- Entrypoint ----
COPY docker/docker-entrypoint.sh /app/docker-entrypoint.sh
RUN chmod +x /app/docker-entrypoint.sh

ENV APP_PROFILE=heavy

# Healthcheck (Go gateway)
HEALTHCHECK --interval=30s --timeout=10s --start-period=120s --retries=5 \
    CMD curl -f http://localhost:8080/api/health || exit 1

EXPOSE 8080

VOLUME ["/var/lib/postgresql/data", "/var/lib/qdrant", "/opt/neo4j/data", "/data/uploads"]

WORKDIR /app
ENTRYPOINT ["/app/docker-entrypoint.sh"]
