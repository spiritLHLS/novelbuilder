"""Process-wide synchronous Redis client lifecycle."""
from __future__ import annotations

import os
import threading
from typing import Any

from runtime_capabilities import deployment_redis_enabled

try:
    import redis as _redis_module
except Exception:  # pragma: no cover - Redis is optional in reduced profiles.
    _redis_module = None


_client: Any = None
_client_url = ""
_client_lock = threading.RLock()


class RedisDisabledError(RuntimeError):
    """Redis is intentionally disabled; local memory fences remain usable."""


def _bounded_timeout(name: str, default: float) -> float:
    try:
        value = float(os.getenv(name, str(default)))
    except (TypeError, ValueError):
        value = default
    return min(max(value, 0.1), 60.0)


def _close_client(client: Any) -> None:
    if client is None:
        return
    try:
        close = getattr(client, "close", None)
        if callable(close):
            close()
            return
        pool = getattr(client, "connection_pool", None)
        disconnect = getattr(pool, "disconnect", None)
        if callable(disconnect):
            disconnect()
    except Exception:
        # Shutdown and controlled endpoint replacement must still release the
        # remaining sidecar resources when Redis is already unavailable.
        return


def get_redis_client(*, required: bool = True) -> Any:
    """Return one thread-safe client and one connection pool per sidecar process."""
    global _client, _client_url
    redis_url = os.getenv("REDIS_URL", "redis://127.0.0.1:6379").strip()
    if not deployment_redis_enabled() or not redis_url:
        if required:
            raise RedisDisabledError("Redis is disabled for this deployment profile")
        return None
    if _redis_module is None:
        if required:
            raise RuntimeError("Redis client is unavailable for this deployment profile")
        return None

    stale = None
    with _client_lock:
        if _client is not None and _client_url == redis_url:
            return _client
        replacement = _redis_module.from_url(
            redis_url,
            decode_responses=True,
            socket_connect_timeout=_bounded_timeout("REDIS_CONNECT_TIMEOUT_SECONDS", 2.0),
            socket_timeout=_bounded_timeout("REDIS_SOCKET_TIMEOUT_SECONDS", 5.0),
            health_check_interval=30,
        )
        stale, _client = _client, replacement
        _client_url = redis_url
        client = _client
    _close_client(stale)
    return client


def close_redis_client() -> None:
    """Detach before closing so late callers create a fresh client safely."""
    global _client, _client_url
    with _client_lock:
        client, _client = _client, None
        _client_url = ""
    _close_client(client)
