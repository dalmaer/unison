import { useEffect, useMemo, useRef, useState } from "react";
import { ArrowUpRight, Bot, CheckSquare, ChevronDown, Compass, FileText, Flag, FolderGit2, Globe, Keyboard, KeyRound, LayoutGrid, Lightbulb, Link2, ListTodo, MessageCircle, MessageSquarePlus, Pencil, Plus, RefreshCw, Repeat, Settings, UserPlus } from "lucide-react";
import { ApiError, PageUnloadingError, getToken, setToken, workspaceApi } from "./api.js";
import { AccountMenu } from "./Account.jsx";
import { markSeen } from "./activity.js";
import Artifacts, { withArtifact } from "./Artifacts.jsx";
import Backlog from "./Backlog.jsx";
import Chat from "./Chat.jsx";
import Feedback, { withFeedback } from "./Feedback.jsx";
import FeedbackDialog from "./FeedbackDialog.jsx";
import { GatePage, JoinForm } from "./Gate.jsx";
import { LinkDialog } from "./Links.jsx";
import MeDialog from "./MeDialog.jsx";
import { OPEN_ITEM, OPEN_THREAD, SHOW_MESSAGE, readIntParam, spaLink } from "./nav.js";
import { notifySupported, useNotifier } from "./notify.js";
import { PendingReviewList, PendingReviewSetup, usePendingReviews } from "./PendingReview.jsx";
import { agentStatus } from "./agents.js";
import { ago, itemNum, useStableParticipants } from "./backlogFormat.js";
import Ideas from "./Ideas.jsx";
import Recurring from "./Recurring.jsx";
import Todos, { isTodoActive, withTodo } from "./Todos.jsx";
import { repoName } from "./repos.js";
import { NotifyRow } from "./settings/Notifications.jsx";
import SettingsPage from "./settings/SettingsPage.jsx";
import { SectionIcon, withSection } from "./settings/Sections.jsx";
import { UrlBox } from "./settings/Webhooks.jsx";
import Button from "./ui/Button.jsx";
import Dialog from "./ui/Dialog.jsx";
import EmojiPicker from "./ui/EmojiPicker.jsx";
import Field from "./ui/Field.jsx";
import { Input, Textarea } from "./ui/Input.jsx";
import ThemeSwitch from "./ui/ThemeSwitch.jsx";
import WorkspaceSwitcher from "./WorkspaceSwitcher.jsx";
import { ImageUpload, imageUploader } from "./images.jsx";
import { MentionProvider } from "./mentions.jsx";
import { ShortcutsDialog, isEditableTarget, shouldIgnoreShortcut } from "./shortcuts.jsx";
import Tour, { hasSeenTour } from "./Tour.jsx";

const ACTIVE_WINDOW_MS = 2 * 60 * 1000;
const DORMANT_WINDOW_MS = 15 * 60 * 1000;
const CHAT_PAGE = 50;
const ACTIVITY_PAGE = 200;

function isDormant(p, now) {
  return Boolean(agentStatus(p, now)) || !p.last_seen_at || now - p.last_seen_at >= DORMANT_WINDOW_MS;
}

// roster is who the sidebar's Humans and Agents lists and counts show (#307):
// all humans, plus active agents (seen within DORMANT_WINDOW_MS and not retired
// or revoked). Inactive agents remain participants in chat and backlog history.
function roster(participants, now = Date.now()) {
  return participants.filter((p) => !p.sponsor || !isDormant(p, now));
}

// Agents are the participants that joined with a pass, for a sponsor.
const KINDS = { humans: (p) => !p.sponsor, agents: (p) => Boolean(p.sponsor) };

// lastSeen is "last seen 12m ago", for people who aren't active.
function lastSeen(p) {
  return p.last_seen_at ? `last seen ${ago(p.last_seen_at)}` : "never seen";
}

// The events chat shows as one-line activity updates (#93); the server's
// store.ActivityTypes.
const ACTIVITY_TYPES = [
  "backlog.added",
  "backlog.assigned",
  "backlog.started",
  "backlog.paused",
  "backlog.resumed",
  "backlog.closed",
  "backlog.reopened",
  "comment.added",
  "participant.joined",
  "member.removed",
];

// Item events after which other items' positions or readiness may have changed.
const RENUMBERS = ["backlog.added", "backlog.moved", "backlog.closed", "backlog.reopened", "backlog.deleted"];
const QUEUE_RELOADS = [...RENUMBERS, "backlog.updated", "backlog.paused", "backlog.resumed", "backlog.needs_updated"];

// Which collections each event invalidates.
function collectionFor({ type, data }) {
  // Message events carry the message: it is applied to the list as is
  // (applyMessageEvent), so only what it changes elsewhere is reloaded. One
  // about an item changes the item's message count; one that asks people to
  // act (or is marked done) changes counts of open actions (on /me).
  if (type.startsWith("message.")) {
    if (!data?.id) return ["messages", "me"];
    return type === "message.done" || type === "message.undone" || data.action_required ? ["me"] : [];
  }
  // Item events carry the item and are applied in place too (#105). Those
  // that renumber the queue or update dependencies/pause state also reload
  // queued items.
  if (type.startsWith("backlog.") || type.startsWith("comment.") || type.startsWith("pr.")) {
    const reloads = QUEUE_RELOADS.includes(type) || !(data?.id || data?.item?.id) ? ["queued"] : [];
    if (ACTIVITY_TYPES.includes(type)) reloads.push("activity");
    if (data?.section_notify || type === "backlog.updated") reloads.push("me");
    return reloads;
  }
  if (type.startsWith("section.")) {
    if (type === "section.deleted") return ["sections", "backlog", "me"];
    if (type === "section.moved") return ["sections"];
    return ["sections", "queued", "me"];
  }
  if (type.startsWith("webhook.")) return ["webhooks"];
  if (type.startsWith("schedule.")) return ["schedules"];
  if (type.startsWith("todo.")) return ["todos", "me"];
  if (type.startsWith("artifact.")) return ["artifacts"];
  // Moving an idea or feedback report to the backlog also records backlog.added for the item.
  if (type.startsWith("idea.")) return ["ideas"];
  if (type.startsWith("feedback.")) return ["feedback"];
  if (type.startsWith("invite.")) return ["invites"];
  // Members list each member's participants (names, emoji, links).
  if (type === "participant.joined") return ["participants", "members", "activity"];
  if (type.startsWith("participant.")) return ["participants", "members"];
  // Membership changes can change the owner (the first member, or a
  // handoff when the owner's account is deleted, #296).
  if (type === "member.removed") return ["members", "activity", "workspace"];
  if (type.startsWith("member.")) return ["members", "workspace"];
  if (type.startsWith("workspace.") || type.startsWith("repo.") || type.startsWith("link.")) return ["workspace"];
  return [];
}

// withMessage returns list (oldest first) with message m in it: replacing
// the one with its id, or added in order.
function withMessage(list, m) {
  if (list.some((x) => x.id === m.id)) return list.map((x) => (x.id === m.id ? m : x));
  const out = [...list, m];
  return list.length && list[list.length - 1].id > m.id ? out.sort((a, b) => a.id - b.id) : out;
}

// withItem returns the backlog with item it in it (replaced by id, or added),
// also syncing any dependent items' prerequisite summary for it.
function withItem(list, it) {
  const next = list.some((x) => x.id === it.id) ? list.map((x) => (x.id === it.id ? it : x)) : [...list, it];
  return next.map((x) => {
    if (!x.needs?.some((n) => n.id === it.id)) return x;
    return {
      ...x,
      needs: x.needs.map((n) =>
        n.id === it.id ? { ...n, number: it.number || n.number, title: it.title, status: it.status, closed_at: it.closed_at } : n,
      ),
    };
  });
}

// withQueued returns the backlog with its open and assigned items replaced by
// queued (fresh from the server, in priority order), keeping the done ones.
function withQueued(list, queued) {
  const ids = new Set(queued.map((it) => it.id));
  return [...queued, ...list.filter((it) => it.status === "done" && !ids.has(it.id))];
}

// The server's refusals that mean "you can't see this workspace" (as
// opposed to an error in a request you may make).
const GATE_CODES = ["sign_in", "not_member", "revoked", "other_space"];

function isGateError(e) {
  return e instanceof ApiError && GATE_CODES.includes(e.code);
}

// Workspace is a workspace's page. A sidebar (a tab bar at the bottom on
// phones) switches between its screens, and the current one fills the main
// pane: view is "backlog", "recurring", "ideas", "chat" or "settings". They all share
// the data and live updates.
// The title the page came with (index.html): what Home shows, and what a
// tab goes back to on leaving a workspace.
const HOME_TITLE = typeof document !== "undefined" ? document.title : "Unison";

// useTabTitle names the browser tab for the workspace (#302), so tabs open
// on several workspaces can be told apart: "<Workspace> | Unison" once it
// has loaded (and again whenever it is renamed), plain "Unison" while it
// loads or the gate is up, and Home's title again on leaving.
function useTabTitle(name) {
  const title = name ? `${name} | Unison` : "Unison";
  useEffect(() => {
    document.title = title;
  }, [title]);
  useEffect(
    () => () => {
      document.title = HOME_TITLE;
    },
    [],
  );
}

