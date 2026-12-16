"""Project writing-language contracts shared by agent nodes."""
from __future__ import annotations

from typing import Any


SUPPORTED_LANGUAGES = ("zh-CN", "en-US", "ja-JP")


def normalize_language(value: Any) -> str:
    normalized = str(value or "").strip().lower().replace("_", "-")
    if normalized in {"en", "en-us", "english"}:
        return "en-US"
    if normalized in {"ja", "ja-jp", "japanese", "日本語", "日语"}:
        return "ja-JP"
    return "zh-CN"


def is_chinese_language(value: Any) -> bool:
    return normalize_language(value) == "zh-CN"


def writing_language_instruction(value: Any) -> str:
    language = normalize_language(value)
    if language == "en-US":
        return (
            "Write all final prose and reader-facing answers in natural English. "
            "Keep names, idioms, punctuation, dialogue rhythm, and cultural references "
            "consistent with English-language fiction. Do not mix Chinese or Japanese "
            "narration unless the user explicitly requests bilingual text."
        )
    if language == "ja-JP":
        return (
            "最終的な小説本文と読者向け回答は、自然な日本語で書いてください。人名、"
            "慣用表現、句読点、会話の調子、文化的背景を日本語小説として一貫させ、"
            "ユーザーが明示しない限り中国語や英語の叙述を混在させないでください。"
        )
    return (
        "所有最终小说正文和面向读者的回答必须使用自然的简体中文。人名、惯用语、"
        "标点、对白节奏和文化语境保持中文小说内部一致；除非用户明确要求双语文本，"
        "不要混入英文或日文叙述。"
    )


def default_continue_prompt(value: Any) -> str:
    language = normalize_language(value)
    if language == "en-US":
        return "Continue with the next chapter."
    if language == "ja-JP":
        return "次の章を書き続けてください。"
    return "请继续写下一章。"
