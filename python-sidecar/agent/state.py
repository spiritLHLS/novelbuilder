"""
AgentState — the single typed dictionary that flows through every node in the
LangGraph state machine.  All fields are optional so nodes can be composed freely.
"""
from __future__ import annotations

from typing import Annotated, Any, Literal, Optional
from typing_extensions import TypedDict
from langchain_core.messages import AnyMessage
from langgraph.graph.message import add_messages


# ── sub-structures ───────────────────────────────────────────────────────────

class WorldContext(TypedDict, total=False):
    """Durable canon from PostgreSQL / Neo4j / graph memory."""
    constitution_rules: list[str]        # immutable world rules
    character_cores: list[dict]          # {name, role, core_traits, relationships}
    world_bible_summary: str             # compressed world-bible text
    foreshadowing_active: list[str]      # unresolved foreshadowing items


class NarrativeContext(TypedDict, total=False):
    """Narrative evidence from summaries, vectors, and immediate continuity."""
    recent_chapter_summaries: list[str]  # last 3-5 chapter summaries
    current_arc_summary: str             # current volume/arc compressed summary
    prior_volume_summaries: list[str]    # bounded summaries for earlier volumes
    plot_momentum: str                   # description of story momentum
    style_samples: list[str]             # reference style snippets from Qdrant
    reference_style_profile: str         # abstract reference style/narrative evidence


class PlanStep(TypedDict):
    step: int
    description: str
    status: Literal["pending", "in_progress", "done"]


class GraphEntity(TypedDict, total=False):
    id: str
    name: str
    entity_type: str          # Character | Event | Place | Concept | Arc
    properties: dict
    relations: list[dict]     # [{type, target_id, target_name}]


class VectorHit(TypedDict):
    id: str
    score: float
    content: str
    metadata: dict


# ── main state ───────────────────────────────────────────────────────────────

class AgentState(TypedDict, total=False):
    # ── task inputs ──────────────────────────────────────────────────────────
    project_id: str
    language: Literal["zh-CN", "en-US", "ja-JP"]
    session_id: str
    task_type: Literal[
        "generate_chapter", "chapter_continue_inline", "chapter_context_chat",
        "review_chapter", "consistency_check", "world_build",
        "character_develop", "outline_expand", "summarize"
    ]
    user_prompt: str
    chapter_num: Optional[int]
    outline_hint: Optional[str]       # brief one-line outline for current chapter
    style_profile: Optional[dict]     # style fingerprint from reference material
    llm_config: dict                  # {base_url, api_key, model, max_tokens, temperature}

    # ── planning ─────────────────────────────────────────────────────────────
    plan_steps: list[PlanStep]
    current_step: int

    # ── runtime evidence pack ────────────────────────────────────────────────
    world_track: WorldContext
    narrative_track: NarrativeContext

    # ── memory evidence ──────────────────────────────────────────────────────
    short_term_paragraphs: list[str]  # immediate continuity tail, Redis-backed
    long_term_facts: list[GraphEntity]  # durable facts recalled from graph memory
    runtime_short_term: list[str]     # accepted text from earlier chapters in the same batch
    runtime_summaries: list[dict]     # accepted summaries from earlier chapters in the same batch
    working_notes: str                  # scratchpad updated each node

    # ── retrieval results ─────────────────────────────────────────────────────
    graph_entities: list[GraphEntity]
    vector_hits: list[VectorHit]

    # ── assembled evidence pack ──────────────────────────────────────────────
    anchor_top: str      # durable canon: world rules + character cores
    context_middle: str  # continuity evidence: summaries / style samples
    anchor_bottom: str   # current chapter contract + craft constraints

    # ── generation ────────────────────────────────────────────────────────────
    draft: str
    quality_score: float            # 0.0..1.0
    quality_issues: list[str]
    retry_count: int
    max_retries: int
    min_quality_score: float

    # ── output ────────────────────────────────────────────────────────────────
    final_text: str
    chapter_summary: str            # auto-generated summary for memory update

    # ── LangGraph messages (required for ToolNode compatibility) ──────────────
    messages: Annotated[list[AnyMessage], add_messages]

    # ── control ───────────────────────────────────────────────────────────────
    error: Optional[str]
    done: bool