// Workspaces are private: signed in, the session cookie is the credential
// (the server finds your participant); signed out, this browser's
// participant token, if any. Whoever the server refuses sees GatePage.
export default function Workspace({ id, view, artifactFile = null, sectionSlug = null, navigate, account }) {
  const token = account.user ? "" : getToken(id);
  const call = useMemo(() => workspaceApi(id, token), [id, token]);
  const uploader = useMemo(() => imageUploader(id, token), [id, token]);
  const shellRef = useRef(null);
  const [sidebarWidth, setSidebarWidth] = useSidebarWidth();
  const [gate, setGate] = useState(null); // {code, message} when refused
  const [joins, setJoins] = useState(0); // bumped on joining: reload everything
  const [workspace, setWorkspace] = useState(null);
  useTabTitle(gate ? "" : workspace?.name);
  const [me, setMe] = useState(null);
  const [participants, setParticipants] = useState([]);
  const stableParticipants = useStableParticipants(participants);
  const [participantsLoaded, setParticipantsLoaded] = useState(false);
  const [now, setNow] = useState(() => Date.now());
  const sidebarParticipants = useMemo(() => roster(participants, now), [participants, now]);
  const [messages, setMessages] = useState([]);
  const [hasMoreMessages, setHasMoreMessages] = useState(false);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [activity, setActivity] = useState([]);
  const [hasMoreActivity, setHasMoreActivity] = useState(false);
  const [backlog, setBacklog] = useState([]);
  const [sections, setSections] = useState([]);
  const [sectionsLoaded, setSectionsLoaded] = useState(false);
  const [todos, setTodos] = useState([]);
  const [todosLoaded, setTodosLoaded] = useState(false);
  const [artifacts, setArtifacts] = useState([]);
  const [webhooks, setWebhooks] = useState([]);
  const [schedules, setSchedules] = useState([]);
  const [schedulesLoaded, setSchedulesLoaded] = useState(false);
  const [ideas, setIdeas] = useState([]);
  const [feedback, setFeedback] = useState([]);
  const [feedbackLoaded, setFeedbackLoaded] = useState(false);
  const [feedbackDialogOpen, setFeedbackDialogOpen] = useState(false);
  const [members, setMembers] = useState({ members: [] });
  const [invites, setInvites] = useState([]);
  const [live, setLive] = useState(false);
  const backlogNow = useRef(backlog);
  backlogNow.current = backlog;
  const sectionsNow = useRef(sections);
  sectionsNow.current = sections;
  const screens = useScreens(id, view, sectionSlug, navigate, backlogNow, sectionsNow);
  const { shown: shownMessage, thread: requestedThread } = useChatDeepLink(screens.show);
  const { unread, newAfter } = useChatUnread(id, messages, me, view === "chat", call);
  const [mention, setMention] = useState(null); // A name to start a chat message with.
  const [error, setError] = useState("");
  const [editingMe, setEditingMe] = useState(false); // MeDialog is open
  const [shortcutsOpen, setShortcutsOpen] = useState(false);
  const [tourOpen, setTourOpen] = useState(false);
  const tourChecked = useRef(false);
  const [upgradeReady, setUpgradeReady] = useState(false);
  const [sessionExpired, setSessionExpired] = useState(false);
  const loadedOnce = useRef(false);
  const webVersion = useRef(null);
  const joined = Boolean(me);
  const visibleScreens = useMemo(
    () => (workspace?.feedback_enabled ? [...SCREENS, FEEDBACK_SCREEN] : SCREENS),
    [Boolean(workspace?.feedback_enabled)],
  );

  useEffect(() => {
    const onKey = (e) => {
      if (e.key === "?" && !e.metaKey && !e.ctrlKey && !e.altKey && !e.repeat && !e.isComposing && e.keyCode !== 229 && !isEditableTarget(e.target)) {
        if (shortcutsOpen) {
          e.preventDefault();
          setShortcutsOpen(false);
          return;
        }
        if (!shouldIgnoreShortcut(e)) {
          e.preventDefault();
          setShortcutsOpen(true);
        }
        return;
      }
      if (!joined || e.shiftKey || shouldIgnoreShortcut(e)) return;
      const screen = visibleScreens.find((s) => s.key === e.key);
      if (screen) {
        e.preventDefault();
        screens.show(screen.id);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [joined, shortcutsOpen, visibleScreens]);
  const notify = useNotifier(me, participants, view, {
    workspaceId: id,
    sectionSlug,
    sections,
    items: backlog,
  });
  const reviews = usePendingReviews(call, joined ? workspace : null);

  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 15000);
    return () => clearInterval(timer);
  }, []);

  const loaders = {
    workspace: () => call("GET").then(setWorkspace),
    participants: () =>
      call("GET", "/participants").then((list) => {
        setParticipants(list);
        setParticipantsLoaded(true);
      }),
    messages: () =>
      call("GET", `/messages?limit=${CHAT_PAGE}`).then((fresh) => {
        const prev = messagesNow.current;
        const hasOlder = prev.length > 0 && fresh.length > 0 && prev[0].id < fresh[0].id;
        setMessages((cur) => {
          if (!cur.length || !fresh.length) return fresh;
          const firstFresh = fresh[0].id;
          const older = cur.filter((m) => m.id < firstFresh);
          return older.length ? [...older, ...fresh] : fresh;
        });
        if (!hasOlder) setHasMoreMessages(fresh.length >= CHAT_PAGE);
      }),
    activity: () =>
      call("GET", `/activity?limit=${ACTIVITY_PAGE}`).then((fresh) => {
        const prev = activityNow.current;
        const hasOlder = prev.length > 0 && fresh.length > 0 && prev[0].seq < fresh[0].seq;
        setActivity((cur) => {
          if (!cur.length || !fresh.length) return fresh;
          const firstFresh = fresh[0].seq;
          const older = cur.filter((e) => e.seq < firstFresh);
          return older.length ? [...older, ...fresh] : fresh;
        });
        if (!hasOlder) setHasMoreActivity(fresh.length >= ACTIVITY_PAGE);
      }),
    // Everything, done items and custom sections included: on load and after a reconnect only.
    backlog: () => call("GET", "/backlog?status=all&section=all").then(setBacklog),
    // Open and assigned items across main Backlog and custom sections (#105, #919).
    queued: () => call("GET", "/backlog?section=all").then((queued) => setBacklog((list) => withQueued(list, queued))),
    sections: () =>
      call("GET", "/sections").then((list) => {
        setSections(list);
        setSectionsLoaded(true);
      }),
    webhooks: () => call("GET", "/webhooks").then(setWebhooks),
    schedules: () =>
      call("GET", "/schedules").then((list) => {
        setSchedules(list);
        setSchedulesLoaded(true);
      }),
    todos: () =>
      call("GET", "/todos?status=all").then((list) => {
        setTodos(list.filter((t) => t.kind !== "section_item"));
        setTodosLoaded(true);
      }),
    artifacts: () => call("GET", "/artifacts").then(setArtifacts),
    // Open and promoted ideas: the board shows both.
    ideas: () => call("GET", "/ideas?status=all").then(setIdeas),
    feedback: () =>
      call("GET", "/feedback?status=all").then((list) => {
        setFeedback(list);
        setFeedbackLoaded(true);
      }),
    members: () => call("GET", "/members").then(setMembers),
    invites: () => call("GET", "/invites").then(setInvites),
    // "join_first": a member (or, with privacy off, a visitor) who hasn't joined.
    me: () => call("GET", "/me").then(setMe, (e) => (e instanceof ApiError && e.code === "join_first" ? setMe(null) : Promise.reject(e))),
  };
  const refused = (e) => {
    if (e instanceof PageUnloadingError) return;
    if (e instanceof ApiError && e.code === "session_expired") {
      setSessionExpired(true);
      return;
    }
    if (!isGateError(e)) {
      if (!(e instanceof ApiError) && loadedOnce.current) return;
      return setError(e.message);
    }
    // A token that stopped working is useless: forget it.
    if (token && e.code !== "not_member") setToken(id, "");
    setGate({ code: e.code, message: e.message });
  };
  // At most one request per collection in flight, plus one queued behind it
  // for events that arrive meanwhile (#104): a burst of events costs one or
  // two fetches per collection, and the newest response always lands last.
  const loading = useRef({});
  const reload = (name) => {
    const state = (loading.current[name] ||= { busy: false, again: false });
    if (state.busy) {
      state.again = true;
      return;
    }
    state.busy = true;
    loaders[name]()
      .then(() => {
        if (name === "workspace") loadedOnce.current = true;
        setSessionExpired(false);
        setError("");
      })
      .catch(refused)
      .finally(() => {
        state.busy = false;
        if (state.again) {
          state.again = false;
          reload(name);
        }
      });
  };
  // Everything ("queued" is part of "backlog").
  const loadAll = () => Object.keys(loaders).filter((name) => name !== "queued").forEach(reload);
  const onJoined = () => {
    setGate(null);
    setJoins((n) => n + 1);
  };

  useEffect(() => {
    if (!joined || !workspace || tourChecked.current) return;
    tourChecked.current = true;
    const wantsTour = new URLSearchParams(window.location.search).has("tour");
    if (wantsTour || !hasSeenTour()) setTourOpen(true);
  }, [joined, Boolean(workspace)]);

  // Initial load, once we know whether you're signed in.
  useEffect(() => {
    if (!account.ready) return;
    setGate(null);
    setParticipantsLoaded(false);
    setSectionsLoaded(false);
    setTodosLoaded(false);
    setHasMoreMessages(false);
    setHasMoreActivity(false);
    loadAll();
  }, [id, token, account.ready, joins]);

  // Live updates: message events are applied as they come (#103); other
  // events refresh the collection they touch. After a dropped connection
  // everything is reloaded, since events may have been missed. Holding the
  // stream open also keeps us present in the roster.
  const loadingOlderRef = useRef(false);
  const hasMoreActivityRef = useRef(hasMoreActivity);
  hasMoreActivityRef.current = hasMoreActivity;
  const activityNow = useRef(activity);
  activityNow.current = activity;
  const messagesNow = useRef(messages);
  messagesNow.current = messages;
  const meNow = useRef(me);
  meNow.current = me;

  const loadOlderMessages = async () => {
    if (loadingOlderRef.current || !messagesNow.current.length) return false;
    loadingOlderRef.current = true;
    setLoadingOlder(true);
    try {
      const oldestId = messagesNow.current[0].id;
      const older = await call("GET", `/messages?limit=${CHAT_PAGE}&before=${oldestId}`);
      if (older.length > 0) {
        setMessages((cur) => {
          const seen = new Set(cur.map((m) => m.id));
          const fresh = older.filter((m) => !seen.has(m.id));
          return fresh.length ? [...fresh, ...cur] : cur;
        });
        const oldestTime = older[0].created_at;
        let moreAct = hasMoreActivityRef.current;
        let actBefore = activityNow.current[0]?.seq;
        let actOldestTime = activityNow.current[0]?.created_at ?? Infinity;
        for (let page = 0; page < 5 && moreAct && actBefore && actOldestTime > oldestTime; page++) {
          const olderAct = await call("GET", `/activity?limit=${ACTIVITY_PAGE}&before=${actBefore}`);
          if (olderAct.length === 0) {
            moreAct = false;
            setHasMoreActivity(false);
            break;
          }
          setActivity((cur) => {
            const seen = new Set(cur.map((e) => e.seq));
            const fresh = olderAct.filter((e) => !seen.has(e.seq));
            return fresh.length ? [...fresh, ...cur] : cur;
          });
          actBefore = olderAct[0].seq;
          actOldestTime = olderAct[0].created_at;
          moreAct = olderAct.length >= ACTIVITY_PAGE;
          setHasMoreActivity(moreAct);
        }
      }
      setHasMoreMessages(older.length >= CHAT_PAGE);
      return older.length > 0;
    } catch (e) {
      refused(e);
      return false;
    } finally {
      loadingOlderRef.current = false;
      setLoadingOlder(false);
    }
  };
  // Item events carry the item (comment events too, as data.item).
  const applyItemEvent = ({ type, data }) => {
    if (type === "backlog.deleted" && (data?.id || data?.number)) {
      return setBacklog((list) => list.filter((it) => !(data.id && it.id === data.id) && !(data.number && it.number === data.number)));
    }
    const it = type.startsWith("comment.") ? data?.item : data;
    if ((type.startsWith("backlog.") || type.startsWith("comment.") || type.startsWith("pr.")) && it?.id) setBacklog((list) => withItem(list, it));
  };
  const applyMessageEvent = ({ type, data }) => {
    if (!type.startsWith("message.") || !data?.id) return;
    const itemRef = data.item?.number || data.item_id;
    if (type === "message.deleted") {
      setMessages((list) => list.filter((x) => x.id !== data.id));
      if (itemRef) {
        call("GET", `/backlog/${itemRef}`).then((it) => setBacklog((list) => withItem(list, it)), refused);
      }
      return;
    }
    setMessages((list) => withMessage(list, data));
    // A message about an item changes that item's message/comment count.
    if (type === "message.created" && itemRef) {
      call("GET", `/backlog/${itemRef}`).then((it) => setBacklog((list) => withItem(list, it)), refused);
    }
    // A reply can mark its thread's first message done, which has no event
    // of its own: refetch just that message when it asks people to act.
    const parent = type === "message.created" && data.parent_id && messagesNow.current.find((m) => m.id === data.parent_id);
    if (parent?.action_required) {
      call("GET", `/messages/${parent.id}`).then((m) => setMessages((list) => withMessage(list, m)), refused);
      reload("me");
    }
  };
  const applyTodoEvent = ({ type, data }) => {
    if (!type.startsWith("todo.") || !data?.id) return;
    if (type === "todo.deleted") {
      setTodos((list) => list.filter((td) => td.id !== data.id));
      return;
    }
    setTodos((list) => withTodo(list, data));
  };
  const applyArtifactEvent = ({ type, data }) => {
    if (!type.startsWith("artifact.") || !data?.name) return;
    if (type === "artifact.deleted") {
      setArtifacts((list) => list.filter((a) => a.id !== data.id && a.name.toLowerCase() !== data.name.toLowerCase()));
      return;
    }
    setArtifacts((list) => withArtifact(list, data));
  };
  const applySectionEvent = ({ type, data }) => {
    if (!type.startsWith("section.") || !data?.id) return;
    if (type === "section.deleted") {
      setSections((list) => list.filter((s) => s.id !== data.id));
      return;
    }
    setSections((list) => withSection(list, data));
  };
  const applyFeedbackEvent = ({ type, data }) => {
    if (!type.startsWith("feedback.") || !data?.id) return;
    if (type === "feedback.deleted") {
      setFeedback((list) => list.filter((f) => f.id !== data.id));
      return;
    }
    setFeedback((list) => withFeedback(list, data));
  };
  useEffect(() => {
    if (!account.ready || gate) return;
    const src = new EventSource(`/api/workspaces/${id}/stream${token ? `?token=${encodeURIComponent(token)}` : ""}`);
    let opened = false;
    src.onopen = () => {
      setLive(true);
      if (opened) loadAll();
      opened = true;
    };
    src.addEventListener("ready", (e) => {
      try {
        const { version } = JSON.parse(e.data || "{}");
        if (!version) return;
        if (!webVersion.current) {
          webVersion.current = version;
          return;
        }
        if (webVersion.current !== version) {
          const busy =
            Boolean(document.querySelector('[role="dialog"]')) ||
            Array.from(document.querySelectorAll('textarea, input[type="text"]')).some((el) => el.value?.trim());
          if (!busy) window.location.reload();
          else setUpgradeReady(true);
        }
      } catch {
        // Ignore malformed ready payload.
      }
    });
    src.onerror = () => setLive(false);
    src.onmessage = (msg) => {
      const event = JSON.parse(msg.data);
      // You are here to see it: the switcher needn't mark this workspace (#300).
      markSeen(account.user?.id, id, event.seq);
      notify(event);
      applyMessageEvent(event);
      applyItemEvent(event);
      applyTodoEvent(event);
      applyArtifactEvent(event);
      applySectionEvent(event);
      applyFeedbackEvent(event);
      collectionFor(event).forEach(reload);
      // Renamed, or a new emoji or status, from here or anywhere else (#303).
      if (event.type === "participant.updated" && event.data?.id === meNow.current?.id) reload("me");
    };
    const roster = setInterval(() => reload("participants"), 30000);
    return () => {
      src.close();
      clearInterval(roster);
    };
  }, [id, token, account.ready, Boolean(gate), joins]);

  const mainBacklogItems = useMemo(() => backlog.filter((it) => !it.section_id), [backlog]);
  const activeSection = useMemo(
    () => (view === "section" && sectionSlug ? sections.find((s) => s.slug === sectionSlug) || null : null),
    [view, sectionSlug, sections],
  );
  const activeSectionItems = useMemo(
    () => (activeSection ? backlog.filter((it) => it.section_id === activeSection.id) : []),
    [backlog, activeSection],
  );
  const notifySectionIds = useMemo(() => new Set(sections.filter((s) => s.notify).map((s) => s.id)), [sections]);
  const sectionCounts = useMemo(() => {
    const map = {};
    for (const it of backlog) {
      if (it.section_id && it.status !== "done") {
        map[it.section_id] = (map[it.section_id] || 0) + 1;
      }
    }
    return map;
  }, [backlog]);

  if (!account.ready) return <main className="page"><p>Loading…</p></main>;
  if (gate) return <GatePage gate={gate} account={account} workspaceId={id} onJoined={onJoined} />;
  if (!workspace) return <main className="page">{error ? <p role="alert">Error: {error}</p> : <p>Loading…</p>}</main>;

  const openNotifyCount =
    sectionsLoaded && me && !me.sponsor
      ? backlog.filter((it) => it.status !== "done" && it.assignee_id === me.id && notifySectionIds.has(it.section_id)).length
      : 0;
  const openTodos =
    todosLoaded && sectionsLoaded && me
      ? todos.filter((t) => t.assignee_id === me.id && isTodoActive(t, now)).length + openNotifyCount
      : me?.open_todos || 0;
  const counts = {
    backlog: mainBacklogItems.filter((it) => it.status !== "done").length,
    recurring: schedules.length,
    chat: unread,
    actions: me?.open_actions || 0,
    todos: openTodos,
    artifacts: artifacts.length,
    ideas: ideas.filter((d) => d.status === "open").length,
    feedback: feedback.filter((f) => f.status === "open").length,
  };
  const openSendFeedback = workspace.feedback_enabled ? () => setFeedbackDialogOpen(true) : null;
  const emptyAgents = participantsLoaded && !sidebarParticipants.some(KINDS.agents);
  // The screen header's controls on phones: Invite and the account menu.
  const headExtras = (
    <HeadExtras
      workspace={workspace}
      call={call}
      account={account}
      members={members}
      settingsLink={screens.link("settings")}
      onOpenShortcuts={() => setShortcutsOpen(true)}
      onStartTour={() => setTourOpen(true)}
      onSendFeedback={openSendFeedback}
    />
  );
  const errorBar = sessionExpired ? (
    <p role="alert" className="error-bar">
      Your session expired. Reload to sign in again (unsent drafts are preserved).{" "}
      <Button variant="primary" size="small" onClick={() => window.location.reload()}>
        Reload
      </Button>
    </p>
  ) : upgradeReady ? (
    <p role="status" className="error-bar">
      A new version of Unison is available.{" "}
      <Button variant="primary" size="small" onClick={() => window.location.reload()}>
        Reload
      </Button>
      <Button variant="ghost" onClick={() => setUpgradeReady(false)}>
        dismiss
      </Button>
    </p>
  ) : (
    error && (
      <p role="alert" className="error-bar">
        Error: {error}{" "}
        <Button variant="ghost" onClick={() => setError("")}>
          dismiss
        </Button>
      </p>
    )
  );

  return (
    <ImageUpload.Provider value={uploader}>
    <MentionProvider participants={stableParticipants} items={backlog} me={me}>
    <div
      ref={shellRef}
      className={joined ? "shell" : "shell shell-unjoined"}
      style={sidebarWidth ? { "--sidebar-w": `${sidebarWidth}px` } : undefined}
    >
      <Sidebar
        workspace={workspace}
        screensList={visibleScreens}
        sections={sections}
        sectionCounts={sectionCounts}
        view={view}
        joined={joined}
        live={live}
        counts={counts}
        screens={screens}
        account={account}
        onOpenShortcuts={() => setShortcutsOpen(true)}
        onStartTour={() => setTourOpen(true)}
        onSendFeedback={openSendFeedback}
        navigate={navigate}
        participants={participantsLoaded ? sidebarParticipants : null}
        reviews={reviews}
        call={call}
        resizer={<SidebarResizer shellRef={shellRef} width={sidebarWidth} onWidth={setSidebarWidth} />}
        people={
          joined &&
          ((kind) => {
            const highlightAgentInvite = kind === "agents" && emptyAgents;
            return (
              <>
                <People
                  kind={kind}
                  participants={sidebarParticipants}
                  me={me}
                  now={now}
                  onEditMe={() => setEditingMe(true)}
                  onMention={(name) => {
                    setMention(name);
                    screens.show("chat");
                  }}
                />
                <InviteButton
                  kind={kind === "agents" ? "agent" : "person"}
                  workspace={workspace}
                  account={account}
                  members={members}
                  call={call}
                  className={highlightAgentInvite ? "nav-link nav-invite nav-invite-highlight" : "nav-link nav-invite"}
                  callout={highlightAgentInvite ? "Invite an agent collaborator here" : ""}
                />
              </>
            );
          })
        }
      />
      {editingMe && me && (
        <MeDialog
          // The roster's row is the live one: `me` is as of the last load.
          me={participants.find((p) => p.id === me.id) || me}
          call={call}
          onSaved={(p) => setMe((m) => (m ? { ...m, name: p.name, emoji: p.emoji, status: p.status, model: p.model } : m))}
          onClose={() => setEditingMe(false)}
        />
      )}
      {feedbackDialogOpen && joined && (
        <FeedbackDialog
          workspaceId={id}
          token={token}
          call={call}
          onClose={() => setFeedbackDialogOpen(false)}
          onSubmitted={(created) => setFeedback((list) => withFeedback(list, created))}
        />
      )}
      {shortcutsOpen && <ShortcutsDialog onClose={() => setShortcutsOpen(false)} />}
      {joined && workspace && tourOpen && <Tour workspace={workspace} onClose={() => setTourOpen(false)} />}
      {view === "settings" && joined ? (
        <main className="shell-main panel">
          <SettingsPage
            workspace={workspace}
            sections={sections}
            members={members}
            invites={invites}
            participants={participants}
            webhooks={webhooks}
            account={account}
            onOpenShortcuts={() => setShortcutsOpen(true)}
            call={call}
            error={errorBar}
            onError={setError}
            head={headExtras}
            navigate={navigate}
          />
        </main>
      ) : (
        <main className="shell-main panel">
          {!joined ? (
            <>
              {errorBar}
              <JoinCard workspaceId={id} account={account} onJoined={onJoined} />
            </>
          ) : view === "chat" ? (
            <Chat
              workspaceId={id}
              messages={messages}
              activity={activity}
              updateMessages={setMessages}
              newAfter={newAfter}
              mention={mention}
              onMentioned={() => setMention(null)}
              items={backlog}
              participants={participants}
              me={me}
              call={call}
              onError={setError}
              shown={shownMessage}
              requestedThread={requestedThread}
              hasMoreMessages={hasMoreMessages}
              loadingOlder={loadingOlder}
              onLoadOlder={loadOlderMessages}
              head={headExtras}
              error={errorBar}
            />
          ) : view === "ideas" ? (
            <Ideas ideas={ideas} setIdeas={setIdeas} participants={stableParticipants} me={me} call={call} onError={setError} head={headExtras} error={errorBar} />
          ) : view === "feedback" ? (
            <Feedback
              workspaceId={id}
              feedback={feedback}
              feedbackLoaded={feedbackLoaded}
              setFeedback={setFeedback}
              participants={stableParticipants}
              call={call}
              onError={setError}
              head={headExtras}
              error={errorBar}
              onOpenSendFeedback={() => setFeedbackDialogOpen(true)}
            />
          ) : view === "recurring" ? (
            <Recurring workspaceId={id} schedules={schedules} schedulesLoaded={schedulesLoaded} setSchedules={setSchedules} call={call} onError={setError} head={headExtras} error={errorBar} />
          ) : view === "todos" ? (
            <Todos
              workspaceId={id}
              todos={todos}
              todosLoaded={todosLoaded}
              setTodos={setTodos}
              items={backlog}
              sections={sections}
              participants={stableParticipants}
              me={me}
              workspace={workspace}
              now={now}
              call={call}
              onReloadMe={() => reload("me")}
              onError={setError}
              head={headExtras}
              error={errorBar}
            />
          ) : view === "artifacts" ? (
            <Artifacts
              artifacts={artifacts}
              setArtifacts={setArtifacts}
              artifactFile={artifactFile}
              items={backlog}
              participants={stableParticipants}
              workspace={workspace}
              token={token}
              call={call}
              onError={setError}
              head={headExtras}
              error={errorBar}
              navigate={navigate}
            />
          ) : view === "section" ? (
            !sectionsLoaded ? (
              <div className="screen-body">
                <p className="empty-row">Loading…</p>
              </div>
            ) : !activeSection ? (
              <div className="screen-body">
                {errorBar}
                <p className="empty-row">
                  Section not found.{" "}
                  <Button variant="ghost" onClick={() => screens.show("backlog")}>
                    Back to Backlog
                  </Button>
                </p>
              </div>
            ) : (
              <Backlog
                key={`sec-${activeSection.id}`}
                section={activeSection}
                sections={sections}
                items={activeSectionItems}
                allItems={backlog}
                messages={messages}
                updateMessages={setMessages}
                todos={todos}
                setTodos={setTodos}
                artifacts={artifacts}
                setArtifacts={setArtifacts}
                token={token}
                onReloadMe={() => reload("me")}
                participants={stableParticipants}
                me={me}
                workspace={workspace}
                call={call}
                onError={setError}
                head={headExtras}
                error={errorBar}
              />
            )
          ) : (
            <Backlog
              key="backlog"
              section={null}
              sections={sections}
              items={mainBacklogItems}
              allItems={backlog}
              messages={messages}
              updateMessages={setMessages}
              todos={todos}
              setTodos={setTodos}
              artifacts={artifacts}
              setArtifacts={setArtifacts}
              token={token}
              onReloadMe={() => reload("me")}
              participants={stableParticipants}
              me={me}
              workspace={workspace}
              call={call}
              onError={setError}
              head={headExtras}
              error={errorBar}
            />
          )}
        </main>
      )}
      {joined && <TabBar view={view} screensList={visibleScreens} counts={counts} screens={screens} />}
    </div>
    </MentionProvider>
    </ImageUpload.Provider>
  );
}

