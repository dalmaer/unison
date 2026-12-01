// Color mode: "light", "dark" or "auto" (follow the OS). Stored per browser and
// applied as <html data-theme>; AppTheme resolves it to "light" or "dark"
// (following the OS in "auto") and mirrors it to <html data-color-mode>.
const KEY = "unison.theme";
export const MODES = ["light", "dark", "auto"];
export const DARK_QUERY = "(prefers-color-scheme: dark)";

export function isMode(value) {
  return MODES.includes(value);
}

export function getMode() {
  try {
    const mode = window.localStorage.getItem(KEY);
    return isMode(mode) ? mode : "auto";
  } catch {
    return "auto";
  }
}

// Returns the color mode <html data-theme> applies, else the stored one.
export function currentMode() {
  const applied = typeof document !== "undefined" ? document.documentElement?.dataset?.theme : undefined;
  return isMode(applied) ? applied : getMode();
}

const listeners = new Set();

export function applyMode(mode) {
  if (!isMode(mode)) return;
  if (typeof document !== "undefined" && document.documentElement) {
    document.documentElement.dataset.theme = mode;
  }
  try {
    window.localStorage.setItem(KEY, mode);
  } catch {
    // Ignore restricted storage write errors and still apply in-memory.
  }
  for (const fn of Array.from(listeners)) fn(mode);
}

// subscribeMode keeps multiple mounted ThemeSwitch instances in sync across
// in-tab updates and cross-tab storage events (#321).
export function subscribeMode(fn) {
  listeners.add(fn);
  const onStorage = (e) => {
    if (e.key !== null && e.key !== KEY) return;
    const mode = e.newValue !== null && isMode(e.newValue) ? e.newValue : getMode();
    if (typeof document !== "undefined" && document.documentElement) {
      document.documentElement.dataset.theme = mode;
    }
    fn(mode);
  };
  window.addEventListener("storage", onStorage);
  return () => {
    listeners.delete(fn);
    window.removeEventListener("storage", onStorage);
  };
}

// Resolves mode ("light", "dark" or "auto") to "light" or "dark".
export function resolveMode(mode = currentMode()) {
  if (mode === "light" || mode === "dark") return mode;
  if (
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function" &&
    window.matchMedia(DARK_QUERY).matches
  ) {
    return "dark";
  }
  return "light";
}

// Subscribes to resolved light/dark changes from applyMode, other tabs,
// direct <html data-theme> writes, OS prefers-color-scheme changes, and
// tab visibility / pageshow wakeups when in "auto" mode.
export function subscribeResolvedMode(listener) {
  let current = resolveMode();
  const emitIfChanged = (nextMode) => {
    const next = resolveMode(nextMode);
    if (next === current) return;
    current = next;
    listener(next);
  };

  const unsubscribeMode = subscribeMode((m) => emitIfChanged(m));

  let observer = null;
  if (typeof MutationObserver === "function" && typeof document !== "undefined" && document.documentElement) {
    observer = new MutationObserver(() => emitIfChanged());
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  }

  const mql =
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia(DARK_QUERY)
      : null;
  const onMediaChange = () => emitIfChanged();
  if (mql) {
    if (typeof mql.addEventListener === "function") {
      mql.addEventListener("change", onMediaChange);
    } else if (typeof mql.addListener === "function") {
      mql.addListener(onMediaChange);
    }
  }

  const onVisibility = () => {
    if (typeof document !== "undefined" && document.hidden) return;
    emitIfChanged();
  };
  if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
    document.addEventListener("visibilitychange", onVisibility);
  }

  const onPageShow = () => emitIfChanged();
  if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
    window.addEventListener("pageshow", onPageShow);
  }

  return () => {
    unsubscribeMode();
    observer?.disconnect();
    if (mql) {
      if (typeof mql.removeEventListener === "function") {
        mql.removeEventListener("change", onMediaChange);
      } else if (typeof mql.removeListener === "function") {
        mql.removeListener(onMediaChange);
      }
    }
    if (typeof document !== "undefined" && typeof document.removeEventListener === "function") {
      document.removeEventListener("visibilitychange", onVisibility);
    }
    if (typeof window !== "undefined" && typeof window.removeEventListener === "function") {
      window.removeEventListener("pageshow", onPageShow);
    }
  };
}
