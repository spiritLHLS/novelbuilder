"""Validated request models shared by all FastAPI sidecar routers."""
import re

from typing import Annotated, Any, Literal, Optional

from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator


Identifier = Annotated[str, Field(min_length=1, max_length=128)]
ChapterNumber = Annotated[int, Field(ge=1, le=1_000_000)]
VectorCollection = Literal[
    "chapter_summaries", "style_samples", "character_voices",
    "world_knowledge", "sensory_samples",
]


class StrictRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=True)


_TRANSIENT_MEMORY_LLM_STRING_LIMITS = {
    "profile_id": 128,
    "api_key": 16_384,
    "base_url": 500,
    "model": 200,
    "provider": 100,
    "api_style": 100,
    "graphiti_api_key": 16_384,
    "graphiti_base_url": 500,
    "graphiti_model": 200,
    "graphiti_embedding_api_key": 16_384,
    "graphiti_embedding_base_url": 500,
    "graphiti_embedding_model": 200,
    "rate_limit_key": 500,
}
_TRANSIENT_MEMORY_LLM_NUMERIC_KEYS = {
    "temperature", "max_tokens", "rpm_limit", "tpm_limit",
    "graphiti_embedding_dimensions",
}
_TRANSIENT_MEMORY_LLM_BOOL_KEYS = {"auto_discover_models"}
_TRANSIENT_MEMORY_LLM_LIST_KEYS = {"fallback_models"}
_TRANSIENT_MEMORY_LLM_ENVELOPE_KEYS = {"fallback_configs", "failover_policy"}
_TRANSIENT_MEMORY_LLM_CONFIG_MAX_FIELDS = (
    len(_TRANSIENT_MEMORY_LLM_STRING_LIMITS)
    + len(_TRANSIENT_MEMORY_LLM_NUMERIC_KEYS)
    + len(_TRANSIENT_MEMORY_LLM_BOOL_KEYS)
    + len(_TRANSIENT_MEMORY_LLM_LIST_KEYS)
    + len(_TRANSIENT_MEMORY_LLM_ENVELOPE_KEYS)
)

_TRANSIENT_MEMORY_FAILOVER_POLICY_KEYS = {
    "enabled", "retry_count", "base_delay_ms", "max_delay_ms",
    "auto_discover_models", "max_models_per_profile", "ranking_metric",
    "candidate_cooldown_seconds", "profile_cooldown_seconds",
    "profile_order", "creative_profile_order", "advanced_profile_order",
    "quality_escalation_after_failures", "advanced_quality_attempt_limit",
    "quality_cycle_timeout_seconds",
    "excluded_profile_ids",
    "creative_ranking_source_url", "creative_ranking_snapshot",
    "ranked_model_aliases",
}


def _validate_transient_string_list(value: Any, field: str, maximum: int) -> list[str]:
    if not isinstance(value, list) or len(value) > maximum:
        raise ValueError(f"llm_config.{field} is invalid")
    normalized: list[str] = []
    for item in value:
        if not isinstance(item, str) or not item.strip() or len(item.strip()) > 200:
            raise ValueError(f"llm_config.{field} is invalid")
        normalized.append(item.strip())
    return normalized