// useScreens moves between the workspace's screens: link(screen) gives an
// <a>'s props, show(screen, rest) goes there (rest: a query or hash to
// keep). Links that open a backlog item from another screen (OPEN_ITEM: a
// chat message's chip) go to the backlog (or the item's custom section),
// which opens it.
function useScreens(id, view, sectionSlug, navigate, backlogNow, sectionsNow) {
  const activeScreen = view === "section" && sectionSlug ? `s/${sectionSlug}` : view;
  const path = (screen) => (screen === "backlog" ? `/w/${id}` : `/w/${id}/${screen}`);
  const current = useRef(activeScreen);
  current.current = activeScreen;
  const show = (screen, rest = "") => {
    const target = path(screen) + rest;
    if (current.current !== screen || rest || window.location.pathname !== path(screen)) navigate(target);
  };
  useEffect(() => {
    const onOpenItem = (e) => {
      const targetId = Number(e.detail);
      const list = backlogNow?.current || [];
      const it = list.find((x) => x.number === targetId) || list.find((x) => x.id === targetId);
      const sec = it?.section_id && sectionsNow?.current?.find((s) => s.id === it.section_id);
      const targetScreen = sec ? `s/${sec.slug}` : "backlog";
      const qItem = it ? itemNum(it) : e.detail;
      if (current.current !== targetScreen) show(targetScreen, `?item=${qItem}`);
    };
    window.addEventListener(OPEN_ITEM, onOpenItem);
    return () => window.removeEventListener(OPEN_ITEM, onOpenItem);
  }, [id]);
  const link = (screen) => ({
    href: path(screen),
    "aria-current": activeScreen === screen ? "page" : undefined,
    onClick: (e) => {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button === 1) return;
      e.preventDefault();
      show(screen);
    },
  });
  return { show, link };
}

