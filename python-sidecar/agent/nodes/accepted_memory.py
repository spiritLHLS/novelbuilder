"""Atomic Redis persistence and version fences for accepted chapter memory."""
from __future__ import annotations

import json
import logging
import threading
import time
from collections import OrderedDict
from datetime import timedelta
from typing import Any, Callable

from redis_pool import RedisDisabledError

logger = logging.getLogger(__name__)


class OptionalMemorySynchronizationError(RuntimeError):
    """A retryable auxiliary-memory failure safe to expose without provider data."""


REDIS_MEMORY_TTL = timedelta(days=30)
LOCAL_ACCEPTED_MEMORY_FENCE_MAX_ENTRIES = 50_000

accepted_memory_versions: "OrderedDict[tuple[str, int], tuple[int, float]]" = OrderedDict()
_accepted_memory_versions_lock = threading.RLock()

RedisGetter = Callable[[], Any]


def accepted_memory_version_key(project_id: str) -> str:
    return f"memory:{project_id}:accepted_versions"


def stm_key(project_id: str) -> str:
    return f"stm:{project_id}:paragraphs"


def durable_summary_key(project_id: str) -> str:
    return f"ltm:{project_id}:chapter_summaries"


def _prune_local_versions_locked(now: float, reserve: int = 0) -> None:
    expired = [
        key for key, (_, expires_at) in accepted_memory_versions.items()
        if expires_at <= now
    ]
    for key in expired:
        accepted_memory_versions.pop(key, None)
    while (
        len(accepted_memory_versions) + max(0, reserve)
        > LOCAL_ACCEPTED_MEMORY_FENCE_MAX_ENTRIES
    ):
        accepted_memory_versions.popitem(last=False)


def _local_version_allows(project_id: str, chapter_num: int, chapter_version: int) -> bool:
    with _accepted_memory_versions_lock:
        now = time.monotonic()
        _prune_local_versions_locked(now)
        current = accepted_memory_versions.get((project_id, chapter_num))
        return current is None or chapter_version > current[0]


def _local_claim_version(project_id: str, chapter_num: int, chapter_version: int) -> bool:
    with _accepted_memory_versions_lock:
        now = time.monotonic()
        _prune_local_versions_locked(now, reserve=1)
        key = (project_id, chapter_num)
        current = accepted_memory_versions.get(key)
        if current is not None and chapter_version <= current[0]:
            return False
        accepted_memory_versions[key] = (
            chapter_version,
            now + REDIS_MEMORY_TTL.total_seconds(),
        )
        accepted_memory_versions.move_to_end(key)
        return True


def _local_claim_invalidation(
    project_id: str,
    chapter_num: int,
    chapter_version: int,
) -> bool:
    with _accepted_memory_versions_lock:
        now = time.monotonic()
        _prune_local_versions_locked(now, reserve=1)
        key = (project_id, chapter_num)
        current = accepted_memory_versions.get(key)
        if chapter_version > 0 and current is not None and current[0] > chapter_version:
            return False
        if chapter_version > 0:
            accepted_memory_versions[key] = (
                chapter_version,
                now + REDIS_MEMORY_TTL.total_seconds(),
            )
            accepted_memory_versions.move_to_end(key)
        return True


def _redis_disabled(exc: BaseException) -> bool:
    return isinstance(exc, RedisDisabledError)


def _redis_client_or_local(get_redis: RedisGetter) -> tuple[Any | None, bool]:
    try:
        return get_redis(), False
    except Exception as exc:
        if _redis_disabled(exc):
            return None, True
        raise OptionalMemorySynchronizationError("accepted memory Redis unavailable") from None


def accepted_memory_version_allows_refresh(
    get_redis: RedisGetter,
    project_id: str,
    chapter_num: int,
    chapter_version: int,
) -> bool:
    if chapter_num <= 0 or chapter_version <= 0:
        return False
    client, use_local = _redis_client_or_local(get_redis)
    if use_local:
        return _local_version_allows(project_id, chapter_num, chapter_version)
    try:
        current = client.hget(accepted_memory_version_key(project_id), str(chapter_num))
        return chapter_version > int(current or 0)
    except Exception:
        raise OptionalMemorySynchronizationError("accepted memory Redis read failed") from None


def claim_accepted_memory_version(
    get_redis: RedisGetter,
    project_id: str,
    chapter_num: int,
    chapter_version: int,
) -> bool:
    """Compatibility helper for callers that only need a monotonic fence."""
    if chapter_num <= 0 or chapter_version <= 0:
        return False
    client, use_local = _redis_client_or_local(get_redis)
    if use_local:
        return _local_claim_version(project_id, chapter_num, chapter_version)
    try:
        result = client.eval(
            """
            local current = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
            local incoming = tonumber(ARGV[2])
            if incoming <= current then return 0 end
            redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
            redis.call('EXPIRE', KEYS[1], ARGV[3])
            return 1
            """,
            1,
            accepted_memory_version_key(project_id),
            str(chapter_num),
            str(chapter_version),
            str(int(REDIS_MEMORY_TTL.total_seconds())),
        )
        return bool(int(result or 0))
    except Exception:
        raise OptionalMemorySynchronizationError("accepted memory Redis fence failed") from None


