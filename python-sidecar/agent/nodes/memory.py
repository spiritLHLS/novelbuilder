"""
Memory Node — prepares memory evidence for chapter generation:
  • Immediate continuity: last N paragraphs from Redis
  • Durable facts: graph memory recall from Neo4j / graphiti
  • Update: after generation, compress and store new evidence
"""
from __future__ import annotations

import asyncio
import hashlib
import inspect
import json
import logging
import os
import re
import threading
from collections import OrderedDict
from contextlib import asynccontextmanager
from datetime import datetime, timezone
from typing import Any

from agent.state import AgentState, GraphEntity
from agent.nodes.accepted_memory import (
    OptionalMemorySynchronizationError,
    REDIS_MEMORY_TTL as _REDIS_MEMORY_TTL,
    accepted_memory_version_allows_refresh as _accepted_memory_version_allows_refresh_impl,
    accepted_memory_version_key as _accepted_memory_version_key,
    accepted_memory_versions as _accepted_memory_versions,
    claim_accepted_memory_invalidation as _claim_accepted_memory_invalidation_impl,
    claim_accepted_memory_version as _claim_accepted_memory_version_impl,
    commit_accepted_memory as _commit_accepted_memory_impl,
    delete_project_memory_sync as _delete_project_memory_sync_impl,
    durable_summary_key as _durable_summary_key,
    stm_key as _stm_key,
)
from agent.nodes.graphiti_config import (
    GraphitiEmbeddingUnavailableError,
    graphiti_embedding_settings as _graphiti_embedding_settings,
    graphiti_llm_settings as _graphiti_llm_settings,
    independent_graphiti_embedder as _independent_graphiti_embedder,
    with_shared_graphiti_embedding as _with_shared_graphiti_embedding,
)
from llm_failover import execute_with_failover_async
from llm_provider_error import LLMProviderError
from llm_rate_limit import estimate_tokens, rate_limit_combined_async
from llm_utils import ainvoke_text
from llm_builder import with_plain_text_output
from agent.db_memory import is_canonical_accepted_chapter, load_chapter_memory
from agent.prose_quality import split_narrative_paragraphs
from project_scope import graph_memory_episode_id, graph_memory_group_id
from redis_pool import get_redis_client

logger = logging.getLogger(__name__)


_SUMMARY_SYSTEM = (
    "请用3-5句话压缩记录本章已经成为事实的内容，包括主要事件、人物状态变化、"
    "新信息、资源变化、伏笔植入或回收。只写可供后续章节引用的事实，不作评价。"
)

# ── Redis immediate continuity tail ──────────────────────────────────────────

def _get_redis() -> Any:
    return get_redis_client(required=True)


def _accepted_memory_version_allows_refresh(
    project_id: str, chapter_num: int, chapter_version: int,
) -> bool:
    return _accepted_memory_version_allows_refresh_impl(
        _get_redis, project_id, chapter_num, chapter_version,
    )


def _claim_accepted_memory_version(
    project_id: str, chapter_num: int, chapter_version: int,
) -> bool:
    return _claim_accepted_memory_version_impl(
        _get_redis, project_id, chapter_num, chapter_version,
    )


def _commit_accepted_memory(
    project_id: str,
    chapter_num: int,
    chapter_version: int,
    paragraphs: list[str],
    summary: str,
) -> bool:
    return _commit_accepted_memory_impl(
        _get_redis,
        project_id,
        chapter_num,
        chapter_version,
        paragraphs,
        summary,
    )


def _claim_accepted_memory_invalidation(
    project_id: str, chapter_num: int, chapter_version: int,
) -> bool:
    return _claim_accepted_memory_invalidation_impl(
        _get_redis, project_id, chapter_num, chapter_version,
    )


def _delete_project_memory_sync(project_id: str) -> dict[str, int]:
    return _delete_project_memory_sync_impl(_get_redis, project_id)


async def delete_project_memory(project_id: str) -> dict[str, int]:
    """Run the synchronous Redis client outside the FastAPI event loop."""
    return await asyncio.to_thread(_delete_project_memory_sync, project_id)


