"""
Quality Check Node — evaluates the draft against:
  1. World rule compliance (heuristic keyword check)
  2. Length adequacy
  3. Character name consistency
  4. Genre compliance (forbidden elements detection)
  5. Repetition detection (cross-chapter similarity)
  6. Ending quality (detect AI-style endings)
  7. Entity provenance (new characters/items must have sources)

Returns quality_score (0.0-1.0) and quality_issues list.
Chapter generation is diagnostic-only here: the Go service owns the single
durable three-attempt draft-to-final cycle. Other interactive agent tasks may
still use this node's bounded retry loop.
"""
from __future__ import annotations

import logging
import re
from collections import Counter
from typing import Any, Literal

from agent.state import AgentState
from agent.language import is_chinese_language
from agent.prose_quality import check_ai_fingerprints, split_narrative_paragraphs

logger = logging.getLogger(__name__)

# AI-style ending patterns to detect
_AI_ENDING_PATTERNS = [
    r"而这一切[，,]?才刚刚开始",
    r"更大的[风暴挑战危机考验].*即将",
    r"命运的齿轮.*转动",
    r"新的篇章.*展开",
    r"故事.*还在继续",
    r"他[她]?知道.*未来.*不会.*平静",
    r"一切.*归于平静",
    r"夜.*深了.*回到.*[房间住处]",
    r"他[她]?不知道的是",
    r"[月星]光.*洒[落下在].*[大地身上脸上]",
    r"这只是.*开始",
    r"[黎明曙光].*即将.*[到来来临降临]",
]
_AI_ENDING_RE = [re.compile(p) for p in _AI_ENDING_PATTERNS]

# Genre-specific forbidden element keywords
_GENRE_FORBIDDEN = {
    "西幻": ["修炼", "丹药", "灵石", "宗门", "渡劫", "飞升", "灵气", "元神", "金丹", "内功",
             "系统面板", "系统提示", "等级提升", "经验值", "技能树", "任务面板"],
    "玄幻": ["精灵族", "矮人", "兽人", "骑士团", "魔杖", "咒语", "手机", "电脑", "枪械",
             "系统面板", "系统提示", "经验值", "技能树", "任务面板"],
    "末世": ["修炼", "丹药", "灵石", "宗门", "精灵", "矮人", "魔法阵", "咒语",
             "系统面板", "系统提示", "等级提升", "经验值"],
    "科幻": ["修炼", "丹药", "灵石", "功法", "飞升", "魔法", "咒语", "魔杖",
             "系统面板", "系统提示", "等级提升"],
    "都市": ["修炼飞升", "魔法", "精灵", "星际", "末世灾变", "系统面板", "系统提示"],
}

# Common "system/framework" keywords that break immersion in non-game genres
_SYSTEM_BREAK_KEYWORDS = [
    "系统面板", "系统提示", "任务面板", "经验值", "技能树", "技能点", "属性面板",
    "等级提升", "升级提示", "成就解锁", "刷新冷却", "技能冷却", "buff", "debuff",
    "HP", "MP", "装备栏", "背包空间", "物品栏",
]

# AI high-frequency words
_AI_FLAVOR_WORDS = [
    "微微", "缓缓", "淡淡", "默默", "不禁", "不由得",
    "仿佛", "似乎", "好像", "嘴角勾起", "眼中闪过一丝",
    "看了一眼", "心跳漏了一拍", "眼眶红了", "空气中弥漫着",
    "嗡鸣声",
]


def _check_ai_fingerprints(draft: str) -> tuple[float, list[str]]:
    return check_ai_fingerprints(draft)


def _check_ai_ending(draft: str) -> list[str]:
    """Check if the chapter has an AI-style ending."""
    issues = []
    # Check last 300 chars
    tail = draft[-300:] if len(draft) > 300 else draft
    for pattern in _AI_ENDING_RE:
        if pattern.search(tail):
            issues.append(f"AI式结尾：检测到模式 '{pattern.pattern[:30]}…'")
            break
    # Check for summary/outlook paragraphs at the end
    paragraphs = [p.strip() for p in draft.split("\n") if p.strip()]
    if paragraphs:
        last_para = paragraphs[-1]
        # Ending paragraph too long suggests summary
        if len(last_para) > 150:
            issues.append("结尾段落过长（>150字），疑似总结段或展望段")
    return issues


def _split_narrative_paragraphs(draft: str) -> list[str]:
    return split_narrative_paragraphs(draft)


