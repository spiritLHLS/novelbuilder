"""Runtime logging filters for secrets and provider-controlled payloads."""
from __future__ import annotations

import ast
import json
import logging
import re
import traceback
from typing import Any


_BEARER_RE = re.compile(r"(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}")
_KEY_ID_RE = re.compile(r"\bsk-[A-Za-z0-9_-]{12,}\b")
_NAMED_SECRET_RE = re.compile(
    r"(?i)([\"']?(?:api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|"
    r"client[_-]?secret|chapter[_-]?access[_-]?key|access[_-]?key|image[_-]?code|"
    r"encryt[_-]?keys|password|secret|token|credential|cookie|input|body|content|prompt|messages)"
    r"[\"']?\s*[:=]\s*)"
    r"(?:\[[^\]]*\]|\{[^}]*\}|[\"'][^\"']*[\"']|[^\"'\s,}&]+)"
)
_SENSITIVE_KEY_MARKERS = (
    "api_key",
    "apikey",
    "authorization",
    "access_token",
    "refresh_token",
    "client_secret",
    "chapter_access_key",
    "access_key",
    "image_code",
    "encryt_key",
    "password",
    "secret",
    "token",
    "credential",
    "cookie",
)
_SENSITIVE_CONTENT_KEYS = {"input", "body", "content", "prompt", "messages"}


def _is_sensitive_key(key: Any) -> bool:
    normalized = str(key or "").strip().lower().replace("-", "_")
    return normalized in _SENSITIVE_CONTENT_KEYS or any(
        marker in normalized for marker in _SENSITIVE_KEY_MARKERS
    )


def _redact_value(value: Any) -> Any:
    if isinstance(value, dict):
        return {
            key: "[redacted]" if _is_sensitive_key(key) else _redact_value(child)
            for key, child in value.items()
        }
    if isinstance(value, list):
        return [_redact_value(child) for child in value]
    if isinstance(value, tuple):
        return tuple(_redact_value(child) for child in value)
    return value


def _redact_structured_text(text: str) -> str | None:
    stripped = text.strip()
    if not stripped or stripped[0] not in "[{":
        return None
    for decoder in (json.loads, ast.literal_eval):
        try:
            decoded = decoder(stripped)
        except (SyntaxError, TypeError, ValueError, json.JSONDecodeError):
            continue
        if isinstance(decoded, (dict, list, tuple)):
            return repr(_redact_value(decoded))
    return None


def redact_log_text(value: Any) -> str:
    """Remove secrets from formatted log text, including dict response payloads."""
    text = str(value or "")
    structured = _redact_structured_text(text)
    if structured is not None:
        text = structured
    text = _BEARER_RE.sub("Bearer [redacted]", text)
    text = _NAMED_SECRET_RE.sub(r"\1[redacted]", text)
    return _KEY_ID_RE.sub("[redacted]", text)


class SensitiveLogRedactionFilter(logging.Filter):
    """Redact formatted arguments before they reach a process log handler."""

    def filter(self, record: logging.LogRecord) -> bool:
        try:
            rendered = record.getMessage()
        except Exception:
            return True
        redacted = redact_log_text(rendered)
        if redacted != rendered:
            record.msg = redacted
            record.args = ()
        if record.exc_info:
            # Format before the handler's Formatter sees the record. Setting
            # exc_text prevents the default formatter from rendering the raw
            # exception again after this filter has returned.
            try:
                record.exc_text = redact_log_text(
                    "".join(traceback.format_exception(*record.exc_info))
                )
            except Exception:
                record.exc_text = "[redacted exception details]"
        if record.stack_info:
            record.stack_info = redact_log_text(record.stack_info)
        return True


def install_sensitive_log_redaction() -> None:
    """Attach one redaction filter to each active process-level log handler."""
    for logger_name in (None, "uvicorn", "uvicorn.error", "uvicorn.access"):
        current = logging.getLogger(logger_name)
        for handler in current.handlers:
            if not any(isinstance(existing, SensitiveLogRedactionFilter) for existing in handler.filters):
                handler.addFilter(SensitiveLogRedactionFilter())
