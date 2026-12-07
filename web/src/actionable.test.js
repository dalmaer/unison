import assert from "node:assert/strict";
import test from "node:test";
import {
  buildTodoOptionPayload,
  emptyActionableMessage,
  isTodoActive,
  isTodoMine,
  isTodoSnoozed,
  itemUpdateToActionable,
  mergeProjectActionables,
  mergeUserTodo,
  openActionableCount,
  readProjectScope,
  sortActionables,
  syncCurrentWorkspaceActionables,
  writeProjectScope,
} from "./actionableState.js";

test("snooze and active status predicates", () => {
  const now = 1_000_000;
  assert.equal(isTodoActive({ status: "open" }, now), true);
  assert.equal(isTodoActive({ status: "open", snoozed_until: now - 1 }, now), true);
  assert.equal(isTodoActive({ status: "open", snoozed_until: now + 60_000 }, now), false);
  assert.equal(isTodoSnoozed({ status: "open", snoozed_until: now + 60_000 }, now), true);
  assert.equal(isTodoSnoozed({ status: "done", snoozed_until: now + 60_000 }, now), false);
});

test("mergeProjectActionables merges notify sections without double-counting and skips agents", () => {
  const participants = [
    { id: 1, name: "Alex" },
    { id: 2, name: "Ada", sponsor: { id: 1 } },
    { id: 3, name: "Retired", revoked_at: 10 },
  ];
  const sections = [
    { id: 10, slug: "needs-you", name: "Needs you", icon: "flag", notify: true },
    { id: 11, slug: "agent-work", name: "Agent work", icon: "layers", notify: false },
  ];
  const todos = [
    { id: 1, workspace_id: "ws_1", title: "Rotate key", assignee_id: 1, status: "open", created_at: 100 },
    // Duplicate section_item coming from GET /todos should be stripped before merging live items.
    { id: 50, kind: "section_item", workspace_id: "ws_1", title: "Stale copy", assignee_id: 1, status: "open", created_at: 200 },
  ];
  const items = [
    { id: 50, number: 5, workspace_id: "ws_1", title: "Approve rollout", section_id: 10, assignee_id: 1, status: "open", created_at: 200, choices: ["Yes", "No"] },
    { id: 51, number: 6, workspace_id: "ws_1", title: "Agent item", section_id: 10, assignee_id: 2, status: "open", created_at: 210 },
    { id: 52, number: 7, workspace_id: "ws_1", title: "Revoked human", section_id: 10, assignee_id: 3, status: "open", created_at: 220 },
    { id: 53, number: 8, workspace_id: "ws_1", title: "Quiet section", section_id: 11, assignee_id: 1, status: "open", created_at: 230 },
    { id: 54, number: 9, workspace_id: "ws_1", title: "Unassigned notify", section_id: 10, status: "open", created_at: 240 },
  ];
  const merged = mergeProjectActionables(todos, items, sections, participants, "ws_1");
  assert.equal(merged.length, 2);
  assert.deepEqual(
    merged.map((t) => [t.kind || "todo", t.id, t.title]),
    [
      ["todo", 1, "Rotate key"],
      ["section_item", 50, "Approve rollout"],
    ],
  );
  assert.equal(openActionableCount(todos, { id: 1 }, items, sections, participants, 500), 2);
});

test("sortActionables separates open (oldest first), snoozed (soonest wake), and done (newest first)", () => {
  const now = 1000;
  const { open, snoozed, done } = sortActionables(
    [
      { id: 2, status: "open", created_at: 500 },
      { id: 1, status: "open", created_at: 100 },
      { id: 3, status: "open", created_at: 200, snoozed_until: 5000 },
      { id: 4, status: "open", created_at: 250, snoozed_until: 2000 },
      { id: 5, status: "done", created_at: 100, done_at: 700 },
      { id: 6, status: "done", created_at: 100, done_at: 900 },
    ],
    now,
  );
  assert.deepEqual(open.map((x) => x.id), [1, 2]);
  assert.deepEqual(snoozed.map((x) => x.id), [4, 3]);
  assert.deepEqual(done.map((x) => x.id), [6, 5]);
});

