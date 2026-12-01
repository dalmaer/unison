import assert from "node:assert/strict";
import test from "node:test";
import {
  DARK_QUERY,
  MODES,
  applyMode,
  currentMode,
  getMode,
  isMode,
  resolveMode,
  subscribeMode,
  subscribeResolvedMode,
} from "./colorMode.js";

function createFakeBrowser({ dark = false, storageThrows = false, legacyMedia = false } = {}) {
  const storageMap = new Map();
  const winListeners = new Map();
  const docListeners = new Map();
  const mediaListeners = new Set();
  const observers = new Set();

  const add = (map, type, fn) => {
    if (!map.has(type)) map.set(type, new Set());
    map.get(type).add(fn);
  };
  const remove = (map, type, fn) => {
    map.get(type)?.delete(fn);
  };
  const dispatch = (map, type, event = {}) => {
    for (const fn of Array.from(map.get(type) ?? [])) fn(event);
  };

  const mql = {
    matches: dark,
    media: DARK_QUERY,
    ...(legacyMedia
      ? {
          addListener: (fn) => mediaListeners.add(fn),
          removeListener: (fn) => mediaListeners.delete(fn),
        }
      : {
          addEventListener: (type, fn) => {
            if (type === "change") mediaListeners.add(fn);
          },
          removeEventListener: (type, fn) => {
            if (type === "change") mediaListeners.delete(fn);
          },
        }),
  };

  const datasetTarget = {};
  const dataset = new Proxy(datasetTarget, {
    set(target, prop, value) {
      target[prop] = String(value);
      if (prop === "theme") {
        for (const obs of Array.from(observers)) obs.trigger();
      }
      return true;
    },
    deleteProperty(target, prop) {
      delete target[prop];
      if (prop === "theme") {
        for (const obs of Array.from(observers)) obs.trigger();
      }
      return true;
    },
  });

  const localStorage = {
    getItem(k) {
      if (storageThrows) throw new Error("SecurityError");
      return storageMap.has(k) ? storageMap.get(k) : null;
    },
    setItem(k, v) {
      if (storageThrows) throw new Error("SecurityError");
      storageMap.set(k, String(v));
    },
    removeItem(k) {
      if (storageThrows) throw new Error("SecurityError");
      storageMap.delete(k);
    },
    clear() {
      if (storageThrows) throw new Error("SecurityError");
      storageMap.clear();
    },
  };

  const fakeWindow = {
    localStorage,
    matchMedia: (q) => (q === DARK_QUERY ? mql : { matches: false, media: q }),
    addEventListener: (type, fn) => add(winListeners, type, fn),
    removeEventListener: (type, fn) => remove(winListeners, type, fn),
  };

  const fakeDocument = {
    hidden: false,
    documentElement: { dataset },
    addEventListener: (type, fn) => add(docListeners, type, fn),
    removeEventListener: (type, fn) => remove(docListeners, type, fn),
  };

  class FakeMutationObserver {
    constructor(cb) {
      this.cb = cb;
      this.active = false;
    }
    observe() {
      this.active = true;
      observers.add(this);
    }
    disconnect() {
      this.active = false;
      observers.delete(this);
    }
    trigger() {
      if (this.active) this.cb([], this);
    }
  }

  const prev = {
    window: globalThis.window,
    document: globalThis.document,
    MutationObserver: globalThis.MutationObserver,
  };
  globalThis.window = fakeWindow;
  globalThis.document = fakeDocument;
  globalThis.MutationObserver = FakeMutationObserver;

  return {
    mql,
    dataset,
    storageMap,
    mediaListeners,
    observers,
    winListeners,
    docListeners,
    setSystemDark(nextDark, { emit = true } = {}) {
      mql.matches = nextDark;
      if (emit) {
        for (const fn of Array.from(mediaListeners)) fn({ matches: nextDark, media: DARK_QUERY });
      }
    },
    dispatchStorage(event) {
      dispatch(winListeners, "storage", event);
    },
    dispatchVisibility(hidden) {
      fakeDocument.hidden = hidden;
      dispatch(docListeners, "visibilitychange", {});
    },
    dispatchPageShow() {
      dispatch(winListeners, "pageshow", {});
    },
    restore() {
      globalThis.window = prev.window;
      globalThis.document = prev.document;
      globalThis.MutationObserver = prev.MutationObserver;
    },
  };
}

test("isMode, getMode, currentMode, and applyMode handle storage and restricted fallback", () => {
  const env = createFakeBrowser();
  try {
    assert.deepEqual(MODES, ["light", "dark", "auto"]);
    assert.equal(isMode("light"), true);
    assert.equal(isMode("dark"), true);
    assert.equal(isMode("auto"), true);
    assert.equal(isMode("sepia"), false);

    assert.equal(getMode(), "auto");
    assert.equal(currentMode(), "auto");

    applyMode("dark");
    assert.equal(env.dataset.theme, "dark");
    assert.equal(getMode(), "dark");
    assert.equal(currentMode(), "dark");

    // Invalid modes are ignored.
    applyMode("invalid");
    assert.equal(env.dataset.theme, "dark");
  } finally {
    env.restore();
  }

  const restricted = createFakeBrowser({ storageThrows: true });
  try {
    assert.equal(getMode(), "auto");
    assert.doesNotThrow(() => applyMode("dark"));
    assert.equal(restricted.dataset.theme, "dark");
    assert.equal(currentMode(), "dark");
    assert.equal(resolveMode(), "dark");
  } finally {
    restricted.restore();
  }
});

