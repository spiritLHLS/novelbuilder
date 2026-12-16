"""
Context Assembler Node — builds the runtime evidence pack.

The evidence pack is arranged as:
  ANCHOR_TOP    → durable canon: world rules + character cores
  CONTEXT_MID   → continuity evidence: summaries, style samples, graph facts
  ANCHOR_BOTTOM → current chapter contract + craft constraints

This replaces the older paragraph-cache/two-lane framing with one contract:
every generated scene must cite canon, continuity, and the current outline.
"""
from __future__ import annotations

import json
import logging
import re
from typing import Any

from agent.state import AgentState, WorldContext, NarrativeContext
from agent.language import writing_language_instruction

logger = logging.getLogger(__name__)


def _truncate_text(text: str, max_chars: int) -> str:
    text = " ".join(str(text).split())
    if max_chars <= 0:
        return ""
    if len(text) <= max_chars:
        return text
    return text[: max_chars - 1].rstrip() + "…"


def _extract_focus_terms(*texts: str) -> list[str]:
    raw_terms = re.findall(r"[\u4e00-\u9fffA-Za-z0-9]{2,12}", " ".join(texts))
    stop_terms = {
        "本章", "章节", "继续", "下一章", "当前", "要求", "描写", "情节", "角色", "写作",
        "请继续写下一章", "继续写下一章",
    }
    terms: list[str] = []
    for term in raw_terms:
        if term in stop_terms or term in terms:
            continue
        terms.append(term)
        if len(terms) >= 12:
            break
    return terms


def _focus_score(text: str, focus_terms: list[str]) -> int:
    lower = text.lower()
    return sum(lower.count(term.lower()) for term in focus_terms if term)


def _compress_ranked_items(
    items: list[str],
    *,
    limit: int,
    per_item_chars: int,
    focus_terms: list[str],
) -> list[str]:
    ranked: list[tuple[int, int, str]] = []
    seen: set[str] = set()
    for idx, item in enumerate(items):
        clean = _truncate_text(str(item).strip(), per_item_chars)
        if not clean or clean in seen:
            continue
        seen.add(clean)
        ranked.append((_focus_score(clean, focus_terms), idx, clean))
    ranked.sort(key=lambda it: (-it[0], it[1]))
    return [item for _, _, item in ranked[:limit]]


def _take_with_budget(parts: list[str], max_chars: int) -> str:
    if max_chars <= 0:
        return ""
    used = 0
    selected: list[str] = []
    for part in parts:
        if not part:
            continue
        remaining = max_chars - used
        if remaining <= 0:
            break
        clipped = part if len(part) <= remaining else _truncate_text(part, remaining)
        if not clipped:
            continue
        selected.append(clipped)
        used += len(clipped) + 2
    return "\n\n".join(selected)


def _prioritize_characters(chars: list[dict], focus_terms: list[str], limit: int) -> list[dict]:
    ranked: list[tuple[int, int, dict]] = []
    for idx, char in enumerate(chars):
        rel_names = " ".join(str(rel.get("target_name", "")) for rel in char.get("relations", []))
        text = f"{char.get('name', '')} {char.get('role', '')} {char.get('traits', '')} {rel_names}"
        role_boost = 3 if char.get("role") in {"protagonist", "mentor", "antagonist"} else 0
        relation_boost = min(len(char.get("relations", [])), 3)
        ranked.append((_focus_score(text, focus_terms) + role_boost + relation_boost, idx, char))
    ranked.sort(key=lambda it: (-it[0], it[1]))
    return [char for _, _, char in ranked[:limit]]


def _fmt_character_cores(chars: list[dict], trait_chars: int = 160) -> str:
    if not chars:
        return ""
    lines = []
    for c in chars:
        rel_str = ""
        if c.get("relations"):
            visible = [r for r in c["relations"] if r.get("target_name")][:3]
            rel_str = "；".join(
                f"{r['rel_type']}→{r['target_name']}" for r in visible
            )
        lines.append(
            f"• {c['name']}（{c.get('role', '')}）：{_truncate_text(c.get('traits', ''), trait_chars)}。"
            + (f" 关系：{rel_str}" if rel_str else "")
        )
    return "\n".join(lines)


