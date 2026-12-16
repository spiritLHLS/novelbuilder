"""
Qdrant vector store wrapper for NovelBuilder.

Collections (per project):
  • chapter_summaries   — chapter-level summaries for narrative continuity
  • style_samples       — reference material style snippets
  • character_voices    — character dialogue samples
  • world_knowledge     — world bible chunks

Embedding: sentence-transformers (local, no API cost).
Dimension: 768 (paraphrase-multilingual-mpnet-base-v2)
"""
from __future__ import annotations

import asyncio
import hashlib
import logging
import os
import threading
import uuid
from typing import Any

from qdrant_client import AsyncQdrantClient
from qdrant_client.models import (
    Distance,
    VectorParams,
    PointStruct,
    Filter,
    FieldCondition,
    MatchValue,
    Range,
)

logger = logging.getLogger(__name__)

VECTOR_DIM = 768
COLLECTIONS = ["chapter_summaries", "style_samples", "character_voices", "world_knowledge", "sensory_samples"]
VECTOR_UPSERT_BATCH_SIZE = 128

# Sentinel — distinguishes "not yet tried" (None) from "permanently failed" (_FAILED)
_FAILED = object()
_embedder = None
_embedder_lock = threading.Lock()


def _load_embedder_transformers():
    """Load embedding model via transformers directly, avoiding the SentenceTransformer
    .to(device) meta-tensor bug present in sentence-transformers >= 3.0 + older PyTorch."""
    import torch
    import torch.nn.functional as F
    from transformers import AutoTokenizer, AutoModel

    # Allow overriding the model path/name via env var so Docker images can pre-bake
    # the model weights without needing HuggingFace Hub access at runtime.
    # Use the full HF path so transformers can resolve it without sentence-transformers.
    model_name = os.getenv(
        "EMBEDDING_MODEL_PATH",
        "sentence-transformers/paraphrase-multilingual-mpnet-base-v2",
    )
    tokenizer = AutoTokenizer.from_pretrained(model_name)
    # low_cpu_mem_usage=False prevents meta-tensor creation which breaks .to(device)
    model = AutoModel.from_pretrained(
        model_name,
        low_cpu_mem_usage=False,
        torch_dtype=torch.float32,
    )
    model.eval()

    class _Embedder:
        def __init__(self, tok, mod):
            self._tok = tok
            self._mod = mod

        def encode(
            self,
            texts: str | list[str],
            normalize_embeddings: bool = True,
            show_progress_bar: bool = False,
            batch_size: int | None = None,
        ):
            is_single = isinstance(texts, str)
            inputs = self._tok(
                texts,
                return_tensors="pt",
                truncation=True,
                max_length=512,
                padding=True,
            )
            with torch.no_grad():
                out = self._mod(**inputs)
            hidden = out.last_hidden_state           # (1, seq, 768)
            mask = inputs["attention_mask"].unsqueeze(-1).float()
            pooled = (hidden * mask).sum(1) / mask.sum(1).clamp(min=1e-9)  # (1, 768)
            if normalize_embeddings:
                pooled = F.normalize(pooled, p=2, dim=-1)
            vectors = pooled.cpu().numpy()
            return vectors[0] if is_single else vectors

    return _Embedder(tokenizer, model)


def _get_embedder():
    """Lazy-load embedding model. Thread-safe. Permanent failures are cached."""
    global _embedder
    if _embedder is not None:
        return None if _embedder is _FAILED else _embedder

    with _embedder_lock:
        # Re-check after acquiring lock (double-checked locking)
        if _embedder is not None:
            return None if _embedder is _FAILED else _embedder

        # Strategy 1: load via transformers directly (avoids meta-tensor issue)
        try:
            model = _load_embedder_transformers()
            _embedder = model
            logger.info("Embedding model loaded via transformers")
            return _embedder
        except Exception as exc1:
            logger.warning("transformers embedder failed: %s", repr(exc1))

        # Strategy 2: sentence-transformers with explicit CPU device
        try:
            from sentence_transformers import SentenceTransformer
            st_name = os.getenv(
                "EMBEDDING_MODEL_PATH",
                "paraphrase-multilingual-mpnet-base-v2",
            )
            model = SentenceTransformer(
                st_name,
                device="cpu",
                model_kwargs={"low_cpu_mem_usage": False},
            )
            _embedder = model
            logger.info("Embedding model loaded via sentence-transformers")
            return _embedder
        except Exception as exc2:
            logger.warning("sentence-transformers embedder also failed: %s", repr(exc2))

        # Both strategies failed — mark as permanently unavailable
        _embedder = _FAILED
        logger.error("Embedding model unavailable; vector operations will be no-ops")
        return None