test("cross-workspace mine flag, mergeUserTodo, itemUpdateToActionable, and syncCurrentWorkspaceActionables", () => {
  const me = { id: 1, name: "Alex", emoji: "🧑" };
  assert.equal(isTodoMine({ assignee_id: 99, mine: true }, me), true);
  assert.equal(isTodoMine({ assignee_id: 1, mine: false }, me), false);
  assert.equal(isTodoMine({ assignee_id: 1 }, me), true);

  const prev = { id: 7, workspace_id: "ws_b", workspace_name: "Beta", assignee_id: 42, assignee_name: "Alex", mine: true, status: "open" };
  const merged = mergeUserTodo(prev, { id: 7, workspace_id: "ws_b", status: "done", done_by_id: 42, done_at: 999 }, me);
  assert.equal(merged.workspace_name, "Beta");
  assert.equal(merged.mine, true);
  assert.equal(merged.done_by_name, "Alex");

  const reopened = mergeUserTodo(
    { ...merged, decision: { choice_id: "a", label: "Option A" } },
    { id: 7, workspace_id: "ws_b", status: "open" },
    me,
  );
  assert.equal(reopened.decision, null);

  assert.deepEqual(
    buildTodoOptionPayload([
      { label: "Ship now", description: "Deploy today", recommended: true },
      { label: "Ship now", description: "Duplicate slug" },
      { label: "Other" },
      { label: "   " },
    ]),
    [
      { id: "ship-now", label: "Ship now", description: "Deploy today", recommended: true },
      { id: "ship-now-2", label: "Ship now", description: "Duplicate slug" },
      { id: "other-2", label: "Other" },
    ],
  );

  const prevItem = { id: 9, kind: "section_item", workspace_id: "ws_b", workspace_name: "Beta", mine: true, status: "open", title: "Pick color", item_number: 3 };
  const updatedItem = itemUpdateToActionable(prevItem, { id: 9, number: 3, title: "Pick color", status: "done", answered_choice: "Slate", close_note: "Decision: Slate", closed_at: 1234 });
  assert.equal(updatedItem.status, "done");
  assert.equal(updatedItem.answered_choice, "Slate");
  assert.equal(updatedItem.workspace_name, "Beta");

  const synced = syncCurrentWorkspaceActionables(
    [
      { id: 1, workspace_id: "ws_a", workspace_name: "Alpha", assignee_id: 1, mine: true, title: "Old" },
      { id: 2, workspace_id: "ws_b", workspace_name: "Beta", assignee_id: 9, mine: false, title: "Other" },
    ],
    "ws_a",
    "Alpha",
    [{ id: 1, workspace_id: "ws_a", assignee_id: 1, title: "Fresh" }],
    me,
  );
  assert.equal(synced.length, 2);
  assert.equal(synced.find((x) => x.workspace_id === "ws_a").title, "Fresh");
  assert.equal(synced.find((x) => x.workspace_id === "ws_b").title, "Other");
});

test("project scope persistence and empty-state copy", () => {
  const map = new Map();
  const storage = {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, v),
  };
  assert.equal(readProjectScope(42, storage), "project");
  writeProjectScope(42, "all", storage);
  assert.equal(readProjectScope(42, storage), "all");
  assert.equal(readProjectScope(99, storage), "project");
  assert.equal(readProjectScope(null, storage), "project");

  assert.equal(emptyActionableMessage("project", "mine"), "Nothing waiting on you.");
  assert.equal(emptyActionableMessage("project", "all"), "Nothing waiting on anyone.");
  assert.equal(emptyActionableMessage("all", "mine"), "Nothing waiting on you across your projects.");
  assert.equal(emptyActionableMessage("all", "all"), "Nothing waiting on anyone across your projects.");
});
