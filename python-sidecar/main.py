"""
NovelBuilder Python Agent Service
Handles: LangGraph agent, Neo4j graph ops, Qdrant vector ops,
         reference analysis, humanization pipeline, metrics.
"""
import asyncio
import hashlib
import json
import logging
import math
import os
import uuid
from contextlib import asynccontextmanager
from threading import RLock

from fastapi import BackgroundTasks, FastAPI, HTTPException, Request
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import JSONResponse, StreamingResponse

from analyzers.style_analyzer import StyleAnalyzer
from analyzers.narrative_analyzer import NarrativeAnalyzer
from analyzers.atmosphere_analyzer import AtmosphereAnalyzer
from analyzers.plot_extractor import PlotExtractor
from humanizer.pipeline import HumanizationPipeline
from humanizer.metrics import PerplexityBurstinessEstimator
from api_models import (
    AgentRunRequest,
    BatchAgentAckRequest,
    BatchAgentRunRequest,
)
from app_config import parse_allowed_origins
from agent.language import default_continue_prompt
from agent.prose_quality import split_narrative_paragraphs
from db_compat import SQLiteCompatConnection
from runtime_capabilities import (
    deployment_database_driver,
    deployment_feature_enabled,
    detect_accelerators,
    detect_runtime_capabilities,
)
from llm_provider_error import (
    LLMProviderError,
    LLMSemanticOutputError,
    llm_provider_error_payload,
    llm_semantic_output_error_payload,
)
from llm_http_pool import close_async_clients, close_sync_clients
from logging_safety import install_sensitive_log_redaction
from redis_pool import close_redis_client

try:
    import psycopg2
    import psycopg2.extras
except ImportError:  # PostgreSQL is optional in the SQLite profile.
    psycopg2 = None

logging.basicConfig(level=logging.INFO)
install_sensitive_log_redaction()
logger = logging.getLogger("python-agent")
# Suppress benign Neo4j schema-discovery warnings (empty DB, missing labels/props)
logging.getLogger("neo4j.notifications").setLevel(logging.ERROR)

# ── DB connection pool (for legacy analyze endpoint) ──────────────────────────
_db_pool = None
_db_pool_lock = RLock()

def _db_driver() -> str:
    return deployment_database_driver()

def _env_int_min(name: str, default: int, minimum: int) -> int:
    try:
        value = int(os.getenv(name, str(default)))
    except (TypeError, ValueError):
        value = default
    return max(value, minimum)

def get_db():
    global _db_pool
    if _db_driver() in ("sqlite", "sqlite3"):
        return SQLiteCompatConnection(os.getenv("SQLITE_PATH", "/data/novelbuilder.db"))
    if psycopg2 is None:
        raise RuntimeError("psycopg2 is required when DB_DRIVER=postgres")
    # db_memory runs its bounded relational queries in worker threads. Serialize
    # first use so concurrent requests cannot each allocate an abandoned pool.
    # Never wait for a connection while holding this lock: a saturated pool
    # needs another worker to enter put_db and return one.
    with _db_pool_lock:
        if _db_pool is None:
            from psycopg2 import pool as pg_pool
            minconn = _env_int_min("SIDECAR_DB_MIN_CONNS", 5, 5)
            maxconn = max(_env_int_min("SIDECAR_DB_MAX_CONNS", 20, 20), minconn)
            _db_pool = pg_pool.ThreadedConnectionPool(
                minconn=minconn,
                maxconn=maxconn,
                host=os.getenv("DB_HOST", "127.0.0.1"),
                port=int(os.getenv("DB_PORT", "5432")),
                dbname=os.getenv("DB_NAME", "novelbuilder"),
                user=os.getenv("DB_USER", "novelbuilder"),
                password=os.getenv("DB_PASSWORD", ""),
                options="-c client_encoding=UTF8",
            )
        pool = _db_pool
    return pool.getconn()


def sidecar_bind_host() -> str:
    """Keep unauthenticated sidecar routes private unless explicitly exposed."""
    return os.getenv("SIDECAR_HOST", "127.0.0.1").strip() or "127.0.0.1"

def put_db(conn):
    global _db_pool
    if _db_driver() in ("sqlite", "sqlite3"):
        conn.close()
        return
    with _db_pool_lock:
        if _db_pool is not None:
            _db_pool.putconn(conn)
            return
    # Lifespan shutdown has already detached and closed the pool. Do not leave
    # a checked-out connection open if a late worker finishes during shutdown.
    conn.close()


