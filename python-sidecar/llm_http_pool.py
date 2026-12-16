"""Lifecycle-managed HTTP clients for direct provider requests.

LangChain owns its own transport pool.  The direct Responses compatibility path
and lightweight discovery/embedding calls share these clients without making
tests or local adapters lose their ability to inject a lightweight client.
"""
from __future__ import annotations

import asyncio
import threading
import weakref
from collections.abc import Callable
from typing import Any

import httpx


_REAL_SYNC_CLIENT = httpx.Client
_REAL_ASYNC_CLIENT = httpx.AsyncClient
_lock = threading.RLock()
_sync_client: httpx.Client | None = None
_async_clients: weakref.WeakKeyDictionary[Any, httpx.AsyncClient] = weakref.WeakKeyDictionary()


def acquire_sync_client(
    factory: Callable[..., Any],
    timeout: httpx.Timeout,
) -> tuple[Any, bool]:
    """Return a shared production client or an owned injected test client."""
    if factory is not _REAL_SYNC_CLIENT:
        return factory(timeout=timeout), True
    global _sync_client
    with _lock:
        if _sync_client is None or getattr(_sync_client, "is_closed", False):
            _sync_client = factory(timeout=None)
        return _sync_client, False


async def acquire_async_client(
    factory: Callable[..., Any],
    timeout: httpx.Timeout,
) -> tuple[Any, bool]:
    """Return one async client per running event loop.

    Async transports cannot safely be shared across unrelated event loops (a
    common pattern in isolated unit tests), so the loop is part of the pool key.
    """
    if factory is not _REAL_ASYNC_CLIENT:
        return factory(timeout=timeout), True
    loop = asyncio.get_running_loop()
    with _lock:
        client = _async_clients.get(loop)
        if client is None or getattr(client, "is_closed", False):
            client = factory(timeout=None)
            _async_clients[loop] = client
        return client, False


def close_owned_sync_client(client: Any) -> None:
    close = getattr(client, "close", None)
    if callable(close):
        close()
        return
    exit_method = getattr(client, "__exit__", None)
    if callable(exit_method):
        exit_method(None, None, None)


async def close_owned_async_client(client: Any) -> None:
    close = getattr(client, "aclose", None)
    if callable(close):
        result = close()
        if result is not None:
            await result
        return
    exit_method = getattr(client, "__aexit__", None)
    if callable(exit_method):
        result = exit_method(None, None, None)
        if result is not None:
            await result


def close_sync_clients() -> None:
    global _sync_client
    with _lock:
        client, _sync_client = _sync_client, None
    if client is not None:
        close_owned_sync_client(client)


async def close_async_clients() -> None:
    with _lock:
        clients = list(_async_clients.values())
        _async_clients.clear()
    for client in clients:
        await close_owned_async_client(client)
