"""Rate limiting and retry wrappers for LangChain LLM instances."""
from __future__ import annotations

import asyncio
import hashlib
import logging
import math
import os
import threading
import time
import uuid
from typing import Any

from redis_pool import get_redis_client


logger = logging.getLogger("python-agent")


class LLMWrapper:
    """Proxy a LangChain LLM while overriding invoke/ainvoke.

    LangChain models are often Pydantic objects, so assigning methods directly
    can fail under Pydantic v2. The wrapper keeps the delegate intact.
    """

    def __init__(self, delegate: Any, invoke_fn: Any, ainvoke_fn: Any):
        self._delegate = delegate
        self._invoke_fn = invoke_fn
        self._ainvoke_fn = ainvoke_fn

    def invoke(self, input: Any, config: Any = None, **kwargs: Any) -> Any:
        return self._invoke_fn(input, config=config, **kwargs)

    async def ainvoke(self, input: Any, config: Any = None, **kwargs: Any) -> Any:
        return await self._ainvoke_fn(input, config=config, **kwargs)

    def __getattr__(self, name: str) -> Any:
        return getattr(self._delegate, name)


def is_max_tokens_unsupported(exc: Exception) -> bool:
    """Detect "max_tokens is not supported, use max_completion_tokens" errors."""
    parts = [str(exc), str(getattr(exc, "detail", "") or ""), str(getattr(exc, "body", "") or "")]
    response = getattr(exc, "response", None)
    if response is not None:
        parts.append(str(getattr(response, "text", "") or ""))
    msg = " ".join(parts).lower()
    return "max_tokens" in msg and "max_completion_tokens" in msg


def apply_max_completion_tokens_fallback(primary: Any, fallback: Any) -> Any:
    """Retry through fallback when the provider rejects max_tokens."""
    orig_invoke = primary.invoke
    orig_ainvoke = primary.ainvoke

    def invoke(input: Any, config: Any = None, **kwargs: Any) -> Any:
        try:
            return orig_invoke(input, config=config, **kwargs)
        except Exception as exc:
            if is_max_tokens_unsupported(exc):
                return fallback.invoke(input, config=config, **kwargs)
            raise

    async def ainvoke(input: Any, config: Any = None, **kwargs: Any) -> Any:
        try:
            return await orig_ainvoke(input, config=config, **kwargs)
        except Exception as exc:
            if is_max_tokens_unsupported(exc):
                return await fallback.ainvoke(input, config=config, **kwargs)
            raise

    return LLMWrapper(primary, invoke, ainvoke)


# Async state: key -> {"lock": asyncio.Lock, "timestamps": list[float]}
_combined_lock = threading.Lock()
_combined_usage: dict[str, list[tuple[float, int]]] = {}
_COMBINED_USAGE_LIMIT = 4_096
_shared_redis_lock = threading.Lock()
_shared_redis_warned = False
_shared_redis_retry_after = 0.0
try:
    _SHARED_REDIS_RETRY_COOLDOWN_SECONDS = min(
        max(float(os.getenv("LLM_RATE_LIMIT_REDIS_RETRY_SECONDS", "10")), 1.0),
        300.0,
    )
except (TypeError, ValueError):
    _SHARED_REDIS_RETRY_COOLDOWN_SECONDS = 10.0

_SHARED_RATE_LIMIT_SCRIPT = r"""
local key = KEYS[1]
local rpm = tonumber(ARGV[1]) or 0
local tpm = tonumber(ARGV[2]) or 0
local charge = tonumber(ARGV[3]) or 1
local nonce = ARGV[4]
local window = 60000
local now_parts = redis.call('TIME')
local now = tonumber(now_parts[1]) * 1000 + math.floor(tonumber(now_parts[2]) / 1000)
local cutoff = now - window
redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff)
local entries = redis.call('ZRANGE', key, 0, -1, 'WITHSCORES')
local count = #entries / 2
local used = 0
local charges = {}
local scores = {}
for i = 1, #entries, 2 do
  local token_charge = tonumber(string.match(entries[i], '|(%d+)$')) or 1
  table.insert(charges, token_charge)
  table.insert(scores, tonumber(entries[i + 1]))
  used = used + token_charge
end
if tpm > 0 and charge > tpm then charge = tpm end
if charge < 1 then charge = 1 end
local wait = 0
if rpm > 0 and count >= rpm then
  local remove_count = count - rpm + 1
  local rpm_wait = scores[remove_count] + window - now + 50
  if rpm_wait > wait then wait = rpm_wait end
end
if tpm > 0 and used + charge > tpm then
  local needed = used + charge - tpm
  local removed = 0
  for i = 1, #charges do
    removed = removed + charges[i]
    if removed >= needed then
      local tpm_wait = scores[i] + window - now + 50
      if tpm_wait > wait then wait = tpm_wait end
      break
    end
  end
end
if wait > 0 then return {0, wait} end
redis.call('ZADD', key, now, nonce .. '|' .. tostring(charge))
redis.call('PEXPIRE', key, 120000)
return {1, 0}
"""