def load_short_term(project_id: str, n: int = 5) -> list[str]:
    """Return the last n paragraphs from Redis immediate continuity memory."""
    try:
        r = _get_redis()
        items = r.lrange(_stm_key(project_id), -n, -1)
        return items
    except Exception as exc:
        logger.warning("Redis STM read failed: %s", repr(exc), exc_info=True)
        return []


def save_short_term(project_id: str, paragraphs: list[str]) -> None:
    """Append new paragraphs to Redis immediate continuity memory (keep last 20)."""
    if not paragraphs:
        return
    try:
        r = _get_redis()
        key = _stm_key(project_id)
        pipe = r.pipeline()
        for p in paragraphs:
            pipe.rpush(key, p)
        pipe.ltrim(key, -20, -1)
        pipe.expire(key, _REDIS_MEMORY_TTL)
        pipe.execute()
    except Exception as exc:
        logger.warning("Redis STM write failed: %s", repr(exc), exc_info=True)


def save_durable_summary(
    project_id: str,
    chapter_num: int,
    summary: str,
    chapter_version: int = 0,
) -> None:
    """Upsert one accepted chapter summary without duplicating regenerated chapters."""
    if chapter_num <= 0 or not summary.strip():
        return
    try:
        key = _durable_summary_key(project_id)
        pipe = _get_redis().pipeline()
        pipe.hset(
            key,
            str(chapter_num),
            json.dumps(
                {
                    "chapter_num": chapter_num,
                    "chapter_version": max(0, int(chapter_version or 0)),
                    "summary": summary.strip(),
                },
                ensure_ascii=False,
            ),
        )
        pipe.expire(key, _REDIS_MEMORY_TTL)
        pipe.execute()
    except Exception as exc:
        logger.warning("Redis durable summary write failed: %s", repr(exc), exc_info=True)


def load_durable_summaries(project_id: str, query: str, limit: int = 12) -> list[GraphEntity]:
    """Return a recency-plus-relevance slice using one Redis hash read."""
    try:
        raw_items = _get_redis().hgetall(_durable_summary_key(project_id))
    except Exception as exc:
        logger.warning("Redis durable summary read failed: %s", repr(exc), exc_info=True)
        return []

    records: list[tuple[int, str]] = []
    for raw_chapter, raw_value in raw_items.items():
        try:
            value = json.loads(raw_value)
            chapter_num = int(value.get("chapter_num") or raw_chapter)
            summary = str(value.get("summary") or "").strip()
        except (TypeError, ValueError, json.JSONDecodeError):
            continue
        if summary:
            records.append((chapter_num, summary))
    if not records:
        return []

    records.sort(key=lambda item: item[0])
    focus_terms = list(dict.fromkeys(
        term.lower()
        for term in re.findall(r"[\u4e00-\u9fffA-Za-z0-9]{2,12}", query or "")
    ))[:16]
    recent = records[-min(6, limit):]
    recent_numbers = {chapter_num for chapter_num, _ in recent}
    ranked = sorted(
        (
            (sum(summary.lower().count(term) for term in focus_terms), chapter_num, summary)
            for chapter_num, summary in records
            if chapter_num not in recent_numbers
        ),
        key=lambda item: (-item[0], -item[1]),
    )
    relevant = [
        (chapter_num, summary)
        for score, chapter_num, summary in ranked
        if score > 0
    ][:max(0, limit - len(recent))]
    selected = sorted(relevant + recent, key=lambda item: item[0])[-limit:]
    return [
        GraphEntity(
            id=f"chapter-summary:{chapter_num}",
            name=f"第{chapter_num}章事实摘要",
            entity_type="ChapterSummary",
            properties={"fact": summary, "chapter_num": chapter_num},
            relations=[],
        )
        for chapter_num, summary in selected
    ]


# ── graphiti long-term memory ─────────────────────────────────────────────────

