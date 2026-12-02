// spaNavigate moves to a same-origin path without reloading: App listens
// for popstate and renders the route. For links outside App's props.
export function spaNavigate(to) {
  window.history.pushState(null, "", to);
  window.dispatchEvent(new PopStateEvent("popstate"));
}

// spaLink returns props for an <a> that navigates within the app.
export function spaLink(to, onNavigate) {
  return {
    href: to,
    onClick: (e) => {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button === 1) return;
      e.preventDefault();
      onNavigate?.();
      spaNavigate(to);
    },
  };
}

// Links between chat and backlog. The board listens for these events: the
// backlog opens the item dialog, the workspace shows (and highlights) the
// message or opens the thread in chat.
export const OPEN_ITEM = "unison:open-item";
export const SHOW_MESSAGE = "unison:show-message";
export const OPEN_THREAD = "unison:open-thread";

export function workspaceBase(workspaceId) {
  if (workspaceId) return `/w/${workspaceId}`;
  if (typeof window === "undefined") return "";
  return window.location.pathname.match(/^(\/w\/[^/]+)/)?.[1] || "";
}

export function readIntParam(search, name) {
  if (!search) return null;
  const v = new URLSearchParams(search).get(name);
  return v && /^\d+$/.test(v) ? Number(v) : null;
}

export function withSearchParam(href, name, value, { clearHash = false } = {}) {
  const u = new URL(href, "http://localhost");
  if (value !== null && value !== undefined && value !== "" && value !== "new") {
    u.searchParams.set(name, String(value));
  } else {
    u.searchParams.delete(name);
  }
  const hash = clearHash ? "" : u.hash;
  return u.pathname + u.search + hash;
}

export function itemHref(id, workspaceId, sectionSlug) {
  const base = workspaceBase(workspaceId);
  if (sectionSlug) return `${base}/s/${encodeURIComponent(sectionSlug)}?item=${id}`;
  return `${base}?item=${id}`;
}

export function messageHref(id, workspaceId, threadId) {
  const base = workspaceBase(workspaceId);
  const q = threadId ? `?thread=${threadId}` : "";
  return `${base}/chat${q}#msg-${id}`;
}

export function threadHref(id, workspaceId) {
  return `${workspaceBase(workspaceId)}/chat?thread=${id}`;
}

export function ideaHref(id, workspaceId) {
  return `${workspaceBase(workspaceId)}/ideas?idea=${id}`;
}

export function scheduleHref(id, workspaceId) {
  return `${workspaceBase(workspaceId)}/recurring?schedule=${id}`;
}

export function feedbackHref(id, workspaceId) {
  return `${workspaceBase(workspaceId)}/feedback?feedback=${id}`;
}

export function todoHref(id, workspaceId) {
  return `${workspaceBase(workspaceId)}/todos?todo=${id}`;
}

function eventLink(href, type, detail) {
  return {
    href,
    onClick: (e) => {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button === 1) return;
      e.preventDefault();
      window.dispatchEvent(new CustomEvent(type, { detail }));
    },
  };
}

// itemLink returns props for an <a> that opens backlog item id (/w/:ws?item=id).
export function itemLink(id, sectionSlug) {
  return eventLink(itemHref(id, undefined, sectionSlug), OPEN_ITEM, id);
}

// messageLink returns props for an <a> that shows chat message id
// (/w/:ws/chat#msg-id, or /w/:ws/chat?thread=tid#msg-id for a reply).
export function messageLink(id, threadId) {
  return eventLink(
    messageHref(id, undefined, threadId),
    SHOW_MESSAGE,
    threadId ? { id, threadId } : id,
  );
}

// threadLink returns props for an <a> that opens chat thread id (/w/:ws/chat?thread=id).
export function threadLink(id, workspaceId) {
  return eventLink(threadHref(id, workspaceId), OPEN_THREAD, id);
}
