-- One archive per private directory. Block IDs are local integer keys. Only
-- authenticated digests are used across queue, cache and archive boundaries.
CREATE TABLE IF NOT EXISTS archive_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton=1),
    version INTEGER NOT NULL,
    domain BLOB NOT NULL,
    store_id TEXT NOT NULL,
    active_pack TEXT NOT NULL DEFAULT '',
    pack_size INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS archive_packs (
    pack_id INTEGER PRIMARY KEY,
    pack TEXT UNIQUE NOT NULL
);
CREATE TABLE IF NOT EXISTS archive_blocks (
    block_id INTEGER PRIMARY KEY,
    digest BLOB UNIQUE NOT NULL CHECK (length(digest)=32),
    kind INTEGER NOT NULL,
    pos INTEGER NOT NULL,
    frame_bytes INTEGER NOT NULL,
    plain_bytes INTEGER NOT NULL,
    key_version INTEGER NOT NULL,
    pack_id INTEGER NOT NULL REFERENCES archive_packs(pack_id)
);
CREATE TABLE IF NOT EXISTS archive_keys (
    version INTEGER PRIMARY KEY,
    proof BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS archive_blocks_pack ON archive_blocks (pack_id, pos);

-- Edges are only for reachability. Order and repeated occurrences are stored
-- once in the encrypted parent, never expanded into one row per occurrence.
CREATE TABLE IF NOT EXISTS archive_edges (
    parent INTEGER NOT NULL REFERENCES archive_blocks ON DELETE CASCADE,
    child INTEGER NOT NULL,
    PRIMARY KEY (parent, child)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS archive_turns (
    turn_id INTEGER PRIMARY KEY,
    id TEXT UNIQUE NOT NULL,
    started_us INTEGER NOT NULL,
    session_id TEXT,
    parent_session TEXT,
    previous_response TEXT,
    response_id TEXT,
    route TEXT NOT NULL,
    transport TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open',
    last_seq INTEGER NOT NULL DEFAULT 0,
    written INTEGER NOT NULL DEFAULT 0,
    gaps INTEGER NOT NULL DEFAULT 0,
    redactions INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS archive_session_time ON archive_turns (session_id, started_us) WHERE session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS archive_turn_time ON archive_turns (started_us);
CREATE INDEX IF NOT EXISTS archive_response ON archive_turns (response_id) WHERE response_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS archive_open ON archive_turns (started_us) WHERE state = 'open';

CREATE TABLE IF NOT EXISTS archive_events (
    turn_id INTEGER NOT NULL REFERENCES archive_turns ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    id TEXT NOT NULL UNIQUE,
    root INTEGER REFERENCES archive_blocks,
    key_version INTEGER NOT NULL,
    meta BLOB NOT NULL,
    PRIMARY KEY (turn_id, seq)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS archive_event_root ON archive_events (root) WHERE root IS NOT NULL;

CREATE TABLE IF NOT EXISTS archive_executions (
    requested_us INTEGER NOT NULL,
    execution_id TEXT NOT NULL UNIQUE,
    turn_id INTEGER NOT NULL REFERENCES archive_turns ON DELETE CASCADE,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    outcome TEXT NOT NULL,
    status INTEGER NOT NULL,
    streaming INTEGER NOT NULL,
    source TEXT NOT NULL,
    schema_version INTEGER,
    quality TEXT,
    input_tokens INTEGER,
    uncached_tokens INTEGER,
    cache_read_tokens INTEGER,
    cache_write_tokens INTEGER,
    output_tokens INTEGER,
    reasoning_tokens INTEGER,
    unclassified_tokens INTEGER,
    total_tokens INTEGER
);
CREATE INDEX IF NOT EXISTS archive_execution_turn ON archive_executions (turn_id);
CREATE INDEX IF NOT EXISTS archive_execution_time ON archive_executions (requested_us);

CREATE TABLE IF NOT EXISTS archive_deletions (
    id TEXT PRIMARY KEY,
    deleted_at INTEGER NOT NULL DEFAULT (unixepoch())
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS archive_audit (
    at INTEGER NOT NULL DEFAULT (unixepoch()),
    actor TEXT NOT NULL,
    operation TEXT NOT NULL,
    target TEXT NOT NULL,
    affected INTEGER NOT NULL
);

CREATE VIEW IF NOT EXISTS archive_lineage AS
WITH parents AS (
    SELECT t.*,
           (SELECT count(*) FROM archive_turns p
              WHERE p.response_id=t.previous_response AND p.id<>t.id AND p.started_us<=t.started_us) AS matches,
           (SELECT p.id FROM archive_turns p
              WHERE p.response_id=t.previous_response AND p.id<>t.id AND p.started_us<=t.started_us LIMIT 1) AS parent_id
    FROM archive_turns t
)
SELECT id, session_id, parent_session, previous_response,
       CASE WHEN matches=1 THEN parent_id END AS parent_turn,
       CASE WHEN previous_response IS NULL THEN 'unspecified'
            WHEN matches=0 THEN 'missing'
            WHEN matches=1 THEN 'explicit'
            ELSE 'ambiguous' END AS ancestry,
       route LIKE '%/compact' AS compacted
FROM parents;