def _build_graphiti(llm_cfg: dict[str, Any] | None = None):
    """Build graphiti client lazily to avoid import errors if Neo4j is down."""
    try:
        if not _graphiti_runtime_enabled():
            logger.info("graphiti disabled by deployment profile or Neo4j configuration")
            return None
        from graphiti_core import Graphiti
        from graphiti_core.cross_encoder import OpenAIRerankerClient
        from graphiti_core.embedder import EmbedderClient, OpenAIEmbedder, OpenAIEmbedderConfig
        from graphiti_core.llm_client import LLMConfig, OpenAIClient
        from openai import AsyncOpenAI

        cfg = llm_cfg or {}
        llm_settings = _graphiti_llm_settings(cfg)
        embedding_settings = _graphiti_embedding_settings(cfg)
        if llm_settings is None:
            logger.info("graphiti disabled: active profile has no compatible chat endpoint")
            return None
        if embedding_settings is None:
            logger.info("graphiti disabled: no independent embedding service configured")
            return None
        neo4j_uri = os.getenv("NEO4J_URI", "bolt://127.0.0.1:7687")
        neo4j_user = os.getenv("NEO4J_USER", "neo4j")
        neo4j_pw = os.getenv("NEO4J_PASSWORD", "")
        api_key, base_url, model = llm_settings

        temperature, max_tokens = _graphiti_llm_options(cfg)
        llm_config = LLMConfig(
            api_key=api_key,
            base_url=base_url,
            model=model,
            temperature=temperature,
            max_tokens=max_tokens,
        )
        sdk_kwargs = {"api_key": api_key, "base_url": base_url}
        if cfg.get("failover_managed"):
            sdk_kwargs["max_retries"] = 0
        llm_sdk_client = AsyncOpenAI(**sdk_kwargs)
        embedding_sdk_kwargs = {
            "api_key": embedding_settings.api_key,
            "base_url": embedding_settings.base_url,
        }
        if cfg.get("failover_managed"):
            embedding_sdk_kwargs["max_retries"] = 0
        embedding_sdk_client = AsyncOpenAI(**embedding_sdk_kwargs)
        llm_client = OpenAIClient(config=llm_config, client=llm_sdk_client)
        embedder = _independent_graphiti_embedder(OpenAIEmbedder(
            config=OpenAIEmbedderConfig(
                api_key=embedding_settings.api_key,
                base_url=embedding_settings.base_url,
                embedding_model=embedding_settings.model,
                embedding_dim=embedding_settings.dimensions,
            ),
            client=embedding_sdk_client,
        ), EmbedderClient)
        cross_encoder = OpenAIRerankerClient(config=llm_config, client=llm_client)

        graphiti = Graphiti(neo4j_uri, neo4j_user, neo4j_pw,
                            llm_client=llm_client, embedder=embedder,
                            cross_encoder=cross_encoder)
        graphiti._novelbuilder_sdk_clients = (llm_sdk_client, embedding_sdk_client)
        return graphiti
    except Exception as exc:
        for resource in (locals().get("llm_sdk_client"), locals().get("embedding_sdk_client")):
            _dispose_async_resource(resource)
        logger.warning(
            "graphiti init failed (Neo4j may be warming up): error_type=%s",
            type(exc).__name__,
        )
        return None


_graphiti_cache: "OrderedDict[tuple[str, ...], Any]" = OrderedDict()
_graphiti_cache_lock = threading.RLock()
_graphiti_active_uses: dict[int, int] = {}
_graphiti_pending_disposal: dict[int, Any] = {}


def _graphiti_runtime_enabled() -> bool:
    """Keep optional Graphiti work inside the selected deployment contract."""
    try:
        from runtime_capabilities import deployment_feature_enabled

        if not deployment_feature_enabled("graph"):
            return False
    except Exception as exc:
        logger.warning("graphiti disabled: unable to resolve graph capability: %s", repr(exc))
        return False
    return bool(os.getenv("NEO4J_URI", "bolt://127.0.0.1:7687").strip())


def _graphiti_candidate_compatible(cfg: dict[str, Any] | None) -> bool:
    return _graphiti_llm_settings(cfg) is not None and _graphiti_embedding_settings(cfg) is not None


