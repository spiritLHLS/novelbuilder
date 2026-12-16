"""Relational-memory baseline shared by every agent deployment profile.

Redis, Neo4j, and Qdrant improve recall, but the current project database is
the source of truth.  These bounded reads keep SQLite and reduced Docker
profiles coherent without holding a database connection during model calls.
"""
from __future__ import annotations

import json
import re
from typing import Any

from runtime_context import get_db, get_psycopg2, put_db

from agent.prose_quality import split_narrative_paragraphs


def _decode_json(value: Any, fallback: Any) -> Any:
    if value is None:
        return fallback
    if isinstance(value, (dict, list)):
        return value
    if isinstance(value, (bytes, bytearray)):
        value = value.decode("utf-8", errors="replace")
    if isinstance(value, str):
        try:
            return json.loads(value)
        except (TypeError, ValueError, json.JSONDecodeError):
            return fallback
    return fallback


def _rule_values(value: Any) -> list[str]:
    decoded = _decode_json(value, [])
    if not isinstance(decoded, list):
        return []
    rules: list[str] = []
    for item in decoded:
        text = item.get("rule", "") if isinstance(item, dict) else item
        text = str(text or "").strip()
        if text:
            rules.append(text)
    return rules


def _profile_traits(profile: Any, current_state: Any) -> str:
    profile_value = _decode_json(profile, {})
    state_value = _decode_json(current_state, {})
    parts: list[str] = []
    if isinstance(profile_value, dict):
        for key in (
            "core_traits", "personality", "background", "motivation",
            "goal", "abilities", "appearance", "speech_style",
        ):
            value = profile_value.get(key)
            if value not in (None, "", [], {}):
                rendered = json.dumps(value, ensure_ascii=False) if isinstance(value, (dict, list)) else str(value)
                parts.append(f"{key}={rendered}")
    if isinstance(state_value, dict) and state_value:
        parts.append("current_state=" + json.dumps(state_value, ensure_ascii=False))
    return "；".join(parts)


def _creation_mode_imports_reference_characters(mode: Any) -> bool:
    return str(mode or "").strip().lower() in {"rewrite_original", "continuation"}


_RELATION_PAIR_RE = re.compile(
    r"^\s*(?P<from>.+?)\s*(?:->|→|—|-)\s*(?P<to>.+?)\s*[:：]\s*(?P<description>.+?)\s*$"
)
_RELATION_QUALIFIER_RE = re.compile(r"\s*[（(][^()（）]{1,40}[)）]\s*")


def _relation_name(value: Any) -> str:
    return " ".join(str(value or "").split()).casefold()


def _relation_name_index(characters: list[dict[str, Any]]) -> dict[str, str | None]:
    aliases: dict[str, str | None] = {}
    for character in characters:
        character_id = str(character.get("id") or "")
        name = str(character.get("name") or "").strip()
        if not character_id or not name:
            continue
        candidates = {name, _RELATION_QUALIFIER_RE.sub("", name).strip()}
        for candidate in candidates:
            key = _relation_name(candidate)
            if not key:
                continue
            if key not in aliases:
                aliases[key] = character_id
            elif aliases[key] != character_id:
                aliases[key] = None
    return aliases


def _iter_blueprint_relation_entries(value: Any):
    if value in (None, "", [], {}):
        return
    if isinstance(value, (bytes, bytearray)):
        value = value.decode("utf-8", errors="replace")
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return
        try:
            decoded = json.loads(text)
        except (TypeError, ValueError, json.JSONDecodeError):
            decoded = text
        if decoded is not value and not isinstance(decoded, str):
            yield from _iter_blueprint_relation_entries(decoded)
            return
        for entry in re.split(r"[;；\n]+", str(decoded)):
            if entry.strip():
                yield entry.strip()
        return
    if isinstance(value, list):
        for item in value[:1000]:
            yield from _iter_blueprint_relation_entries(item)
        return
    if not isinstance(value, dict):
        return
    from_name = value.get("from") or value.get("source") or value.get("char_a")
    to_name = value.get("to") or value.get("target") or value.get("char_b")
    if from_name and to_name:
        yield {
            "from": from_name,
            "to": to_name,
            "rel_type": value.get("relationship") or value.get("type") or "蓝图关系",
            "description": value.get("description") or value.get("notes") or "",
        }
        return
    nested = value.get("relations") or value.get("relationships")
    if nested not in (None, "", [], {}):
        yield from _iter_blueprint_relation_entries(nested)
        return
    for pair, description in list(value.items())[:1000]:
        if isinstance(description, (str, int, float)):
            yield f"{pair}：{description}"


