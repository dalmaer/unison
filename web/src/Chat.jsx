import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { clearDraft, getDraft, resolveImageUploadInDraft, setDraft } from "./chatDrafts.js";
import { Check, CircleAlert, CircleCheck, Ellipsis, ListChecks, ListPlus, MessageSquare, Pause, Play, Repeat, Reply, RotateCcw, Undo2, UserCheck, UserMinus, UserPlus, X } from "lucide-react";
import { itemNum } from "./backlogFormat.js";
import { itemLink, messageHref, readIntParam, threadHref, withSearchParam } from "./nav.js";
import Button from "./ui/Button.jsx";
import CopyLinkButton from "./ui/CopyLinkButton.jsx";
import { MentionProvider, MentionTextarea } from "./mentions.jsx";
import Markdown, { refersToPR } from "./Markdown.jsx";
import MessageFold from "./MessageFold.jsx";
import ScreenHead from "./ui/ScreenHead.jsx";

// The workspace chat room, a screen of its own. Threads are one level deep.
// The main log lists the messages that start threads; one with replies shows
// a thread summary that opens the thread in a panel beside the log (over it
// on phones), with its own composer. head is the
// header's shared controls (who's here, Invite), error the workspace's
// error bar. updateMessages updates the shown messages in place (for
// optimistic reactions). Messages after newAfter are new to you: those that
// mention you are highlighted. mention (a name) starts the message with
// "@Name "; onMentioned says it was used. A message can ask the people it
// @mentions to act (action_required): it stands out for them, with Done.
// A message can be about a backlog item: it shows a chip that opens the item.
// `shown` ({id, at}) is a message to scroll to and highlight. Hovering (or
// focusing) a message shows its actions: reply (in its thread), and the
// reactions. activity (events) shows between the messages, by time, as
// one-line updates: items added, closed and reopened, people joining and
// leaving (#93).

// REACTIONS are the emoji anyone can put on a message (the server accepts
// exactly these).
export const REACTIONS = [
  { emoji: "👍", label: "Thumbs up" },
  { emoji: "👎", label: "Thumbs down" },
  { emoji: "❤️", label: "Heart" },
  { emoji: "💪", label: "Muscle" },
  { emoji: "💯", label: "100" },
  { emoji: "🚀", label: "Rocket" },
  { emoji: "🎉", label: "Party popper" },
  { emoji: "😂", label: "Laughing" },
];

function urlThreadId() {
  if (typeof window === "undefined") return null;
  return readIntParam(window.location.search, "thread");
}

