"""Shared LangChain invocation metadata construction."""
from __future__ import annotations

from typing import Any


def build_invoke_config(
    cfg: dict | None = None,
    *,
    session_id: str | None = None,
    task_name: str | None = None,
    extra_metadata: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Build a consistent LangChain invoke config with task/session metadata."""
    cfg = cfg or {}
    resolved_session = str(session_id or cfg.get("session_id") or "").strip()

    metadata: dict[str, Any] = {}
    if extra_metadata:
        for key, value in extra_metadata.items():
            if value is not None and value != "":
                metadata[key] = value
    if resolved_session:
        metadata.setdefault("session_id", resolved_session)
    if task_name:
        metadata.setdefault("task_name", task_name)

    config: dict[str, Any] = {}
    tags: list[str] = []
    if task_name:
        config["run_name"] = task_name
        tags.append(task_name)
    if resolved_session:
        config["configurable"] = {"session_id": resolved_session}
        tags.append(f"session:{resolved_session[:24]}")
    if metadata:
        config["metadata"] = metadata
    if tags:
        config["tags"] = tags
    return config