def _close_db_pool() -> None:
    """Detach the pool before closing it so no connection is returned to it."""
    global _db_pool
    with _db_pool_lock:
        pool, _db_pool = _db_pool, None
        if pool is not None and hasattr(pool, "closeall"):
            pool.closeall()

# ── Lazy-init singletons ──────────────────────────────────────────────────────
_neo4j_client = None
_qdrant_store = None

def _service_enabled(env_name: str) -> bool:
    if env_name not in os.environ:
        return True
    raw = os.getenv(env_name, "").strip().lower()
    return raw not in ("", "0", "false", "off", "none", "disabled")

def neo4j_enabled() -> bool:
    return deployment_feature_enabled("graph") and _service_enabled("NEO4J_URI")

def qdrant_enabled() -> bool:
    return deployment_feature_enabled("vector") and _service_enabled("QDRANT_URL")

def get_neo4j():
    if not neo4j_enabled():
        raise HTTPException(status_code=503, detail="Neo4j is disabled for this deployment profile")
    global _neo4j_client
    if _neo4j_client is None:
        from graph_store.neo4j_client import Neo4jClient
        _neo4j_client = Neo4jClient.get_instance()
    return _neo4j_client

def get_qdrant():
    if not qdrant_enabled():
        raise HTTPException(status_code=503, detail="Qdrant is disabled for this deployment profile")
    global _qdrant_store
    if _qdrant_store is None:
        from vector_store.qdrant_store import QdrantStore
        _qdrant_store = QdrantStore.get_instance()
    return _qdrant_store

# ── In-memory agent session store ─────────────────────────────────────────────
# For production use Redis; this suffices for single-container deployment.
_agent_sessions: dict[str, dict] = {}
_batch_sessions: dict[str, dict] = {}
_SESSION_TTL_SECONDS = 3600  # 1 hour
_AGENT_STREAM_MAX_SECONDS = _env_int_min("AGENT_STREAM_MAX_SECONDS", 86400, 300)
_BATCH_AGENT_ACK_TIMEOUT_SECONDS = _env_int_min("AGENT_BATCH_ACK_TIMEOUT_SECONDS", 3600, 30)
_SESSION_CLEANUP_INTERVAL_SECONDS = int(os.getenv("AGENT_SESSION_CLEANUP_INTERVAL_SECONDS", "300"))
_MAX_AGENT_SESSIONS = _env_int_min("AGENT_MAX_STORED_SESSIONS", 256, 8)
_MAX_PENDING_AGENT_SESSIONS = _env_int_min("AGENT_MAX_PENDING_SESSIONS", 32, 1)
_agent_run_semaphore = asyncio.Semaphore(_env_int_min("AGENT_MAX_CONCURRENT_SESSIONS", 4, 1))
_session_lock = asyncio.Lock()
_TERMINAL_SESSION_STATUSES = {"done", "error"}


def _prune_terminal_sessions_locked(now: float, force_capacity: bool = False) -> None:
    for store in (_agent_sessions, _batch_sessions):
        expired = [
            sid for sid, session in store.items()
            if session.get("status") in _TERMINAL_SESSION_STATUSES
            and now - session.get("_finished_at", session.get("_created_at", now)) > _SESSION_TTL_SECONDS
        ]
        for sid in expired:
            store.pop(sid, None)

    if not force_capacity:
        return
    terminal = sorted(
        (
            (session.get("_finished_at", session.get("_created_at", now)), store, sid)
            for store in (_agent_sessions, _batch_sessions)
            for sid, session in store.items()
            if session.get("status") in _TERMINAL_SESSION_STATUSES
        ),
        key=lambda item: item[0],
    )
    while len(_agent_sessions) + len(_batch_sessions) >= _MAX_AGENT_SESSIONS and terminal:
        _, store, sid = terminal.pop(0)
        store.pop(sid, None)


async def _register_agent_session(
    store: dict[str, dict], session_id: str, state: dict, request_fingerprint: str,
) -> bool:
    import time
    async with _session_lock:
        _prune_terminal_sessions_locked(time.time(), force_capacity=True)
        for session_store in (_agent_sessions, _batch_sessions):
            existing = session_store.get(session_id)
            if existing is None:
                continue
            if session_store is not store or existing.get("_request_fingerprint") != request_fingerprint:
                raise HTTPException(status_code=409, detail="request_id is already used by another agent request")
            return False
        pending = sum(
            session.get("status") in {"queued", "running"}
            for session_store in (_agent_sessions, _batch_sessions)
            for session in session_store.values()
        )
        if pending >= _MAX_PENDING_AGENT_SESSIONS:
            raise HTTPException(status_code=429, detail="Agent session queue is full; retry later")
        if len(_agent_sessions) + len(_batch_sessions) >= _MAX_AGENT_SESSIONS:
            raise HTTPException(status_code=429, detail="Agent session store is full; retry later")
        state["_request_fingerprint"] = request_fingerprint
        store[session_id] = state
        return True