def _validate_transient_failover_policy(value: Any) -> dict[str, Any]:
    if not isinstance(value, dict) or set(value) - _TRANSIENT_MEMORY_FAILOVER_POLICY_KEYS:
        raise ValueError("llm_config.failover_policy is invalid")
    normalized: dict[str, Any] = {}
    for key, item in value.items():
        if key in {"enabled", "auto_discover_models"}:
            if not isinstance(item, bool):
                raise ValueError(f"llm_config.failover_policy.{key} is invalid")
            normalized[key] = item
        elif key == "retry_count":
            if isinstance(item, bool) or not isinstance(item, int) or not 0 <= item <= 2:
                raise ValueError("llm_config.failover_policy.retry_count is invalid")
            normalized[key] = item
        elif key in {"base_delay_ms", "max_delay_ms"}:
            if isinstance(item, bool) or not isinstance(item, int) or not 100 <= item <= 120_000:
                raise ValueError(f"llm_config.failover_policy.{key} is invalid")
            normalized[key] = item
        elif key == "max_models_per_profile":
            if isinstance(item, bool) or not isinstance(item, int) or not 1 <= item <= 10:
                raise ValueError("llm_config.failover_policy.max_models_per_profile is invalid")
            normalized[key] = item
        elif key in {"candidate_cooldown_seconds", "profile_cooldown_seconds"}:
            if isinstance(item, bool) or not isinstance(item, int) or not 5 <= item <= 86_400:
                raise ValueError(f"llm_config.failover_policy.{key} is invalid")
            normalized[key] = item
        elif key in {"quality_escalation_after_failures", "advanced_quality_attempt_limit"}:
            if isinstance(item, bool) or not isinstance(item, int) or not 1 <= item <= 9:
                raise ValueError(f"llm_config.failover_policy.{key} is invalid")
            normalized[key] = item
        elif key == "quality_cycle_timeout_seconds":
            if isinstance(item, bool) or not isinstance(item, int) or not 300 <= item <= 5_400:
                raise ValueError(
                    "llm_config.failover_policy.quality_cycle_timeout_seconds is invalid"
                )
            normalized[key] = item
        elif key == "ranking_metric":
            if item not in {"novel_story", "overall"}:
                raise ValueError("llm_config.failover_policy.ranking_metric is invalid")
            normalized[key] = item
        elif key in {"creative_profile_order", "advanced_profile_order"}:
            normalized[key] = _validate_transient_string_list(
                item, f"failover_policy.{key}", 10,
            )
        elif key in {"profile_order", "excluded_profile_ids"}:
            normalized[key] = _validate_transient_string_list(
                item, f"failover_policy.{key}", 100,
            )
        elif key == "ranked_model_aliases":
            normalized[key] = _validate_transient_string_list(item, "failover_policy.ranked_model_aliases", 100)
        else:
            if not isinstance(item, str) or len(item.strip()) > 4096:
                raise ValueError(f"llm_config.failover_policy.{key} is invalid")
            normalized[key] = item.strip()
    base_delay = normalized.get("base_delay_ms", 1000)
    max_delay = normalized.get("max_delay_ms", 30_000)
    if max_delay < base_delay:
        raise ValueError("llm_config.failover_policy.max_delay_ms is invalid")
    escalation = normalized.get("quality_escalation_after_failures", 2)
    advanced_attempts = normalized.get("advanced_quality_attempt_limit", 2)
    if escalation + advanced_attempts > 10:
        raise ValueError("llm_config.failover_policy quality attempt budget is invalid")
    creative = normalized.get("creative_profile_order", [])
    advanced = normalized.get("advanced_profile_order", [])
    if bool(creative) != bool(advanced):
        raise ValueError("llm_config.failover_policy model sequences are incomplete")
    return normalized


def _validate_transient_memory_llm_config(
    value: dict[str, Any], *, allow_failover_envelope: bool = True,
) -> dict[str, Any]:
    """Accept only short-lived Graphiti inputs and a bounded failover envelope."""
    allowed = (
        set(_TRANSIENT_MEMORY_LLM_STRING_LIMITS)
        | _TRANSIENT_MEMORY_LLM_NUMERIC_KEYS
        | _TRANSIENT_MEMORY_LLM_BOOL_KEYS
        | _TRANSIENT_MEMORY_LLM_LIST_KEYS
    )
    if allow_failover_envelope:
        allowed |= _TRANSIENT_MEMORY_LLM_ENVELOPE_KEYS
    unexpected = set(value) - allowed
    if unexpected:
        raise ValueError("llm_config contains unsupported transient memory fields")
    normalized: dict[str, Any] = {}
    for key, item in value.items():
        if key in _TRANSIENT_MEMORY_LLM_STRING_LIMITS:
            if not isinstance(item, str) or len(item.strip()) > _TRANSIENT_MEMORY_LLM_STRING_LIMITS[key]:
                raise ValueError(f"llm_config.{key} is invalid")
            if item.strip():
                normalized[key] = item.strip()
            continue
        if key == "temperature":
            if isinstance(item, bool) or not isinstance(item, (int, float)) or item < 0 or item > 2:
                raise ValueError("llm_config.temperature is invalid")
            normalized[key] = float(item)
            continue
        if key == "max_tokens":
            if isinstance(item, bool) or not isinstance(item, int) or item < 0 or item > 100_000:
                raise ValueError("llm_config.max_tokens is invalid")
            normalized[key] = item
            continue
        if key == "rpm_limit":
            if isinstance(item, bool) or not isinstance(item, int) or item < 0 or item > 1_000_000:
                raise ValueError("llm_config.rpm_limit is invalid")
            normalized[key] = item
            continue
        if key == "tpm_limit":
            if isinstance(item, bool) or not isinstance(item, int) or item < 0 or item > 1_000_000_000:
                raise ValueError("llm_config.tpm_limit is invalid")
            normalized[key] = item
            continue
        if key == "graphiti_embedding_dimensions":
            if isinstance(item, bool) or not isinstance(item, int) or item < 1 or item > 8192:
                raise ValueError("llm_config.graphiti_embedding_dimensions is invalid")
            normalized[key] = item
            continue
        if key == "auto_discover_models":
            if not isinstance(item, bool):
                raise ValueError("llm_config.auto_discover_models is invalid")
            normalized[key] = item
            continue
        if key == "fallback_models":
            normalized[key] = _validate_transient_string_list(item, key, 20)
            continue
        if key == "fallback_configs":
            if not isinstance(item, list) or len(item) > 32:
                raise ValueError("llm_config.fallback_configs is invalid")
            candidates: list[dict[str, Any]] = []
            for candidate in item:
                if not isinstance(candidate, dict):
                    raise ValueError("llm_config.fallback_configs is invalid")
                candidates.append(_validate_transient_memory_llm_config(
                    candidate, allow_failover_envelope=False,
                ))
            normalized[key] = candidates
            continue
        if key == "failover_policy":
            normalized[key] = _validate_transient_failover_policy(item)
    return normalized


