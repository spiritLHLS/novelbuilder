"""Task-scoped output budgets and ephemeral prompt contracts for LLM calls."""
from __future__ import annotations

from typing import Any


RUNTIME_TOKEN_BUDGET_MARKER = "【本次调用 Token 预算】"
PROJECT_TASK_POLICIES_KEY = "generation_task_policies"
STRUCTURED_TIMEOUT_SECONDS_KEY = "structured_timeout_seconds"
CONTEXT_INPUT_TOKEN_RESERVE = 1_024
# This is internal routing state, not a provider parameter.  Retry callers set
# it after an incomplete response so the next policy resolution can only shrink
# the final completion ceiling.
RETRY_TOKEN_LIMIT_CAP_KEY = "_retry_max_tokens_cap"

_STRUCTURED_TIMEOUT_POLICY_TASKS = frozenset({
    "agent_review",
    "blueprint_context_map",
    "blueprint_context_reduce",
    "blueprint_hierarchy_validation",
    "chapter_import_reverse_engineer",
    "foreshadowing_assignment",
    "foreshadowing_extraction",
    "impact_analysis",
    "independent_evaluation",
    "long_term_review",
    "prompt_rule_optimize",
    "propagation_patch",
    "radar_scan",
    "reference_deep_analysis",
    "review_chain",
    "state_settlement",
})


def _structured_timeout_seconds(cfg: dict[str, Any]) -> int:
    try:
        seconds = int(cfg.get(STRUCTURED_TIMEOUT_SECONDS_KEY, 0) or 0)
    except (TypeError, ValueError):
        return 0
    return seconds if 30 <= seconds <= 1_800 else 0


def _uses_structured_timeout(task_name: str) -> bool:
    return _project_policy_task(task_name) in _STRUCTURED_TIMEOUT_POLICY_TASKS


def _provider_supported_reasoning_effort(cfg: dict[str, Any], effort: str) -> str:
    normalized = str(effort or "").strip().lower()
    model = str(cfg.get("model") or "").strip().lower()
    if ("mimo-v2.5-pro" in model or "deepseek-v4-pro" in model) and normalized in {"xhigh", "max"}:
        return "high"
    return normalized


def _project_policy_task(task_name: str) -> str:
    task = str(task_name or "").strip().lower()
    direct = {
        "audit_chapter": "review_chain",
        "anti_detect_rewrite": "chapter_fingerprint_revision",
        "narrative_revise": "chapter_style_revision",
        "creative_brief": "prompt_rule_optimize",
        "import_chapters_reverse_engineer": "chapter_import_reverse_engineer",
        "reference_deep_analysis": "reference_deep_analysis",
        "reference_deep_analysis_chunk": "reference_deep_analysis",
        "agent_generate_accepted_summary": "summarization",
    }
    if task in direct:
        return direct[task]
    if task.startswith("planner:"):
        task = task.split(":", 1)[1]
    elif task.startswith("agent_"):
        task = task.removeprefix("agent_")
    aliases = {
        "generate_chapter": "chapter_generation",
        "chapter_continue_inline": "chapter_segment_generation",
        "chapter_context_chat": "agent_review",
        "review_chapter": "agent_review",
        "consistency_check": "agent_review",
        "world_build": "blueprint_architecture_world",
        "character_develop": "blueprint_architecture_characters",
        "outline_expand": "chapter_outline_generation",
        "summarize": "summarization",
    }
    return aliases.get(task, task)


def _project_task_policy(cfg: dict[str, Any], task_name: str | None) -> dict[str, Any]:
    policies = cfg.get(PROJECT_TASK_POLICIES_KEY)
    if not isinstance(policies, dict):
        return {}
    policy = policies.get(_project_policy_task(str(task_name or "")))
    return policy if isinstance(policy, dict) else {}


def _retry_token_limit_cap(cfg: dict[str, Any]) -> int:
    try:
        cap = int(cfg.get(RETRY_TOKEN_LIMIT_CAP_KEY, 0) or 0)
    except (TypeError, ValueError):
        return 0
    return max(0, cap)