def _graphiti_llm_options(cfg: dict[str, Any]) -> tuple[float, int]:
    """Resolve numeric Graphiti options without treating an explicit zero as absent."""
    temperature_raw = cfg.get("temperature", 0.2)
    max_tokens_raw = cfg.get("max_tokens", 4096)
    if temperature_raw is None or (isinstance(temperature_raw, str) and not temperature_raw.strip()):
        temperature_raw = 0.2
    if max_tokens_raw is None or (isinstance(max_tokens_raw, str) and not max_tokens_raw.strip()):
        max_tokens_raw = 4096
    try:
        temperature = float(temperature_raw)
    except (TypeError, ValueError):
        temperature = 0.2
    try:
        max_tokens = int(max_tokens_raw)
    except (TypeError, ValueError):
        max_tokens = 4096
    return temperature, max_tokens


def _graphiti_rate_limit_values(cfg: dict[str, Any] | None = None) -> tuple[str, int, int]:
    """Use the profile's shared rate-limit identity for Graphiti model calls."""
    config = cfg or {}

    def bounded_int(value: Any, maximum: int) -> int:
        try:
            parsed = int(value or 0)
        except (TypeError, ValueError):
            return 0
        return max(0, min(parsed, maximum))

    rpm_limit = bounded_int(config.get("rpm_limit"), 1_000_000)
    tpm_limit = bounded_int(config.get("tpm_limit"), 1_000_000_000)
    key = str(config.get("rate_limit_key") or "").strip()
    if not key:
        llm_settings = _graphiti_llm_settings(config)
        base_url = llm_settings[1] if llm_settings else ""
        model = llm_settings[2] if llm_settings else ""
        key = f"{str(base_url).strip().rstrip('/')}|{str(model).strip()}"
    return key, rpm_limit, tpm_limit


async def _rate_limit_graphiti_operation(
    cfg: dict[str, Any] | None,
    request_content: str,
    max_output_tokens: int,
) -> None:
    """Reserve shared RPM/TPM capacity before Graphiti invokes its LLM clients."""
    key, rpm_limit, tpm_limit = _graphiti_rate_limit_values(cfg)
    if rpm_limit <= 0 and tpm_limit <= 0:
        return
    await rate_limit_combined_async(
        key,
        rpm_limit,
        tpm_limit,
        estimate_tokens(request_content, max(0, int(max_output_tokens or 0))),
    )


def _graphiti_cache_size() -> int:
    try:
        value = int(os.getenv("GRAPHITI_CLIENT_CACHE_SIZE", "8"))
    except (TypeError, ValueError):
        value = 8
    return max(1, min(value, 32))


def _graphiti_secret_fingerprint(value: Any) -> str:
    """Use a stable secret digest in the cache key without retaining credentials."""
    text = str(value or "")
    return hashlib.sha256(text.encode("utf-8")).hexdigest() if text else ""


def _graphiti_cache_signature(llm_cfg: dict[str, Any] | None = None) -> tuple[str, ...]:
    """Resolve every constructor input that can change a Graphiti client."""
    cfg = llm_cfg or {}
    temperature, max_tokens = _graphiti_llm_options(cfg)
    llm_settings = _graphiti_llm_settings(cfg) or ("", "", "")
    embedding_settings = _graphiti_embedding_settings(cfg)
    api_key, base_url, model = llm_settings
    return (
        str(cfg.get("provider") or "").strip().lower(),
        str(cfg.get("api_style") or "").strip().lower(),
        str(base_url or "").strip().rstrip("/"),
        str(model or "").strip(),
        str(embedding_settings.base_url if embedding_settings else "").strip().rstrip("/"),
        str(embedding_settings.model if embedding_settings else "").strip(),
        str(embedding_settings.dimensions if embedding_settings else ""),
        str(temperature),
        str(max_tokens),
        str(bool(cfg.get("failover_managed"))),
        str(os.getenv("NEO4J_URI", "bolt://127.0.0.1:7687")).strip(),
        str(os.getenv("NEO4J_USER", "neo4j")).strip(),
        _graphiti_secret_fingerprint(os.getenv("NEO4J_PASSWORD", "")),
        _graphiti_secret_fingerprint(api_key),
        _graphiti_secret_fingerprint(embedding_settings.api_key if embedding_settings else ""),
    )