class AnalyzeRequest(StrictRequest):
    file_path: str = Field(min_length=1, max_length=4096)
    material_id: Identifier
    project_id: Identifier


class HumanizeRequest(StrictRequest):
    text: str = Field(min_length=1, max_length=2_000_000)
    style_fingerprint: Optional[dict] = None
    intensity: float = Field(default=0.7, ge=0, le=1)


class MetricsRequest(StrictRequest):
    text: str = Field(min_length=1, max_length=2_000_000)


class EmbedRequest(StrictRequest):
    text: str = Field(min_length=1, max_length=2_000_000)


class AgentRunRequest(StrictRequest):
    request_id: Optional[Identifier] = None
    project_id: Identifier
    language: Literal["zh-CN", "en-US", "ja-JP"] = "zh-CN"
    task_type: str = Field(default="generate_chapter", min_length=1, max_length=100)
    user_prompt: str = Field(default="", max_length=200_000)
    chapter_num: Optional[ChapterNumber] = None
    outline_hint: Optional[str] = Field(default=None, max_length=200_000)
    style_profile: Optional[dict] = None
    llm_config: dict = Field(default_factory=dict)
    max_retries: int = Field(default=2, ge=0, le=2)
    min_quality_score: float = Field(default=0.7, ge=0.5, le=1)


class BatchAgentRunRequest(StrictRequest):
    """Request body for POST /agent/batch-run.

    Chapters are generated sequentially in the order given so that each
    chapter's summary and state update feed into the next runtime evidence pack.
    """
    request_id: Optional[Identifier] = None
    project_id: Identifier
    language: Literal["zh-CN", "en-US", "ja-JP"] = "zh-CN"
    chapter_nums: list[ChapterNumber] = Field(min_length=1, max_length=200)
    outline_hints: dict = Field(default_factory=dict)
    style_profile: Optional[dict] = None
    llm_config: dict = Field(default_factory=dict)
    max_retries: int = Field(default=0, ge=0, le=2)
    min_quality_score: float = Field(default=0.7, ge=0.5, le=1)

    @field_validator("chapter_nums")
    @classmethod
    def reject_duplicate_chapters(cls, chapter_nums: list[int]) -> list[int]:
        if len(chapter_nums) != len(set(chapter_nums)):
            raise ValueError("chapter_nums must not contain duplicates")
        return chapter_nums

    @model_validator(mode="after")
    def validate_outline_hints(self):
        valid_keys = {str(chapter_num) for chapter_num in self.chapter_nums}
        if len(self.outline_hints) > len(valid_keys):
            raise ValueError("outline_hints contains entries outside chapter_nums")
        for key, value in self.outline_hints.items():
            if str(key) not in valid_keys:
                raise ValueError(f"outline_hints contains unknown chapter: {key}")
            if not isinstance(value, str) or len(value) > 200_000:
                raise ValueError(f"outline hint for chapter {key} is invalid")
        return self


