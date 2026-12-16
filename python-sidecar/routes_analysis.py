from __future__ import annotations
import asyncio
import logging
import os
import re

import httpx
from fastapi import APIRouter, HTTPException
from fastapi.responses import StreamingResponse

from api_models import AnalyzeRequest, EmbedRequest, HumanizeRequest, MetricsRequest

from json_repair import repair_json
from runtime_context import get_analyzers

logger = logging.getLogger("python-agent")


def _get_analyzers():
    """Return the analyzers owned by the configured service process."""
    return get_analyzers()


# ── Sensory words ─────────────────────────────────────────────────────────────
_SENSORY_WORDS = [
    "看到","望见","瞥见","注视","凝望","金色","银色","血红","漆黑",
    "光芒","阴影","闪烁","朦胧","苍白","翠绿",
    "听到","听见","声音","响声","回声","轰鸣","低语","呢喃","咆哮",
    "寂静","沉默","风声","雨声","心跳声",
    "闻到","嗅到","气味","芳香","恶臭","清香","花香","血腥",
    "触摸","抚摸","感觉","冰冷","温热","滚烫","粗糙","光滑",
    "柔软","刺痛","颤抖","瑟瑟",
    "尝到","品尝","味道","甜","苦","酸","辣",
]

def _extract_style_samples(sentences: list, max_samples: int = 100) -> list:
    """Extract style samples evenly spaced from candidate sentences.

    The default cap is 100 (raised from 20) so that a reference book analysed
    once can cover projects with up to 100 chapters without stale extracts.
    At rebuild time the Go service re-samples from full chapter text according
    to the actual chapter count, so this value is a safe upper bound.
    """
    candidates = [s for s in sentences if 15 <= len(s) <= 120]
    if len(candidates) <= max_samples:
        return candidates
    step = max(len(candidates) // max_samples, 1)
    return candidates[::step][:max_samples]

def _extract_sensory_samples(sentences: list, max_samples: int = 15) -> list:
    scored = []
    for sent in sentences:
        if len(sent) < 10:
            continue
        score = sum(1 for w in _SENSORY_WORDS if w in sent)
        if score > 0:
            scored.append((score, sent))
    scored.sort(key=lambda x: x[0], reverse=True)
    return [s for _, s in scored[:max_samples]]


def _repair_json(raw: str) -> dict:
    """Strip markdown fences and attempt basic repair of truncated/malformed LLM JSON output.
    
    Uses centralized repair logic with multiple strategies.
    """
    result = repair_json(raw)
    if not result:
        logger.warning(
            "JSON repair failed, returning empty dict | raw_length=%d",
            len(raw),
        )
    return result


_ALLOWED_UPLOAD_DIR = os.path.realpath(os.getenv("UPLOAD_DIR", "/data/uploads"))

def _read_file(file_path: str) -> str:
    abs_path = os.path.realpath(file_path)
    try:
        is_under_upload_dir = os.path.commonpath([_ALLOWED_UPLOAD_DIR, abs_path]) == _ALLOWED_UPLOAD_DIR
    except ValueError:
        is_under_upload_dir = False
    if not is_under_upload_dir:
        logger.warning("Path traversal blocked: %s", file_path)
        return ""
    if not os.path.isfile(abs_path):
        return ""
    ext = os.path.splitext(abs_path)[1].lower()
    if ext == ".pdf":
        try:
            from pdfminer.high_level import extract_text
            return extract_text(abs_path)
        except Exception as e:
            logger.error("PDF extraction failed: %s", repr(e), exc_info=True)
            return ""
    elif ext in (".txt", ".md", ".text"):
        with open(abs_path, "r", encoding="utf-8", errors="ignore") as f:
            return f.read()
    elif ext == ".epub":
        try:
            import zipfile
            from xml.etree import ElementTree
            text_parts = []
            with zipfile.ZipFile(abs_path, "r") as z:
                for name in z.namelist():
                    if name.endswith((".xhtml", ".html", ".htm")):
                        with z.open(name) as f2:
                            tree = ElementTree.parse(f2)
                            for elem in tree.iter():
                                if elem.text:
                                    text_parts.append(elem.text)
                                if elem.tail:
                                    text_parts.append(elem.tail)
            return "\n".join(text_parts)
        except Exception as e:
            logger.error("EPUB extraction failed: %s", repr(e), exc_info=True)
            return ""
    else:
        try:
            with open(file_path, "r", encoding="utf-8", errors="ignore") as f:
                return f.read()
        except Exception:
            return ""

router = APIRouter()

# ANALYSIS ENDPOINTS
# ═══════════════════════════════════════════════════════════════════════════════

@router.post("/analyze")
async def analyze_reference(req: AnalyzeRequest):
    text = _read_file(req.file_path)
    if not text:
        raise HTTPException(status_code=400, detail="无法读取文件")

    sentences = [s.strip() for s in re.split(r'[。！？\n]+', text) if s.strip()]
    sa, na, aa, pe, _, _ = _get_analyzers()
    style_result = sa.analyze(text)
    narrative_result = na.analyze(text)
    atmosphere_result = aa.analyze(text)
    plot_result = pe.extract(text)
    style_samples = _extract_style_samples(sentences)
    sensory_samples = _extract_sensory_samples(sentences)

    return {
        "style_layer": style_result,
        "narrative_layer": narrative_result,
        "atmosphere_layer": atmosphere_result,
        "plot_elements_count": len(plot_result.get("elements", [])),
        "plot_elements": plot_result.get("elements", []),
        "style_samples": style_samples,
        "sensory_samples": sensory_samples,
        "status": "completed",
    }


@router.post("/extract-reference-text")
async def extract_reference_text(req: AnalyzeRequest):
    """Extract normalized text from a managed reference file for deep analysis."""
    text = _read_file(req.file_path)
    if not text or not text.strip():
        raise HTTPException(status_code=400, detail="无法读取文件正文")
    return {"text": text, "char_count": len(text)}


@router.post("/style-fingerprint")
async def extract_style(req: EmbedRequest):
    sa, _, _, _, _, _ = _get_analyzers()
    result = sa.analyze(req.text)
    return {"fingerprint": result}


@router.post("/humanize")
def humanize_text(req: HumanizeRequest):
    _, _, _, _, h, _ = _get_analyzers()
    result = h.process(req.text, req.style_fingerprint, req.intensity)
    # Go sidecar expects {"text": "..."} at top level
    return {"text": result.get("humanized", req.text), "result": result}


@router.post("/metrics")
async def metrics_flat(req: MetricsRequest):
    """
    Flat /metrics endpoint consumed by the Go originality_service.
    Returns perplexity, burstiness, ai_probability, verdict at top level.
    """
    _, _, _, _, _, me = _get_analyzers()
    result = me.estimate(req.text)
    return {
        "perplexity": result.get("perplexity_estimate", 0.0),
        "burstiness": result.get("burstiness", 0.0),
        "ai_probability": result.get("ai_probability", 0.0),
        "verdict": result.get("verdict", "uncertain"),
    }


@router.post("/metrics/perplexity-burstiness")
async def estimate_metrics(req: MetricsRequest):
    _, _, _, _, _, me = _get_analyzers()
    result = me.estimate(req.text)
    return {"metrics": result}


# ═══════════════════════════════════════════════════════════════════════════════
