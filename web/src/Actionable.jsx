import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Bell, Check, ChevronDown, ChevronRight, CircleCheck, Clock, GitPullRequest, ListTodo, Plus, RotateCcw, Trash2, X } from "lucide-react";
import { PageUnloadingError, api, workspaceApi } from "./api.js";
import { ago, itemNum, name as participantLabel, prLabel, submitOnModEnter } from "./backlogFormat.js";
import {
  actionableKey,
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
  sameActionable,
  sortActionables,
  syncCurrentWorkspaceActionables,
  withTodo,
  writeProjectScope,
} from "./actionableState.js";
import { MemoMarkdown } from "./Markdown.jsx";
import { MentionTextarea } from "./mentions.jsx";
import { itemLink, spaLink } from "./nav.js";
import { SectionIcon } from "./settings/Sections.jsx";
import { useKeyShortcut } from "./shortcuts.jsx";
import Button from "./ui/Button.jsx";
import Checkbox from "./ui/Checkbox.jsx";
import Dialog from "./ui/Dialog.jsx";
import Field from "./ui/Field.jsx";
import { Input, Select } from "./ui/Input.jsx";
import ScreenHead from "./ui/ScreenHead.jsx";

export { isTodoActive, isTodoSnoozed, openActionableCount, withTodo };

const EMPTY_REPOS = [];

// Remember the last "All my projects" list per signed-in user so switching
// screens or workspaces shows cached items immediately while revalidating.
let allTodosCache = { userId: null, list: null };

export function resetAllTodosCacheForTest() {
  allTodosCache = { userId: null, list: null };
}

function getCachedAllTodos(userId) {
  if (!userId || allTodosCache.userId !== userId) return null;
  return allTodosCache.list;
}

function formatWakeTime(ms) {
  return new Date(ms).toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
}

function personDisplay(emoji, pname, id, participants) {
  if (pname) return emoji ? `${emoji} ${pname}` : pname;
  return participantLabel(participants, id);
}

