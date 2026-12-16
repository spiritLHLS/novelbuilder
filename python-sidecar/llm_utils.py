"""Shared LLM builder: dispatches to the correct LangChain model class based on api_style."""
from __future__ import annotations

import hashlib
import json
import logging
import os
import threading
import time
from typing import Any, Callable

import httpx
from llm_builder import build_llm
from llm_provider_error import (
    LLMProviderError,
    llm_provider_error_from_exception,
    llm_provider_error_payload,
    raise_for_llm_provider_status,
    sanitize_llm_provider_error_text,
)
from llm_invocation_config import build_invoke_config
from llm_failover import invoke_with_failover_async, invoke_with_failover_sync
from llm_token_budget import (
    RUNTIME_TOKEN_BUDGET_MARKER,
    runtime_token_budget_contract,
    should_add_runtime_token_budget,
    with_effective_task_token_limit,
)
from llm_rate_limit import (
    estimate_tokens,
    is_max_tokens_unsupported,
    rate_limit_combined_async,
    rate_limit_combined_sync,
)
from llm_model_identity import (
    model_identity_metadata,
    validate_langchain_response_model,
    validate_response_model,
)
from llm_model_policy import (
    _is_long_reasoning_model,
    _reasoning_attempts,
    remember_completion_tokens_capability,
    remember_unsupported_model_parameter,
)
from llm_endpoint import resolve_llm_api_key, resolve_llm_endpoint_config
from llm_http_pool import (
    acquire_async_client,
    acquire_sync_client,
    close_owned_async_client,
    close_owned_sync_client,
)
from redis_pool import get_redis_client

try:
    import redis
except Exception:  # pragma: no cover - optional dependency during local analysis
    redis = None

logger = logging.getLogger("python-agent")

# Map legacy api_style strings to the canonical path-based values.
_LEGACY: dict[str, str] = {
    "chat_completions": "/chat/completions",
    "claude":           "/messages",
    "responses":        "/responses",
}

_CHAT_SESSION_TTL_SECONDS = 24 * 60 * 60
_CHAT_SESSION_MAX_MESSAGES = 8
_CHAT_SESSION_KEEP_RECENT = 4
_CHAT_SESSION_MAX_RUNES = 12000
_CHAT_SESSION_SUMMARY_RUNES = 4000
_CHAT_SESSION_EXCERPT_RUNES = 240
_CHAT_SESSION_KEY_PREFIX = "novelbuilder:python_llm_session:"

try:
    _MAX_IN_MEMORY_CHAT_SESSIONS = max(
        64, min(int(os.getenv("LLM_MAX_STORED_SESSIONS", "1024")), 10_000)
    )
except (TypeError, ValueError):
    _MAX_IN_MEMORY_CHAT_SESSIONS = 1024

_session_store_lock = threading.RLock()
_session_memory: dict[str, dict[str, Any]] = {}


def _with_runtime_token_budget(
    messages: list[Any],
    cfg: dict[str, Any],
    task_name: str | None,
    system_prompt: str,
) -> list[Any]:
    if not should_add_runtime_token_budget(cfg, task_name):
        return messages
    max_tokens = int(cfg.get("max_tokens", 4096) or 4096)
    if max_tokens < 256 or not str(task_name or "").strip():
        return messages
    if any(RUNTIME_TOKEN_BUDGET_MARKER in _message_role_and_text(message)[1] for message in messages):
        return messages

    prepared = list(messages)
    style = _message_style(prepared)
    contract = runtime_token_budget_contract(cfg, task_name, system_prompt)
    for index, message in enumerate(prepared):
        role, content = _message_role_and_text(message)
        if role == "system":
            prepared[index] = _make_message("system", content.strip() + "\n\n" + contract, style)
            return prepared
    return [_make_message("system", contract, style), *prepared]