def _blueprint_relations(
    value: Any, characters: list[dict[str, Any]], limit: int = 1000,
) -> list[dict[str, str]]:
    """Resolve blueprint name pairs to canonical character IDs in memory."""
    names = _relation_name_index(characters)
    relations: dict[tuple[str, str], dict[str, str]] = {}
    for entry in _iter_blueprint_relation_entries(value):
        if len(relations) >= max(1, min(int(limit), 1000)):
            break
        if isinstance(entry, dict):
            from_name = str(entry.get("from") or "").strip()
            to_name = str(entry.get("to") or "").strip()
            rel_type = str(entry.get("rel_type") or "蓝图关系").strip()[:100]
            description = str(entry.get("description") or "").strip()[:10_000]
        else:
            match = _RELATION_PAIR_RE.match(str(entry))
            if match is None:
                continue
            from_name = match.group("from").strip()
            to_name = match.group("to").strip()
            rel_type = "蓝图关系"
            description = match.group("description").strip()[:10_000]
        from_id = names.get(_relation_name(from_name))
        to_id = names.get(_relation_name(to_name))
        if from_id is None:
            from_id = names.get(_relation_name(_RELATION_QUALIFIER_RE.sub("", from_name)))
        if to_id is None:
            to_id = names.get(_relation_name(_RELATION_QUALIFIER_RE.sub("", to_name)))
        if not from_id or not to_id or from_id == to_id:
            continue
        relations[(from_id, to_id)] = {
            "from_id": from_id,
            "to_id": to_id,
            "rel_type": rel_type or "蓝图关系",
            "description": description,
        }
    return list(relations.values())