def embed(text: str) -> list[float] | None:
    model = _get_embedder()
    if model is None:
        return None
    vec = model.encode(text, normalize_embeddings=True, show_progress_bar=False)
    return vec.tolist()


def embed_many(texts: list[str]) -> list[list[float]] | None:
    """Encode a bounded batch in one model call rather than one call per item."""
    if not texts:
        return []
    model = _get_embedder()
    if model is None:
        return None
    try:
        vectors = model.encode(
            texts,
            normalize_embeddings=True,
            show_progress_bar=False,
            batch_size=min(32, len(texts)),
        )
    except TypeError:
        # Keep compatibility with lightweight test doubles and older encoders
        # that do not expose sentence-transformers' batch_size parameter.
        vectors = model.encode(texts, normalize_embeddings=True, show_progress_bar=False)
    return [vector.tolist() if hasattr(vector, "tolist") else list(vector) for vector in vectors]


def _stable_id(content: str) -> str:
    """Generate a stable UUID from text content (for idempotent upserts)."""
    h = hashlib.md5(content.encode()).hexdigest()
    return str(uuid.UUID(h))


def _stable_item_id(project_id: str, collection: str, item: dict) -> str:
    """Keep durable sources and staged revisions from sharing a Qdrant point."""
    metadata = item.get("metadata") or {}
    source_type = str(metadata.get("source_type") or "")
    source_id = str(metadata.get("source_id") or "")
    source_revision = str(metadata.get("source_revision") or "").strip()
    index_revision = str(metadata.get("index_revision") or "").strip()
    identity_parts = [str(project_id), collection, source_type, source_id, item["content"]]
    if source_revision:
        identity_parts.extend(("source_revision", source_revision))
    if index_revision:
        identity_parts.extend(("index_revision", index_revision))
    if source_revision or index_revision:
        # A staged rebuild must not replace the previous revision before its
        # entire batch is safely stored. Include an explicit logical point ID
        # when present so separately chunked source content remains distinct.
        identity_parts.extend(("item_id", str(item.get("id") or "")))
    identity = "\x00".join(identity_parts)
    return _stable_id(identity)


def _has_revision(item: dict) -> bool:
    metadata = item.get("metadata") or {}
    return bool(
        str(metadata.get("source_revision") or "").strip()
        or str(metadata.get("index_revision") or "").strip()
    )