def _extract_text_content(content: Any) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts: list[str] = []
        for item in content:
            text = _extract_text_content(item)
            if text:
                parts.append(text)
        return "\n".join(parts).strip()
    if isinstance(content, dict):
        if content.get("type") in {"thinking", "redacted_thinking"}:
            return ""
        for key in ("text", "content", "value", "output_text"):
            if key in content:
                return _extract_text_content(content[key])
        return ""
    return str(content or "").strip()


def _normalize_session_id(value: Any) -> str:
    resolved = str(value or "").strip()
    if not resolved or resolved == "<nil>":
        return ""
    if len(resolved) > 256 or any(ord(char) < 32 or ord(char) == 127 for char in resolved):
        digest = hashlib.sha256(resolved.encode("utf-8")).hexdigest()[:32]
        return f"hashed:{digest}"
    return resolved


def _session_key(session_id: str) -> str:
    return f"{_CHAT_SESSION_KEY_PREFIX}{session_id}"


def _scope_session_id(session_id: str, config: dict | None) -> str:
    if not session_id or not isinstance(config, dict):
        return session_id
    metadata = config.get("metadata") or {}
    if not isinstance(metadata, dict):
        return session_id
    project_id = str(metadata.get("project_id") or "").strip()
    if not project_id:
        return session_id
    digest = hashlib.sha256(f"{project_id}\0{session_id}".encode("utf-8")).hexdigest()[:32]
    return f"scoped:{digest}"


def _default_session_state() -> dict[str, Any]:
    return {"summary": "", "messages": []}


def _get_session_redis_client():
    try:
        # Session history shares the sidecar-wide pool with rate limiting and
        # agent memory. The pool owns URL replacement and shutdown lifecycle.
        return get_redis_client(required=False)
    except Exception as exc:
        logger.warning("LLM session redis init failed: %s", repr(exc), exc_info=True)
        return None


def _clone_session_state(state: dict[str, Any]) -> dict[str, Any]:
    return {
        "summary": str(state.get("summary") or ""),
        "messages": [
            {
                "role": str(msg.get("role") or "").strip(),
                "content": str(msg.get("content") or ""),
            }
            for msg in (state.get("messages") or [])
            if isinstance(msg, dict)
        ],
    }


def _prune_memory_sessions(now: float | None = None, reserve: int = 0) -> None:
    cutoff = now or time.time()
    expired = [sid for sid, item in _session_memory.items() if float(item.get("expires_at", 0)) <= cutoff]
    for sid in expired:
        _session_memory.pop(sid, None)
    overflow = len(_session_memory) + max(0, reserve) - _MAX_IN_MEMORY_CHAT_SESSIONS
    if overflow <= 0:
        return
    oldest = sorted(
        _session_memory,
        key=lambda sid: float(_session_memory[sid].get("expires_at", 0)),
    )[:overflow]
    for sid in oldest:
        _session_memory.pop(sid, None)


def _load_session_state(session_id: str) -> dict[str, Any] | None:
    if not session_id:
        return None

    client = _get_session_redis_client()
    if client is not None:
        try:
            raw = client.get(_session_key(session_id))
            if raw:
                state = json.loads(raw)
                if isinstance(state, dict):
                    return _clone_session_state(state)
            return None
        except Exception as exc:
            logger.warning("LLM session read failed: %s", repr(exc), exc_info=True)
            return None

    with _session_store_lock:
        _prune_memory_sessions()
        item = _session_memory.get(session_id)
        if not item:
            return None
        return _clone_session_state(item.get("state") or _default_session_state())


