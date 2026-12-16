"""Safe normalization of errors returned by configured LLM providers."""
from __future__ import annotations

import json
import os
import re
from typing import Any

from llm_model_identity import ModelIdentityError


_LLM_PROVIDER_ERROR_MAX_CHARS = 4_000
_LLM_PROVIDER_SENSITIVE_KEYS = {
    "api_key", "apikey", "authorization", "access_token", "refresh_token",
    "client_secret", "password", "secret", "token", "credential",
}
_LLM_PROVIDER_CONTENT_KEYS = {"input", "body", "content", "prompt", "messages"}
_LLM_PROVIDER_BEARER_RE = re.compile(
    r"(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}",
)
_LLM_PROVIDER_NAMED_SECRET_RE = re.compile(
    r"(?i)(\b(?:api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|"
    r"client[_-]?secret|password|secret|token|credential)\b\s*[:=]\s*[\"']?)"
    r"[^\"'\s,}&]+",
)
_LLM_PROVIDER_KEY_ID_RE = re.compile(r"\bsk-[A-Za-z0-9_-]{12,}\b")


def _provider_status_is_configuration_error(status_code: int, detail: str) -> bool:
    if status_code == 401:
        return True
    if status_code == 402:
        lower = str(detail or "").lower()
        model_scoped = any(marker in lower for marker in ("model", "模型")) and any(
            marker in lower for marker in (
                "subscription_required",
                "requires an active subscription",
                "requires a subscription",
                "model subscription",
                "需要订阅",
                "模型订阅",
            )
        )
        return not model_scoped
    if status_code != 403:
        return False
    lower = str(detail or "").lower()
    return not any(marker in lower for marker in (
        "bad_response_status_code",
        "upstream status",
        "upstream response",
        "upstream account",
        "上游",
    ))


class LLMProviderError(RuntimeError):
    """A sanitized upstream-model failure safe to persist and return over HTTP."""

    def __init__(
        self,
        status_code: int,
        detail: str = "",
        *,
        retry_after_seconds: float = 0.0,
        preserve_task_attempt: bool = False,
    ) -> None:
        self.status_code = int(status_code or 0)
        self.detail = str(detail or "").strip()
        try:
            retry_after = float(retry_after_seconds or 0.0)
        except (TypeError, ValueError):
            retry_after = 0.0
        self.retry_after_seconds = max(0.0, min(retry_after, 86_400.0))
        self.preserve_task_attempt = bool(preserve_task_attempt)
        if self.is_configuration_error:
            label = "configuration failure"
        elif self.is_retryable:
            label = "temporary failure"
        else:
            label = "request failure"
        suffix = f" (HTTP {self.status_code})" if self.status_code else ""
        super().__init__(f"LLM provider {label}{suffix}")

    @property
    def is_configuration_error(self) -> bool:
        return _provider_status_is_configuration_error(self.status_code, self.detail)

    @property
    def is_retryable(self) -> bool:
        return self.status_code in (429, 500, 502, 503, 504)

    @property
    def is_failover_eligible(self) -> bool:
        if self.status_code in (401, 402, 403, 404, 408, 409, 410, 425, 429) or self.status_code >= 500:
            return True
        if self.status_code not in (400, 422):
            return False
        detail = self.detail.lower()
        if "max_tokens" in detail and "max_completion_tokens" in detail:
            return True
        if any(marker in detail for marker in (
            "unrecognized request argument",
            "unknown parameter",
            "unsupported parameter",
            "parameter is not supported",
        )):
            return True
        model_marker = any(marker in detail for marker in ("model", "模型"))
        unavailable_marker = any(marker in detail for marker in (
            "not found", "unavailable", "unsupported", "not available",
            "does not exist", "no available", "不存在", "不可用", "不支持",
        ))
        return model_marker and unavailable_marker

    @property
    def error_code(self) -> str:
        if self.is_configuration_error:
            return "llm_provider_configuration"
        if self.is_retryable:
            return "llm_provider_temporary"
        return "llm_provider_request"