def _check_paragraph_fragmentation(draft: str) -> tuple[float, list[str]]:
    if len(draft.strip()) < 2500:
        return 0.0, []
    paragraphs = _split_narrative_paragraphs(draft)
    if len(paragraphs) < 36:
        return 0.0, []
    lengths = [len(part) for part in paragraphs]
    average = sum(lengths) / len(lengths)
    short_ratio = sum(length <= 60 for length in lengths) / len(lengths)
    fragmented = average <= 72 and short_ratio >= 0.72
    oversegmented = len(paragraphs) >= 48 and average <= 75
    if not fragmented and not oversegmented:
        return 0.0, []
    detail = (
        f"{short_ratio:.0%}的段落不超过60字"
        if fragmented
        else "段落密度接近逐句换行"
    )
    return 0.2, [
        f"段落过度碎片化：{len(paragraphs)}段，平均{average:.0f}字，"
        f"{detail}"
    ]


_ORPHANED_PUNCTUATION_RE = re.compile(r"^[，,。；;：:！？!?、]")


def _check_paragraph_syntax_fragments(draft: str) -> tuple[float, list[str]]:
    issues: list[str] = []
    for index, paragraph in enumerate(_split_narrative_paragraphs(draft), start=1):
        if _ORPHANED_PUNCTUATION_RE.match(paragraph):
            issues.append(
                f"第{index}段以孤立标点开头，疑似生成或后处理拼接造成语法残句：{paragraph[:72]}"
            )
            if len(issues) == 3:
                break
    return min(0.45, len(issues) * 0.2), issues


_DIALOGUE_RE = re.compile(r"[“\"「『]([^”\"」』]+)[”\"」』]")


def _check_dialogue_structure(draft: str) -> tuple[float, list[str]]:
    """Flag only high-confidence dialogue overuse and interrogation chains."""
    if len(draft.strip()) < 1500:
        return 0.0, []
    utterances = [match.group(1).strip() for match in _DIALOGUE_RE.finditer(draft)]
    if len(utterances) < 8:
        return 0.0, []

    visible_chars = len(re.sub(r"\s+", "", draft))
    dialogue_chars = sum(len(re.sub(r"\s+", "", item)) for item in utterances)
    ratio = dialogue_chars / max(1, visible_chars)
    issues: list[str] = []
    penalty = 0.0
    if len(utterances) >= 12 and ratio >= 0.65:
        issues.append(f"对白占正文约{ratio:.0%}，存在用对话代替叙事和心理因果的风险")
        penalty += 0.12

    question_count = sum("？" in item or "?" in item for item in utterances)
    if len(utterances) >= 10 and question_count >= 6 and question_count / len(utterances) >= 0.45:
        issues.append(
            f"{len(utterances)}轮对白中有{question_count}轮提问，疑似连续提问—回答—解释"
        )
        penalty += 0.1

    paragraphs = _split_narrative_paragraphs(draft)
    longest_dialogue_only_run = 0
    current_run = 0
    for paragraph in paragraphs:
        outside = _DIALOGUE_RE.sub("", paragraph).strip(" \t\r\n，,。！？!?：:；;…—-")
        if _DIALOGUE_RE.search(paragraph) and not outside:
            current_run += 1
            longest_dialogue_only_run = max(longest_dialogue_only_run, current_run)
        else:
            current_run = 0
    if longest_dialogue_only_run >= 6:
        issues.append(
            f"连续{longest_dialogue_only_run}个纯对白段缺少动作、称谓或视角锚点，说话者可能难辨"
        )
        penalty += 0.1
    return min(0.25, penalty), issues


def _check_genre_compliance(draft: str, style_profile: dict | None) -> tuple[float, list[str]]:
    """Check for genre-breaking elements. Returns (penalty, issues)."""
    if not style_profile:
        return 0.0, []
    genre = style_profile.get("genre", "")
    if not genre:
        return 0.0, []

    issues = []
    penalty = 0.0

    # Check genre-specific forbidden words
    forbidden = _GENRE_FORBIDDEN.get(genre, [])
    hits = [w for w in forbidden if w in draft]
    if hits:
        penalty += min(0.3, len(hits) * 0.08)
        issues.append(f"题材违规（{genre}）：出现禁入元素 {', '.join(hits[:5])}")

    # Check system/framework keywords for non-game genres
    if genre != "游戏":
        sys_hits = [w for w in _SYSTEM_BREAK_KEYWORDS if w in draft]
        if sys_hits:
            penalty += min(0.3, len(sys_hits) * 0.1)
            issues.append(f"打破沉浸感：出现系统/框架描写 {', '.join(sys_hits[:5])}")

    return penalty, issues