class BatchAgentAckRequest(StrictRequest):
    batch_id: Identifier
    project_id: Identifier
    chapter_num: ChapterNumber
    final_text: str = Field(min_length=1, max_length=5_000_000)
    chapter_summary: str = Field(min_length=1, max_length=200_000)


class AcceptedMemoryRefreshRequest(StrictRequest):
    project_id: Identifier
    chapter_num: ChapterNumber
    chapter_version: Annotated[int, Field(ge=1, le=1_000_000)]
    status: Literal["approved"]
    post_process_status: Literal["completed"]
    final_text: str = Field(min_length=1, max_length=5_000_000)
    chapter_summary: str = Field(min_length=1, max_length=200_000)
    # This is a transient, allow-listed subset of the DB-resolved writer
    # profile. It is used only while processing this request and is never
    # written to chapter/session/task records or returned to the frontend.
    llm_config: dict[str, Any] = Field(
        default_factory=dict,
        max_length=_TRANSIENT_MEMORY_LLM_CONFIG_MAX_FIELDS,
    )

    @field_validator("llm_config")
    @classmethod
    def validate_transient_memory_llm_config(cls, value: dict[str, Any]) -> dict[str, Any]:
        return _validate_transient_memory_llm_config(value)


class AcceptedMemoryInvalidationItem(StrictRequest):
    chapter_num: ChapterNumber
    chapter_version: Annotated[int, Field(ge=1, le=1_000_000)]


class AcceptedMemoryInvalidateRequest(StrictRequest):
    project_id: Identifier
    items: list[AcceptedMemoryInvalidationItem] = Field(min_length=1, max_length=1_000)
    llm_config: dict[str, Any] = Field(
        default_factory=dict,
        max_length=_TRANSIENT_MEMORY_LLM_CONFIG_MAX_FIELDS,
    )

    @model_validator(mode="after")
    def reject_duplicate_chapter_numbers(self):
        chapter_nums = [item.chapter_num for item in self.items]
        if len(chapter_nums) != len(set(chapter_nums)):
            raise ValueError("items must not contain duplicate chapter_num values")
        return self

    @field_validator("llm_config")
    @classmethod
    def validate_transient_memory_llm_config(cls, value: dict[str, Any]) -> dict[str, Any]:
        return _validate_transient_memory_llm_config(value)


class GraphUpsertRequest(StrictRequest):
    project_id: Identifier
    entity_type: Literal["Character", "Rule", "Foreshadowing", "Event"]
    entity_id: Identifier
    name: str = Field(min_length=1, max_length=500)
    properties: dict = Field(default_factory=dict)
    relations: list[dict] = Field(default_factory=list, max_length=1000)


_GRAPH_QUERY_ROOT = re.compile(
    r"""^\s*
    MATCH\s*
    \(\s*p\s*:\s*Project\s*\{\s*id\s*:\s*\$project_id\s*\}\s*\)
    (?:\s*-\s*\[[^\]\r\n]{0,200}\]\s*(?:->|<-|-)\s*\([^()\r\n]{0,500}\))*
    \s+RETURN\b""",
    re.IGNORECASE | re.DOTALL | re.VERBOSE,
)
_GRAPH_QUERY_FORBIDDEN = re.compile(
    r"\b(?:CREATE|MERGE|DELETE|DETACH|DROP|SET|REMOVE|CALL|LOAD\s+CSV|FOREACH|"
    r"UNION|USE|SHOW|GRANT|DENY|REVOKE|ALTER|START|STOP|TERMINATE|SCHEMA|DBMS|APOC|WITH)\b",
    re.IGNORECASE,
)
_GRAPH_QUERY_MATCH = re.compile(r"\bMATCH\b", re.IGNORECASE)


