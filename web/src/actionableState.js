// Pure state helpers for the Actionable screen (TODOs + notify custom-section items).

const SCOPE_KEY_PREFIX = "unison.actionable.scope.";

export function isTodoSnoozed(td, now = Date.now()) {
  return td.status === "open" && Boolean(td.snoozed_until && td.snoozed_until > now);
}

export function isTodoActive(td, now = Date.now()) {
  return td.status === "open" && (!td.snoozed_until || td.snoozed_until <= now);
}

export function actionableKind(td) {
  return td.kind === "section_item" ? "section_item" : "todo";
}

export function actionableKey(td) {
  return `${actionableKind(td)}-${td.workspace_id || ""}-${td.id}`;
}

export function sameActionable(a, b) {
  return actionableKind(a) === actionableKind(b) && (a.workspace_id || "") === (b.workspace_id || "") && a.id === b.id;
}

export function withTodo(list, td) {
  const rest = list.filter((x) => !(actionableKind(x) === actionableKind(td) && x.id === td.id));
  return [td, ...rest].sort((a, b) => {
    const aDone = a.status === "done" ? 1 : 0;
    const bDone = b.status === "done" ? 1 : 0;
    if (aDone !== bDone) return aDone - bDone;
    const aTime = a.done_at || a.created_at || 0;
    const bTime = b.done_at || b.created_at || 0;
    return bTime - aTime || b.id - a.id;
  });
}

export function isTodoMine(td, me) {
  if (typeof td.mine === "boolean") return td.mine;
  return Boolean(me && td.assignee_id === me.id);
}

export function itemToActionable(it, sec, workspaceId = "") {
  const num = it.number || it.id;
  return {
    kind: "section_item",
    id: it.id,
    workspace_id: it.workspace_id || workspaceId,
    title: it.title,
    body: it.body || "",
    creator_id: it.created_by,
    assignee_id: it.assignee_id,
    item_id: it.id,
    item_number: num,
    item: { id: it.id, number: num, title: it.title, status: it.status },
    pr_url: it.prs?.[0]?.url || "",
    prs: it.prs || [],
    status: it.status === "done" ? "done" : "open",
    done_note: it.close_note || "",
    created_at: it.created_at || 0,
    done_at: it.closed_at || null,
    section_id: sec.id,
    section_slug: sec.slug,
    section_name: sec.name,
    section_icon: sec.icon,
    choices: it.choices || [],
    close_on_answer: Boolean(it.close_on_answer),
    answered_choice: it.answered_choice || "",
    answered_by_id: it.answered_by_id || null,
    answered_at: it.answered_at || null,
  };
}

// mergeProjectActionables combines real workspace TODOs with live human-assigned
// items in notify=true custom sections, avoiding double-counting.
export function mergeProjectActionables(todos = [], items = [], sections = [], participants = [], workspaceId = "") {
  const realTodos = todos.filter((t) => t.kind !== "section_item");
  const notifyById = new Map(sections.filter((s) => s.notify).map((s) => [s.id, s]));
  if (notifyById.size === 0) return realTodos;
  const humanIds = new Set(participants.filter((p) => !p.sponsor && !p.revoked_at).map((p) => p.id));
  const notifyEntries = [];
  for (const it of items) {
    if (!it.section_id || !it.assignee_id) continue;
    const sec = notifyById.get(it.section_id);
    if (!sec) continue;
    if (humanIds.size > 0 && !humanIds.has(it.assignee_id)) continue;
    notifyEntries.push(itemToActionable(it, sec, workspaceId));
  }
  return notifyEntries.length ? [...realTodos, ...notifyEntries] : realTodos;
}

export function openActionableCount(todos, me, items = [], sections = [], participants = [], now = Date.now()) {
  if (!me?.id) return 0;
  return mergeProjectActionables(todos, items, sections, participants).filter(
    (t) => t.assignee_id === me.id && (t.kind === "section_item" ? t.status === "open" : isTodoActive(t, now)),
  ).length;
}

// sortActionables splits entries into active open (oldest first), snoozed
// (soonest wake first), and done (most recently finished first).
export function sortActionables(list, now = Date.now()) {
  const open = [];
  const snoozed = [];
  const done = [];
  for (const t of list) {
    if (t.status === "done") {
      done.push(t);
    } else if (t.kind !== "section_item" && isTodoSnoozed(t, now)) {
      snoozed.push(t);
    } else {
      open.push(t);
    }
  }
  open.sort(
    (a, b) =>
      (a.created_at || 0) - (b.created_at || 0) ||
      actionableKind(a).localeCompare(actionableKind(b)) ||
      a.id - b.id,
  );
  snoozed.sort((a, b) => (a.snoozed_until || 0) - (b.snoozed_until || 0) || a.id - b.id);
  done.sort(
    (a, b) =>
      (b.done_at || b.created_at || 0) - (a.done_at || a.created_at || 0) ||
      actionableKind(a).localeCompare(actionableKind(b)) ||
      b.id - a.id,
  );
  return { open, snoozed, done };
}

