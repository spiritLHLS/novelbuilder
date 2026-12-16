from __future__ import annotations

import hashlib
import uuid


def graph_memory_group_id(project_id: str) -> str:
    """Return a Graphiti-safe, non-reversible tenant partition identifier."""
    normalized = str(project_id or "").strip()
    if not normalized:
        raise ValueError("project_id is required for graph memory")
    digest = hashlib.sha256(normalized.encode("utf-8")).hexdigest()[:32]
    return f"nbp_{digest}"


def graph_memory_episode_id(project_id: str, chapter_num: int) -> str:
    """Keep regeneration of one chapter idempotent within its project."""
    if chapter_num <= 0:
        raise ValueError("chapter_num must be positive for graph memory")
    identity = f"novelbuilder://{str(project_id).strip()}/chapter/{chapter_num}"
    return str(uuid.uuid5(uuid.NAMESPACE_URL, identity))