async def _close_async_resource(resource: Any) -> None:
    if resource is None:
        return
    close = getattr(resource, "close", None)
    if not callable(close):
        close = getattr(resource, "aclose", None)
    if not callable(close):
        return
    try:
        result = close()
        if inspect.isawaitable(result):
            await result
    except Exception as exc:
        logger.debug("graphiti resource close failed: error_type=%s", type(exc).__name__)


async def _close_graphiti_resources(client: Any) -> None:
    resources = [client, *list(getattr(client, "_novelbuilder_sdk_clients", ()) or ())]
    seen: set[int] = set()
    for resource in resources:
        if resource is None or id(resource) in seen:
            continue
        seen.add(id(resource))
        await _close_async_resource(resource)


def _dispose_async_resource(resource: Any) -> None:
    """Best-effort async close from synchronous cache/build paths."""
    if resource is None:
        return
    operation = _close_async_resource(resource)
    try:
        asyncio.get_running_loop().create_task(operation)
    except RuntimeError:
        asyncio.run(operation)


def _dispose_graphiti(client: Any) -> None:
    """Best-effort close for an idle client without blocking request handling."""
    if client is None:
        return
    operation = _close_graphiti_resources(client)
    try:
        asyncio.get_running_loop().create_task(operation)
    except RuntimeError:
        # ``clear_graphiti_cache`` is also used by synchronous tests and
        # controlled reconfiguration paths. Run all driver/SDK closes when no
        # event loop is available rather than leaking pooled sockets.
        asyncio.run(operation)


def _take_graphiti_cache_clients() -> list[Any]:
    with _graphiti_cache_lock:
        clients = list(_graphiti_cache.values())
        _graphiti_cache.clear()
    return clients


def _dispose_when_idle(client: Any) -> None:
    """Close immediately or defer until the last async user releases it."""
    if client is None:
        return
    client_id = id(client)
    with _graphiti_cache_lock:
        if _graphiti_active_uses.get(client_id, 0) > 0:
            _graphiti_pending_disposal[client_id] = client
            return
    _dispose_graphiti(client)


def clear_graphiti_cache() -> None:
    """Clear cached clients for tests and controlled runtime reconfiguration."""
    for client in _take_graphiti_cache_clients():
        _dispose_when_idle(client)


async def close_graphiti_cache() -> None:
    """Await close hooks during sidecar shutdown so clients do not leak sockets."""
    clients = _take_graphiti_cache_clients()
    with _graphiti_cache_lock:
        for client in _graphiti_pending_disposal.values():
            if all(id(existing) != id(client) for existing in clients):
                clients.append(client)
        _graphiti_pending_disposal.clear()
        active_client_ids = {
            id(client)
            for client in clients
            if _graphiti_active_uses.get(id(client), 0) > 0
        }
        for client in clients:
            if id(client) in active_client_ids:
                _graphiti_pending_disposal[id(client)] = client
    for client in clients:
        if id(client) in active_client_ids:
            # Lifespan shutdown normally runs after request handlers drain. If a
            # misbehaving handler still owns a lease, leave the driver alone and
            # let its owner release it rather than closing a live connection.
            continue
        await _close_graphiti_resources(client)


def _lookup_graphiti(llm_cfg: dict[str, Any] | None = None, lease: bool = False):
    """Get a client, optionally registering its use atomically with lookup."""
    if not _graphiti_runtime_enabled():
        return None
    cfg = llm_cfg or {}
    signature = _graphiti_cache_signature(cfg)
    evicted: list[Any] = []
    with _graphiti_cache_lock:
        cached = _graphiti_cache.get(signature)
        if cached is None:
            # Failed initialization is deliberately not cached: Neo4j and
            # provider containers can become healthy after startup without a
            # process restart.
            cached = _build_graphiti(cfg)
            if cached is None:
                return None
            _graphiti_cache[signature] = cached
        _graphiti_cache.move_to_end(signature)
        if lease:
            client_id = id(cached)
            _graphiti_active_uses[client_id] = _graphiti_active_uses.get(client_id, 0) + 1
        while len(_graphiti_cache) > _graphiti_cache_size():
            _, old_client = _graphiti_cache.popitem(last=False)
            evicted.append(old_client)
    for old_client in evicted:
        _dispose_when_idle(old_client)
    return cached


