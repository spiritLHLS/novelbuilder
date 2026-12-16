from __future__ import annotations

import asyncio
import threading
from contextlib import asynccontextmanager
from dataclasses import dataclass

from fastapi import APIRouter, HTTPException

from api_models import AcceptedMemoryInvalidateRequest, AcceptedMemoryRefreshRequest, ProjectDeleteRequest
from agent.nodes.memory import (
    OptionalMemorySynchronizationError,
    delete_project_memory,
    invalidate_accepted_memory,
    refresh_accepted_memory,
)


router = APIRouter()


@dataclass
class _ProjectLockEntry:
    lock: asyncio.Lock
    users: int = 0


_project_locks: dict[str, _ProjectLockEntry] = {}
_project_locks_guard = threading.RLock()


def _acquire_project_lock_entry(project_id: str) -> _ProjectLockEntry:
    """Find/create and retain a project lock in one cross-request critical section."""
    with _project_locks_guard:
        entry = _project_locks.get(project_id)
        if entry is None:
            entry = _ProjectLockEntry(lock=asyncio.Lock())
            _project_locks[project_id] = entry
        entry.users += 1
        return entry


def _release_project_lock_entry(project_id: str, entry: _ProjectLockEntry) -> None:
    with _project_locks_guard:
        entry.users -= 1
        if entry.users == 0 and _project_locks.get(project_id) is entry:
            _project_locks.pop(project_id, None)


@asynccontextmanager
async def _project_lock(project_id: str):
    """Serialize one project's callbacks without retaining idle locks forever."""
    entry = _acquire_project_lock_entry(project_id)
    try:
        async with entry.lock:
            yield
    finally:
        _release_project_lock_entry(project_id, entry)


@router.post("/agent/memory/refresh")
async def refresh_memory(req: AcceptedMemoryRefreshRequest):
    """Refresh auxiliary memory only from a post-commit approved chapter."""
    if req.status != "approved" or req.post_process_status != "completed":
        raise HTTPException(status_code=409, detail="memory refresh requires an approved settled chapter")
    try:
        async with _project_lock(req.project_id):
            accepted = await refresh_accepted_memory(
                req.project_id,
                req.chapter_num,
                req.chapter_version,
                req.final_text,
                req.chapter_summary,
                req.llm_config,
            )
    except OptionalMemorySynchronizationError:
        raise HTTPException(status_code=503, detail="optional graph memory refresh failed") from None
    return {
        "ok": True,
        "accepted": accepted,
        "project_id": req.project_id,
        "chapter_num": req.chapter_num,
        "chapter_version": req.chapter_version,
    }


@router.post("/agent/memory/invalidate")
async def invalidate_memory(req: AcceptedMemoryInvalidateRequest):
    """Remove optional memory for chapter revisions that are no longer canon."""
    versions = {item.chapter_num: item.chapter_version for item in req.items}
    try:
        async with _project_lock(req.project_id):
            removed = await invalidate_accepted_memory(req.project_id, versions, req.llm_config)
    except OptionalMemorySynchronizationError:
        raise HTTPException(status_code=503, detail="optional graph memory invalidation failed") from None
    return {"ok": True, "project_id": req.project_id, "removed": removed}


@router.post("/agent/memory/delete-project")
async def delete_memory(req: ProjectDeleteRequest):
    """Idempotently remove all optional continuity memory for one project."""
    try:
        async with _project_lock(req.project_id):
            removed = await delete_project_memory(req.project_id)
    except OptionalMemorySynchronizationError:
        raise HTTPException(status_code=503, detail="project memory deletion failed") from None
    return {"ok": True, "project_id": req.project_id, **removed}
