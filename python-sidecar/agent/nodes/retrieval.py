"""
Retrieval Node — builds the retrieval part of the evidence pack:
  • Neo4j (structural / graph): characters, world rules, relationships
  • Qdrant (semantic / vector): similar style passages, chapter summaries

Both queries run and their results populate world_track and narrative_track.
Single-query approach prevents N+1 problems.
"""
from __future__ import annotations

import asyncio
import json
import logging
import os
from typing import Any

from agent.state import AgentState, GraphEntity, VectorHit, WorldContext, NarrativeContext
from agent.db_memory import load_project_world

logger = logging.getLogger(__name__)


def _truncate_text(text: str, max_chars: int) -> str:
    clean = " ".join(str(text).split())
    if max_chars <= 0:
        return ""
    if len(clean) <= max_chars:
        return clean
    return clean[: max_chars - 1].rstrip() + "…"


def _dedupe_hits(hits: list[dict[str, Any]], *, limit: int, max_chars: int) -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    seen: set[str] = set()
    for hit in hits:
        content = _truncate_text(hit.get("content", ""), max_chars)
        if not content or content in seen:
            continue
        seen.add(content)
        out.append({**hit, "content": content})
        if len(out) >= limit:
            break
    return out


# ── Neo4j retrieval ───────────────────────────────────────────────────────────

async def retrieve_world_node(state: AgentState) -> dict[str, Any]:
    """
    Query Neo4j for world-knowledge in a single Cypher query:
      - Character cores (name, role, traits, relations)
      - Constitution rules
      - Active foreshadowings
    """
    project_id = state["project_id"]

    chapter_num = int(state.get("chapter_num") or 0)
    baseline = await asyncio.to_thread(load_project_world, project_id, chapter_num)
    relation_by_source: dict[str, list[dict[str, str]]] = {}
    character_name_by_id = {
        str(item.get("id", "")): str(item.get("name", ""))
        for item in baseline.get("characters", [])
    }
    for relation in baseline.get("relations", []):
        relation_by_source.setdefault(str(relation.get("from_id", "")), []).append({
            "rel_type": str(relation.get("rel_type", "")),
            "target_id": str(relation.get("to_id", "")),
            "target_name": character_name_by_id.get(str(relation.get("to_id", "")), ""),
        })

    char_cores = [
        {
            "name": item.get("name", ""),
            "role": item.get("role_type", ""),
            "traits": item.get("core_traits", ""),
            "relations": relation_by_source.get(str(item.get("id", "")), []),
        }
        for item in baseline.get("characters", [])
    ]
    rules = [
        str(item.get("content", "")).strip()
        for item in baseline.get("rules", [])
        if str(item.get("content", "")).strip()
    ]
    foreshadowings = [
        str(item.get("content", "")).strip()
        for item in baseline.get("foreshadowings", [])
        if str(item.get("content", "")).strip()
    ]
    world_content = baseline.get("world_content", {})
    world_track = WorldContext(
        character_cores=char_cores,
        constitution_rules=rules,
        foreshadowing_active=foreshadowings,
        world_bible_summary=(
            json.dumps(world_content, ensure_ascii=False, separators=(",", ":"))
            if world_content else ""
        ),
    )
    volume_memories = list(baseline.get("volume_memories", []))
    current_volume = next(
        (
            item for item in volume_memories
            if int(item.get("chapter_start") or 0) <= chapter_num <= int(item.get("chapter_end") or 0)
        ),
        volume_memories[-1] if volume_memories else None,
    )
    current_arc_parts: list[str] = []
    if current_volume:
        current_arc_parts.append(
            f"第{current_volume.get('volume_num', 0)}卷《{current_volume.get('title', '')}》"
            f"（第{current_volume.get('chapter_start', 0)}-{current_volume.get('chapter_end', 0)}章）"
        )
        for key in ("summary", "key_events", "unresolved_threads"):
            value = str(current_volume.get(key, "") or "").strip()
            if value:
                current_arc_parts.append(value)
    prior_volume_summaries = []
    for item in volume_memories:
        if current_volume and int(item.get("volume_num") or 0) >= int(current_volume.get("volume_num") or 0):
            continue
        memory = "\n".join(
            part for part in (
                str(item.get("summary", "") or "").strip(),
                str(item.get("key_events", "") or "").strip(),
                str(item.get("unresolved_threads", "") or "").strip(),
            ) if part
        )
        if memory:
            prior_volume_summaries.append(
                f"第{item.get('volume_num', 0)}卷《{item.get('title', '')}》：{memory}"
            )
    reference_profile = json.dumps(
        baseline.get("reference_profiles", []),
        ensure_ascii=False,
        separators=(",", ":"),
    ) if baseline.get("reference_profiles") else ""
    relational_narrative = NarrativeContext(
        current_arc_summary="\n".join(current_arc_parts),
        prior_volume_summaries=prior_volume_summaries,
        reference_style_profile=reference_profile,
        style_samples=list(baseline.get("reference_samples", []))[:20],
        recent_chapter_summaries=[],
        plot_momentum="",
    )
    entities: list[GraphEntity] = []

    style_profile = dict(state.get("style_profile") or {})
    if baseline.get("project", {}).get("genre") and not style_profile.get("genre"):
        style_profile["genre"] = baseline["project"]["genre"]

    try:
        if "NEO4J_URI" in os.environ and not os.getenv("NEO4J_URI", "").strip():
            logger.info("Neo4j retrieval skipped: using relational world baseline")
            return {
                "graph_entities": entities,
                "world_track": world_track,
                "style_profile": style_profile,
                "narrative_track": relational_narrative,
            }
        from graph_store.neo4j_client import Neo4jClient
        client = Neo4jClient.get_instance()

        char_results, rule_results, fs_results = await asyncio.gather(
            client.query(
                """
                MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(c:Character)
                OPTIONAL MATCH (c)-[r:RELATES_TO]->(other:Character)
                RETURN c.id AS id, c.name AS name, c.role_type AS role,
                       c.core_traits AS traits,
                       collect({rel_type: type(r), target_name: other.name,
                                target_id: other.id}) AS relations
                """,
                {"pid": project_id},
            ),
            client.query(
                """
                MATCH (p:Project {id: $pid})-[:HAS_RULE]->(r:Rule)
                WHERE r.immutable = true
                RETURN r.content AS content ORDER BY r.priority DESC
                """,
                {"pid": project_id},
            ),
            client.query(
                """
                MATCH (p:Project {id: $pid})-[:HAS_FORESHADOWING]->(f:Foreshadowing)
                WHERE f.status IN ['planned', 'planted', 'active']
                RETURN f.content AS content ORDER BY f.priority DESC LIMIT 20
                """,
                {"pid": project_id},
            ),
        )

        graph_characters: dict[str, dict] = {}
        for row in char_results:
            relations = [r for r in (row.get("relations") or []) if r.get("target_name")]
            ent = GraphEntity(
                id=row.get("id", ""),
                name=row.get("name", ""),
                entity_type="Character",
                properties={"role": row.get("role", ""), "traits": row.get("traits", "")},
                relations=relations,
            )
            entities.append(ent)
            graph_characters[str(row.get("name", ""))] = {
                "name": row.get("name", ""),
                "role": row.get("role", ""),
                "traits": row.get("traits", ""),
                "relations": relations,
            }
        if graph_characters:
            merged = {str(item.get("name", "")): item for item in char_cores}
            merged.update(graph_characters)
            world_track["character_cores"] = list(merged.values())

        for row in rule_results:
            content = str(row.get("content", "")).strip()
            if content and content not in rules:
                rules.append(content)
        world_track["constitution_rules"] = rules

        for row in fs_results:
            content = str(row.get("content", "")).strip()
            if content and content not in foreshadowings:
                foreshadowings.append(content)
        world_track["foreshadowing_active"] = foreshadowings[:20]
    except Exception as exc:
        logger.warning(
            "Neo4j world retrieval failed; relational baseline retained: %s",
            repr(exc), exc_info=True,
        )

    return {
        "world_track": world_track,
        "graph_entities": entities,
        "style_profile": style_profile,
        "narrative_track": relational_narrative,
    }


