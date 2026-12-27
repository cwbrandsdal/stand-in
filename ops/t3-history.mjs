// Use with the authenticated T3 tools. Pass structuredContent from each tool
// call and deliver one complete snapshot at a time to the offline importer.
export async function listT3Threads(list, environmentId) {
  const seen = new Set();
  const threads = [];
  for (const archived of [false, true]) {
    let cursor = 0;
    let expected;
    let count = 0;
    do {
      const page = await list({ environmentId, allProjects: true, archived, includeSubagents: false, limit: 60, cursor });
      expected ??= page.total;
      if (!Number.isSafeInteger(expected) || page.total !== expected) throw Error("T3 inventory changed");
      for (const t of page.threads) {
        if (!t.threadId || seen.has(t.threadId) || !!t.archivedAt !== archived ||
            t.relationshipToParent === "subagent" || t.readOnly) {
          throw Error("Invalid regular T3 inventory");
        }
        seen.add(t.threadId);
        threads.push({ threadId: t.threadId, archived, updatedAt: t.updatedAt, itemCount: t.itemCount });
        count++;
      }
      if (page.nextCursor != null && (!Number.isSafeInteger(page.nextCursor) || page.nextCursor <= cursor)) {
        throw Error("Invalid T3 inventory cursor");
      }
      cursor = page.nextCursor;
    } while (cursor != null);
    if (count !== expected) throw Error("Incomplete T3 inventory");
  }
  return threads;
}

export async function readT3Thread(read, environmentId, environment, threadId) {
  const query = async (args) => {
    const result = await read({ environmentId, threadId, view: "messages", limit: 100,
      maxCharsPerItem: 20000, runLimit: 1, ...args });
    if (result.thread?.threadId !== threadId || result.thread.relationshipToParent === "subagent" ||
        result.thread.readOnly || !Array.isArray(result.items)) throw Error("Invalid T3 message page");
    return result;
  };

  // Start at the newest page to fix the upper bound even on a busy thread.
  // hasMore describes newer items. Only earlierPosition controls this direction.
  let page = await query({ runLimit: 50 });
  const t = page.thread;
  const runs = new Map(page.recentRuns.map(r => [r.runId, r]));
  const pages = [];
  let before = Infinity;
  for (;;) {
    const messages = [];
    let previous = -1;
    for (const item of page.items) {
      if (!Number.isSafeInteger(item.position) || item.position <= previous || item.position >= before ||
          !item.itemId || item.subagentId || !["user_message", "assistant_message"].includes(item.type)) {
        throw Error("Unexpected T3 message or position");
      }
      previous = item.position;
      let part = item;
      let text = part.text ?? "";
      while (part.textTruncated || part.nextTextOffset != null) {
        const offset = part.nextTextOffset;
        if (!Number.isSafeInteger(offset) || offset !== text.length || !offset || offset > (32 << 20)) {
          throw Error("Invalid T3 text cursor");
        }
        const fragment = await query({ itemId: item.itemId, textOffset: offset, limit: 1 });
        part = fragment.items[0];
        if (fragment.items.length !== 1 || part.itemId !== item.itemId || part.position !== item.position ||
            part.type !== item.type || part.updatedAt !== item.updatedAt || !part.text) {
          throw Error("T3 message changed while reading");
        }
        text += part.text;
      }
      const run = runs.get(item.runId);
      messages.push({
        position: item.position, itemId: item.itemId, messageId: item.messageId || undefined,
        runId: item.runId || undefined, sourceThreadId: item.sourceThreadId || undefined,
        visibility: item.visibility || undefined, type: item.type, updatedAt: item.updatedAt,
        requestedModel: run?.model || undefined, executedModel: run?.executedModel || undefined,
        text,
      });
    }
    pages.push(messages);
    if (page.earlierPosition == null) break;
    if (!messages.length || page.earlierPosition !== messages[0].position ||
        page.earlierPosition >= before) throw Error("Invalid T3 history cursor");
    before = page.earlierPosition;
    page = await query({ beforePosition: before });
  }
  const messages = pages.reverse().flat();
  return {
    version: 1, environmentId, environment, threadId, projectId: t.projectId || undefined,
    title: t.title || "", model: t.model || undefined, archived: !!t.archived,
    parentThreadId: t.parentThreadId || undefined, relationshipToParent: t.relationshipToParent || undefined,
    createdAt: t.createdAt, updatedAt: t.updatedAt, messageCount: messages.length, messages,
  };
}
