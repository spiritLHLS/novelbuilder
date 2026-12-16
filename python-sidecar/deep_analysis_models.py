"""
deep_analysis_models.py — Shared Pydantic models and small helper utilities
used by the deep-analysis pipeline.
"""
from __future__ import annotations

from typing import Annotated, Any, Literal, Optional

from pydantic import BaseModel, ConfigDict, Field, model_validator


# ── Request / response models ─────────────────────────────────────────────────

ModelName = Annotated[str, Field(min_length=1, max_length=200)]
ProfileID = Annotated[str, Field(min_length=1, max_length=128)]

class LLMFailoverPolicyConfig(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)

    enabled: bool = True
    retry_count: int = Field(default=2, ge=0, le=2)
    base_delay_ms: int = Field(default=1000, ge=100, le=60_000)
    max_delay_ms: int = Field(default=30_000, ge=100, le=120_000)
    auto_discover_models: bool = True
    max_models_per_profile: int = Field(default=3, ge=1, le=10)
    candidate_cooldown_seconds: int = Field(default=900, ge=5, le=86_400)
    profile_cooldown_seconds: int = Field(default=300, ge=5, le=86_400)
    ranking_metric: Literal["novel_story", "overall"] = "novel_story"
    profile_order: list[ProfileID] = Field(default_factory=list, max_length=100)
    creative_profile_order: list[ProfileID] = Field(default_factory=list, max_length=10)
    advanced_profile_order: list[ProfileID] = Field(default_factory=list, max_length=10)
    quality_escalation_after_failures: int = Field(default=2, ge=1, le=9)
    advanced_quality_attempt_limit: int = Field(default=2, ge=1, le=9)
    quality_cycle_timeout_seconds: int = Field(default=3600, ge=300, le=5400)
    excluded_profile_ids: list[ProfileID] = Field(default_factory=list, max_length=100)
    creative_ranking_source_url: str = Field(default="", max_length=4096)
    creative_ranking_snapshot: str = Field(default="", max_length=100)
    ranked_model_aliases: list[ModelName] = Field(default_factory=list, max_length=100)

    @model_validator(mode="after")
    def validate_backoff_window(self):
        if self.max_delay_ms < self.base_delay_ms:
            raise ValueError("max_delay_ms must be greater than or equal to base_delay_ms")
        if self.advanced_quality_attempt_limit > 10 - self.quality_escalation_after_failures:
            raise ValueError(
                "quality model sequence attempts must not exceed the global limit of 10"
            )
        if bool(self.creative_profile_order) != bool(self.advanced_profile_order):
            raise ValueError(
                "creative_profile_order and advanced_profile_order must both be configured"
            )
        return self


class LLMCandidateConfig(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)

    profile_id: str = Field(default="", max_length=128)
    profile_name: str = Field(default="", max_length=200)
    api_key: str = Field(default="", max_length=65536)
    base_url: str = Field(default="https://api.openai.com/v1", min_length=1, max_length=4096)
    model: str = Field(default="gpt-4o", min_length=1, max_length=200)
    provider: str = Field(default="", max_length=100)
    max_tokens: int = Field(default=8000, ge=0, le=1_000_000)
    context_window: int = Field(default=0, ge=0, le=4_000_000)
    context_char_budget: int = Field(default=0, ge=0, le=2_000_000)
    temperature: float = Field(default=0.4, ge=0, le=2)
    top_p: Optional[float] = Field(default=None, ge=0, le=1)
    frequency_penalty: Optional[float] = Field(default=None, ge=-2, le=2)
    presence_penalty: Optional[float] = Field(default=None, ge=-2, le=2)
    seed: Optional[int] = Field(default=None, ge=0, le=2_147_483_647)
    rpm_limit: int = Field(default=0, ge=0, le=1_000_000)
    tpm_limit: int = Field(default=0, ge=0, le=1_000_000_000)
    rate_limit_key: str = Field(default="", max_length=256)
    omit_max_tokens: bool = False   # skip max_tokens field (some providers reject it)
    omit_temperature: bool = False  # skip temperature field
    thinking_mode: Literal["disabled", "enabled", "adaptive"] = "disabled"
    thinking_budget: int = Field(default=0, ge=0, le=1_000_000)
    reasoning_effort: Literal["", "auto", "none", "low", "medium", "high", "xhigh", "max"] = ""
    anthropic_beta: str = Field(default="", max_length=1000)
    api_style: str = Field(default="chat_completions", min_length=1, max_length=100)
    timeout: int = Field(default=600, ge=1, le=3600)
    structured_timeout_seconds: int = Field(default=0, ge=0, le=1800)
    json_mode: bool = True      # add response_format={type:json_object}; disable for reasoning models
    auto_discover_models: bool = True
    fallback_models: list[ModelName] = Field(default_factory=list, max_length=20)


