"""Bounded, read-only archive reports. Executed from stdin on the database host."""

import argparse
from array import array
from contextlib import closing
from datetime import datetime, timezone
import json
import math
from pathlib import Path
import sqlite3
import sys
import time
from zoneinfo import ZoneInfo


GROUPS = {
    "model": "e.provider || ' / ' || e.model",
    "provider": "e.provider",
    "hour": "bucket(e.requested_us)",
    "day": "bucket(e.requested_us)",
    "transport": "t.transport",
    "outcome": "e.outcome",
    "sessionsize": """CASE WHEN t.session_id IS NULL THEN 'Unknown session'
        WHEN s.turns<=10 THEN '1–10' WHEN s.turns<=100 THEN '11–100'
        WHEN s.turns<=500 THEN '101–500' ELSE '501+' END""",
    "inputsize": """CASE WHEN e.input_tokens IS NULL THEN 'Unknown input'
        WHEN e.input_tokens<=8000 THEN '0–8k' WHEN e.input_tokens<=32000 THEN '8k–32k'
        WHEN e.input_tokens<=128000 THEN '32k–128k' ELSE '128k+' END""",
    "all": "'all'",
}


def timestamp(us, zone):
    if us is not None:
        return datetime.fromtimestamp(us // 1_000_000, zone).isoformat(timespec="seconds")


class P95:
    """Nearest rank. Retain only numeric samples for the current SQL group."""

    def __init__(self):
        self.samples = array("q")

    def step(self, value):
        if value is not None and value > 0:
            self.samples.append(value)

    def finalize(self):
        if self.samples:
            return sorted(self.samples)[math.ceil(len(self.samples) * 0.95) - 1]


def read_only(path):
    return path.resolve().as_uri() + "?mode=ro"


def storage(db, root, after):
    # Sidecars and queue segments can disappear while the writer is active.
    files = dict(directory_bytes=0, sqlite_bytes=0, pack_bytes=0, spool_bytes=0, other_bytes=0)
    for path in root.rglob("*"):
        try:
            if path.is_symlink() or not path.is_file():
                continue
            size = path.stat().st_size
        except FileNotFoundError:
            continue
        field = "other_bytes"
        if path.name == "archive.sqlite3":
            field = "sqlite_bytes"
        elif path.suffix == ".pack":
            field = "pack_bytes"
        elif path.relative_to(root).parts[0] == "spool":
            field = "spool_bytes"
        files[field] += size
        files["directory_bytes"] += size
    files["schema"] = db.execute("SELECT version FROM archive_state WHERE singleton=1").fetchone()[0]
    files["last_block"] = db.execute("SELECT coalesce(max(block_id),0) FROM archive_blocks").fetchone()[0]
    if after is not None:
        # Single text leaves have a two-byte type and zero-reference header.
        files["blocks_after"] = after
        files.update(db.execute("""
            SELECT count(*) blocks, sum(frame_bytes) frame_bytes,
                   count(*) FILTER (WHERE kind=1 AND plain_bytes<=34) tiny_text_blocks,
                   sum(frame_bytes) FILTER (WHERE kind=1 AND plain_bytes<=34) tiny_text_frame_bytes
            FROM archive_blocks WHERE block_id>? AND block_id<=?
        """, (after, files["last_block"])).fetchone())
    return files


def turns(db, bounds):
    return dict(db.execute("""
        SELECT count(*) turns, count(DISTINCT session_id) known_sessions,
               count(*) FILTER (WHERE session_id IS NULL) without_session,
               count(*) FILTER (WHERE state='completed') completed,
               count(*) FILTER (WHERE state='open') in_progress,
               count(*) FILTER (WHERE state='cancelled') cancelled,
               count(*) FILTER (WHERE state='failed') failed,
               count(*) FILTER (WHERE state='interrupted') interrupted,
               count(*) FILTER (WHERE state='partial') partial,
               count(*) FILTER (WHERE gaps>0) with_gaps, coalesce(sum(gaps),0) gaps,
               coalesce(sum(redactions),0) redactions,
               count(*) FILTER (WHERE state!='open' AND NOT EXISTS
                   (SELECT 1 FROM archive_executions e WHERE e.turn_id=t.turn_id)) closed_without_execution,
               count(*) FILTER (WHERE EXISTS
                   (SELECT 1 FROM archive_executions e WHERE e.turn_id=t.turn_id LIMIT 1 OFFSET 1)) multiple_executions
        FROM archive_turns t WHERE started_us>=:start AND started_us<:end AND transport!='import'
    """, bounds).fetchone())


def reuse(db, bounds, limit):
    # The first event is the incoming request. UNION counts a shared leaf
    # once per input, even if several messages in it reference the same text.
    sample = dict(db.execute("""
        WITH RECURSIVE roots AS MATERIALIZED (
            SELECT t.turn_id,e.root FROM archive_turns t JOIN archive_events e USING(turn_id)
            WHERE started_us>=:start AND started_us<:end AND transport!='import'
              AND e.seq=1 AND e.root IS NOT NULL
            ORDER BY started_us DESC,t.turn_id DESC LIMIT :limit
        ), nodes(turn_id,block_id) AS (
            SELECT turn_id,root FROM roots UNION
            SELECT n.turn_id,e.child FROM nodes n JOIN archive_edges e ON e.parent=n.block_id
            LIMIT 1000001
        ), leaves AS (
            SELECT b.block_id,b.plain_bytes-2 AS bytes,count(*) AS uses
            FROM nodes n JOIN archive_blocks b USING(block_id) WHERE b.kind=1 GROUP BY b.block_id
        )
        SELECT (SELECT count(*) FROM roots) sampled_inputs, (SELECT count(*) FROM nodes) nodes,
               sum(bytes) distinct_text_bytes, sum(bytes*uses) referenced_text_bytes,
               round(100.0*(1.0-sum(bytes)*1.0/nullif(sum(bytes*uses),0)),2) reuse_pct
        FROM leaves
    """, {**bounds, "limit": limit}).fetchone())
    if sample["nodes"] > 1000000:
        raise ValueError("reduce the sample size")
    return sample


def usage(db, bounds, group, insights):
    # Collapse duplicate IDs before joining. Ambiguous rows must neither
    # multiply token totals nor contribute a price or timing measurement.
    matches = """
        SELECT request_id, count(*) n, max(total_tokens) tokens,
               max(ttft_ms) first_ms, max(latency_ms) latency_ms, max(cost_usd) cost
        FROM insights.requests
        WHERE ts_ms>=:start/1000 AND ts_ms<(:end+999)/1000 AND request_id!=''
        GROUP BY request_id
    """ if insights else """
        SELECT NULL request_id, NULL n, NULL tokens, NULL first_ms, NULL latency_ms, NULL cost WHERE 0
    """
    sizes = join = ""
    order = "1"
    if group == "sessionsize":
        sizes = """, sizes AS MATERIALIZED (
            SELECT t.session_id, count(DISTINCT e.turn_id) turns
            FROM archive_executions e JOIN archive_turns t USING(turn_id)
            WHERE e.requested_us>=:start AND e.requested_us<:end
              AND t.session_id IS NOT NULL AND t.transport!='import'
            GROUP BY t.session_id
        )"""
        join = "LEFT JOIN sizes s ON s.session_id=t.session_id"
        order = "min(s.turns) NULLS LAST"
    elif group == "inputsize":
        order = "min(e.input_tokens) NULLS LAST"
    # The only interpolated expressions are fixed SQL from this module.
    rows = db.execute(f"""
        WITH matches AS MATERIALIZED ({matches}) {sizes}
        SELECT {GROUPS[group]} AS bucket_name, count(*) executions,
               count(DISTINCT t.session_id) known_sessions, count(DISTINCT e.turn_id) turns_with_execution,
               count(*) FILTER (WHERE e.outcome IN ('failed','truncated')) failures,
               count(*) FILTER (WHERE e.total_tokens IS NULL) unknown_usage,
               count(*) FILTER (WHERE e.quality IS NOT NULL AND e.quality!='complete') incomplete_usage,
               sum(e.total_tokens) total_tokens, sum(e.input_tokens) input_tokens,
               sum(e.cache_read_tokens) cache_read_tokens, sum(e.cache_write_tokens) cache_write_tokens,
               sum(e.uncached_tokens) uncached_tokens, sum(e.output_tokens) output_tokens,
               sum(e.reasoning_tokens) reasoning_tokens, sum(e.unclassified_tokens) unclassified_tokens,
               round(100.0 * sum(e.cache_read_tokens) / nullif(sum(e.input_tokens),0),2) cache_read_pct,
               round(100.0 * count(*) FILTER (WHERE e.outcome IN ('failed','truncated')) / count(*),2) failure_pct,
               count(*) FILTER (WHERE m.n=1) matched, count(*) FILTER (WHERE m.n>1) ambiguous,
               coalesce(sum(m.n) FILTER (WHERE m.n>1),0) ambiguous_requests,
               count(*) FILTER (WHERE m.n=1 AND m.tokens!=e.total_tokens) token_mismatches,
               count(*) FILTER (WHERE m.n=1 AND m.cost IS NOT NULL) priced,
               round(sum(m.cost) FILTER (WHERE m.n=1),6) estimated_usd,
               count(*) FILTER (WHERE m.n=1 AND m.first_ms>0 AND e.streaming=1 AND e.outcome='completed') ttft_samples,
               p95(m.first_ms) FILTER (WHERE m.n=1 AND e.streaming=1 AND e.outcome='completed') p95_ttft_ms,
               p95(m.latency_ms) FILTER (WHERE m.n=1 AND e.outcome='completed') p95_latency_ms
        FROM archive_executions e JOIN archive_turns t USING(turn_id)
        {join}
        LEFT JOIN matches m ON m.request_id=e.execution_id
        WHERE e.requested_us>=:start AND e.requested_us<:end AND t.transport!='import'
        GROUP BY 1 ORDER BY {order}
    """, bounds)
    result = []
    for record in rows:
        row = dict(record)
        if not insights:
            for field in ("matched", "ambiguous", "ambiguous_requests", "token_mismatches", "priced", "ttft_samples"):
                row[field] = None
        result.append(row)
    return result


def coverage(db, bounds, rows):
    # Archive execution IDs are unique, but Insights can have several rows
    # per ID. Account for those rows separately from missing IDs on either side.
    result = dict(db.execute("""
        SELECT count(*) insights_requests, sum(total_tokens) insights_tokens,
               count(*) FILTER (WHERE request_id IS NULL OR request_id='') insights_without_id
        FROM insights.requests WHERE ts_ms>=:start/1000 AND ts_ms<(:end+999)/1000
    """, bounds).fetchone())
    for key in ("executions", "matched", "ambiguous", "ambiguous_requests", "token_mismatches"):
        result[key] = sum(r[key] for r in rows)
    totals = [r["total_tokens"] for r in rows if r["total_tokens"] is not None]
    result["archive_tokens"] = sum(totals) if totals else None
    result["archive_only"] = result["executions"] - result["matched"] - result["ambiguous"]
    result["insights_only"] = (result["insights_requests"] - result["insights_without_id"]
                               - result["matched"] - result["ambiguous_requests"])
    return result


def report(data, start, end, group="model", history=False, insights=True, after=None, zone=timezone.utc, sample=0):
    if group not in GROUPS or not 0 <= start < end <= 253402300799000000:
        raise ValueError("invalid window or group")
    if not history and end - start > 31 * 86400_000_000:
        raise ValueError("maximum live report window is 31 days")
    if after is not None and not 0 <= after < 2**63:
        raise ValueError("invalid block number")
    if not 0 <= sample <= 500 or (sample and history):
        raise ValueError("invalid sample size")
    root = data / ("conversation-archive" if history else "live-conversation-archive")
    bounds = dict(start=start, end=end)
    deadline = time.monotonic() + 25
    with closing(sqlite3.connect(read_only(root / "archive.sqlite3"), uri=True, timeout=2)) as db:
        db.row_factory = sqlite3.Row
        db.set_progress_handler(lambda: time.monotonic() > deadline, 10000)
        db.executescript("PRAGMA query_only=ON; PRAGMA trusted_schema=OFF; PRAGMA cache_size=-12288;")
        if insights and not history:
            db.execute("ATTACH DATABASE ? AS insights", (read_only(data / "insights.db"),))
            db.execute("PRAGMA insights.cache_size=-8192")
        db.create_aggregate("p95", 1, P95)

        def bucket(us):
            date = datetime.fromtimestamp(us // 1_000_000, zone)
            return date.strftime("%Y-%m-%d %H:00 %z" if group == "hour" else "%Y-%m-%d")

        db.create_function("bucket", 1, bucket, deterministic=True)
        db.execute("BEGIN")
        result = dict(start=timestamp(start, zone), end=timestamp(end, zone),
                      archive="history" if history else "live", insights=insights and not history)
        if history:
            result["by"] = "month"
            result["rows"] = [dict(r) for r in db.execute("""
                SELECT substr(bucket(started_us),1,7) bucket_name, count(*) threads,
                       count(parent_session) forks, sum(redactions) redactions
                FROM archive_turns WHERE transport='import' AND route='t3/history'
                  AND started_us>=:start AND started_us<:end
                GROUP BY 1 ORDER BY 1
            """, bounds)]
        else:
            result["by"] = group
            result["turns"] = turns(db, bounds)
            result["rows"] = usage(db, bounds, group, insights)
            if insights:
                result["coverage"] = coverage(db, bounds, result["rows"])
            if sample:
                result["reuse"] = reuse(db, bounds, sample)
        result["storage"] = storage(db, root, after)
        return result


def main():
    import resource

    # Keep aggregate queries well below the VM's available memory even with
    # an unusually busy interval. A shorter reporting window is always safe.
    resource.setrlimit(resource.RLIMIT_AS, (384 << 20, 384 << 20))
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--start", type=int, required=True)
    parser.add_argument("--end", type=int, required=True)
    parser.add_argument("--by", choices=GROUPS, default="model")
    parser.add_argument("--history", action="store_true")
    parser.add_argument("--archive-only", action="store_true")
    parser.add_argument("--after-block", type=int)
    parser.add_argument("--sample", type=int, default=0)
    args = parser.parse_args()
    result = report(Path("/opt/cliproxyapi/data"), args.start, args.end, args.by, args.history,
                    not args.archive_only, args.after_block, ZoneInfo("Europe/Oslo"), args.sample)
    print(json.dumps(result, allow_nan=False))


if __name__ == "__main__":
    try:
        main()
    except (sqlite3.Error, OSError, ValueError, OverflowError, KeyError, MemoryError):
        sys.exit("Archive report unavailable. Check the window, database access and query budget.")
