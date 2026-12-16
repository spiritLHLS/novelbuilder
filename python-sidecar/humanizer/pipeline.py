"""
10步保语义人性化与诊断管线
Step 1: 逻辑指纹检测 (Logic Fingerprint Detection)
Step 2: 主语清晰度保护 (Subject Clarity Preservation)
Step 3: 对话上下文保护 (Dialogue Context Preservation)
Step 4: 情感上下文保护 (Emotion Context Preservation)
Step 5: 感官证据保护 (Sensory Evidence Preservation)
Step 6: 视角保护 (POV Preservation)
Step 7: 语义节奏保护 (Semantic Rhythm Preservation)
Step 8: 碎段合并 (Fragmented Paragraph Merge)
Step 9: AI结尾检测 (AI Ending Detection)
Step 10: 叙事顺序检查 (Narrative Sequence Check)
"""
import re
from typing import Dict, Any, Optional
from collections import Counter

import jieba


_CONTRAST_TEMPLATE_RE = re.compile(
    r"不是(?:(?P<ellipsis>[………\.]{1,3})是|"
    r"(?P<left>[^。！？\n，,]{1,12})(?:[，,]?而是|[，,]是)"
    r"(?P<right>[^。！？\n]{1,24}))"
)

_STACKED_SIMILE_RE = re.compile(
    r"(?:像|仿佛|好似|犹如)[^。！？\n]{2,36}[，,；;]"
    r"(?:又?像|仿佛|好似|犹如)[^。！？\n]{2,36}"
)
_EXPLANATORY_TAIL_RE = re.compile(
    r"(?:这|那)(?:意味着|说明|证明)|换句话说|也就是说|显然|毫无疑问|"
    r"(?:他|她)(?:这才|终于)?(?:意识到|明白了?|懂得)"
)

_ENDING_FRAGMENT = r"[^。！？\n]{0,160}"
_AI_ENDING_SIGNALS = tuple(
    re.compile(pattern)
    for pattern in (
        rf"(?:而)?这(?:一切|一天|一刻|一晚|个夜晚|一夜){_ENDING_FRAGMENT}(?:才刚刚开始|不过是{_ENDING_FRAGMENT}开始|只是{_ENDING_FRAGMENT}序章|远未结束)",
        rf"(?:他|她|他们)(?:不知道|并不知道|还不知道|没有意识到){_ENDING_FRAGMENT}(?:即将|等待着|正在等着|将要)",
        rf"(?:命运|故事|一切|旅程){_ENDING_FRAGMENT}(?:才刚刚|远未|从未|刚刚){_ENDING_FRAGMENT}(?:开始|结束|落幕|拉开序幕)",
        rf"(?:新的|更大的|真正的|下一个){_ENDING_FRAGMENT}(?:挑战|冒险|考验|风暴|篇章|战斗){_ENDING_FRAGMENT}(?:即将|正在|已经在|悄然)",
        rf"夜{_ENDING_FRAGMENT}(?:很深|更深了|渐深|深了|沉了){_ENDING_FRAGMENT}(?:而|但|可|然而){_ENDING_FRAGMENT}(?:还在|才刚|仍在|依然)",
        rf"(?:月光|月色|星光|夜色){_ENDING_FRAGMENT}(?:见证|笼罩|洒落){_ENDING_FRAGMENT}(?:这一切|一切|这段)",
        rf"(?:一切|世界|周遭){_ENDING_FRAGMENT}(?:归于|陷入|恢复|重归){_ENDING_FRAGMENT}(?:平静|宁静|寂静|沉寂)",
        rf"(?:他|她)知道{_ENDING_FRAGMENT}(?:从此|以后|未来|今后|此后){_ENDING_FRAGMENT}(?:将会|不会再|再也不|不再)",
        rf"(?:他|她)(?:意识到|明白|清楚){_ENDING_FRAGMENT}(?:这只是|不过是){_ENDING_FRAGMENT}(?:开始|序幕)",
        r"殊不知",
        rf"(?:他|她)(?:并不知道|还不知道){_ENDING_FRAGMENT}(?:在{_ENDING_FRAGMENT}背后|在{_ENDING_FRAGMENT}深处|在某个角落)",
        rf"(?:一场|一个)(?:更大|更深|更可怕|更复杂)的{_ENDING_FRAGMENT}(?:正在|已经在|悄悄地|即将)",
        rf"(?:危机|阴谋|变数|风暴){_ENDING_FRAGMENT}(?:正在|已经在|即将){_ENDING_FRAGMENT}(?:酝酿|发酵|来临|逼近)",
        rf"(?:而|但|然而){_ENDING_FRAGMENT}(?:在{_ENDING_FRAGMENT}处|在{_ENDING_FRAGMENT}中|在{_ENDING_FRAGMENT}里){_ENDING_FRAGMENT}(?:一场|一个|一道){_ENDING_FRAGMENT}(?:正在|已经)",
        rf"夜风{_ENDING_FRAGMENT}(?:吹过|拂过|掠过|带走|卷起)",
        rf"(?:窗外|远处|天边){_ENDING_FRAGMENT}(?:传来|响起|升起){_ENDING_FRAGMENT}(?:依旧|仍然|还在)",
        rf"(?:命运的|历史的|时代的){_ENDING_FRAGMENT}(?:车轮|齿轮|巨轮){_ENDING_FRAGMENT}(?:滚滚|缓缓|悄然){_ENDING_FRAGMENT}(?:向前|转动|碾过)",
        rf"(?:这|那){_ENDING_FRAGMENT}(?:注定|必将|终将){_ENDING_FRAGMENT}(?:是|成为){_ENDING_FRAGMENT}(?:一个|一段|一场)",
    )
)