def _agent_request_fingerprint(req: AgentRunRequest | BatchAgentRunRequest) -> str:
    payload = req.model_dump(mode="json", exclude={"request_id"})
    encoded = json.dumps(
        payload, ensure_ascii=False, sort_keys=True, separators=(",", ":"),
    ).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


_AGENT_ERROR_METADATA_FIELDS = (
    "error_code",
    "provider_status",
    "retry_after_seconds",
    "preserve_task_attempt",
)


def _mark_session_finished(
    session: dict,
    status: str,
    error: str | dict | None = None,
) -> None:
    import time
    session["status"] = status
    for key in _AGENT_ERROR_METADATA_FIELDS:
        session.pop(key, None)
    if isinstance(error, dict):
        session["error"] = str(error.get("error") or "agent execution failed")
        error_code = str(error.get("error_code") or "").strip()
        if error_code:
            session["error_code"] = error_code
        provider_status = int(error.get("provider_status") or 0)
        if provider_status:
            session["provider_status"] = provider_status
        try:
            retry_after_seconds = float(error.get("retry_after_seconds") or 0.0)
        except (TypeError, ValueError):
            retry_after_seconds = 0.0
        if math.isfinite(retry_after_seconds) and retry_after_seconds > 0:
            session["retry_after_seconds"] = min(retry_after_seconds, 86_400.0)
        if bool(error.get("preserve_task_attempt")):
            session["preserve_task_attempt"] = True
    else:
        session["error"] = error
    session["_finished_at"] = time.time()


def _safe_agent_session_error(exc: BaseException) -> dict:
    """Keep safe machine-readable model failures in asynchronous session state."""
    if isinstance(exc, LLMProviderError):
        payload = llm_provider_error_payload(exc)
        result = {
            "error": payload["detail"],
            "error_code": payload["error_code"],
            "provider_status": payload["provider_status"],
        }
        if payload.get("retry_after_seconds"):
            result["retry_after_seconds"] = payload["retry_after_seconds"]
        if payload.get("preserve_task_attempt"):
            result["preserve_task_attempt"] = True
        return result
    if isinstance(exc, LLMSemanticOutputError):
        payload = llm_semantic_output_error_payload(exc)
        return {
            "error": payload["detail"],
            "error_code": payload["error_code"],
        }
    if str(exc) in {
        "agent returned an empty chapter",
        "agent session cancelled",
        "batch agent session cancelled",
    }:
        return {"error": str(exc)}
    return {"error": f"agent execution failed ({type(exc).__name__})"}


def _safe_agent_session_exception(exc: BaseException) -> str:
    """Compatibility string view used by logs and older tests."""
    return str(_safe_agent_session_error(exc)["error"])


def _public_agent_error_metadata(session: dict) -> dict:
    return {
        key: session[key]
        for key in _AGENT_ERROR_METADATA_FIELDS
        if session.get(key) not in (None, "", 0)
    }


async def _wait_for_batch_ack(session: dict, chapter_num: int) -> None:
    """Wait until the backend has committed and reviewed one batch chapter."""
    acknowledged: set[int] = session["_acknowledged"]
    event: asyncio.Event = session["_ack_event"]
    if chapter_num in acknowledged:
        return
    deadline = asyncio.get_running_loop().time() + _BATCH_AGENT_ACK_TIMEOUT_SECONDS
    while chapter_num not in acknowledged:
        if session.get("_cancel_requested"):
            raise RuntimeError("batch agent session cancelled")
        remaining = deadline - asyncio.get_running_loop().time()
        if remaining <= 0:
            raise TimeoutError(
                f"backend did not acknowledge chapter {chapter_num} within "
                f"{_BATCH_AGENT_ACK_TIMEOUT_SECONDS} seconds"
            )
        event.clear()
        if chapter_num in acknowledged:
            return
        if session.get("_cancel_requested"):
            raise RuntimeError("batch agent session cancelled")
        await asyncio.wait_for(event.wait(), timeout=remaining)