class LLMConfig(LLMCandidateConfig):
    session_id: str = Field(default="", max_length=256)
    # Assigned from the outer request by the sidecar, never trusted from an
    # incoming profile. It namespaces provider session state per project.
    project_id: str = Field(default="", max_length=128)
    generation_task_policies: dict[str, dict[str, Any]] = Field(default_factory=dict)
    generation_settings_revision: int = Field(default=0, ge=0)
    fallback_configs: list[LLMCandidateConfig] = Field(default_factory=list, max_length=32)
    failover_policy: Optional[LLMFailoverPolicyConfig] = None


class ChunkAnalyzeRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)

    job_id: str = Field(min_length=1, max_length=128)
    project_id: str = Field(min_length=1, max_length=128)
    chunk_text: str = Field(min_length=1, max_length=100_000)
    chunk_index: int = Field(ge=0, le=100_000)
    total_chunks: int = Field(ge=1, le=100_000)
    llm_config: Optional[LLMConfig] = None
    prior_context: Optional[dict] = None  # {characters:[...], locations:[...], systems:[...], glossary:[...]}


class ChunkData(BaseModel):
    model_config = ConfigDict(extra="forbid")

    job_id: Optional[str] = Field(default=None, min_length=1, max_length=128)
    chunk_index: Optional[int] = Field(default=None, ge=0, le=100_000)
    characters: list = Field(max_length=10_000)
    world: dict
    outline: list = Field(max_length=10_000)
    glossary: list = Field(default_factory=list, max_length=10_000)
    foreshadowings: list = Field(default_factory=list, max_length=10_000)


class MergeRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)

    job_id: str = Field(min_length=1, max_length=128)
    project_id: str = Field(min_length=1, max_length=128)
    chunks: list[ChunkData] = Field(min_length=1, max_length=1000)
    llm_config: Optional[LLMConfig] = None

    @model_validator(mode="after")
    def validate_chunk_ownership(self):
        for chunk in self.chunks:
            if chunk.job_id is not None and chunk.job_id != self.job_id:
                raise ValueError("chunk belongs to a different analysis job")
        return self


# ── Small utilities shared across sub-modules ─────────────────────────────────

def _child_session_id(session_id: str, suffix: str) -> str:
    base = str(session_id or "").strip()
    child = str(suffix or "").strip()
    if not base or not child:
        return base
    return f"{base}:{child}"


def _cfg_with_child_session(cfg: LLMConfig, suffix: str) -> LLMConfig:
    session_id = _child_session_id(cfg.session_id, suffix)
    if session_id == cfg.session_id:
        return cfg
    return cfg.model_copy(update={"session_id": session_id})


def _split_delimited(s: str, sep: str = ",") -> list[str]:
    """Split a delimited string on both Chinese and English comma or semicolon variants.

    sep="," → split on Chinese '，' and English ','
    sep=";" → split on Chinese '；' and English ';'
    """
    if not s:
        return []
    if sep in (",", "，"):
        normalized = s.replace("，", ",")
        parts = normalized.split(",")
    else:
        normalized = s.replace("；", ";")
        parts = normalized.split(";")
    return [p.strip() for p in parts if p.strip()]


def _ensure_string_list(value: object, sep: str = ",") -> list[str]:
    if isinstance(value, list):
        return [str(item).strip() for item in value if str(item).strip()]
    if isinstance(value, str):
        return _split_delimited(value, sep)
    return []


def _normalize_constitutions(value: object) -> list[dict]:
    items = value if isinstance(value, list) else []
    normalized: list[dict] = []
    seen: set[tuple[str, str]] = set()
    for item in items:
        if not isinstance(item, dict):
            continue
        raw_type = str(item.get("type", "immutable")).strip().lower()
        rule_type = "mutable" if raw_type == "mutable" else "immutable"
        rule = str(item.get("rule", "")).strip()
        reason = str(item.get("reason", "")).strip()
        key = (rule_type, rule.lower())
        if not rule or key in seen:
            continue
        seen.add(key)
        normalized.append({"type": rule_type, "rule": rule, "reason": reason})
    return normalized