def _fmt_list(items: list[str], prefix: str = "• ") -> str:
    return "\n".join(f"{prefix}{item}" for item in items if item)


def _as_positive_int(value: Any, default: int = 0) -> int:
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return default
    return parsed if parsed > 0 else default


def _context_char_budget(llm_cfg: dict[str, Any]) -> int:
    explicit = _as_positive_int(llm_cfg.get("context_char_budget"))
    if explicit:
        return min(250_000, max(8_000, explicit))

    context_window = _as_positive_int(llm_cfg.get("context_window"))
    if not context_window:
        return 14_000
    output_reserve = _as_positive_int(llm_cfg.get("max_tokens"), 8_192)
    # Chinese prose is commonly near one character per token. Keep a fixed
    # safety margin for message wrappers, reasoning metadata, and retries.
    available_tokens = context_window - output_reserve - 8_192
    return min(180_000, max(14_000, available_tokens))


def _style_profile_text(style_profile: dict[str, Any], max_chars: int) -> str:
    safe = {
        key: value for key, value in style_profile.items()
        if key.lower() not in {
            "api_key", "base_url", "authorization", "password", "secret",
            "access_token", "refresh_token",
        } and value not in (None, "", [], {})
    }
    if not safe:
        return ""
    return _truncate_text(
        json.dumps(safe, ensure_ascii=False, separators=(",", ":")), max_chars
    )