def _apply_batch_ack_evidence(
    runtime_short_term: list[str],
    runtime_summaries: list[dict],
    chapter_num: int,
    evidence: dict,
) -> tuple[list[str], list[dict]]:
    """Advance batch memory from the backend's reviewed canonical chapter."""
    final_text = str(evidence.get("final_text") or "").strip()
    summary = str(evidence.get("chapter_summary") or "").strip()
    if not final_text or not summary:
        raise RuntimeError(f"acknowledgement for chapter {chapter_num} lacks canonical evidence")

    paragraphs = split_narrative_paragraphs(final_text)
    runtime_short_term = (runtime_short_term + paragraphs[-5:])[-5:]
    runtime_summaries = (
        runtime_summaries
        + [{"chapter_num": chapter_num, "summary": summary}]
    )[-20:]
    return runtime_short_term, runtime_summaries


async def _cleanup_expired_sessions() -> None:
    """Remove completed/failed sessions older than TTL to prevent memory leak."""
    import time
    now = time.time()
    async with _session_lock:
        _prune_terminal_sessions_locked(now)


async def _session_cleanup_loop() -> None:
    while True:
        await asyncio.sleep(max(30, _SESSION_CLEANUP_INTERVAL_SECONDS))
        try:
            await _cleanup_expired_sessions()
        except Exception as exc:
            logger.warning("session cleanup loop failed: %s", repr(exc), exc_info=True)

@asynccontextmanager
async def lifespan(app: FastAPI):
    # Uvicorn may install its process handlers after this module is imported.
    # Attach the filter again at lifespan start so tracebacks cannot bypass the
    # startup-time redaction installation.
    install_sensitive_log_redaction()
    logger.info("Agent service starting up...")
    logger.info("runtime accelerator selection: %s", json.dumps(detect_accelerators(), ensure_ascii=False))
    logger.info("runtime capability selection: %s", json.dumps(detect_runtime_capabilities(), ensure_ascii=False))
    cleanup_task = asyncio.create_task(_session_cleanup_loop())
    # Warm up Neo4j schema
    if neo4j_enabled():
        try:
            neo4j = get_neo4j()
            await neo4j.ensure_schema()
            logger.info("Neo4j schema ensured")
        except Exception as exc:
            logger.warning("Neo4j schema init failed (may retry): %s", repr(exc), exc_info=True)
    else:
        logger.warning("Neo4j disabled by deployment profile")
    yield
    logger.info("Agent service shutting down...")
    cleanup_task.cancel()
    try:
        await cleanup_task
    except asyncio.CancelledError:
        pass
    try:
        from agent.nodes.memory import close_graphiti_cache

        await close_graphiti_cache()
    except Exception as exc:
        logger.debug("Graphiti client shutdown failed: %s", repr(exc), exc_info=True)
    try:
        from routes_fanqie import shutdown_browser

        await shutdown_browser()
    except Exception as exc:
        logger.debug("Browser automation shutdown failed: %s", type(exc).__name__)
    # Close Neo4j driver
    try:
        if _neo4j_client is not None:
            await _neo4j_client.close()
    except Exception:
        pass
    await close_async_clients()
    close_sync_clients()
    close_redis_client()
    # Close DB pool
    _close_db_pool()

app = FastAPI(title="NovelBuilder Agent Service", version="2.0.0", lifespan=lifespan)


@app.exception_handler(LLMProviderError)
async def llm_provider_error_handler(_request: Request, exc: LLMProviderError) -> JSONResponse:
    status_code = exc.status_code if 400 <= exc.status_code < 600 else 502
    return JSONResponse(status_code=status_code, content=llm_provider_error_payload(exc))


@app.exception_handler(LLMSemanticOutputError)
async def llm_semantic_output_error_handler(
    _request: Request, exc: LLMSemanticOutputError,
) -> JSONResponse:
    return JSONResponse(status_code=502, content=llm_semantic_output_error_payload(exc))


@app.get("/runtime/capabilities")
async def runtime_capabilities():
    return detect_runtime_capabilities()
app.add_middleware(
    CORSMiddleware,
    allow_origins=parse_allowed_origins(),
    allow_methods=["*"],
    allow_headers=["*"],
)

# Analyzers (legacy)
style_analyzer = StyleAnalyzer()
narrative_analyzer = NarrativeAnalyzer()
atmosphere_analyzer = AtmosphereAnalyzer()
plot_extractor = PlotExtractor()
humanizer = HumanizationPipeline()
metrics_estimator = PerplexityBurstinessEstimator()