_AI_ENDING_SCAN_CHARS = 600
def _rewrite_repeated_contrast_templates(text: str) -> tuple[str, int]:
    """Compatibility shim: semantic contrast rewrites require chapter context."""
    return text, 0


class HumanizationPipeline:
    """Context-safe humanization pipeline; semantic rewrites are review tasks."""

    def process(
        self,
        text: str,
        style_fingerprint: Optional[Dict] = None,
        intensity: float = 0.7,
    ) -> Dict[str, Any]:
        """
        执行完整诊断和保语义排版修复。
        intensity保留为API兼容字段；无上下文步骤不会按强度随机改写正文。
        """
        steps_applied = []
        current_text = text

        # Step 1: 逻辑指纹检测
        current_text, step1_info = self._step1_break_logic_fingerprint(current_text, intensity)
        steps_applied.append({"step": 1, "name": "逻辑指纹检测", **step1_info})

        # Step 2: 主语清晰度保护
        current_text, step2_info = self._step2_subject_omission(current_text, intensity)
        steps_applied.append({"step": 2, "name": "主语清晰度保护", **step2_info})

        # Step 3: 对话上下文保护
        current_text, step3_info = self._step3_dialogue_compression(current_text, intensity)
        steps_applied.append({"step": 3, "name": "对话上下文保护", **step3_info})

        # Step 4: 情感上下文保护
        current_text, step4_info = self._step4_emotion_replacement(current_text, intensity)
        steps_applied.append({"step": 4, "name": "情感上下文保护", **step4_info})

        # Step 5: 感官证据保护
        current_text, step5_info = self._step5_sensory_injection(current_text, intensity, style_fingerprint)
        steps_applied.append({"step": 5, "name": "感官证据保护", **step5_info})

        # Step 6: 视角保护
        current_text, step6_info = self._step6_free_indirect_discourse(current_text, intensity)
        steps_applied.append({"step": 6, "name": "视角保护", **step6_info})

        # Step 7: 语义节奏保护
        current_text, step7_info = self._step7_burstiness_optimization(current_text, intensity)
        steps_applied.append({"step": 7, "name": "语义节奏保护", **step7_info})

        # Step 8: 碎段合并
        current_text, step8_info = self._step8_merge_fragmented_paragraphs(current_text)
        steps_applied.append({"step": 8, "name": "碎段合并", **step8_info})

        # Step 9: AI结尾检测
        current_text, step9_info = self._step8_strip_ai_ending(current_text)
        steps_applied.append({"step": 9, "name": "AI结尾检测", **step9_info})

        # Step 10: 叙事顺序检查
        current_text, step10_info = self._step9_narrative_sequence_check(current_text)
        steps_applied.append({"step": 10, "name": "叙事顺序检查", **step10_info})

        return {
            "original": text,
            "humanized": current_text,
            "steps": steps_applied,
            "change_ratio": round(1 - _similarity(text, current_text), 4),
        }

    def _step1_break_logic_fingerprint(self, text: str, intensity: float) -> tuple:
        """Report lexical fingerprints without stock-list substitutions."""
        return text, {
            "changes": 0,
            "detected_contrast_templates": len(_CONTRAST_TEMPLATE_RE.findall(text)),
            "detected_stacked_similes": len(_STACKED_SIMILE_RE.findall(text)),
            "detected_explanatory_tails": len(_EXPLANATORY_TAIL_RE.findall(text)),
            "mode": "contextual_review_required",
        }

    def _step2_subject_omission(self, text: str, intensity: float) -> tuple:
        """Keep subjects intact because local omission can make speakers ambiguous."""
        return text, {"changes": 0, "mode": "speaker_clarity_preserved"}

    def _step3_dialogue_compression(self, text: str, intensity: float) -> tuple:
        """Dialogue compression needs speaker intent and full scene context."""
        return text, {"changes": 0, "mode": "contextual_review_required"}

    def _step4_emotion_replacement(self, text: str, intensity: float) -> tuple:
        """
        Step 4: 情感标签保护。

        没有上下文时，确定性替换无法知道触发、性格和后续选择。把情绪
        标签随机改成心跳、冷汗、攥拳等库存反应只会制造另一种AI模板，
        因此交由生成重试和短期审稿基于完整场景修订。
        """
        return text, {"changes": 0, "mode": "contextual_review_required"}

    def _step5_sensory_injection(
        self,
        text: str,
        intensity: float,
        style_fingerprint: Optional[dict] = None,
    ) -> tuple:
        """
        Step 5: 感官证据保留
        感官细节必须来自章节场景，不得由固定句库凭空注入。
        """
        return text, {"changes": 0, "mode": "evidence_preserving"}

    def _step6_free_indirect_discourse(self, text: str, intensity: float) -> tuple:
        """POV-sensitive indirect discourse is delegated to contextual review."""
        return text, {"changes": 0, "mode": "pov_preserved"}

    def _step7_burstiness_optimization(self, text: str, intensity: float) -> tuple:
        """Do not optimize sentence statistics by mechanically changing punctuation."""
        return text, {"changes": 0, "mode": "semantic_rhythm_preserved"}

    def _step8_merge_fragmented_paragraphs(self, text: str) -> tuple:
        """Merge only clearly fragmented narration without changing any words."""
        if len(text.strip()) < 2500:
            return text, {"merges": 0}
        # Relays can collapse blank separators or mix single and double
        # newlines in one completion. Treat every explicit line boundary as a
        # paragraph candidate so one surviving blank line cannot hide dozens of
        # short model-created paragraphs.
        raw_paragraphs = re.split(r"\n+", text)
        paragraphs = [part.strip() for part in raw_paragraphs if part.strip()]
        if len(paragraphs) < 36:
            return text, {"merges": 0}
        lengths = [len(part) for part in paragraphs if part != "***"]
        if not lengths:
            return text, {"merges": 0}
        average = sum(lengths) / len(lengths)
        short_ratio = sum(length <= 60 for length in lengths) / len(lengths)
        fragmented = average <= 72 and short_ratio >= 0.72
        oversegmented = len(lengths) >= 48 and average <= 75
        if not fragmented and not oversegmented:
            return text, {"merges": 0}

        merged: list[str] = []
        buffer = ""
        merges = 0

        def flush() -> None:
            nonlocal buffer
            if buffer:
                merged.append(buffer)
                buffer = ""

        for paragraph in paragraphs:
            is_boundary = paragraph == "***" or paragraph.startswith(("“", '"'))
            if is_boundary:
                flush()
                merged.append(paragraph)
                continue
            if not buffer:
                buffer = paragraph
                continue
            if len(buffer) < 120 and len(paragraph) <= 80:
                buffer += paragraph
                merges += 1
            else:
                flush()
                buffer = paragraph
        flush()
        return "\n\n".join(merged), {"merges": merges}

    def _step8_strip_ai_ending(self, text: str) -> tuple:
        """Detect ending templates but never delete story content without context."""
        ending_sample = text.rstrip()[-_AI_ENDING_SCAN_CHARS:]
        detected = sum(bool(pattern.search(ending_sample)) for pattern in _AI_ENDING_SIGNALS)
        return text, {
            "stripped": 0,
            "detected": detected,
            "mode": "quality_gate_required",
        }

    def _step9_narrative_sequence_check(self, text: str) -> tuple:
        """
        Step 8: 叙事顺序检查
        检查时间顺序一致性，检测不合理的叙事跳跃。
        这是验证步骤，主要报告问题而非修改文本。
        """
        issues = []

        # 检测时间矛盾
        time_pairs = [
            ("之前", "之后"),
            ("过去", "未来"),
            ("昨天", "明天"),
        ]

        sentences = re.split(r'[。！？]+', text)
        sentences = [s.strip() for s in sentences if s.strip()]

        # 检测叙事主体突然切换
        prev_subject = None
        subject_switches = 0
        for sent in sentences:
            subject_match = re.match(r'^([\u4e00-\u9fa5]{2,4})', sent)
            if subject_match:
                current = subject_match.group(1)
                if prev_subject and current != prev_subject and current not in ["他", "她", "它", "我"]:
                    subject_switches += 1
                prev_subject = current

        if subject_switches > len(sentences) * 0.3:
            issues.append({
                "type": "frequent_subject_switch",
                "description": f"叙事主体切换过于频繁（{subject_switches}次/{len(sentences)}句）",
                "severity": "warning",
            })

        # 检测重复用词
        words = list(jieba.cut(text))
        content_words = [w for w in words if len(w) >= 2]
        word_freq = Counter(content_words)
        high_freq = [(w, c) for w, c in word_freq.most_common(10)
                     if c > len(sentences) * 0.1 and len(w) >= 2]
        if high_freq:
            issues.append({
                "type": "repetitive_vocabulary",
                "description": f"高频重复词: {', '.join(f'{w}({c}次)' for w, c in high_freq[:5])}",
                "severity": "info",
            })

        return text, {"issues": issues, "passed": len(issues) == 0}


def _similarity(text1: str, text2: str) -> float:
    """简单Jaccard相似度"""
    set1 = set(text1)
    set2 = set(text2)
    intersection = set1 & set2
    union = set1 | set2
    if not union:
        return 1.0
    return len(intersection) / len(union)