def with_effective_task_token_limit(
    cfg: dict[str, Any],
    task_name: str | None,
) -> dict[str, Any]:
    resolved = dict(cfg or {})
    if "max_tokens" in resolved:
        try:
            if int(resolved.get("max_tokens") or 0) <= 0:
                resolved["omit_max_tokens"] = True
        except (TypeError, ValueError):
            pass
    try:
        configured = int(resolved.get("max_tokens", 4096) or 4096)
    except (TypeError, ValueError):
        configured = 4096

    task = str(task_name or "").strip().lower()
    if not task:
        return resolved
    # This setting controls only bounded structured contracts. Long prose keeps
    # its provider/profile deadline so a project-level JSON timeout cannot turn
    # chapter generation into a shorter or longer-running call.
    timeout_seconds = _structured_timeout_seconds(resolved)
    if timeout_seconds and _uses_structured_timeout(task):
        resolved["timeout"] = timeout_seconds
    policy = _project_task_policy(resolved, task)
    try:
        override_tokens = int(policy.get("max_tokens", 0) or 0)
    except (TypeError, ValueError):
        override_tokens = 0
    if override_tokens > 0:
        resolved["max_tokens"] = override_tokens
        resolved["omit_max_tokens"] = False
    elif "max_tokens" in policy:
        # A zero project policy is provider-native automatic mode, not a request
        # to retain a hidden task default.
        resolved["omit_max_tokens"] = True
    elif not resolved.get("omit_max_tokens", False):
        if task.startswith("planner:"):
            cap = 1024
        elif task == "agent_generate_accepted_summary":
            cap = 2048
        elif task.startswith("reference_deep_analysis"):
            cap = 16_384
        elif task.startswith("agent_"):
            cap = 8192
        elif any(
            marker in task
            for marker in (
                "analysis", "audit", "brief", "import", "review",
                "rewrite", "revise", "summary",
            )
        ):
            cap = 8192
        else:
            cap = 16_384
        resolved["max_tokens"] = min(configured, cap)

    if not resolved.get("omit_max_tokens", False):
        try:
            context_window = int(resolved.get("context_window", 0) or 0)
            effective_tokens = int(resolved.get("max_tokens", configured) or configured)
        except (TypeError, ValueError):
            context_window = 0
            effective_tokens = configured
        if context_window > CONTEXT_INPUT_TOKEN_RESERVE:
            resolved["max_tokens"] = min(
                effective_tokens,
                context_window - CONTEXT_INPUT_TOKEN_RESERVE,
            )

        retry_cap = _retry_token_limit_cap(resolved)
        if retry_cap > 0:
            # Project policies and context windows establish the authoritative
            # limit first. A retry cap is deliberately one-way: it must never
            # restore a larger profile or project-policy budget.
            resolved["max_tokens"] = min(int(resolved["max_tokens"]), retry_cap)

    effort = str(policy.get("reasoning_effort") or "").strip().lower()
    if effort == "none":
        resolved["reasoning_effort"] = ""
        resolved["reasoning_disabled"] = True
    elif effort in {"low", "medium", "high", "xhigh", "max"}:
        resolved["reasoning_effort"] = _provider_supported_reasoning_effort(resolved, effort)
        resolved["reasoning_disabled"] = False
    elif effort == "auto":
        resolved["reasoning_effort"] = ""
        resolved["reasoning_disabled"] = False
    elif resolved.get("reasoning_disabled") is not True:
        resolved["reasoning_effort"] = _provider_supported_reasoning_effort(
            resolved, str(resolved.get("reasoning_effort") or "")
        )
    return resolved


def with_reduced_retry_token_limit(
    cfg: dict[str, Any],
    task_name: str | None,
    *,
    ratio: float = 0.75,
) -> dict[str, Any]:
    """Return config with a retry-only cap below its resolved task budget.

    The cap is evaluated after project-policy and context-window resolution on
    every invocation. This prevents a raw profile value from undoing a retry
    reduction when ``with_effective_task_token_limit`` runs again.
    """
    resolved = with_effective_task_token_limit(dict(cfg or {}), task_name)
    if resolved.get("omit_max_tokens", False):
        return dict(cfg or {})
    try:
        effective_tokens = int(resolved.get("max_tokens", 0) or 0)
    except (TypeError, ValueError):
        effective_tokens = 0
    if effective_tokens <= 1:
        return dict(cfg or {})

    # Retain the configured small-budget behavior. A retry must never raise a
    # user-selected or policy-selected ceiling merely to satisfy a floor.
    normalized_ratio = min(0.99, max(0.01, float(ratio)))
    reduced_cap = max(1, int(effective_tokens * normalized_ratio))
    existing_cap = _retry_token_limit_cap(cfg)
    if existing_cap > 0:
        reduced_cap = min(reduced_cap, existing_cap)

    retry_cfg = dict(cfg or {})
    retry_cfg[RETRY_TOKEN_LIMIT_CAP_KEY] = reduced_cap
    return retry_cfg