# ═══════════════════════════════════════════════════════════════════════════════
# HEALTH
# ═══════════════════════════════════════════════════════════════════════════════
@app.get("/health")
async def health():
    return {"status": "ok", "service": "novelbuilder-agent"}

# ═══════════════════════════════════════════════════════════════════════════════
# AGENT ENDPOINTS
# ═══════════════════════════════════════════════════════════════════════════════

@app.post("/agent/run")
async def agent_run(req: AgentRunRequest, background_tasks: BackgroundTasks):
    """
    Start a LangGraph agent session asynchronously.
    Returns immediately with session_id; client polls /agent/status/{sid}.
    """
    import time
    await _cleanup_expired_sessions()
    session_id = req.request_id or str(uuid.uuid4())
    created = await _register_agent_session(_agent_sessions, session_id, {
        "status": "queued",
        "project_id": req.project_id,
        "progress": [],
        "result": None,
        "error": None,
        "_created_at": time.time(),
    }, _agent_request_fingerprint(req))
    if not created:
        return {"session_id": session_id, "status": _agent_sessions[session_id]["status"]}

    async def _run():
        async with _agent_run_semaphore:
            session = _agent_sessions.get(session_id)
            if session is None:
                return
            if session.get("_cancel_requested"):
                return
            session["_task"] = asyncio.current_task()
            session["status"] = "running"
            try:
                from agent.graph import run_agent
                from agent.state import AgentState

                initial: AgentState = {
                    "project_id": req.project_id,
                    "language": req.language,
                    "session_id": session_id,
                    "task_type": req.task_type,
                    "user_prompt": req.user_prompt,
                    "chapter_num": req.chapter_num,
                    "outline_hint": req.outline_hint,
                    "style_profile": req.style_profile,
                    "llm_config": req.llm_config,
                    "max_retries": req.max_retries,
                    "min_quality_score": req.min_quality_score,
                    "messages": [],
                    "retry_count": 0,
                    "done": False,
                }

                final = await run_agent(initial)
                if session.get("_cancel_requested"):
                    return
                if final.get("error"):
                    raise RuntimeError(str(final["error"]))
                final_text = final.get("final_text", final.get("draft", ""))
                if not str(final_text or "").strip():
                    raise RuntimeError("agent returned an empty chapter")

                session["result"] = {
                    "final_text": final_text,
                    "chapter_summary": final.get("chapter_summary", ""),
                    "quality_score": final.get("quality_score", 0.0),
                    "quality_issues": final.get("quality_issues", []),
                }
                _mark_session_finished(session, "done")
            except asyncio.CancelledError:
                _mark_session_finished(session, "error", "agent session cancelled")
            except Exception as exc:
                error_fields = _safe_agent_session_error(exc)
                logger.error("Agent session %s failed: %s", session_id, error_fields["error"])
                _mark_session_finished(session, "error", error_fields)

    background_tasks.add_task(_run)
    return {"session_id": session_id, "status": "queued"}


@app.get("/agent/status/{session_id}")
async def agent_status(session_id: str):
    """Poll agent session status."""
    session = _agent_sessions.get(session_id)
    if session is None:
        raise HTTPException(status_code=404, detail="Session not found")
    return {key: value for key, value in session.items() if not key.startswith("_")}


@app.get("/agent/stream/{session_id}")
async def agent_stream(session_id: str):
    """SSE stream for agent progress updates."""
    # Return 404 immediately if the session doesn't exist yet to avoid
    # a silent 5-minute spin.
    if session_id not in _agent_sessions:
        raise HTTPException(status_code=404, detail="Session not found")

    async def event_gen():
        prev_len = 0
        for elapsed in range(_AGENT_STREAM_MAX_SECONDS):
            session = _agent_sessions.get(session_id, {})
            progress = session.get("progress", [])
            if len(progress) > prev_len:
                for msg in progress[prev_len:]:
                    yield f"data: {json.dumps(msg, ensure_ascii=False)}\n\n"
                prev_len = len(progress)
            if session.get("status") in ("done", "error"):
                final = {"status": session["status"],
                         "result": session.get("result"),
                         "error": session.get("error"),
                         **_public_agent_error_metadata(session)}
                yield f"data: {json.dumps(final, ensure_ascii=False)}\n\n"
                break
            if elapsed > 0 and elapsed % 15 == 0:
                yield ": heartbeat\n\n"
            await asyncio.sleep(1)

    return StreamingResponse(event_gen(), media_type="text/event-stream",
                             headers={"Cache-Control": "no-cache",
                                      "X-Accel-Buffering": "no"})