class GraphQueryRequest(StrictRequest):
    # The Go backend assigns this from /projects/:id. Direct callers must still
    # satisfy the same narrow, project-rooted read-query contract.
    project_id: Identifier
    cypher: str = Field(min_length=1, max_length=50_000)
    params: dict = Field(default_factory=dict)

    @field_validator("cypher")
    @classmethod
    def validate_project_scoped_read_query(cls, value: str) -> str:
        if ";" in value or "//" in value or "/*" in value or "*/" in value:
            raise ValueError("graph query comments and multiple statements are not allowed")
        if _GRAPH_QUERY_FORBIDDEN.search(value):
            raise ValueError("graph query contains an unsupported clause")
        if len(_GRAPH_QUERY_MATCH.findall(value)) != 1 or not _GRAPH_QUERY_ROOT.match(value):
            raise ValueError(
                "graph query must start at MATCH (p:Project {id: $project_id}) "
                "and return only that project's graph"
            )
        return value

    @field_validator("params")
    @classmethod
    def validate_params(cls, value: dict) -> dict:
        if len(value) > 64:
            raise ValueError("graph query supports at most 64 parameters")
        for key in value:
            if not isinstance(key, str) or not key.strip() or len(key.strip()) > 128:
                raise ValueError("graph query parameter names must be 1-128 characters")
        return value

    @model_validator(mode="after")
    def pin_project_parameter(self):
        self.params = {key: value for key, value in self.params.items() if key != "project_id"}
        self.params["project_id"] = self.project_id
        return self


class GraphContextRequest(StrictRequest):
    project_id: Identifier
    character_names: list[str] = Field(default_factory=list, max_length=80)
    chapter_before: int = Field(ge=1, le=1_000_000)
    limit: int = Field(default=40, ge=1, le=100)

    @field_validator("character_names")
    @classmethod
    def normalize_character_names(cls, names: list[str]) -> list[str]:
        unique: list[str] = []
        seen: set[str] = set()
        for name in names:
            value = str(name).strip()
            if not value or len(value) > 200 or value in seen:
                continue
            seen.add(value)
            unique.append(value)
        return unique


class VectorUpsertRequest(StrictRequest):
    project_id: Identifier
    collection: VectorCollection
    content: str = Field(min_length=1, max_length=2_000_000)
    metadata: dict = Field(default_factory=dict)
    point_id: Optional[str] = Field(default=None, max_length=128)


class VectorSearchRequest(StrictRequest):
    project_id: Identifier
    collection: Optional[VectorCollection] = None
    collections: Optional[list[VectorCollection]] = Field(default=None, max_length=5)
    query: str = Field(min_length=1, max_length=200_000)
    limit: int = Field(default=5, ge=1, le=100)
    top_k: Optional[int] = Field(default=None, ge=1, le=100)
    score_threshold: Optional[float] = Field(default=None, ge=0, le=1)
    chapter_before: Optional[ChapterNumber] = None
    index_revision: Optional[str] = Field(default=None, min_length=1, max_length=128)


class VectorRebuildRequest(StrictRequest):
    project_id: Identifier
    items: list[dict] = Field(default_factory=list, max_length=10_000)

    @field_validator("items")
    @classmethod
    def validate_items(cls, items: list[dict]) -> list[dict]:
        allowed_collections = {
            "chapter_summaries", "style_samples", "character_voices",
            "world_knowledge", "sensory_samples",
        }
        allowed_keys = {"collection", "content", "metadata", "id"}
        for index, item in enumerate(items):
            if not isinstance(item, dict) or set(item) - allowed_keys:
                raise ValueError(f"vector item {index} has unsupported fields")
            collection = item.get("collection", "world_knowledge")
            if collection not in allowed_collections:
                raise ValueError(f"vector item {index} has unsupported collection")
            content = item.get("content")
            if not isinstance(content, str) or not content.strip() or len(content) > 2_000_000:
                raise ValueError(f"vector item {index} has invalid content")
            metadata = item.get("metadata", {})
            if not isinstance(metadata, dict):
                raise ValueError(f"vector item {index} has invalid metadata")
            point_id = item.get("id")
            if point_id is not None and (not isinstance(point_id, str) or not point_id or len(point_id) > 128):
                raise ValueError(f"vector item {index} has invalid id")
        return items


class VectorDeleteBySourceRequest(StrictRequest):
    project_id: Identifier
    source_id: Identifier


class VectorDeleteBySourcesRequest(StrictRequest):
    project_id: Identifier
    source_ids: list[Identifier] = Field(min_length=1, max_length=1000)
    keep_source_revisions: dict[Identifier, str] = Field(default_factory=dict, max_length=1000)
    delete_source_revisions: dict[Identifier, str] = Field(default_factory=dict, max_length=1000)

    @field_validator("keep_source_revisions", "delete_source_revisions")
    @classmethod
    def validate_source_revisions(cls, value: dict[str, str]) -> dict[str, str]:
        if any(not revision.strip() or len(revision) > 128 for revision in value.values()):
            raise ValueError("source revision values must be 1-128 characters")
        return value

    @model_validator(mode="after")
    def validate_revision_policy(self):
        selected = set(self.source_ids)
        keep = set(self.keep_source_revisions)
        delete = set(self.delete_source_revisions)
        if not keep.issubset(selected) or not delete.issubset(selected):
            raise ValueError("revision policy contains an unselected source")
        if keep & delete:
            raise ValueError("a source cannot be both kept and deleted")
        return self