def _update_session_state(
    session_id: str,
    update_fn: Callable[[dict[str, Any]], dict[str, Any] | None],
) -> None:
    if not session_id:
        return

    client = _get_session_redis_client()
    watch_error = getattr(redis, "WatchError", None) if redis is not None else None
    if client is not None:
        for _ in range(12):
            try:
                with client.pipeline() as pipe:
                    pipe.watch(_session_key(session_id))
                    raw = pipe.get(_session_key(session_id))
                    current = _default_session_state()
                    if raw:
                        decoded = json.loads(raw)
                        if isinstance(decoded, dict):
                            current = _clone_session_state(decoded)
                    updated = update_fn(_clone_session_state(current)) or current
                    payload = _clone_session_state(updated)
                    pipe.multi()
                    pipe.set(_session_key(session_id), json.dumps(payload, ensure_ascii=False), ex=_CHAT_SESSION_TTL_SECONDS)
                    pipe.execute()
                    return
            except Exception as exc:
                if watch_error is not None and isinstance(exc, watch_error):
                    continue
                logger.warning("LLM session atomic update failed: %s", repr(exc), exc_info=True)
                return

        logger.warning("LLM session atomic update exhausted Redis conflict retries for session %s", session_id)
        return

    with _session_store_lock:
        _prune_memory_sessions(reserve=1)
        item = _session_memory.get(session_id)
        current = _clone_session_state((item or {}).get("state") or _default_session_state())
        updated = update_fn(_clone_session_state(current)) or current
        _session_memory[session_id] = {
            "expires_at": time.time() + _CHAT_SESSION_TTL_SECONDS,
            "state": _clone_session_state(updated),
        }


def _save_session_state(session_id: str, state: dict[str, Any]) -> None:
    if not session_id:
        return

    payload = _clone_session_state(state)
    client = _get_session_redis_client()
    if client is not None:
        try:
            client.set(_session_key(session_id), json.dumps(payload, ensure_ascii=False), ex=_CHAT_SESSION_TTL_SECONDS)
            return
        except Exception as exc:
            logger.warning("LLM session write failed: %s", repr(exc), exc_info=True)
            return

    with _session_store_lock:
        _prune_memory_sessions(reserve=1)
        _session_memory[session_id] = {
            "expires_at": time.time() + _CHAT_SESSION_TTL_SECONDS,
            "state": payload,
        }


def _compact_message_content(content: str) -> str:
    compact = " ".join(str(content or "").split())
    if len(compact) > _CHAT_SESSION_EXCERPT_RUNES:
        return compact[:_CHAT_SESSION_EXCERPT_RUNES] + "..."
    return compact


def _total_message_runes(messages: list[dict[str, str]]) -> int:
    return sum(len(msg.get("content", "")) for msg in messages)


def _extend_session_summary(existing: str, archived: list[dict[str, str]]) -> str:
    lines: list[str] = []
    if existing.strip():
        lines.append(existing.strip())
    for msg in archived:
        role = str(msg.get("role") or "user").strip() or "user"
        lines.append(f"{role}: {_compact_message_content(msg.get('content', ''))}")
    return "\n".join(lines).strip()


def _truncate_session_text(value: str, limit: int, *, keep_tail: bool) -> str:
    value = str(value or "").strip()
    if limit <= 0 or not value:
        return ""
    if len(value) <= limit:
        return value
    return value[-limit:].strip() if keep_tail else value[:limit].strip()


def _compact_structured_session_summary(summary: str, limit: int) -> str:
    summary = str(summary or "").strip()
    if limit <= 0 or not summary:
        return ""
    if len(summary) <= limit:
        return summary

    durable_keywords = (
        "必须", "禁止", "不可", "不得", "约束", "规则", "设定", "事实",
        "决定", "确定", "目标", "角色", "世界", "伏笔", "线索", "未决",
        "承诺", "冲突", "状态", "时间线", "资源", "身份", "关系",
    )
    durable_lines: list[str] = []
    seen: set[str] = set()
    for raw_line in summary.splitlines():
        line = raw_line.strip()
        if not line or line in seen or not any(keyword in line for keyword in durable_keywords):
            continue
        seen.add(line)
        durable_lines.append(line)

    durable_header = "【长期约束与未决事项】\n"
    recent_header = "\n【近期执行上下文】\n"
    content_limit = limit - len(durable_header) - len(recent_header)
    if content_limit <= 0:
        return _truncate_session_text(summary, limit, keep_tail=True)
    durable_limit = content_limit * 45 // 100
    durable_text = _truncate_session_text("\n".join(durable_lines), durable_limit, keep_tail=False)
    recent_limit = content_limit - len(durable_text)
    recent_text = _truncate_session_text(summary, recent_limit, keep_tail=True)
    if not durable_text:
        return recent_text
    if not recent_text:
        return durable_text
    return (durable_header + durable_text + recent_header + recent_text).strip()