def _release_graphiti(client: Any) -> None:
    if client is None:
        return
    pending = None
    with _graphiti_cache_lock:
        client_id = id(client)
        active = _graphiti_active_uses.get(client_id, 0)
        if active <= 1:
            _graphiti_active_uses.pop(client_id, None)
            pending = _graphiti_pending_disposal.pop(client_id, None)
        else:
            _graphiti_active_uses[client_id] = active - 1
    if pending is not None:
        _dispose_graphiti(pending)


@asynccontextmanager
async def graphiti_client(llm_cfg: dict[str, Any] | None = None):
    """Lease a cached Graphiti client so LRU eviction cannot close it in use."""
    client = _lookup_graphiti(llm_cfg, lease=True)
    try:
        yield client
    finally:
        _release_graphiti(client)


def get_graphiti(llm_cfg: dict[str, Any] | None = None):
    """Return a client isolated by all LLM, embedding, and Neo4j inputs."""
    return _lookup_graphiti(llm_cfg)


async def recall_long_term(project_id: str, query: str, limit: int = 8,
                           llm_cfg: dict[str, Any] | None = None) -> list[GraphEntity]:
    """Search graphiti for relevant facts about the project."""
    root_cfg = dict(llm_cfg or {})
    if not _graphiti_runtime_enabled() or _graphiti_embedding_settings(root_cfg) is None:
        return []

    async def recall(candidate: dict[str, Any]) -> list[GraphEntity]:
        candidate = _with_shared_graphiti_embedding(candidate, root_cfg)
        if not _graphiti_candidate_compatible(candidate):
            raise LLMProviderError(404, "model is unavailable for graph memory")
        async with graphiti_client(candidate) as g:
            if g is None:
                raise RuntimeError("graphiti client initialization failed")
            # Without an explicit group Graphiti searches the shared default
            # partition and can return facts belonging to another novel.
            await _rate_limit_graphiti_operation(
                candidate,
                query,
                max(256, min(2_048, max(1, int(limit)) * 128)),
            )
            results = await g.search(
                query=query,
                group_ids=[graph_memory_group_id(project_id)],
                num_results=limit,
            )
            entities: list[GraphEntity] = []
            for r in results:
                entities.append(GraphEntity(
                    id=str(r.uuid) if hasattr(r, "uuid") else "",
                    name=getattr(r, "name", ""),
                    entity_type=getattr(r, "source_description", "Fact"),
                    properties={"fact": getattr(r, "fact", str(r))},
                    relations=[],
                ))
            filtered: list[GraphEntity] = []
            for entity in entities:
                fact = str(entity.get("properties", {}).get("fact", ""))
                if fact:
                    filtered.append(entity)
            return filtered[:limit]

    try:
        result, _ = await execute_with_failover_async(root_cfg, recall)
        return result
    except Exception as exc:
        logger.warning("graphiti recall failed: %s", repr(exc), exc_info=True)
        return []


async def generate_accepted_summary(text: str, cfg: dict[str, Any]) -> str:
    if not text:
        return ""
    summary_cfg = with_plain_text_output({
        **cfg,
        "model": cfg.get("summary_model", cfg.get("model", "gpt-4o-mini")),
        "max_tokens": 512,
        "temperature": 0.2,
        "thinking_mode": "disabled",
        "thinking_budget": 0,
        "reasoning_effort": "",
    })
    summary_cfg.pop("session_id", None)
    try:
        summary, _ = await ainvoke_text(
            text[:6000],
            summary_cfg,
            system_prompt=_SUMMARY_SYSTEM,
            task_name="agent_generate_accepted_summary",
            use_session_history=False,
        )
        if summary.strip():
            return summary.strip()
    except Exception as exc:
        logger.warning("Accepted chapter summary generation failed: %s", repr(exc), exc_info=True)
    compact = " ".join(text.split())
    return compact[:400] + ("…" if len(compact) > 400 else "")