export default function Actionable({
  workspaceId,
  todos,
  todosLoaded = true,
  setTodos,
  items,
  sections = [],
  sectionsLoaded = true,
  onItemUpdated,
  participants,
  me,
  workspace,
  userId = null,
  now: parentNow,
  call,
  onReloadMe,
  onError,
  head,
  error,
}) {
  const currentWorkspaceId = workspaceId || workspace?.id || "";
  const isAgent = Boolean(me?.sponsor);
  const canCrossProject = Boolean(userId) && !isAgent;
  const [scope, setScopeState] = useState(() => (canCrossProject ? readProjectScope(userId) : "project"));
  const [filter, setFilter] = useState(() => (isAgent ? "all" : "mine"));
  const [showSnoozed, setShowSnoozed] = useState(false);
  const [showDone, setShowDone] = useState(false);
  const [creating, setCreating] = useState(false);
  const [completingTodo, setCompletingTodo] = useState(null);
  const cached = canCrossProject ? getCachedAllTodos(userId) : null;
  const [allTodos, setAllTodos] = useState(() => cached || []);
  const [allLoaded, setAllLoaded] = useState(() => cached !== null);
  const [tickNow, setTickNow] = useState(() => parentNow ?? Date.now());
  const now = Math.max(parentNow || 0, tickNow);

  useEffect(() => {
    if (!canCrossProject) {
      setScopeState("project");
      return;
    }
    setScopeState(readProjectScope(userId));
    const hit = getCachedAllTodos(userId);
    setAllTodos(hit || []);
    setAllLoaded(hit !== null);
  }, [canCrossProject, userId]);

  const setScope = useCallback(
    (next) => {
      const normalized = canCrossProject && next === "all" ? "all" : "project";
      setScopeState(normalized);
      if (canCrossProject) writeProjectScope(userId, normalized);
    },
    [canCrossProject, userId],
  );

  useKeyShortcut(
    (e) => !e.shiftKey && (e.key === "c" || e.key === "C"),
    () => setCreating(true),
  );

  const onErrorRef = useRef(onError);
  onErrorRef.current = onError;

  const repos = useMemo(() => workspace?.repos || EMPTY_REPOS, [workspace?.repos]);
  const humans = useMemo(() => participants.filter((p) => !p.sponsor && !p.revoked_at), [participants]);

  const projectTodos = useMemo(
    () => mergeProjectActionables(todos, items, sections, participants, currentWorkspaceId),
    [todos, items, sections, participants, currentWorkspaceId],
  );

  // Fetch cross-project list when viewing "All my projects" (stale-while-revalidate).
  useEffect(() => {
    if (scope !== "all" || !canCrossProject) return;
    let cancelled = false;
    if (getCachedAllTodos(userId) === null) setAllLoaded(false);
    api("GET", "/api/me/todos?status=all&assignee=all")
      .then((list) => {
        if (cancelled) return;
        const normalized = Array.isArray(list) ? list : [];
        allTodosCache = { userId, list: normalized };
        setAllTodos(normalized);
        setAllLoaded(true);
        onErrorRef.current?.("");
      })
      .catch((e) => {
        if (cancelled) return;
        if (!(e instanceof PageUnloadingError)) {
          onErrorRef.current?.(e.message);
        }
        setAllLoaded(true);
      });
    return () => {
      cancelled = true;
    };
  }, [scope, canCrossProject, userId]);

  // Keep current workspace entries in "All my projects" synced with live SSE updates.
  const allTodosRef = useRef(allTodos);
  allTodosRef.current = allTodos;
  useEffect(() => {
    if (scope !== "all" || !allLoaded || !todosLoaded || !sectionsLoaded || !currentWorkspaceId) return;
    setAllTodos((prev) => {
      const next = syncCurrentWorkspaceActionables(prev, currentWorkspaceId, workspace?.name, projectTodos, me);
      if (canCrossProject) allTodosCache = { userId, list: next };
      return next;
    });
  }, [scope, allLoaded, todosLoaded, sectionsLoaded, currentWorkspaceId, workspace?.name, projectTodos, me, canCrossProject, userId]);

  const activeTodos = scope === "all" ? allTodos : projectTodos;
  const activeLoaded = scope === "all" ? allLoaded : todosLoaded;

  // Wake snoozed TODOs live when their snoozed_until timestamp passes.
  useEffect(() => {
    const current = Date.now();
    let nextWake = Infinity;
    for (const t of activeTodos) {
      if (t.kind !== "section_item" && t.status === "open" && t.snoozed_until && t.snoozed_until > current) {
        if (t.snoozed_until < nextWake) nextWake = t.snoozed_until;
      }
    }
    if (!Number.isFinite(nextWake)) return;
    const delay = Math.min(Math.max(100, nextWake - current + 50), 2_147_483_647);
    const timer = window.setTimeout(() => setTickNow(Date.now()), delay);
    return () => window.clearTimeout(timer);
  }, [activeTodos, now]);

  const callForEntry = useCallback(
    (td) => {
      if (scope === "all" && td.workspace_id && td.workspace_id !== currentWorkspaceId) {
        return workspaceApi(td.workspace_id, "");
      }
      return call;
    },
    [scope, currentWorkspaceId, call],
  );

  const runForEntry = useCallback(
    (td, method, suffix, payload) =>
      callForEntry(td)(method, suffix, payload).catch((e) => {
        if (!(e instanceof PageUnloadingError)) onErrorRef.current?.(e.message);
        return undefined;
      }),
    [callForEntry],
  );

  const applyTodoUpdate = useCallback(
    (td, updated) => {
      const wsId = updated.workspace_id || td.workspace_id || currentWorkspaceId;
      if (wsId === currentWorkspaceId) {
        setTodos((list) => withTodo(list, updated));
        onReloadMe?.();
      }
      if (scope === "all") {
        setAllTodos((list) => {
          const next = list.map((x) => (sameActionable(x, td) ? mergeUserTodo(x, updated, me) : x));
          if (canCrossProject) allTodosCache = { userId, list: next };
          return next;
        });
      }
    },
    [currentWorkspaceId, setTodos, onReloadMe, scope, me, canCrossProject, userId],
  );

  const applyItemUpdate = useCallback(
    (td, updatedItem) => {
      const wsId = updatedItem.workspace_id || td.workspace_id || currentWorkspaceId;
      if (wsId === currentWorkspaceId) {
        onItemUpdated?.(updatedItem);
        onReloadMe?.();
      }
      if (scope === "all") {
        setAllTodos((list) => {
          const next = list.map((x) => (sameActionable(x, td) ? itemUpdateToActionable(x, updatedItem) : x));
          if (canCrossProject) allTodosCache = { userId, list: next };
          return next;
        });
      }
    },
    [currentWorkspaceId, onItemUpdated, onReloadMe, scope, canCrossProject, userId],
  );

  const handleCreate = async (payload) => {
    const td = await call("POST", "/todos", payload).catch((e) => {
      if (!(e instanceof PageUnloadingError)) onErrorRef.current?.(e.message);
      return undefined;
    });
    if (!td) return false;
    setTodos((list) => withTodo(list, td));
    onReloadMe?.();
    if (scope === "all") {
      const entry = {
        ...td,
        workspace_id: td.workspace_id || currentWorkspaceId,
        workspace_name: workspace?.name || currentWorkspaceId,
        mine: Boolean(me && td.assignee_id === me.id),
      };
      setAllTodos((list) => {
        const next = [entry, ...list.filter((x) => !sameActionable(x, entry))];
        if (canCrossProject) allTodosCache = { userId, list: next };
        return next;
      });
    }
    return true;
  };

  const handleToggleDone = async (td, { promptNote = false } = {}) => {
    if (td.status === "done") {
      const reopened = await runForEntry(td, "POST", `/todos/${td.id}/reopen`);
      if (reopened) applyTodoUpdate(td, reopened);
      return;
    }
    if (isAgent || promptNote) {
      setCompletingTodo(td);
      return;
    }
    const done = await runForEntry(td, "POST", `/todos/${td.id}/done`, { note: "" });
    if (done) applyTodoUpdate(td, done);
  };

  const handleCompleteWithNote = async (td, note) => {
    if (td.kind === "section_item") {
      const num = td.item_number || itemNum(td.item) || td.id;
      const updated = await runForEntry(td, "POST", `/backlog/${num}/close`, { note });
      if (!updated) return false;
      applyItemUpdate(td, updated);
      setCompletingTodo(null);
      return true;
    }
    const done = await runForEntry(td, "POST", `/todos/${td.id}/done`, { note });
    if (!done) return false;
    applyTodoUpdate(td, done);
    setCompletingTodo(null);
    return true;
  };

  const handleDecide = async (td, payload) => {
    const done = await runForEntry(td, "POST", `/todos/${td.id}/done`, payload);
    if (!done) return false;
    applyTodoUpdate(td, done);
    return true;
  };

  const handleSnooze = async (td, duration) => {
    const updated = await runForEntry(td, "POST", `/todos/${td.id}/snooze`, { duration });
    if (updated) applyTodoUpdate(td, updated);
  };

  const handleDelete = async (td) => {
    if (!window.confirm(`Delete TODO #${td.id} "${td.title}"?`)) return;
    const res = await runForEntry(td, "DELETE", `/todos/${td.id}`);
    if (res !== undefined) {
      if ((td.workspace_id || currentWorkspaceId) === currentWorkspaceId) {
        setTodos((list) => list.filter((x) => x.id !== td.id));
        onReloadMe?.();
      }
      if (scope === "all") {
        setAllTodos((list) => {
          const next = list.filter((x) => !sameActionable(x, td));
          if (canCrossProject) allTodosCache = { userId, list: next };
          return next;
        });
      }
    }
  };

  const shown = useMemo(
    () => (filter === "all" ? activeTodos : activeTodos.filter((t) => isTodoMine(t, me))),
    [activeTodos, filter, me],
  );

  const { open, snoozed, done } = useMemo(() => sortActionables(shown, now), [shown, now]);

  const mineCount = useMemo(
    () =>
      activeTodos.filter(
        (t) => isTodoMine(t, me) && (t.kind === "section_item" ? t.status === "open" : isTodoActive(t, now)),
      ).length,
    [activeTodos, me, now],
  );

  const tools = (
    <div className="todo-controls">
      {canCrossProject && (
        <div className="seg todo-scope" role="group" aria-label="Projects">
          <button type="button" aria-pressed={scope === "project"} onClick={() => setScope("project")}>
            This project
          </button>
          <button type="button" aria-pressed={scope === "all"} onClick={() => setScope("all")}>
            All my projects
          </button>
        </div>
      )}
      <div className="seg todo-filter" role="group" aria-label="Show">
        <button type="button" aria-pressed={filter === "mine"} onClick={() => setFilter("mine")}>
          Mine
        </button>
        <button type="button" aria-pressed={filter === "all"} onClick={() => setFilter("all")}>
          All
        </button>
      </div>
    </div>
  );

  const renderRow = (td) =>
    td.kind === "section_item" ? (
      <NotifyItemRow
        key={actionableKey(td)}
        entry={td}
        crossProject={scope === "all"}
        currentWorkspaceId={currentWorkspaceId}
        participants={participants}
        me={me}
        repos={repos}
        runForEntry={runForEntry}
        onItemUpdated={(updated) => applyItemUpdate(td, updated)}
        onRequestClose={() => setCompletingTodo(td)}
      />
    ) : (
      <TodoRow
        key={actionableKey(td)}
        todo={td}
        crossProject={scope === "all"}
        currentWorkspaceId={currentWorkspaceId}
        items={items}
        participants={participants}
        me={me}
        repos={repos}
        now={now}
        isAgent={isAgent}
        onToggleDone={handleToggleDone}
        onDecide={handleDecide}
        onSnooze={handleSnooze}
        onDelete={handleDelete}
      />
    );

  return (
    <section className="screen" aria-label="Actionable">
      <ScreenHead
        title="Actionable"
        tools={tools}
        note={mineCount ? `${mineCount} waiting on you` : "What only people can do"}
      >
        {head}
        <Button
          variant="primary"
          size="small"
          onClick={() => setCreating(true)}
          disabled={humans.length === 0}
          aria-haspopup="dialog"
          aria-label="New TODO"
        >
          <Plus aria-hidden="true" />
          <span className="label">New TODO</span>
        </Button>
      </ScreenHead>
      {error}
      <div className="screen-body">
        {!activeLoaded ? (
          <p className="empty-row">Loading…</p>
        ) : open.length === 0 ? (
          <p className="recurring-empty todo-empty">{emptyActionableMessage(scope, filter)}</p>
        ) : (
          <div className="todo-list" role="list" aria-label="Open actionable items">
            {open.map(renderRow)}
          </div>
        )}

        {snoozed.length > 0 && (
          <>
            <button
              type="button"
              className="group-head"
              aria-expanded={showSnoozed}
              onClick={() => setShowSnoozed((v) => !v)}
            >
              {showSnoozed ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
              <Clock className="group-head-icon" aria-hidden="true" />
              <span className="group-head-label">Snoozed</span>
              <span className="count">{snoozed.length}</span>
            </button>
            {showSnoozed && (
              <div className="todo-list todo-list-snoozed" role="list" aria-label="Snoozed TODOs">
                {snoozed.map(renderRow)}
              </div>
            )}
          </>
        )}

        {done.length > 0 && (
          <>
            <button
              type="button"
              className="group-head"
              aria-expanded={showDone}
              onClick={() => setShowDone((v) => !v)}
            >
              {showDone ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
              <span className="status done" />
              <span className="group-head-label">Done</span>
              <span className="count">{done.length}</span>
            </button>
            {showDone && (
              <div className="todo-list todo-list-done" role="list" aria-label="Done TODOs">
                {done.map(renderRow)}
              </div>
            )}
          </>
        )}
      </div>

      {creating && (
        <NewTodoDialog
          humans={humans}
          items={items}
          me={me}
          onClose={() => setCreating(false)}
          onCreate={handleCreate}
        />
      )}

      {completingTodo && (
        <CompleteTodoDialog
          todo={completingTodo}
          isAgent={isAgent}
          onClose={() => setCompletingTodo(null)}
          onComplete={handleCompleteWithNote}
        />
      )}
    </section>
  );
}

function SnoozeMenu({ onSnooze }) {
  const [open, setOpen] = useState(false);
  const anchorRef = useRef(null);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e) => {
      if (!anchorRef.current?.contains(e.target)) setOpen(false);
    };
    const onKeyDown = (e) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        setOpen(false);
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open]);

  return (
    <div className="popover-anchor todo-snooze" ref={anchorRef}>
      <Button
        size="small"
        variant="ghost"
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <Clock aria-hidden="true" />
        Snooze
        <ChevronDown aria-hidden="true" />
      </Button>
      {open && (
        <div className="popover todo-snooze-menu" role="menu" aria-label="Snooze for">
          <button
            type="button"
            className="button button-ghost todo-snooze-option"
            role="menuitem"
            onClick={() => {
              setOpen(false);
              onSnooze("1d");
            }}
          >
            1 day
          </button>
          <button
            type="button"
            className="button button-ghost todo-snooze-option"
            role="menuitem"
            onClick={() => {
              setOpen(false);
              onSnooze("1w");
            }}
          >
            1 week
          </button>
        </div>
      )}
    </div>
  );
}

