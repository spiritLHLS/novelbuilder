from __future__ import annotations

from fastapi import APIRouter, HTTPException, Query

from api_models import (
    VectorDeleteBySourceRequest,
    VectorDeleteBySourcesRequest,
    VectorDeleteProjectRequest,
    VectorRebuildRequest,
    VectorSearchRequest,
    VectorUpsertRequest,
)
from runtime_context import get_qdrant as _runtime_get_qdrant


router = APIRouter()


def get_qdrant():
    return _runtime_get_qdrant()


@router.post("/vector/upsert")
async def vector_upsert(req: VectorUpsertRequest):
    store = get_qdrant()
    point_id = await store.upsert(
        project_id=req.project_id,
        collection=req.collection,
        content=req.content,
        metadata=req.metadata,
        point_id=req.point_id,
    )
    return {"ok": True, "point_id": point_id}


@router.post("/vector/search")
async def vector_search(req: VectorSearchRequest):
    store = get_qdrant()
    from vector_store.qdrant_store import COLLECTIONS

    req.query = req.query.strip()
    if not req.query:
        raise HTTPException(status_code=400, detail="query is required")

    limit = req.top_k or req.limit or 5
    limit = max(1, min(int(limit), 50))
    requested = req.collections or ([req.collection] if req.collection else list(COLLECTIONS))
    collections = [name for name in dict.fromkeys(requested) if name in COLLECTIONS]
    if not collections:
        raise HTTPException(status_code=400, detail="no valid vector collection selected")

    hits = await store.search_collections(
        project_id=req.project_id,
        collections=collections,
        query=req.query,
        limit=limit,
        score_threshold=req.score_threshold,
        chapter_before=req.chapter_before,
        index_revision=req.index_revision,
    )
    return {"hits": hits, "results": hits}


async def _upsert_vector_batch(req: VectorRebuildRequest) -> int:
    store = get_qdrant()
    by_collection: dict[str, list[dict]] = {}
    for item in req.items:
        collection = item.get("collection", "world_knowledge")
        by_collection.setdefault(collection, []).append(item)

    inserted = 0
    for collection, items in by_collection.items():
        await store.upsert_batch(
            project_id=req.project_id,
            collection=collection,
            items=items,
        )
        inserted += len(items)
    return inserted


@router.post("/vector/upsert-batch")
async def vector_upsert_batch(req: VectorRebuildRequest):
    """Incrementally upsert a bounded batch without removing other sources."""
    inserted = await _upsert_vector_batch(req)
    return {"ok": True, "inserted": inserted}


@router.get("/vector/status/{project_id}")
async def vector_status(
    project_id: str,
    index_revision: str | None = Query(default=None, min_length=1, max_length=128),
):
    store = get_qdrant()
    stats = await store.get_collection_stats(project_id, index_revision=index_revision)
    total = sum(item["count"] for item in stats)
    return {
        "project_id": project_id,
        "index_revision": index_revision,
        "collections": stats,
        "total_chunks": total,
    }


@router.post("/vector/delete-by-source")
async def vector_delete_by_source(req: VectorDeleteBySourceRequest):
    store = get_qdrant()
    await store.delete_by_source_id(req.project_id, req.source_id)
    return {"ok": True}


@router.post("/vector/delete-by-sources")
async def vector_delete_by_sources(req: VectorDeleteBySourcesRequest):
    store = get_qdrant()
    await store.delete_by_source_ids(
        req.project_id,
        [str(source_id) for source_id in req.source_ids],
        {str(source_id): revision for source_id, revision in req.keep_source_revisions.items()},
        {str(source_id): revision for source_id, revision in req.delete_source_revisions.items()},
    )
    return {"ok": True, "deleted_sources": len(req.source_ids)}


@router.post("/vector/delete-project")
async def vector_delete_project(req: VectorDeleteProjectRequest):
    """Delete all vectors, preserve a completed revision, or discard one staged revision."""
    store = get_qdrant()
    if req.delete_index_revision:
        await store.delete_project_index_revision(req.project_id, req.delete_index_revision)
    elif req.delete_source_revision:
        await store.delete_project_revision(req.project_id, req.delete_source_revision)
    else:
        await store.delete_all_project_vectors(
            req.project_id,
            req.keep_source_revision,
            req.keep_index_revision,
        )
    return {"ok": True}
