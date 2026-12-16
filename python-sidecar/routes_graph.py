from __future__ import annotations

import asyncio
from collections.abc import Callable
from typing import Any

from fastapi import APIRouter, HTTPException

from api_models import (
    GraphContextRequest,
    GraphQueryRequest,
    GraphUpsertRequest,
    ProjectDeleteRequest,
)


router = APIRouter()

_neo4j_provider: Callable[[], Any] | None = None
_neo4j_enabled_provider: Callable[[], bool] | None = None


def configure_graph_runtime(
    neo4j_provider: Callable[[], Any],
    neo4j_enabled_provider: Callable[[], bool],
) -> None:
    """Bind process-owned clients without importing the executable module."""
    global _neo4j_provider, _neo4j_enabled_provider
    _neo4j_provider = neo4j_provider
    _neo4j_enabled_provider = neo4j_enabled_provider


def get_neo4j():
    if _neo4j_provider is None:
        raise RuntimeError("graph runtime provider is not configured")
    return _neo4j_provider()


def neo4j_enabled() -> bool:
    if _neo4j_enabled_provider is None:
        return False
    return _neo4j_enabled_provider()


def _load_project_graph_snapshot(project_id: str) -> dict:
    """Read canonical relational data before making external graph writes."""
    from agent.db_memory import load_project_world

    return load_project_world(project_id)


@router.get("/graph/entities/{project_id}")
async def graph_entities(project_id: str):
    """Return the full project knowledge graph (nodes and edges)."""
    return await get_neo4j().get_project_graph(project_id)


@router.post("/graph/context")
async def graph_context(req: GraphContextRequest):
    """Return bounded one/two-hop character paths for chapter planning."""
    paths = await get_neo4j().get_chapter_relationship_context(
        req.project_id,
        req.character_names,
        req.chapter_before,
        req.limit,
    )
    return {"paths": paths}


@router.post("/graph/query")
async def graph_query(req: GraphQueryRequest):
    """Execute a validated, project-rooted diagnostic read query."""
    results = await get_neo4j().query(req.cypher, req.params, max_records=500)
    return {"results": results}


@router.post("/graph/upsert")
async def graph_upsert(req: GraphUpsertRequest):
    """Upsert a relationally-owned graph entity and its bounded relations."""
    neo4j = get_neo4j()
    if req.entity_type == "Character":
        await neo4j.upsert_character(
            project_id=req.project_id,
            char_id=req.entity_id,
            name=req.name,
            role_type=req.properties.get("role_type", "supporting"),
            core_traits=req.properties.get("core_traits", ""),
        )
        relations = []
        for relation in req.relations:
            target_id = str(relation.get("target_id") or "").strip()
            if not target_id:
                raise HTTPException(status_code=400, detail="relation target_id is required")
            relations.append({
                "from_id": req.entity_id,
                "to_id": target_id,
                "rel_type": str(relation.get("rel_type") or "RELATES_TO")[:100],
                "description": str(relation.get("description") or "")[:10_000],
            })
        await neo4j.replace_character_outgoing_relations(
            req.project_id,
            req.entity_id,
            relations,
        )
    elif req.entity_type == "Rule":
        await neo4j.upsert_rule(
            project_id=req.project_id,
            rule_id=req.entity_id,
            content=req.properties.get("content", req.name),
            immutable=req.properties.get("immutable", True),
            priority=req.properties.get("priority", 5),
        )
    elif req.entity_type == "Foreshadowing":
        await neo4j.upsert_foreshadowing(
            project_id=req.project_id,
            fs_id=req.entity_id,
            content=req.properties.get("content", req.name),
            status=req.properties.get("status", "active"),
            priority=req.properties.get("priority", 3),
        )
    elif req.entity_type == "Event":
        await neo4j.upsert_event(
            project_id=req.project_id,
            event_id=req.entity_id,
            description=req.properties.get("description", req.name),
            chapter_num=req.properties.get("chapter_num", 0),
            involved_chars=req.properties.get("involved_chars", []),
        )
    else:  # The Pydantic model prevents this branch; retain an explicit boundary.
        raise HTTPException(status_code=400, detail=f"Unknown entity_type: {req.entity_type}")
    return {"ok": True, "entity_id": req.entity_id}


@router.post("/graph/sync-project/{project_id}")
async def graph_sync_project(project_id: str):
    """Replace the project graph from one relational snapshot."""
    neo4j = get_neo4j()
    snapshot = await asyncio.to_thread(_load_project_graph_snapshot, project_id)
    await neo4j.replace_project_snapshot(
        project_id,
        snapshot["project"],
        snapshot["characters"],
        snapshot["foreshadowings"],
        snapshot["rules"],
        snapshot["relations"],
    )
    return {
        "ok": True,
        "synced": {
            "characters": len(snapshot["characters"]),
            "rules": len(snapshot["rules"]),
            "foreshadowings": len(snapshot["foreshadowings"]),
            "relations": len(snapshot["relations"]),
        },
    }


@router.post("/graph/delete-project")
async def graph_delete_project(req: ProjectDeleteRequest):
    if not neo4j_enabled():
        return {"ok": True, "deleted": False, "disabled": True}
    await get_neo4j().delete_project_graph(req.project_id)
    return {"ok": True, "deleted": True}
