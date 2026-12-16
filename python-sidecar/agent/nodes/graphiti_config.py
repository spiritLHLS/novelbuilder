"""Credential-isolated Graphiti chat and embedding configuration."""
from __future__ import annotations

import os
from typing import Any

from embedding_config import EmbeddingServiceConfig, resolve_embedding_service_config


class GraphitiEmbeddingUnavailableError(RuntimeError):
    """An independent embedding failure that must not rotate chat providers."""


_GRAPHITI_EMBEDDING_CONFIG_KEYS = (
    "graphiti_embedding_api_key",
    "graphiti_embedding_base_url",
    "graphiti_embedding_model",
    "graphiti_embedding_dimensions",
)


def independent_graphiti_embedder(delegate: Any, base_type: type) -> Any:
    """Wrap an embedder while retaining Graphiti's runtime type contract."""

    class IndependentGraphitiEmbedder(base_type):
        def __init__(self):
            self._delegate = delegate
            self.config = getattr(delegate, "config", None)

        async def create(self, input_data: Any) -> list[float]:
            try:
                return await self._delegate.create(input_data)
            except Exception:
                raise GraphitiEmbeddingUnavailableError(
                    "graph embedding service unavailable"
                ) from None

        async def create_batch(self, input_data_list: list[str]) -> list[list[float]]:
            try:
                return await self._delegate.create_batch(input_data_list)
            except Exception:
                raise GraphitiEmbeddingUnavailableError(
                    "graph embedding service unavailable"
                ) from None

    return IndependentGraphitiEmbedder()


def graphiti_llm_settings(
    cfg: dict[str, Any] | None,
) -> tuple[str, str, str] | None:
    """Resolve one complete Graphiti LLM credential group without key mixing."""
    config = cfg or {}
    explicit_keys = ("graphiti_api_key", "graphiti_base_url", "graphiti_model")
    if any(str(config.get(key) or "").strip() for key in explicit_keys):
        api_key = str(config.get("graphiti_api_key") or "").strip()
        base_url = str(config.get("graphiti_base_url") or "").strip().rstrip("/")
        model = str(config.get("graphiti_model") or "").strip()
        if not api_key:
            return None
        return api_key, base_url or "https://api.openai.com/v1", model or "gpt-4o-mini"

    env_values = (
        str(os.getenv("GRAPHITI_LLM_API_KEY") or "").strip(),
        str(os.getenv("GRAPHITI_LLM_BASE_URL") or "").strip().rstrip("/"),
        str(os.getenv("GRAPHITI_LLM_MODEL") or "").strip(),
    )
    if any(env_values):
        if not env_values[0]:
            return None
        return (
            env_values[0],
            env_values[1] or "https://api.openai.com/v1",
            env_values[2] or "gpt-4o-mini",
        )

    provider = str(config.get("provider") or "").strip().lower()
    api_style = str(config.get("api_style") or "").strip().lower()
    if (
        provider not in {"openai", "openai_compatible", ""}
        or api_style.endswith("/messages")
        or api_style == "gemini"
    ):
        return None
    api_key = str(config.get("api_key") or "").strip()
    base_url = str(config.get("base_url") or "").strip().rstrip("/")
    model = str(config.get("model") or "").strip()
    if not api_key or not base_url or not model:
        return None
    return api_key, base_url, model


def graphiti_embedding_settings(
    cfg: dict[str, Any] | None,
) -> EmbeddingServiceConfig | None:
    return resolve_embedding_service_config(cfg, graphiti=True)


def with_shared_graphiti_embedding(
    candidate: dict[str, Any], root: dict[str, Any],
) -> dict[str, Any]:
    """Carry one independent embedding service across chat-model candidates."""
    if any(key in candidate for key in _GRAPHITI_EMBEDDING_CONFIG_KEYS):
        return candidate
    inherited = {
        key: root[key]
        for key in _GRAPHITI_EMBEDDING_CONFIG_KEYS
        if key in root
    }
    if not inherited:
        return candidate
    return {**candidate, **inherited}