def _get_shared_redis_client() -> Any:
    if time.monotonic() < _shared_redis_retry_after:
        return None
    return get_redis_client(required=False)


def _reserve_shared(key: str, rpm_limit: int, tpm_limit: int, token_count: int) -> float | None:
    global _shared_redis_retry_after, _shared_redis_warned
    client = _get_shared_redis_client()
    if client is None:
        return None
    charge = _clamp_token_charge(tpm_limit, token_count) if tpm_limit > 0 else max(1, int(token_count or 1))
    redis_key = "novelbuilder:llm_rate:" + hashlib.sha256(key.encode("utf-8")).hexdigest()
    try:
        allowed, wait_ms = client.eval(
            _SHARED_RATE_LIMIT_SCRIPT,
            1,
            redis_key,
            int(rpm_limit),
            int(tpm_limit),
            charge,
            uuid.uuid4().hex,
        )
        _shared_redis_retry_after = 0.0
        _shared_redis_warned = False
        if int(allowed) == 1:
            return 0.0
        return max(float(wait_ms) / 1000.0, 0.05)
    except Exception as exc:  # pragma: no cover - depends on external Redis
        with _shared_redis_lock:
            _shared_redis_retry_after = max(
                _shared_redis_retry_after,
                time.monotonic() + _SHARED_REDIS_RETRY_COOLDOWN_SECONDS,
            )
        if not _shared_redis_warned:
            logger.warning("shared LLM rate limiter unavailable; using process-local fallback: %r", exc)
            _shared_redis_warned = True
        return None


def _reserve_combined_local(key: str, rpm_limit: int, tpm_limit: int, token_count: int) -> float:
    charge = _clamp_token_charge(tpm_limit, token_count) if tpm_limit > 0 else max(1, int(token_count or 1))
    with _combined_lock:
        now = time.monotonic()
        cutoff = now - 60.0
        for stale_key, stale_entries in list(_combined_usage.items()):
            if not any(ts >= cutoff for ts, _ in stale_entries):
                _combined_usage.pop(stale_key, None)
        if key not in _combined_usage and len(_combined_usage) >= _COMBINED_USAGE_LIMIT:
            raise RuntimeError("local LLM rate limiter capacity reached")
        entries = [(ts, amount) for ts, amount in _combined_usage.get(key, []) if ts >= cutoff]
        _combined_usage[key] = entries
        used = sum(amount for _, amount in entries)
        wait_secs = 0.0
        if rpm_limit > 0 and len(entries) >= rpm_limit:
            remove_count = len(entries) - rpm_limit + 1
            wait_secs = max(wait_secs, entries[remove_count - 1][0] + 60.0 - now + 0.05)
        if tpm_limit > 0 and used + charge > tpm_limit:
            needed = used + charge - tpm_limit
            removed = 0
            for ts, amount in entries:
                removed += amount
                if removed >= needed:
                    wait_secs = max(wait_secs, ts + 60.0 - now + 0.05)
                    break
        if wait_secs <= 0:
            entries.append((now, charge))
            return 0.0
        return max(wait_secs, 0.05)


def rate_limit_combined_sync(key: str, rpm_limit: int, tpm_limit: int, token_count: int) -> None:
    if rpm_limit <= 0 and tpm_limit <= 0:
        return
    while True:
        wait_secs = _reserve_shared(key, rpm_limit, tpm_limit, token_count)
        if wait_secs is None:
            wait_secs = _reserve_combined_local(key, rpm_limit, tpm_limit, token_count)
        if wait_secs <= 0:
            return
        time.sleep(wait_secs)


