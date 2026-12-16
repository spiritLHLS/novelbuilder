"""Process-owned runtime dependencies shared by routers and agent helpers.

The executable module configures this registry once during startup.  Modules
that are imported by the executable must not import it back by name: when
started as ``python main.py``, that would construct a second ``main`` module
with independent pools and service singletons.
"""
from __future__ import annotations

from threading import RLock
from typing import Any, Callable


_UNSET = object()
_lock = RLock()
_db_provider: Callable[[], Any] | None = None
_db_releaser: Callable[[Any], None] | None = None
_qdrant_provider: Callable[[], Any] | None = None
_analyzer_provider: Callable[[], tuple[Any, ...]] | None = None
_psycopg2_module: Any = _UNSET


def configure_runtime(
    *,
    db_provider: Callable[[], Any],
    db_releaser: Callable[[Any], None],
    qdrant_provider: Callable[[], Any],
    analyzer_provider: Callable[[], tuple[Any, ...]],
    psycopg2_module: Any,
) -> None:
    """Install the current process's already-created runtime providers."""
    global _db_provider, _db_releaser, _qdrant_provider, _analyzer_provider, _psycopg2_module
    with _lock:
        _db_provider = db_provider
        _db_releaser = db_releaser
        _qdrant_provider = qdrant_provider
        _analyzer_provider = analyzer_provider
        _psycopg2_module = psycopg2_module


def _required(name: str, provider: Callable[..., Any] | None) -> Callable[..., Any]:
    if provider is None:
        raise RuntimeError(f"runtime provider {name} is not configured")
    return provider


def get_db() -> Any:
    with _lock:
        provider = _required("db", _db_provider)
    return provider()


def put_db(connection: Any) -> None:
    with _lock:
        releaser = _required("db releaser", _db_releaser)
    releaser(connection)


def get_qdrant() -> Any:
    with _lock:
        provider = _required("qdrant", _qdrant_provider)
    return provider()


def get_analyzers() -> tuple[Any, ...]:
    with _lock:
        provider = _required("analyzers", _analyzer_provider)
    return provider()


def get_psycopg2() -> Any:
    with _lock:
        if _psycopg2_module is _UNSET:
            raise RuntimeError("runtime provider psycopg2 is not configured")
        return _psycopg2_module