async def update_long_term(project_id: str, chapter_num: int,
                           chapter_text: str, summary: str,
                           llm_cfg: dict[str, Any] | None = None) -> bool:
    """Store a new chapter's events into graphiti's graph."""
    root_cfg = dict(llm_cfg or {})
    if not _graphiti_runtime_enabled() or _graphiti_embedding_settings(root_cfg) is None:
        return False

    async def update(candidate: dict[str, Any]) -> None:
        candidate = _with_shared_graphiti_embedding(candidate, root_cfg)
        if not _graphiti_candidate_compatible(candidate):
            raise LLMProviderError(404, "model is unavailable for graph memory")
        async with graphiti_client(candidate) as g:
            if g is None:
                raise RuntimeError("graphiti client initialization failed")
            group_id = graph_memory_group_id(project_id)
            episode_id = graph_memory_episode_id(project_id, chapter_num)
            episode_name = f"project:{project_id}:chapter:{chapter_num}"
            try:
                await g.remove_episode(episode_id)
            except Exception as exc:
                # Keep this module usable in reduced profiles where graphiti-core is
                # optional. The client is the authority for its own typed exception;
                # do not mask any other removal failure.
                if exc.__class__.__name__ != "NodeNotFoundError":
                    raise
            _, graphiti_max_tokens = _graphiti_llm_options(candidate)
            await _rate_limit_graphiti_operation(
                candidate,
                summary or chapter_text[:2000],
                graphiti_max_tokens,
            )
            await g.add_episode(
                name=episode_name,
                episode_body=summary or chapter_text[:2000],
                source_description=f"Chapter {chapter_num} of project {project_id}",
                reference_time=datetime.now(timezone.utc),
                group_id=group_id,
                uuid=episode_id,
            )
            logger.info("graphiti updated for project=%s chapter=%d", project_id, chapter_num)

    try:
        await execute_with_failover_async(root_cfg, update)
    except LLMProviderError:
        # Preserve the normalized provider contract after the bounded failover
        # budget is exhausted. The refresh version is not committed, so a later
        # delivery can retry without duplicating Redis continuity entries.
        raise
    except Exception as exc:
        logger.warning(
            "graphiti update failed for project=%s chapter=%d error_type=%s",
            project_id, chapter_num, type(exc).__name__,
        )
        raise OptionalMemorySynchronizationError("graph memory refresh failed") from None
    return True


async def refresh_accepted_memory(
    project_id: str,
    chapter_num: int,
    chapter_version: int,
    chapter_text: str,
    summary: str,
    llm_cfg: dict[str, Any] | None = None,
) -> bool:
    """Refresh optional memory from an already approved canonical chapter.

    This function is intentionally called by the post-commit sidecar route,
    never by the draft-producing LangGraph node. A stale approval callback is
    ignored by the version fence, while Redis/Graphiti failures remain
    diagnostic because PostgreSQL remains the source of truth.
    """
    project_id = str(project_id or "").strip()
    summary = str(summary or "").strip()
    chapter_text = str(chapter_text or "").strip()
    if not project_id or chapter_num <= 0 or chapter_version <= 0 or not chapter_text or not summary:
        return False
    try:
        if not is_canonical_accepted_chapter(project_id, chapter_num, chapter_version):
            logger.info(
                "ignored non-canonical accepted-memory refresh project=%s chapter=%d version=%d",
                project_id, chapter_num, chapter_version,
            )
            return False
    except Exception as exc:
        logger.warning(
            "unable to confirm canonical accepted memory project=%s chapter=%d error_type=%s",
            project_id, chapter_num, type(exc).__name__,
        )
        raise OptionalMemorySynchronizationError("canonical memory check failed") from None

    if not _accepted_memory_version_allows_refresh(project_id, chapter_num, chapter_version):
        logger.info(
            "ignored completed accepted-memory refresh project=%s chapter=%d version=%d",
            project_id, chapter_num, chapter_version,
        )
        return False

    # Graphiti replacement is idempotent by the project/chapter episode UUID.
    # Finish it before the atomic Redis commit: a transient graph failure must
    # leave the same canonical callback retryable.
    if llm_cfg is None:
        await update_long_term(project_id, chapter_num, chapter_text, summary)
    else:
        await update_long_term(project_id, chapter_num, chapter_text, summary, llm_cfg)

    try:
        still_canonical = is_canonical_accepted_chapter(project_id, chapter_num, chapter_version)
    except Exception as exc:
        logger.warning(
            "unable to re-confirm canonical accepted memory project=%s chapter=%d error_type=%s",
            project_id, chapter_num, type(exc).__name__,
        )
        raise OptionalMemorySynchronizationError("canonical memory recheck failed") from None
    if not still_canonical:
        logger.info(
            "ignored accepted-memory refresh changed during graph update project=%s chapter=%d version=%d",
            project_id, chapter_num, chapter_version,
        )
        return False

    if not _commit_accepted_memory(
        project_id,
        chapter_num,
        chapter_version,
        split_narrative_paragraphs(chapter_text)[-5:],
        summary,
    ):
        logger.info(
            "ignored stale accepted-memory refresh project=%s chapter=%d version=%d",
            project_id, chapter_num, chapter_version,
        )
        return False

    return True


