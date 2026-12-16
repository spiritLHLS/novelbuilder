"""Model-specific request policy shared by sidecar LLM transports."""
from __future__ import annotations

import hashlib
import re
import threading
import time
from typing import Any


# Models that require max_completion_tokens instead of max_tokens (e.g. o1, o3, o4-mini).
_O_SERIES_RE = re.compile(r"\bo[1-9](-mini|-preview|-pro)?\b", re.IGNORECASE)
_OPTIONAL_OPENAI_CAPABILITIES = (
    "reasoning_effort",
    "top_p",
    "frequency_penalty",
    "presence_penalty",
    "seed",
    "response_format",
)
_CAPABILITY_CACHE_TTL_SECONDS = 6 * 60 * 60
_CAPABILITY_CACHE_LIMIT = 2_048
_completion_tokens_capability_lock = threading.RLock()
_completion_tokens_capabilities: dict[str, float] = {}
_unsupported_parameter_capabilities: dict[str, float] = {}


def _prune_capability_cache_locked(now: float, preserve: tuple[str, str] | None = None) -> None:
    for cache in (_completion_tokens_capabilities, _unsupported_parameter_capabilities):
        for key, expires_at in list(cache.items()):
            if expires_at <= now:
                cache.pop(key, None)
    for cache, preserve_key in (
        (_completion_tokens_capabilities, preserve[0] if preserve else ""),
        (_unsupported_parameter_capabilities, preserve[1] if preserve else ""),
    ):
        while len(cache) > _CAPABILITY_CACHE_LIMIT:
            candidates = ((key, expires_at) for key, expires_at in cache.items() if key != preserve_key)
            oldest = min(candidates, key=lambda item: item[1], default=None)
            if oldest is None:
                break
            cache.pop(oldest[0], None)


def _is_long_reasoning_model(model: str) -> bool:
    normalized = str(model or "").strip().lower()
    return "mimo-v2.5-pro" in normalized or "deepseek-v4-pro" in normalized


def _reasoning_attempts(cfg: dict[str, Any]) -> list[str]:
    effort = str(cfg.get("reasoning_effort") or "").strip().lower()
    if cfg.get("failover_managed"):
        return [effort]
    if _is_long_reasoning_model(str(cfg.get("model") or "")) and effort == "high":
        return ["high", "medium", "low"]
    return [effort]


def _needs_completion_tokens(model: str, cfg: dict) -> bool:
    """Return True when max_completion_tokens should be used instead of max_tokens."""
    if cfg.get("use_max_completion_tokens", False) or bool(_O_SERIES_RE.search(model)):
        return True
    key = _completion_tokens_capability_key(model, cfg)
    with _completion_tokens_capability_lock:
        now = time.monotonic()
        _prune_capability_cache_locked(now)
        return _completion_tokens_capabilities.get(key, 0.0) > now


def remember_completion_tokens_capability(cfg: dict[str, Any]) -> None:
    model = str(cfg.get("model") or "").strip()
    if not model:
        return
    key = _completion_tokens_capability_key(model, cfg)
    with _completion_tokens_capability_lock:
        now = time.monotonic()
        _prune_capability_cache_locked(now)
        _completion_tokens_capabilities[key] = now + _CAPABILITY_CACHE_TTL_SECONDS
        _prune_capability_cache_locked(now, preserve=(key, ""))


def _completion_tokens_capability_key(model: str, cfg: dict[str, Any]) -> str:
    credential_hash = hashlib.sha256(
        str(cfg.get("api_key") or "").encode("utf-8")
    ).hexdigest()
    return "\0".join((
        str(cfg.get("rate_limit_key") or "").strip().lower(),
        str(cfg.get("base_url") or "").strip().rstrip("/").lower(),
        str(cfg.get("api_style") or "").strip().lower(),
        str(model or "").strip().lower(),
        credential_hash,
    ))


def with_cached_model_capabilities(cfg: dict[str, Any]) -> dict[str, Any]:
    resolved = dict(cfg or {})
    model = str(resolved.get("model") or "").strip()
    if not model:
        return resolved
    prefix = _completion_tokens_capability_key(model, resolved)
    with _completion_tokens_capability_lock:
        now = time.monotonic()
        _prune_capability_cache_locked(now)
        unsupported = {
            parameter
            for parameter in _OPTIONAL_OPENAI_CAPABILITIES
            if _unsupported_parameter_capabilities.get(f"{prefix}\0{parameter}", 0.0) > now
        }
    for parameter in unsupported:
        if parameter == "response_format":
            resolved["json_mode"] = False
        else:
            resolved.pop(parameter, None)
    return resolved


def remember_unsupported_model_parameter(cfg: dict[str, Any], exc: BaseException) -> str:
    parts = [str(exc), str(getattr(exc, "detail", "") or ""), str(getattr(exc, "body", "") or "")]
    response = getattr(exc, "response", None)
    if response is not None:
        parts.append(str(getattr(response, "text", "") or ""))
    detail = " ".join(parts).lower()
    if not any(marker in detail for marker in (
        "unrecognized request argument",
        "unknown parameter",
        "unsupported parameter",
        "parameter is not supported",
    )):
        return ""
    model = str(cfg.get("model") or "").strip()
    if not model:
        return ""
    sent = {
        "reasoning_effort": bool(str(cfg.get("reasoning_effort") or "").strip()),
        "top_p": cfg.get("top_p") is not None,
        "frequency_penalty": cfg.get("frequency_penalty") is not None,
        "presence_penalty": cfg.get("presence_penalty") is not None,
        "seed": cfg.get("seed") is not None,
        "response_format": bool(cfg.get("json_mode")),
    }
    prefix = _completion_tokens_capability_key(model, cfg)
    for parameter in _OPTIONAL_OPENAI_CAPABILITIES:
        if sent[parameter] and parameter in detail:
            with _completion_tokens_capability_lock:
                now = time.monotonic()
                _prune_capability_cache_locked(now)
                key = f"{prefix}\0{parameter}"
                _unsupported_parameter_capabilities[key] = now + _CAPABILITY_CACHE_TTL_SECONDS
                _prune_capability_cache_locked(now, preserve=("", key))
            return parameter
    return ""
