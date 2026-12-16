from __future__ import annotations
import asyncio
import json
import logging
import os
import re
import math
import uuid
import httpx
from fastapi import APIRouter, BackgroundTasks, HTTPException
from fastapi.responses import StreamingResponse

from audit_rewrite import (
    MAX_REWRITE_CHUNKS as _MAX_REWRITE_CHUNKS,
    RewriteInputLimitError,
    rewrite_complete_text,
    split_rewrite_chunks as _split_rewrite_chunks,
)
from api_models import (
    AntiDetectRequest,
    AuditChapterRequest,
    CreativeBriefRequest,
    NarrativeReviseRequest,
)
from json_repair import repair_json
from llm_provider_error import LLMProviderError, LLMSemanticOutputError
from llm_utils import ainvoke_text, build_invoke_config
from agent.prose_quality import find_ai_fingerprint_hits
from runtime_context import (
    get_analyzers as _runtime_get_analyzers,
    get_db as _runtime_get_db,
    get_qdrant as _runtime_get_qdrant,
    put_db as _runtime_put_db,
)

logger = logging.getLogger("python-agent")


def get_db():
    return _runtime_get_db()

def put_db(conn):
    _runtime_put_db(conn)

def get_qdrant():
    return _runtime_get_qdrant()

def _get_analyzers():
    return _runtime_get_analyzers()


router = APIRouter()


def _has_llm_target(config: dict | None) -> bool:
    cfg = config or {}
    return bool(str(cfg.get("model") or "").strip() and str(cfg.get("base_url") or "").strip())


def _prepare_llm_call(
    llm_config: dict,
    *,
    task_name: str,
    stable_key: str | None = None,
    extra_metadata: dict | None = None,
) -> tuple[dict, dict]:
    """Clone llm_config, attach a stable session_id, and build a shared invoke config."""
    cfg = dict(llm_config or {})
    session_id = str(cfg.get("session_id") or "").strip()
    if not session_id:
        if stable_key:
            session_id = f"{task_name}:{stable_key}"
        else:
            session_id = f"{task_name}:{uuid.uuid4()}"
        cfg["session_id"] = session_id
    return cfg, build_invoke_config(
        cfg,
        session_id=session_id,
        task_name=task_name,
        extra_metadata=extra_metadata,
    )


def _coerce_positive_int(value: object, default: int) -> int:
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return default
    return parsed if parsed > 0 else default


def _llm_input_char_budget(
    llm_cfg: dict,
    *,
    default_max_tokens: int,
    min_chars: int,
    max_chars: int,
) -> int:
    max_tokens = _coerce_positive_int((llm_cfg or {}).get("max_tokens"), default_max_tokens)
    estimated = int(max_tokens * 1.8)
    return max(min_chars, min(max_chars, estimated))