async def invalidate_accepted_memory(
    project_id: str,
    chapter_versions: dict[int, int],
    llm_cfg: dict[str, Any] | None = None,
) -> int:
    """Remove invalidated chapter evidence without touching canonical DB rows."""
    project_id = str(project_id or "").strip()
    if not project_id:
        return 0
    root_cfg = dict(llm_cfg or {})
    graphiti_enabled = (
        _graphiti_runtime_enabled()
        and _graphiti_embedding_settings(root_cfg) is not None
    )
    claimed = [
        int(chapter_num)
        for chapter_num, chapter_version in chapter_versions.items()
        if int(chapter_num) > 0
        and _claim_accepted_memory_invalidation(
            project_id, int(chapter_num), int(chapter_version or 0),
        )
    ]
    if not claimed or not graphiti_enabled:
        return len(claimed)

    async def remove_with_candidate(candidate: dict[str, Any]) -> None:
        candidate = _with_shared_graphiti_embedding(candidate, root_cfg)
        if not _graphiti_candidate_compatible(candidate):
            raise LLMProviderError(404, "model is unavailable for graph memory")
        async with graphiti_client(candidate) as graphiti:
            if graphiti is None:
                raise LLMProviderError(404, "model is unavailable for graph memory")
            semaphore = asyncio.Semaphore(8)

            async def remove_one(chapter_num: int) -> None:
                async with semaphore:
                    try:
                        await graphiti.remove_episode(graph_memory_episode_id(project_id, chapter_num))
                    except Exception as exc:
                        if exc.__class__.__name__ != "NodeNotFoundError":
                            logger.warning(
                                "graphiti invalidation failed project=%s chapter=%d error_type=%s",
                                project_id, chapter_num, type(exc).__name__,
                            )
                            raise OptionalMemorySynchronizationError(
                                "graph memory invalidation failed"
                            ) from None

            results = await asyncio.gather(*(
                remove_one(chapter_num) for chapter_num in claimed
            ), return_exceptions=True)
            cancelled = next(
                (result for result in results if isinstance(result, asyncio.CancelledError)),
                None,
            )
            if cancelled is not None:
                raise cancelled
            failures = [result for result in results if isinstance(result, Exception)]
            if failures:
                raise OptionalMemorySynchronizationError(
                    f"graph memory invalidation failed for {len(failures)} chapter(s)"
                ) from None

    try:
        await execute_with_failover_async(root_cfg, remove_with_candidate)
    except asyncio.CancelledError:
        raise
    except OptionalMemorySynchronizationError:
        raise
    except Exception:
        raise OptionalMemorySynchronizationError("graph memory invalidation unavailable") from None
    return len(claimed)


# ── LangGraph nodes ───────────────────────────────────────────────────────────

async def recall_memory_node(state: AgentState) -> dict[str, Any]:
    from agent.nodes.memory_nodes import recall_memory

    return await recall_memory(
        state,
        load_chapter_memory=load_chapter_memory,
        recall_long_term=recall_long_term,
    )


async def update_memory_node(state: AgentState) -> dict[str, Any]:
    from agent.nodes.memory_nodes import update_memory

    return await update_memory(state, generate_summary=generate_accepted_summary)
