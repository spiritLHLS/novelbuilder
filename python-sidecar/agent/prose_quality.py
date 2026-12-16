from __future__ import annotations

import re
from dataclasses import dataclass


@dataclass(frozen=True)
class FingerprintHit:
    label: str
    count: int
    hard: bool


_AI_FINGERPRINT_SPECS = (
    (re.compile(r"看了一眼|心跳漏了一拍|眼眶红了|眼眶一红"), "三件套情绪反应", 2, 4),
    (re.compile(r"不是[………\.]{1,3}是|不是[^。！？]{0,12}而是|不是[^。！？，,]{0,12}[，,]是"), "不是……是……模板", 2, 4),
    (re.compile(r"(?:沉默|安静)[了得]?[\d一二三四五六七八九十半两]*秒|愣了一下|顿了顿"), "机械停顿", 3, 6),
    (re.compile(r"空气中弥漫着.{0,16}(?:气味|味道|香气)|(?:空调|显示器|机械|冰箱|机器).{0,12}(?:嗡鸣|嗡嗡)"), "环境套话", 1, 3),
    (re.compile(r"一股.{0,12}(?:涌上|涌入)心头|心中暗道|眼中闪过一丝|嘴角.{0,4}勾起.{0,6}弧度"), "抽象情绪包装", 1, 3),
    (re.compile(r"没有[^。！？\n]{0,20}[，,；;][^。！？\n]{0,8}(?:也|更)?没有|不是[^。！？\n]{1,18}[，,；;]\s*(?:也)?不是[^。！？\n]{1,18}"), "否定并列模板", 2, 3),
    (re.compile(r"(?:像|仿佛|好似|犹如)[^。！？\n]{2,36}[，,；;](?:又?像|仿佛|好似|犹如)[^。！？\n]{2,36}"), "双重比喻叠加", 2, 4),
    (re.compile(r"(?:这|那)(?:意味着|说明|证明)|换句话说|也就是说|显然|毫无疑问|(?:他|她)(?:这才|终于)?(?:意识到|明白了?|懂得)"), "解释性结论尾句", 4, 8),
)


def split_narrative_paragraphs(text: str) -> list[str]:
    """Split model prose consistently across single, double, or mixed newlines."""
    return [
        part.strip()
        for part in re.split(r"\r?\n+", text)
        if part.strip() and part.strip() != "***"
    ]


def find_ai_fingerprint_hits(text: str) -> list[FingerprintHit]:
    hits: list[FingerprintHit] = []
    for pattern, label, threshold, hard_limit in _AI_FINGERPRINT_SPECS:
        count = len(pattern.findall(text))
        if count >= threshold:
            hits.append(FingerprintHit(label=label, count=count, hard=count >= hard_limit))
    return hits


def check_ai_fingerprints(text: str) -> tuple[float, list[str]]:
    hits = find_ai_fingerprint_hits(text)
    penalty = sum(0.14 if hit.hard else 0.08 for hit in hits)
    issues = [f"AI指纹：{hit.label}出现{hit.count}处" for hit in hits]
    return min(0.3, penalty), issues
