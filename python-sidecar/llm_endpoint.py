"""Canonical OpenAI-compatible base URL and endpoint-path handling."""
from __future__ import annotations

import os
from typing import Any, Mapping
from urllib.parse import urlsplit, urlunsplit


_OPENAI_V1_HOSTS = {
    "api.openai.com",
    "api.deepseek.com",
}
_STYLE_ALIASES = {
    "chat_completions": "/chat/completions",
    "claude": "/messages",
    "responses": "/responses",
}
_KNOWN_ENDPOINTS = ("/chat/completions", "/responses", "/messages")


def resolve_llm_api_key(
    cfg: Mapping[str, Any],
    *,
    env_name: str = "OPENAI_API_KEY",
) -> str:
    """Resolve credentials without leaking a global key into a saved profile.

    Persisted profiles always carry an ``api_key`` field, including when the
    user intentionally leaves it empty. Environment fallback is reserved for
    legacy in-process callers that omit the field entirely.
    """
    if "api_key" in cfg:
        return str(cfg.get("api_key") or "")
    return os.getenv(env_name, "")


def normalize_llm_api_style(value: object) -> str:
    style = str(value or "").strip()
    return _STYLE_ALIASES.get(style, style)


def normalize_llm_endpoint(provider: object, base_url: object, api_style: object) -> tuple[str, str]:
    """Return a canonical ``(base_url, api_style)`` pair without network I/O.

    The normalizer is deliberately conservative for unknown relays: only the
    configured provider roots that are known to require ``/v1`` receive it.
    """
    base = str(base_url or "").strip()
    style = normalize_llm_api_style(api_style)
    if not base:
        return "", style

    try:
        parsed = urlsplit(base)
    except ValueError:
        return base.rstrip("/"), style
    if parsed.scheme not in {"http", "https"} or not parsed.netloc:
        return base.rstrip("/"), style

    path = parsed.path.rstrip("/")
    style_endpoint = _style_endpoint(style)
    if style_endpoint and path.lower().endswith(style_endpoint):
        path = path[:-len(style_endpoint)].rstrip("/")

    provider_name = str(provider or "").strip().lower()
    host = (parsed.hostname or "").lower()
    if _uses_openai_v1_base(provider_name, style, host):
        if not path and not style.lower().startswith("/v1/"):
            path = "/v1"
        if path.lower() == "/v1" and style.lower().startswith("/v1/"):
            style = style[3:]

    return urlunsplit((parsed.scheme, parsed.netloc, path, "", "")).rstrip("/"), style


def resolve_llm_endpoint_config(
    cfg: Mapping[str, Any],
    *,
    default_base_url: str = "",
) -> tuple[str, str]:
    """Resolve a config map through the canonical URL/style normalizer."""
    return normalize_llm_endpoint(
        cfg.get("provider"),
        cfg.get("base_url") or default_base_url,
        cfg.get("api_style", ""),
    )


def resolve_llm_model_list_endpoint(cfg: Mapping[str, Any]) -> tuple[str, str]:
    """Resolve the model-list endpoint from the generation endpoint contract."""
    provider = str(cfg.get("provider") or "").strip().lower()
    configured_style = cfg.get("api_style")
    if not str(configured_style or "").strip():
        if provider == "anthropic":
            configured_style = "/messages"
        elif provider == "gemini":
            configured_style = "gemini"
        else:
            configured_style = "/chat/completions"
    normalized_cfg = dict(cfg)
    normalized_cfg["api_style"] = configured_style
    base_url, api_style = resolve_llm_endpoint_config(normalized_cfg)
    if not base_url:
        raise ValueError("base_url is required")
    style = str(api_style or "").strip().rstrip("/")
    if style == "gemini":
        return f"{base_url.rstrip('/')}/models", style
    prefix: str | None = None
    lowered = style.lower()
    for suffix in _KNOWN_ENDPOINTS:
        if lowered.endswith(suffix):
            prefix = style[: -len(suffix)]
            break
    if prefix is None:
        raise ValueError(f"model discovery is unsupported for api_style {api_style!r}")
    return f"{base_url.rstrip('/')}{prefix.rstrip('/')}/models", style


def _style_endpoint(style: str) -> str:
    normalized = style.lower().rstrip("/")
    for endpoint in _KNOWN_ENDPOINTS:
        if normalized.endswith(endpoint):
            return endpoint
    return ""


def _uses_openai_v1_base(provider: str, style: str, hostname: str) -> bool:
    return (
        provider in {"openai", "openai_compatible"}
        and style.lower() != "gemini"
        and not style.lower().endswith("/messages")
        and hostname in _OPENAI_V1_HOSTS
    )