def load_project_world(project_id: str, chapter_num: int = 0) -> dict[str, Any]:
    """Load bounded canonical world data with a fixed number of queries."""
    psycopg2 = get_psycopg2()
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.DictCursor if psycopg2 else None)
        try:
            cur.execute(
                """
                SELECT p.title, p.genre, COALESCE(p.creation_mode, 'prompt_only') AS creation_mode,
                       (SELECT relation_graph FROM book_blueprints
                        WHERE project_id=p.id ORDER BY created_at DESC LIMIT 1) AS relation_graph,
                       (SELECT content FROM world_bibles
                        WHERE project_id=p.id ORDER BY created_at DESC LIMIT 1) AS world_content,
                       (SELECT immutable_rules FROM world_bible_constitutions
                        WHERE project_id=p.id ORDER BY created_at DESC LIMIT 1) AS immutable_rules,
                       (SELECT mutable_rules FROM world_bible_constitutions
                        WHERE project_id=p.id ORDER BY created_at DESC LIMIT 1) AS mutable_rules,
                       (SELECT forbidden_anchors FROM world_bible_constitutions
                        WHERE project_id=p.id ORDER BY created_at DESC LIMIT 1) AS forbidden_anchors
                FROM projects p WHERE p.id=%s
                """,
                (project_id,),
            )
            project = cur.fetchone()
            if not project:
                raise ValueError("project not found")
            allow_reference_characters = _creation_mode_imports_reference_characters(
                project["creation_mode"]
            )

            cur.execute(
                """
                SELECT id, name, role_type, profile, current_state
                FROM characters
                WHERE project_id=%s
                  AND (%s OR COALESCE(profile->>'imported_from', '')<>'reference_analysis')
                ORDER BY CASE role_type
                    WHEN 'protagonist' THEN 0 WHEN 'antagonist' THEN 1
                    WHEN 'mentor' THEN 2 WHEN 'supporting' THEN 3 ELSE 4 END,
                    name
                LIMIT 500
                """,
                (project_id, allow_reference_characters),
            )
            characters = [
                {
                    "id": str(row["id"]),
                    "name": str(row["name"] or ""),
                    "role_type": str(row["role_type"] or "supporting"),
                    "core_traits": _profile_traits(row["profile"], row["current_state"]),
                }
                for row in cur.fetchall()
            ]

            cur.execute(
                """
                SELECT f.id, f.content, f.status, f.priority,
                       f.planned_embed_chapter, f.planned_resolve_chapter
                FROM foreshadowings f
                LEFT JOIN chapters ec ON ec.id=f.embed_chapter_id
                WHERE f.project_id=%s AND f.status IN ('planned','planted','active')
                  AND COALESCE(f.origin, 'manual')<>'reference_analysis'
                  AND (
                    COALESCE(f.origin, 'manual')<>'auto_extracted'
                    OR (f.embed_chapter_id IS NOT NULL
                        AND (%s<=0 OR ec.chapter_num<%s)
                        AND EXISTS (SELECT 1 FROM chapter_state_settlements settlement
                                    WHERE settlement.chapter_id=f.embed_chapter_id))
                  )
                ORDER BY f.priority DESC, f.planned_resolve_chapter, f.created_at
                LIMIT 80
                """,
                (project_id, chapter_num, chapter_num),
            )
            foreshadowings = [
                {
                    "id": str(row["id"]),
                    "content": str(row["content"] or ""),
                    "status": str(row["status"] or "planned"),
                    "priority": int(row["priority"] or 0),
                    "planned_embed_chapter": int(row["planned_embed_chapter"] or 0),
                    "planned_resolve_chapter": int(row["planned_resolve_chapter"] or 0),
                }
                for row in cur.fetchall()
            ]

            cur.execute(
                """
                SELECT char_a_id, char_b_id, relationship, notes,
                       COALESCE(first_meet_chapter, 0) AS first_meet_chapter,
                       COALESCE(last_interact_chapter, 0) AS last_interact_chapter
                FROM character_interactions ci
                JOIN characters ca ON ca.id=ci.char_a_id AND ca.project_id=ci.project_id
                JOIN characters cb ON cb.id=ci.char_b_id AND cb.project_id=ci.project_id
                WHERE ci.project_id=%s
                  AND (%s OR COALESCE(ci.notes, '')<>'reference_analysis')
                  AND (%s OR COALESCE(ca.profile->>'imported_from', '')<>'reference_analysis')
                  AND (%s OR COALESCE(cb.profile->>'imported_from', '')<>'reference_analysis')
                  AND (%s<=0 OR ci.first_meet_chapter IS NULL OR ci.first_meet_chapter<%s)
                  AND (%s<=0 OR ci.last_interact_chapter IS NULL OR ci.last_interact_chapter<%s)
                ORDER BY ci.interaction_count DESC, ci.last_interact_chapter DESC,
                         ci.char_a_id, ci.char_b_id
                LIMIT 1000
                """,
                (
                    project_id, allow_reference_characters, allow_reference_characters,
                    allow_reference_characters, chapter_num, chapter_num,
                    chapter_num, chapter_num,
                ),
            )
            interaction_relations = [
                {
                    "from_id": str(row["char_a_id"]),
                    "to_id": str(row["char_b_id"]),
                    "rel_type": str(row["relationship"] or "acquaintance")[:100],
                    "description": str(row["notes"] or "")[:10_000],
                    "first_meet_chapter": int(row["first_meet_chapter"] or 0),
                    "last_interact_chapter": int(row["last_interact_chapter"] or 0),
                }
                for row in cur.fetchall()
            ]
            relations_by_pair = {
                (item["from_id"], item["to_id"]): item
                for item in _blueprint_relations(project["relation_graph"], characters)
            }
            for item in interaction_relations:
                relations_by_pair[(item["from_id"], item["to_id"])] = item
            relations = list(relations_by_pair.values())[:1000]

            before_chapter = chapter_num if chapter_num > 0 else 1_000_001
            cur.execute(
                """
                SELECT v.volume_num, v.title, v.chapter_start, v.chapter_end,
                       COALESCE(vas.summary, '') AS summary,
                       COALESCE(vas.key_events, '') AS key_events,
                       COALESCE(vas.unresolved_threads, '') AS unresolved_threads,
                       COALESCE(vas.last_chapter_num, 0) AS last_chapter_num
                FROM volumes v
                LEFT JOIN volume_arc_summaries vas
                  ON vas.project_id=v.project_id AND vas.volume_id=v.id
                WHERE v.project_id=%s AND v.chapter_start<%s
                ORDER BY v.volume_num DESC
                LIMIT 10
                """,
                (project_id, before_chapter),
            )
            volume_memories = [
                {
                    "volume_num": int(row["volume_num"] or 0),
                    "title": str(row["title"] or ""),
                    "chapter_start": int(row["chapter_start"] or 0),
                    "chapter_end": int(row["chapter_end"] or 0),
                    "summary": str(row["summary"] or ""),
                    "key_events": str(row["key_events"] or ""),
                    "unresolved_threads": str(row["unresolved_threads"] or ""),
                    "last_chapter_num": int(row["last_chapter_num"] or 0),
                }
                for row in reversed(cur.fetchall())
            ]

            cur.execute(
                """
                SELECT title, style_layer, narrative_layer, atmosphere_layer,
                       sample_texts
                FROM reference_materials
                WHERE project_id=%s AND status='completed'
                ORDER BY created_at DESC
                LIMIT 5
                """,
                (project_id,),
            )
            reference_profiles: list[dict[str, Any]] = []
            reference_samples: list[str] = []
            for row in cur.fetchall():
                profile = {
                    "title": str(row["title"] or ""),
                    "style": _decode_json(row["style_layer"], {}),
                    "narrative": _decode_json(row["narrative_layer"], {}),
                    "atmosphere": _decode_json(row["atmosphere_layer"], {}),
                }
                if any(profile[key] not in ({}, [], "", None) for key in ("style", "narrative", "atmosphere")):
                    reference_profiles.append(profile)
                cached = _decode_json(row["sample_texts"], {})
                if isinstance(cached, dict):
                    for sample in list(cached.get("style") or []) + list(cached.get("sensory") or []):
                        clean = str(sample or "").strip()
                        if clean and clean not in reference_samples:
                            reference_samples.append(clean[:1200])
                            if len(reference_samples) >= 20:
                                break

            if not reference_samples:
                cur.execute(
                    """
                    SELECT c.content
                    FROM reference_book_chapters c
                    JOIN reference_materials r ON r.id=c.ref_id
                    WHERE r.project_id=%s AND r.status='completed'
                      AND NOT c.is_deleted AND COALESCE(c.content, '')<>''
                    ORDER BY c.ref_id, c.chapter_no
                    LIMIT 12
                    """,
                    (project_id,),
                )
                reference_samples = [
                    str(row["content"] or "").strip()[:800]
                    for row in cur.fetchall()
                    if str(row["content"] or "").strip()
                ]
        finally:
            cur.close()

        immutable = _rule_values(project["immutable_rules"])
        mutable = _rule_values(project["mutable_rules"])
        forbidden = _rule_values(project["forbidden_anchors"])
        rules = [
            {
                "id": f"{project_id}:rule:imm:{index}",
                "content": rule,
                "immutable": True,
                "priority": max(1, 10 - index),
            }
            for index, rule in enumerate(immutable)
        ]
        rules.extend(
            {
                "id": f"{project_id}:rule:forbidden:{index}",
                "content": f"禁止出现或映射到：{anchor}",
                "immutable": True,
                "priority": 10,
            }
            for index, anchor in enumerate(forbidden)
        )
        rules.extend(
            {
                "id": f"{project_id}:rule:mut:{index}",
                "content": rule,
                "immutable": False,
                "priority": max(1, 5 - index),
            }
            for index, rule in enumerate(mutable)
        )
        return {
            "project": {"title": project["title"], "genre": project["genre"] or ""},
            "world_content": _decode_json(project["world_content"], {}),
            "characters": characters,
            "foreshadowings": foreshadowings,
            "rules": rules,
            "relations": relations,
            "volume_memories": volume_memories,
            "reference_profiles": reference_profiles,
            "reference_samples": reference_samples[:20],
        }
    finally:
        try:
            conn.rollback()
        except Exception:
            pass
        put_db(conn)