def assemble_context_node(state: AgentState) -> dict[str, Any]:
    """
    Assemble the runtime evidence pack.
    Populates anchor_top, context_middle, anchor_bottom.
    """
    world: WorldContext = state.get("world_track", {})
    narrative: NarrativeContext = state.get("narrative_track", {})
    outline_hint = state.get("outline_hint", "")
    user_prompt = state.get("user_prompt", "")
    style_profile = state.get("style_profile") or {}
    long_term = state.get("long_term_facts", [])
    short_term = state.get("short_term_paragraphs", [])
    llm_cfg = state.get("llm_config") or {}
    language = state.get("language", "zh-CN")
    focus_terms = _extract_focus_terms(outline_hint or "", user_prompt or "")

    total_budget = _context_char_budget(llm_cfg)
    top_budget = max(2_500, int(total_budget * 0.32))
    middle_budget = max(3_500, int(total_budget * 0.43))
    bottom_budget = max(2_800, total_budget - top_budget - middle_budget)
    scale = max(1.0, min(10.0, total_budget / 14_000))

    # ── durable canon (anchor top) ───────────────────────────────────────────
    top_parts: list[str] = []

    rules = _compress_ranked_items(
        world.get("constitution_rules", []),
        limit=min(24, 8 + int(scale * 2)),
        per_item_chars=min(500, 100 + int(scale * 40)),
        focus_terms=[],
    )
    if rules:
        top_parts.append("【世界宪法·不变规则】\n" + _fmt_list(rules))

    char_cores = _prioritize_characters(
        world.get("character_cores", []),
        focus_terms,
        limit=min(24, 6 + int(scale * 2)),
    )
    if char_cores:
        top_parts.append(
            "【核心角色设定】\n"
            + _fmt_character_cores(char_cores, min(700, 140 + int(scale * 60)))
        )

    foresh = _compress_ranked_items(
        world.get("foreshadowing_active", []),
        limit=min(24, 5 + int(scale * 2)),
        per_item_chars=min(500, 100 + int(scale * 35)),
        focus_terms=focus_terms,
    )
    if foresh:
        top_parts.append("【待回收伏笔】\n" + _fmt_list(foresh))

    world_bible = _truncate_text(
        world.get("world_bible_summary", ""),
        min(60_000, max(2_000, int(top_budget * 0.64))),
    )
    if world_bible:
        top_parts.append("【世界设定原典·关系数据库基线】\n" + world_bible)

    # Genre constraint (if available)
    genre = style_profile.get("genre", "")
    if genre:
        top_parts.append(f"【题材约束】本作品为{genre}题材，严禁出现不属于该题材的元素。")

    anchor_top = _take_with_budget(top_parts, top_budget)

    # ── narrative continuity evidence (context middle) ───────────────────────
    mid_parts: list[str] = []

    immediate_tail = [
        _truncate_text(paragraph, min(2_000, max(700, middle_budget // 18)))
        for paragraph in short_term[-5:]
        if str(paragraph).strip()
    ]
    if immediate_tail:
        mid_parts.append(
            "【上一章末尾原文·直接承接】\n" + "\n\n".join(immediate_tail)
        )

    # Volume arc summary (long-term coherence, compressed)
    volume_arc = _truncate_text(
        narrative.get("current_arc_summary", ""),
        min(30_000, max(800, middle_budget // 3)),
    )
    if volume_arc:
        mid_parts.append("【本卷剧情脉络（压缩摘要）】\n" + volume_arc)

    prior_volumes = _compress_ranked_items(
        narrative.get("prior_volume_summaries", []),
        limit=9,
        per_item_chars=min(8_000, max(800, middle_budget // 10)),
        focus_terms=focus_terms,
    )
    if prior_volumes:
        mid_parts.append("【前卷事实账本】\n" + "\n---\n".join(prior_volumes))

    summaries = _compress_ranked_items(
        narrative.get("recent_chapter_summaries", []),
        limit=min(16, 4 + int(scale * 2)),
        per_item_chars=min(1_200, 420 + int(scale * 80)),
        focus_terms=focus_terms,
    )
    if summaries:
        mid_parts.append(
            "【近期章节摘要（最新优先）】\n"
            + "\n---\n".join(summaries)
        )

    # Long-term facts from graphiti
    if long_term:
        fact_lines = [
            f"• {e.get('name', '')}："
            f"{_truncate_text(e.get('properties', {}).get('fact', ''), min(1_200, 360 + int(scale * 100)))}"
            for e in long_term[:min(32, 12 + int(scale * 2))]
            if e.get("properties", {}).get("fact")
        ]
        if fact_lines:
            mid_parts.append("【图记忆·相关事实】\n" + "\n".join(fact_lines))

    reference_profile = _truncate_text(
        narrative.get("reference_style_profile", ""),
        min(20_000, max(1_000, middle_budget // 5)),
    )
    if reference_profile:
        mid_parts.append(
            "【参考作品抽象技法】\n"
            + reference_profile
            + "\n仅吸收节奏、视角、句法与氛围技法；禁止复用专名、情节、独特意象或原句。"
        )

    style_samples = _compress_ranked_items(
        narrative.get("style_samples", []),
        limit=min(8, 2 + int(scale)),
        per_item_chars=min(1_200, 320 + int(scale * 90)),
        focus_terms=focus_terms,
    )
    if style_samples:
        mid_parts.append(
            "【参考风格证据·仅分析形式】\n"
            + "\n\n".join(style_samples)
            + "\n不得复制其中句子、专名、事件或连续表达。"
        )

    # Plot momentum for continuity (prevents drift)
    plot_momentum = _truncate_text(narrative.get("plot_momentum", ""), 600)
    if plot_momentum:
        mid_parts.append("【当前剧情动量】\n" + plot_momentum)

    context_middle = _take_with_budget(mid_parts, middle_budget)

    # ── ANCHOR BOTTOM: writing instruction + current task ────────────────────
    bottom_parts: list[str] = []

    if outline_hint:
        bottom_parts.append(
            f"【本章大纲】\n{_truncate_text(outline_hint, min(12_000, max(1_400, bottom_budget // 3)))}"
        )

    # Style instruction
    if style_profile:
        style_text = _style_profile_text(
            style_profile, min(12_000, max(1_000, bottom_budget // 4))
        )
        if style_text:
            bottom_parts.append(f"【写作风格要求】\n{style_text}")

    bottom_parts.append(
        "【生成要求】\n"
        "- 内部可用1-3张场景卡抓住本章真正需要的线索；按场景择要记录目标、阻力、信息、关系、承接或断点，不要求六项齐备，也不要输出场景卡\n"
        "- **严格按照【本章大纲】编排情节，不得偏离大纲内容和顺序**\n"
        "- 严格遵守世界宪法中的不变规则\n"
        "- 人物行为必须符合角色设定\n"
        "- 如有待回收伏笔，在合适处自然植入\n"
        "- 内容连贯，与近期章节摘要无矛盾\n"
        "- 新角色、道具和能力必须能从设定、前文或大纲追溯来源；视角人物尚不知道或剧情需要留疑时，不必首次出场就向读者解释\n"
        "- 角色只能使用角色设定中已记录的能力，禁止突然拥有新能力\n"
        "- 场景描写优先服务动作、压力、人物情绪或读者感知；允许少量不解释用途的生活纹理和停顿，但不要堆砌空镜头\n"
        "- 心理深度不等于内心独白篇幅；让触发事件通过选择性注意、避开的念头、误判、对话或动作后果显现，禁止连续自怜、自省、抒情空转\n"
        "- 景物或心理描写一旦不再改变判断、关系、风险或读者理解，就立即停止，不按固定长度补齐\n"
        "- 关键场景至少让信息、目标、关系、冲突或代价中的一项发生变化；过渡场景可以只留下气氛、观察或人物误判，不强行制造事件\n"
        "- 章节停在选择、关系、后果或信息发生变化的位置，禁止总结和展望；断章形式不要连续多章重复\n"
        "- 参考作品只用于学习抽象技法；不得沿用其角色、情节结构、专名、独特意象或连续原句\n"
        "- 每章必须产生本书独有的新行动、新后果和新表达，避免改写参考书已有桥段\n"
        "- 避免AI指纹：看了一眼/心跳漏了一拍/眼眶红了、不是……是……、沉默/安静了X秒、空气中弥漫着XX气味、只剩机器嗡鸣\n"
        "- 生活细节必须匹配人物地域、收入、年龄、习惯和场景目的，不从通用物件清单随机抽取\n"
        "- 代词、句首和句长随视角与场景自然变化，以指代清楚为先；不按比例轮换句长，也不强塞正面或负面情绪\n"
        "- 让关键刺激经过人物偏见、自我辩解或误判，落实为关系变化、行动后果，或人物拒绝改变造成的压力与代价；心理要保留人物不愿承认之处，不写成客观分析，也不要强迫每章发生态度转折或让每个场景重复同一结构\n"
        "- 伏笔和动机可以只给后文可回看验证的异常、矛盾行为或半句话，人物也可以只说自己愿意承认的一半；未到揭示节点时不要把全部逻辑解释清楚，也不要让视角人物无故忽略其必然知道的事实\n"
        "- 段落按动作、视角、信息或情绪转折自然换行，不要把每个短句单独占一段；短段只用于强调、打断和断章\n"
        "- 避免连续提问—回答—解释；对白换人时在读者产生歧义前保持说话者可辨识，允许回避、抢话、答非所问和没说完，旁白不要随后补全双方真实意图\n"
        "- 删除重复解释，尤其避免'没有X，也没有Y'、'不是X，也不是Y'等成对否定模板\n"
        "- 不要用'接下来几天/随后/然后'把关键经历概括成事项清单；人物、关系或局势的重要变化必须落到当场目标、阻力、选择、反应和后果\n"
        f"- {writing_language_instruction(language)}"
    )

    anchor_bottom = _take_with_budget(bottom_parts, bottom_budget)

    logger.debug(
        "Context assembled: top=%d chars, mid=%d chars, bottom=%d chars",
        len(anchor_top), len(context_middle), len(anchor_bottom),
    )

    return {
        "anchor_top": anchor_top,
        "context_middle": context_middle,
        "anchor_bottom": anchor_bottom,
    }