def commit_accepted_memory(
    get_redis: RedisGetter,
    project_id: str,
    chapter_num: int,
    chapter_version: int,
    paragraphs: list[str],
    summary: str,
) -> bool:
    """Atomically commit the fence, continuity tail, and durable summary."""
    if chapter_num <= 0 or chapter_version <= 0 or not str(summary or "").strip():
        return False
    client, use_local = _redis_client_or_local(get_redis)
    if use_local:
        return _local_claim_version(project_id, chapter_num, chapter_version)

    clean_paragraphs: list[str] = []
    for item in paragraphs:
        clean = str(item or "").strip()
        if clean:
            clean_paragraphs.append(clean)
    summary_payload = json.dumps(
        {
            "chapter_num": chapter_num,
            "chapter_version": chapter_version,
            "summary": str(summary).strip(),
        },
        ensure_ascii=False,
    )
    try:
        result = client.eval(
            """
            local function key_type(key)
              local value = redis.call('TYPE', key)
              if type(value) == 'table' then return value['ok'] end
              return value
            end
            local version_type = key_type(KEYS[1])
            local stm_type = key_type(KEYS[2])
            local summary_type = key_type(KEYS[3])
            if version_type ~= 'none' and version_type ~= 'hash' then
              return redis.error_reply('accepted memory version key has invalid type')
            end
            if stm_type ~= 'none' and stm_type ~= 'list' then
              return redis.error_reply('accepted memory STM key has invalid type')
            end
            if summary_type ~= 'none' and summary_type ~= 'hash' then
              return redis.error_reply('accepted memory summary key has invalid type')
            end

            local current = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
            local incoming = tonumber(ARGV[2])
            if incoming <= current then return 0 end

            for index = 5, #ARGV do
              redis.call('RPUSH', KEYS[2], ARGV[index])
            end
            redis.call('LTRIM', KEYS[2], -20, -1)
            redis.call('HSET', KEYS[3], ARGV[1], ARGV[4])
            redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
            redis.call('EXPIRE', KEYS[1], ARGV[3])
            redis.call('EXPIRE', KEYS[2], ARGV[3])
            redis.call('EXPIRE', KEYS[3], ARGV[3])
            return 1
            """,
            3,
            accepted_memory_version_key(project_id),
            stm_key(project_id),
            durable_summary_key(project_id),
            str(chapter_num),
            str(chapter_version),
            str(int(REDIS_MEMORY_TTL.total_seconds())),
            summary_payload,
            *clean_paragraphs,
        )
        return bool(int(result or 0))
    except Exception:
        # The fence is part of the same script and is written last. A failed
        # Redis operation therefore leaves the canonical callback retryable.
        raise OptionalMemorySynchronizationError("accepted memory Redis commit failed") from None


def claim_accepted_memory_invalidation(
    get_redis: RedisGetter,
    project_id: str,
    chapter_num: int,
    chapter_version: int,
) -> bool:
    if chapter_num <= 0:
        return False
    client, use_local = _redis_client_or_local(get_redis)
    if use_local:
        return _local_claim_invalidation(project_id, chapter_num, chapter_version)
    try:
        result = client.eval(
            """
            local current = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
            local incoming = tonumber(ARGV[2])
            if incoming > 0 and current > incoming then return 0 end
            redis.call('HDEL', KEYS[2], ARGV[1])
            redis.call('DEL', KEYS[3])
            if incoming > 0 then
              redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
              redis.call('EXPIRE', KEYS[1], ARGV[3])
            end
            return 1
            """,
            3,
            accepted_memory_version_key(project_id),
            durable_summary_key(project_id),
            stm_key(project_id),
            str(chapter_num),
            str(chapter_version),
            str(int(REDIS_MEMORY_TTL.total_seconds())),
        )
        return bool(int(result or 0))
    except Exception:
        raise OptionalMemorySynchronizationError("accepted memory invalidation failed") from None


def delete_project_memory_sync(get_redis: RedisGetter, project_id: str) -> dict[str, int]:
    project_id = str(project_id or "").strip()
    if not project_id:
        raise ValueError("project_id is required")

    redis_keys_removed = 0
    client, use_local = _redis_client_or_local(get_redis)
    if not use_local:
        try:
            redis_keys_removed = int(client.delete(
                stm_key(project_id),
                durable_summary_key(project_id),
                accepted_memory_version_key(project_id),
            ) or 0)
        except Exception:
            raise OptionalMemorySynchronizationError("project memory deletion failed") from None

    with _accepted_memory_versions_lock:
        local_keys = [key for key in accepted_memory_versions if key[0] == project_id]
        for key in local_keys:
            accepted_memory_versions.pop(key, None)
    return {
        "redis_keys_removed": redis_keys_removed,
        "local_versions_removed": len(local_keys),
    }