def load_chapter_memory(project_id: str, before_chapter_num: int, limit: int = 12) -> dict[str, Any]:
    """Read recent canonical chapter evidence in one bounded query.

    Drafts and review-pending bodies are deliberately excluded. The relational
    row becomes generation memory only after both publication approval and
    content-derived post-processing have settled.
    """
    psycopg2 = get_psycopg2()
    before = before_chapter_num if before_chapter_num > 0 else 1_000_001
    bounded_limit = max(1, min(int(limit or 12), 30))
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.DictCursor if psycopg2 else None)
        try:
            cur.execute(
                """
                SELECT chapter_num, summary, content
                FROM chapters
                WHERE project_id=%s AND chapter_num<%s
                  AND status='approved' AND post_process_status='completed'
                  AND COALESCE(content, '')<>''
                ORDER BY chapter_num DESC LIMIT %s
                """,
                (project_id, before, bounded_limit),
            )
            rows = cur.fetchall()
        finally:
            cur.close()
    finally:
        try:
            conn.rollback()
        except Exception:
            pass
        put_db(conn)

    records = [
        {
            "chapter_num": int(row["chapter_num"]),
            "summary": str(row["summary"] or "").strip(),
            "content": str(row["content"] or "").strip(),
        }
        for row in reversed(rows)
    ]
    summaries = [
        {
            "chapter_num": item["chapter_num"],
            "summary": item["summary"] or " ".join(item["content"].split())[:500],
        }
        for item in records
    ]
    latest = records[-1]["content"] if records else ""
    paragraphs = split_narrative_paragraphs(latest)
    if not paragraphs and latest:
        paragraphs = [latest[-3000:]]
    return {"summaries": summaries, "paragraphs": paragraphs[-5:]}


def is_canonical_accepted_chapter(
    project_id: str,
    chapter_num: int,
    chapter_version: int,
) -> bool:
    """Confirm that an asynchronous memory callback still matches canonical data.

    Memory refreshes run after the Go transaction commits.  A single bounded
    read prevents a late callback from promoting a superseded draft when a
    chapter has been edited, rejected, or replaced in the meantime.
    """
    if not project_id or chapter_num <= 0 or chapter_version <= 0:
        return False
    psycopg2 = get_psycopg2()
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.DictCursor if psycopg2 else None)
        try:
            cur.execute(
                """
                SELECT version, status, post_process_status
                FROM chapters
                WHERE project_id=%s AND chapter_num=%s
                """,
                (project_id, chapter_num),
            )
            row = cur.fetchone()
        finally:
            cur.close()
    finally:
        try:
            conn.rollback()
        except Exception:
            pass
        put_db(conn)
    if not row:
        return False
    return (
        int(row["version"] or 0) == chapter_version
        and str(row["status"] or "") == "approved"
        and str(row["post_process_status"] or "") == "completed"
    )
