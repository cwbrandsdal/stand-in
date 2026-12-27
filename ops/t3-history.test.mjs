import assert from "node:assert/strict";
import test from "node:test";
import { listT3Threads, readT3Thread } from "./t3-history.mjs";

const thread = { threadId: "t", parentThreadId: "p", relationshipToParent: "fork",
  createdAt: "2026-10-01T00:00:00Z", updatedAt: "2026-10-02T00:00:00Z", archived: true };
const item = { type: "user_message", itemId: "a", updatedAt: thread.createdAt,
  runId: "r", sourceThreadId: "p", visibility: "inherited", position: 0, text: "æ🌐" };
const read = fn => readT3Thread(async a => ({ thread, recentRuns: [], ...await fn(a) }), "env", "work", "t");

test("lists both inventories across cursors, never requests subagents", async () => {
  const rows = await listT3Threads(async q => {
    assert.equal(q.includeSubagents, false);
    assert.equal(q.allProjects, true);
    if (q.archived) return { total: 1, threads: [{ threadId: "old", archivedAt: thread.createdAt }] };
    return { total: 2, threads: [{ threadId: String(q.cursor) }], nextCursor: q.cursor ? null : 1 };
  }, "env");
  assert.deepEqual(rows.map(t => t.threadId), ["0", "1", "old"]);
  await assert.rejects(listT3Threads(async () => ({ total: 2, threads: [] }), "env"));
});

test("reads older and split inherited messages in order with a narrow field list", async () => {
  const value = await read(q => {
    assert.equal(q.view, "messages");
    if (q.itemId) {
      assert.equal(q.textOffset, 3);
      return { items: [{ ...item, text: "end" }] };
    }
    if (q.beforePosition === 9) return { items: [{ ...item, nextTextOffset: 3, textTruncated: true }], hasMore: true };
    return { items: [{ ...item, itemId: "b", position: 9, type: "assistant_message",
      commandOutput: "unwanted", worktreePath: "unwanted" }], earlierPosition: 9, hasMore: false,
      recentRuns: [{ runId: "r", model: "requested", executedModel: "actual" }] };
  });
  assert.equal(value.archived, true);
  assert.equal(value.parentThreadId, "p");
  assert.equal(value.messageCount, 2);
  assert.deepEqual(value.messages.map(m => m.text), ["æ🌐end", "æ🌐"]);
  assert.equal(value.messages[0].executedModel, "actual");
  assert(!JSON.stringify(value).includes("unwanted"));
});

test("keeps empty threads and rejects malformed or out-of-scope data", async () => {
  assert.equal((await read(() => ({ items: [] }))).messageCount, 0);
  for (const data of [
    { thread: { ...thread, relationshipToParent: "subagent" }, items: [] },
    { items: [{ ...item, type: "command" }] },
    { items: [{ ...item, subagentId: "child" }] },
    { items: [{ ...item, nextTextOffset: 5 }] },
    { items: [{ ...item, textTruncated: true }] },
    { items: [item, item] },
    { items: [item], earlierPosition: 4 },
  ]) await assert.rejects(read(() => data));
});