def _truncate_for_llm(
    text: str,
    llm_cfg: dict,
    *,
    default_max_tokens: int,
    min_chars: int,
    max_chars: int,
    overhead_chars: int = 0,
) -> str:
    budget = _llm_input_char_budget(
        llm_cfg,
        default_max_tokens=default_max_tokens,
        min_chars=min_chars,
        max_chars=max_chars,
    )
    allowed = max(min_chars // 2, budget - max(overhead_chars, 0))
    return text[:allowed]


async def _rewrite_complete_text(
    text: str,
    llm_cfg: dict,
    *,
    system_prompt: str,
    task_name: str,
    instruction: str,
    metadata: dict,
) -> tuple[str, list[str]]:
    chunk_chars = _llm_input_char_budget(
        llm_cfg,
        default_max_tokens=8192,
        min_chars=2_500,
        max_chars=6_000,
    )
    return await rewrite_complete_text(
        text,
        llm_cfg,
        chunk_chars=chunk_chars,
        system_prompt=system_prompt,
        task_name=task_name,
        instruction=instruction,
        metadata=metadata,
        invoke_text=ainvoke_text,
        repair_json=_repair_json,
    )

# 33-DIMENSION CHAPTER AUDIT
# ═══════════════════════════════════════════════════════════════════════════════

_AUDIT_SYSTEM = """你是一位专业的中文网络小说审核员，请对下面的章节草稿进行严格的多维度审计。

你必须严格按照以下33个维度逐一评分，每个维度给出0.0-1.0的分数。

返回严格的JSON格式（不要输出其他内容）：
{
  "dimensions": [
    {"name": "character_memory", "score": 0.9, "issues": ""},
    {"name": "resource_continuity", "score": 0.8, "issues": ""},
    {"name": "foreshadowing_recovery", "score": 0.7, "issues": "伏笔X尚未回收；伏笔Y未解决"},
    {"name": "outline_deviation", "score": 0.9, "issues": ""},
    {"name": "narrative_pace", "score": 0.8, "issues": ""},
    {"name": "emotional_arc", "score": 0.8, "issues": ""},
    {"name": "world_rule_compliance", "score": 0.9, "issues": ""},
    {"name": "timeline_consistency", "score": 0.9, "issues": ""},
    {"name": "pov_consistency", "score": 0.9, "issues": ""},
    {"name": "dialogue_naturalness", "score": 0.8, "issues": ""},
    {"name": "scene_description_quality", "score": 0.7, "issues": ""},
    {"name": "conflict_escalation", "score": 0.8, "issues": ""},
    {"name": "character_motivation", "score": 0.9, "issues": ""},
    {"name": "tension_management", "score": 0.7, "issues": ""},
    {"name": "hook_strength", "score": 0.8, "issues": ""},
    {"name": "subplot_advancement", "score": 0.8, "issues": ""},
    {"name": "relationship_dynamics", "score": 0.9, "issues": ""},
    {"name": "power_system_consistency", "score": 0.9, "issues": ""},
    {"name": "geographic_consistency", "score": 0.9, "issues": ""},
    {"name": "prop_continuity", "score": 0.9, "issues": ""},
    {"name": "language_variety", "score": 0.7, "issues": ""},
    {"name": "sentence_rhythm", "score": 0.7, "issues": ""},
    {"name": "vocabulary_richness", "score": 0.7, "issues": ""},
    {"name": "cliche_density", "score": 0.8, "issues": ""},
    {"name": "ai_pattern_detection", "score": 0.8, "issues": ""},
    {"name": "repetitive_sentence_structure", "score": 0.8, "issues": ""},
    {"name": "excessive_summarization", "score": 0.9, "issues": ""},
    {"name": "high_freq_ai_words", "score": 0.9, "issues": ""},
    {"name": "show_vs_tell", "score": 0.7, "issues": ""},
    {"name": "sensory_detail", "score": 0.7, "issues": ""},
    {"name": "inner_monologue_quality", "score": 0.8, "issues": ""},
    {"name": "chapter_length_adequacy", "score": 0.9, "issues": ""},
    {"name": "ending_hook", "score": 0.8, "issues": ""}
  ],
  "overall_score": 0.82,
  "ai_probability": 0.3,
  "top_issues": "问题1；问题2"
}

规则：score为0.0-1.0的小数，issues为空字符串或以"；"分隔的问题描述，top_issues同样用"；"分隔。
ai_pattern_detection必须覆盖中文网文AI指纹：看了一眼/心跳漏了一拍/眼眶红了三件套；不是……是……模板；没有X也没有Y/不是X也不是Y成对否定；沉默/安静了X秒；空气中弥漫着XX气味；空调/显示器/机器嗡鸣。不能因为出现某个品牌、食物或正负面情绪词就直接判定AI味，也不能建议换成另一组库存生理反应。
dialogue_naturalness必须检查连续提问—回答—解释、说话者难辨、人物声线趋同和对白代替叙事；emotional_arc与inner_monologue_quality必须检查具体触发、人物偏见、内在阻力或自我辩解、情绪偏移及选择后果，不能只数情绪词；sentence_rhythm必须检查大量短段逐句占行，同时禁止建议按固定比例轮换长短句；show_vs_tell必须同时防止直白标签和解释过满，并允许伏笔、动机和矛盾行为保留可推断留白。
禁止输出任何JSON以外的内容。"""

_AUDIT_DIMENSIONS = [
    "character_memory", "resource_continuity", "foreshadowing_recovery",
    "outline_deviation", "narrative_pace", "emotional_arc",
    "world_rule_compliance", "timeline_consistency", "pov_consistency",
    "dialogue_naturalness", "scene_description_quality", "conflict_escalation",
    "character_motivation", "tension_management", "hook_strength",
    "subplot_advancement", "relationship_dynamics", "power_system_consistency",
    "geographic_consistency", "prop_continuity", "language_variety",
    "sentence_rhythm", "vocabulary_richness", "cliche_density",
    "ai_pattern_detection", "repetitive_sentence_structure",
    "excessive_summarization", "high_freq_ai_words", "show_vs_tell",
    "sensory_detail", "inner_monologue_quality", "chapter_length_adequacy",
    "ending_hook",
]

# High-frequency AI-flavor words to detect
_AI_FLAVOR_WORDS = [
    "首先","其次","然后","最后","总的来说","综上所述","不得不说","值得注意的是",
    "总而言之","不仅如此","与此同时","尽管如此","事实上","毋庸置疑","显而易见",
    "另一方面","从某种程度上说","在某种意义上","不可否认","可以肯定的是",
    "正如","诚然","固然","况且","何况","由此可见","据此","基于此",
    "看了一眼","心跳漏了一拍","眼眶红了","愣了一下","空气中弥漫着",
    "嗡鸣声","心中暗道","眼中闪过一丝","一股","嘴角勾起",
]


def _repair_json(raw: str) -> dict:
    """Wrapper around centralized repair_json for backward compatibility.
    
    Handles truncated/malformed LLM JSON responses with intelligent repair.
    """
    return repair_json(raw)


def _parse_audit_model_payload(data: object) -> tuple[dict, float, list[str]]:
    if not isinstance(data, dict):
        raise LLMSemanticOutputError("audit model returned no valid JSON object")
    raw_dims = data.get("dimensions", [])
    dimensions: dict = {}
    for dimension in (raw_dims if isinstance(raw_dims, list) else []):
        if not isinstance(dimension, dict):
            continue
        name = str(dimension.get("name") or "").strip()
        if name not in _AUDIT_DIMENSIONS or name in dimensions:
            continue
        issues_value = dimension.get("issues", "")
        if isinstance(issues_value, list):
            issues = [str(item).strip() for item in issues_value if str(item).strip()]
        else:
            issues = [
                item.strip()
                for item in str(issues_value or "").split("；")
                if item.strip()
            ]
        try:
            score = float(dimension["score"])
        except (KeyError, TypeError, ValueError):
            raise LLMSemanticOutputError(
                f"audit dimension {name} has no numeric score"
            ) from None
        if not math.isfinite(score) or score < 0 or score > 1:
            raise LLMSemanticOutputError(f"audit dimension {name} has an invalid score")
        dimensions[name] = {
            "score": score,
            "passed": score >= 0.65,
            "issues": issues[:10],
        }
    missing = [name for name in _AUDIT_DIMENSIONS if name not in dimensions]
    if missing:
        raise LLMSemanticOutputError("audit model omitted dimensions: " + ", ".join(missing))
    if "ai_probability" not in data:
        raise LLMSemanticOutputError("audit model omitted ai_probability")
    try:
        ai_probability = float(data["ai_probability"])
    except (TypeError, ValueError):
        raise LLMSemanticOutputError(
            "audit model returned a non-numeric ai_probability"
        ) from None
    if 1 < ai_probability <= 100:
        ai_probability /= 100
    if not math.isfinite(ai_probability) or ai_probability < 0 or ai_probability > 1:
        raise LLMSemanticOutputError("audit model returned an invalid ai_probability")
    top_issues_raw = data.get("top_issues", "")
    if isinstance(top_issues_raw, str):
        top_issues = [item.strip() for item in top_issues_raw.split("；") if item.strip()]
    elif isinstance(top_issues_raw, list):
        top_issues = [str(item).strip() for item in top_issues_raw if str(item).strip()]
    else:
        top_issues = []
    return dimensions, ai_probability, top_issues


def _merge_audit_chunk_results(
    aggregate: dict,
    chunk_dimensions: dict,
    *,
    chunk_number: int,
    chunk_count: int,
) -> None:
    for name, result in chunk_dimensions.items():
        issues = list(result.get("issues", []))
        if chunk_count > 1:
            issues = [f"片段{chunk_number}/{chunk_count}: {issue}" for issue in issues]
        if name not in aggregate:
            aggregate[name] = {
                "score": float(result["score"]),
                "passed": bool(result["passed"]),
                "issues": issues[:10],
            }
            continue
        current = aggregate[name]
        current["score"] = min(float(current["score"]), float(result["score"]))
        current["passed"] = bool(current["passed"] and result["passed"])
        current["issues"] = list(dict.fromkeys(current.get("issues", []) + issues))[:10]


def _heuristic_audit(text: str, context: dict) -> dict:
    """Fast heuristic pass — runs without LLM, fills in obvious issues."""
    dimensions: dict = {}
    
    # chapter_length_adequacy
    wc = len(text)
    dims_length = {"score": 1.0, "passed": True, "issues": []}
    if wc < 1000:
        dims_length = {"score": 0.3, "passed": False, "issues": [f"篇幅过短（{wc}字，建议至少1500字）"]}
    elif wc < 2000:
        dims_length = {"score": 0.7, "passed": True, "issues": [f"篇幅偏短（{wc}字）"]}
    dimensions["chapter_length_adequacy"] = dims_length

    # ai_pattern_detection — check AI-flavor words
    ai_hits = [
        f"{word}×{count}"
        for word in _AI_FLAVOR_WORDS
        if (count := text.count(word)) > 2
    ]
    fingerprint_hits = find_ai_fingerprint_hits(text)
    regex_hits = [f"{hit.label}×{hit.count}" for hit in fingerprint_hits]
    all_ai_hits = ai_hits + regex_hits
    # Three independent fingerprint families in one chapter are already a
    # visible prose pattern even when no single family reaches its hard limit.
    # Count families here rather than raw regex matches so one repeated phrase
    # cannot dominate the audit by itself.
    ai_family_count = len(all_ai_hits)
    ai_score = max(0.0, 1.0 - ai_family_count * 0.08)
    dimensions["ai_pattern_detection"] = {
        "score": ai_score,
        "passed": ai_family_count < 3 and not any(hit.hard for hit in fingerprint_hits),
        "issues": [f"检测到AI味高频词/指纹：{', '.join(all_ai_hits[:8])}"] if all_ai_hits else [],
    }

    # high_freq_ai_words
    dimensions["high_freq_ai_words"] = {
        "score": ai_score,
        "passed": ai_family_count < 3,
        "issues": [f"高频AI惯用词/指纹（{ai_family_count}类）"] if ai_family_count >= 3 else [],
    }

    # repetitive_sentence_structure — detect repetitive sentence starters
    sentences = [s.strip() for s in re.split(r'[。！？…]', text) if len(s.strip()) > 5]
    starters = [s[:3] for s in sentences if len(s) >= 3]
    from collections import Counter
    start_counts = Counter(starters)
    repeated_starters = [(k, v) for k, v in start_counts.items() if v >= 4]
    dimensions["repetitive_sentence_structure"] = {
        "score": max(0.0, 1.0 - len(repeated_starters) * 0.15),
        "passed": len(repeated_starters) == 0,
        "issues": [f'句式开头重复过多：\u201c{k}\u201d出现{v}次' for k, v in repeated_starters[:3]],
    }

    # excessive_summarization — detect summary-style sentences
    summary_cues = ["总的来说", "总而言之", "综上", "简单来说", "说到底"]
    summary_hits = [c for c in summary_cues if c in text]
    dimensions["excessive_summarization"] = {
        "score": 1.0 - len(summary_hits) * 0.2,
        "passed": len(summary_hits) == 0,
        "issues": [f"过度总结式表达：{', '.join(summary_hits)}"] if summary_hits else [],
    }

    # cliche_density
    cliches = ["泪如雨下", "心如刀割", "血脉喷张", "怒火中烧", "虎躯一震", "眼神一凛",
               "眼冒金星", "不禁", "不由得", "忍不住", "顿时", "瞬间", "猛然"]
    cliche_hits = [c for c in cliches if text.count(c) >= 2]
    dimensions["cliche_density"] = {
        "score": max(0.0, 1.0 - len(cliche_hits) * 0.1),
        "passed": len(cliche_hits) < 4,
        "issues": [f"陈词滥调过多：{', '.join(cliche_hits[:5])}"] if len(cliche_hits) >= 4 else [],
    }

    paragraphs = [part.strip() for part in re.split(r"\n+", text) if part.strip() and part.strip() != "***"]
    paragraph_lengths = [len(part) for part in paragraphs]
    fragmented = False
    if len(text.strip()) >= 2500 and len(paragraphs) >= 36:
        average_paragraph = sum(paragraph_lengths) / len(paragraph_lengths)
        short_ratio = sum(length <= 60 for length in paragraph_lengths) / len(paragraph_lengths)
        fragmented = (
            (average_paragraph <= 72 and short_ratio >= 0.72)
            or (len(paragraphs) >= 48 and average_paragraph <= 75)
        )
    dimensions["sentence_rhythm"] = {
        "score": 0.35 if fragmented else 1.0,
        "passed": not fragmented,
        "issues": [f"短段过度碎片化：{len(paragraphs)}段，平均{sum(paragraph_lengths) / len(paragraph_lengths):.0f}字"] if fragmented else [],
    }

    utterances = [
        match.group(1).strip()
        for match in re.finditer(r"[“\"「『]([^”\"」』]+)[”\"」』]", text)
    ]
    dialogue_issues: list[str] = []
    if len(utterances) >= 8:
        visible_chars = len(re.sub(r"\s+", "", text))
        dialogue_chars = sum(len(re.sub(r"\s+", "", item)) for item in utterances)
        dialogue_ratio = dialogue_chars / max(1, visible_chars)
        question_count = sum("？" in item or "?" in item for item in utterances)
        if len(utterances) >= 12 and dialogue_ratio >= 0.65:
            dialogue_issues.append(f"对白占正文约{dialogue_ratio:.0%}，可能以对白代替叙事")
        if len(utterances) >= 10 and question_count >= 6 and question_count / len(utterances) >= 0.45:
            dialogue_issues.append(f"{len(utterances)}轮对白中有{question_count}轮提问，疑似问答链")
    longest_dialogue_only_run = 0
    current_dialogue_only_run = 0
    for paragraph in paragraphs:
        outside = re.sub(r"[“\"「『]([^”\"」』]+)[”\"」』]", "", paragraph)
        outside = re.sub(r"[\s，,。！？!?：:；;…—\-]+", "", outside)
        if re.search(r"[“\"「『]([^”\"」』]+)[”\"」』]", paragraph) and not outside:
            current_dialogue_only_run += 1
            longest_dialogue_only_run = max(
                longest_dialogue_only_run, current_dialogue_only_run
            )
        else:
            current_dialogue_only_run = 0
    if longest_dialogue_only_run >= 6:
        dialogue_issues.append(
            f"连续{longest_dialogue_only_run}个纯对白段缺少动作、称谓或视角锚点"
        )
    dimensions["dialogue_naturalness"] = {
        "score": max(0.35, 1.0 - len(dialogue_issues) * 0.3),
        "passed": not dialogue_issues,
        "issues": dialogue_issues,
    }

    # genre_compliance — detect genre-breaking elements
    genre = context.get("genre", "")
    if genre:
        _GENRE_FORBIDDEN_AUDIT = {
            "西幻": ["修炼", "丹药", "灵石", "宗门", "渡劫", "飞升", "灵气", "元神", "金丹", "内功"],
            "玄幻": ["精灵族", "矮人", "兽人", "骑士团", "魔杖", "咒语", "手机", "电脑", "枪械"],
            "末世": ["修炼", "丹药", "灵石", "宗门", "精灵", "矮人", "魔法阵", "咒语"],
            "科幻": ["修炼", "丹药", "灵石", "功法", "飞升", "魔法", "咒语", "魔杖"],
            "都市": ["修炼飞升", "魔法", "精灵", "星际", "末世灾变"],
        }
        _SYS_BREAK = [
            "系统面板", "系统提示", "任务面板", "经验值", "技能树", "技能点",
            "属性面板", "等级提升", "升级提示", "技能冷却",
        ]
        forbidden = _GENRE_FORBIDDEN_AUDIT.get(genre, [])
        genre_hits = [w for w in forbidden if w in text]
        sys_hits = [w for w in _SYS_BREAK if w in text] if genre != "游戏" else []
        all_genre_hits = genre_hits + sys_hits
        genre_score = max(0.0, 1.0 - len(all_genre_hits) * 0.12)
        dimensions["genre_compliance"] = {
            "score": genre_score,
            "passed": len(all_genre_hits) == 0,
            "issues": [f"题材违规（{genre}）：出现 {', '.join(all_genre_hits[:6])}"] if all_genre_hits else [],
        }
    else:
        dimensions["genre_compliance"] = {"score": 1.0, "passed": True, "issues": []}

    return dimensions


@router.post("/audit/chapter")
async def audit_chapter(req: AuditChapterRequest):
    """
    33-dimension chapter audit.
    Phase 1: fast heuristic (no LLM).
    Phase 2: LLM deep eval (if llm_config provided).
    """
    heuristic_dims = _heuristic_audit(req.chapter_text, req.context)

    if not _has_llm_target(req.llm_config):
        raise HTTPException(
            status_code=422,
            detail="a model and base_url are required for the full 33-dimension audit",
        )

    llm_dims: dict = {}
    ai_probability = 0.0
    top_issues: list = []

    try:
            llm_cfg, _ = _prepare_llm_call(
                req.llm_config,
                task_name="audit_chapter",
                stable_key=req.chapter_id,
                extra_metadata={"project_id": req.project_id, "chapter_num": req.chapter_num},
            )
            llm_cfg.setdefault("temperature", 0.2)
            llm_cfg.setdefault("max_tokens", 6000)

            context_str = ""
            context_sections = [
                ("项目合同", "project_contract", 1200),
                ("本章大纲", "outline_hint", 1800),
                ("世界设定", "world_bible", 2200),
                ("世界宪法", "world_constitution", 1600),
                ("创作规则", "book_rules", 1400),
                ("文风要求", "style_guide", 1000),
                ("主要角色", "characters", 1800),
                ("资源状态", "resources", 1200),
                ("待回收伏笔", "foreshadowings", 1400),
                ("支线状态", "subplots", 1000),
                ("情绪弧", "emotional_arcs", 1000),
                ("人物关系", "character_interactions", 1000),
                ("长期审查记忆", "long_term_reviews", 1800),
            ]
            for label, key, limit in context_sections:
                value = req.context.get(key)
                if value in (None, "", [], {}):
                    continue
                if not isinstance(value, str):
                    value = json.dumps(value, ensure_ascii=False, separators=(",", ":"))
                context_str += f"\n【{label}】{value[:limit]}"
            if req.context.get("previous_summaries"):
                summaries = req.context["previous_summaries"][-5:]
                context_str += f"\n【前情摘要】{'；'.join(summaries)}"

            chunk_chars = _llm_input_char_budget(
                llm_cfg,
                default_max_tokens=3000,
                min_chars=2_200,
                max_chars=6000,
            )
            audit_chunks = _split_rewrite_chunks(req.chapter_text, chunk_chars)
            if len(audit_chunks) > _MAX_REWRITE_CHUNKS:
                raise HTTPException(
                    status_code=422,
                    detail=f"chapter requires {len(audit_chunks)} audit chunks; limit is {_MAX_REWRITE_CHUNKS}",
                )
            llm_dims = {}
            chunk_count = len(audit_chunks)
            for index, chapter_chunk in enumerate(audit_chunks):
                chunk_number = index + 1
                chunk_rule = ""
                if chunk_count > 1:
                    chunk_rule = (
                        f"\n【分块审计】这是本章第 {chunk_number}/{chunk_count} 个连续片段。"
                        "只报告本片段有正文证据的问题；需要其他片段才能成立时不得臆测。"
                    )
                human_content = (
                    f"{context_str}{chunk_rule}\n\n"
                    f"【章节正文（第{req.chapter_num}章，片段{chunk_number}/{chunk_count}）】\n"
                    f"{chapter_chunk}"
                )
                metadata = {
                    "project_id": req.project_id,
                    "chapter_num": req.chapter_num,
                    "chunk_index": chunk_number,
                    "chunk_count": chunk_count,
                }
                raw, _ = await ainvoke_text(
                    human_content,
                    llm_cfg,
                    system_prompt=_AUDIT_SYSTEM,
                    session_id=llm_cfg.get("session_id") or None,
                    task_name="audit_chapter",
                    extra_metadata=metadata,
                )
                data = _repair_json(raw.strip())
                chunk_dimensions, chunk_ai_probability, chunk_top_issues = _parse_audit_model_payload(data)
                _merge_audit_chunk_results(
                    llm_dims,
                    chunk_dimensions,
                    chunk_number=chunk_number,
                    chunk_count=chunk_count,
                )
                ai_probability = max(ai_probability, chunk_ai_probability)
                if chunk_count > 1:
                    chunk_top_issues = [
                        f"片段{chunk_number}/{chunk_count}: {issue}"
                        for issue in chunk_top_issues
                    ]
                top_issues.extend(chunk_top_issues)
            top_issues = list(dict.fromkeys(top_issues))[:20]

    except LLMProviderError:
        raise
    except LLMSemanticOutputError:
        raise
    except HTTPException:
        raise
    except Exception as exc:
        logger.warning("full LLM audit failed: %s", repr(exc), exc_info=True)
        raise HTTPException(status_code=502, detail="full 33-dimension model audit failed") from exc

    # Deterministic findings are lower bounds: a model cannot erase a concrete
    # fingerprint, length, repetition, or genre violation detected in the text.
    merged = dict(llm_dims)
    for name, heuristic in heuristic_dims.items():
        if name not in merged:
            merged[name] = heuristic
            continue
        model_dimension = merged[name]
        merged[name] = {
            "score": min(float(model_dimension["score"]), float(heuristic["score"])),
            "passed": bool(model_dimension["passed"] and heuristic["passed"]),
            "issues": list(dict.fromkeys(
                list(model_dimension.get("issues", [])) + list(heuristic.get("issues", []))
            ))[:10],
        }

    heuristic_ai_scores = [
        float(heuristic_dims[name]["score"])
        for name in (
            "ai_pattern_detection",
            "high_freq_ai_words",
            "repetitive_sentence_structure",
            "excessive_summarization",
        )
        if name in heuristic_dims
    ]
    if heuristic_ai_scores:
        ai_probability = max(ai_probability, 1.0 - min(heuristic_ai_scores))

    scores = [v["score"] for v in merged.values()]
    overall_score = round(sum(scores) / len(scores), 3) if scores else 0.0
    passed = overall_score >= 0.70 and all(
        merged[name]["passed"] for name in _AUDIT_DIMENSIONS
    ) and all(item["passed"] for item in heuristic_dims.values())

    all_issues = top_issues + [
        issue
        for dim in merged.values()
        for issue in dim.get("issues", [])
    ]

    return {
        "dimensions": merged,
        "overall_score": overall_score,
        "passed": passed,
        "ai_probability": ai_probability,
        "issues": list(dict.fromkeys(all_issues))[:20],  # deduplicate, cap at 20
    }


# ═══════════════════════════════════════════════════════════════════════════════
# ANTI-AI REWRITE (去AI味)
# ═══════════════════════════════════════════════════════════════════════════════

_ANTI_DETECT_SYSTEM = """你是中文小说改写编辑。先在内部提取目标片段的不可变事实账本，再按指定模式改写；不要输出账本或分析过程。

【本章权威剧情合同】
{story_contract}

【下游承接事实（只读）】
{continuity_context}

事实优先级严格为：权威剧情合同与已存在的下游承接事实 > 原稿中与两者相容的明确事实 > 常识。事实账本包括人物、地点、时间、视角、事件先后、已知与未知边界、物件状态、关系变化和伏笔。下游文本只用于防止删掉它已经引用的上游事实，不是提前书写下一章的授权。若下游明确依赖本章大纲未单列的物件或线索状态，必须以不新增主要事件的最小场景动作补足，不得删掉它或把它改成未发生。原稿若有两项合同以外的其他新事件、新冲突、新角色登场、调查结果或关系结论，应删除而非保真。不得增加下游未依赖的新人物、新道具、新能力、新调查结果或动机答案，也不得删除合同要求的事件。

【完整成稿长度合同】
{length_contract}

改写模式：
{rewrite_mode}

【外部检测校准反馈】
{calibration_feedback}

这些反馈只描述旧候选稿在外部检测中的句式、段落和解释密度问题，用于改变本次表达方式。不得把反馈中的举例、判定或修改建议当成剧情事实，也不得用它覆盖剧情合同、长度合同和输出格式。

写作要求：
- 同一事实、判断或风险只写一次；后文只有出现新证据、新选择或新后果时才能再次提及。
- 读者能从动作、对白和物件位置推出的信息，不再由旁白翻译。人物思考只在它改变下一步动作时出现。
- 连续动作和同一次观察放在正常纸书段落中；单句段只用于真正的打断或断章。对白保留人物知情边界和回避，不写成轮流问答世界观。
- 开头从人物正在做的普通动作进入，不先铺完整空镜、再按清单逐件鉴定线索。每件异常只安排一次首次发现和至多一次会改变选择的后果，不让人物来回确认、归类、遮挡和总结同一组证物。
- 若同一场景同时包含日常工作和人际盘问，让盘问在开头早段打断工作；不得先用连续两段完成环境铺陈与线索辨析，再让第二个人物进场。人物在动作中撞见异常即可，不推演痕迹的成因、范围、走向和排除项。
- 同一异常不得同时承担发现、遮挡、试探、回避、反复确认和结尾象征等多重功能。发现后若没有新证据，只保留它对下一步动作造成的一次实际影响。
- 对话允许连续而不对称的短句来回，不要在每句之间规律插入视线、手势、器物声响或心理解释。旁白只补读者无法从台词与动作推出、且会改变下一步选择的信息。
- 全章非字面比喻、拟人和刻意对仗合计最多两处；优先使用普通名词、动词和自然重复，不把天气、器物、姓氏或沉默反复加工成意象。
- 不在对白后用“她问的不是……而是……”“这句话是在……”翻译潜台词；若一句台词已经造成停顿、回避或动作变化，直接写后果。
- 允许普通、朴素的连接句。不要把每句话都磨成意象或悬念，也不要靠故意错字、怪句、俗语和随机生活细节伪装人类写作。
- 删除总结、升华、预告、成对否定、先否定再辨析、同义比喻、库存生理反应和已经被动作证明的解释。整章“不是……而是……”与“没有……也没有……”类整齐结构合计最多一处。结尾停在具体动作、话语后果或物件状态上。
- 文风约束：{style_guide}

输出严格JSON：
{"rewritten_text": "改写后的完整目标片段", "changes_made": ["简短说明实际改动"]}"""

_ANTI_DETECT_REWRITE_TIMEOUT_SECONDS = 540
_ANTI_DETECT_DEFAULT_REWRITE_ATTEMPTS = 2
_ANTI_DETECT_MAX_REWRITE_ATTEMPTS = 10

_ANTI_DETECT_CONTRACT_VERIFY_SYSTEM = """你是中文小说剧情合同验收器，只判断候选正文是否忠实完成合同，不改写正文，也不评价文风或AIGC概率。

验收规则：
- 剧情合同是唯一权威。合同中的人物、时间、地点、物件状态、事件先后、知情边界和关系变化都必须在候选正文中肯定地实际发生。
- 下游承接事实是已有正文的硬连续性约束。候选必须以最小必要动作建立下游明确依赖的人物知情、物件来源和章末状态；这类最小补足不得作为合同外新事件判失败。
- 若合同要求某事实或状态成立，候选以“没、未、不、并非、只是误认”等方式否定、取消或改写该事实，即使附近出现相似词，也必须判失败。
- 准备、猜测、回忆、计划、可能性和摘要声明不能代替已经发生的现场证据。
- 候选新增合同外主要事件、新冲突、新角色登场、调查结论、动机答案或会改变后文的线索，必须判失败；普通辅助动作和不改变剧情的环境细节可以存在。
- 对每个事件给出一至三段候选正文中的短原句证据；复合事件若一段不能覆盖全部原子事实，应给多段。证据必须逐字来自候选正文。
- 只要存在遗漏、反说、因果倒置或越界内容，pass 必须为 false，并在 issues 和对应事件的 contradictions 中简述原因、引用矛盾原句。

输出严格JSON：
{"pass": true, "issues": [], "events": [{"event_index": 1, "evidence": ["候选正文原句"], "contradictions": []}]}"""

_ANTI_DETECT_SEGMENT_SYSTEM = """你是中文小说局部改写编辑。输入包含已经通过人工判断的上下文和需要重写的标记片段。

只改写每个 target_text；before_context 与 after_context 仅用于衔接，严禁复述、改写或输出上下文。每个替换必须保留目标片段中的人物、时间、地点、动作结果、物件状态、知情边界和事件先后，不得增加新人物、新道具、新线索、新解释、调查计划或结论。

改掉整齐的环境清单、规律轮换的器物动作、对白后的潜台词翻译、同一异常的反复确认、刻意对仗和漂亮收束。允许直接、普通、不完全对称的句子。目标片段已经表达清楚的事实只写一次；前后文已有的事实不再补写。替换长度应接近原片段，不得压缩成摘要或扩写成新场景。每项 rewritten_text 必须同时满足输入给出的 minimum_chars 至 maximum_chars、minimum_compact_chars 至 maximum_compact_chars；compact 指去掉空白后的字符数，优先靠完整写清原场景动作阻力和对话后果达到 target_compact_chars，禁止重复线索填字。

forbidden_phrases 是本轮局部替换的硬禁用短语。不论 target_text 原本是否包含，rewritten_text 都不得出现其中任何一项；不得保留后再用 changes_made 解释。

若某个片段带有 scene_beats，必须逐拍写作并返回数量完全一致的 scene_beats。每拍只完成对应 instruction，正文不得出现编号、小标题或说明；相邻拍自然接续，平台会用空行合并。每拍必须分别满足自己的 minimum_compact_chars 至 maximum_compact_chars，并以 target_compact_chars 为目标；不得把前一拍的事实换词重写来填后一拍。此时不要返回片段级 rewritten_text。

输出严格JSON，replacement_index 与 beat_index 必须与输入一致且每项只出现一次。普通片段使用 rewritten_text；带 scene_beats 的片段使用 scene_beats：
{"replacements": [{"replacement_index": 1, "rewritten_text": "普通片段正文"}, {"replacement_index": 2, "scene_beats": [{"beat_index": 1, "rewritten_text": "第一拍正文"}]}], "changes_made": ["简短说明实际改动"]}"""


def _anti_detect_rewrite_mode(intensity: str) -> str:
    if intensity == "low":
        return (
            "低强度：只修正明确的模板句、重复解释和不自然措辞；"
            "保留事件、段落顺序、视角与大致长度，不做无关扩写。"
        )
    if intensity == "high":
        return (
            "高强度：脱离原句，从空白页重写同一场景。必须保留事实账本和事件先后，"
            "但不得保留原文的句子顺序、段落数量或一一表达对应；可删合复述和注水，"
            "但必须完整展开剧情合同并满足成稿长度，不得删成事件梗概。"
        )
    return (
        "中强度：保留事件先后和事实边界，可合并段落、重组句子与对白；"
        "不要逐句换词，也不要为了变化改写已经自然的内容。"
    )


def _anti_detect_instruction(intensity: str) -> str:
    if intensity == "low":
        return "按低强度模式局部修订目标片段，保持其段落和事件顺序。"
    if intensity == "high":
        return "先静默建立事实账本，再脱离原句从空白页重写目标片段；只保留事实和事件先后。"
    return "按中强度模式重组目标片段，保留事实和事件先后，不做逐句同义替换。"


def _anti_detect_story_contract(req: AntiDetectRequest) -> str:
    contract = req.story_contract.strip()
    if contract:
        return contract
    return "未提供额外大纲；仅保留原稿中能够确认的事件和事实，不自行补全未知内容。"


def _anti_detect_continuity_context(req: AntiDetectRequest) -> str:
    context = req.continuity_context.strip()
    if context:
        return context
    return "未提供已有下游正文；不自行猜测后续承接事实。"


def _anti_detect_length_contract(req: AntiDetectRequest) -> str:
    minimum = req.target_chars_min
    maximum = req.target_chars_max
    goal = req.target_chars_goal
    if minimum > 0 and maximum > 0:
        target = goal if minimum <= goal <= maximum else (minimum + maximum) // 2
        return (
            f"完整改写稿去除空白后必须在 {minimum}-{maximum} 个字符之间，"
            f"以约 {target} 个字符为目标。字数不足时只能深化合同内的动作阻力、"
            "选择后果和有潜台词的交流，不得复查同一线索、增加事件或用解释填字。"
            "落笔前先在内部安排足够的同场景推进，输出前复核有效篇幅；低于下限不得交稿。"
        )
    if minimum > 0:
        return f"完整改写稿去除空白后不得少于 {minimum} 个字符。"
    if maximum > 0:
        return f"完整改写稿去除空白后不得超过 {maximum} 个字符。"
    return "保持与原稿相近的有效篇幅，不得压缩成摘要或扩写成新事件。"


def _anti_detect_calibration_feedback(req: AntiDetectRequest) -> str:
    feedback = req.calibration_feedback.strip()
    if feedback:
        return feedback
    return "未提供外部检测反馈；只执行通用写作要求，不猜测检测器规则。"


def _anti_detect_contract_events(req: AntiDetectRequest) -> list[str]:
    contract = req.story_contract.strip()
    if not contract:
        return []
    try:
        payload = json.loads(contract)
    except (TypeError, ValueError, json.JSONDecodeError):
        return []
    if not isinstance(payload, dict) or not isinstance(payload.get("events"), list):
        return []
    events: list[str] = []
    for item in payload["events"][:3]:
        if isinstance(item, str) and item.strip():
            events.append(item.strip())
    return events


def _bounded_contract_issue(value: object) -> str:
    issue = str(value).strip()
    if len(issue) > 240:
        return issue[:240] + "……"
    return issue


async def _anti_detect_contract_issues(
    req: AntiDetectRequest,
    text: str,
    llm_cfg: dict,
    *,
    rewrite_attempt: int,
) -> list[str]:
    events = _anti_detect_contract_events(req)
    if not events:
        return []

    verify_cfg = dict(llm_cfg)
    verify_cfg["temperature"] = 0
    verify_cfg["max_tokens"] = min(2_048, max(1_024, int(verify_cfg.get("max_tokens") or 2_048)))
    prompt = (
        "【权威剧情合同】\n" + req.story_contract.strip() +
        "\n\n【下游承接事实（只读）】\n" + _anti_detect_continuity_context(req) +
        "\n\n【待验收候选正文】\n" + text
    )
    raw, _ = await ainvoke_text(
        prompt,
        verify_cfg,
        system_prompt=_ANTI_DETECT_CONTRACT_VERIFY_SYSTEM,
        session_id=verify_cfg.get("session_id") or None,
        task_name="anti_detect_contract_verify",
        extra_metadata={
            "chapter_id": req.chapter_id,
            "rewrite_attempt": rewrite_attempt,
            "event_count": len(events),
        },
        use_session_history=False,
    )
    data = repair_json(raw.strip())
    if not isinstance(data, dict):
        return ["剧情合同验收器未返回有效JSON"]

    issues = data.get("issues", [])
    normalized_issues = [
        _bounded_contract_issue(issue)
        for issue in issues[:6]
        if str(issue).strip()
    ] if isinstance(issues, list) else []
    records = data.get("events", [])
    if not isinstance(records, list):
        records = []

    by_index: dict[int, dict] = {}
    for record in records[:len(events) + 3]:
        if not isinstance(record, dict):
            continue
        event_index = record.get("event_index")
        if isinstance(event_index, int) and 1 <= event_index <= len(events):
            by_index[event_index] = record

    evidence_issues: list[str] = []
    for event_index in range(1, len(events) + 1):
        record = by_index.get(event_index)
        if record is None:
            evidence_issues.append(f"剧情合同事件{event_index}缺少验收记录")
            continue
        evidence = record.get("evidence", [])
        valid_evidence = [
            quote.strip()
            for quote in evidence[:3]
            if isinstance(quote, str) and quote.strip() and quote.strip() in text
        ] if isinstance(evidence, list) else []
        if not valid_evidence:
            evidence_issues.append(f"剧情合同事件{event_index}缺少可核对的正文原句证据")
        contradictions = record.get("contradictions", [])
        if isinstance(contradictions, list) and any(str(item).strip() for item in contradictions):
            evidence_issues.append(
                f"剧情合同事件{event_index}存在矛盾：" +
                "；".join(_bounded_contract_issue(item) for item in contradictions[:2] if str(item).strip())
            )

    if data.get("pass") is not True:
        if not normalized_issues:
            normalized_issues.append("剧情合同验收未通过")
    return list(dict.fromkeys(normalized_issues + evidence_issues))[:8]


def _anti_detect_candidate_issues(req: AntiDetectRequest, text: str) -> list[str]:
    compact_chars = len(re.sub(r"\s+", "", text))
    issues: list[str] = []
    if req.target_chars_min > 0 and compact_chars < req.target_chars_min:
        issues.append(f"成稿仅 {compact_chars} 字，低于下限 {req.target_chars_min} 字")
    if req.target_chars_max > 0 and compact_chars > req.target_chars_max:
        issues.append(f"成稿共 {compact_chars} 字，超过上限 {req.target_chars_max} 字")

    fingerprint_hits = find_ai_fingerprint_hits(text)
    issues.extend(f"{hit.label}出现{hit.count}处" for hit in fingerprint_hits if hit.hard)
    if not req.calibration_segments:
        forbidden_hits = [
            phrase for phrase in req.calibration_forbidden_phrases if phrase in text
        ]
        if forbidden_hits:
            issues.append(
                "成稿仍包含本轮禁用短语：" + "、".join(forbidden_hits[:10])
            )
    return issues


def _anti_detect_retry_guidance(req: AntiDetectRequest, issues: list[str]) -> str:
    joined = "；".join(issues)
    guidance = [
        "上一版未通过硬门禁：" + joined + "。",
        "这是一次全新重写，不要续写、补丁或引用上一版；仍以原始目标片段为输入。",
    ]
    if any(issue.startswith("成稿仅 ") for issue in issues):
        target = req.target_chars_goal
        if target <= 0 or (
            req.target_chars_min > 0 and target < req.target_chars_min
        ) or (
            req.target_chars_max > 0 and target > req.target_chars_max
        ):
            target = max(req.target_chars_min, 0)
        guidance.append(
            f"上一版压缩过度。本版以约 {target} 个去空白字符为目标，"
            f"且绝不得少于 {req.target_chars_min}。只可完整展开同一现场中打扫被打断的过程、"
            "长辈从不同角度进行的直接盘问、回答造成的即时家务选择与关系压力；"
            "每一段必须带来新的话语、动作阻力或当场后果，严禁重复鉴定、遮挡或总结同一泥痕。"
        )
    if any(issue.startswith("成稿共 ") for issue in issues):
        guidance.append(
            "上一版篇幅过长；删除重复观察、潜台词翻译和不改变选择的环境描写，"
            "但不得删除剧情合同事件。"
        )
    if any("剧情合同" in issue for issue in issues):
        guidance.append(
            "先逐项落实剧情合同事件及其肯定事实，再写自然衔接；不得用猜测、计划或反说代替事件发生。"
        )
    guidance.append("逐项修复后只输出满足全部合同的完整正文。")
    return "\n".join(guidance)


def _anti_detect_quality_retry_policy(llm_cfg: dict) -> tuple[int, int]:
    """Return the attempt limit and the first advanced-sequence attempt."""
    policy = llm_cfg.get("failover_policy")
    if not isinstance(policy, dict):
        return _ANTI_DETECT_DEFAULT_REWRITE_ATTEMPTS, 0

    raw_creative_order = policy.get("creative_profile_order")
    creative_order = [
        str(item).strip()
        for item in raw_creative_order
        if str(item).strip()
    ] if isinstance(raw_creative_order, list) else []
    raw_advanced_order = policy.get("advanced_profile_order")
    advanced_order = [
        str(item).strip()
        for item in raw_advanced_order
        if str(item).strip()
    ] if isinstance(raw_advanced_order, list) else []
    available_profile_ids = {str(llm_cfg.get("profile_id") or "").strip()}
    fallbacks = llm_cfg.get("fallback_configs")
    if isinstance(fallbacks, list):
        available_profile_ids.update(
            str(item.get("profile_id") or "").strip()
            for item in fallbacks
            if isinstance(item, dict)
        )
    available_profile_ids.discard("")
    if (
        not any(profile_id in available_profile_ids for profile_id in creative_order)
        or not any(profile_id in available_profile_ids for profile_id in advanced_order)
    ):
        return _ANTI_DETECT_DEFAULT_REWRITE_ATTEMPTS, 0

    escalation_after = min(
        _coerce_positive_int(policy.get("quality_escalation_after_failures"), 2),
        _ANTI_DETECT_MAX_REWRITE_ATTEMPTS - 1,
    )
    advanced_attempts = min(
        _coerce_positive_int(policy.get("advanced_quality_attempt_limit"), 1),
        _ANTI_DETECT_MAX_REWRITE_ATTEMPTS - escalation_after,
    )
    return escalation_after + advanced_attempts, escalation_after + 1


def _anti_detect_attempt_llm_config(
    llm_cfg: dict,
    rewrite_attempt: int,
    advanced_start_attempt: int,
) -> dict:
    attempt_cfg = dict(llm_cfg)
    if advanced_start_attempt > 0:
        attempt_cfg["quality_route_sequence"] = (
            "advanced" if rewrite_attempt >= advanced_start_attempt else "creative"
        )
    return attempt_cfg


def _anti_detect_segment_constraints(req: AntiDetectRequest) -> list[dict[str, int]]:
    compact = lambda value: len(re.sub(r"\s+", "", value))
    marked_compact: list[int] = []
    unflagged_parts: list[str] = []
    cursor = 0
    for segment in req.calibration_segments:
        unflagged_parts.append(req.text[cursor:segment.start_char_inclusive])
        marked_compact.append(compact(
            req.text[segment.start_char_inclusive:segment.end_char_exclusive]
        ))
        cursor = segment.end_char_exclusive
    unflagged_parts.append(req.text[cursor:])

    unflagged_compact = compact("".join(unflagged_parts))
    marked_total = sum(marked_compact)
    required_marked_total = max(0, req.target_chars_min - unflagged_compact)
    required_ratio = required_marked_total / marked_total if marked_total else 0.0

    constraints: list[dict[str, int]] = []
    for segment, source_compact in zip(req.calibration_segments, marked_compact):
        source_chars = segment.end_char_exclusive - segment.start_char_inclusive
        minimum_chars = max(20, source_chars * 55 // 100)
        minimum_compact = max(
            20,
            source_compact * 55 // 100,
            math.ceil(source_compact * required_ratio),
            segment.minimum_compact_chars,
        )
        maximum_chars = max(minimum_chars, source_chars * 140 // 100)
        maximum_compact = max(
            minimum_compact,
            source_compact * 140 // 100,
        )
        if segment.maximum_compact_chars > 0:
            maximum_compact = max(
                minimum_compact,
                min(maximum_compact, segment.maximum_compact_chars),
            )
        target_compact = segment.target_compact_chars or source_compact
        target_compact = min(max(target_compact, minimum_compact), maximum_compact)
        constraints.append({
            "source_chars": source_chars,
            "source_compact_chars": source_compact,
            "minimum_chars": minimum_chars,
            "minimum_compact_chars": minimum_compact,
            "target_compact_chars": target_compact,
            "maximum_chars": maximum_chars,
            "maximum_compact_chars": maximum_compact,
        })
    return constraints


def _anti_detect_segment_prompt(req: AntiDetectRequest, retry_guidance: str = "") -> str:
    context_chars = 240
    segments: list[dict[str, object]] = []
    constraints = _anti_detect_segment_constraints(req)
    for index, (segment, constraint) in enumerate(
        zip(req.calibration_segments, constraints), start=1,
    ):
        start = segment.start_char_inclusive
        end = segment.end_char_exclusive
        segments.append({
            "replacement_index": index,
            "classification": segment.classification,
            **constraint,
            "before_context": req.text[max(0, start - context_chars):start],
            "target_text": req.text[start:end],
            "after_context": req.text[end:end + context_chars],
            "scene_beats": [
                beat.model_dump() for beat in segment.scene_beats
            ],
        })
    payload = {
        "story_contract": req.story_contract[:8_000],
        "continuity_context": req.continuity_context[:8_000],
        "calibration_feedback": req.calibration_feedback[:8_000],
        "forbidden_phrases": req.calibration_forbidden_phrases,
        "retry_guidance": retry_guidance[:2_000],
        "segments": segments,
    }
    return "按系统规则重写全部标记片段，并只返回约定JSON。\n" + json.dumps(
        payload, ensure_ascii=False,
    )


async def _rewrite_calibration_segments(
    req: AntiDetectRequest,
    llm_cfg: dict,
    *,
    rewrite_attempt: int,
    retry_guidance: str = "",
) -> tuple[str, list[str], list[str]]:
    segment_cfg = dict(llm_cfg)
    segment_cfg["temperature"] = min(float(segment_cfg.get("temperature") or 0.75), 0.75)
    segment_constraints = _anti_detect_segment_constraints(req)
    if not segment_cfg.get("omit_max_tokens"):
        configured_max = int(segment_cfg.get("max_tokens") or 8_192)
        maximum_output_chars = sum(
            constraint["maximum_compact_chars"]
            for constraint in segment_constraints
        )
        # Chinese prose plus the replacements JSON wrapper can consume well
        # above one token per character. A 2K cap made long merged segments
        # terminate around 1K characters before their hard minimum.
        estimated_budget = maximum_output_chars * 3 + 512
        segment_cfg["max_tokens"] = max(
            128,
            min(8_192, configured_max, max(1_024, estimated_budget)),
        )
    else:
        segment_cfg.pop("max_tokens", None)

    raw, _ = await ainvoke_text(
        _anti_detect_segment_prompt(req, retry_guidance),
        segment_cfg,
        system_prompt=_ANTI_DETECT_SEGMENT_SYSTEM,
        session_id=segment_cfg.get("session_id") or None,
        task_name="anti_detect_segment_rewrite",
        extra_metadata={
            "chapter_id": req.chapter_id,
            "rewrite_attempt": rewrite_attempt,
            "segment_count": len(req.calibration_segments),
        },
        use_session_history=False,
    )
    data = repair_json(raw.strip())
    if not isinstance(data, dict) or not isinstance(data.get("replacements"), list):
        raise LLMSemanticOutputError("局部改写器未返回有效 replacements JSON")

    records: dict[int, dict] = {}
    for record in data["replacements"][:len(req.calibration_segments) + 3]:
        if not isinstance(record, dict):
            continue
        index = record.get("replacement_index")
        if isinstance(index, int) and index not in records:
            records[index] = record

    replacements: list[str] = []
    constraint_issues: list[str] = []
    constraints = segment_constraints
    for index, (segment, constraint) in enumerate(
        zip(req.calibration_segments, constraints), start=1,
    ):
        record = records.get(index)
        if record is None:
            raise LLMSemanticOutputError(f"局部改写缺少第 {index} 个 replacement")
        if segment.scene_beats:
            raw_beats = record.get("scene_beats")
            if not isinstance(raw_beats, list):
                raise LLMSemanticOutputError(f"局部改写第 {index} 段缺少 scene_beats")
            beat_records: dict[int, dict] = {}
            for raw_beat in raw_beats[:len(segment.scene_beats) + 3]:
                if not isinstance(raw_beat, dict):
                    continue
                beat_index = raw_beat.get("beat_index")
                if isinstance(beat_index, int) and beat_index not in beat_records:
                    beat_records[beat_index] = raw_beat
            beat_texts: list[str] = []
            for beat_index, beat in enumerate(segment.scene_beats, start=1):
                beat_record = beat_records.get(beat_index)
                if beat_record is None or not isinstance(beat_record.get("rewritten_text"), str):
                    raise LLMSemanticOutputError(
                        f"局部改写第 {index} 段缺少第 {beat_index} 个 scene beat"
                    )
                beat_text = beat_record["rewritten_text"].strip()
                beat_compact = len(re.sub(r"\s+", "", beat_text))
                if not beat_text:
                    raise LLMSemanticOutputError(
                        f"局部改写第 {index} 段第 {beat_index} 拍为空"
                    )
                if (
                    beat_compact < beat.minimum_compact_chars
                    or beat_compact > beat.maximum_compact_chars
                ):
                    constraint_issues.append(
                        f"局部改写第 {index} 段第 {beat_index} 拍共 {beat_compact} 个去空白字符；"
                        f"必须在 {beat.minimum_compact_chars}-{beat.maximum_compact_chars} 范围内"
                    )
                beat_texts.append(beat_text)
            replacement = "\n\n".join(beat_texts)
        else:
            if not isinstance(record.get("rewritten_text"), str):
                raise LLMSemanticOutputError(f"局部改写缺少第 {index} 个 rewritten_text")
            replacement = record["rewritten_text"].strip()
        source = req.text[segment.start_char_inclusive:segment.end_char_exclusive]
        if not replacement or replacement == source.strip():
            raise LLMSemanticOutputError(f"局部改写第 {index} 段为空或未变化")
        source_chars = len(source)
        replacement_chars = len(replacement)
        replacement_compact = len(re.sub(r"\s+", "", replacement))
        if (
            replacement_chars < constraint["minimum_chars"]
            or replacement_chars > constraint["maximum_chars"]
            or replacement_compact < constraint["minimum_compact_chars"]
            or replacement_compact > constraint["maximum_compact_chars"]
        ):
            constraint_issues.append(
                f"局部改写第 {index} 段共 {replacement_chars} 字、"
                f"{replacement_compact} 个去空白字符；必须分别在 "
                f"{constraint['minimum_chars']}-{constraint['maximum_chars']} 与 "
                f"{constraint['minimum_compact_chars']}-{constraint['maximum_compact_chars']} 范围内"
            )
        if "```" in replacement or "replacement_index" in replacement:
            raise LLMSemanticOutputError(f"局部改写第 {index} 段包含输出包装")
        forbidden_hits = [
            phrase for phrase in req.calibration_forbidden_phrases
            if phrase in replacement
        ]
        if forbidden_hits:
            constraint_issues.append(
                f"局部改写第 {index} 段仍包含本轮禁用短语："
                + "、".join(forbidden_hits[:10])
            )
        replacements.append(replacement)

    rewritten = req.text
    for segment, replacement in reversed(list(zip(req.calibration_segments, replacements))):
        rewritten = (
            rewritten[:segment.start_char_inclusive]
            + replacement
            + rewritten[segment.end_char_exclusive:]
        )
    changes = data.get("changes_made", [])
    if not isinstance(changes, list):
        changes = []
    normalized_changes = [str(item).strip() for item in changes[:10] if str(item).strip()]
    if not normalized_changes:
        normalized_changes = [f"仅重写 {len(replacements)} 个外部检测标记区段"]
    return rewritten, normalized_changes, constraint_issues


@router.post("/anti-detect/rewrite")
async def anti_detect_rewrite(req: AntiDetectRequest):
    """Anti-AI rewrite: de-flavor AI-generated chapter text."""
    if not _has_llm_target(req.llm_config):
        raise HTTPException(status_code=400, detail="llm_config.model and base_url are required for anti-detect rewrite")

    # Measure AI probability before
    _, _, _, _, _, metrics_estimator = _get_analyzers()
    metrics_before = metrics_estimator.estimate(req.text)
    ai_prob_before = metrics_before.get("ai_probability", 0.0)

    try:
        from langchain_core.messages import SystemMessage, HumanMessage

        style_guide = req.style_guide or "保持与原作品一致的风格"
        wordlist_note = ""
        if req.anti_ai_wordlist:
            wordlist_note = f"\n【禁用词汇】以下词汇须替换：{', '.join(req.anti_ai_wordlist[:30])}"
        patterns_note = ""
        if req.banned_patterns:
            patterns_note = f"\n【禁用句式】{'; '.join(req.banned_patterns[:10])}"

        system_prompt = (
            _ANTI_DETECT_SYSTEM
            .replace("{style_guide}", style_guide)
            .replace("{rewrite_mode}", _anti_detect_rewrite_mode(req.intensity))
            .replace("{story_contract}", _anti_detect_story_contract(req))
            .replace("{continuity_context}", _anti_detect_continuity_context(req))
            .replace("{length_contract}", _anti_detect_length_contract(req))
            .replace("{calibration_feedback}", _anti_detect_calibration_feedback(req))
            + wordlist_note + patterns_note
        )
        if req.calibration_forbidden_phrases:
            system_prompt += (
                "\n【本轮硬禁用短语】"
                + "、".join(req.calibration_forbidden_phrases)
                + "\n候选正文不得出现任何一项；原稿已有也必须删除。"
            )

        llm_cfg, _ = _prepare_llm_call(
            req.llm_config,
            task_name="anti_detect_rewrite",
            stable_key=req.chapter_id,
            extra_metadata={"chapter_id": req.chapter_id, "intensity": req.intensity},
        )
        llm_cfg.setdefault("temperature", 0.85)
        llm_cfg.setdefault("max_tokens", 8192)

        segment_mode = bool(req.calibration_segments)
        rewrite_attempt_limit, advanced_start_attempt = _anti_detect_quality_retry_policy(
            llm_cfg,
        )
        rewritten = ""
        changes: list[str] = []
        gate_issues: list[str] = []
        rewrite_attempts = 0
        async with asyncio.timeout(_ANTI_DETECT_REWRITE_TIMEOUT_SECONDS):
            for rewrite_attempt in range(1, rewrite_attempt_limit + 1):
                rewrite_attempts = rewrite_attempt
                attempt_llm_cfg = _anti_detect_attempt_llm_config(
                    llm_cfg, rewrite_attempt, advanced_start_attempt,
                )
                try:
                    if segment_mode:
                        retry_guidance = ""
                        if gate_issues:
                            retry_guidance = "上一版未通过硬门禁：" + "；".join(gate_issues)
                        rewritten, changes, segment_gate_issues = await _rewrite_calibration_segments(
                            req,
                            attempt_llm_cfg,
                            rewrite_attempt=rewrite_attempt,
                            retry_guidance=retry_guidance,
                        )
                    else:
                        instruction = _anti_detect_instruction(req.intensity)
                        if gate_issues:
                            instruction += "\n" + _anti_detect_retry_guidance(req, gate_issues)
                        rewritten, changes = await _rewrite_complete_text(
                            req.text,
                            attempt_llm_cfg,
                            system_prompt=system_prompt,
                            task_name="anti_detect_rewrite",
                            instruction=instruction,
                            metadata={
                                "chapter_id": req.chapter_id,
                                "intensity": req.intensity,
                                "rewrite_attempt": rewrite_attempt,
                                "rewrite_attempt_limit": rewrite_attempt_limit,
                            },
                        )
                except LLMSemanticOutputError as exc:
                    gate_issues = [_bounded_contract_issue(exc)]
                    continue
                gate_issues = segment_gate_issues if segment_mode else []
                gate_issues.extend(_anti_detect_candidate_issues(req, rewritten))
                if not gate_issues and req.contract_verification_mode == "required":
                    gate_issues = await _anti_detect_contract_issues(
                        req, rewritten, attempt_llm_cfg, rewrite_attempt=rewrite_attempt,
                    )
                if not gate_issues:
                    break
        if gate_issues and not (req.return_best_effort and rewritten):
            raise LLMSemanticOutputError(
                f"anti-detect rewrite failed bounded quality gates after {rewrite_attempts} attempts: "
                + "; ".join(gate_issues)
            )
    except LLMProviderError:
        # Let the application-level handler preserve the structured 401/403
        # provider configuration contract. Wrapping it here would make a
        # fixable profile error look like an opaque rewrite failure.
        raise
    except LLMSemanticOutputError:
        raise
    except RewriteInputLimitError as exc:
        raise HTTPException(status_code=422, detail=str(exc)) from exc
    except HTTPException:
        raise
    except TimeoutError as exc:
        raise HTTPException(
            status_code=504,
            detail="anti-detect rewrite exceeded its bounded time limit",
        ) from exc
    except Exception as exc:
        logger.error("Anti-detect rewrite failed: %s", type(exc).__name__)
        raise HTTPException(
            status_code=502,
            detail="anti-detect rewrite service failed",
        ) from exc

    _, _, _, _, _, me = _get_analyzers()
    metrics_after = me.estimate(rewritten)
    ai_prob_after = metrics_after.get("ai_probability", 0.0)

    return {
        "original_text": req.text,
        "rewritten_text": rewritten,
        "changes_made": changes,
        "ai_prob_before": ai_prob_before,
        "ai_prob_after": ai_prob_after,
        "rewrite_attempts": rewrite_attempts,
        "contract_verification": req.contract_verification_mode == "required" and "passed" or "deferred",
        "calibration_segments_rewritten": len(req.calibration_segments),
        "preserved_unflagged_text": bool(req.calibration_segments),
        "quality_gate_passed": not gate_issues,
        "quality_gate_issues": gate_issues,
        "best_effort": bool(gate_issues and req.return_best_effort),
    }


# ═══════════════════════════════════════════════════════════════════════════════
# NARRATIVE REVISE (叙事修复)
# ═══════════════════════════════════════════════════════════════════════════════

_NARRATIVE_REVISE_SYSTEM = """你是一位专业的网文编辑，擅长根据审核报告精准修复章节中的叙事问题。

修改原则：
1. 只修改审核报告指出的具体问题，不过度改写
2. 保持情节连贯性，修复逻辑漏洞
3. 保持人物性格一致，根据人设调整对话和行为
4. 修正时间线矛盾，不改变核心情节走向
5. 保持原有文风
6. 严禁使用分点作答格式（首先、其次、然后、最后等）
7. 严禁使用学术化表述（一方面...另一方面、综上所述、总而言之等）

输出严格JSON格式：{"rewritten_text": "...修改后全文...", "changes_made": ["修改说明1", "修改说明2"]}"""


@router.post("/narrative-revise")
async def narrative_revise(req: NarrativeReviseRequest):
    """Targeted narrative revision based on audit report failing dimensions."""
    if not _has_llm_target(req.llm_config):
        raise HTTPException(status_code=400, detail="llm_config.model and base_url are required for narrative revision")

    try:
        from langchain_core.messages import SystemMessage, HumanMessage

        dims_note = ""
        if req.failing_dimensions:
            dims_note = f"\n\n《审核失败维度》: {', '.join(req.failing_dimensions)}"
        issues_note = ""
        if req.top_issues:
            issues_note = "\n《具体问题》:\n" + "\n".join(f"- {issue}" for issue in req.top_issues[:10])

        llm_cfg, _ = _prepare_llm_call(
            req.llm_config,
            task_name="narrative_revise",
            stable_key=req.chapter_id,
            extra_metadata={"chapter_id": req.chapter_id, "issue_count": len(req.top_issues)},
        )
        llm_cfg.setdefault("temperature", 0.5)
        llm_cfg.setdefault("max_tokens", 8192)

        instruction = (
            "只修复下列审核问题，不得省略未命中的情节、人物状态或段落："
            f"{dims_note}{issues_note}"
        )
        rewritten, changes = await _rewrite_complete_text(
            req.chapter_text,
            llm_cfg,
            system_prompt=_NARRATIVE_REVISE_SYSTEM,
            task_name="narrative_revise",
            instruction=instruction,
            metadata={"chapter_id": req.chapter_id, "issue_count": len(req.top_issues)},
        )

    except LLMProviderError:
        raise
    except LLMSemanticOutputError:
        raise
    except RewriteInputLimitError as exc:
        raise HTTPException(status_code=422, detail=str(exc)) from exc
    except HTTPException:
        raise
    except Exception as exc:
        logger.error("Narrative revision failed: %s", type(exc).__name__)
        raise HTTPException(
            status_code=502,
            detail="narrative revision service failed",
        ) from exc

    return {
        "original_text": req.chapter_text,
        "rewritten_text": rewritten,
        "changes_made": changes,
    }


# ═══════════════════════════════════════════════════════════════════════════════
# CREATIVE BRIEF → STORY BIBLE + BOOK RULES
# ═══════════════════════════════════════════════════════════════════════════════

_BRIEF_SYSTEM = """你是一位资深网文策划，擅长从零碎的创意简报生成完整的故事设定和写作规则。

根据用户提供的创作简报，生成：
1. 世界圣经（world_bible）：完整的世界观、核心人物、规则体系
2. 创作规则（rules_content）：故事的创作约束和基本规律
3. 风格指南（style_guide）：文风、叙事视角、节奏要求
4. AI禁用词列表（anti_ai_wordlist）：该书应该避免的AI味表达词汇
5. 禁用句式（banned_patterns）：该书风格中应避免的句式模式

返回严格的JSON格式（world_bible内所有字段必须为字符串，多项内容用"；"分隔）：
{
  "world_bible": {
    "world_overview": "世界观综合描述文字",
    "power_system": "力量体系描述（文字描述，不使用嵌套对象）",
    "main_characters": "角色1（主角）：背景简介；角色2（配角）：背景简介",
    "key_locations": "地点1；地点2；地点3",
    "core_conflicts": "核心冲突1；核心冲突2",
    "world_rules": "规则1；规则2；规则3",
    "prohibited": "禁止内容1；禁止内容2"
  },
  "rules_content": "创作规则的详细描述文本",
  "style_guide": "风格指南描述文本",
  "anti_ai_wordlist": ["词1", "词2", "词3"],
  "banned_patterns": ["句式1", "句式2"]
}

确保world_bible详尽、rules_content具体可操作、style_guide有针对性。禁止输出JSON以外的内容。"""


@router.post("/creative-brief")
async def generate_creative_brief(req: CreativeBriefRequest):
    """Generate story_bible + book_rules from a creative brief document."""
    if not _has_llm_target(req.llm_config):
        raise HTTPException(status_code=400, detail="llm_config.model and base_url are required")

    try:
        from langchain_core.messages import SystemMessage, HumanMessage

        llm_cfg, _ = _prepare_llm_call(
            req.llm_config,
            task_name="creative_brief",
            extra_metadata={"genre": req.genre},
        )
        llm_cfg.setdefault("temperature", 0.7)
        llm_cfg.setdefault("max_tokens", 8192)

        brief_excerpt = _truncate_for_llm(
            req.brief_text,
            llm_cfg,
            default_max_tokens=8192,
            min_chars=2500,
            max_chars=6000,
            overhead_chars=len(req.genre) + 16,
        )

        human_content = f"【题材】{req.genre}\n\n【创作简报】\n{brief_excerpt}"
        raw, _ = await ainvoke_text(
            human_content,
            llm_cfg,
            system_prompt=_BRIEF_SYSTEM,
            session_id=llm_cfg.get("session_id") or None,
            task_name="creative_brief",
            extra_metadata={"genre": req.genre},
        )
        raw = raw.strip()
        if raw.startswith("```"):
            raw = re.sub(r"^```[a-z]*\n?", "", raw)
            raw = re.sub(r"\n?```$", "", raw)

        result = repair_json(raw)
        if not result:
            logger.error(
                "generate_creative_brief: repair_json returned empty | raw_length=%d",
                len(raw),
            )
            raise LLMSemanticOutputError("creative brief model returned no valid JSON object")
        return result

    except LLMProviderError:
        raise
    except LLMSemanticOutputError:
        raise
    except HTTPException:
        raise
    except Exception as exc:
        logger.error("Creative brief generation failed: %s", type(exc).__name__)
        raise HTTPException(
            status_code=502,
            detail="creative brief generation service failed",
        ) from exc
