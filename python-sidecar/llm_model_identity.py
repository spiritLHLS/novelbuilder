"""Response-model identity policy for OpenAI-compatible providers."""
from __future__ import annotations

import logging
import os
from typing import Any


MODEL_IDENTITY_POLICY_ENV = "LLM_MODEL_IDENTITY_POLICY"
MODEL_IDENTITY_POLICY_STRICT = "strict"
MODEL_IDENTITY_POLICY_WARN = "warn"
logger = logging.getLogger("python-agent")


class ModelIdentityError(ValueError):
    """The provider served a different model than the requested candidate."""


def model_identity_policy(value: Any = None) -> str:
    raw = os.getenv(MODEL_IDENTITY_POLICY_ENV, "") if value is None else value
    normalized = str(raw or "").strip().lower()
    if normalized == MODEL_IDENTITY_POLICY_STRICT:
        return MODEL_IDENTITY_POLICY_STRICT
    return MODEL_IDENTITY_POLICY_WARN


def requires_reported_response_model(requested: Any) -> bool:
    normalized = str(requested or "").strip().lower()
    return "mimo-v2.5-pro" in normalized or "deepseek-v4-pro" in normalized


def response_model_matches(requested: str, returned: str) -> bool:
    requested = str(requested or "").strip().lower()
    returned = str(returned or "").strip().lower()
    if requested == returned:
        return True
    for separator in ("/", ":"):
        if returned.count(separator) != 1:
            continue
        provider, model = returned.split(separator, 1)
        if provider and model == requested:
            return True
    return False


def validate_response_model(requested: Any, returned: Any, policy: Any = None) -> bool:
    requested_name = str(requested or "").strip()
    returned_name = str(returned or "").strip()
    resolved_policy = model_identity_policy(policy)
    if not requested_name:
        return not returned_name
    if not returned_name:
        if requires_reported_response_model(requested_name):
            if resolved_policy == MODEL_IDENTITY_POLICY_WARN:
                logger.warning(
                    "OpenAI-compatible provider omitted model identity "
                    "(identity_policy=%s requested_model=%s)",
                    resolved_policy,
                    requested_name,
                )
                return False
            raise ModelIdentityError(
                f'OpenAI-compatible response did not identify requested model "{requested_name}"'
            )
        return False
    if response_model_matches(requested_name, returned_name):
        return True
    if resolved_policy == MODEL_IDENTITY_POLICY_WARN:
        logger.warning(
            "OpenAI-compatible provider reported a different model "
            "(identity_policy=%s requested_model=%s reported_model=%s)",
            resolved_policy,
            requested_name,
            returned_name,
        )
        return False
    raise ModelIdentityError(
        f'OpenAI-compatible response model "{returned_name}" '
        f'does not match requested model "{requested_name}"'
    )


def response_model_names(
    response: Any,
    response_meta: dict[str, Any],
    additional: dict[str, Any],
) -> list[str]:
    names: list[str] = []
    for source in (response_meta, additional):
        for key in ("model_name", "model"):
            value = source.get(key)
            if isinstance(value, str) and value.strip() and value.strip() not in names:
                names.append(value.strip())
    for attribute in ("model_name", "model"):
        value = getattr(response, attribute, None)
        if isinstance(value, str) and value.strip() and value.strip() not in names:
            names.append(value.strip())
    return names


def validate_langchain_response_model(
    requested: Any,
    response: Any,
    response_meta: dict[str, Any],
    additional: dict[str, Any],
) -> list[str]:
    names = response_model_names(response, response_meta, additional)
    if not names:
        validate_response_model(requested, "")
        return []
    for returned in names:
        validate_response_model(requested, returned)
    return names


def model_identity_metadata(requested: Any, returned_models: list[Any]) -> dict[str, Any]:
    requested_name = str(requested or "").strip()
    actual_models: list[str] = []
    for value in returned_models:
        model = str(value or "").strip()
        if model and model not in actual_models:
            actual_models.append(model)
    return {
        "identity_policy": model_identity_policy(),
        "requested_model": requested_name,
        "actual_model": actual_models[-1] if actual_models else requested_name,
        "actual_models": actual_models,
        "model_identity_match": bool(actual_models) and all(
            response_model_matches(requested_name, model) for model in actual_models
        ),
    }
