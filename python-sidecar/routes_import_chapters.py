from __future__ import annotations

import logging
import re
import uuid

from fastapi import APIRouter

from api_models import ImportChaptersRequest
from json_repair import repair_json
from llm_utils import LLMProviderError, ainvoke_text

logger = logging.getLogger("python-agent")
router = APIRouter()

_DEFAULT_SPLIT_PATTERN = r"第.{1,4}[章节回]"
_MAX_TITLE_LINE_LENGTH = 60


def _has_llm_target(config: dict | None) -> bool:
    cfg = config or {}
    return bool(str(cfg.get("model") or "").strip() and str(cfg.get("base_url") or "").strip())


def _split_inline_chapters(source_text: str, title_re: re.Pattern[str]) -> list[dict]:
    """Recover minified books only when two unambiguous chapter boundaries exist."""
    matches: list[re.Match[str]] = []
    for match in title_re.finditer(source_text):
        if match.start() == match.end():
            continue
        if match.start() == 0 or source_text[match.start() - 1] in "\r\n。！？!?；;":
            matches.append(match)
    if len(matches) < 2 or source_text[:matches[0].start()].strip("\ufeff \t\r\n"):
        return []

    chapters: list[dict] = []
    for index, match in enumerate(matches):
        content_end = matches[index + 1].start() if index + 1 < len(matches) else len(source_text)
        content = source_text[match.end():content_end].strip()
        if not content:
            return []
        chapters.append({
            "title": match.group(0).strip() or f"第{index + 1}章",
            "content": content,
            "chapter_num": index + 1,
        })
    return chapters


@router.post("/import-chapters/analyze")
async def import_chapters_analyze(req: ImportChaptersRequest):
    """Split source text into chapters and optionally extract explicit entities."""
    pattern = req.split_pattern or _DEFAULT_SPLIT_PATTERN
    try:
        title_re = re.compile(pattern)
    except re.error:
        title_re = re.compile(_DEFAULT_SPLIT_PATTERN)

    chapters = []
    title_buf = ""
    content_buf: list[str] = []

    def flush_chapter() -> None:
        nonlocal content_buf, title_buf
        content = "".join(content_buf).strip()
        if content:
            chapters.append({
                "title": title_buf or f"第{len(chapters) + 1}章",
                "content": content,
                "chapter_num": len(chapters) + 1,
            })
        content_buf = []

    for line in req.source_text.splitlines(keepends=True):
        stripped = line.strip()
        match = title_re.match(stripped)
        is_title_line = bool(
            match
            and match.start() == 0
            and len(stripped) <= _MAX_TITLE_LINE_LENGTH
        )
        if is_title_line:
            flush_chapter()
            title_buf = stripped
            continue
        content_buf.append(line)
    flush_chapter()

    if len(chapters) <= 1:
        inline_chapters = _split_inline_chapters(req.source_text, title_re)
        if inline_chapters:
            chapters = inline_chapters

    if not chapters:
        chapters = [{"title": "第1章", "content": req.source_text, "chapter_num": 1}]

    reverse_engineered: dict = {}
    if _has_llm_target(req.llm_config) and chapters:
        try:
            sample_text = "\n\n".join(chapter["content"][:2000] for chapter in chapters[:3])
            system_prompt = """从以下网文章节中提取世界构建元素，返回严格JSON（不要Markdown代码块）：
{"characters":[{"name":"","role_type":"protagonist|antagonist|supporting","profile":{"description":"","traits":"特点1，特点2"}}],
"foreshadowings":[{"content":"","embed_method":"explicit|implicit","priority":5}],
"glossary":[{"term":"","definition":"","category":"place|item|concept|power"}]}
profile.traits为逗号分隔的字符串。只提取明确出现的元素，不要推测。"""
            llm_cfg = dict(req.llm_config or {})
            session_id = str(llm_cfg.get("session_id") or "").strip()
            if not session_id:
                session_id = f"import_chapters_reverse_engineer:{req.import_id or uuid.uuid4()}"
                llm_cfg["session_id"] = session_id
            llm_cfg.setdefault("temperature", 0.2)
            llm_cfg.setdefault("max_tokens", 4096)
            raw, _ = await ainvoke_text(
                f"分析以下章节：\n\n{sample_text}",
                llm_cfg,
                system_prompt=system_prompt,
                session_id=session_id,
                task_name="import_chapters_reverse_engineer",
                extra_metadata={
                    "project_id": req.project_id,
                    "fanfic_mode": req.fanfic_mode or "",
                },
            )
            reverse_engineered = repair_json(raw)
        except LLMProviderError:
            # A configured reverse-engineering pass must not silently degrade
            # into an unanalysed import when its model profile is invalid.
            raise
        except Exception as exc:
            logger.warning("reverse engineering LLM call failed: %s", type(exc).__name__)

    return {
        "import_id": req.import_id,
        "chapters": chapters,
        "total_chapters": len(chapters),
        "reverse_engineered": reverse_engineered,
    }