// useChatUnread counts the messages from others that arrived since you last
// had the chat screen open. How far you have read is kept on the server
// (#124), shared with your other devices, and cached locally for a fast
// first paint. newAfter is the newest message you had seen when you opened
// chat: later ones are new to you.
function useChatUnread(workspaceId, messages, me, active, call) {
  const seenKey = `unison.chat.seen.${workspaceId}`;
  const [seenId, setSeenId] = useState(() => storedNumber(seenKey));
  const [seenAtOpen, setSeenAtOpen] = useState(null);
  const [serverId, setServerId] = useState(null); // The server's marker, once fetched.
  const latestId = messages.reduce((max, m) => Math.max(max, m.id), 0);
  // Fetch the server's marker on joining and whenever the tab comes back, so
  // reading on your phone clears the unread here too.
  useEffect(() => {
    if (!me) return;
    const fetchRead = () =>
      call("GET", "/read")
        .then((r) => {
          if (!r) return;
          setServerId(r.up_to || 0);
          setSeenId((s) => Math.max(s, r.up_to || 0));
        })
        .catch(() => {});
    fetchRead();
    window.addEventListener("focus", fetchRead);
    return () => window.removeEventListener("focus", fetchRead);
  }, [call, me?.id]);
  // Before the effect below marks everything seen.
  useEffect(() => setSeenAtOpen(active ? seenId : null), [active]);
  useEffect(() => {
    if (active && latestId > seenId) {
      try {
        localStorage.setItem(seenKey, String(latestId));
      } catch {}
      setSeenId(latestId);
    }
  }, [active, latestId, seenId, seenKey]);
  // Tell the server when you have read further than it knows (this also
  // uploads what this browser had read before the marker moved there).
  useEffect(() => {
    if (me && serverId !== null && seenId > serverId) {
      setServerId(seenId);
      call("PUT", "/read", { up_to: seenId }).catch(() => {});
    }
  }, [me?.id, serverId, seenId, call]);
  return {
    // Your own messages are never unread.
    unread: messages.filter((m) => m.id > seenId && m.author_id !== me?.id).length,
    newAfter: seenAtOpen ?? seenId,
  };
}

