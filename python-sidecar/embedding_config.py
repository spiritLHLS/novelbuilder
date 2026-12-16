"""Independent remote embedding configuration.

Chat-provider credentials are intentionally never consulted here. Relays that
implement ``/chat/completions`` frequently do not implement ``/embeddings``;
reusing their credentials can both break optional memory and disclose a key to
an unrelated endpoint.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import os
from typing import Any, Mapping


_DEFAULT_BASE_URL = "https://api.openai.com/v1"
_DEFAULT_MODEL = "text-embedding-3-small"
_DEFAULT_DIMENSIONS = 1024
_MAX_DIMENSIONS = 8192


@dataclass(frozen=True)
class EmbeddingServiceConfig:
    api_key: str = field(repr=False)
    base_url: str
    model: str
    dimensions: int


def _text(value: Any) -> str:
    return str(value or "").strip()


def _dimensions(value: Any) -> int:
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return _DEFAULT_DIMENSIONS
    return max(1, min(parsed, _MAX_DIMENSIONS))


def _from_values(
    api_key: Any,
    base_url: Any,
    model: Any,
    dimensions: Any,
) -> EmbeddingServiceConfig | None:
    key = _text(api_key)
    if not key:
        return None
    return EmbeddingServiceConfig(
        api_key=key,
        base_url=_text(base_url).rstrip("/") or _DEFAULT_BASE_URL,
        model=_text(model) or _DEFAULT_MODEL,
        dimensions=_dimensions(dimensions),
    )


def resolve_embedding_service_config(
    overrides: Mapping[str, Any] | None = None,
    *,
    graphiti: bool = False,
) -> EmbeddingServiceConfig | None:
    """Resolve one credential group without mixing keys across endpoints.

    Graphiti accepts a request-local ``graphiti_embedding_*`` group first,
    then a dedicated ``GRAPHITI_EMBEDDING_*`` environment group, and finally
    the shared independent ``EMBEDDING_*`` group. If a higher-priority group is
    partially present, it fails closed instead of borrowing a key from a lower
    priority group.
    """
    values = overrides or {}
    if graphiti:
        override_keys = (
            "graphiti_embedding_api_key",
            "graphiti_embedding_base_url",
            "graphiti_embedding_model",
            "graphiti_embedding_dimensions",
        )
        if any(_text(values.get(key)) for key in override_keys):
            return _from_values(
                values.get("graphiti_embedding_api_key"),
                values.get("graphiti_embedding_base_url"),
                values.get("graphiti_embedding_model"),
                values.get("graphiti_embedding_dimensions"),
            )

        graphiti_env = (
            os.getenv("GRAPHITI_EMBEDDING_API_KEY"),
            os.getenv("GRAPHITI_EMBEDDING_BASE_URL"),
            os.getenv("GRAPHITI_EMBEDDING_MODEL"),
            os.getenv("GRAPHITI_EMBEDDING_DIMENSIONS"),
        )
        if any(_text(value) for value in graphiti_env):
            return _from_values(*graphiti_env)

    return _from_values(
        os.getenv("EMBEDDING_API_KEY"),
        os.getenv("EMBEDDING_BASE_URL"),
        os.getenv("EMBEDDING_MODEL"),
        os.getenv("EMBEDDING_DIMENSIONS"),
    )