@app.post("/agent/batch-run")
async def agent_batch_run(req: BatchAgentRunRequest, background_tasks: BackgroundTasks):
    """Start a sequential multi-chapter generation session.

    Returns immediately; poll /agent/batch-status/{batch_id} or subscribe to
    /agent/batch-stream/{batch_id} for progress.
    """
    import time
    await _cleanup_expired_sessions()
    if not req.chapter_nums:
        raise HTTPException(status_code=400, detail="chapter_nums must not be empty")

    batch_id = req.request_id or str(uuid.uuid4())
    created = await _register_agent_session(_batch_sessions, batch_id, {
        "status": "queued",
        "project_id": req.project_id,
        "total": len(req.chapter_nums),
        "completed": 0,
        "current_chapter": None,
        "chapters": {},
        "awaiting_ack": None,
        "error": None,
        "_created_at": time.time(),
        "_acknowledged": set(),
        "_ack_evidence": {},
        "_ack_digests": {},
        "_ack_event": asyncio.Event(),
    }, _agent_request_fingerprint(req))
    if not created:
        session = _batch_sessions[batch_id]
        return {
            "batch_id": batch_id,
            "status": session["status"],
            "total": session["total"],
        }

    async def _run():
        session = _batch_sessions.get(batch_id)
        if session is None or session.get("_cancel_requested"):
            return
        session["_task"] = asyncio.current_task()
        session["status"] = "running"
        failed_count = 0
        failure_fields: dict | None = None
        runtime_short_term: list[str] = []
        runtime_summaries: list[dict] = []
        try:
            from agent.graph import run_agent
            from agent.state import AgentState

            for chapter_num in req.chapter_nums:
                if session.get("_cancel_requested"):
                    raise RuntimeError("batch agent session cancelled")
                session["current_chapter"] = chapter_num
                hint = req.outline_hints.get(str(chapter_num), "")

                initial: AgentState = {
                    "project_id": req.project_id,
                    "language": req.language,
                    "session_id": f"{batch_id}:ch{chapter_num}",
                    "task_type": "generate_chapter",
                    "user_prompt": hint or default_continue_prompt(req.language),
                    "chapter_num": chapter_num,
                    "outline_hint": hint,
                    "style_profile": req.style_profile or {},
                    "llm_config": req.llm_config,
                    "max_retries": req.max_retries,
                    "min_quality_score": req.min_quality_score,
                    "runtime_short_term": list(runtime_short_term),
                    "runtime_summaries": list(runtime_summaries),
                    "messages": [],
                    "retry_count": 0,
                    "done": False,
                }

                try:
                    # A batch may wait for the backend's canonical review for a
                    # long time. Limit only the model call so another project
                    # can use an available generation slot while this waits.
                    async with _agent_run_semaphore:
                        final = await run_agent(initial)
                    if session.get("_cancel_requested"):
                        raise RuntimeError("batch agent session cancelled")
                    if final.get("error"):
                        raise RuntimeError(str(final["error"]))
                    final_text = final.get("final_text", final.get("draft", ""))
                    if not str(final_text or "").strip():
                        raise RuntimeError("agent returned an empty chapter")
                    ch_result = {
                        "chapter_num": chapter_num,
                        "status": "done",
                        "final_text": final_text,
                        "chapter_summary": final.get("chapter_summary", ""),
                        "quality_score": final.get("quality_score", 0.0),
                        "quality_issues": final.get("quality_issues", []),
                    }
                except Exception as ch_exc:
                    failed_count += 1
                    failure_fields = _safe_agent_session_error(ch_exc)
                    logger.error(
                        "Batch chapter %d failed in batch %s: %s",
                        chapter_num, batch_id, failure_fields["error"],
                    )
                    ch_result = {
                        "chapter_num": chapter_num,
                        "status": "error",
                        **failure_fields,
                    }

                session["chapters"][str(chapter_num)] = ch_result
                session["completed"] += 1
                if ch_result["status"] == "error":
                    break
                # The backend's unified review may regenerate this chapter.
                # Do not assemble the next chapter from stale pre-review text.
                session["awaiting_ack"] = chapter_num
                await _wait_for_batch_ack(session, chapter_num)
                evidence = session["_ack_evidence"].pop(chapter_num, None)
                runtime_short_term, runtime_summaries = _apply_batch_ack_evidence(
                    runtime_short_term, runtime_summaries, chapter_num, evidence or {},
                )
                ch_result["final_text"] = evidence["final_text"]
                ch_result["chapter_summary"] = evidence["chapter_summary"]
                session["chapters"][str(chapter_num)] = ch_result
                session["awaiting_ack"] = None

            if failed_count:
                _mark_session_finished(
                    session,
                    "error",
                    failure_fields or {"error": f"{failed_count} chapter(s) failed"},
                )
            else:
                _mark_session_finished(session, "done")
        except asyncio.CancelledError:
            _mark_session_finished(session, "error", "batch agent session cancelled")
        except Exception as exc:
            error_fields = _safe_agent_session_error(exc)
            logger.error("Batch session %s failed: %s", batch_id, error_fields["error"])
            _mark_session_finished(session, "error", error_fields)

    background_tasks.add_task(_run)
    return {
        "batch_id": batch_id,
        "status": "queued",
        "total": len(req.chapter_nums),
    }


