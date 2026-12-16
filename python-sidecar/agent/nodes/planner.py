"""
Planner Node — decomposes the user task into concrete, ordered plan_steps.
Uses the LLM to produce a JSON list of steps.
"""
from __future__ import annotations

import json
import logging
import os
from typing import Any

from json_repair import repair_json
from agent.state import AgentState, PlanStep
from agent.language import normalize_language, writing_language_instruction
from llm_utils import invoke_text_sync

logger = logging.getLogger(__name__)

_PLAN_SYSTEM = """你是一位专业的 AI 小说生成规划师。
用户会给你一个写作任务，请将其分解为 3-6 个具体、可执行的步骤。

返回严格的 JSON 数组，格式为：
[
  {"step": 1, "description": "具体步骤描述", "status": "pending"},
  ...
]
不要输出其他内容。"""


def _plan_system(language: str) -> str:
    return writing_language_instruction(language) + "\n\n" + _PLAN_SYSTEM


def planner_node(state: AgentState) -> dict[str, Any]:
    """Decompose the writing task into plan_steps.
    
    Writer interactions use deterministic plans. Planning them with another
    LLM call only adds latency and can pollute the answer with an unrelated
    interpretation of the user's request.
    """
    task_type = state.get("task_type", "generate_chapter")
    language = state.get("language", "zh-CN")

    if task_type in {"generate_chapter", "chapter_continue_inline", "chapter_context_chat"}:
        steps = _default_plan(task_type, language)
        logger.info("Plan created (deterministic): %d steps for task=%s", len(steps), task_type)
        return {
            "plan_steps": steps,
            "current_step": 0,
            "retry_count": 0,
            "max_retries": state.get("max_retries", 2),
            "min_quality_score": state.get("min_quality_score", 0.7),
            "done": False,
        }

    # For other task types, use LLM planning
    user_prompt = state.get("user_prompt", "")
    chapter_num = state.get("chapter_num")
    outline_hint = state.get("outline_hint", "")

    llm_cfg = dict(state.get("llm_config", {}))
    llm_cfg.setdefault("temperature", 0.3)
    llm_cfg.setdefault("max_tokens", 512)

    task_desc = f"任务类型: {task_type}\n用户提示: {user_prompt}"
    if chapter_num is not None:
        task_desc += f"\n目标章节: 第 {chapter_num} 章"
    if outline_hint:
        task_desc += f"\n章节梗概: {outline_hint}"

    try:
        raw, _ = invoke_text_sync(
            task_desc,
            llm_cfg,
            system_prompt=_plan_system(language),
            session_id=llm_cfg.get("session_id") or None,
            task_name=f"planner:{task_type}",
            extra_metadata={
                "project_id": state.get("project_id") or "",
                "task_type": task_type,
                "chapter_num": chapter_num or "",
            },
            use_session_history=False,
        )
        raw = raw.strip()
        # strip markdown code blocks if present
        if raw.startswith("```"):
            raw = raw.split("```")[1]
            if raw.startswith("json"):
                raw = raw[4:]
        parsed = repair_json(raw)
        if not isinstance(parsed, list):
            logger.warning(
                "Planner: LLM response is not a JSON array after repair, falling back "
                "| task=%s | raw_length=%d", task_type, len(raw)
            )
            steps = _default_plan(task_type, language)
        else:
            steps = parsed
    except Exception as exc:
        logger.warning("Planner LLM failed, using default plan: %s", type(exc).__name__)
        steps = _default_plan(task_type, language)

    logger.info("Plan created: %d steps for task=%s", len(steps), task_type)
    return {
        "plan_steps": steps,
        "current_step": 0,
        "retry_count": 0,
        "max_retries": state.get("max_retries", 2),
        "min_quality_score": state.get("min_quality_score", 0.7),
        "done": False,
    }


def _default_plan(task_type: str, language: str = "zh-CN") -> list[PlanStep]:
    normalized = normalize_language(language)
    if normalized == "en-US":
        labels = {
            "recall": "Recall durable facts and immediate continuity",
            "retrieve": "Retrieve world rules, characters, summaries, and style evidence",
            "assemble": "Assemble the runtime evidence pack and scene constraints",
            "draft": "Draft the chapter from the scene contract",
            "memory": "Persist the summary, state, and vector index",
            "quality": "Audit quality and AI fingerprints",
            "cursor": "Assemble the current cursor context",
            "continue": "Generate and check an insertable continuation",
            "question": "Retrieve chapter and project evidence",
            "answer": "Answer the editorial question from evidence",
            "boundary": "Check factual boundaries and unsupported claims",
            "analyze": "Analyze the content",
            "output": "Generate the output",
        }
    elif normalized == "ja-JP":
        labels = {
            "recall": "長期事実と直前の連続性を想起する",
            "retrieve": "世界規則、人物、要約、文体証拠を検索する",
            "assemble": "実行時証拠パックと場面制約を組み立てる",
            "draft": "場面契約に沿って章の草稿を書く",
            "memory": "要約、状態、ベクトル索引を保存する",
            "quality": "品質とAI特有のパターンを監査する",
            "cursor": "現在のカーソル文脈を組み立てる",
            "continue": "挿入可能な続きの文章を生成して確認する",
            "question": "現在の章とプロジェクト証拠を検索する",
            "answer": "証拠に基づいて編集上の質問に答える",
            "boundary": "事実境界と根拠のない主張を確認する",
            "analyze": "内容を分析する",
            "output": "出力を生成する",
        }
    else:
        labels = {
            "recall": "召回长期事实与即时承接",
            "retrieve": "检索世界规则、角色、摘要和风格证据",
            "assemble": "组装运行时证据包与场景约束",
            "draft": "按场景卡生成章节草稿",
            "memory": "沉淀摘要、状态和向量索引",
            "quality": "质量与AI指纹审计",
            "cursor": "组装当前光标上下文",
            "continue": "生成并检查可插入续写",
            "question": "检索当前章节与项目证据",
            "answer": "依据证据回答编辑问题",
            "boundary": "检查回答边界与事实性",
            "analyze": "分析内容",
            "output": "生成输出",
        }
    if task_type == "generate_chapter":
        return [
            PlanStep(step=1, description=labels["recall"], status="pending"),
            PlanStep(step=2, description=labels["retrieve"], status="pending"),
            PlanStep(step=3, description=labels["assemble"], status="pending"),
            PlanStep(step=4, description=labels["draft"], status="pending"),
            PlanStep(step=5, description=labels["memory"], status="pending"),
            PlanStep(step=6, description=labels["quality"], status="pending"),
        ]
    if task_type == "chapter_continue_inline":
        return [
            PlanStep(step=1, description=labels["recall"], status="pending"),
            PlanStep(step=2, description=labels["cursor"], status="pending"),
            PlanStep(step=3, description=labels["continue"], status="pending"),
        ]
    if task_type == "chapter_context_chat":
        return [
            PlanStep(step=1, description=labels["question"], status="pending"),
            PlanStep(step=2, description=labels["answer"], status="pending"),
            PlanStep(step=3, description=labels["boundary"], status="pending"),
        ]
    return [
        PlanStep(step=1, description=labels["analyze"], status="pending"),
        PlanStep(step=2, description=labels["output"], status="pending"),
        PlanStep(step=3, description=labels["quality"], status="pending"),
    ]
