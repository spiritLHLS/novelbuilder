"""LangChain model construction for NovelBuilder LLM profiles."""
from __future__ import annotations

import copy

from llm_endpoint import resolve_llm_api_key, resolve_llm_endpoint_config
from llm_model_policy import (
    _is_long_reasoning_model,
    _needs_completion_tokens,
    with_cached_model_capabilities,
)
from llm_rate_limit import apply_llm_limits, apply_max_completion_tokens_fallback


def with_plain_text_output(cfg: dict) -> dict:
    """Keep prose tasks in text mode across every provider fallback."""
    result = copy.deepcopy(cfg)
    profiles = [result, *(result.get("fallback_configs") or [])]
    for profile in profiles:
        if not isinstance(profile, dict):
            continue
        profile["json_mode"] = False
        if isinstance(profile.get("model_kwargs"), dict):
            profile["model_kwargs"].pop("response_format", None)
    return result


def build_llm(
    cfg: dict,
    default_temperature: float = 0.7,
    default_max_tokens: int = 4096,
    streaming: bool = False,
):
    """Build the LangChain chat model described by a persisted LLM profile."""
    cfg = with_cached_model_capabilities(dict(cfg or {}))
    api_key = resolve_llm_api_key(cfg)
    model = cfg.get("model", "gpt-4o")
    base_url, api_style = resolve_llm_endpoint_config(cfg)
    if not api_key and base_url and "api.openai.com" not in base_url.lower():
        api_key = "not-required"

    omit_temperature = cfg.get("omit_temperature", False)
    omit_max_tokens = cfg.get("omit_max_tokens", False)
    if "max_tokens" in cfg:
        try:
            omit_max_tokens = omit_max_tokens or int(cfg.get("max_tokens") or 0) <= 0
        except (TypeError, ValueError):
            pass

    rpm_limit = int(cfg.get("rpm_limit", 0) or 0)
    tpm_limit = int(cfg.get("tpm_limit", 0) or 0)
    limit_key = str(cfg.get("rate_limit_key") or "").strip() or f"{base_url}|{model}"
    sdk_max_retries = 0 if cfg.get("failover_managed") else None

    def maybe_apply_limits(llm):
        if rpm_limit > 0 or tpm_limit > 0:
            return apply_llm_limits(
                llm,
                limit_key,
                rpm_limit,
                tpm_limit,
                int(cfg.get("max_tokens", default_max_tokens) or 0),
            )
        return llm

    if api_style.endswith("/messages"):
        from langchain_anthropic import ChatAnthropic

        kwargs: dict = {"model": model, "api_key": api_key}
        if sdk_max_retries is not None:
            kwargs["max_retries"] = sdk_max_retries
        thinking_mode = str(cfg.get("thinking_mode") or "disabled").strip().lower()
        thinking_budget = int(cfg.get("thinking_budget", 0) or 0)
        reasoning_effort = str(cfg.get("reasoning_effort") or "").strip().lower()
        beta_features = [
            feature.strip()
            for feature in str(cfg.get("anthropic_beta") or "").split(",")
            if feature.strip()
        ]
        if base_url:
            sdk_base = (base_url + api_style).removesuffix("/messages")
            if sdk_base:
                kwargs["base_url"] = sdk_base
        if beta_features:
            kwargs["betas"] = beta_features
        if thinking_mode == "adaptive":
            kwargs["thinking"] = {"type": "adaptive"}
        elif thinking_mode == "enabled":
            if thinking_budget < 1024:
                raise ValueError("thinking_budget must be at least 1024 for fixed Anthropic thinking")
            kwargs["thinking"] = {"type": "enabled", "budget_tokens": thinking_budget}
        if reasoning_effort:
            kwargs["effort"] = reasoning_effort
        if thinking_mode == "disabled" and not omit_temperature:
            kwargs["temperature"] = float(cfg.get("temperature", default_temperature))
        if cfg.get("top_p") is not None:
            kwargs["top_p"] = float(cfg["top_p"])
        if not omit_max_tokens:
            max_tokens = int(cfg.get("max_tokens", default_max_tokens))
            if thinking_mode == "enabled" and max_tokens <= thinking_budget:
                raise ValueError("max_tokens must be greater than thinking_budget")
            kwargs["max_tokens"] = max_tokens
        return maybe_apply_limits(ChatAnthropic(**kwargs))

    if api_style == "gemini":
        from langchain_google_genai import ChatGoogleGenerativeAI

        kwargs = {"model": model, "google_api_key": api_key}
        if sdk_max_retries is not None:
            kwargs["max_retries"] = sdk_max_retries
        if not omit_temperature:
            kwargs["temperature"] = float(cfg.get("temperature", default_temperature))
        if not omit_max_tokens:
            kwargs["max_output_tokens"] = int(cfg.get("max_tokens", default_max_tokens))
        if cfg.get("top_p") is not None:
            kwargs["top_p"] = float(cfg["top_p"])
        if cfg.get("frequency_penalty") is not None:
            kwargs["frequency_penalty"] = float(cfg["frequency_penalty"])
        if cfg.get("presence_penalty") is not None:
            kwargs["presence_penalty"] = float(cfg["presence_penalty"])
        if cfg.get("seed") is not None:
            kwargs["seed"] = int(cfg["seed"])
        return maybe_apply_limits(ChatGoogleGenerativeAI(**kwargs))

    from langchain_openai import ChatOpenAI

    if base_url and api_style:
        full_url = base_url + api_style
        if full_url.endswith("/chat/completions"):
            base_url = full_url.removesuffix("/chat/completions")

    tokens_value = int(cfg.get("max_tokens", default_max_tokens))
    use_completion_tokens = _needs_completion_tokens(model, cfg)
    timeout = cfg.get("timeout")
    model_kwargs = dict(cfg.get("model_kwargs") or {})
    session_id = str(cfg.get("session_id") or "").strip()
    if cfg.get("json_mode"):
        model_kwargs.setdefault("response_format", {"type": "json_object"})
    reasoning_effort = str(cfg.get("reasoning_effort") or "").strip().lower()
    if reasoning_effort:
        model_kwargs.setdefault("reasoning_effort", reasoning_effort)
    for key in ("top_p", "frequency_penalty", "presence_penalty", "seed"):
        if cfg.get(key) is not None:
            value = cfg[key]
            model_kwargs.setdefault(key, int(value) if key == "seed" else float(value))
    if session_id:
        model_kwargs.setdefault("user", session_id[:64])

    kwargs = {
        "api_key": api_key,
        "model": model,
        "streaming": streaming or _is_long_reasoning_model(model),
    }
    if sdk_max_retries is not None:
        kwargs["max_retries"] = sdk_max_retries
    if base_url:
        kwargs["base_url"] = base_url
    if timeout:
        kwargs["timeout"] = float(timeout)
    if model_kwargs:
        kwargs["model_kwargs"] = model_kwargs
    if not omit_temperature:
        kwargs["temperature"] = float(cfg.get("temperature", default_temperature))
    if not omit_max_tokens:
        if use_completion_tokens:
            kwargs["max_completion_tokens"] = tokens_value
        else:
            kwargs["max_tokens"] = tokens_value

    primary = ChatOpenAI(**kwargs)
    if not omit_max_tokens and not use_completion_tokens and not cfg.get("failover_managed"):
        fallback_kwargs = {**kwargs}
        fallback_kwargs.pop("max_tokens", None)
        fallback_kwargs["max_completion_tokens"] = tokens_value
        fallback = ChatOpenAI(**fallback_kwargs)
        return maybe_apply_limits(apply_max_completion_tokens_fallback(primary, fallback))
    return maybe_apply_limits(primary)