def _compact_session_state(state: dict[str, Any]) -> dict[str, Any]:
    summary = str(state.get("summary") or "")
    messages = [
        {
            "role": str(msg.get("role") or "").strip(),
            "content": str(msg.get("content") or ""),
        }
        for msg in (state.get("messages") or [])
        if isinstance(msg, dict)
    ]

    while len(messages) > _CHAT_SESSION_MAX_MESSAGES or _total_message_runes(messages) + len(summary) > _CHAT_SESSION_MAX_RUNES:
        if len(messages) <= _CHAT_SESSION_KEEP_RECENT:
            break
        archive_count = len(messages) - _CHAT_SESSION_KEEP_RECENT
        archived = messages[:archive_count]
        messages = messages[archive_count:]
        summary = _extend_session_summary(summary, archived)

    if len(summary) > _CHAT_SESSION_SUMMARY_RUNES:
        summary = _compact_structured_session_summary(summary, _CHAT_SESSION_SUMMARY_RUNES)

    state["summary"] = summary
    state["messages"] = messages
    return state


def _message_role_and_text(message: Any) -> tuple[str, str]:
    if isinstance(message, dict):
        role = str(message.get("role") or "").strip()
        content = _extract_text_content(message.get("content"))
    else:
        role = str(getattr(message, "type", "") or getattr(message, "role", "")).strip()
        content = _extract_text_content(getattr(message, "content", ""))

    role = {
        "human": "user",
        "ai": "assistant",
        "system": "system",
    }.get(role, role or "user")
    return role, content


def _message_style(messages: list[Any]) -> str:
    if not messages:
        return "dict"
    first = messages[0]
    if isinstance(first, dict):
        return "dict"
    return "langchain"


def _make_message(role: str, content: str, style: str) -> Any:
    if style == "dict":
        return {"role": role, "content": content}

    try:
        from langchain_core.messages import AIMessage, HumanMessage, SystemMessage

        if role == "system":
            return SystemMessage(content=content)
        if role == "assistant":
            return AIMessage(content=content)
        return HumanMessage(content=content)
    except Exception:
        return {"role": role, "content": content}


def _session_context_text(state: dict[str, Any]) -> str:
    parts: list[str] = []
    summary = str(state.get("summary") or "").strip()
    if summary:
        parts.append("以下是当前同一任务 session 的压缩历史摘要，请保持连续性并避免重复展开已完成内容：\n" + summary)

    recent = []
    for msg in (state.get("messages") or []):
        if not isinstance(msg, dict):
            continue
        role = str(msg.get("role") or "user").strip() or "user"
        content = str(msg.get("content") or "").strip()
        if content:
            recent.append(f"{role}: {content}")
    if recent:
        parts.append("以下是当前同一任务 session 最近保留的对话，请在此基础上继续：\n" + "\n".join(recent))

    return "\n\n".join(parts).strip()


def _prepare_session_messages(messages: list[Any], session_id: str, *, use_session_history: bool) -> list[Any]:
    if not use_session_history or not session_id or not isinstance(messages, list):
        return messages

    state = _load_session_state(session_id)
    if not state:
        return messages

    context_text = _session_context_text(_compact_session_state(state))
    if not context_text:
        return messages

    style = _message_style(messages)
    system_messages: list[Any] = []
    other_messages: list[Any] = []
    for msg in messages:
        role, _ = _message_role_and_text(msg)
        if role == "system":
            system_messages.append(msg)
        else:
            other_messages.append(msg)

    prepared = list(system_messages)
    prepared.append(_make_message("system", context_text, style))
    prepared.extend(other_messages)
    return prepared