test("subscribeMode syncs in-tab applyMode, cross-tab storage, and storage clear", () => {
  const env = createFakeBrowser();
  try {
    const seen = [];
    const unsub = subscribeMode((m) => seen.push(m));

    applyMode("light");
    assert.deepEqual(seen, ["light"]);

    // Unrelated storage key is ignored.
    env.dispatchStorage({ key: "other.key", newValue: "dark" });
    assert.deepEqual(seen, ["light"]);

    // Cross-tab update for unison.theme applies and notifies.
    env.storageMap.set("unison.theme", "dark");
    env.dispatchStorage({ key: "unison.theme", newValue: "dark" });
    assert.equal(env.dataset.theme, "dark");
    assert.deepEqual(seen, ["light", "dark"]);

    // localStorage.clear() emits key === null and resets to default "auto".
    env.storageMap.clear();
    env.dispatchStorage({ key: null, newValue: null });
    assert.equal(env.dataset.theme, "auto");
    assert.deepEqual(seen, ["light", "dark", "auto"]);

    unsub();
    applyMode("light");
    assert.deepEqual(seen, ["light", "dark", "auto"]);
  } finally {
    env.restore();
  }
});

test("subscribeResolvedMode tracks live OS switches in auto and ignores them in explicit light/dark", () => {
  const env = createFakeBrowser({ dark: false });
  try {
    applyMode("auto");
    assert.equal(resolveMode(), "light");

    const seen = [];
    const unsub = subscribeResolvedMode((resolved) => seen.push(resolved));

    // OS switches light -> dark -> light in auto mode.
    env.setSystemDark(true);
    env.setSystemDark(false);
    assert.deepEqual(seen, ["dark", "light"]);
    assert.equal(env.dataset.theme, "auto");

    // Explicit dark ignores OS switches.
    applyMode("dark");
    env.setSystemDark(false);
    env.setSystemDark(true);
    env.setSystemDark(false);
    assert.deepEqual(seen, ["dark", "light", "dark"]);

    // Explicit light ignores OS switches.
    applyMode("light");
    env.setSystemDark(true);
    assert.deepEqual(seen, ["dark", "light", "dark", "light"]);

    // Direct <html data-theme> mutation back to auto resolves against current OS (dark).
    env.dataset.theme = "auto";
    assert.deepEqual(seen, ["dark", "light", "dark", "light", "dark"]);

    // Cleanup disconnects every listener.
    unsub();
    assert.equal(env.mediaListeners.size, 0);
    assert.equal(env.observers.size, 0);
    assert.equal(env.winListeners.get("storage")?.size ?? 0, 0);
    assert.equal(env.winListeners.get("pageshow")?.size ?? 0, 0);
    assert.equal(env.docListeners.get("visibilitychange")?.size ?? 0, 0);
  } finally {
    env.restore();
  }
});

test("subscribeResolvedMode recovers via visibilitychange/pageshow and supports legacy addListener", () => {
  const env = createFakeBrowser({ dark: false, legacyMedia: true });
  try {
    applyMode("auto");
    const seen = [];
    const unsub = subscribeResolvedMode((resolved) => seen.push(resolved));

    // Simulate OS flipping while asleep/backgrounded with a dropped media event.
    env.setSystemDark(true, { emit: false });
    env.dispatchVisibility(true); // hidden: no-op
    assert.deepEqual(seen, []);
    env.dispatchVisibility(false); // visible again: catches up
    assert.deepEqual(seen, ["dark"]);

    // Simulate another dropped event recovered on pageshow (bfcache restore).
    env.setSystemDark(false, { emit: false });
    env.dispatchPageShow();
    assert.deepEqual(seen, ["dark", "light"]);

    // Legacy addListener still works for live flips.
    env.setSystemDark(true, { emit: true });
    assert.deepEqual(seen, ["dark", "light", "dark"]);

    unsub();
    assert.equal(env.mediaListeners.size, 0);
  } finally {
    env.restore();
  }
});

test("subscribeResolvedMode stays consistent with explicit mode when localStorage throws", () => {
  const env = createFakeBrowser({ dark: false, storageThrows: true });
  try {
    applyMode("dark");
    const seen = [];
    const unsub = subscribeResolvedMode((resolved) => seen.push(resolved));

    // OS flip must not revert explicit in-memory dark mode to auto/light.
    env.setSystemDark(false);
    env.setSystemDark(true);
    env.setSystemDark(false);
    assert.deepEqual(seen, []);
    assert.equal(resolveMode(), "dark");

    unsub();
  } finally {
    env.restore();
  }
});