def _split_sentences(text: str) -> list[str]:
    return [sentence.strip() for sentence in re.split(r'[。！？…\.!?]+', text) if sentence.strip()]


def _check_repetition(
    draft: str,
    recent_summaries: list[str],
    *,
    include_character_ngrams: bool = True,
) -> tuple[float, list[str]]:
    """Check for repetitive content within the chapter and against recent chapters."""
    issues = []
    penalty = 0.0

    # Internal repetition: check for repeated sentence starters
    sentences = [sentence for sentence in _split_sentences(draft) if len(sentence) > 5]
    starters = [s[:3] for s in sentences if len(s) >= 3]
    start_counts = Counter(starters)
    repeated = [(k, v) for k, v in start_counts.items() if v >= 5]
    if repeated:
        penalty += min(0.2, len(repeated) * 0.05)
        repeated_starters = "、".join(f'"{key}"×{count}' for key, count in repeated[:3])
        issues.append(f"句式开头高度重复：{repeated_starters}")

    # Internal repetition: check for repeated phrases (4+ chars appearing 3+ times)
    if include_character_ngrams and len(draft) > 500:
        # Extract 4-gram phrases
        chars = list(draft.replace("\n", "").replace(" ", ""))
        ngrams = Counter()
        for i in range(len(chars) - 3):
            gram = "".join(chars[i:i+4])
            # Skip common particles
            if not re.match(r'^[的了在是和与而且但]', gram):
                ngrams[gram] += 1
        high_repeat = [(k, v) for k, v in ngrams.items() if v >= 4]
        if len(high_repeat) > 5:
            penalty += 0.1
            top3 = sorted(high_repeat, key=lambda x: -x[1])[:3]
            repeated_phrases = "、".join(f'"{phrase}"×{count}' for phrase, count in top3)
            issues.append(f"短语重复过多：{repeated_phrases}")

    # Cross-chapter repetition: check key phrases against recent summaries
    if recent_summaries:
        summary_text = " ".join(recent_summaries)
        # Check if current draft repeats specific plot elements from summaries
        # (heuristic: long shared substrings)
        draft_sentences = set(sentence for sentence in _split_sentences(draft) if len(sentence) > 15)
        summary_sentences = set(sentence for sentence in _split_sentences(summary_text) if len(sentence) > 15)
        overlap = draft_sentences & summary_sentences
        if overlap:
            penalty += min(0.2, len(overlap) * 0.1)
            issues.append(f"与前文内容雷同：发现{len(overlap)}处重复情节描述")

    return penalty, issues


def _check_entity_provenance(draft: str, state: AgentState) -> tuple[float, list[str]]:
    """Check that characters and items mentioned in draft have known origins."""
    issues = []
    penalty = 0.0

    # Get known character names
    world_track = state.get("world_track") or {}
    char_cores = world_track.get("character_cores", [])
    known_names = set()
    for c in char_cores:
        name = c.get("name", "")
        if name:
            known_names.add(name)

    # Check for "system" appearance patterns that suggest unjustified entities
    # Pattern: 他/她拿出了一把/一件/一个 + noun (without prior mention)
    conjured_patterns = [
        r"[他她](?:拿出|取出|掏出|亮出)(?:了)?(?:一把|一件|一个|一柄|一块|一枚)",
    ]
    for pat in conjured_patterns:
        matches = re.findall(pat, draft)
        if len(matches) > 2:
            penalty += 0.1
            issues.append(f"道具凭空出现过多（{len(matches)}处'拿出/取出'描写），需交代来源")

    return penalty, issues


