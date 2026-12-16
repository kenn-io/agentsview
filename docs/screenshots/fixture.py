#!/usr/bin/env python3
"""Configure and validate disposable screenshot application state."""

import argparse
import json
from pathlib import Path
import sqlite3

from corpus import verify

# Fixed archive identity and secrets so project_key hashes and pagination tokens
# never vary across independent captures of the same corpus.
CAPTURE_DATABASE_ID = "11111111-1111-4111-8111-111111111111"
CAPTURE_ARCHIVE_ID = "22222222-2222-4222-8222-222222222222"
CAPTURE_ARCHIVE_SALT = "3" * 64
CAPTURE_CURSOR_SECRET = "QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUE="

_UPDATED_AT_TABLES = (
    "project_identity_observation_changes",
    "session_project_identity_snapshot_changes",
    "usage_session_changes",
    "provider_freshness",
    "session_signal_state",
    "model_pricing",
    "model_pricing_bands",
    "genai_pricing",
)

_OBSERVED_AT_TABLES = (
    "project_identity_observations",
    "session_project_identity_snapshots",
)


def _table_columns(connection, table):
    rows = connection.execute(f"PRAGMA table_info({table})").fetchall()
    return {row[1] for row in rows}


def configure(manifest, settings, root, destination):
    providers = sorted(provider["id"] for provider in settings["session_providers"])
    roots = manifest["source_roots"]
    if not set(roots) <= set(providers):
        raise ValueError("application does not expose every corpus provider")
    lines = [
        'local_machine_name = "dev-laptop"',
        f'cursor_secret = "{CAPTURE_CURSOR_SECRET}"',
        'tool_result_images = "keep"',
        "disabled_agents = " + json.dumps([agent for agent in providers if agent not in roots]),
    ]
    for agent in providers:
        lines.extend([
            "", f"[agents.{json.dumps(agent)}]",
            "dirs = " + json.dumps([str(root / path) for path in roots.get(agent, [])]),
        ])
    destination.write_text("\n".join(lines) + "\n")


def pin_metadata(manifest, database):
    """Pin archive identity keys before sync computes project_key hashes."""
    now = manifest["reference_now"]
    with sqlite3.connect(database.resolve().as_uri() + "?mode=rw", uri=True) as connection:
        connection.execute("PRAGMA foreign_keys = ON")
        if not _table_columns(connection, "archive_metadata"):
            return
        for key, value in (
            ("database_id", CAPTURE_DATABASE_ID),
            ("archive_id", CAPTURE_ARCHIVE_ID),
            ("archive_salt", CAPTURE_ARCHIVE_SALT),
        ):
            connection.execute(
                """INSERT INTO archive_metadata (key, value, created_at, updated_at)
                   VALUES (?, ?, ?, ?)
                   ON CONFLICT(key) DO UPDATE SET
                       value = excluded.value,
                       created_at = excluded.created_at,
                       updated_at = excluded.updated_at""",
                (key, value, now, now),
            )


def apply(manifest, database):
    # mode=rw refuses a missing database; only normal sync creates its schema.
    with sqlite3.connect(database.resolve().as_uri() + "?mode=rw", uri=True) as connection:
        connection.execute("PRAGMA foreign_keys = ON")
        targets = manifest["targets"]
        for name, target in targets.items():
            if connection.execute("SELECT 1 FROM sessions WHERE id = ?",
                                  (target["session_id"],)).fetchone() is None:
                raise ValueError(f"missing parsed session for target {name}")
        for agent in manifest["source_roots"]:
            if not connection.execute("SELECT 1 FROM sessions WHERE agent = ?",
                                      (agent,)).fetchone():
                raise ValueError(f"no parsed sessions for provider {agent}")
        checks = [
            ("thinking", "SELECT 1 FROM messages WHERE session_id = ? AND thinking_text != ''",
             (targets["thinking"]["session_id"],)),
            ("code_block", "SELECT 1 FROM messages WHERE session_id = ? AND instr(content, '```') > 0",
             (targets["code_block"]["session_id"],)),
            ("tool_output", """SELECT 1 FROM tool_calls tc
                JOIN messages m ON m.id = tc.message_id
                WHERE tc.session_id = ? AND m.ordinal = ? AND (
                    tc.result_content != '' OR EXISTS (
                        SELECT 1 FROM tool_result_events e WHERE e.session_id = tc.session_id
                        AND e.tool_call_message_ordinal = m.ordinal AND e.call_index = tc.call_index
                        AND e.content != ''))""",
             (targets["tool_output"]["session_id"], targets["tool_output"]["message_ordinal"])),
            ("subagents", "SELECT 1 FROM sessions WHERE parent_session_id IS NOT NULL", ()),
        ]
        for name, query, params in checks:
            if not connection.execute(query, params).fetchone():
                raise ValueError(f"corpus lacks required {name} content")
        now = manifest["reference_now"]
        session_cols = _table_columns(connection, "sessions")
        session_sets = [
            "machine = 'dev-laptop'",
            "created_at = COALESCE(NULLIF(started_at, ''), ?)",
            "local_modified_at = ?",
        ]
        session_params = [now, now]
        if "sync_marker" in session_cols:
            session_sets.append("sync_marker = ?")
            session_params.append(now)
        connection.execute(f"UPDATE sessions SET {', '.join(session_sets)}", session_params)
        for session in manifest["fixtures"].get("starred_session_ids", []):
            connection.execute("INSERT INTO starred_sessions(session_id, created_at) VALUES (?, ?)",
                               (session, now))
        for insight in manifest["fixtures"].get("insights", []):
            connection.execute("""INSERT INTO insights
                (type, date_from, date_to, project, agent, model, content, created_at)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?)""",
                               (insight["type"], insight["date_from"], insight["date_to"],
                                insight.get("project"), insight["agent"], insight.get("model"),
                                insight["content"], now))
        # Normalize wall-clock timestamps populated by SQLite defaults and
        # triggers during sync and the fixture updates above.
        for table in _OBSERVED_AT_TABLES:
            if "observed_at" in _table_columns(connection, table):
                connection.execute(f"UPDATE {table} SET observed_at = ?", (now,))
        if "updated_at" in _table_columns(connection, "background_migrations"):
            connection.execute(
                """UPDATE background_migrations SET
                   started_at = CASE WHEN started_at IS NOT NULL THEN ? END,
                   updated_at = ?,
                   completed_at = CASE WHEN completed_at IS NOT NULL THEN ? END""",
                (now, now, now),
            )
        for table in _UPDATED_AT_TABLES:
            if "updated_at" in _table_columns(connection, table):
                connection.execute(f"UPDATE {table} SET updated_at = ?", (now,))
        if "updated_at" in _table_columns(connection, "archive_metadata"):
            connection.execute(
                "UPDATE archive_metadata SET created_at = ?, updated_at = ?",
                (now, now),
            )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["configure", "pin-metadata", "apply"])
    parser.add_argument("manifest", type=Path)
    parser.add_argument("target", type=Path)
    parser.add_argument("--settings", type=Path)
    args = parser.parse_args()
    manifest = verify(args.manifest)
    if args.command == "configure":
        configure(manifest, json.loads(args.settings.read_text()), args.manifest.parent, args.target)
    elif args.command == "pin-metadata":
        pin_metadata(manifest, args.target)
    else:
        apply(manifest, args.target)


if __name__ == "__main__":
    main()