class ProjectDeleteRequest(StrictRequest):
    project_id: Identifier


class VectorDeleteProjectRequest(ProjectDeleteRequest):
    keep_source_revision: Optional[str] = Field(default=None, min_length=1, max_length=128)
    delete_source_revision: Optional[str] = Field(default=None, min_length=1, max_length=128)
    keep_index_revision: Optional[str] = Field(default=None, min_length=1, max_length=128)
    delete_index_revision: Optional[str] = Field(default=None, min_length=1, max_length=128)

    @model_validator(mode="after")
    def validate_revision_policy(self):
        keep = [value for value in (self.keep_source_revision, self.keep_index_revision) if value]
        delete = [value for value in (self.delete_source_revision, self.delete_index_revision) if value]
        if len(keep) > 1 or len(delete) > 1 or (keep and delete):
            raise ValueError("project cleanup accepts one keep or delete revision policy")
        return self


class AuditChapterRequest(StrictRequest):
    chapter_id: Identifier
    chapter_version: int = Field(default=1, ge=1)
    project_id: Identifier
    chapter_text: str = Field(min_length=1, max_length=2_000_000)
    chapter_num: ChapterNumber = 1
    context: dict = Field(default_factory=dict)
    llm_config: dict = Field(default_factory=dict)


class AntiDetectCalibrationSceneBeat(StrictRequest):
    instruction: str = Field(min_length=1, max_length=1_000)
    minimum_compact_chars: int = Field(ge=20, le=2_000_000)
    target_compact_chars: int = Field(ge=20, le=2_000_000)
    maximum_compact_chars: int = Field(ge=20, le=2_000_000)

    @model_validator(mode="after")
    def validate_compact_range(self):
        if self.minimum_compact_chars > self.target_compact_chars:
            raise ValueError("scene beat target_compact_chars is below minimum_compact_chars")
        if self.target_compact_chars > self.maximum_compact_chars:
            raise ValueError("scene beat target_compact_chars exceeds maximum_compact_chars")
        return self


class AntiDetectCalibrationSegment(StrictRequest):
    start_char_inclusive: int = Field(ge=0, le=2_000_000)
    end_char_exclusive: int = Field(gt=0, le=2_000_000)
    classification: Literal["suspected_ai", "ai"]
    minimum_compact_chars: int = Field(default=0, ge=0, le=2_000_000)
    target_compact_chars: int = Field(default=0, ge=0, le=2_000_000)
    maximum_compact_chars: int = Field(default=0, ge=0, le=2_000_000)
    scene_beats: list[AntiDetectCalibrationSceneBeat] = Field(
        default_factory=list, max_length=12,
    )