class QdrantStore:
    """Async Qdrant client wrapper — singleton."""

    _instance: "QdrantStore | None" = None

    @classmethod
    def get_instance(cls) -> "QdrantStore":
        if cls._instance is None:
            cls._instance = cls()
        return cls._instance

    def __init__(self) -> None:
        url = os.getenv("QDRANT_URL", "http://127.0.0.1:6333")
        self._client = AsyncQdrantClient(url=url)
        logger.info("Qdrant client created: %s", url)

    def _collection_name(self, project_id: str, collection: str) -> str:
        """Map project_id + logical collection to a Qdrant collection name."""
        if collection not in COLLECTIONS:
            raise ValueError(f"unsupported vector collection: {collection}")
        normalized_project_id = str(project_id or "").strip()
        if not normalized_project_id:
            raise ValueError("project_id is required for vector operations")
        project_digest = hashlib.sha256(normalized_project_id.encode("utf-8")).hexdigest()[:32]
        return f"nb_{project_digest}__{collection}"

    async def ensure_collection(self, project_id: str, collection: str) -> None:
        """Create collection if it doesn't exist (idempotent, race-safe)."""
        name = self._collection_name(project_id, collection)
        try:
            await self._client.create_collection(
                collection_name=name,
                vectors_config=VectorParams(size=VECTOR_DIM, distance=Distance.COSINE),
            )
            logger.info("Created Qdrant collection: %s", name)
        except Exception as exc:
            # 409 Conflict means the collection already exists (pre-existing or
            # concurrent creation by another coroutine) — this is not an error.
            if getattr(exc, "status_code", None) == 409:
                return
            logger.error("ensure_collection failed for %s: %s", name, repr(exc), exc_info=True)
            raise

    async def upsert(
        self,
        project_id: str,
        collection: str,
        content: str,
        metadata: dict | None = None,
        point_id: str | None = None,
    ) -> str:
        """Embed and upsert a single document. Returns the point ID."""
        await self.ensure_collection(project_id, collection)
        vec = await asyncio.get_event_loop().run_in_executor(None, embed, content)
        if vec is None:
            raise RuntimeError(f"embedding model unavailable for content length {len(content)}")

        item = {"content": content, "metadata": metadata or {}, "id": point_id}
        # Explicit point IDs retain their existing in-place update semantics
        # for ordinary writes. A revisioned write is deliberately distinct so
        # a failed staged rebuild cannot overwrite the last complete revision.
        pid = _stable_item_id(project_id, collection, item) if _has_revision(item) else (
            point_id or _stable_item_id(project_id, collection, item)
        )
        payload = {**(metadata or {}), "project_id": project_id, "content": content}
        col = self._collection_name(project_id, collection)

        try:
            await self._client.upsert(
                collection_name=col,
                points=[PointStruct(id=pid, vector=vec, payload=payload)],
            )
        except Exception as exc:
            logger.error("Qdrant upsert failed: %s", repr(exc), exc_info=True)
            raise
        return pid

    async def upsert_batch(
        self,
        project_id: str,
        collection: str,
        items: list[dict],  # [{content, metadata?, id?}]
    ) -> None:
        """Batch upsert — single API call, prevents N+1 embedding calls."""
        if not items:
            return
        await self.ensure_collection(project_id, collection)
        col = self._collection_name(project_id, collection)

        loop = asyncio.get_event_loop()
        for start in range(0, len(items), VECTOR_UPSERT_BATCH_SIZE):
            batch = items[start:start + VECTOR_UPSERT_BATCH_SIZE]
            vecs = await loop.run_in_executor(None, embed_many, [item["content"] for item in batch])
            if vecs is None:
                raise RuntimeError("embedding model unavailable during batch upsert")
            if len(vecs) != len(batch):
                raise RuntimeError("embedding batch returned an unexpected vector count")

            points = []
            for item, vec in zip(batch, vecs):
                if vec is None:
                    continue
                pid = _stable_item_id(project_id, collection, item) if _has_revision(item) else (
                    item.get("id") or _stable_item_id(project_id, collection, item)
                )
                payload = {
                    **(item.get("metadata") or {}),
                    "project_id": project_id,
                    "content": item["content"],
                }
                points.append(PointStruct(id=pid, vector=vec, payload=payload))

            if not points:
                continue
            try:
                await self._client.upsert(collection_name=col, points=points)
                logger.info("Batch upsert %d points to %s", len(points), col)
            except Exception as exc:
                logger.error("Qdrant batch upsert failed: %s", repr(exc), exc_info=True)
                raise

    async def search(
        self,
        project_id: str,
        collection: str,
        query: str,
        limit: int = 5,
    ) -> list[dict]:
        """Semantic search. Returns [{id, score, content, metadata}]."""
        return await self.search_collections(project_id, [collection], query, limit)

    async def search_collections(
        self,
        project_id: str,
        collections: list[str],
        query: str,
        limit: int = 5,
        score_threshold: float | None = None,
        chapter_before: int | None = None,
        index_revision: str | None = None,
    ) -> list[dict]:
        """Search multiple logical collections while embedding the query once."""
        collections = [c for c in dict.fromkeys(collections) if c]
        if not collections:
            return []
        limit = max(1, min(int(limit or 5), 50))
        for collection in collections:
            await self.ensure_collection(project_id, collection)
        loop = asyncio.get_event_loop()
        vec = await loop.run_in_executor(None, embed, query)
        if vec is None:
            raise RuntimeError("embedding model unavailable during vector search")

        async def _search_one(collection: str) -> list[dict]:
            col = self._collection_name(project_id, collection)
            try:
                # Collections are already derived from the project ID, but
                # retain a payload fence as defense in depth against a bad
                # collection mapping or manually inserted foreign point.
                must = [
                    FieldCondition(
                        key="project_id",
                        match=MatchValue(value=project_id),
                    ),
                ]
                if chapter_before is not None:
                    must.append(FieldCondition(key="chapter_num", range=Range(lt=chapter_before)))
                if index_revision:
                    must.append(FieldCondition(key="index_revision", match=MatchValue(value=index_revision)))
                response = await self._client.query_points(
                    collection_name=col,
                    query=vec,
                    limit=limit,
                    with_payload=True,
                    score_threshold=score_threshold,
                    query_filter=Filter(must=must) if must else None,
                )
                results = response.points
                hits = []
                for r in results:
                    if score_threshold is not None and r.score < score_threshold:
                        continue
                    payload = r.payload or {}
                    if str(payload.get("project_id") or "").strip() != project_id:
                        logger.warning(
                            "Discarded vector result outside project payload scope: collection=%s",
                            col,
                        )
                        continue
                    hits.append({
                        "id": str(r.id),
                        "score": r.score,
                        "collection": collection,
                        "content": payload.get("content", ""),
                        "metadata": {k: v for k, v in payload.items() if k != "content"},
                    })
                return hits
            except Exception as exc:
                logger.error("Qdrant search failed on %s: %s", col, repr(exc), exc_info=True)
                raise

        try:
            grouped = await asyncio.gather(*[_search_one(collection) for collection in collections])
            hits = [hit for group in grouped for hit in group]
            hits.sort(key=lambda h: h.get("score", 0), reverse=True)
            return hits[:limit]
        except Exception as exc:
            logger.error("Qdrant multi-collection search failed: %s", repr(exc), exc_info=True)
            raise

    async def delete_project_collection(
        self,
        project_id: str,
        collection: str,
        keep_source_revision: str | None = None,
        keep_index_revision: str | None = None,
    ) -> None:
        """Delete all points for a project within a collection."""
        col = self._collection_name(project_id, collection)
        try:
            must_not = []
            if keep_source_revision:
                must_not.append(
                    FieldCondition(key="source_revision", match=MatchValue(value=keep_source_revision))
                )
            if keep_index_revision:
                must_not.append(
                    FieldCondition(key="index_revision", match=MatchValue(value=keep_index_revision))
                )
            await self._client.delete(
                collection_name=col,
                points_selector=Filter(
                    must=[FieldCondition(key="project_id", match=MatchValue(value=project_id))],
                    must_not=must_not,
                ),
            )
        except Exception as exc:
            # 404 = collection doesn't exist yet, nothing to delete
            if getattr(exc, "status_code", None) == 404:
                return
            logger.error("Qdrant delete failed: %s", repr(exc), exc_info=True)
            raise

    async def delete_all_project_vectors(
        self,
        project_id: str,
        keep_source_revision: str | None = None,
        keep_index_revision: str | None = None,
    ) -> None:
        """Delete all vectors across every collection for a project."""
        for col in COLLECTIONS:
            await self.delete_project_collection(
                project_id, col, keep_source_revision, keep_index_revision,
            )

    async def delete_project_revision(self, project_id: str, source_revision: str) -> None:
        """Remove one failed staged revision without touching complete revisions."""
        revision = str(source_revision or "").strip()
        if not revision:
            raise ValueError("source_revision is required for exact project cleanup")
        for col in COLLECTIONS:
            col_name = self._collection_name(project_id, col)
            try:
                await self._client.delete(
                    collection_name=col_name,
                    points_selector=Filter(must=[
                        FieldCondition(key="project_id", match=MatchValue(value=project_id)),
                        FieldCondition(key="source_revision", match=MatchValue(value=revision)),
                    ]),
                )
            except Exception as exc:
                if getattr(exc, "status_code", None) == 404:
                    continue
                logger.error(
                    "Qdrant project revision delete failed for %s: %s",
                    col_name, repr(exc), exc_info=True,
                )
                raise

    async def delete_project_index_revision(self, project_id: str, index_revision: str) -> None:
        """Remove one failed index snapshot without touching the active one."""
        revision = str(index_revision or "").strip()
        if not revision:
            raise ValueError("index_revision is required for exact project cleanup")
        for col in COLLECTIONS:
            col_name = self._collection_name(project_id, col)
            try:
                await self._client.delete(
                    collection_name=col_name,
                    points_selector=Filter(must=[
                        FieldCondition(key="project_id", match=MatchValue(value=project_id)),
                        FieldCondition(key="index_revision", match=MatchValue(value=revision)),
                    ]),
                )
            except Exception as exc:
                if getattr(exc, "status_code", None) == 404:
                    continue
                logger.error(
                    "Qdrant project index revision delete failed for %s: %s",
                    col_name, repr(exc), exc_info=True,
                )
                raise

    async def delete_by_source_id(self, project_id: str, source_id: str) -> None:
        """Delete all points with a specific source_id across all collections."""
        await self.delete_by_source_ids(project_id, [source_id])

    async def delete_by_source_ids(
        self, project_id: str, source_ids: list[str],
        keep_source_revisions: dict[str, str] | None = None,
        delete_source_revisions: dict[str, str] | None = None,
    ) -> None:
        """Delete stale points or exact source revisions in one filter per collection.

        Each source/version rule becomes a nested ``should`` branch, allowing
        Qdrant to evaluate all source pairs in one request rather than issuing a
        request per source or per revision. The five fixed collections are sent
        concurrently and remain a bounded constant independent of source count.
        """
        unique_ids = list(dict.fromkeys(source_id for source_id in source_ids if source_id))
        if not unique_ids:
            return
        keep_source_revisions = keep_source_revisions or {}
        delete_source_revisions = delete_source_revisions or {}
        unknown_revisions = (
            (set(keep_source_revisions) | set(delete_source_revisions)) - set(unique_ids)
        )
        if unknown_revisions:
            raise ValueError("source revision policy contains an unselected source")
        if set(keep_source_revisions) & set(delete_source_revisions):
            raise ValueError("a source cannot be both kept and deleted")

        source_rules = []
        for source_id in unique_ids:
            source_condition = FieldCondition(key="source_id", match=MatchValue(value=source_id))
            delete_revision = delete_source_revisions.get(source_id)
            if delete_revision:
                source_rules.append(Filter(must=[
                    source_condition,
                    FieldCondition(key="source_revision", match=MatchValue(value=delete_revision)),
                ]))
                continue
            keep_revision = keep_source_revisions.get(source_id)
            source_rules.append(Filter(
                must=[source_condition],
                must_not=(
                    [FieldCondition(key="source_revision", match=MatchValue(value=keep_revision))]
                    if keep_revision else None
                ),
            ))

        selector = Filter(must=[
            FieldCondition(key="project_id", match=MatchValue(value=project_id)),
            Filter(should=source_rules),
        ])

        async def delete_collection(collection: str) -> None:
            col_name = self._collection_name(project_id, collection)
            try:
                await self._client.delete(collection_name=col_name, points_selector=selector)
            except Exception as exc:
                if getattr(exc, "status_code", None) == 404:
                    return
                logger.error("Qdrant batch source delete failed for %s: %s", col_name, repr(exc), exc_info=True)
                raise

        await asyncio.gather(*(delete_collection(collection) for collection in COLLECTIONS))

    async def get_collection_stats(
        self, project_id: str, index_revision: str | None = None,
    ) -> list[dict]:
        """Return counts for one project, optionally restricted to one snapshot."""
        revision = str(index_revision or "").strip()

        async def _count_collection(col: str) -> dict:
            col_name = self._collection_name(project_id, col)
            try:
                if revision:
                    result = await self._client.count(
                        collection_name=col_name,
                        count_filter=Filter(must=[
                            FieldCondition(key="project_id", match=MatchValue(value=project_id)),
                            FieldCondition(key="index_revision", match=MatchValue(value=revision)),
                        ]),
                        exact=True,
                    )
                    count = result.count or 0
                else:
                    info = await self._client.get_collection(col_name)
                    count = info.points_count or 0
            except Exception as exc:
                if getattr(exc, "status_code", None) == 404:
                    count = 0
                else:
                    raise
            return {"collection": col, "count": int(count)}

        # The collection set is fixed and small. Running the independent counts
        # together reduces status latency without introducing a per-record query.
        return await asyncio.gather(*[_count_collection(col) for col in COLLECTIONS])