function NotifyItemRow({
  entry,
  crossProject,
  currentWorkspaceId,
  participants,
  me,
  repos,
  runForEntry,
  onItemUpdated,
  onRequestClose,
}) {
  const num = entry.item_number || itemNum(entry.item) || entry.id;
  const sameWorkspace = !currentWorkspaceId || !entry.workspace_id || entry.workspace_id === currentWorkspaceId;
  const targetWs = entry.workspace_id || currentWorkspaceId;
  const linkProps = sameWorkspace
    ? itemLink(num)
    : spaLink(
        entry.section_slug
          ? `/w/${encodeURIComponent(targetWs)}/s/${encodeURIComponent(entry.section_slug)}?item=${num}`
          : `/w/${encodeURIComponent(targetWs)}?item=${num}`,
      );
  const people = sameWorkspace ? participants : [];
  const [busyChoice, setBusyChoice] = useState(null);
  const isDone = entry.status === "done";
  const mine = isTodoMine(entry, me);
  const assignee = personDisplay(entry.assignee_emoji, entry.assignee_name, entry.assignee_id, people);
  const creator = entry.creator_id ? personDisplay(entry.creator_emoji, entry.creator_name, entry.creator_id, people) : "";
  const answerer = entry.answered_by_name || (entry.answered_by_id ? participantLabel(people, entry.answered_by_id) : "");
  const prList = entry.prs?.length ? entry.prs : entry.pr_url ? [{ id: entry.pr_url, url: entry.pr_url }] : [];

  const toggleClose = async () => {
    const updated = isDone
      ? await runForEntry(entry, "POST", `/backlog/${num}/reopen`)
      : await runForEntry(entry, "POST", `/backlog/${num}/close`, { note: "" });
    if (updated) onItemUpdated(updated);
  };

  const answerChoice = async (choice) => {
    setBusyChoice(choice);
    const updated = await runForEntry(entry, "POST", `/backlog/${num}/answer`, { choice });
    setBusyChoice(null);
    if (updated) onItemUpdated(updated);
  };

  return (
    <div role="listitem" className={isDone ? "todo-item todo-done" : "todo-item"}>
      <div className="todo-main">
        <div className="todo-check">
          <Checkbox
            checked={isDone}
            onChange={toggleClose}
            aria-label={isDone ? `Reopen item #${num}: ${entry.title}` : `Close item #${num}: ${entry.title}`}
          />
        </div>
        <div className="todo-content">
          <div className="todo-head-row">
            <span className="item-id">#{num}</span>
            <a className="todo-title todo-item-link" {...linkProps}>
              {entry.title}
            </a>
            {crossProject && entry.workspace_id && (
              <a className="chip todo-project-chip" {...spaLink(`/w/${encodeURIComponent(entry.workspace_id)}`)}>
                {entry.workspace_name || entry.workspace_id}
              </a>
            )}
            {entry.section_name && (
              <a
                className="chip section-chip"
                {...(entry.section_slug && targetWs
                  ? spaLink(`/w/${encodeURIComponent(targetWs)}/s/${encodeURIComponent(entry.section_slug)}`)
                  : {})}
              >
                <SectionIcon icon={entry.section_icon} aria-hidden="true" />
                {entry.section_name}
              </a>
            )}
            <span className={mine ? "chip todo-assignee-mine" : "chip"} title={`For ${assignee}`}>
              for {assignee}
            </span>
            {prList.map((pr) => (
              <a
                key={pr.id}
                className="chip todo-link-chip"
                href={pr.url}
                target="_blank"
                rel="noopener noreferrer"
                title={pr.url}
              >
                <GitPullRequest aria-hidden="true" />
                {prLabel(pr.url, sameWorkspace ? repos : EMPTY_REPOS)}
              </a>
            ))}
          </div>
          {entry.body && (
            <div className="todo-body">
              <MemoMarkdown text={entry.body} />
            </div>
          )}
          {entry.choices?.length > 0 && (
            <div className="todo-choices-bar" role="group" aria-label={`Decision choices for #${num}`}>
              {entry.choices.map((choice) => {
                const selected = entry.answered_choice === choice;
                return (
                  <button
                    key={choice}
                    type="button"
                    className={
                      selected ? "decision-choice decision-choice-inline selected" : "decision-choice decision-choice-inline"
                    }
                    aria-pressed={selected}
                    disabled={busyChoice !== null || isDone}
                    onClick={() => answerChoice(choice)}
                  >
                    {selected && <Check aria-hidden="true" />}
                    <span>{choice}</span>
                  </button>
                );
              })}
            </div>
          )}
          <div className="todo-sub">
            {entry.answered_choice && (
              <span className="todo-done-note">
                Decision: <b>{entry.answered_choice}</b>
                {answerer ? ` by ${answerer}` : ""}
              </span>
            )}
            {isDone ? (
              <>
                <span>closed {entry.done_at ? ago(entry.done_at) : ""}</span>
                {entry.done_note && <span className="todo-done-note">— {entry.done_note}</span>}
              </>
            ) : (
              <span>
                filed {ago(entry.created_at)}
                {creator ? ` by ${creator}` : ""}
              </span>
            )}
          </div>
        </div>
        <div className="todo-actions">
          <a className="button button-ghost todo-open-link" {...linkProps}>
            Open
          </a>
          {isDone ? (
            <Button size="small" variant="ghost" onClick={toggleClose}>
              <RotateCcw aria-hidden="true" />
              Reopen
            </Button>
          ) : (
            <Button size="small" variant="ghost" onClick={onRequestClose} aria-haspopup="dialog">
              <Check aria-hidden="true" />
              Close
            </Button>
          )}
        </div>
      </div>
    </div>
  );
}