def _persist_session_messages(session_id: str, messages: list[Any], assistant_reply: str, *, use_session_history: bool) -> None:
    if not use_session_history or not session_id or not isinstance(messages, list):
        return

    def _append_messages(current: dict[str, Any]) -> dict[str, Any]:
        state = _clone_session_state(current or _default_session_state())
        for msg in messages:
            role, content = _message_role_and_text(msg)
            if role == "system" or not content:
                continue
            state.setdefault("messages", []).append({"role": role, "content": content})
        reply = str(assistant_reply or "").strip()
        if reply:
            state.setdefault("messages", []).append({"role": "assistant", "content": reply})
        return _compact_session_state(state)

    _update_session_state(session_id, _append_messages)


def _resolve_session_id(cfg: dict | None, config: dict | None = None) -> str:
    if isinstance(config, dict):
        configurable = config.get("configurable") or {}
        if isinstance(configurable, dict):
            resolved = _normalize_session_id(configurable.get("session_id"))
            if resolved:
                return _scope_session_id(resolved, config)
        metadata = config.get("metadata") or {}
        if isinstance(metadata, dict):
            resolved = _normalize_session_id(metadata.get("session_id"))
            if resolved:
                return _scope_session_id(resolved, config)
    resolved = _normalize_session_id((cfg or {}).get("session_id"))
    return _scope_session_id(resolved, config)


def _response_messages_payload(messages: list[Any]) -> list[dict[str, Any]]:
    payload: list[dict[str, Any]] = []
    for msg in messages:
        role, content = _message_role_and_text(msg)
        if not content:
            continue
        item_type = "input_text"
        if role == "assistant":
            item_type = "output_text"
        payload.append(
            {
                "role": role if role in {"system", "user", "assistant"} else "user",
                "content": [{"type": item_type, "text": content}],
            }
        )
    return payload


