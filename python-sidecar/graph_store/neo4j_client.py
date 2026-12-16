"""
Neo4j client wrapper — all graph operations for NovelBuilder.

Design principles:
  • Single Cypher queries for list operations (no N+1)
  • All writes use MERGE to be idempotent
  • Async driver for compatibility with FastAPI event loop
"""
from __future__ import annotations

import logging
import os
from typing import Any

from neo4j import AsyncGraphDatabase, AsyncDriver

from project_scope import graph_memory_group_id

logger = logging.getLogger(__name__)


class Neo4jClient:
    """Singleton async Neo4j client."""

    _instance: "Neo4jClient | None" = None
    _driver: AsyncDriver | None = None

    @classmethod
    def get_instance(cls) -> "Neo4jClient":
        if cls._instance is None:
            cls._instance = cls()
        return cls._instance

    def __init__(self) -> None:
        uri = os.getenv("NEO4J_URI", "bolt://127.0.0.1:7687")
        user = os.getenv("NEO4J_USER", "neo4j")
        password = os.getenv("NEO4J_PASSWORD", "")
        self._driver = AsyncGraphDatabase.driver(uri, auth=(user, password))
        logger.info("Neo4j driver created: %s", uri)

    async def close(self) -> None:
        if self._driver:
            await self._driver.close()

    async def query(
        self, cypher: str, params: dict | None = None, max_records: int | None = None,
    ) -> list[dict[str, Any]]:
        """Execute a read Cypher query and return a bounded list of row dicts."""
        if self._driver is None:
            return []
        async with self._driver.session(default_access_mode="READ") as session:
            result = await session.run(cypher, params or {})
            if max_records is not None:
                records: list[dict[str, Any]] = []
                async for record in result:
                    records.append(record.data())
                    if len(records) >= max(1, max_records):
                        break
                return records
            records = await result.data()
            return records

    async def execute(self, cypher: str, params: dict | None = None) -> None:
        """Execute a write Cypher query."""
        if self._driver is None:
            return
        async with self._driver.session() as session:
            result = await session.run(cypher, params or {})
            await result.consume()

    # ── Schema initialisation ─────────────────────────────────────────────────

    async def ensure_schema(self) -> None:
        """Create indexes and constraints. Idempotent."""
        constraints = [
            "CREATE CONSTRAINT project_id IF NOT EXISTS FOR (p:Project) REQUIRE p.id IS UNIQUE",
            "CREATE CONSTRAINT character_project_id IF NOT EXISTS FOR (c:Character) REQUIRE (c.project_id, c.id) IS UNIQUE",
            "CREATE CONSTRAINT rule_project_id IF NOT EXISTS FOR (r:Rule) REQUIRE (r.project_id, r.id) IS UNIQUE",
            "CREATE CONSTRAINT foreshadowing_project_id IF NOT EXISTS FOR (f:Foreshadowing) REQUIRE (f.project_id, f.id) IS UNIQUE",
            "CREATE CONSTRAINT event_project_id IF NOT EXISTS FOR (e:Event) REQUIRE (e.project_id, e.id) IS UNIQUE",
        ]
        for stmt in constraints:
            try:
                await self.execute(stmt)
            except Exception as exc:
                logger.debug("Constraint already exists or error: %s", repr(exc), exc_info=True)

    # ── Project ───────────────────────────────────────────────────────────────

    async def upsert_project(self, project_id: str, title: str, genre: str) -> None:
        await self.execute(
            """
            MERGE (p:Project {id: $id})
            SET p.title = $title, p.genre = $genre
            """,
            {"id": project_id, "title": title, "genre": genre},
        )

    # ── Characters ────────────────────────────────────────────────────────────

    async def upsert_character(
        self,
        project_id: str,
        char_id: str,
        name: str,
        role_type: str,
        core_traits: str,
    ) -> None:
        """Upsert character node and link to project (single write, no N+1)."""
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            MERGE (c:Character {project_id: $pid, id: $cid})
            SET c.name = $name, c.role_type = $role, c.core_traits = $traits
            MERGE (p)-[:HAS_CHARACTER]->(c)
            """,
            {"pid": project_id, "cid": char_id, "name": name,
             "role": role_type, "traits": core_traits},
        )

    async def upsert_character_relation(
        self,
        project_id: str,
        from_id: str,
        to_id: str,
        rel_type: str,
        description: str = "",
    ) -> None:
        """Create / update a relationship between two characters."""
        await self.execute(
            """
                MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(a:Character {project_id: $pid, id: $from_id})
                MATCH (p)-[:HAS_CHARACTER]->(b:Character {project_id: $pid, id: $to_id})
            MERGE (a)-[r:RELATES_TO {type: $rel_type}]->(b)
            SET r.description = $desc
            """,
            {"pid": project_id, "from_id": from_id, "to_id": to_id,
             "rel_type": rel_type, "desc": description},
        )

    async def upsert_character_relations(self, project_id: str, relations: list[dict]) -> None:
        if not relations:
            return
        await self.execute(
            """
            MATCH (p:Project {id: $pid})
            UNWIND $relations AS relation
            MATCH (p)-[:HAS_CHARACTER]->(a:Character {project_id: $pid, id: relation.from_id})
            MATCH (p)-[:HAS_CHARACTER]->(b:Character {project_id: $pid, id: relation.to_id})
            MERGE (a)-[r:RELATES_TO {type: relation.rel_type}]->(b)
            SET r.description = relation.description
            """,
            {"pid": project_id, "relations": relations},
        )

    async def replace_character_relations(self, project_id: str, relations: list[dict]) -> None:
        """Replace the project's relationship snapshot in one write query."""
        await self.execute(
            """
            MATCH (p:Project {id: $pid})
            OPTIONAL MATCH (p)-[:HAS_CHARACTER]->(existing:Character)-[old:RELATES_TO]->(target:Character {project_id: $pid})
            DELETE old
            WITH DISTINCT p
            UNWIND $relations AS relation
            MATCH (p)-[:HAS_CHARACTER]->(a:Character {project_id: $pid, id: relation.from_id})
            MATCH (p)-[:HAS_CHARACTER]->(b:Character {project_id: $pid, id: relation.to_id})
            MERGE (a)-[r:RELATES_TO {type: relation.rel_type}]->(b)
            SET r.description = relation.description
            """,
            {"pid": project_id, "relations": relations},
        )

    async def replace_character_outgoing_relations(
        self,
        project_id: str,
        character_id: str,
        relations: list[dict],
    ) -> None:
        await self.execute(
            """
            MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(source:Character {project_id: $pid, id: $character_id})
            OPTIONAL MATCH (source)-[old:RELATES_TO]->(:Character {project_id: $pid})
            DELETE old
            WITH DISTINCT p, source
            UNWIND $relations AS relation
            MATCH (p)-[:HAS_CHARACTER]->(target:Character {project_id: $pid, id: relation.to_id})
            MERGE (source)-[r:RELATES_TO {type: relation.rel_type}]->(target)
            SET r.description = relation.description
            """,
            {"pid": project_id, "character_id": character_id, "relations": relations},
        )

    async def upsert_characters(self, project_id: str, characters: list[dict]) -> None:
        if not characters:
            return
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            WITH p
            UNWIND $items AS item
            MERGE (c:Character {project_id: $pid, id: item.id})
            SET c.name=item.name, c.role_type=item.role_type, c.core_traits=item.core_traits
            MERGE (p)-[:HAS_CHARACTER]->(c)
            """,
            {"pid": project_id, "items": characters},
        )

    async def get_all_characters(self, project_id: str) -> list[dict]:
        """
        Single Cypher to get all characters + their relations (no N+1).
        """
        return await self.query(
            """
            MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(c:Character)
            OPTIONAL MATCH (c)-[r:RELATES_TO]->(other:Character {project_id: $pid})
            RETURN c.id AS id, c.name AS name, c.role_type AS role,
                   c.core_traits AS traits,
                   collect({
                     rel_type: r.type,
                     target_id: other.id,
                     target_name: other.name,
                     description: r.description
                   }) AS relations
            """,
            {"pid": project_id},
        )

    async def get_chapter_relationship_context(
        self,
        project_id: str,
        character_names: list[str],
        chapter_before: int,
        limit: int = 40,
    ) -> list[dict]:
        """Return bounded structural paths around chapter-relevant characters."""
        rows = await self.query(
            """
            MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(focus:Character)
            WHERE size($names) = 0 OR focus.name IN $names
            MATCH path=(focus)-[:RELATES_TO*1..2]-(other:Character {project_id: $pid})
            WHERE focus <> other
              AND all(rel IN relationships(path)
                      WHERE coalesce(rel.first_meet_chapter, 0) < $chapter_before
                        AND coalesce(rel.last_interact_chapter, 0) < $chapter_before)
            RETURN [node IN nodes(path) | node.name] AS names,
                   [rel IN relationships(path) | coalesce(rel.type, '关联')] AS relation_types,
                   [rel IN relationships(path) | coalesce(rel.description, '')] AS descriptions,
                   length(path) AS hops
            ORDER BY hops, names
            LIMIT $limit
            """,
            {
                "pid": project_id,
                "names": character_names,
                "chapter_before": max(1, min(int(chapter_before), 1_000_000)),
                "limit": max(1, min(int(limit), 100)),
            },
        )
        unique: list[dict] = []
        seen: set[tuple] = set()
        for row in rows:
            names = [str(item or "") for item in row.get("names", [])]
            relation_types = [str(item or "关联") for item in row.get("relation_types", [])]
            descriptions = [str(item or "") for item in row.get("descriptions", [])]
            key = (tuple(names), tuple(relation_types))
            if len(names) < 2 or key in seen:
                continue
            seen.add(key)
            unique.append({
                "names": names,
                "relation_types": relation_types,
                "descriptions": descriptions,
                "hops": int(row.get("hops") or len(relation_types)),
            })
        return unique

    # ── World rules ───────────────────────────────────────────────────────────

    async def upsert_rule(
        self,
        project_id: str,
        rule_id: str,
        content: str,
        immutable: bool,
        priority: int = 5,
    ) -> None:
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            MERGE (r:Rule {project_id: $pid, id: $rid})
            SET r.content = $content, r.immutable = $immutable, r.priority = $priority
            MERGE (p)-[:HAS_RULE]->(r)
            """,
            {"pid": project_id, "rid": rule_id, "content": content,
             "immutable": immutable, "priority": priority},
        )

    async def upsert_rules(self, project_id: str, rules: list[dict]) -> None:
        if not rules:
            return
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            WITH p
            UNWIND $items AS item
            MERGE (r:Rule {project_id: $pid, id: item.id})
            SET r.content=item.content, r.immutable=item.immutable, r.priority=item.priority
            MERGE (p)-[:HAS_RULE]->(r)
            """,
            {"pid": project_id, "items": rules},
        )

    # ── Foreshadowings ────────────────────────────────────────────────────────

    async def upsert_foreshadowing(
        self,
        project_id: str,
        fs_id: str,
        content: str,
        status: str,
        priority: int,
    ) -> None:
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            MERGE (f:Foreshadowing {project_id: $pid, id: $fid})
            SET f.content = $content, f.status = $status, f.priority = $priority
            MERGE (p)-[:HAS_FORESHADOWING]->(f)
            """,
            {"pid": project_id, "fid": fs_id, "content": content,
             "status": status, "priority": priority},
        )

    async def upsert_foreshadowings(self, project_id: str, foreshadowings: list[dict]) -> None:
        if not foreshadowings:
            return
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            WITH p
            UNWIND $items AS item
            MERGE (f:Foreshadowing {project_id: $pid, id: item.id})
            SET f.content=item.content, f.status=item.status, f.priority=item.priority
            MERGE (p)-[:HAS_FORESHADOWING]->(f)
            """,
            {"pid": project_id, "items": foreshadowings},
        )

    # ── Events (graphiti-extracted) ───────────────────────────────────────────

    async def upsert_event(
        self,
        project_id: str,
        event_id: str,
        description: str,
        chapter_num: int,
        involved_chars: list[str],
    ) -> None:
        """Upsert a story event and link it to characters."""
        await self.execute(
            """
            MERGE (p:Project {id: $pid})
            MERGE (e:Event {project_id: $pid, id: $eid})
            SET e.description = $desc, e.chapter_num = $ch
            MERGE (p)-[:HAS_EVENT]->(e)
            WITH p, e
            OPTIONAL MATCH (:Character {project_id: $pid})-[old:INVOLVED_IN]->(e)
            DELETE old
            WITH DISTINCT p, e
            UNWIND $char_ids AS cid
            MATCH (p)-[:HAS_CHARACTER]->(c:Character {project_id: $pid, id: cid})
            MERGE (c)-[:INVOLVED_IN]->(e)
            """,
            {"pid": project_id, "eid": event_id, "desc": description,
             "ch": chapter_num, "char_ids": involved_chars},
        )

    async def delete_project_graph(self, project_id: str) -> None:
        # Graphiti nodes are partitioned by group_id and are not children of the
        # relationally-owned Project node. Delete that partition explicitly.
        await self.execute(
            """
            MATCH (node {group_id: $group_id})
            DETACH DELETE node
            """,
            {"group_id": graph_memory_group_id(project_id)},
        )
        await self.execute(
            """
            MATCH (p:Project {id: $pid})
            OPTIONAL MATCH (p)-[]->(child)
            WITH p, collect(DISTINCT child) AS children
            WITH [p] + children AS nodes
            UNWIND nodes AS node
            WITH DISTINCT node
            DETACH DELETE node
            """,
            {"pid": project_id},
        )

    async def replace_project_snapshot(
        self,
        project_id: str,
        project: dict,
        characters: list[dict],
        foreshadowings: list[dict],
        rules: list[dict],
        relations: list[dict],
    ) -> None:
        """Atomically replace the relationally-owned portion of a project graph.

        Event nodes are owned by Graphiti extraction and deliberately survive a
        canonical world/character sync. Every statement is set-based and the
        transaction contains only Neo4j writes, never model or database I/O.
        """
        if self._driver is None:
            return

        async def replace(tx) -> None:
            statements = [
                (
                    """
                    MERGE (p:Project {id: $pid})
                    SET p.title=$title, p.genre=$genre
                    """,
                    {"pid": project_id, "title": project.get("title", ""), "genre": project.get("genre", "")},
                ),
                (
                    """
                    MERGE (p:Project {id: $pid})
                    WITH p UNWIND $items AS item
                    MERGE (c:Character {project_id: $pid, id: item.id})
                    SET c.name=item.name, c.role_type=item.role_type, c.core_traits=item.core_traits
                    MERGE (p)-[:HAS_CHARACTER]->(c)
                    """,
                    {"pid": project_id, "items": characters},
                ),
                (
                    """
                    MERGE (p:Project {id: $pid})
                    WITH p UNWIND $items AS item
                    MERGE (f:Foreshadowing {project_id: $pid, id: item.id})
                    SET f.content=item.content, f.status=item.status, f.priority=item.priority
                    MERGE (p)-[:HAS_FORESHADOWING]->(f)
                    """,
                    {"pid": project_id, "items": foreshadowings},
                ),
                (
                    """
                    MERGE (p:Project {id: $pid})
                    WITH p UNWIND $items AS item
                    MERGE (r:Rule {project_id: $pid, id: item.id})
                    SET r.content=item.content, r.immutable=item.immutable, r.priority=item.priority
                    MERGE (p)-[:HAS_RULE]->(r)
                    """,
                    {"pid": project_id, "items": rules},
                ),
                (
                    """
                    MATCH (p:Project {id: $pid})-[:HAS_CHARACTER|HAS_FORESHADOWING|HAS_RULE]->(node)
                    WHERE (node:Character AND NOT node.id IN $character_ids)
                       OR (node:Foreshadowing AND NOT node.id IN $foreshadowing_ids)
                       OR (node:Rule AND NOT node.id IN $rule_ids)
                    DETACH DELETE node
                    """,
                    {
                        "pid": project_id,
                        "character_ids": [item["id"] for item in characters],
                        "foreshadowing_ids": [item["id"] for item in foreshadowings],
                        "rule_ids": [item["id"] for item in rules],
                    },
                ),
                (
                    """
                    MATCH (p:Project {id: $pid})
                    OPTIONAL MATCH (p)-[:HAS_CHARACTER]->(source:Character)-[old:RELATES_TO]->(:Character {project_id: $pid})
                    DELETE old
                    WITH DISTINCT p
                    UNWIND $relations AS relation
                    MATCH (p)-[:HAS_CHARACTER]->(source:Character {project_id: $pid, id: relation.from_id})
                    MATCH (p)-[:HAS_CHARACTER]->(target:Character {project_id: $pid, id: relation.to_id})
                    MERGE (source)-[current:RELATES_TO {type: relation.rel_type}]->(target)
                    SET current.description=relation.description,
                        current.first_meet_chapter=coalesce(relation.first_meet_chapter, 0),
                        current.last_interact_chapter=coalesce(relation.last_interact_chapter, 0)
                    """,
                    {"pid": project_id, "relations": relations},
                ),
            ]
            for cypher, params in statements:
                result = await tx.run(cypher, params)
                await result.consume()

        async with self._driver.session() as session:
            await session.execute_write(replace)

    async def prune_project_entities(
        self,
        project_id: str,
        character_ids: list[str],
        foreshadowing_ids: list[str],
        rule_ids: list[str],
    ) -> None:
        specs = (
            ("HAS_CHARACTER", "Character", character_ids),
            ("HAS_FORESHADOWING", "Foreshadowing", foreshadowing_ids),
            ("HAS_RULE", "Rule", rule_ids),
        )
        for relationship, label, keep_ids in specs:
            await self.execute(
                f"""
                MATCH (p:Project {{id: $pid}})-[:{relationship}]->(node:{label})
                WHERE NOT node.id IN $keep_ids
                DETACH DELETE node
                """,
                {"pid": project_id, "keep_ids": keep_ids},
            )

    # ── Generic entity list (for frontend graph view) ─────────────────────────

    async def get_project_graph(self, project_id: str) -> dict:
        """
        Return all nodes and edges for the project in a single query.
        Used by the frontend GraphMemory view.
        """
        nodes_raw = await self.query(
            """
            MATCH (p:Project {id: $pid})-[rel]->(n)
            RETURN labels(n) AS labels, n.id AS id, n.name AS name,
                   properties(n) AS props, type(rel) AS edge_type
            """,
            {"pid": project_id},
        )

        edges_raw = await self.query(
            """
            MATCH (p:Project {id: $pid})-[:HAS_CHARACTER]->(a:Character)
            MATCH (a)-[r]->(b:Character {project_id: $pid})
            RETURN a.id AS from_id, a.name AS from_name,
                   type(r) AS rel_type,
                   b.id AS to_id, b.name AS to_name
            """,
            {"pid": project_id},
        )

        nodes = [
            {
                "id": r.get("id", ""),
                "label": (r.get("labels") or ["Unknown"])[0],
                "name": r.get("name", r.get("id", "")),
                "props": r.get("props", {}),
            }
            for r in nodes_raw
            if r.get("id")
        ]

        edges = [
            {
                "from": r["from_id"],
                "from_name": r["from_name"],
                "to": r["to_id"],
                "to_name": r["to_name"],
                "type": r["rel_type"],
            }
            for r in edges_raw
            if r.get("from_id") and r.get("to_id")
        ]

        return {"nodes": nodes, "edges": edges}