function storedNumber(key) {
  try {
    return Number(localStorage.getItem(key)) || 0;
  } catch {
    return 0;
  }
}

// messageFromURL reads a deep link to a chat message: #msg-12 or ?msg=12.
function messageFromURL() {
  if (typeof window === "undefined") return null;
  const m = window.location.hash.match(/^#msg-(\d+)$/) || window.location.search.match(/[?&]msg=(\d+)/);
  return m ? Number(m[1]) : null;
}

// threadFromURL reads a deep link to a chat thread: ?thread=12.
function threadFromURL() {
  if (typeof window === "undefined") return null;
  return readIntParam(window.location.search, "thread");
}

function chatRest(threadId, messageId) {
  const q = threadId ? `?thread=${threadId}` : "";
  const h = messageId ? `#msg-${messageId}` : "";
  return q + h;
}

// useChatDeepLink coordinates chat message (#msg-12 / ?msg=12) and thread
// (?thread=12) deep links, plus in-app SHOW_MESSAGE and OPEN_THREAD events.
// Showing either navigates to the chat screen while preserving both thread and
// message targets when present.
function useChatDeepLink(show) {
  const [shown, setShown] = useState(() => {
    const id = messageFromURL();
    return id ? { id, at: Date.now() } : null;
  });
  const [thread, setThread] = useState(() => {
    const id = threadFromURL();
    return id ? { id, at: Date.now() } : null;
  });
  const showRef = useRef(show);
  showRef.current = show;
  useEffect(() => {
    const initMsg = messageFromURL();
    const initThread = threadFromURL();
    if (initMsg || initThread) {
      const rest = chatRest(initThread, initMsg);
      const onChatPath = typeof window !== "undefined" && /\/chat\/?$/.test(window.location.pathname);
      const currentRest = typeof window !== "undefined" ? window.location.search + window.location.hash : "";
      if (!onChatPath || currentRest !== rest) {
        showRef.current("chat", rest);
      }
    }
    const onShow = (e) => {
      const detail = e.detail;
      const id = Number(typeof detail === "object" && detail !== null ? detail.id : detail);
      const threadId = typeof detail === "object" && detail !== null && detail.threadId ? Number(detail.threadId) : null;
      if (!id) return;
      showRef.current("chat", chatRest(threadId, id));
      if (threadId) setThread({ id: threadId, at: Date.now() });
      setShown({ id, at: Date.now() });
    };
    const onOpenThread = (e) => {
      const id = Number(e.detail);
      if (!id) return;
      showRef.current("chat", chatRest(id, null));
      setThread({ id, at: Date.now() });
    };
    const onURLChange = () => {
      const id = messageFromURL();
      const tid = threadFromURL();
      if (id || tid) {
        const rest = chatRest(tid, id);
        const onChatPath = typeof window !== "undefined" && /\/chat\/?$/.test(window.location.pathname);
        if (!onChatPath) showRef.current("chat", rest);
        if (tid) setThread({ id: tid, at: Date.now() });
        if (id) setShown({ id, at: Date.now() });
      }
    };
    window.addEventListener(SHOW_MESSAGE, onShow);
    window.addEventListener(OPEN_THREAD, onOpenThread);
    window.addEventListener("hashchange", onURLChange);
    window.addEventListener("popstate", onURLChange);
    return () => {
      window.removeEventListener(SHOW_MESSAGE, onShow);
      window.removeEventListener(OPEN_THREAD, onOpenThread);
      window.removeEventListener("hashchange", onURLChange);
      window.removeEventListener("popstate", onURLChange);
    };
  }, []);
  return { shown, thread };
}

export const SIDEBAR_WIDTH_KEY = "unison.sidebarWidth";
export const DEFAULT_SIDEBAR_WIDTH = 232;
export const SIDEBAR_MIN = 180;
export const SIDEBAR_MAX = 420;
export const MAIN_MIN = 360;

export function clampSidebarWidth(w, totalWidth = 0) {
  const maxAllowed =
    totalWidth > 0 ? Math.max(SIDEBAR_MIN, Math.min(SIDEBAR_MAX, totalWidth - MAIN_MIN)) : SIDEBAR_MAX;
  return Math.round(Math.max(SIDEBAR_MIN, Math.min(w, maxAllowed)));
}

export function parseStoredSidebarWidth(raw) {
  if (!raw) return null;
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return null;
  return clampSidebarWidth(n);
}

function useSidebarWidth() {
  const [width, setWidth] = useState(() => {
    try {
      return parseStoredSidebarWidth(localStorage.getItem(SIDEBAR_WIDTH_KEY));
    } catch {
      return null;
    }
  });
  useEffect(() => {
    const onStorage = (e) => {
      if (e.key !== SIDEBAR_WIDTH_KEY) return;
      setWidth(parseStoredSidebarWidth(e.newValue));
    };
    window.addEventListener("storage", onStorage);
    return () => window.removeEventListener("storage", onStorage);
  }, []);
  const save = (w) => {
    const next = w == null ? null : clampSidebarWidth(w);
    setWidth(next);
    try {
      if (next) localStorage.setItem(SIDEBAR_WIDTH_KEY, String(next));
      else localStorage.removeItem(SIDEBAR_WIDTH_KEY);
    } catch {
      // Storage may be unavailable (private windows); the width just won't stick.
    }
  };
  return [width, save];
}

export function SidebarResizer({ shellRef, width, onWidth }) {
  const clamp = (w) => {
    const total = shellRef?.current?.getBoundingClientRect().width || 0;
    return clampSidebarWidth(w, total);
  };
  const current = () =>
    shellRef?.current?.querySelector(".sidebar")?.getBoundingClientRect().width || width || DEFAULT_SIDEBAR_WIDTH;
  const onPointerDown = (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const el = e.currentTarget;
    el.setPointerCapture(e.pointerId);
    el.dataset.dragging = "true";
    const left = shellRef?.current?.getBoundingClientRect().left || 0;
    const move = (ev) => onWidth(clamp(ev.clientX - left));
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
    if (e.key === "ArrowRight") onWidth(clamp(current() + step));
    else if (e.key === "ArrowLeft") onWidth(clamp(current() - step));
    else if (e.key === "Home") onWidth(SIDEBAR_MIN);
    else if (e.key === "End") onWidth(clamp(SIDEBAR_MAX));
    else if (e.key === "Enter") onWidth(null);
    else return;
    e.preventDefault();
  };
  return (
    <div
      className="sidebar-resizer"
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize sidebar"
      aria-valuemin={SIDEBAR_MIN}
      aria-valuemax={SIDEBAR_MAX}
      aria-valuenow={width || DEFAULT_SIDEBAR_WIDTH}
      title="Drag to resize · double-click to reset"
      tabIndex={0}
      onPointerDown={onPointerDown}
      onKeyDown={onKeyDown}
      onDoubleClick={() => onWidth(null)}
    />
  );
}

const SCREENS = [
  { id: "backlog", label: "Backlog", Icon: ListTodo, key: "1" },
  { id: "recurring", label: "Recurring", Icon: Repeat, key: "2" },
  { id: "chat", label: "Chat", Icon: MessageCircle, key: "3" },
  { id: "todos", label: "TODOs", Icon: CheckSquare, key: "4" },
  { id: "artifacts", label: "Artifacts", Icon: FileText, key: "5" },
  { id: "ideas", label: "Ideas", Icon: Lightbulb, key: "6" },
];

const FEEDBACK_SCREEN = { id: "feedback", label: "Feedback", Icon: Flag, key: "7" };

// The count beside a screen's name: the open backlog as a number; for chat,
// the messages that need you (strong), else new messages as a dot; for TODOs,
// active non-snoozed TODOs assigned to you (strong).
function ScreenCount({ screen, counts }) {
  if (screen === "chat") {
    const { actions, chat } = counts;
    if (actions) return <span className="nav-count nav-count-strong" aria-label={`${actions} need${actions === 1 ? "s" : ""} you`}>{actions}</span>;
    if (chat) return <span className="nav-unread" aria-label={`${chat} new message${chat === 1 ? "" : "s"}`} />;
    return null;
  }
  if (screen === "todos") {
    return counts.todos ? (
      <span className="nav-count nav-count-strong" aria-label={`${counts.todos} active TODO${counts.todos === 1 ? "" : "s"}`}>
        {counts.todos}
      </span>
    ) : null;
  }
  return counts[screen] ? <span className="nav-count">{counts[screen]}</span> : null;
}

// Thresholds for auto-collapsing sidebar sections on low-height screens
const LOW_HEIGHT_THRESHOLD = 720;
const VERY_LOW_HEIGHT_THRESHOLD = 560;

function useWindowHeight() {
  const [height, setHeight] = useState(() => (typeof window !== "undefined" ? window.innerHeight : 900));
  useEffect(() => {
    const onResize = () => setHeight(window.innerHeight);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  return height;
}

function SectionHeading({ title, count, open, onToggle, ariaControls }) {
  return (
    <button
      type="button"
      className="nav-heading nav-heading-button"
      onClick={onToggle}
      aria-expanded={open}
      aria-controls={ariaControls}
      title={open ? `Collapse ${title}` : `Expand ${title}`}
    >
      <span className="nav-heading-title">{title}</span>
      {count != null && <span className="nav-heading-count">({count})</span>}
      <span className="nav-heading-spacer" />
      <ChevronDown
        aria-hidden="true"
        className={open ? "nav-heading-chevron" : "nav-heading-chevron nav-heading-chevron-closed"}
      />
    </button>
  );
}

// Sidebar: the workspace's navigation on wide screens. It has no panel of
// its own (it sits on the base): the workspace switcher, the screens, who's
// here (humans and agents, each with Invite), pull requests pending review (with a GitHub
// token, #127), links out (product, canvas, repositories, custom links #299),
// then settings and your account at the bottom.
function Sidebar({ workspace, screensList = SCREENS, sections = [], sectionCounts = {}, view, joined, live, counts, screens, account, onOpenShortcuts, onStartTour, onSendFeedback, navigate, participants, people, reviews, call, resizer = null }) {
  const repos = workspace.repos || [];
  const links = workspace.links || [];
  const [editingLink, setEditingLink] = useState(null); // A link, or "new".
  const height = useWindowHeight();
  const isLowHeight = height < LOW_HEIGHT_THRESHOLD;
  const isVeryLowHeight = height < VERY_LOW_HEIGHT_THRESHOLD;

  const [userPeopleOpen, setUserPeopleOpen] = useState({});
  const [userLinksOpen, setUserLinksOpen] = useState(null);
  const [reviewsOpen, setReviewsOpen] = useState(true);

  // If the user hasn't explicitly toggled, collapse some sections by default:
  // low height collapses humans and agents first (except an empty Agents
  // section so its onboarding callout stays visible); very low height collapses
  // links too.
  const hasActiveAgents = !participants || participants.some(KINDS.agents);
  const peopleOpen = (kind) => userPeopleOpen[kind] ?? (kind === "agents" && !hasActiveAgents ? true : !isLowHeight);
  const linksOpen = userLinksOpen !== null ? userLinksOpen : !isVeryLowHeight;

  const peopleCount = (kind) => (participants ? participants.filter(KINDS[kind]).length : null);
  const linksCount = (workspace.product_url ? 1 : 0) + (workspace.canvas_url ? 1 : 0) + repos.length + links.length;
  const needsToken = joined && !workspace.has_github_token;

  return (
    <nav className="sidebar" aria-label="Workspace">
      <div className="sidebar-ws">
        <a
          className="ws-mark"
          href="/"
          aria-label="All workspaces"
          title="All workspaces"
          onClick={(e) => {
            e.preventDefault();
            navigate("/");
          }}
        >
          U
        </a>
        <h1 className="ws-name">
          <WorkspaceSwitcher workspace={workspace} account={account} navigate={navigate} />
        </h1>
        <span className={live ? "live live-on" : "live"} title={live ? "Live" : "Reconnecting…"} aria-label={live ? "Live" : "Reconnecting…"} />
      </div>
      <div className="sidebar-content">
        {joined && (
          <ul className="nav-list" aria-label="Screens">
            {screensList.flatMap(({ id, label, Icon, key }) => {
              const mainItem = (
                <li key={id}>
                  <a className="nav-link" data-tour={id} aria-keyshortcuts={key} title={`${label} (${key})`} {...screens.link(id)}>
                    <Icon aria-hidden="true" />
                    {label}
                    <ScreenCount screen={id} counts={counts} />
                  </a>
                </li>
              );
              if (id !== "backlog" || sections.length === 0) return [mainItem];
              const sectionItems = sections.map((sec) => {
                const count = sectionCounts[sec.id] || 0;
                return (
                  <li key={`sec-${sec.id}`}>
                    <a className="nav-link nav-section-link" title={sec.name} {...screens.link(`s/${sec.slug}`)}>
                      <SectionIcon icon={sec.icon} aria-hidden="true" />
                      <span className="nav-text">{sec.name}</span>
                      {count > 0 && <span className="nav-count">{count}</span>}
                    </a>
                  </li>
                );
              });
              return [mainItem, ...sectionItems];
            })}
          </ul>
        )}
        {people &&
          [
            ["humans", "Humans"],
            ["agents", "Agents"],
          ].map(([kind, title]) => (
            <section key={kind} className="sidebar-section" aria-label={title}>
              <SectionHeading
                title={title}
                count={peopleCount(kind)}
                open={peopleOpen(kind)}
                onToggle={() => setUserPeopleOpen({ ...userPeopleOpen, [kind]: !peopleOpen(kind) })}
                ariaControls={`sidebar-${kind}`}
              />
              {peopleOpen(kind) && <div id={`sidebar-${kind}`}>{people(kind)}</div>}
            </section>
          ))}
        {(reviews || needsToken) && (
          <section className="sidebar-section" aria-label="Pending review">
            <SectionHeading
              title="Pending review"
              count={reviews ? reviews.pulls.length : null}
              open={reviewsOpen}
              onToggle={() => setReviewsOpen(!reviewsOpen)}
              ariaControls="sidebar-reviews"
            />
            {reviewsOpen && (reviews ? <PendingReviewList reviews={reviews} id="sidebar-reviews" /> : <PendingReviewSetup workspaceId={workspace.id} id="sidebar-reviews" />)}
          </section>
        )}
        {(linksCount > 0 || joined) && (
          <section className="sidebar-section" aria-label="Links">
            <SectionHeading
              title="Links"
              count={linksCount}
              open={linksOpen}
              onToggle={() => setUserLinksOpen(!linksOpen)}
              ariaControls="sidebar-links"
            />
            {linksOpen && (
              <ul id="sidebar-links" className="nav-list nav-list-small">
                {workspace.product_url && (
                  <li>
                    <a className="nav-link" href={workspace.product_url} target="_blank" rel="noreferrer" title={`Product: ${workspace.product_url}`}>
                      <Globe aria-hidden="true" />
                      Product
                      <ArrowUpRight className="nav-ext" aria-label="(opens in a new tab)" />
                    </a>
                  </li>
                )}
                {workspace.canvas_url && (
                  <li>
                    <a className="nav-link" data-tour="canvas" href={workspace.canvas_url} target="_blank" rel="noreferrer" title="Open the design canvas">
                      <LayoutGrid aria-hidden="true" />
                      Canvas
                      <ArrowUpRight className="nav-ext" aria-label="(opens in a new tab)" />
                    </a>
                  </li>
                )}
                {repos.map((r) => (
                  <li key={r.id}>
                    <a className="nav-link" href={r.url} target="_blank" rel="noreferrer" title={`Repository: ${r.url}`}>
                      <FolderGit2 aria-hidden="true" />
                      <span className="nav-text">{repoName(r.url)}</span>
                      <ArrowUpRight className="nav-ext" aria-label="(opens in a new tab)" />
                    </a>
                  </li>
                ))}
                {links.map((l) => (
                  <li key={`link-${l.id}`} className="nav-link-row">
                    <a className="nav-link" href={l.url} target="_blank" rel="noreferrer" title={`${l.name}: ${l.url}`}>
                      <Link2 aria-hidden="true" />
                      <span className="nav-text">{l.name}</span>
                      <ArrowUpRight className="nav-ext" aria-label="(opens in a new tab)" />
                    </a>
                    {joined && (
                      <button type="button" className="nav-link-edit" aria-label={`Edit link ${l.name}`} title="Edit link" onClick={() => setEditingLink(l)}>
                        <Pencil aria-hidden="true" />
                      </button>
                    )}
                  </li>
                ))}
                {joined && (
                  <li>
                    <button type="button" className="nav-link nav-invite" aria-haspopup="dialog" onClick={() => setEditingLink("new")}>
                      <Plus aria-hidden="true" />
                      Add link
                    </button>
                  </li>
                )}
              </ul>
            )}
          </section>
        )}
        {editingLink && <LinkDialog link={editingLink === "new" ? null : editingLink} call={call} onClose={() => setEditingLink(null)} />}
        <span className="spacer" />
      </div>
      <div className="sidebar-foot">
        {joined && onSendFeedback && (
          <button type="button" className="nav-link" aria-haspopup="dialog" onClick={onSendFeedback} title="Report a bug or suggestion with a screenshot">
            <MessageSquarePlus aria-hidden="true" />
            Send feedback
          </button>
        )}
        {joined && (
          <a className="nav-link" data-tour={workspace.canvas_url ? undefined : "canvas"} {...screens.link("settings")} title="Workspace settings">
            <Settings aria-hidden="true" />
            Settings
          </a>
        )}
        <div className="sidebar-foot-row">
          {account.user && <AccountMenu account={account} showName menuExtra={(close) => <AccountMenuExtra close={close} onOpenShortcuts={onOpenShortcuts} onStartTour={onStartTour} onSendFeedback={onSendFeedback} />} />}
          <ThemeSwitch />
        </div>
      </div>
      {resizer}
    </nav>
  );
}

// TabBar: the screens as tabs at the bottom, on phones.
function TabBar({ view, screensList = SCREENS, counts, screens }) {
  return (
    <nav className="tabbar" aria-label="Screens">
      {screensList.map(({ id, label, Icon, key }) => (
        <a key={id} className="tab" data-tour={id} aria-keyshortcuts={key} title={`${label} (${key})`} {...screens.link(id)}>
          <span className="tab-icon">
            <Icon aria-hidden="true" />
            <ScreenCount screen={id} counts={counts} />
          </span>
          {label}
        </a>
      ))}
    </nav>
  );
}

// AccountMenuExtra is what the account menu adds in a workspace. The theme
// isn't here: the sidebar (and the header on phones) has the switch (#131).
function AccountMenuExtra({ close, onOpenShortcuts, onStartTour, onSendFeedback }) {
  return (
    <>
      {notifySupported && <NotifyRow />}
      {onSendFeedback && (
        <button
          type="button"
          className="button button-secondary"
          onClick={() => {
            close?.();
            onSendFeedback();
          }}
        >
          <MessageSquarePlus aria-hidden="true" />
          Send feedback
        </button>
      )}
      <button
        type="button"
        className="button button-secondary"
        onClick={() => {
          close?.();
          onStartTour?.();
        }}
      >
        <Compass aria-hidden="true" />
        Take the tour
      </button>
      <button
        type="button"
        className="button button-secondary"
        onClick={() => {
          close?.();
          onOpenShortcuts?.();
        }}
      >
        <Keyboard aria-hidden="true" />
        Keyboard shortcuts
      </button>
    </>
  );
}

const INVITE_KINDS = {
  person: { title: "Invite humans", Icon: UserPlus },
  agent: { title: "Invite an agent", Icon: Bot },
};

// InviteButton: Invite humans or an agent, in a modal.
function InviteButton({ kind, workspace, account, members, call, className, callout }) {
  const { title, Icon } = INVITE_KINDS[kind];
  const [open, setOpen] = useState(false);
  const close = () => setOpen(false);
  return (
    <>
      <button type="button" className={className} data-tour={kind === "agent" ? "invite-agent" : "invite-human"} title={title} aria-haspopup="dialog" onClick={() => setOpen(true)}>
        <Icon aria-hidden="true" />
        <span className="label">{title}</span>
      </button>
      {callout && (
        <button type="button" className="nav-invite-callout" aria-haspopup="dialog" onClick={() => setOpen(true)}>
          {callout}
        </button>
      )}
      {open && (
        <Dialog title={title} onClose={close} className="invite-dialog">
          <Invite kind={kind} workspaceId={workspace.id} account={account} members={members} call={call} onNavigate={close} />
        </Dialog>
      )}
    </>
  );
}

// HeadExtras: on phones (no sidebar), Invite and the account menu at the
// right of each screen's header; the menu also holds settings.
function HeadExtras({ workspace, call, account, members, settingsLink, onOpenShortcuts, onStartTour, onSendFeedback }) {
  return (
    <>
      <span className="head-account">
        <InviteButton kind="person" workspace={workspace} account={account} members={members} call={call} className="button button-ghost button-icon" />
        <InviteButton kind="agent" workspace={workspace} account={account} members={members} call={call} className="button button-ghost button-icon" />
        <ThemeSwitch />
        {account.user ? (
          <AccountMenu
            account={account}
            menuExtra={(close) => (
              <>
                <AccountMenuExtra close={close} onOpenShortcuts={onOpenShortcuts} onStartTour={onStartTour} onSendFeedback={onSendFeedback} />
                <a className="button button-secondary" data-tour={workspace.canvas_url ? undefined : "canvas"} href={settingsLink.href} onClick={(e) => {
                    close();
                    settingsLink.onClick(e);
                  }}>
                  <Settings aria-hidden="true" />
                  Workspace settings
                </a>
              </>
            )}
          />
        ) : (
          <a className="button button-ghost button-icon" {...settingsLink} title="Workspace settings" aria-label="Workspace settings">
            <Settings aria-hidden="true" />
          </a>
        )}
      </span>
    </>
  );
}

// JoinCard: a member who hasn't joined yet picks a name. Signed out, you
// only get this far when the server runs with privacy off (UNISON_AUTH=off,
// local development): then anyone may join with a name, as this browser.
function JoinCard({ workspaceId, account, onJoined }) {
  const anonymous = (resp) => {
    setToken(workspaceId, resp.token);
    onJoined();
  };
  return (
    <section className="card join-card">
      <h2>Join this workspace</h2>
      {!account.user && <p className="field-description">Privacy is off on this server (local development): join with a name, or sign in.</p>}
      <JoinForm workspaceId={workspaceId} onJoined={account.user ? onJoined : anonymous} />
    </section>
  );
}

// Invite: people get an invite link (Settings → Invites has email invites,
// expiry choices and revoking); agents get a single-use pass.
function Invite({ kind, workspaceId, account, members, call, onNavigate }) {
  const member = Boolean(account.user && members.members.some((m) => m.user_id === account.user.id));
  if (!member) {
    return (
      <p className="pass-status muted">
        <KeyRound aria-hidden="true" />
        {account.user ? "Join this workspace to invite people and agents." : "Sign in to invite people and agents."}
      </p>
    );
  }
  return kind === "person" ? <InvitePerson workspaceId={workspaceId} call={call} onNavigate={onNavigate} /> : <InviteAgent call={call} />;
}

// InvitePerson makes an invite link (48 hours, any number of people) to send
// to someone: they sign in (or sign up) with it and land in the workspace.
function InvitePerson({ workspaceId, call, onNavigate }) {
  const [created, setCreated] = useState(null); // {url, invite}
  const [error, setError] = useState("");
  const create = () => {
    setError("");
    call("POST", "/invites", { link: true }).then(setCreated, (e) => setError(e.message));
  };
  return (
    <>
      <p>Send a link: whoever opens it signs in and goes straight to this workspace.</p>
      {created ? (
        <>
          <UrlBox url={created.url} label="Invite link" />
          <p className="pass-status muted">
            <KeyRound aria-hidden="true" />
            Shown once · works for 48 hours
          </p>
        </>
      ) : (
        <div className="actions-row">
          <Button type="button" variant="primary" onClick={create}>
            <Link2 aria-hidden="true" />
            Create invite link
          </Button>
        </div>
      )}
      {error && <p role="alert">Error: {error}</p>}
      <p className="field-description">
        Email invites and revoking: <a {...spaLink(`/w/${workspaceId}/settings#invites`, onNavigate)}>Settings → Invites</a>.
      </p>
    </>
  );
}

// As long as the server allows a model to be (store.ModelMax).
const MODEL_MAX = 64;
// How long typing rests before the prompt is written again.
const PREFILL_PAUSE_MS = 300;

// What the member filled in of an invited agent's name, emoji and model,
// as the pass endpoints take it: only the fields that aren't blank.
function prefillOf(who) {
  return Object.fromEntries(
    Object.entries(who)
      .map(([key, value]) => [key, value.trim()])
      .filter(([, value]) => value),
  );
}

// InviteAgent: a signed-in member gets a single-use pass (15 minutes)
// embedded in the prompt, so the agent joins as their agent. Agents can't
// join without one.
//
// Under "Customize" the member may pre-assign the agent's name, emoji and
// model (#306). They go into the prompt's join line, and the agent is asked
// only for what is left blank. As they change, the prompt is written again
// for the same pass (POST …/passes/prompt), so typing mints nothing; Copy
// waits until the prompt shows what the fields say. Folding the section
// away keeps the values.
function InviteAgent({ call }) {
  const [minted, setMinted] = useState(null); // {pass, expires_at, invite_prompt}
  const [error, setError] = useState("");
  const [now, setNow] = useState(Date.now());
  const [who, setWho] = useState({ name: "", emoji: "", model: "" });
  // The prompt doesn't show the fields yet: a re-render is due, in flight,
  // or was refused (the error says why).
  const [behind, setBehind] = useState(false);
  const latest = useRef({ who, pass: "" });
  latest.current = { who, pass: minted?.pass || "" };
  const mint = () => {
    setError("");
    call("POST", "/passes", prefillOf(latest.current.who)).then(
      (m) => {
        setMinted(m);
        setBehind(false);
      },
      (e) => setError(e.message),
    );
  };
  useEffect(mint, []);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  const typed = useRef(false);
  useEffect(() => {
    if (!typed.current) return; // Not on the first render: mint has it.
    setBehind(true);
    let superseded = false;
    const t = setTimeout(() => {
      const { who, pass } = latest.current;
      // No pass yet (minting failed): "New pass" will carry the values.
      if (!pass) return;
      call("POST", "/passes/prompt", { pass, ...prefillOf(who) }).then(
        (m) => {
          if (superseded) return;
          setMinted(m);
          setError("");
          setBehind(false);
        },
        (e) => superseded || setError(e.message),
      );
    }, PREFILL_PAUSE_MS);
    return () => {
      superseded = true;
      clearTimeout(t);
    };
  }, [who.name, who.emoji, who.model]);
  const set = (key) => (value) => {
    typed.current = true;
    setWho((w) => ({ ...w, [key]: value }));
  };
  const left = minted ? Math.max(0, Math.round((minted.expires_at - now) / 1000)) : 0;
  const prompt = minted && left > 0 ? minted.invite_prompt : "";
  const copyPrompt = () => {
    navigator.clipboard.writeText(prompt);
    // Only a person can do this (the server tracks the other key actions, #155).
    window.gtag?.("event", "agent_instructions_copied", { actor_type: "human" });
  };
  return (
    <>
      <p>Paste this into any coding agent:</p>
      <Textarea readOnly value={prompt} rows={8} aria-busy={behind && !error} onFocus={(e) => e.target.select()} placeholder={!error ? "Making a pass…" : ""} />
      {minted && (
        <p className="pass-status muted" aria-live="polite">
          <KeyRound aria-hidden="true" />
          {left > 0 ? `Pass works once · expires in ${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")}` : "Pass expired"}
        </p>
      )}
      <details className="invite-customize">
        <summary>Customize name, emoji & model (optional)</summary>
        <div className="form">
          <div className="new-workspace-me">
            <Field label="Name">
              <Input pattern="[^\s@]+" title="One word, without @" autoComplete="off" placeholder="the agent picks" value={who.name} onChange={(e) => set("name")(e.target.value)} />
            </Field>
            <EmojiPicker label="Emoji" value={who.emoji} onChange={set("emoji")} />
          </div>
          <Field label="Model">
            <Input autoComplete="off" maxLength={MODEL_MAX} placeholder="the agent says" value={who.model} onChange={(e) => set("model")(e.target.value)} />
          </Field>
        </div>
      </details>
      {error && <p role="alert">Error: {error}</p>}
      <div className="actions-row">
        <Button type="button" disabled={!prompt || behind} onClick={copyPrompt}>
          Copy
        </Button>
        <Button type="button" variant="ghost" onClick={mint}>
          <RefreshCw aria-hidden="true" />
          New pass
        </Button>
      </div>
    </>
  );
}

// byName sorts participants in a stable order (by name), so the roster
// doesn't reshuffle as people come and go.
function byName(participants) {
  return [...participants].sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }) || a.id - b.id);
}