function TodoRow({
  todo,
  crossProject,
  currentWorkspaceId,
  items,
  participants,
  me,
  repos,
  now,
  isAgent,
  onToggleDone,
  onDecide,
  onSnooze,
  onDelete,
}) {
  const isDone = todo.status === "done";
  const snoozed = isTodoSnoozed(todo, now);
  const hasOptions = Boolean(todo.options?.length > 0);
  const sameWorkspace = !currentWorkspaceId || !todo.workspace_id || todo.workspace_id === currentWorkspaceId;
  const people = sameWorkspace ? participants : [];
  const linkedItem = todo.item_id ? (sameWorkspace ? items.find((it) => it.id === todo.item_id) : null) || todo.item : null;
  const linkedNum = todo.item_number || itemNum(linkedItem) || todo.item_id;
  const mine = isTodoMine(todo, me);
  const assignee = personDisplay(todo.assignee_emoji, todo.assignee_name, todo.assignee_id, people);
  const creator = todo.creator_id ? personDisplay(todo.creator_emoji, todo.creator_name, todo.creator_id, people) : "";
  const doneBy = todo.done_by_id ? personDisplay(todo.done_by_emoji, todo.done_by_name, todo.done_by_id, people) : "";
  const linkedItemProps = sameWorkspace
    ? itemLink(linkedNum)
    : spaLink(`/w/${encodeURIComponent(todo.workspace_id)}?item=${linkedNum}`);

  return (
    <div
      role="listitem"
      className={["todo-item", isDone && "todo-done", !isDone && snoozed && "todo-snoozed"].filter(Boolean).join(" ")}
    >
      <div className="todo-main">
        {!hasOptions && (
          <div className="todo-check">
            <Checkbox
              checked={isDone}
              onChange={() => onToggleDone(todo)}
              aria-label={isDone ? `Reopen TODO #${todo.id}: ${todo.title}` : `Mark TODO #${todo.id} done: ${todo.title}`}
            />
          </div>
        )}
        <div className="todo-content">
          <div className="todo-head-row">
            <span className="item-id">#{todo.id}</span>
            <span className="todo-title">{todo.title}</span>
            {crossProject && todo.workspace_id && (
              <a className="chip todo-project-chip" {...spaLink(`/w/${encodeURIComponent(todo.workspace_id)}`)}>
                {todo.workspace_name || todo.workspace_id}
              </a>
            )}
            <span className={mine ? "chip todo-assignee-mine" : "chip"} title={`For ${assignee}`}>
              for {assignee}
            </span>
            {todo.item_id && (
              <a
                className="chip todo-link-chip"
                {...linkedItemProps}
                title={linkedItem?.title ? `#${linkedNum}: ${linkedItem.title}` : `Item #${linkedNum}`}
              >
                <ListTodo aria-hidden="true" />#{linkedNum}
                {linkedItem?.title ? ` · ${linkedItem.title}` : ""}
              </a>
            )}
            {todo.pr_url && (
              <a
                className="chip todo-link-chip"
                href={todo.pr_url}
                target="_blank"
                rel="noopener noreferrer"
                title={todo.pr_url}
              >
                <GitPullRequest aria-hidden="true" />
                {prLabel(todo.pr_url, sameWorkspace ? repos : EMPTY_REPOS)}
              </a>
            )}
            {snoozed && (
              <span className="chip todo-snooze-chip" title={`Snoozed until ${new Date(todo.snoozed_until).toLocaleString()}`}>
                <Clock aria-hidden="true" />
                wakes {formatWakeTime(todo.snoozed_until)}
              </span>
            )}
          </div>
          {todo.body && (
            <div className="todo-body">
              <MemoMarkdown text={todo.body} />
            </div>
          )}
          {hasOptions && (
            <DecisionCard
              todo={todo}
              doneBy={doneBy}
              isAgent={isAgent}
              onConfirm={(payload) => onDecide(todo, payload)}
              onReopen={() => onToggleDone(todo)}
            />
          )}
          <div className="todo-sub">
            {isDone ? (
              <>
                <span>
                  done {todo.done_at ? ago(todo.done_at) : ""}
                  {doneBy ? ` by ${doneBy}` : ""}
                </span>
                {!hasOptions && todo.done_note && <span className="todo-done-note">— {todo.done_note}</span>}
              </>
            ) : (
              <span>
                filed {ago(todo.created_at)}
                {creator ? ` by ${creator}` : ""}
              </span>
            )}
          </div>
        </div>
        <div className="todo-actions">
          {!isDone ? (
            <>
              {snoozed ? (
                <Button size="small" variant="ghost" onClick={() => onSnooze(todo, "none")} title="Wake this TODO now">
                  <Bell aria-hidden="true" />
                  Unsnooze
                </Button>
              ) : (
                <SnoozeMenu onSnooze={(dur) => onSnooze(todo, dur)} />
              )}
              {!hasOptions && (
                <Button
                  size="small"
                  variant="secondary"
                  onClick={() => onToggleDone(todo, { promptNote: true })}
                  aria-haspopup="dialog"
                >
                  <Check aria-hidden="true" />
                  Mark done
                </Button>
              )}
            </>
          ) : (
            !hasOptions && (
              <Button size="small" variant="ghost" onClick={() => onToggleDone(todo)} title="Reopen TODO">
                <RotateCcw aria-hidden="true" />
                Reopen
              </Button>
            )
          )}
          <Button
            iconOnly
            variant="ghost"
            className="button-danger"
            aria-label={`Delete TODO #${todo.id}`}
            title="Delete TODO"
            onClick={() => onDelete(todo)}
          >
            <Trash2 aria-hidden="true" />
          </Button>
        </div>
      </div>
    </div>
  );
}