class LLMFailoverExhaustedError(LLMProviderError):
    """A complete in-request failover budget that must not be replayed as free."""

    def __init__(
        self,
        attempts: int,
        candidates: int,
        *,
        all_profiles_misconfigured: bool = False,
        retry_after_seconds: float = 0.0,
    ) -> None:
        self.attempts = max(0, int(attempts or 0))
        self.candidates = max(0, int(candidates or 0))
        self.all_profiles_misconfigured = bool(all_profiles_misconfigured)
        status = 403 if self.all_profiles_misconfigured else 503
        detail = (
            "all configured LLM profiles are unavailable"
            if self.all_profiles_misconfigured
            else "all configured LLM candidates are unavailable"
        )
        super().__init__(
            status,
            detail,
            retry_after_seconds=retry_after_seconds,
            preserve_task_attempt=False,
        )
        label = "configuration" if self.all_profiles_misconfigured else "temporary"
        self.args = (
            f"LLM provider failover exhausted after {self.attempts} attempts "
            f"across {self.candidates} candidates ({label} failure)",
        )


class LLMSemanticOutputError(ValueError):
    """The model answered, but its bounded structured-output budget was exhausted."""

    error_code = "llm_semantic_output"

    def __init__(self, detail: str = "LLM returned unusable structured output") -> None:
        # Callers pass schema/length diagnostics, never the raw model response.
        # Bound the public detail anyway so this contract stays safe to persist.
        self.detail = str(detail or "LLM returned unusable structured output").strip()[:500]
        super().__init__(self.detail)


def is_llm_candidate_permanent_error(exc: BaseException) -> bool:
    """Return whether only the selected model should be removed for this call.

    Model retirement, model-group misses, and strict identity mismatches cannot
    be repaired by replaying the same candidate. The result is deliberately
    request-scoped; provider catalogs and account routing can change later.
    """
    if isinstance(exc, ModelIdentityError):
        return True
    if not isinstance(exc, LLMProviderError):
        return False
    detail = str(exc.detail or "").lower()
    status = exc.status_code
    has_model = "model" in detail or "模型" in detail
    if status >= 500:
        if "model_not_found" in detail:
            return True
        if has_model and any(marker in detail for marker in (
            "no available channel", "no available provider", "no available distributor",
            "model unavailable", "model is unavailable", "无可用渠道", "模型不可用",
        )):
            return True
        return False
    if status == 410:
        return True
    if status == 404:
        return has_model or "model_not_found" in detail
    if status == 403 and not exc.is_configuration_error:
        # NewAPI relays commonly wrap an upstream model/account rejection in
        # bad_response_status_code. Other models on the same relay may work.
        return True
    if status == 402:
        return not exc.is_configuration_error and ("model" in detail or "模型" in detail)
    if status not in (400, 422):
        return False
    if any(marker in detail for marker in (
        "max_tokens", "max_completion_tokens", "unknown parameter",
        "unrecognized request argument", "unsupported parameter",
        "parameter is not supported",
    )):
        return False
    return (
        has_model
        and any(marker in detail for marker in (
            "not found", "unavailable", "unsupported", "not available",
            "does not exist", "no available", "不存在", "不可用", "不支持",
        ))
    )


def llm_provider_error_payload(error: LLMProviderError) -> dict[str, Any]:
    """Return the public sidecar error contract without exposing provider bodies."""
    payload = {
        "detail": str(error),
        "error_code": error.error_code,
        "provider_status": error.status_code,
    }
    if error.retry_after_seconds > 0:
        payload["retry_after_seconds"] = round(error.retry_after_seconds, 3)
    if error.preserve_task_attempt:
        payload["preserve_task_attempt"] = True
    return payload


def llm_semantic_output_error_payload(error: LLMSemanticOutputError) -> dict[str, Any]:
    """Return a non-transport error contract that outer clients must not replay."""
    return {
        "detail": str(error),
        "error_code": error.error_code,
    }


def _is_llm_provider_sensitive_key(key: Any) -> bool:
    normalized = str(key or "").strip().lower().replace("-", "_")
    return normalized in _LLM_PROVIDER_CONTENT_KEYS or normalized in _LLM_PROVIDER_SENSITIVE_KEYS or any(
        marker in normalized
        for marker in ("token", "secret", "password", "authorization", "credential")
    )


def _redact_llm_provider_value(value: Any) -> Any:
    if isinstance(value, dict):
        return {
            key: "[redacted]" if _is_llm_provider_sensitive_key(key)
            else _redact_llm_provider_value(child)
            for key, child in value.items()
        }
    if isinstance(value, list):
        return [_redact_llm_provider_value(child) for child in value]
    return value