def _invoke_text_sync_single(
    prompt: str,
    cfg: dict,
    *,
    system_prompt: str,
    session_id: str | None = None,
    task_name: str | None = None,
    extra_metadata: dict[str, Any] | None = None,
    use_session_history: bool = True,
) -> tuple[str, dict[str, Any]]:
    """Synchronous counterpart to ainvoke_text for planner-style call sites."""
    invoke_cfg = with_effective_task_token_limit(dict(cfg or {}), task_name)
    if session_id and not invoke_cfg.get("session_id"):
        invoke_cfg["session_id"] = session_id

    config = build_invoke_config(
        invoke_cfg,
        session_id=session_id,
        task_name=task_name,
        extra_metadata=extra_metadata,
    ) or None
    resolved_session = _resolve_session_id(invoke_cfg, config)
    current_messages = [
        {"role": "system", "content": system_prompt},
        {"role": "user", "content": prompt},
    ]

    base_url, api_style = resolve_llm_endpoint_config(
        invoke_cfg,
        default_base_url="https://api.openai.com/v1",
    )
    if api_style.endswith("/responses"):
        api_key = resolve_llm_api_key(invoke_cfg)
        if not api_key and "api.openai.com" in base_url.lower():
            raise LLMProviderError(401, "no API key configured")
        endpoint = f"{base_url.rstrip('/')}{api_style}"
        model = invoke_cfg.get("model", "gpt-4o")
        rpm_limit = int(invoke_cfg.get("rpm_limit", 0) or 0)
        tpm_limit = int(invoke_cfg.get("tpm_limit", 0) or 0)
        max_output_tokens = int(invoke_cfg.get("max_tokens", 4096) or 4096)

        prepared_messages = _with_runtime_token_budget(
            _prepare_session_messages(
                current_messages, resolved_session,
                use_session_history=use_session_history,
            ),
            invoke_cfg, task_name, system_prompt,
        )
        limit_key = str(invoke_cfg.get("rate_limit_key") or "").strip() or f"{base_url}|{model}"
        output_budget = 0 if invoke_cfg.get("omit_max_tokens", False) else max_output_tokens
        rate_limit_combined_sync(
            limit_key,
            rpm_limit,
            tpm_limit,
            estimate_tokens(prepared_messages, output_budget),
        )

        headers = {"Content-Type": "application/json"}
        if api_key:
            headers["Authorization"] = f"Bearer {api_key}"
        if resolved_session:
            headers["X-NovelBuilder-Session"] = resolved_session[:128]

        payload: dict[str, Any] = {
            "model": model,
            "input": _response_messages_payload(prepared_messages),
            "store": False,
        }
        if not invoke_cfg.get("omit_max_tokens", False):
            payload["max_output_tokens"] = max_output_tokens

        timeout_seconds = float(invoke_cfg.get("timeout", 600) or 600)
        http_timeout = httpx.Timeout(connect=30.0, read=timeout_seconds, write=30.0, pool=30.0)
        client, owned_client = acquire_sync_client(httpx.Client, http_timeout)
        try:
            resp = client.post(endpoint, headers=headers, json=payload, timeout=http_timeout)
            raise_for_llm_provider_status(resp, invoke_cfg)
            try:
                data = json.loads(resp.text)
            except json.JSONDecodeError as exc:
                raise LLMProviderError(502, "provider returned malformed JSON") from exc
        finally:
            if owned_client:
                close_owned_sync_client(client)

        output = data.get("output") or []
        content = output[0].get("content") if output and isinstance(output[0], dict) else []
        text = _extract_text_content(content)
        if not text.strip():
            raise LLMProviderError(502, "provider returned no text content")
        returned_model = data.get("model")
        validate_response_model(model, returned_model)
        identity = model_identity_metadata(model, [returned_model])
        _persist_session_messages(resolved_session, current_messages, text, use_session_history=use_session_history)
        return text, {
            "status": data.get("status", "unknown"),
            "model": identity["actual_model"],
            "session_id": resolved_session,
            **identity,
        }

    base_messages = _prepare_session_messages(
        current_messages, resolved_session,
        use_session_history=use_session_history,
    )
    response_meta: dict[str, Any] = {}
    text = ""
    attempts = _reasoning_attempts(invoke_cfg)
    for index, effort in enumerate(attempts):
        attempt_cfg = dict(invoke_cfg)
        if effort:
            attempt_cfg["reasoning_effort"] = effort
        prepared_messages = _with_runtime_token_budget(
            base_messages, attempt_cfg, task_name, system_prompt,
        )
        llm = build_llm(
            attempt_cfg,
            default_temperature=float(attempt_cfg.get("temperature", 0.7) or 0.7),
            default_max_tokens=int(attempt_cfg.get("max_tokens", 4096) or 4096),
            streaming=_is_long_reasoning_model(str(attempt_cfg.get("model") or "")),
        )
        try:
            response = llm.invoke(prepared_messages, config=config)
        except Exception as exc:
            if attempt_cfg.get("failover_managed") and is_max_tokens_unsupported(exc):
                remember_completion_tokens_capability(attempt_cfg)
            if attempt_cfg.get("failover_managed"):
                remember_unsupported_model_parameter(attempt_cfg, exc)
            provider_error = llm_provider_error_from_exception(exc, attempt_cfg)
            if provider_error is not None:
                raise provider_error from None
            raise
        response_meta = dict(getattr(response, "response_metadata", {}) or {})
        additional = dict(getattr(response, "additional_kwargs", {}) or {})
        reported_models = validate_langchain_response_model(
            attempt_cfg.get("model"), response, response_meta, additional,
        )
        response_meta.update(model_identity_metadata(attempt_cfg.get("model"), reported_models))
        reasoning = additional.get("reasoning_content") or additional.get("thinking")
        if reasoning:
            response_meta["reasoning_content"] = reasoning
        text = _extract_text_content(getattr(response, "content", ""))
        response_meta["reasoning_effort"] = effort
        if text.strip() or index == len(attempts) - 1:
            break
        logger.warning("Long-reasoning model returned reasoning without content; retrying with lower effort")
    if not text.strip():
        raise LLMProviderError(502, "provider returned no text content")
    _persist_session_messages(resolved_session, current_messages, text, use_session_history=use_session_history)
    response_meta.setdefault("session_id", resolved_session)
    return text, response_meta