# ── Qdrant retrieval ──────────────────────────────────────────────────────────

async def retrieve_narrative_node(state: AgentState) -> dict[str, Any]:
    """
    Query Qdrant for narrative-continuity context:
      - Recent chapter summaries (semantic search)
      - Style samples from reference material
    Collections queried: chapter_summaries, style_samples
    """
    project_id = state["project_id"]
    query = state.get("user_prompt", "") + " " + state.get("outline_hint", "")
    short_term = state.get("short_term_paragraphs", [])
    summary_limit = 3 if short_term else 4

    narrative_track = NarrativeContext()
    hits: list[VectorHit] = []

    try:
        if "QDRANT_URL" in os.environ and not os.getenv("QDRANT_URL", "").strip():
            logger.warning("Qdrant retrieval skipped: disabled by deployment profile")
            narrative_track["recent_chapter_summaries"] = []
            narrative_track["style_samples"] = []
            narrative_track["current_arc_summary"] = ""
            narrative_track["plot_momentum"] = short_term[-1] if short_term else ""
            return {"vector_hits": hits, "narrative_track": narrative_track}
        from vector_store.qdrant_store import QdrantStore
        store = QdrantStore.get_instance()

        # Summary retrieval — top 5 most relevant recent chapter summaries
        summary_hits = await store.search(
            project_id=project_id,
            collection="chapter_summaries",
            query=query,
            limit=summary_limit + 2,
        )
        summary_hits = _dedupe_hits(summary_hits, limit=summary_limit, max_chars=420)
        recent_summaries = [h["content"] for h in summary_hits]

        # Style sample retrieval — top 3
        style_hits = await store.search(
            project_id=project_id,
            collection="style_samples",
            query=query,
            limit=3,
        )
        style_hits = _dedupe_hits(style_hits, limit=2, max_chars=320)
        style_samples = [h["content"] for h in style_hits]

        # Character voice samples — top 2 (for protagonist dialogue fidelity)
        voice_hits = []
        try:
            voice_hits = await store.search(
                project_id=project_id,
                collection="character_voices",
                query=query,
                limit=2,
            )
        except Exception:
            pass  # Collection may not exist yet

        if voice_hits:
            deduped_voice_hits = _dedupe_hits(voice_hits, limit=1, max_chars=240)
            style_samples.extend([h["content"] for h in deduped_voice_hits])

        narrative_track["recent_chapter_summaries"] = recent_summaries
        narrative_track["style_samples"] = style_samples
        narrative_track["current_arc_summary"] = ""
        narrative_track["plot_momentum"] = recent_summaries[0][:180] if recent_summaries else ""

        hits = summary_hits + style_hits

    except Exception as exc:
        logger.warning("Qdrant narrative retrieval failed: %s", repr(exc), exc_info=True)
        narrative_track["recent_chapter_summaries"] = []
        narrative_track["style_samples"] = []
        narrative_track["current_arc_summary"] = ""
        narrative_track["plot_momentum"] = short_term[-1] if short_term else ""

    return {
        "narrative_track": narrative_track,
        "vector_hits": hits,
    }