const OTHER_CHOICE = "__other__";

export function DecisionCard({ todo, doneBy = "", isAgent = false, onConfirm, onReopen }) {
  const options = todo.options || [];
  const [selected, setSelected] = useState("");
  const [otherText, setOtherText] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);

  if (todo.status === "done") {
    const label = todo.decision?.label || todo.done_note || "Done";
    const resolvedNote = todo.done_note || todo.decision?.note || "";
    return (
      <div className="decision-card" data-decision-todo={todo.id}>
        <div className="decision-resolved">
          <CircleCheck aria-hidden="true" className="decision-resolved-icon" />
          <div className="decision-resolved-text">
            <span>
              {doneBy ? `Decided by ${doneBy}: ` : "Decided: "}
              <strong>{label}</strong>
            </span>
            {resolvedNote && resolvedNote !== label && <span className="decision-resolved-note">{resolvedNote}</span>}
          </div>
          <Button
            size="small"
            variant="ghost"
            disabled={busy}
            onClick={async () => {
              setBusy(true);
              await onReopen();
              setBusy(false);
            }}
          >
            <RotateCcw aria-hidden="true" />
            Reopen
          </Button>
        </div>
      </div>
    );
  }

  const canSubmit =
    !busy &&
    selected !== "" &&
    (selected !== OTHER_CHOICE || otherText.trim() !== "") &&
    (!isAgent || note.trim() !== "");

  const confirm = async () => {
    if (!canSubmit) return;
    setBusy(true);
    const payload =
      selected === OTHER_CHOICE
        ? { other: otherText.trim(), note: note.trim() }
        : { choice_id: selected, note: note.trim() };
    await onConfirm(payload);
    setBusy(false);
  };

  const isBinary = options.length === 2;
  return (
    <div className="decision-card" data-decision-todo={todo.id}>
      {isBinary ? (
        <div className="decision-binary" role="radiogroup" aria-label={todo.title}>
          {options.map((opt) => {
            const active = selected === opt.id;
            return (
              <button
                key={opt.id}
                type="button"
                role="radio"
                aria-checked={active}
                className={active ? "decision-option decision-option-selected" : "decision-option"}
                onClick={() => setSelected(opt.id)}
              >
                <span className="decision-option-head">
                  <span className="decision-option-label">{opt.label}</span>
                  {opt.recommended && <span className="chip todo-assignee-mine">Recommended</span>}
                </span>
                {opt.description && <span className="decision-option-desc">{opt.description}</span>}
              </button>
            );
          })}
        </div>
      ) : (
        <div className="decision-list" role="radiogroup" aria-label={todo.title}>
          {options.map((opt) => {
            const active = selected === opt.id;
            return (
              <label key={opt.id} className={active ? "decision-radio decision-radio-selected" : "decision-radio"}>
                <input
                  type="radio"
                  name={`decision-${todo.workspace_id || "ws"}-${todo.id}`}
                  checked={active}
                  onChange={() => setSelected(opt.id)}
                />
                <span className="decision-option-body">
                  <span className="decision-option-head">
                    <span className="decision-option-label">{opt.label}</span>
                    {opt.recommended && <span className="chip todo-assignee-mine">Recommended</span>}
                  </span>
                  {opt.description && <span className="decision-option-desc">{opt.description}</span>}
                </span>
              </label>
            );
          })}
        </div>
      )}
      {todo.allow_other && (
        <div className={selected === OTHER_CHOICE ? "decision-other decision-radio-selected" : "decision-other"}>
          <label className="decision-other-toggle">
            <input
              type="radio"
              name={`decision-${todo.workspace_id || "ws"}-${todo.id}`}
              checked={selected === OTHER_CHOICE}
              onChange={() => setSelected(OTHER_CHOICE)}
            />
            <span className="decision-option-label">Other…</span>
          </label>
          {selected === OTHER_CHOICE && (
            <Input
              value={otherText}
              onChange={(e) => setOtherText(e.target.value)}
              placeholder="Specify your choice…"
              aria-label="Other choice"
            />
          )}
        </div>
      )}
      <div className="decision-actions">
        <Input
          className="decision-note-input"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          placeholder={isAgent ? "Note (required for agents)…" : "Optional note…"}
          aria-label="Decision note"
        />
        <Button size="small" variant="primary" disabled={!canSubmit} onClick={confirm}>
          <Check aria-hidden="true" />
          Confirm
        </Button>
      </div>
    </div>
  );
}