@app.get("/agent/batch-status/{batch_id}")
async def agent_batch_status(batch_id: str):
    """Poll batch generation session status."""
    session = _batch_sessions.get(batch_id)
    if session is None:
        raise HTTPException(status_code=404, detail="Batch session not found")
    return {k: v for k, v in session.items() if not k.startswith("_")}


@app.post("/agent/batch-ack/{batch_id}")
async def agent_batch_ack(batch_id: str, req: BatchAgentAckRequest):
    """Idempotently release a batch after backend persistence and review."""
    session = _batch_sessions.get(batch_id)
    if session is None:
        raise HTTPException(status_code=404, detail="Batch session not found")
    if req.batch_id != batch_id:
        raise HTTPException(status_code=409, detail="Acknowledgement batch does not match path")
    if session.get("project_id") != req.project_id:
        raise HTTPException(status_code=409, detail="Acknowledgement project does not own this batch")
    chapter = session.get("chapters", {}).get(str(req.chapter_num))
    if not chapter or chapter.get("status") != "done":
        raise HTTPException(status_code=409, detail="Chapter is not ready for acknowledgement")
    evidence = {
        "final_text": req.final_text,
        "chapter_summary": req.chapter_summary,
    }
    digest = hashlib.sha256(json.dumps(
        evidence, ensure_ascii=False, sort_keys=True, separators=(",", ":"),
    ).encode("utf-8")).hexdigest()
    existing_digest = session.setdefault("_ack_digests", {}).get(req.chapter_num)
    if existing_digest is not None and existing_digest != digest:
        raise HTTPException(status_code=409, detail="Conflicting chapter acknowledgement evidence")
    if req.chapter_num in session["_acknowledged"]:
        return {"ok": True, "batch_id": batch_id, "chapter_num": req.chapter_num}
    if session.get("_cancel_requested") or session.get("status") != "running":
        raise HTTPException(status_code=409, detail="Batch is not accepting acknowledgements")
    if session.get("awaiting_ack") != req.chapter_num:
        raise HTTPException(status_code=409, detail="Batch is not awaiting this chapter")
    session["_ack_digests"][req.chapter_num] = digest
    session["_ack_evidence"][req.chapter_num] = evidence
    session["_acknowledged"].add(req.chapter_num)
    session["_ack_event"].set()
    return {"ok": True, "batch_id": batch_id, "chapter_num": req.chapter_num}


def _request_agent_session_cancellation(sessions: list[dict]) -> tuple[int, list[asyncio.Task]]:
    """Set cancellation state while the in-memory session registry is locked."""
    tasks: list[asyncio.Task] = []
    cancelled = 0
    for session in sessions:
        if session.get("status") in _TERMINAL_SESSION_STATUSES:
            continue
        cancelled += 1
        session["_cancel_requested"] = True
        event = session.get("_ack_event")
        if event is not None:
            event.set()
        task = session.get("_task")
        if task is not None and not task.done():
            task.cancel()
            tasks.append(task)
        _mark_session_finished(session, "error", "agent session cancelled")
    return cancelled, tasks


async def _wait_for_agent_session_cancellation(tasks: list[asyncio.Task]) -> int:
    if not tasks:
        return 0
    unique_tasks = list(dict.fromkeys(tasks))
    done, pending = await asyncio.wait(unique_tasks, timeout=10)
    for task in done:
        try:
            task.result()
        except (asyncio.CancelledError, Exception):
            pass
    return len(pending)