export function mergeUserTodo(prev, updated, me) {
  const mine = typeof updated.mine === "boolean" ? updated.mine : prev.mine;
  const doneBySelf =
    updated.status === "done" &&
    updated.done_by_id != null &&
    (updated.done_by_id === me?.id || (mine && updated.done_by_id === prev.assignee_id));
  return {
    ...prev,
    ...updated,
    workspace_name: updated.workspace_name || prev.workspace_name,
    mine,
    snoozed_until: updated.snoozed_until ?? null,
    decision: updated.status === "done" ? (updated.decision ?? null) : null,
    done_by_name:
      updated.status !== "done"
        ? ""
        : updated.done_by_name || (doneBySelf ? me?.name || prev.assignee_name || "" : prev.done_by_name || ""),
    done_by_emoji:
      updated.status !== "done"
        ? ""
        : updated.done_by_emoji || (doneBySelf ? me?.emoji || prev.assignee_emoji || "" : prev.done_by_emoji || ""),
  };
}

export function itemUpdateToActionable(prev, it) {
  const isDone = it.status === "done";
  const num = it.number || prev.item_number || it.id;
  return {
    ...prev,
    title: it.title ?? prev.title,
    body: it.body ?? prev.body,
    status: isDone ? "done" : "open",
    assignee_id: it.assignee_id ?? prev.assignee_id,
    item_number: num,
    item: { id: it.id, number: num, title: it.title ?? prev.title, status: it.status },
    pr_url: it.prs?.[0]?.url ?? prev.pr_url ?? "",
    prs: it.prs ?? prev.prs,
    choices: it.choices ?? prev.choices,
    close_on_answer: it.close_on_answer ?? prev.close_on_answer,
    answered_choice: it.answered_choice ?? "",
    answered_by_id: it.answered_by_id ?? null,
    answered_at: it.answered_at ?? null,
    done_note: it.close_note || "",
    done_at: it.closed_at || null,
  };
}

export function syncCurrentWorkspaceActionables(allTodos, currentWorkspaceId, workspaceName, projectTodos, me) {
  if (!currentWorkspaceId) return allTodos;
  const others = allTodos.filter((t) => t.workspace_id !== currentWorkspaceId);
  const prevByKey = new Map(allTodos.filter((t) => t.workspace_id === currentWorkspaceId).map((t) => [actionableKey(t), t]));
  const current = projectTodos.map((t) => {
    const prev = prevByKey.get(actionableKey({ ...t, workspace_id: t.workspace_id || currentWorkspaceId }));
    return {
      ...prev,
      ...t,
      workspace_id: t.workspace_id || currentWorkspaceId,
      workspace_name: workspaceName || prev?.workspace_name || currentWorkspaceId,
      mine: Boolean(me && t.assignee_id === me.id),
    };
  });
  return [...others, ...current];
}

export function emptyActionableMessage(scope, filter) {
  if (scope === "all") {
    return filter === "mine"
      ? "Nothing waiting on you across your projects."
      : "Nothing waiting on anyone across your projects.";
  }
  return filter === "mine" ? "Nothing waiting on you." : "Nothing waiting on anyone.";
}

export function buildTodoOptionPayload(rows = []) {
  const used = new Set(["other", "__other__"]);
  const out = [];
  for (let i = 0; i < rows.length; i++) {
    const label = String(rows[i]?.label || "").trim();
    if (!label) continue;
    const description = String(rows[i]?.description || "").trim();
    let base = label
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 48);
    if (!base) base = `option-${out.length + 1}`;
    let id = base;
    let suffix = 2;
    while (used.has(id.toLowerCase())) {
      id = `${base}-${suffix++}`;
    }
    used.add(id.toLowerCase());
    const opt = { id, label };
    if (description) opt.description = description;
    if (rows[i]?.recommended) opt.recommended = true;
    out.push(opt);
  }
  return out;
}

export function readProjectScope(userId, storage = typeof localStorage !== "undefined" ? localStorage : null) {
  if (!userId || !storage) return "project";
  try {
    return storage.getItem(`${SCOPE_KEY_PREFIX}${userId}`) === "all" ? "all" : "project";
  } catch {
    return "project";
  }
}

export function writeProjectScope(userId, scope, storage = typeof localStorage !== "undefined" ? localStorage : null) {
  if (!userId || !storage) return;
  try {
    storage.setItem(`${SCOPE_KEY_PREFIX}${userId}`, scope === "all" ? "all" : "project");
  } catch {
    // Private browsing or blocked storage.
  }
}
