"""LangGraph node orchestration for canonical chapter memory."""
from __future__ import annotations

import asyncio
import logging
from typing import Any, Awaitable, Callable

from agent.state import AgentState, GraphEntity

logger = logging.getLogger(__name__)

LoadChapterMemory = Callable[[str, int, int], dict[str, Any]]
RecallLongTerm = Callable[..., Awaitable[list[GraphEntity]]]
GenerateSummary = Callable[[str, dict[str, Any]], Awaitable[str]]


async def recall_memory(
    state: AgentState,
    *,
    load_chapter_memory: LoadChapterMemory,
    recall_long_term: RecallLongTerm,
) -> dict[str, Any]:
    """Load canonical relational continuity and project-partitioned graph facts."""
    project_id = state["project_id"]
    query = state.get("user_prompt", "") + " " + state.get("outline_hint", "")
    llm_cfg = state.get("llm_config", {})

    chapter_num = int(state.get("chapter_num") or 0)
    try:
        context_window = int(llm_cfg.get("context_window") or 0)
    except (TypeError, ValueError):
        context_window = 0
    memory_limit = min(30, max(12, context_window // 32_768)) if context_window else 12
    database_memory, graph_memory = await asyncio.gather(
        asyncio.to_thread(load_chapter_memory, project_id, chapter_num, memory_limit),
        recall_long_term(project_id, query, limit=memory_limit, llm_cfg=llm_cfg),
    )

    def dedupe_text(items: list[str], limit: int) -> list[str]:
        selected: list[str] = []
        seen: set[str] = set()
        for item in items:
            clean = str(item or "").strip()
            if not clean or clean in seen:
                continue
            seen.add(clean)
            selected.append(clean)
        return selected[-limit:]

    short_term = dedupe_text(
        list(database_memory.get("paragraphs", []))
        + list(state.get("runtime_short_term", [])),
        5,
    )

    database_entities = [
        GraphEntity(
            id=f"chapter-summary:{item['chapter_num']}",
            name=f"第{item['chapter_num']}章事实摘要",
            entity_type="ChapterSummary",
            properties={"fact": item["summary"], "chapter_num": item["chapter_num"]},
            relations=[],
        )
        for item in (
            list(database_memory.get("summaries", []))
            + list(state.get("runtime_summaries", []))
        )
        if item.get("summary")
    ]
    long_term: list[GraphEntity] = []
    seen_facts: set[str] = set()
    for entity in database_entities + list(graph_memory):
        fact = str(entity.get("properties", {}).get("fact", "")).strip()
        if not fact or fact in seen_facts:
            continue
        seen_facts.add(fact)
        long_term.append(entity)
    long_term = long_term[-min(40, memory_limit + 10):]

    logger.info(
        "Memory recalled: stm=%d paragraphs, ltm=%d entities",
        len(short_term),
        len(long_term),
    )
    return {
        "short_term_paragraphs": short_term,
        "long_term_facts": long_term,
    }


async def update_memory(
    state: AgentState,
    *,
    generate_summary: GenerateSummary,
) -> dict[str, Any]:
    """Build the accepted summary without mutating optional global memory."""
    summary = state.get("chapter_summary", "")
    if state.get("task_type", "generate_chapter") != "generate_chapter":
        return {"chapter_summary": summary}

    draft = state.get("final_text") or state.get("draft", "")
    llm_cfg = state.get("llm_config", {})
    if draft and not summary:
        summary = await generate_summary(draft, llm_cfg)

    # The Go backend persists and approves the chapter before optional memory
    # receives a post-commit refresh. Batch generation carries accepted facts
    # explicitly in runtime fields until that commit occurs.
    return {"chapter_summary": summary}