export default function Chat({ workspaceId, messages, activity = [], updateMessages, newAfter, mention, onMentioned, items, participants, me, call, onError, shown, requestedThread, head, error, hasMoreMessages = false, loadingOlder = false, onLoadOlder }) {
  const [actionsFor, setActionsFor] = useState(null); // Touch: the message whose actions are shown.
  const [threadId, setThreadIdState] = useState(() => urlThreadId() ?? requestedThread?.id ?? null); // The thread open in the panel (its first message).
  const [fetchedThread, setFetchedThread] = useState(null); // { rootId, messages }: fetched via GET /messages/{id}/thread for archived or partial threads.
  const [threadNotice, setThreadNotice] = useState("");
  const [prefill, setPrefill] = useState(null); // {text, at}: start the thread composer with this.
  const [localMention, setLocalMention] = useState(null);
  const setThreadId = useCallback((next, { preserveHash = false } = {}) => {
    setThreadIdState(next);
    if (typeof window !== "undefined") {
      window.history.replaceState(null, "", withSearchParam(window.location.href, "thread", next, { clearHash: !preserveHash }));
    }
  }, []);
  useEffect(() => {
    const onPop = () => setThreadIdState(urlThreadId());
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);
  useEffect(() => {
    if (requestedThread?.id) setThreadIdState(requestedThread.id);
  }, [requestedThread?.id, requestedThread?.at]);
  useEffect(() => {
    if (!threadNotice) return;
    const t = setTimeout(() => setThreadNotice(""), 5000);
    return () => clearTimeout(t);
  }, [threadNotice]);
  const bottom = useRef(null);
  const logRef = useRef(null);
  const initialScrolled = useRef(false);
  const pinnedToBottom = useRef(true);
  const scrollSnapshot = useRef({ height: 0, top: 0, firstId: null });
  // Messages you sent that the server hasn't confirmed yet (#128): shown at
  // once, kept out of messages so they never count as read or unread.
  const [pending, setPending] = useState([]);
  const shownMessages = pending.length ? [...messages, ...pending] : messages;
  const oldestMsgTime = hasMoreMessages && messages.length ? messages[0].created_at : 0;
  const visibleActivity = oldestMsgTime ? activity.filter((e) => e.created_at >= oldestMsgTime) : activity;
  const firstId = messages[0]?.id ?? null;

  useLayoutEffect(() => {
    const el = logRef.current;
    if (!el) return;
    const prev = scrollSnapshot.current;
    if (!initialScrolled.current && (shownMessages.length > 0 || visibleActivity.length > 0)) {
      el.scrollTop = el.scrollHeight;
      initialScrolled.current = true;
      pinnedToBottom.current = true;
    } else if (prev.firstId !== null && firstId !== null && firstId < prev.firstId) {
      el.scrollTop = prev.top + (el.scrollHeight - prev.height);
    } else if (pinnedToBottom.current || pending.length > 0) {
      el.scrollTop = el.scrollHeight;
    }
    scrollSnapshot.current = { height: el.scrollHeight, top: el.scrollTop, firstId };
  }, [shownMessages.length, visibleActivity.length, firstId, pending.length]);

  const onLogScroll = () => {
    const el = logRef.current;
    if (!el) return;
    pinnedToBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
    scrollSnapshot.current = { ...scrollSnapshot.current, top: el.scrollTop };
    if (hasMoreMessages && !loadingOlder && el.scrollTop < 120) {
      onLoadOlder?.();
    }
  };

  const byId = useMemo(() => new Map(shownMessages.map((m) => [m.id, m])), [shownMessages]);
  const replies = useMemo(() => {
    const map = new Map();
    for (const m of shownMessages) {
      if (m.parent_id && byId.has(m.parent_id)) {
        map.set(m.parent_id, [...(map.get(m.parent_id) || []), m]);
      }
    }
    return map;
  }, [shownMessages, byId]);
  const roots = shownMessages.filter((m) => !m.parent_id || !byId.has(m.parent_id));
  const log = byTime(roots, visibleActivity);

  // Fetch the complete thread directly via GET /messages/{id}/thread when
  // opening a thread (especially archived threads outside the loaded page or
  // links that passed a reply ID as ?thread=<replyId>).
  const fetchedRootId = fetchedThread?.rootId ?? null;
  const threadInLoaded = threadId !== null && byId.has(threadId);
  useEffect(() => {
    if (!call || typeof threadId !== "number") return;
    if (fetchedRootId === threadId) return;
    let active = true;
    call("GET", `/messages/${threadId}/thread`)
      .then((list) => {
        if (!active || !Array.isArray(list) || list.length === 0) return;
        const root = list[0];
        setFetchedThread({ rootId: root.id, messages: list });
        if (root.id !== threadId) {
          setThreadId(root.id, { preserveHash: true });
        }
      })
      .catch(() => {
        if (!active) return;
        if (!threadInLoaded) {
          setThreadNotice(`There's no thread #${threadId}.`);
          setThreadId(null);
        }
      });
    return () => {
      active = false;
    };
  }, [call, threadId, fetchedRootId, threadInLoaded, setThreadId]);

  // Combine the fetched thread snapshot with live/pending messages so SSE
  // replies, reactions, and action updates always win without shifting the
  // main chat log's pagination cursor.
  const threadMessages = useMemo(() => {
    if (!threadId) return [];
    const merged = new Map();
    if (fetchedThread?.rootId === threadId) {
      for (const m of fetchedThread.messages) merged.set(m.id, m);
    }
    const pendingInThread = [];
    for (const m of shownMessages) {
      if (m.id === threadId || m.parent_id === threadId) {
        if (m.pending) pendingInThread.push(m);
        else merged.set(m.id, m);
      }
    }
    const confirmed = [...merged.values()].sort((a, b) => a.id - b.id);
    return pendingInThread.length ? [...confirmed, ...pendingInThread] : confirmed;
  }, [threadId, fetchedThread, shownMessages]);

  const thread = threadId ? threadMessages.find((m) => m.id === threadId) || byId.get(threadId) || null : null;
  const threadReplies = useMemo(() => (thread ? threadMessages.filter((m) => m.parent_id === thread.id) : []), [thread, threadMessages]);
  const threadRepliesMap = useMemo(() => (thread ? new Map([[thread.id, threadReplies]]) : replies), [thread, threadReplies, replies]);

  // If a deep-linked message (#msg-id) is outside the currently loaded page,
  // fetch its thread directly in one request instead of paginating page by page.
  const shownInLoaded = Boolean(shown && (byId.has(shown.id) || threadMessages.some((m) => m.id === shown.id)));
  useEffect(() => {
    if (!shown || !call || shownInLoaded) return;
    let active = true;
    call("GET", `/messages/${shown.id}/thread`)
      .then((list) => {
        if (!active || !Array.isArray(list) || list.length === 0) return;
        const root = list[0];
        setFetchedThread({ rootId: root.id, messages: list });
        setThreadId(root.id, { preserveHash: true });
      })
      .catch(() => {
        if (!active) return;
        setThreadNotice(`There's no message #${shown.id}.`);
      });
    return () => {
      active = false;
    };
  }, [shown?.id, shown?.at, call, shownInLoaded, setThreadId]);

  useOpenShownThread(shown, byId, setThreadId);
  const shownMessage = shown ? byId.get(shown.id) || threadMessages.find((m) => m.id === shown.id) || null : null;
  const shownParent = shownMessage?.parent_id ? shownMessage.parent_id : null;
  const threadReady = !shownParent || thread?.id === shownParent;
  const searchableMessages = useMemo(
    () => (threadMessages.length ? [...messages, ...threadMessages.filter((m) => !byId.has(m.id))] : messages),
    [messages, threadMessages, byId],
  );
  const flashed = useShowMessage(shown, searchableMessages, threadReady, Boolean(thread));
  const readUpTo = useThreadsRead(thread, threadRepliesMap);
  useEffect(() => {
    if (!thread) return;
    const onKey = (e) => e.key === "Escape" && setThreadId(null);
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [Boolean(thread), setThreadId]);

  // Reply: in the message's thread (opening it), to its author (a
  // prefilled @mention).
  const startReply = (root, target) => {
    setThreadId(root.id);
    const author = participants.find((p) => p.id === target.author_id);
    setPrefill({ threadId: root.id, text: author && author.id !== me?.id ? `@${author.name} ` : "", at: Date.now() });
    setActionsFor(null);
  };
  // react toggles your reaction. It shows at once (optimistically); the
  // live update that follows brings what the server says everyone sees, and
  // a failed call puts it back.
  const react = async (m, emoji) => {
    const mine = m.reactions?.some((r) => r.emoji === emoji && r.by.includes(me?.id));
    const apply = (list, on) => list.map((x) => (x.id === m.id ? { ...x, reactions: withReaction(x.reactions || [], emoji, me?.id, on) } : x));
    const show = (on) => {
      updateMessages((list) => apply(list, on));
      setFetchedThread((ft) => (ft ? { ...ft, messages: apply(ft.messages, on) } : ft));
    };
    show(!mine);
    try {
      await call(mine ? "DELETE" : "PUT", `/messages/${m.id}/reactions/${encodeURIComponent(emoji)}`);
    } catch (err) {
      show(mine);
      onError(err.message);
    }
  };
  // setDone marks a message that asks you to act done (or not), at once;
  // a failed call puts it back.
  const setDone = async (m, done) => {
    const apply = (list, on) => list.map((x) => (x.id === m.id ? { ...x, done_by: withDone(x, me?.id, on) } : x));
    const show = (on) => {
      updateMessages((list) => apply(list, on));
      setFetchedThread((ft) => (ft ? { ...ft, messages: apply(ft.messages, on) } : ft));
    };
    show(done);
    try {
      await call(done ? "POST" : "DELETE", `/messages/${m.id}/done`);
    } catch (err) {
      show(!done);
      onError(err.message);
    }
  };
  const body = useRef(null);
  const [threadWidth, setThreadWidth] = useStoredWidth();
  // send posts a message, showing it at once (#128). When the server
  // answers, its copy takes the pending one's place (the live update may
  // have brought it already); a failure takes it away and says why.
  // shown adds what only the pending copy shows (the linked item's chip).
  const send = async (fields, shown = {}) => {
    // Who it asks to act is the server's to say, so the pending copy doesn't.
    const temp = { ...fields, ...shown, action_required: undefined, id: `pending-${Date.now()}`, pending: true, author_id: me?.id, created_at: Date.now(), reactions: [] };
    setPending((list) => [...list, temp]);
    try {
      const m = await call("POST", "/messages", fields);
      updateMessages((list) => (list.some((x) => x.id === m.id) ? list : [...list, m].sort((a, b) => a.id - b.id)));
      return true;
    } catch (err) {
      onError(err.message);
      return false;
    } finally {
      setPending((list) => list.filter((x) => x !== temp));
    }
  };
  const messageProps = (m, root, inThread = false) => ({
    workspaceId,
    message: m,
    inThread,
    inMainLog: byId.has(m.id),
    onDone: (done) => setDone(m, done),
    isNew: m.id > newAfter,
    participants,
    me,
    flashed,
    onReply: () => startReply(root, m),
    onReact: (emoji) => react(m, emoji),
    actionsOpen: actionsFor === m.id,
    onToggleActions: () => setActionsFor(actionsFor === m.id ? null : m.id),
  });
  const composerProps = { workspaceId, items, send };
  const insertMention = (name) => {
    if (thread) setPrefill({ threadId: thread.id, text: `@${name} `, at: Date.now() });
    else setLocalMention(name);
  };

  return (
    <section className={thread ? "screen chat chat-thread-open" : "screen chat"} aria-label="Chat">
      <ScreenHead title="Chat">{head}</ScreenHead>
      {error}
      {threadNotice && (
        <p role="status" className="error-bar notice-bar">
          <span>{threadNotice}</span>
        </p>
      )}
      <MentionProvider onMentionClick={insertMention}>
      <div className="chat-body" ref={body} style={threadWidth ? { "--thread-width": `${threadWidth}px` } : undefined}>
        <div className="chat-main">
          <div className="chat-log" ref={logRef} onScroll={onLogScroll}>
            {hasMoreMessages && (
              <div className="chat-older-bar" role={loadingOlder ? "status" : undefined}>
                {loadingOlder ? (
                  "Loading older messages…"
                ) : (
                  <button type="button" className="chat-older-btn" onClick={() => onLoadOlder?.()}>
                    Load older messages
                  </button>
                )}
              </div>
            )}
            {roots.length === 0 && <p className="chat-empty">No messages yet. Say hello.</p>}
            {log.map(({ message: m, event }) =>
              event ? (
                <ActivityLine key={`e${event.seq}`} event={event} participants={participants} />
              ) : (
              <Message key={m.id} {...messageProps(m, m)}>
                {replies.has(m.id) && (
                  <ThreadSummary
                    replies={replies.get(m.id)}
                    participants={participants}
                    me={me}
                    newAfter={Math.max(newAfter, readUpTo[m.id] || 0)}
                    open={threadId === m.id}
                    onOpen={() => setThreadId(threadId === m.id ? null : m.id)}
                  />
                )}
              </Message>
              ),
            )}
            <div ref={bottom} />
          </div>
          <Composer
            {...composerProps}
            mention={localMention || mention}
            onMentioned={() => {
              if (localMention) setLocalMention(null);
              else onMentioned();
            }}
            placeholder="Message the workspace…  @Name to mention"
          />
        </div>
        {thread && <ThreadResizer body={body} width={threadWidth} onWidth={setThreadWidth} />}
        {thread && (
          <aside className="thread-panel" aria-label={`Thread #${thread.id}`}>
            <header className="thread-head">
              <MessageSquare aria-hidden="true" />
              <span className="thread-title">Thread</span>
              <span className="thread-count">{countLabel(threadReplies.length)}</span>
              <span className="spacer" />
              <CopyLinkButton
                href={threadHref(thread.id, workspaceId)}
                label={`Copy link to thread #${thread.id}`}
                title="Copy link to thread"
              />
              <Button variant="ghost" iconOnly aria-label="Close thread" title="Close thread (Esc)" onClick={() => setThreadId(null)}>
                <X aria-hidden="true" />
              </Button>
            </header>
            <ThreadLog key={thread.id} replies={threadReplies}>
              <Message {...messageProps(thread, thread, true)} />
              <div className="thread-replies">
                {threadReplies.map((r) => (
                  <Message key={r.id} {...messageProps(r, thread, true)} />
                ))}
              </div>
            </ThreadLog>
            <Composer key={thread.id} {...composerProps} parent={thread} prefill={prefill} onPrefillConsumed={() => setPrefill(null)} placeholder="Reply in thread…" autoFocus />
          </aside>
        )}
      </div>
      </MentionProvider>
    </section>
  );
}

// byTime merges messages and activity events into one log, oldest first:
// [{message} | {event}].
function byTime(messages, events) {
  const out = [...messages.map((message) => ({ message, at: message.created_at })), ...events.map((event) => ({ event, at: event.created_at }))];
  return out.sort((a, b) => a.at - b.at);
}

const ACTIVITY_ICONS = {
  "backlog.added": ListPlus,
  "backlog.assigned": UserCheck,
  "backlog.started": Play,
  "backlog.paused": Pause,
  "backlog.resumed": Play,
  "backlog.closed": CircleCheck,
  "backlog.reopened": RotateCcw,
  "comment.added": MessageSquare,
  "participant.joined": UserPlus,
  "member.removed": UserMinus,
};

// activityText says what an activity event did, as [who, rest, item]: who
// in bold, item (if any) a link to the backlog item.
function activityText(event, participants) {
  const d = event.data || {};
  const actor = participants.find((p) => p.id === event.actor_id);
  const name = (p) => (p ? `${p.emoji ? `${p.emoji} ` : ""}${p.name}` : "Someone");
  switch (event.type) {
    case "backlog.added": {
      // A recurring task's run is added by the system (#112).
      if (isRecurringRun(event)) return ["Recurring task", "added", d];
      if (d.assignee_id) {
        const assignee = participants.find((p) => p.id === d.assignee_id);
        return [name(actor), `added (for ${name(assignee)})`, d];
      }
      return [name(actor), "added", d];
    }
    case "backlog.assigned": {
      if (d.assignee_id === event.actor_id) return [name(actor), "assigned to themselves", d];
      const assignee = participants.find((p) => p.id === d.assignee_id);
      return [name(actor), `assigned ${name(assignee)} to`, d];
    }
    case "backlog.started":
      return [name(actor), "started working on", d];
    case "backlog.paused":
      return [name(actor), "paused", d];
    case "backlog.resumed":
      return [name(actor), "resumed", d];
    case "backlog.closed":
      return [name(actor), "closed", d];
    case "backlog.reopened":
      return [name(actor), "reopened", d];
    case "comment.added":
      return [isRecurringRun(event) ? "Recurring task" : name(actor), "commented on", d.item];
    case "participant.joined":
      return [name(d), d.sponsor ? `joined · agent of ${d.sponsor.display_name}` : "joined"];
    case "member.removed":
      // Removing yourself is leaving.
      return actor && actor.user_id === d.user_id ? [d.display_name, "left the workspace"] : [name(actor), `removed ${d.display_name}`];
    default:
      return [name(actor), event.type];
  }
}

function isRecurringRun(event) {
  return !event.actor_id && ((event.type === "backlog.added" && Boolean(event.data?.schedule_id)) || event.type === "comment.added");
}

// ActivityLine is one activity event in the main log: a small pill on a
// divider, unlike a message (no author block, reactions or thread).
function ActivityLine({ event, participants }) {
  const [who, rest, item] = activityText(event, participants);
  const Icon = isRecurringRun(event) ? Repeat : ACTIVITY_ICONS[event.type] || ListChecks;
  const at = new Date(event.created_at);
  const actNum = item ? itemNum(item) : 0;
  return (
    <div className={`activity activity-${event.type.replace(".", "-")}`} role="note">
      <span className="activity-pill">
        <Icon aria-hidden="true" />
        <span className="activity-text">
          <span className="activity-who">{who}</span> {rest}
          {actNum > 0 && (
            <>
              {" "}
              <a {...itemLink(actNum)}>
                #{actNum} {item.title}
              </a>
            </>
          )}
        </span>
        <span className="activity-time" title={at.toLocaleString()}>
          {at.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}
        </span>
      </span>
    </div>
  );
}

function countLabel(n) {
  return n === 1 ? "1 reply" : `${n} replies`;
}

// ThreadSummary is a thread's line under its first message in the main
// log: how many replies, who replied, and when the last one came. It
// stands out (bold, with an "N new" badge) only when the thread has replies
// new to you; clicking it opens (or closes) the thread.
function ThreadSummary({ replies, participants, me, newAfter, open, onOpen }) {
  const last = replies[replies.length - 1];
  const authors = [...new Set(replies.map((r) => r.author_id))].slice(0, 4).map((id) => participants.find((p) => p.id === id)).filter(Boolean);
  const fresh = replies.filter((r) => r.id > newAfter && r.author_id !== me?.id).length;
  const at = new Date(last.created_at);
  return (
    <button type="button" className={["thread-summary", fresh && "has-new", open && "open"].filter(Boolean).join(" ")} aria-expanded={open} onClick={onOpen}>
      <span className="thread-avatars" aria-hidden="true">
        {authors.map((p) => (
          <span key={p.id} className="thread-avatar" title={p.name}>
            {p.emoji}
          </span>
        ))}
      </span>
      <span className="thread-replies-count">{countLabel(replies.length)}</span>
      {fresh > 0 && <span className="thread-new">{fresh} new</span>}
      <span className="thread-last" title={at.toLocaleString()}>
        Last reply {at.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}
      </span>
    </button>
  );
}

// useThreadsRead remembers, per thread, the last reply you have seen in the
// thread panel this visit: opening a thread reads it, so its summary stops
// standing out (#117), as do replies that arrive while it's open.
function useThreadsRead(thread, replies) {
  const [readUpTo, setReadUpTo] = useState({});
  const list = thread ? replies.get(thread.id) || [] : [];
  const lastId = list.length ? list[list.length - 1].id : 0;
  useEffect(() => {
    if (thread && lastId > (readUpTo[thread.id] || 0)) setReadUpTo((r) => ({ ...r, [thread.id]: lastId }));
  }, [thread?.id, lastId]);
  return readUpTo;
}

// ThreadLog scrolls the thread panel to its latest reply when the thread
// opens and when a reply arrives.
function ThreadLog({ replies, children }) {
  const end = useRef(null);
  useEffect(() => {
    end.current?.scrollIntoView({ block: "nearest" });
  }, [replies.length]);
  return (
    <div className="thread-log">
      {children}
      <div ref={end} />
    </div>
  );
}

// useOpenShownThread opens the thread of the shown message when it is a
// reply (from a notification or a link), so it can be scrolled to.
function useOpenShownThread(shown, byId, setThreadId) {
  const message = shown ? byId.get(shown.id) : null;
  const parent = message?.parent_id && byId.has(message.parent_id) ? message.parent_id : null;
  useEffect(() => {
    if (parent) setThreadId(parent, { preserveHash: true });
  }, [parent, shown?.at, setThreadId]);
}

// Composer writes a message: to the main chat, or with parent a reply in
// parent's thread (tied to its backlog item, if it has one). mention (a
// name) starts the text with "@Name "; onMentioned says it was used.
// prefill ({text, at}) starts the text with text, e.g. the @mention of the
// author being replied to.
function Composer({ workspaceId, parent, items, send: post, mention, onMentioned, prefill, onPrefillConsumed, placeholder, autoFocus }) {
  const saved = getDraft(workspaceId, parent?.id);
  const [text, setText] = useState(() => saved?.text || "");
  const [linked, setLinked] = useState(() => (saved?.linked !== null && saved?.linked !== undefined ? saved.linked : Boolean(parent?.item))); // Tie the message to the item it mentions.
  const [needsAction, setNeedsAction] = useState(() => Boolean(saved?.needsAction)); // Ask the people the message mentions to act.
  const composer = useRef(null);
  const mounted = useRef(true);
  const mentionedItem = itemMentioned(text, items) || parent?.item || null;
  const canAsk = /@\S/.test(text);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  useEffect(() => {
    if (!text && !needsAction && (!parent?.item ? !linked : linked === Boolean(parent?.item))) {
      clearDraft(workspaceId, parent?.id);
      return;
    }
    setDraft(workspaceId, parent?.id, { text, linked, needsAction });
  }, [workspaceId, parent?.id, text, linked, needsAction]);

  const startWith = (prefix) => {
    if (prefix) setText((t) => (t.startsWith(prefix) ? t : prefix + t));
    // Once the text is in: type after it.
    requestAnimationFrame(() => {
      const el = composer.current;
      el?.focus();
      el?.setSelectionRange(el.value.length, el.value.length);
    });
  };
  useEffect(() => {
    if (!mention) return;
    startWith(`@${mention} `);
    onMentioned();
  }, [mention]);
  useEffect(() => {
    if (prefill && (!parent || prefill.threadId === parent.id)) {
      startWith(prefill.text);
      onPrefillConsumed?.();
    } else if (autoFocus) {
      composer.current?.focus();
    }
  }, [prefill?.at]);

  // The message shows at once and the composer clears; if sending fails,
  // the text comes back so nothing is lost.
  const send = async (e) => {
    e.preventDefault();
    if (!text.trim()) return;
    const sent = text;
    const wasLinked = linked;
    const wasNeedsAction = needsAction;
    const item = linked && mentionedItem ? mentionedItem : null;
    setText("");
    setNeedsAction(false);
    if (!parent) setLinked(false);
    clearDraft(workspaceId, parent?.id);
    const ok = await post(
      {
        body: sent,
        parent_id: parent?.id,
        item_id: item ? itemNum(item) : undefined,
        action_required: wasNeedsAction && canAsk ? true : undefined,
      },
      { item: item ? { id: item.id, number: itemNum(item), title: item.title, status: item.status } : undefined },
    );
    if (!ok) {
      setText((t) => t || sent);
      setNeedsAction(wasNeedsAction);
      setLinked(wasLinked);
    }
  };

  return (
    <form className="composer" onSubmit={send}>
      <MentionTextarea
        ref={composer}
        aria-label={parent ? `Reply in thread #${parent.id}` : "Message"}
        value={text}
        onChange={(e) => setText(e.target.value)}
        onUploadSettled={(ph, replacement) => {
          if (!mounted.current) resolveImageUploadInDraft(workspaceId, parent?.id, ph, replacement);
        }}
        onKeyDown={(e) => {
          if (e.key === "Enter" && !e.shiftKey) send(e);
        }}
        rows={parent ? 2 : 3}
        placeholder={placeholder}
      />
      <div className="composer-foot">
        {mentionedItem ? (
          <button
            type="button"
            className={linked ? "chip link-item linked" : "chip link-item"}
            aria-pressed={linked}
            title={linked ? "The message will be tied to this backlog item" : "Tie the message to this backlog item"}
            onClick={() => setLinked(!linked)}
          >
            <ListChecks aria-hidden="true" />
            {linked ? "Linked to" : "Link to"} #{itemNum(mentionedItem)} <span className="link-item-title">{mentionedItem.title}</span>
          </button>
        ) : (
          <span className="hint">Enter to send · Shift+Enter for a new line</span>
        )}
        {canAsk && (
          <button
            type="button"
            className={needsAction ? "chip needs-action-toggle on" : "chip needs-action-toggle"}
            aria-pressed={needsAction}
            title="Ask the people you @mention to act: it stands out for them until they're done"
            onClick={() => {
              setNeedsAction(!needsAction);
              composer.current?.focus();
            }}
          >
            <CircleAlert aria-hidden="true" />
            Needs action
          </button>
        )}
      </div>
    </form>
  );
}

// itemMentioned is the first backlog item the text names as #number (or legacy #id), if any.
function itemMentioned(text, items) {
  for (const m of text.matchAll(/(?:^|[^\w&/])#(\d+)\b/g)) {
    if (refersToPR(text.slice(Math.max(0, m.index - 16), m.index + m[0].indexOf("#")))) continue;
    const ref = Number(m[1]);
    const item = items.find((it) => it.number === ref) || items.find((it) => it.id === ref);
    if (item) return item;
  }
  return null;
}

// useShowMessage scrolls to the shown message once it is rendered, focuses
// it, and returns its id while it should be highlighted.
function useShowMessage(shown, messages, ready = true, threadOpen = false) {
  const [flashed, setFlashed] = useState(null);
  const present = Boolean(shown && ready && messages.some((m) => m.id === shown.id));
  useEffect(() => {
    if (!present) return;
    setFlashed(shown.id);
    // After the bottom-scroll and any dialog's focus restore.
    const go = setTimeout(() => {
      const el =
        (threadOpen && document.querySelector(`.thread-panel [data-msg-id="${shown.id}"]`)) ||
        document.getElementById(`msg-${shown.id}`);
      el?.scrollIntoView({ block: "center" });
      el?.focus({ preventScroll: true });
    }, 80);
    const done = setTimeout(() => setFlashed(null), 2500);
    return () => {
      clearTimeout(go);
      clearTimeout(done);
    };
  }, [present, shown?.at, threadOpen]);
  return flashed;
}

function Message({ workspaceId, message, inThread = false, inMainLog = false, onDone, isNew, participants, me, flashed, onReply, onReact, actionsOpen, onToggleActions, children }) {
  const author = participants.find((p) => p.id === message.author_id);
  const asksMe = Boolean(me) && (message.action_for || []).includes(me.id);
  const needsMe = asksMe && !(message.done_by || []).includes(me.id);
  const mentioned = isNew && me && message.author_id !== me.id && new RegExp(`@(${me.name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}|all|everyone)\\b`, "i").test(message.body);
  const created = new Date(message.created_at);
  const isReply = Boolean(message.parent_id);
  const copyHref = isReply
    ? messageHref(message.id, workspaceId, message.parent_id)
    : messageHref(message.id, workspaceId);
  return (
    <div
      id={inThread && !isReply && inMainLog ? undefined : `msg-${message.id}`}
      data-msg-id={message.id}
      tabIndex={-1}
      className={["msg", message.pending && "msg-pending", needsMe ? "needs-me" : !asksMe && mentioned && "mention", flashed === message.id && "msg-flash", actionsOpen && "msg-actions-open"].filter(Boolean).join(" ")}
    >
      {!isReply && (
        <span className="avatar" aria-hidden="true">
          {author?.emoji}
        </span>
      )}
      <div>
        <span className="who">{author ? (isReply ? `${author.emoji} ${author.name}` : author.name) : `participant ${message.author_id}`}</span>
        {author?.sponsor && <span className="agent-of">· agent of {author.sponsor.display_name}</span>}
        <span className="time" title={created.toLocaleString()}>
          {created.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })} · {message.pending ? "sending…" : `#${message.id}`}
        </span>
        <div className="text">
          <MessageFold text={message.body} forceExpand={flashed === message.id}>
            <Markdown text={message.body} />
          </MessageFold>
        </div>
        {message.item && (
          <a className="chip msg-item" title={`About backlog item #${itemNum(message.item)}: ${message.item.title}`} {...itemLink(itemNum(message.item))}>
            <ListChecks aria-hidden="true" />#{itemNum(message.item)} <span className="msg-item-title">{message.item.title}</span>
          </a>
        )}
        {message.action_required && <ActionLine message={message} participants={participants} me={me} asksMe={asksMe} needsMe={needsMe} onDone={onDone} />}
        <Reactions reactions={message.reactions || []} participants={participants} me={me} onReact={onReact} />
        {children}
      </div>
      <div className="msg-actions" role="toolbar" aria-label={`Message #${message.id}`}>
        <Button variant="ghost" className="msg-action" title="Reply in thread" onClick={onReply}>
          <Reply aria-hidden="true" />
          Reply
        </Button>
        {!message.pending && (
          <CopyLinkButton
            href={copyHref}
            className="msg-action msg-copy-link"
            label="Copy link to message"
            title="Copy link"
          />
        )}
        {REACTIONS.map(({ emoji, label }) => {
          const mine = message.reactions?.some((r) => r.emoji === emoji && r.by.includes(me?.id));
          return (
            <button key={emoji} type="button" className="msg-action msg-emoji" aria-label={`React ${label}`} aria-pressed={Boolean(mine)} title={label} onClick={() => onReact(emoji)}>
              {emoji}
            </button>
          );
        })}
      </div>
      {/* Touch screens have no hover: this shows the actions instead. */}
      <button type="button" className="msg-more" aria-label="Message actions" aria-expanded={actionsOpen} onClick={onToggleActions}>
        <Ellipsis aria-hidden="true" />
      </button>
    </div>
  );
}

// ActionLine says whom a message asks to act (a check for those done) and,
// when it asks you, lets you mark it done or undo that.
export function ActionLine({ message, participants, me, asksMe, needsMe, onDone }) {
  const participantOf = (id) => participants.find((p) => p.id === id);
  const done = message.done_by || [];
  return (
    <div className="action-line">
      <span className={needsMe ? "chip action-chip needs" : "chip action-chip"}>
        <CircleAlert aria-hidden="true" />
        {needsMe ? "Needs you" : "Needs"}
        {message.action_for.map((id) => {
          const p = participantOf(id);
          const isMe = Boolean(me && id === me.id);
          const isDone = done.includes(id);
          return (
            <span key={id} className={["action-who", isMe && "me", isDone && "done"].filter(Boolean).join(" ")}>
              {p?.emoji && (
                <span className="action-emoji" aria-hidden="true">
                  {p.emoji}
                </span>
              )}
              @{p?.name || `participant ${id}`}
              {isDone && <Check aria-label="done" />}
            </span>
          );
        })}
      </span>
      {asksMe &&
        (needsMe ? (
          <Button variant="primary" size="small" className="action-done" onClick={() => onDone(true)}>
            <Check aria-hidden="true" />
            Done
          </Button>
        ) : (
          <Button variant="ghost" size="small" className="action-done" title="Mark it not done" onClick={() => onDone(false)}>
            <Undo2 aria-hidden="true" />
            Undo
          </Button>
        ))}
    </div>
  );
}

// withDone returns message m's done_by with you (myId) marked done (on, if
// it asks you to act) or not.
export function withDone(m, myId, on) {
  const done = (m.done_by || []).filter((id) => id !== myId);
  return on && (m.action_for || []).includes(myId) ? [...done, myId] : done;
}

// withReaction returns reactions with participant id's reaction emoji on or
// off. A new emoji goes last, as the server orders them (first reacted first).
export function withReaction(reactions, emoji, id, on) {
  const has = reactions.some((r) => r.emoji === emoji && r.by.includes(id));
  if (has === on) return reactions;
  if (!on) {
    return reactions
      .map((r) => (r.emoji === emoji ? { ...r, count: r.count - 1, by: r.by.filter((b) => b !== id) } : r))
      .filter((r) => r.count > 0);
  }
  if (!reactions.some((r) => r.emoji === emoji)) return [...reactions, { emoji, count: 1, by: [id] }];
  return reactions.map((r) => (r.emoji === emoji ? { ...r, count: r.count + 1, by: [...r.by, id] } : r));
}

// Reactions are a message's reaction chips: highlighted when one is yours,
// with who reacted in the tooltip; clicking one toggles your reaction.
export function Reactions({ reactions, participants, me, onReact }) {
  if (reactions.length === 0) return null;
  const nameOf = (id) => (id === me?.id ? "you" : participants.find((p) => p.id === id)?.name || `participant ${id}`);
  return (
    <div className="reactions">
      {reactions.map((r) => {
        const mine = r.by.includes(me?.id);
        const label = REACTIONS.find((x) => x.emoji === r.emoji)?.label || r.emoji;
        const who = r.by.map(nameOf).join(", ");
        return (
          <button
            key={r.emoji}
            type="button"
            className={mine ? "reaction mine" : "reaction"}
            aria-pressed={mine}
            aria-label={`${label}, ${r.count}: ${who}`}
            title={who}
            onClick={() => onReact(r.emoji)}
          >
            <span aria-hidden="true">{r.emoji}</span>
            <span className="reaction-count">{r.count}</span>
          </button>
        );
      })}
    </div>
  );
}


// The thread panel's width, as dragged (#115): per browser, so it survives
// reloads. null means the default width.
const THREAD_WIDTH_KEY = "unison.threadWidth";
const THREAD_MIN = 280; // px; the chat keeps at least CHAT_MIN
const CHAT_MIN = 320;

function useStoredWidth() {
  const [width, setWidth] = useState(() => {
    try {
      return Number(localStorage.getItem(THREAD_WIDTH_KEY)) || null;
    } catch {
      return null;
    }
  });
  const save = (w) => {
    setWidth(w);
    try {
      if (w) localStorage.setItem(THREAD_WIDTH_KEY, String(w));
      else localStorage.removeItem(THREAD_WIDTH_KEY);
    } catch {
      // Storage may be unavailable (private windows); the width just won't stick.
    }
  };
  return [width, save];
}

// ThreadResizer is the draggable border between the chat and the thread
// panel: dragging left widens the thread, right narrows it. Arrow keys move
// it too; a double-click restores the default width.
function ThreadResizer({ body, width, onWidth }) {
  const clamp = (w) => {
    const total = body.current?.getBoundingClientRect().width || 0;
    return Math.round(Math.max(THREAD_MIN, Math.min(w, total - CHAT_MIN)));
  };
  const current = () => body.current?.querySelector(".thread-panel")?.getBoundingClientRect().width || width || 400;
  const onPointerDown = (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const el = e.currentTarget;
    el.setPointerCapture(e.pointerId);
    el.dataset.dragging = "true";
    const right = body.current.getBoundingClientRect().right;
    const move = (ev) => onWidth(clamp(right - ev.clientX));
    const up = () => {
      el.removeEventListener("pointermove", move);
      el.removeEventListener("pointerup", up);
      el.removeEventListener("pointercancel", up);
      delete el.dataset.dragging;
      document.documentElement.classList.remove("resizing");
    };
    el.addEventListener("pointermove", move);
    el.addEventListener("pointerup", up);
    el.addEventListener("pointercancel", up);
    document.documentElement.classList.add("resizing");
  };
  const onKeyDown = (e) => {
    const step = e.shiftKey ? 80 : 24;
    if (e.key === "ArrowLeft") onWidth(clamp(current() + step));
    else if (e.key === "ArrowRight") onWidth(clamp(current() - step));
    else return;
    e.preventDefault();
  };
  return (
    <div
      className="thread-resizer"
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize thread"
      aria-valuenow={width || undefined}
      title="Drag to resize · double-click to reset"
      tabIndex={0}
      onPointerDown={onPointerDown}
      onKeyDown={onKeyDown}
      onDoubleClick={() => onWidth(null)}
    />
  );
}