def sanitize_llm_provider_error_text(value: Any, *secrets: Any) -> str:
    """Bound and redact an upstream error body before it reaches logs or state."""
    if isinstance(value, bytes):
        text = value.decode("utf-8", errors="replace")
    else:
        text = str(value or "")
    text = text[:_LLM_PROVIDER_ERROR_MAX_CHARS]
    try:
        decoded = json.loads(text)
    except (TypeError, ValueError):
        decoded = None
    if decoded is not None:
        try:
            text = json.dumps(_redact_llm_provider_value(decoded), ensure_ascii=False)
        except (TypeError, ValueError):
            text = "unreadable provider error"
    for secret in secrets:
        secret_text = str(secret or "").strip()
        if len(secret_text) >= 4:
            text = text.replace(secret_text, "[redacted]")
    text = _LLM_PROVIDER_BEARER_RE.sub("Bearer [redacted]", text)
    text = _LLM_PROVIDER_NAMED_SECRET_RE.sub(r"\1[redacted]", text)
    text = _LLM_PROVIDER_KEY_ID_RE.sub("[redacted]", text)
    return text[:_LLM_PROVIDER_ERROR_MAX_CHARS].strip()


def _provider_error_response_text(response: Any) -> str:
    if response is None:
        return ""
    try:
        return str(getattr(response, "text", "") or "")
    except Exception:
        return ""


def _provider_error_status_code(exc: BaseException) -> int:
    response = getattr(exc, "response", None)
    value = getattr(response, "status_code", None)
    if value is None:
        value = getattr(exc, "status_code", None)
    try:
        return int(value or 0)
    except (TypeError, ValueError):
        return 0


def llm_provider_error_from_exception(
    exc: BaseException,
    cfg: dict | None = None,
) -> LLMProviderError | None:
    """Normalize HTTP/OpenAI/LangChain status errors without retaining raw bodies."""
    if isinstance(exc, LLMProviderError):
        return exc
    status_code = _provider_error_status_code(exc)
    if status_code < 400:
        return None
    response = getattr(exc, "response", None)
    raw_detail = _provider_error_response_text(response)
    if not raw_detail:
        raw_detail = getattr(exc, "body", "") or ""
    api_key = (cfg or {}).get("api_key") if isinstance(cfg, dict) else ""
    return LLMProviderError(
        status_code,
        sanitize_llm_provider_error_text(raw_detail, api_key, os.getenv("OPENAI_API_KEY", "")),
    )


def raise_for_llm_provider_status(response: Any, cfg: dict | None = None) -> None:
    """Raise a sanitized LLMProviderError instead of a raw HTTP status error."""
    try:
        response.raise_for_status()
    except Exception as exc:
        provider_error = llm_provider_error_from_exception(exc, cfg)
        if provider_error is not None:
            raise provider_error from None
        raise


def is_llm_failover_error(exc: BaseException) -> bool:
    """Return whether another provider/model candidate can plausibly recover."""
    if isinstance(exc, ModelIdentityError):
        return True
    if isinstance(exc, LLMProviderError):
        return exc.is_failover_eligible
    if isinstance(exc, (TimeoutError, KeyboardInterrupt, SystemExit)):
        # A bare TimeoutError is used by caller-owned deadline scopes. Provider
        # client timeouts have distinct httpx/OpenAI exception types below.
        return False
    if isinstance(exc, ConnectionError):
        return True

    for cls in type(exc).__mro__:
        module = str(getattr(cls, "__module__", "") or "").lower()
        name = str(getattr(cls, "__name__", "") or "").lower()
        if module.startswith(("httpx", "httpcore")) and (
            "transport" in name or "timeout" in name or "network" in name
        ):
            return True
        if module.startswith("openai") and name in {
            "apiconnectionerror", "apitimeouterror", "internalservererror",
            "ratelimiterror", "authenticationerror", "permissiondeniederror",
            "notfounderror", "unprocessableentityerror",
        }:
            return True
        if module.startswith(("requests", "urllib3", "aiohttp")) and any(
            marker in name for marker in ("connection", "timeout", "clienterror", "requestexception")
        ):
            return True
    return False
