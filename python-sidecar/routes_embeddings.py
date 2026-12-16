from __future__ import annotations

import asyncio

import httpx
from fastapi import APIRouter, HTTPException

from api_models import EmbedRequest
from embedding_config import resolve_embedding_service_config
from llm_http_pool import acquire_async_client, close_owned_async_client
from llm_utils import raise_for_llm_provider_status
from runtime_capabilities import deployment_feature_enabled


router = APIRouter()


@router.post("/embed")
async def embed_text(req: EmbedRequest):
    """Generate an embedding locally, with a remote compatible API fallback."""
    if not deployment_feature_enabled("vector"):
        raise HTTPException(
            status_code=503,
            detail="Qdrant vector features are disabled for this deployment profile",
        )

    from vector_store.qdrant_store import embed as local_embed

    vec = await asyncio.get_event_loop().run_in_executor(None, local_embed, req.text[:8000])
    if vec:
        return {
            "embedding": vec,
            "model": "local-sentence-transformer",
            "dimensions": len(vec),
        }

    config = resolve_embedding_service_config()
    if config is None:
        raise HTTPException(status_code=503, detail="No embedding service configured")

    payload: dict = {"input": req.text[:8000], "model": config.model}
    if "text-embedding-3" in config.model:
        payload["dimensions"] = config.dimensions

    timeout = httpx.Timeout(30.0)
    client, owned_client = await acquire_async_client(httpx.AsyncClient, timeout)
    try:
        response = await client.post(
            f"{config.base_url}/embeddings",
            headers={"Authorization": f"Bearer {config.api_key}"},
            json=payload,
            timeout=timeout,
        )
        raise_for_llm_provider_status(response, {"api_key": config.api_key})
        data = response.json()
        embedding = data["data"][0]["embedding"]
    finally:
        if owned_client:
            await close_owned_async_client(client)
    return {"embedding": embedding, "model": config.model, "dimensions": len(embedding)}