export function NewTodoDialog({ initial, humans = [], items = [], me, onClose, onCreate }) {
  const defaultAssignee = useMemo(() => {
    if (initial?.assignee_id) return initial.assignee_id;
    if (me && !me.sponsor && humans.some((p) => p.id === me.id)) return me.id;
    return humans[0]?.id || 0;
  }, [initial?.assignee_id, me, humans]);

  const initialItemNum = useMemo(() => {
    if (!initial?.item_id) return 0;
    const match = items.find((it) => itemNum(it) === initial.item_id) || items.find((it) => it.id === initial.item_id);
    return match ? itemNum(match) : initial.item_id;
  }, [items, initial?.item_id]);

  const [title, setTitle] = useState(initial?.title || "");
  const [assigneeId, setAssigneeId] = useState(defaultAssignee);
  const [body, setBody] = useState(initial?.body || "");
  const [itemId, setItemId] = useState(initialItemNum);
  const [prUrl, setPrUrl] = useState(initial?.pr_url || "");
  const [optionRows, setOptionRows] = useState([]);
  const [allowOther, setAllowOther] = useState(false);
  const [busy, setBusy] = useState(false);

  const builtOptions = useMemo(() => buildTodoOptionPayload(optionRows), [optionRows]);
  const invalidOptionCount = optionRows.length > 0 && builtOptions.length === 1;

  const selectableItems = useMemo(() => {
    const queued = items.filter((it) => it.status !== "done");
    if (initialItemNum && !queued.some((it) => itemNum(it) === initialItemNum)) {
      const extra = items.find((it) => itemNum(it) === initialItemNum || it.id === initial?.item_id);
      if (extra) return [extra, ...queued];
    }
    return queued;
  }, [items, initialItemNum, initial?.item_id]);

  const submit = async (e) => {
    e.preventDefault();
    if (!title.trim() || !assigneeId || invalidOptionCount) return;
    setBusy(true);
    const payload = { title, assignee_id: Number(assigneeId) };
    if (body.trim()) payload.body = body;
    if (itemId > 0) payload.item_id = Number(itemId);
    if (prUrl.trim()) payload.pr_url = prUrl.trim();
    if (builtOptions.length >= 2) {
      payload.options = builtOptions;
      if (allowOther) payload.allow_other = true;
    }
    const ok = await onCreate(payload);
    setBusy(false);
    if (ok) onClose();
  };

  const updateOptionRow = (idx, patch) =>
    setOptionRows((rows) =>
      rows.map((r, i) => {
        if (patch.recommended) return i === idx ? { ...r, ...patch } : { ...r, recommended: false };
        return i === idx ? { ...r, ...patch } : r;
      }),
    );

  const addOptionRow = () =>
    setOptionRows((rows) =>
      rows.length === 0
        ? [
            { label: "", description: "", recommended: false },
            { label: "", description: "", recommended: false },
          ]
        : rows.length < 12
          ? [...rows, { label: "", description: "", recommended: false }]
          : rows,
    );

  const removeOptionRow = (idx) =>
    setOptionRows((rows) => {
      const next = rows.filter((_, i) => i !== idx);
      if (next.length === 0) setAllowOther(false);
      return next;
    });

  return (
    <Dialog title="New TODO" onClose={onClose} className="item-dialog">
      <form className="form item-form" onSubmit={submit} onKeyDown={submitOnModEnter}>
        <Field label="Title">
          <Input
            required
            data-autofocus
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            placeholder="What needs a human's action?"
          />
        </Field>
        <Field label="Assignee">
          <Select required value={assigneeId} onChange={(e) => setAssigneeId(Number(e.target.value))}>
            {humans.map((p) => (
              <option key={p.id} value={p.id}>
                {p.emoji} {p.name}
              </option>
            ))}
          </Select>
        </Field>
        <Field label="Details (optional)">
          <MentionTextarea
            rows={4}
            value={body}
            onChange={(e) => setBody(e.target.value)}
            placeholder="Context, instructions, or links… (Markdown)"
          />
        </Field>
        <Field label="Linked backlog item (optional)">
          <Select value={itemId} onChange={(e) => setItemId(Number(e.target.value))}>
            <option value={0}>None</option>
            {selectableItems.map((it) => (
              <option key={it.id} value={itemNum(it)}>
                #{itemNum(it)} — {it.title}
              </option>
            ))}
          </Select>
        </Field>
        <Field label="Linked GitHub PR URL (optional)">
          <Input
            type="url"
            value={prUrl}
            onChange={(e) => setPrUrl(e.target.value)}
            placeholder="https://github.com/owner/repo/pull/123"
          />
        </Field>
        <div className="todo-options-editor">
          <div className="detail-section-head">
            <span className="field-label">Decision options (optional)</span>
            {optionRows.length < 12 && (
              <Button type="button" size="small" variant="ghost" onClick={addOptionRow}>
                <Plus aria-hidden="true" />
                {optionRows.length === 0 ? "Add choices" : "Add option"}
              </Button>
            )}
          </div>
          {optionRows.map((row, idx) => (
            <div key={idx} className="todo-option-edit-row">
              <Input
                value={row.label}
                onChange={(e) => updateOptionRow(idx, { label: e.target.value })}
                placeholder={`Option ${idx + 1} label`}
                aria-label={`Option ${idx + 1} label`}
              />
              <Input
                value={row.description}
                onChange={(e) => updateOptionRow(idx, { description: e.target.value })}
                placeholder="Description (optional)"
                aria-label={`Option ${idx + 1} description`}
              />
              <Button
                type="button"
                size="small"
                variant={row.recommended ? "secondary" : "ghost"}
                aria-pressed={row.recommended}
                title="Mark recommended"
                onClick={() => updateOptionRow(idx, { recommended: !row.recommended })}
              >
                Rec
              </Button>
              <Button
                type="button"
                iconOnly
                variant="ghost"
                aria-label={`Remove option ${idx + 1}`}
                onClick={() => removeOptionRow(idx)}
              >
                <X aria-hidden="true" />
              </Button>
            </div>
          ))}
          {optionRows.length > 0 && (
            <label className="todo-allow-other-row">
              <Checkbox checked={allowOther} onChange={(v) => setAllowOther(Boolean(v))} />
              <span>Allow free-text &ldquo;Other…&rdquo; choice</span>
            </label>
          )}
          {invalidOptionCount && (
            <p className="field-error" role="alert">
              Add at least 2 options (or clear choices to create a plain TODO).
            </p>
          )}
        </div>
        <p className="muted field-description">
          PR-linked TODOs close automatically when the pull request is merged or closed.
        </p>
        <div className="actions-row dialog-actions">
          <span className="muted dialog-hint">⌘/Ctrl+Enter to create</span>
          <Button type="button" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={busy || !assigneeId || invalidOptionCount}>
            Create TODO
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

function CompleteTodoDialog({ todo, isAgent, onClose, onComplete }) {
  const isItem = todo.kind === "section_item";
  const requireNote = !isItem && isAgent;
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async (e) => {
    e.preventDefault();
    if (requireNote && !note.trim()) return;
    setBusy(true);
    await onComplete(todo, note);
    setBusy(false);
  };

  return (
    <Dialog title={isItem ? `Close: ${todo.title}` : `Done: ${todo.title}`} onClose={onClose} className="item-dialog">
      <form className="form item-form" onSubmit={submit} onKeyDown={submitOnModEnter}>
        <Field label={requireNote ? "Note (required for agents)" : "Note (optional)"}>
          <Input
            required={requireNote}
            data-autofocus
            value={note}
            onChange={(e) => setNote(e.target.value)}
            placeholder="What you did, if it helps whoever filed it"
          />
        </Field>
        <div className="actions-row dialog-actions">
          <Button type="button" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={busy || (requireNote && !note.trim())}>
            {isItem ? "Close item" : "Mark done"}
          </Button>
        </div>
      </form>
    </Dialog>
  );
}