def quality_check_node(state: AgentState) -> dict[str, Any]:
    """Multi-dimensional quality check with heuristics."""
    draft = state.get("draft", "")
    task_type = state.get("task_type", "generate_chapter")
    is_chat = task_type == "chapter_context_chat"
    is_inline_continue = task_type == "chapter_continue_inline"
    retry_count = state.get("retry_count", 0)
    max_retries = state.get("max_retries", 2)
    min_quality_score = max(0.5, min(1.0, float(state.get("min_quality_score", 0.7))))
    style_profile = state.get("style_profile") or {}
    narrative_track = state.get("narrative_track") or {}
    chinese_language = is_chinese_language(state.get("language", "zh-CN"))

    issues: list[str] = []
    score = 1.0

    # ── 1. Length check ───────────────────────────────────────────────────────
    word_count = len(draft.strip())
    minimum_chars = 2 if is_chat else (120 if is_inline_continue else 500)
    if word_count < minimum_chars:
        issues.append(f"篇幅过短（{word_count}字，要求至少{minimum_chars}字）")
        score -= 0.4

    # ── 2. Placeholder / degenerate output ────────────────────────────────────
    if "TODO" in draft or draft.count("…") > 10:
        issues.append("草稿包含占位符或省略号过多")
        score -= 0.3

    # ── 3. AI-style ending detection ──────────────────────────────────────────
    if chinese_language and not is_chat and not is_inline_continue:
        ending_issues = _check_ai_ending(draft)
        if ending_issues:
            issues.extend(ending_issues)
            score -= 0.15

    # ── 4. Genre compliance ───────────────────────────────────────────────────
    if chinese_language and not is_chat:
        genre_penalty, genre_issues = _check_genre_compliance(draft, style_profile)
        if genre_issues:
            issues.extend(genre_issues)
            score -= genre_penalty

    # ── 5. Repetition detection ───────────────────────────────────────────────
    if not is_chat:
        recent_summaries = narrative_track.get("recent_chapter_summaries", [])
        rep_penalty, rep_issues = _check_repetition(
            draft,
            recent_summaries,
            include_character_ngrams=chinese_language,
        )
        if rep_issues:
            issues.extend(rep_issues)
            score -= rep_penalty

    # ── 6. Entity provenance ──────────────────────────────────────────────────
    if chinese_language and not is_chat:
        ent_penalty, ent_issues = _check_entity_provenance(draft, state)
        if ent_issues:
            issues.extend(ent_issues)
            score -= ent_penalty

    # ── 7. AI flavor words ────────────────────────────────────────────────────
    if chinese_language and not is_chat:
        flavor_hits = []
        for word in _AI_FLAVOR_WORDS:
            count = draft.count(word)
            if count > 2:
                flavor_hits.append(f"{word}×{count}")
        if flavor_hits:
            score -= min(0.15, len(flavor_hits) * 0.03)
            issues.append(f"AI高频词过多：{', '.join(flavor_hits[:5])}")

    # ── 8. Forum-observed AI fingerprints ────────────────────────────────────
    if chinese_language and not is_chat:
        fp_penalty, fp_issues = _check_ai_fingerprints(draft)
        if fp_issues:
            score -= fp_penalty
            issues.extend(fp_issues[:6])

    # ── 9. Paragraph readability ──────────────────────────────────────────────
    if not is_chat and not is_inline_continue:
        syntax_penalty, syntax_issues = _check_paragraph_syntax_fragments(draft)
        if syntax_issues:
            score -= syntax_penalty
            issues.extend(syntax_issues)

        paragraph_penalty, paragraph_issues = _check_paragraph_fragmentation(draft)
        if paragraph_issues:
            score -= paragraph_penalty
            issues.extend(paragraph_issues)

        dialogue_penalty, dialogue_issues = _check_dialogue_structure(draft)
        if dialogue_issues:
            score -= dialogue_penalty
            issues.extend(dialogue_issues)

    score = max(0.0, min(1.0, score))

    # ── Determine outcome ─────────────────────────────────────────────────────
    accept = score >= min_quality_score

    # A generated chapter is persisted as attempt one and reviewed by the Go
    # four-role quality gate. Retrying it here would create a second hidden
    # budget before that durable cycle and could produce more than three whole
    # chapter versions. Keep these findings as diagnostics for the unified gate.
    if accept or task_type == "generate_chapter":
        return {
            "quality_score": score,
            "quality_issues": issues,
            "final_text": draft,
            "done": True,
        }
    if retry_count >= max_retries:
        issue_text = "；".join(issues[:6]) or "未达到质量阈值"
        return {
            "quality_score": score,
            "quality_issues": issues,
            "done": False,
            "error": (
                f"quality gate failed after {max_retries + 1} attempt(s): "
                f"score={score:.2f}, required={min_quality_score:.2f}; {issue_text}"
            ),
        }

    logger.info(
        "Quality check failed (score=%.2f, required=%.2f, retry=%d/%d): %s",
        score, min_quality_score, retry_count, max_retries, issues,
    )
    return {
        "quality_score": score,
        "quality_issues": issues,
        "retry_count": retry_count + 1,
        "done": False,
    }


def should_retry(state: AgentState) -> Literal["retry", "done", "error"]:
    """Conditional edge: decide whether to regenerate or finish."""
    if state.get("error"):
        return "error"
    if state.get("done", False):
        return "done"
    return "retry"