class AntiDetectRequest(StrictRequest):
    model_config = ConfigDict(extra="forbid", str_strip_whitespace=False)

    chapter_id: Identifier
    text: str = Field(min_length=1, max_length=2_000_000)
    intensity: Literal["low", "medium", "high"] = "medium"
    style_guide: str = Field(default="", max_length=100_000)
    story_contract: str = Field(default="", max_length=200_000)
    continuity_context: str = Field(default="", max_length=100_000)
    calibration_feedback: str = Field(default="", max_length=100_000)
    target_chars_min: int = Field(default=0, ge=0, le=2_000_000)
    target_chars_max: int = Field(default=0, ge=0, le=2_000_000)
    target_chars_goal: int = Field(default=0, ge=0, le=2_000_000)
    calibration_segments: list[AntiDetectCalibrationSegment] = Field(
        default_factory=list, max_length=20,
    )
    calibration_forbidden_phrases: list[str] = Field(
        default_factory=list, max_length=100,
    )
    contract_verification_mode: Literal["required", "deferred"] = "required"
    return_best_effort: bool = False
    anti_ai_wordlist: list[str] = Field(default_factory=list, max_length=5000)
    banned_patterns: list[str] = Field(default_factory=list, max_length=1000)
    llm_config: dict = Field(default_factory=dict)

    @field_validator("text")
    @classmethod
    def preserve_non_empty_source_text(cls, value: str) -> str:
        if not value.strip():
            raise ValueError("anti-detect source text must not be blank")
        return value

    @field_validator("calibration_forbidden_phrases")
    @classmethod
    def normalize_calibration_forbidden_phrases(cls, value: list[str]) -> list[str]:
        normalized: list[str] = []
        seen: set[str] = set()
        for item in value:
            phrase = item.strip()
            if not phrase or len(phrase) > 80:
                raise ValueError(
                    "calibration_forbidden_phrases items must contain 1-80 characters"
                )
            if phrase in seen:
                continue
            seen.add(phrase)
            normalized.append(phrase)
        return normalized

    @model_validator(mode="after")
    def validate_calibration_segments(self):
        if self.contract_verification_mode == "deferred" and not self.calibration_segments:
            raise ValueError("deferred contract verification requires calibration_segments")
        previous_end = 0
        for segment in self.calibration_segments:
            if segment.end_char_exclusive <= segment.start_char_inclusive:
                raise ValueError("calibration segment must have a positive range")
            if segment.end_char_exclusive > len(self.text):
                raise ValueError("calibration segment exceeds source text")
            if segment.start_char_inclusive < previous_end:
                raise ValueError("calibration segments must be sorted and non-overlapping")
            if (
                segment.minimum_compact_chars > 0
                and segment.maximum_compact_chars > 0
                and segment.minimum_compact_chars > segment.maximum_compact_chars
            ):
                raise ValueError(
                    "calibration segment minimum_compact_chars exceeds maximum_compact_chars"
                )
            if (
                segment.target_compact_chars > 0
                and segment.minimum_compact_chars > 0
                and segment.target_compact_chars < segment.minimum_compact_chars
            ):
                raise ValueError(
                    "calibration segment target_compact_chars is below minimum_compact_chars"
                )
            if (
                segment.target_compact_chars > 0
                and segment.maximum_compact_chars > 0
                and segment.target_compact_chars > segment.maximum_compact_chars
            ):
                raise ValueError(
                    "calibration segment target_compact_chars exceeds maximum_compact_chars"
                )
            if segment.scene_beats:
                beat_minimum = sum(
                    beat.minimum_compact_chars for beat in segment.scene_beats
                )
                beat_target = sum(
                    beat.target_compact_chars for beat in segment.scene_beats
                )
                beat_maximum = sum(
                    beat.maximum_compact_chars for beat in segment.scene_beats
                )
                if (
                    segment.minimum_compact_chars > 0
                    and beat_maximum < segment.minimum_compact_chars
                ):
                    raise ValueError("scene beat maxima cannot reach segment minimum_compact_chars")
                if (
                    segment.maximum_compact_chars > 0
                    and beat_minimum > segment.maximum_compact_chars
                ):
                    raise ValueError("scene beat minima exceed segment maximum_compact_chars")
                if (
                    segment.minimum_compact_chars > 0
                    and beat_target < segment.minimum_compact_chars
                ) or (
                    segment.maximum_compact_chars > 0
                    and beat_target > segment.maximum_compact_chars
                ):
                    raise ValueError("scene beat targets fall outside segment compact range")
            previous_end = segment.end_char_exclusive
        return self


class CreativeBriefRequest(StrictRequest):
    brief_text: str = Field(min_length=1, max_length=200_000)
    genre: str = Field(default="现代都市", max_length=100)
    llm_config: dict = Field(default_factory=dict)


class ImportChaptersRequest(StrictRequest):
    project_id: Identifier
    import_id: Identifier
    source_text: str = Field(min_length=1, max_length=20_000_000)
    split_pattern: str = Field(default=r"第.{1,4}[章节回]", min_length=1, max_length=500)
    fanfic_mode: Optional[Literal["canon", "au", "ooc", "cp"]] = None
    llm_config: dict = Field(default_factory=dict)


class NarrativeReviseRequest(StrictRequest):
    chapter_id: Identifier
    chapter_text: str = Field(min_length=1, max_length=2_000_000)
    failing_dimensions: list[str] = Field(default_factory=list, max_length=100)
    top_issues: list[str] = Field(default_factory=list, max_length=500)
    llm_config: dict = Field(default_factory=dict)