async def rate_limit_combined_async(key: str, rpm_limit: int, tpm_limit: int, token_count: int) -> None:
    if rpm_limit <= 0 and tpm_limit <= 0:
        return
    while True:
        wait_secs = await asyncio.to_thread(_reserve_shared, key, rpm_limit, tpm_limit, token_count)
        if wait_secs is None:
            wait_secs = await asyncio.to_thread(_reserve_combined_local, key, rpm_limit, tpm_limit, token_count)
        if wait_secs <= 0:
            return
        await asyncio.sleep(wait_secs)


def _text_token_estimate(text: str) -> int:
    """Conservative local token estimate without tokenizer dependencies."""
    if not text:
        return 0
    cjk = 0
    other = 0
    for ch in text:
        if ch.isspace():
            continue
        code = ord(ch)
        if (
            0x4E00 <= code <= 0x9FFF
            or 0x3400 <= code <= 0x4DBF
            or 0x3040 <= code <= 0x30FF
            or 0xAC00 <= code <= 0xD7AF
        ):
            cjk += 1
        else:
            other += 1
    return cjk + math.ceil(other / 4)


def estimate_tokens(value: Any, max_output_tokens: int = 0) -> int:
    """Estimate request token charge from common LangChain/OpenAI payload shapes."""
    total = max(0, int(max_output_tokens or 0))
    if value is None:
        return max(total, 1)
    if isinstance(value, str):
        return max(total + _text_token_estimate(value), 1)
    if isinstance(value, dict):
        for key in ("content", "text", "value", "input"):
            if key in value:
                total += estimate_tokens(value[key], 0)
        return max(total, 1)
    if isinstance(value, (list, tuple)):
        for item in value:
            total += estimate_tokens(item, 0)
        return max(total, 1)

    content = getattr(value, "content", None)
    if content is not None:
        total += estimate_tokens(content, 0)
    else:
        total += _text_token_estimate(str(value))
    return max(total, 1)


def _clamp_token_charge(tpm_limit: int, token_count: int) -> int:
    if tpm_limit <= 0:
        return 0
    # A single oversized prompt should not deadlock forever; count it as a full
    # minute's budget and let the provider enforce its hard context limit.
    return max(1, min(int(token_count or 1), tpm_limit))


async def rate_limit_async(key: str, rpm_limit: int) -> None:
    """Enforce rpm_limit req/min using a 60-second sliding window."""
    await rate_limit_combined_async(key, rpm_limit, 0, 1)


async def rate_limit_tokens_async(key: str, tpm_limit: int, token_count: int) -> None:
    """Enforce tpm_limit tokens/min using a 60-second sliding window."""
    await rate_limit_combined_async(key, 0, tpm_limit, token_count)


def rate_limit_sync(key: str, rpm_limit: int) -> None:
    """Synchronous counterpart to rate_limit_async."""
    rate_limit_combined_sync(key, rpm_limit, 0, 1)


def rate_limit_tokens_sync(key: str, tpm_limit: int, token_count: int) -> None:
    """Synchronous counterpart to rate_limit_tokens_async."""
    rate_limit_combined_sync(key, 0, tpm_limit, token_count)


def apply_llm_limits(llm: Any, key: str, rpm_limit: int, tpm_limit: int, max_output_tokens: int = 0) -> Any:
    """Wrap invoke/ainvoke to enforce per-profile RPM and TPM throttling."""
    orig_invoke = llm.invoke
    orig_ainvoke = llm.ainvoke

    def invoke(input: Any, config: Any = None, **kwargs: Any) -> Any:
        rate_limit_combined_sync(key, rpm_limit, tpm_limit, estimate_tokens(input, max_output_tokens))
        return orig_invoke(input, config=config, **kwargs)

    async def ainvoke(input: Any, config: Any = None, **kwargs: Any) -> Any:
        await rate_limit_combined_async(key, rpm_limit, tpm_limit, estimate_tokens(input, max_output_tokens))
        return await orig_ainvoke(input, config=config, **kwargs)

    return LLMWrapper(llm, invoke, ainvoke)


def apply_rpm_limit(llm: Any, key: str, rpm_limit: int) -> Any:
    """Backward-compatible RPM-only wrapper."""
    return apply_llm_limits(llm, key, rpm_limit, 0, 0)
