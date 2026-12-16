"""Bounded whole-chapter rewrite helpers shared by audit routes.

The route module owns provider configuration and error translation. This module
only preserves chunk boundaries and validates model output, keeping rewrite
behavior independently testable without coupling it to FastAPI.
"""
from __future__ import annotations

import re
from bisect import bisect_right
from collections.abc import Awaitable, Callable
from typing import Any

from llm_provider_error import LLMSemanticOutputError


MAX_REWRITE_CHUNKS = 64


class RewriteInputLimitError(ValueError):
    """The source must be split before a bounded rewrite can process it."""


def split_rewrite_chunks(text: str, max_chars: int) -> list[str]:
    """Split without dropping bytes, preferring paragraph and sentence boundaries."""
    if not text:
        return []
    max_chars = max(500, max_chars)
    boundaries = [
        match.end()
        for match in re.finditer(r"\n\s*\n|[。！？!?](?:[”’\"])?", text)
    ]
    chunks: list[str] = []
    start = 0
    while start < len(text):
        hard_end = min(len(text), start + max_chars)
        end = hard_end
        if hard_end < len(text):
            boundary_index = bisect_right(boundaries, hard_end) - 1
            if boundary_index >= 0 and boundaries[boundary_index] > start + max_chars // 3:
                end = boundaries[boundary_index]
        if end <= start:
            end = hard_end
        chunks.append(text[start:end])
        start = end
    return chunks


def rewrite_core_and_whitespace(chunk: str) -> tuple[str, str, str]:
    leading_match = re.match(r"\s*", chunk)
    trailing_match = re.search(r"\s*$", chunk)
    leading = leading_match.group(0) if leading_match else ""
    trailing = trailing_match.group(0) if trailing_match else ""
    core_end = len(chunk) - len(trailing) if trailing else len(chunk)
    if core_end < len(leading):
        return chunk, "", ""
    return leading, chunk[len(leading):core_end], trailing


def validate_rewrite_chunk(original: str, rewritten: str, chunk_index: int) -> None:
    source_size = len(re.sub(r"\s+", "", original))
    result_size = len(re.sub(r"\s+", "", rewritten))
    if not rewritten.strip():
        raise LLMSemanticOutputError(f"rewrite chunk {chunk_index} is empty")
    if source_size >= 400 and result_size < max(120, int(source_size * 0.35)):
        raise LLMSemanticOutputError(
            f"rewrite chunk {chunk_index} appears truncated: {result_size} chars for {source_size} source chars"
        )
    if result_size > source_size * 3 + 2_000:
        raise LLMSemanticOutputError(
            f"rewrite chunk {chunk_index} expanded unexpectedly: {result_size} chars for {source_size} source chars"
        )


async def rewrite_complete_text(
    text: str,
    llm_cfg: dict[str, Any],
    *,
    chunk_chars: int,
    system_prompt: str,
    task_name: str,
    instruction: str,
    metadata: dict[str, Any],
    invoke_text: Callable[..., Awaitable[tuple[str, dict[str, Any]]]],
    repair_json: Callable[[str], Any],
) -> tuple[str, list[str]]:
    chunks = split_rewrite_chunks(text, chunk_chars)
    if len(chunks) > MAX_REWRITE_CHUNKS:
        raise RewriteInputLimitError(
            f"chapter requires {len(chunks)} rewrite chunks; limit is {MAX_REWRITE_CHUNKS}. "
            "Split the source into smaller chapters before rewriting."
        )

    rewritten_chunks: list[str] = []
    changes: list[str] = []
    for index, chunk in enumerate(chunks):
        leading, core, trailing = rewrite_core_and_whitespace(chunk)
        if not core:
            rewritten_chunks.append(chunk)
            continue
        previous_tail = chunks[index - 1].strip()[-240:] if index > 0 else "（无）"
        next_head = chunks[index + 1].strip()[:240] if index + 1 < len(chunks) else "（无）"
        chunk_number = index + 1
        prompt = (
            f"{instruction}\n\n"
            f"这是整章的第 {chunk_number}/{len(chunks)} 个片段。只改写【目标片段】，"
            "相邻上下文仅用于保持称谓、动作和语气衔接，不得复制到输出。\n"
            f"【上文尾部，仅供衔接】\n{previous_tail}\n"
            f"【下文开头，仅供衔接】\n{next_head}\n"
            f"【目标片段】\n{core}"
        )
        chunk_metadata = dict(metadata)
        chunk_metadata.update({"chunk_index": chunk_number, "chunk_count": len(chunks)})
        raw, _ = await invoke_text(
            prompt,
            llm_cfg,
            system_prompt=system_prompt,
            session_id=llm_cfg.get("session_id") or None,
            task_name=task_name,
            extra_metadata=chunk_metadata,
            use_session_history=False,
        )
        data = repair_json(raw.strip())
        if not isinstance(data, dict):
            raise LLMSemanticOutputError(f"rewrite chunk {chunk_number} returned no JSON object")
        candidate = data.get("rewritten_text")
        if not isinstance(candidate, str):
            raise LLMSemanticOutputError(f"rewrite chunk {chunk_number} lacks rewritten_text")
        candidate = candidate.strip()
        validate_rewrite_chunk(core, candidate, chunk_number)
        rewritten_chunks.append(leading + candidate + trailing)
        chunk_changes = data.get("changes_made", [])
        if isinstance(chunk_changes, list):
            changes.extend(
                f"片段{chunk_number}: {str(change).strip()}"
                for change in chunk_changes[:10]
                if str(change).strip()
            )

    rewritten = "".join(rewritten_chunks)
    if text and not rewritten:
        raise LLMSemanticOutputError("rewrite produced no text")
    return rewritten, changes[:100]