def runtime_reasoning_token_budget(max_tokens: int, effort: str) -> int:
    if max_tokens <= 1:
        return 0
    # This is a planning estimate for the prompt contract, not provider-side
    # enforcement. Keep disabled reasoning at zero and reserve progressively more
    # of the shared completion ceiling for the two extended reasoning levels.
    percentages = {
        "none": 0,
        "low": 25,
        "medium": 40,
        "high": 50,
        "xhigh": 60,
        "max": 70,
    }
    percent = percentages.get(str(effort or "").strip().lower(), 40)
    if percent == 0:
        return 0
    return min(max_tokens - 1, max(1, max_tokens * percent // 100))


def runtime_token_budget_contract(
    cfg: dict[str, Any],
    task_name: str | None,
    system_prompt: str,
) -> str:
    max_tokens = int(cfg.get("max_tokens", 4096) or 4096)
    effort = "none" if cfg.get("reasoning_disabled") is True else str(cfg.get("reasoning_effort") or "")
    reasoning_tokens = runtime_reasoning_token_budget(max_tokens, effort)
    visible_tokens = max_tokens - reasoning_tokens
    task = str(task_name or "").strip().lower()
    system_lower = str(system_prompt or "").lower()

    structured = "json" in system_lower or any(
        marker in task
        for marker in (
            "analysis", "audit", "brief", "import", "planner",
            "review", "summary",
        )
    )
    prose = any(
        marker in task
        for marker in (
            "generate_chapter", "chapter_continue", "chapter_context_chat",
            "rewrite", "revise",
        )
    )
    if structured:
        format_rule = (
            "可见 token 只是完整结构的容量预留，不是篇幅目标。临近上限时停止次要展开，"
            "优先提交满足字段合同、闭合且可解析的 JSON；不得留下未闭合字符串、数组、对象或半条记录。"
        )
    elif prose:
        format_rule = (
            "正文长度以业务提示中的字数范围为准；可见 token 只是容量预留，不能据此扩写、注水或越过当前任务边界。"
            "临近上限时必须在完整句和当前场景边界收束，不能留下半句。"
        )
    else:
        format_rule = (
            "可见 token 只是容量预留，不是篇幅目标。临近上限时停止次要展开，"
            "优先提交完整、可直接使用的最终结果，不能留下半句或未闭合结构。"
        )

    return (
        f"{RUNTIME_TOKEN_BUDGET_MARKER}\n"
        f"- API completion 硬上限：{max_tokens} tokens；若模型把隐藏推理计入 completion，"
        "则隐藏推理与可见结果共同占用此上限。\n"
        f"- 耗时规划：隐藏推理最多按约 {reasoning_tokens} tokens 安排，并至少为可见最终结果预留约 "
        f"{visible_tokens} tokens。无法精确计数时，在形成可执行结论后立即转入最终结果。\n"
        "- 此预算是上限而不是必须用满的目标；完成当前业务合同后立即停止，不得为消耗预算而增加解释、"
        "描写、字段或重复内容。\n"
        f"- 不输出思考过程、token 统计或预算说明。{format_rule}"
    )


def should_add_runtime_token_budget(
    cfg: dict[str, Any], task_name: str | None,
) -> bool:
    if cfg.get("omit_max_tokens", False):
        return False
    task = str(task_name or "").strip().lower()
    if not task:
        return False
    # Prose already has a word-count and scene contract. A token estimate is a
    # competing length signal, while provider-default reasoning has no known
    # hidden-token ratio worth placing in a prompt. The API limit can still be
    # sent as a transport guardrail without adding either instruction.
    if any(
        marker in task
        for marker in (
            "generate_chapter", "chapter_continue", "chapter_context_chat",
            "rewrite", "revise",
        )
    ):
        return False
    if cfg.get("reasoning_disabled") is True:
        return True
    return bool(str(cfg.get("reasoning_effort") or "").strip())
