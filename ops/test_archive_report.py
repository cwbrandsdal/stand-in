import json
from pathlib import Path
import sqlite3
import tempfile
import unittest

from archive_report import report


class ArchiveReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.data = Path(tmp.name)
        root = self.data / "live-conversation-archive"
        root.mkdir()
        self.path = root / "archive.sqlite3"
        db = sqlite3.connect(self.path)
        db.executescript((Path(__file__).parents[1] / "internal/archive/schema.sql").read_text())
        db.executescript("""
            INSERT INTO archive_state VALUES(1,2,x'01','private-store','',0);
            INSERT INTO archive_turns(turn_id,id,started_us,session_id,route,transport,state,gaps) VALUES
             (1,'private-turn',1500000,'private-session','route','websocket','completed',0),
             (2,'b',1600000,'private-session','route','http','partial',2),
             (3,'c',1700000,NULL,'route','http','cancelled',0),
             (4,'d',1800000,NULL,'route','http','open',0),
             (5,'e',1900000,'private-import','t3/history','import','imported',0),
             (6,'f',2000000,NULL,'route','http','completed',0);
            INSERT INTO archive_executions(requested_us,execution_id,turn_id,provider,model,outcome,status,
                    streaming,source,input_tokens,cache_read_tokens,output_tokens,reasoning_tokens,total_tokens) VALUES
             (1500000,'private-failed',1,'p','a','failed',400,0,'unknown',NULL,NULL,NULL,NULL,NULL),
             (1550000,'private-first',1,'p','a','completed',200,1,'provider',90,45,10,5,100),
             (1600000,'private-second',2,'p','a','completed',200,1,'provider',10,10,4,1,14),
             (1650000,'private-third',2,'p','b','completed',200,1,'provider',5000000000,0,0,0,5000000000),
             (2000000,'excluded',6,'p','a','completed',200,1,'provider',1,1,1,1,2);
            INSERT INTO archive_packs VALUES(1,'private-pack');
            INSERT INTO archive_blocks VALUES(1,randomblob(32),1,0,100,34,1,1),(2,randomblob(32),1,100,105,35,1,1);
            INSERT INTO archive_blocks VALUES(3,randomblob(32),4,205,20,4,1,1),(4,randomblob(32),4,225,25,8,1,1);
            INSERT INTO archive_edges VALUES(3,1),(3,4),(4,1),(4,2);
            INSERT INTO archive_events VALUES(1,1,'private-input',3,1,x'00'),(1,2,'private-output',2,1,x'00'),
                (2,1,'private-other',1,1,x'00');
        """)
        db.close()
        db = sqlite3.connect(self.data / "insights.db")
        db.executescript("""
            CREATE TABLE requests(ts_ms,request_id TEXT,total_tokens,ttft_ms,latency_ms,cost_usd);
            INSERT INTO requests VALUES
                (1550,'private-first',100,55,200,1.5),
                (1600,'private-second',14,99,400,2.0),
                (1600,'private-second',14,99,400,2.0),
                (1650,'private-third',5,0,500,NULL),
                (2000,'private-first',10,99,400,3.0);
        """)
        db.close()

    def test_retries_coverage_cost_and_privacy(self):
        before = {p: p.read_bytes() for p in self.data.rglob("*.db*")}
        before[self.path] = self.path.read_bytes()
        result = report(self.data, 1500000, 2000000, after=0)
        self.assertNotIn("private-", json.dumps(result))
        self.assertEqual(result["turns"]["turns"], 4)
        self.assertEqual(result["turns"]["known_sessions"], 1)
        self.assertEqual(result["turns"]["multiple_executions"], 2)
        self.assertEqual(result["turns"]["closed_without_execution"], 1)
        self.assertEqual(result["turns"]["with_gaps"], 1)
        self.assertEqual(result["turns"]["gaps"], 2)
        a, b = result["rows"]
        self.assertEqual((a["executions"], a["unknown_usage"], a["failures"]), (3, 1, 1))
        self.assertEqual((a["total_tokens"], a["reasoning_tokens"], a["cache_read_pct"]), (114, 6, 55.0))
        self.assertEqual((a["matched"], a["ambiguous"], a["priced"]), (1, 1, 1))
        self.assertEqual((a["estimated_usd"], a["p95_ttft_ms"], a["p95_latency_ms"]), (1.5, 55, 200))
        self.assertEqual((b["total_tokens"], b["token_mismatches"]), (5000000000, 1))
        self.assertIsNone(b["estimated_usd"])
        self.assertIsNone(b["p95_ttft_ms"])
        self.assertEqual(result["storage"]["tiny_text_blocks"], 1)
        for path, content in before.items():
            self.assertEqual(content, path.read_bytes())

    def test_coverage_in_both_directions(self):
        db = sqlite3.connect(self.data / "insights.db")
        db.executescript("""
            INSERT INTO requests VALUES
             (1550,'private-excluded',1000,0,0,NULL),(1550,'private-excluded',20,0,0,NULL),
             (1600,NULL,77,0,0,NULL),(1600,'',3,0,0,NULL),(2200,'private-late',9,0,0,NULL);
        """)
        db.close()
        for by in ("all", "model", "sessionsize", "inputsize"):
            summary = report(self.data, 1500000, 2000000, by)["coverage"]
            self.assertEqual(summary, dict(
                insights_requests=8, insights_tokens=1233, insights_without_id=2,
                executions=4, matched=2, ambiguous=1, ambiguous_requests=2,
                token_mismatches=1, archive_tokens=5000000114, archive_only=1, insights_only=2))
        empty = report(self.data, 2100000, 2300000)["coverage"]
        self.assertEqual((empty["executions"], empty["archive_tokens"], empty["insights_only"]), (0, None, 1))
        self.assertIsNone(report(self.data, 1500000, 1550000)["coverage"]["archive_tokens"])

    def test_windows_and_optional_join(self):
        (self.data / "insights.db").unlink()
        for by in ("day", "hour", "provider", "model", "transport", "outcome", "all"):
            data = report(self.data, 1500000, 1550000, by, insights=False, after=1)
            row, = data["rows"]
            self.assertEqual(row["unknown_usage"], 1)
            self.assertIsNone(row["total_tokens"])
            self.assertIsNone(row["matched"])
            self.assertNotIn("coverage", data)
            self.assertEqual(data["storage"]["tiny_text_blocks"], 0)
        self.assertFalse((self.data / "insights.db").exists())
        self.assertEqual(report(self.data, 0, 1, insights=False)["rows"], [])
        for start, end in [(1, 1), (1, 0), (0, 32 * 86400_000_000)]:
            with self.assertRaises(ValueError):
                report(self.data, start, end)
        with self.assertRaises(ValueError):
            report(self.data, 0, 1000, "unsafe")
        with self.assertRaises(sqlite3.OperationalError):
            report(self.data, 0, 1000)
        self.assertFalse((self.data / "insights.db").exists())

    def test_separate_history(self):
        self.path.parent.rename(self.data / "conversation-archive")
        (self.data / "insights.db").unlink()
        result = report(self.data, 0, 2000000, history=True)
        self.assertFalse(result["insights"])
        self.assertNotIn("coverage", result)
        self.assertEqual(result["rows"], [dict(bucket_name="1970-01", threads=1, forks=0, redactions=0)])
        self.assertNotIn("tokens", json.dumps(result))

    def test_reuse_counts_one_occurrence_per_input(self):
        result = report(self.data, 0, 2000000, sample=10)
        # Block 1 occurs twice in the first input but is only counted once
        # there. The second input references it once more. Responses do not count.
        self.assertEqual(result["reuse"], dict(sampled_inputs=2, nodes=5,
                         distinct_text_bytes=65, referenced_text_bytes=97, reuse_pct=32.99))
        self.assertEqual(report(self.data, 0, 2000000, sample=1)["reuse"]["reuse_pct"], 0)
        self.assertIsNone(report(self.data, 0, 1, sample=1)["reuse"]["reuse_pct"])
        with self.assertRaises(ValueError):
            report(self.data, 0, 2000000, sample=501)

    def test_session_and_input_buckets(self):
        sizes = report(self.data, 0, 2000000, "sessionsize")["rows"]
        one, = sizes
        self.assertEqual((one["bucket_name"], one["known_sessions"], one["turns_with_execution"],
                          one["executions"]), ("1–10", 1, 2, 4))
        buckets = report(self.data, 0, 2000000, "inputsize")["rows"]
        self.assertEqual([r["bucket_name"] for r in buckets], ["0–8k", "128k+", "Unknown input"])
        self.assertEqual(sum(r["executions"] for r in buckets), 4)
        self.assertEqual(sum(r["total_tokens"] or 0 for r in buckets), one["total_tokens"])
        self.assertNotIn("private-session", json.dumps(sizes))


if __name__ == "__main__":
    unittest.main()