def invoke_text_sync(
    prompt: str,
    cfg: dict,
    *,
    system_prompt: str,
    session_id: str | None = None,
    task_name: str | None = None,
    extra_metadata: dict[str, Any] | None = None,
    use_session_history: bool = True,
) -> tuple[str, dict[str, Any]]:
    """Invoke with a shared bounded provider/model failover budget."""
    return invoke_with_failover_sync(
        dict(cfg or {}),
        lambda candidate: _invoke_text_sync_single(
            prompt,
            candidate,
            system_prompt=system_prompt,
            session_id=session_id,
            task_name=task_name,
            extra_metadata=extra_metadata,
            use_session_history=use_session_history,
        ),
    )


async def _ainvoke_text_single(
    prompt: str,
    cfg: dict,
    *,
    system_prompt: str,
    session_id: str | None = None,
    task_name: str | None = None,
    extra_metadata: dict[str, Any] | None = None,
    use_session_history: bool = True,
) -> tuple[str, dict[str, Any]]:
    """Invoke the configured model through the shared routing layer and return raw text plus metadata."""
    invoke_cfg = with_effective_task_token_limit(dict(cfg or {}), task_name)
    if session_id and not invoke_cfg.get("session_id"):
        invoke_cfg["session_id"] = session_id

    config = build_invoke_config(
        invoke_cfg,
        session_id=session_id,
        task_name=task_name,
        extra_metadata=extra_metadata,
    ) or None
    resolved_session = _resolve_session_id(invoke_cfg, config)
    current_messages = [
        {"role": "system", "content": system_prompt},
        {"role": "user", "content": prompt},
    ]

    base_url, api_style = resolve_llm_endpoint_config(
        invoke_cfg,
        default_base_url="https://api.openai.com/v1",
    )

    if api_style.endswith("/responses"):
        api_key = resolve_llm_api_key(invoke_cfg)
        if not api_key and "api.openai.com" in base_url.lower():
            raise LLMProviderError(401, "no API key configured")
        endpoint = f"{base_url.rstrip('/')}{api_style}"
        model = invoke_cfg.get("model", "gpt-4o")
        rpm_limit = int(invoke_cfg.get("rpm_limit", 0) or 0)
        tpm_limit = int(invoke_cfg.get("tpm_limit", 0) or 0)
        max_output_tokens = int(invoke_cfg.get("max_tokens", 4096) or 4096)

        prepared_messages = _with_runtime_token_budget(
            _prepare_session_messages(
                current_messages, resolved_session,
                use_session_history=use_session_history,
            ),
            invoke_cfg, task_name, system_prompt,
        )
        limit_key = str(invoke_cfg.get("rate_limit_key") or "").strip() or f"{base_url}|{model}"
        output_budget = 0 if invoke_cfg.get("omit_max_tokens", False) else max_output_tokens
        await rate_limit_combined_async(
            limit_key,
            rpm_limit,
            tpm_limit,
            estimate_tokens(prepared_messages, output_budget),
        )

        headers = {"Content-Type": "application/json"}
        if api_key:
            headers["Authorization"] = f"Bearer {api_key}"
        if resolved_session:
            headers["X-NovelBuilder-Session"] = resolved_session[:128]

        payload: dict[str, Any] = {
            "model": model,
            "input": _response_messages_payload(prepared_messages),
            "store": False,
        }
        if not invoke_cfg.get("omit_max_tokens", False):
            payload["max_output_tokens"] = max_output_tokens

        timeout_seconds = float(invoke_cfg.get("timeout", 600) or 600)
        http_timeout = httpx.Timeout(connect=30.0, read=timeout_seconds, write=30.0, pool=30.0)

        client, owned_client = await acquire_async_client(httpx.AsyncClient, http_timeout)
        try:
            resp = await client.post(endpoint, headers=headers, json=payload, timeout=http_timeout)
            raise_for_llm_provider_status(resp, invoke_cfg)
            try:
                data = json.loads(resp.text)
            except json.JSONDecodeError as exc:
                raise LLMProviderError(502, "provider returned malformed JSON") from exc
        finally:
            if owned_client:
                await close_owned_async_client(client)

        output = data.get("output") or []
        content = output[0].get("content") if output and isinstance(output[0], dict) else []
        text = _extract_text_content(content)
        if not text.strip():
            raise LLMProviderError(502, "provider returned no text content")
        returned_model = data.get("model")
        validate_response_model(model, returned_model)
        identity = model_identity_metadata(model, [returned_model])
        _persist_session_messages(resolved_session, current_messages, text, use_session_history=use_session_history)
        return text, {
            "status": data.get("status", "unknown"),
            "model": identity["actual_model"],
            "session_id": resolved_session,
            **identity,
        }

    from langchain_core.messages import HumanMessage, SystemMessage

    base_messages = _prepare_session_messages(
        [
            SystemMessage(content=system_prompt),
            HumanMessage(content=prompt),
        ],
        resolved_session,
        use_session_history=use_session_history,
    )
    response_meta: dict[str, Any] = {}
    text = ""
    attempts = _reasoning_attempts(invoke_cfg)
    for index, effort in enumerate(attempts):
        attempt_cfg = dict(invoke_cfg)
        if effort:
            attempt_cfg["reasoning_effort"] = effort
        prepared_messages = _with_runtime_token_budget(
            base_messages, attempt_cfg, task_name, system_prompt,
        )
        llm = build_llm(
            attempt_cfg,
            default_temperature=float(attempt_cfg.get("temperature", 0.7) or 0.7),
            default_max_tokens=int(attempt_cfg.get("max_tokens", 4096) or 4096),
            streaming=_is_long_reasoning_model(str(attempt_cfg.get("model") or "")),
        )
        try:
            response = await llm.ainvoke(prepared_messages, config=config)
        except Exception as exc:
            if attempt_cfg.get("failover_managed") and is_max_tokens_unsupported(exc):
                remember_completion_tokens_capability(attempt_cfg)
            if attempt_cfg.get("failover_managed"):
                remember_unsupported_model_parameter(attempt_cfg, exc)
            provider_error = llm_provider_error_from_exception(exc, attempt_cfg)
            if provider_error is not None:
                raise provider_error from None
            raise
        response_meta = dict(getattr(response, "response_metadata", {}) or {})
        additional = dict(getattr(response, "additional_kwargs", {}) or {})
        reported_models = validate_langchain_response_model(
            attempt_cfg.get("model"), response, response_meta, additional,
        )
        response_meta.update(model_identity_metadata(attempt_cfg.get("model"), reported_models))
        reasoning = additional.get("reasoning_content") or additional.get("thinking")
        if reasoning:
            response_meta["reasoning_content"] = reasoning
        text = _extract_text_content(getattr(response, "content", ""))
        response_meta["reasoning_effort"] = effort
        if text.strip() or index == len(attempts) - 1:
            break
        logger.warning("Long-reasoning model returned reasoning without content; retrying with lower effort")
    if not text.strip():
        raise LLMProviderError(502, "provider returned no text content")
    _persist_session_messages(resolved_session, current_messages, text, use_session_history=use_session_history)
    response_meta.setdefault("session_id", resolved_session)
    return text, response_meta


async def ainvoke_text(
    prompt: str,
    cfg: dict,
    *,
    system_prompt: str,
    session_id: str | None = None,
    task_name: str | None = None,
    extra_metadata: dict[str, Any] | None = None,
    use_session_history: bool = True,
) -> tuple[str, dict[str, Any]]:
    """Async invocation with the same bounded failover contract as Go."""
    return await invoke_with_failover_async(
        dict(cfg or {}),
        lambda candidate: _ainvoke_text_single(
            prompt,
            candidate,
            system_prompt=system_prompt,
            session_id=session_id,
            task_name=task_name,
            extra_metadata=extra_metadata,
            use_session_history=use_session_history,
        ),
    )