async def _cancel_agent_session(session_id: str) -> tuple[int, int]:
    """Cancel exactly one session, regardless of which session map owns it."""
    async with _session_lock:
        matching = [
            session
            for store in (_agent_sessions, _batch_sessions)
            if (session := store.get(session_id)) is not None
        ]
        cancelled, tasks = _request_agent_session_cancellation(matching)
    return cancelled, await _wait_for_agent_session_cancellation(tasks)


async def _cancel_agent_sessions(project_id: str) -> tuple[int, int]:
    async with _session_lock:
        matching = [
            session
            for store in (_agent_sessions, _batch_sessions)
            for session in store.values()
            if session.get("project_id") == project_id
        ]
        cancelled, tasks = _request_agent_session_cancellation(matching)
    return cancelled, await _wait_for_agent_session_cancellation(tasks)


@app.post("/agent/cancel/{session_id}")
async def agent_cancel_session(session_id: str):
    """Idempotently cancel one in-memory agent or batch session."""
    cancelled, pending = await _cancel_agent_session(session_id)
    if pending:
        raise HTTPException(
            status_code=503,
            detail=f"{pending} agent session(s) did not stop within 10 seconds",
        )
    return {"ok": True, "cancelled": cancelled}


@app.post("/agent/cancel-project/{project_id}")
async def agent_cancel_project(project_id: str):
    """Cancel all in-memory agent work for one project in one request."""
    cancelled, pending = await _cancel_agent_sessions(project_id)
    if pending:
        raise HTTPException(
            status_code=503,
            detail=f"{pending} agent session(s) did not stop within 10 seconds",
        )
    return {"ok": True, "cancelled": cancelled}


@app.get("/agent/batch-stream/{batch_id}")
async def agent_batch_stream(batch_id: str):
    """SSE stream for batch generation progress."""
    if batch_id not in _batch_sessions:
        raise HTTPException(status_code=404, detail="Batch session not found")

    async def event_gen():
        prev_completed = -1
        for elapsed in range(_AGENT_STREAM_MAX_SECONDS):
            session = _batch_sessions.get(batch_id, {})
            completed = session.get("completed", 0)
            if completed != prev_completed:
                evt = {
                    "completed": completed,
                    "total": session.get("total", 0),
                    "current_chapter": session.get("current_chapter"),
                    "status": session.get("status"),
                }
                yield f"data: {json.dumps(evt, ensure_ascii=False)}\n\n"
                prev_completed = completed
            if session.get("status") in ("done", "error"):
                final_evt = {
                    "status": session.get("status"),
                    "completed": session.get("completed", 0),
                    "total": session.get("total", 0),
                    "chapters": session.get("chapters", {}),
                    "error": session.get("error"),
                    **_public_agent_error_metadata(session),
                }
                yield f"data: {json.dumps(final_evt, ensure_ascii=False)}\n\n"
                break
            if elapsed > 0 and elapsed % 15 == 0:
                yield ": heartbeat\n\n"
            await asyncio.sleep(1)

    return StreamingResponse(
        event_gen(),
        media_type="text/event-stream",
        headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"},
    )


# ── Router modules ───────────────────────────────────────────────────────
from runtime_context import configure_runtime

configure_runtime(
    db_provider=get_db,
    db_releaser=put_db,
    qdrant_provider=get_qdrant,
    analyzer_provider=lambda: (
        style_analyzer,
        narrative_analyzer,
        atmosphere_analyzer,
        plot_extractor,
        humanizer,
        metrics_estimator,
    ),
    psycopg2_module=psycopg2,
)

from routes_analysis import router as analysis_router
from routes_audit import router as audit_router
from routes_novels import router as novels_router
from routes_deep_analysis import router as deep_analysis_router
from routes_fanqie import router as fanqie_router
from routes_embeddings import router as embeddings_router
from routes_import_chapters import router as import_chapters_router
from routes_vector import router as vector_router
from routes_graph import configure_graph_runtime, router as graph_router
from routes_memory import router as memory_router

app.include_router(analysis_router)
app.include_router(audit_router)
app.include_router(novels_router)
app.include_router(deep_analysis_router)
app.include_router(fanqie_router)
app.include_router(embeddings_router)
app.include_router(import_chapters_router)
app.include_router(vector_router)
configure_graph_runtime(get_neo4j, neo4j_enabled)
app.include_router(graph_router)
app.include_router(memory_router)

if __name__ == '__main__':
    import uvicorn
    port = int(os.getenv('SIDECAR_PORT', '8081'))
    uvicorn.run(app, host=sidecar_bind_host(), port=port)