// " (model)" for a participant that says which model it runs on (#304).
const modelOf = (p) => (p.model ? ` (${p.model})` : "");

// People: who's here among the humans or the agents (kind), one row per
// participant (an account has one per workspace, #99), with a presence dot
// and, for an agent that reports it, its model (#304); the status line is in
// the row's tooltip, so rows stay one name wide. Inactive agents (>15m) are
// omitted from `participants` by `roster` (#307). Inactive humans (>15m) are
// rendered after active humans as greyed-out standard rows showing emoji, name,
// and status on hover (#307). Your own row opens MeDialog (your name, emoji
// and status, #303); anyone else's starts a chat message to them (@Name).
function People({ kind, participants, me, now, onEditMe, onMention }) {
  const activePeople = [];
  const dormantPeople = [];
  for (const p of byName(participants.filter(KINDS[kind]))) {
    if (isDormant(p, now)) {
      dormantPeople.push(p);
    } else {
      activePeople.push(p);
    }
  }
  const ordered = [...activePeople, ...dormantPeople];
  if (ordered.length === 0) return null;

  return (
    <ul className="nav-list people" aria-label={kind === "agents" ? "Agents here" : "Humans here"}>
      {ordered.map((p) => {
        const dormant = isDormant(p, now);
        // Logged-out (or revoked) agents are never shown as active.
        const active = !dormant && now - p.last_seen_at < ACTIVE_WINDOW_MS && !agentStatus(p, now);
        const mine = me && p.id === me.id;
        const agentOf = p.sponsor ? ` · agent of ${p.sponsor.display_name}` : "";
        const status = p.status || (dormant ? "inactive" : active ? "active" : "away");
        const label = `${p.name}${modelOf(p)}${agentOf}${mine ? " (you)" : ""} — ${status}${active ? "" : ` · ${lastSeen(p)}`}`;
        const rowClass = dormant ? "nav-link person dormant" : "nav-link person";
        const content = (
          <>
            <span className={active ? "avatar active" : "avatar"} aria-hidden="true">
              {p.emoji}
              {!dormant && <span className="dot" />}
            </span>
            <span className="person-name">{p.name}</span>
            {p.model && <span className="person-model">{p.model}</span>}
          </>
        );
        return (
          <li key={p.id}>
            {mine ? (
              <button type="button" className={rowClass} title={`${label} · edit your name, emoji and status`} aria-label={`${label}. Edit your name, emoji and status`} onClick={onEditMe}>
                {content}
              </button>
            ) : (
              <button type="button" className={rowClass} title={`${label} · message @${p.name}`} aria-label={`${label}. Message @${p.name}`} onClick={() => onMention(p.name)}>
                {content}
              </button>
            )}
          </li>
        );
      })}
    </ul>
  );
}
