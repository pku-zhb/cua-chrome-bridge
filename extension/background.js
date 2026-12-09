const NATIVE_HOST = "com.cuachromebridge.host";
const IDLE_DETACH_MS = 25_000;
const KEEPALIVE_ALARM = "cua-chrome-bridge-keepalive";
const DEFAULT_GROUP_TITLE = "CUA";
const GROUP_COLORS = ["blue", "purple", "cyan", "green", "orange", "pink", "yellow", "red"];

let port = null;
let reconnectTimer = null;
let snapshotSeq = 0;

// tabId -> { attached: boolean, timer: number|null, lastSnapId: number, refs: Map<string, object>, dialog: object|null }
const tabState = new Map();
// sessionKey -> { groupId: number, color: string }
const sessionGroups = new Map();
let nextColorIdx = 0;

function getState(tabId) {
  let st = tabState.get(tabId);
  if (!st) {
    st = { attached: false, timer: null, lastSnapId: 0, refs: new Map(), dialog: null };
    tabState.set(tabId, st);
  }
  return st;
}

function scheduleDetach(tabId) {
  const st = getState(tabId);
  if (st.timer) clearTimeout(st.timer);
  st.timer = setTimeout(() => {
    detachTab(tabId).catch(() => {});
  }, IDLE_DETACH_MS);
}

async function attachTab(tabId) {
  const st = getState(tabId);
  if (st.attached) {
    scheduleDetach(tabId);
    return;
  }
  try {
    await chrome.debugger.attach({ tabId }, "1.3");
  } catch (err) {
    const msg = String(err?.message || err);
    if (!msg.includes("Another debugger is already attached")) {
      throw err;
    }
  }
  st.attached = true;
  await cdp(tabId, "Page.enable").catch(() => {});
  await cdp(tabId, "Runtime.enable").catch(() => {});
  scheduleDetach(tabId);
}

async function detachTab(tabId) {
  const st = tabState.get(tabId);
  if (!st) return;
  if (st.timer) {
    clearTimeout(st.timer);
    st.timer = null;
  }
  if (!st.attached) return;
  st.attached = false;
  st.dialog = null;
  try {
    await chrome.debugger.detach({ tabId });
  } catch {}
}

async function detachAll() {
  for (const tabId of Array.from(tabState.keys())) {
    await detachTab(tabId);
  }
}

async function withTempCdp(tabId, fn) {
  const wasAttached = Boolean(tabState.get(tabId)?.attached);
  await attachTab(tabId);
  try {
    return await fn();
  } finally {
    if (!wasAttached) {
      await detachTab(tabId);
    }
  }
}

async function cdp(tabId, method, params = {}) {
  scheduleDetach(tabId);
  return chrome.debugger.sendCommand({ tabId }, method, params);
}

chrome.debugger.onEvent.addListener((source, method, params) => {
  const tabId = source.tabId;
  if (!tabId) return;
  const st = getState(tabId);
  if (method === "Page.javascriptDialogOpening") {
    st.dialog = {
      dialog_id: `dlg_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`,
      type: params.type,
      message: params.message,
      default_prompt: params.defaultPrompt || "",
      url: params.url || "",
    };
  } else if (method === "Page.javascriptDialogClosed") {
    st.dialog = null;
  }
});

chrome.debugger.onDetach.addListener((source) => {
  if (source.tabId && tabState.has(source.tabId)) {
    const st = tabState.get(source.tabId);
    st.attached = false;
    st.dialog = null;
    if (st.timer) {
      clearTimeout(st.timer);
      st.timer = null;
    }
  }
});

chrome.tabs.onRemoved.addListener((tabId) => {
  const st = tabState.get(tabId);
  if (st?.timer) clearTimeout(st.timer);
  tabState.delete(tabId);
});

async function ungroupSession(key) {
  const entry = sessionGroups.get(key);
  if (!entry) return;
  const gid = entry.groupId;
  sessionGroups.delete(key);
  try {
    const tabs = await chrome.tabs.query({ groupId: gid });
    const ids = tabs.map((t) => t.id).filter((id) => typeof id === "number");
    if (ids.length > 0) {
      await chrome.tabs.ungroup(ids);
    }
  } catch {}
}

async function ungroupAll(sessionName) {
  if (typeof sessionName === "string" && sessionName.trim()) {
    await ungroupSession(sessionName.trim().slice(0, 24).toLowerCase());
    return;
  }
  for (const key of Array.from(sessionGroups.keys())) {
    await ungroupSession(key);
  }
}

async function ensureSessionGroup(tabId, windowId, sessionName) {
  try {
    const title =
      typeof sessionName === "string" && sessionName.trim()
        ? sessionName.trim().slice(0, 24)
        : DEFAULT_GROUP_TITLE;
    const key = title.toLowerCase();
    const existing = sessionGroups.get(key);
    if (existing) {
      const grp = await chrome.tabGroups.get(existing.groupId).catch(() => null);
      if (grp && grp.windowId === windowId) {
        await chrome.tabs.group({ groupId: existing.groupId, tabIds: [tabId] });
        return existing.groupId;
      }
    }
    const color = existing?.color || GROUP_COLORS[nextColorIdx++ % GROUP_COLORS.length];
    const gid = await chrome.tabs.group({ tabIds: [tabId] });
    sessionGroups.set(key, { groupId: gid, color });
    await chrome.tabGroups.update(gid, { title, color });
    return gid;
  } catch {
    return null;
  }
}

if (chrome.tabGroups?.onRemoved) {
  chrome.tabGroups.onRemoved.addListener((group) => {
    for (const [k, v] of sessionGroups.entries()) {
      if (v.groupId === group.id) sessionGroups.delete(k);
    }
  });
}

function parseTabId(raw) {
  if (typeof raw === "number") return raw;
  if (typeof raw === "string") {
    const m = /^tab[_-](\d+)$/.exec(raw.trim());
    if (m) return Number(m[1]);
    if (/^\d+$/.test(raw.trim())) return Number(raw.trim());
  }
  return null;
}

function fmtTab(t) {
  return {
    tab_id: `tab_${t.id}`,
    raw_tab_id: t.id,
    window_id: t.windowId,
    index: t.index,
    active: Boolean(t.active),
    url: t.url || "",
    title: t.title || "",
    status: t.status || "",
    group_id: t.groupId ?? -1,
  };
}

function waitForTabComplete(tabId, timeoutMs = 15_000) {
  return new Promise((resolve) => {
    let done = false;
    const finish = (status) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      chrome.tabs.onUpdated.removeListener(onUpdated);
      resolve(status);
    };
    const onUpdated = (id, info) => {
      if (id === tabId && info.status === "complete") {
        finish("complete");
      }
    };
    const timer = setTimeout(() => finish("timeout"), timeoutMs);
    chrome.tabs.onUpdated.addListener(onUpdated);
    chrome.tabs
      .get(tabId)
      .then((t) => {
        if (t.status === "complete") finish("complete");
      })
      .catch(() => finish("error"));
  });
}

async function resolveTab(args) {
  let tab = null;
  const tid = parseTabId(args.tab_id);
  if (tid !== null) {
    tab = await chrome.tabs.get(tid);
  } else {
    const tabs = await chrome.tabs.query({ active: true, lastFocusedWindow: true });
    if (tabs.length > 0) tab = tabs[0];
    else {
      const all = await chrome.tabs.query({});
      if (all.length > 0) tab = all[0];
    }
  }
  if (!tab) throw new Error("No open Chrome tab found");
  return tab;
}

// Execute a function via chrome.scripting.executeScript (no chrome.debugger banner).
async function execScript(tabId, func, args = [], world = "ISOLATED") {
  const results = await chrome.scripting.executeScript({
    target: { tabId },
    world,
    func,
    args,
  });
  const first = results?.[0];
  if (!first) throw new Error("chrome.scripting.executeScript returned no result");
  if (first.error) {
    throw new Error(String(first.error.message || first.error));
  }
  return first.result;
}

async function evalInTabCdp(tabId, expression) {
  return withTempCdp(tabId, async () => {
    const res = await cdp(tabId, "Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
      userGesture: true,
    });
    if (res.exceptionDetails) {
      const desc =
        res.exceptionDetails.exception?.description ||
        res.exceptionDetails.text ||
        "JavaScript evaluation error";
      throw new Error(desc);
    }
    return res.result?.value;
  });
}

async function evalInTab(tabId, expression, opts = {}) {
  if (opts.use_cdp) {
    return evalInTabCdp(tabId, expression);
  }
  const outcome = await execScript(
    tabId,
    async (expr) => {
      try {
        const val = await (0, eval)(expr);
        return { ok: true, value: val };
      } catch (err) {
        const msg = String(err?.message || err);
        const isCsp =
          err?.name === "EvalError" ||
          /unsafe-eval|Content Security Policy/i.test(msg);
        return { ok: false, isCsp, error: msg };
      }
    },
    [expression],
    "MAIN"
  );
  if (outcome?.ok) {
    return outcome.value;
  }
  if (outcome?.isCsp && opts.cdp_fallback !== false) {
    return evalInTabCdp(tabId, expression);
  }
  throw new Error(outcome?.error || "JavaScript evaluation error");
}

async function snapshotTab(tabId, opts = {}) {
  const maxElements = Number(opts.max_elements || opts.max_nodes || 200);
  const maxTextChars = Number(opts.max_text_chars || 12000);
  const snapId = ++snapshotSeq;
  const st = getState(tabId);

  const snap = await execScript(
    tabId,
    (id, limit, textLimit) => {
      const INTERACTIVE =
        'a[href],button,input,textarea,select,summary,[role="button"],[role="link"],[role="textbox"],[role="checkbox"],[role="radio"],[role="tab"],[role="menuitem"],[role="option"],[role="combobox"],[contenteditable="true"],[tabindex]:not([tabindex="-1"])';
      const els = Array.from(document.querySelectorAll(INTERACTIVE));
      const items = [];
      for (let i = 0; i < els.length && items.length < limit; i++) {
        const el = els[i];
        const rect = el.getBoundingClientRect();
        const style = window.getComputedStyle(el);
        if (style.display === "none" || style.visibility === "hidden" || style.opacity === "0") {
          continue;
        }
        if (rect.width <= 0 || rect.height <= 0) continue;
        const idx = items.length + 1;
        const ref = `p${id}:${idx}`;
        el.setAttribute("data-cua-ref", ref);
        const tag = el.tagName.toLowerCase();
        const role =
          el.getAttribute("role") ||
          (tag === "a" ? "link" : tag === "button" ? "button" : tag === "input" ? el.type || "textbox" : tag);
        const text = (
          el.innerText ||
          el.getAttribute("aria-label") ||
          el.getAttribute("placeholder") ||
          el.getAttribute("title") ||
          el.value ||
          ""
        )
          .replace(/\s+/g, " ")
          .trim()
          .slice(0, 120);
        const item = {
          ref,
          tag,
          role,
          name: text,
          x: Math.round(rect.left + rect.width / 2),
          y: Math.round(rect.top + rect.height / 2),
          bounds: {
            x: Math.round(rect.left),
            y: Math.round(rect.top),
            width: Math.round(rect.width),
            height: Math.round(rect.height),
          },
        };
        if (tag === "a" && el.href) item.href = el.href;
        if ("value" in el && typeof el.value === "string" && el.value && tag !== "button") {
          item.value = el.value.slice(0, 120);
        }
        if (el.disabled) item.disabled = true;
        if (el.checked) item.checked = true;
        items.push(item);
      }
      const bodyText = (document.body ? document.body.innerText : "")
        .replace(/\n{3,}/g, "\n\n")
        .trim()
        .slice(0, textLimit);
      return {
        url: location.href,
        title: document.title,
        ready_state: document.readyState,
        viewport: {
          width: window.innerWidth,
          height: window.innerHeight,
          scroll_x: window.scrollX,
          scroll_y: window.scrollY,
        },
        elements: items,
        text: bodyText,
      };
    },
    [snapId, maxElements, maxTextChars],
    "ISOLATED"
  );

  st.lastSnapId = snapId;
  st.refs = new Map();
  for (const el of snap.elements || []) {
    st.refs.set(el.ref, el);
  }
  return { snapId, ...snap };
}

async function resolvePoint(tabId, args) {
  if (typeof args.x === "number" && typeof args.y === "number") {
    return { x: args.x, y: args.y };
  }
  if (!args.ref) throw new Error("Either ref or (x, y) is required");
  const pt = await execScript(
    tabId,
    (ref) => {
      const el = document.querySelector(`[data-cua-ref="${CSS.escape(ref)}"]`);
      if (!el) return null;
      el.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
      const r = el.getBoundingClientRect();
      return {
        x: Math.round(r.left + r.width / 2),
        y: Math.round(r.top + r.height / 2),
        tag: el.tagName.toLowerCase(),
      };
    },
    [String(args.ref)],
    "ISOLATED"
  );
  if (!pt) throw new Error(`Element ref not found (take a fresh get_browser_state snapshot): ${args.ref}`);
  return pt;
}

async function domClick(tabId, args) {
  const ref = args.ref ? String(args.ref) : null;
  const x = typeof args.x === "number" ? args.x : null;
  const y = typeof args.y === "number" ? args.y : null;
  const button = args.button || "left";
  const clickCount = Number(args.click_count || 1);
  if (!ref && (x === null || y === null)) {
    throw new Error("Either ref or (x, y) is required");
  }
  const res = await execScript(
    tabId,
    (targetRef, px, py, btn, count) => {
      let el = null;
      if (targetRef) {
        el = document.querySelector(`[data-cua-ref="${CSS.escape(targetRef)}"]`);
        if (!el) return { error: `Element ref not found (take a fresh get_browser_state snapshot): ${targetRef}` };
        el.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
      } else {
        el = document.elementFromPoint(px, py);
        if (!el) return { error: `No element at (${px}, ${py})` };
      }
      const r = el.getBoundingClientRect();
      const cx = targetRef ? Math.round(r.left + r.width / 2) : px;
      const cy = targetRef ? Math.round(r.top + r.height / 2) : py;
      const buttonCode = btn === "right" ? 2 : btn === "middle" ? 1 : 0;
      const evInit = { bubbles: true, cancelable: true, view: window, clientX: cx, clientY: cy, button: buttonCode };
      if (typeof el.focus === "function") el.focus({ preventScroll: true });
      el.dispatchEvent(new PointerEvent("pointerdown", { ...evInit, pointerId: 1, isPrimary: true }));
      el.dispatchEvent(new MouseEvent("mousedown", evInit));
      el.dispatchEvent(new PointerEvent("pointerup", { ...evInit, pointerId: 1, isPrimary: true }));
      el.dispatchEvent(new MouseEvent("mouseup", evInit));
      const fireClick = () => {
        if (typeof el.click === "function") el.click();
        else el.dispatchEvent(new MouseEvent("click", evInit));
      };
      if (btn === "right") {
        el.dispatchEvent(new MouseEvent("contextmenu", evInit));
      } else if (count >= 2) {
        fireClick();
        fireClick();
        el.dispatchEvent(new MouseEvent("dblclick", { ...evInit, detail: 2 }));
      } else {
        fireClick();
      }
      return { x: cx, y: cy, tag: el.tagName.toLowerCase() };
    },
    [ref, x, y, button, clickCount],
    "ISOLATED"
  );
  if (res?.error) throw new Error(res.error);
  return res;
}

async function domType(tabId, args) {
  const ref = args.ref ? String(args.ref) : null;
  const text = String(args.text ?? "");
  const clear = Boolean(args.clear || args.replace);
  const submit = Boolean(args.submit);
  const res = await execScript(
    tabId,
    (targetRef, str, doClear, doSubmit) => {
      let el = targetRef
        ? document.querySelector(`[data-cua-ref="${CSS.escape(targetRef)}"]`)
        : document.activeElement;
      if (!el || el === document.body) {
        return { error: targetRef ? `Element ref not found: ${targetRef}` : "No focused editable element" };
      }
      el.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
      if (typeof el.focus === "function") el.focus({ preventScroll: true });

      const tag = el.tagName.toLowerCase();
      if (tag === "input" || tag === "textarea") {
        const proto = tag === "textarea" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
        const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set;
        const nextVal = doClear ? str : `${el.value ?? ""}${str}`;
        if (setter) {
          setter.call(el, nextVal);
        } else {
          el.value = nextVal;
        }
        el.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: str }));
        el.dispatchEvent(new Event("change", { bubbles: true }));
      } else if (el.isContentEditable) {
        if (doClear) el.textContent = "";
        if (str) {
          document.execCommand("insertText", false, str);
        }
        el.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: str }));
      } else {
        return { error: `Target <${tag}> is not editable` };
      }

      if (doSubmit) {
        const ke = { bubbles: true, cancelable: true, key: "Enter", code: "Enter", keyCode: 13, which: 13 };
        el.dispatchEvent(new KeyboardEvent("keydown", ke));
        el.dispatchEvent(new KeyboardEvent("keypress", ke));
        el.dispatchEvent(new KeyboardEvent("keyup", ke));
        if (el.form && typeof el.form.requestSubmit === "function") {
          el.form.requestSubmit();
        }
      }
      return { ok: true, typed_length: str.length, submitted: doSubmit };
    },
    [ref, text, clear, submit],
    "ISOLATED"
  );
  if (res?.error) throw new Error(res.error);
  return res;
}

async function dispatchClick(tabId, x, y, button = "left", clickCount = 1) {
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mouseMoved", x, y });
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mousePressed", x, y, button, clickCount });
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mouseReleased", x, y, button, clickCount });
}

async function captureScreenshot(tab, opts = {}) {
  const format = opts.format === "jpeg" ? "jpeg" : "png";
  const quality = Number(opts.quality || 80);

  // Use banner-free captureVisibleTab when the target tab is active and viewport-only.
  if (!opts.full_page && !opts.use_cdp && tab.active) {
    try {
      const capOpts = format === "jpeg" ? { format, quality } : { format };
      const dataUrl = await chrome.tabs.captureVisibleTab(tab.windowId, capOpts);
      const comma = dataUrl.indexOf(",");
      if (comma > 0) {
        return { format, data_b64: dataUrl.slice(comma + 1), method: "captureVisibleTab" };
      }
    } catch {}
  }

  return withTempCdp(tab.id, async () => {
    const params = {
      format,
      fromSurface: true,
      optimizeForSpeed: true,
    };
    if (format === "jpeg") params.quality = quality;
    if (opts.full_page) params.captureBeyondViewport = true;
    const res = await cdp(tab.id, "Page.captureScreenshot", params);
    if (!res?.data) throw new Error("Page.captureScreenshot returned empty data");
    return { format, data_b64: res.data, method: "cdp" };
  });
}

async function handleCommand(req) {
  const { tool, args = {} } = req;

  switch (tool) {
    case "ping":
    case "status": {
      const tabs = await chrome.tabs.query({});
      const attachedTabs = Array.from(tabState.entries())
        .filter(([, st]) => st.attached)
        .map(([id]) => `tab_${id}`);
      return {
        ok: true,
        extension: "cua-chrome-bridge",
        version: chrome.runtime.getManifest().version,
        tab_count: tabs.length,
        attached_tabs: attachedTabs,
      };
    }

    case "browser_prepare": {
      let created = null;
      if (args.new_tab || args.url) {
        const url = args.url || "about:blank";
        const tab = await chrome.tabs.create({ url, active: false });
        await ensureSessionGroup(tab.id, tab.windowId, args.session);
        if (args.url) await waitForTabComplete(tab.id, Number(args.timeout_ms || 15_000));
        created = fmtTab(await chrome.tabs.get(tab.id));
      }
      const tabs = (await chrome.tabs.query({})).map(fmtTab);
      return {
        ok: true,
        mode: "plugin_extension",
        target_id: "ext_chrome_default",
        created_tab: created,
        tabs,
      };
    }

    case "get_browser_state": {
      if (!args.tab_id) {
        const tabs = (await chrome.tabs.query({})).map(fmtTab);
        return {
          ok: true,
          mode: "plugin_extension",
          target_id: "ext_chrome_default",
          tabs,
        };
      }
      const tab = await resolveTab(args);
      const snap = await snapshotTab(tab.id, args);
      const out = {
        ok: true,
        mode: "plugin_extension",
        target_id: "ext_chrome_default",
        tab_id: `tab_${tab.id}`,
        snapshot_id: `p${snap.snapId}`,
        ...snap,
      };
      if (args.include_screenshot) {
        const shot = await captureScreenshot(tab, args);
        out.screenshot_format = shot.format;
        out.screenshot_b64 = shot.data_b64;
      }
      return out;
    }

    case "browser_navigate": {
      const url = args.url;
      if (!url || !/^(https?:|about:)/i.test(url)) {
        throw new Error("url must start with http://, https://, or about:");
      }
      let tab;
      if (args.new_tab || !args.tab_id) {
        tab = await chrome.tabs.create({ url, active: false });
        await ensureSessionGroup(tab.id, tab.windowId, args.session);
      } else {
        tab = await resolveTab(args);
        await chrome.tabs.update(tab.id, { url });
      }
      const waitStatus = await waitForTabComplete(tab.id, Number(args.timeout_ms || 15_000));
      const updated = await chrome.tabs.get(tab.id);
      return {
        ok: true,
        mode: "plugin_extension",
        target_id: "ext_chrome_default",
        wait_status: waitStatus,
        tab: fmtTab(updated),
      };
    }

    case "browser_click": {
      const tab = await resolveTab(args);
      if (args.use_cdp) {
        const pt = await withTempCdp(tab.id, async () => {
          const p = await resolvePoint(tab.id, args);
          await dispatchClick(tab.id, p.x, p.y, args.button || "left", Number(args.click_count || 1));
          return p;
        });
        return { ok: true, tab_id: `tab_${tab.id}`, clicked: pt };
      }
      const clicked = await domClick(tab.id, args);
      return { ok: true, tab_id: `tab_${tab.id}`, clicked };
    }

    case "browser_type": {
      const tab = await resolveTab(args);
      if (args.use_cdp) {
        const text = String(args.text ?? "");
        await withTempCdp(tab.id, async () => {
          if (args.ref) {
            const pt = await resolvePoint(tab.id, args);
            await dispatchClick(tab.id, pt.x, pt.y, "left", 1);
            if (args.clear || args.replace) {
              await execScript(
                tab.id,
                (ref) => {
                  const el = document.querySelector(`[data-cua-ref="${CSS.escape(ref)}"]`);
                  if (el && "value" in el) {
                    el.value = "";
                    el.dispatchEvent(new Event("input", { bubbles: true }));
                  }
                },
                [String(args.ref)],
                "ISOLATED"
              );
            }
          }
          if (text) {
            await cdp(tab.id, "Input.insertText", { text });
          }
          if (args.submit) {
            const keyEv = { key: "Enter", code: "Enter", windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 };
            await cdp(tab.id, "Input.dispatchKeyEvent", { type: "keyDown", ...keyEv });
            await cdp(tab.id, "Input.dispatchKeyEvent", { type: "keyUp", ...keyEv });
          }
        });
        return { ok: true, tab_id: `tab_${tab.id}`, typed_length: text.length, submitted: Boolean(args.submit) };
      }
      const res = await domType(tab.id, args);
      return { ok: true, tab_id: `tab_${tab.id}`, typed_length: res.typed_length, submitted: res.submitted };
    }

    case "browser_pointer": {
      const tab = await resolveTab(args);
      const action = args.action || "hover";

      if (!args.use_cdp && action === "scroll") {
        const dx = Number(args.delta_x || 0);
        const dy = Number(args.delta_y || 400);
        const pt =
          args.ref || (typeof args.x === "number" && typeof args.y === "number")
            ? await resolvePoint(tab.id, args)
            : { x: 200, y: 200 };
        await execScript(
          tab.id,
          (px, py, deltaX, deltaY) => {
            const el = document.elementFromPoint(px, py);
            let cur = el;
            while (cur && cur !== document.body && cur !== document.documentElement) {
              const st = window.getComputedStyle(cur);
              if (/(auto|scroll)/.test(st.overflowY) && cur.scrollHeight > cur.clientHeight) {
                cur.scrollBy(deltaX, deltaY);
                return;
              }
              cur = cur.parentElement;
            }
            window.scrollBy(deltaX, deltaY);
          },
          [pt.x, pt.y, dx, dy],
          "ISOLATED"
        );
        return { ok: true, tab_id: `tab_${tab.id}`, action, point: pt };
      }

      if (!args.use_cdp && action === "hover") {
        const pt =
          args.ref || (typeof args.x === "number" && typeof args.y === "number")
            ? await resolvePoint(tab.id, args)
            : { x: 200, y: 200 };
        await execScript(
          tab.id,
          (px, py) => {
            const el = document.elementFromPoint(px, py);
            if (el) {
              const evInit = { bubbles: true, cancelable: true, view: window, clientX: px, clientY: py };
              el.dispatchEvent(new PointerEvent("pointermove", { ...evInit, pointerId: 1, isPrimary: true }));
              el.dispatchEvent(new MouseEvent("mouseover", evInit));
              el.dispatchEvent(new MouseEvent("mouseenter", { ...evInit, bubbles: false }));
              el.dispatchEvent(new MouseEvent("mousemove", evInit));
            }
          },
          [pt.x, pt.y],
          "ISOLATED"
        );
        return { ok: true, tab_id: `tab_${tab.id}`, action, point: pt };
      }

      if (!args.use_cdp && (action === "right_click" || action === "double_click")) {
        const clicked = await domClick(tab.id, {
          ...args,
          button: action === "right_click" ? "right" : "left",
          click_count: action === "double_click" ? 2 : 1,
        });
        return { ok: true, tab_id: `tab_${tab.id}`, action, point: clicked };
      }

      const pt = await withTempCdp(tab.id, async () => {
        const p =
          args.ref || (typeof args.x === "number" && typeof args.y === "number")
            ? await resolvePoint(tab.id, args)
            : { x: 200, y: 200 };
        if (action === "hover") {
          await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: p.x, y: p.y });
        } else if (action === "right_click") {
          await dispatchClick(tab.id, p.x, p.y, "right", 1);
        } else if (action === "double_click") {
          await dispatchClick(tab.id, p.x, p.y, "left", 2);
        } else if (action === "scroll") {
          await cdp(tab.id, "Input.dispatchMouseEvent", {
            type: "mouseWheel",
            x: p.x,
            y: p.y,
            deltaX: Number(args.delta_x || 0),
            deltaY: Number(args.delta_y || 400),
          });
        } else if (action === "drag") {
          const toX = Number(args.to_x ?? p.x);
          const toY = Number(args.to_y ?? p.y);
          await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: p.x, y: p.y });
          await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mousePressed", x: p.x, y: p.y, button: "left", clickCount: 1 });
          await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: toX, y: toY, button: "left" });
          await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseReleased", x: toX, y: toY, button: "left", clickCount: 1 });
        } else {
          throw new Error(`Unsupported pointer action: ${action}`);
        }
        return p;
      });
      return { ok: true, tab_id: `tab_${tab.id}`, action, point: pt };
    }

    case "browser_select": {
      const tab = await resolveTab(args);
      if (!args.ref) throw new Error("ref is required");
      const wantVal = args.value !== undefined ? String(args.value) : null;
      const wantLbl = args.label !== undefined ? String(args.label) : null;
      const res = await execScript(
        tab.id,
        (ref, val, lbl) => {
          const el = document.querySelector(`[data-cua-ref="${CSS.escape(ref)}"]`);
          if (!el || el.tagName.toLowerCase() !== "select") {
            return { error: "Target is not a <select>" };
          }
          const opts = Array.from(el.options).filter((o) => !o.disabled);
          const matched = opts.filter(
            (o) => (val !== null && o.value === val) || (lbl !== null && o.text.trim() === lbl)
          );
          if (matched.length !== 1) {
            return { error: `Expected 1 matching option, found ${matched.length}` };
          }
          const setter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")?.set;
          if (setter) {
            setter.call(el, matched[0].value);
          } else {
            el.value = matched[0].value;
          }
          el.dispatchEvent(new Event("input", { bubbles: true }));
          el.dispatchEvent(new Event("change", { bubbles: true }));
          return { value: matched[0].value, label: matched[0].text.trim() };
        },
        [String(args.ref), wantVal, wantLbl],
        "ISOLATED"
      );
      if (res?.error) throw new Error(res.error);
      return { ok: true, tab_id: `tab_${tab.id}`, selected: res };
    }

    case "browser_screenshot": {
      const tab = await resolveTab(args);
      const shot = await captureScreenshot(tab, args);
      return {
        ok: true,
        tab_id: `tab_${tab.id}`,
        format: shot.format,
        screenshot_b64: shot.data_b64,
      };
    }

    case "browser_eval": {
      const tab = await resolveTab(args);
      if (!args.expression) throw new Error("expression is required");
      const value = await evalInTab(tab.id, String(args.expression), args);
      return { ok: true, tab_id: `tab_${tab.id}`, value };
    }

    case "browser_dialog": {
      const tab = await resolveTab(args);
      await attachTab(tab.id);
      const st = getState(tab.id);
      const action = args.action || "inspect";
      if (action === "inspect") {
        return { ok: true, tab_id: `tab_${tab.id}`, dialog: st.dialog };
      }
      if (action === "accept" || action === "dismiss") {
        await cdp(tab.id, "Page.handleJavaScriptDialog", {
          accept: action === "accept",
          promptText: args.prompt_text ? String(args.prompt_text) : undefined,
        });
        st.dialog = null;
        return { ok: true, tab_id: `tab_${tab.id}`, resolved: action };
      }
      throw new Error(`Unsupported dialog action: ${action}`);
    }

    case "browser_download": {
      if (args.url) {
        const downloadId = await chrome.downloads.download({ url: String(args.url), saveAs: false });
        return { ok: true, download_id: downloadId };
      }
      const tab = await resolveTab(args);
      const triggered = args.use_cdp
        ? await withTempCdp(tab.id, async () => {
            const pt = await resolvePoint(tab.id, args);
            await dispatchClick(tab.id, pt.x, pt.y, "left", 1);
            return pt;
          })
        : await domClick(tab.id, args);
      return { ok: true, tab_id: `tab_${tab.id}`, triggered };
    }

    case "browser_close_tab": {
      const tab = await resolveTab(args);
      await detachTab(tab.id);
      await chrome.tabs.remove(tab.id);
      return { ok: true, closed_tab_id: `tab_${tab.id}` };
    }

    case "browser_detach": {
      if (args.tab_id) {
        const tid = parseTabId(args.tab_id);
        if (tid !== null) await detachTab(tid);
      } else {
        await detachAll();
      }
      await ungroupAll(args.session);
      return { ok: true };
    }

    case "browser_cookies": {
      if (!args.url && !args.domain) {
        throw new Error("browser_cookies requires url or domain");
      }
      const query = {};
      if (args.url) query.url = String(args.url);
      if (args.domain) query.domain = String(args.domain);
      if (args.name) query.name = String(args.name);
      const list = await chrome.cookies.getAll(query);
      return {
        ok: true,
        cookies: list.map((c) => ({
          name: c.name,
          value: c.value,
          domain: c.domain,
          path: c.path,
          httpOnly: c.httpOnly,
          secure: c.secure,
          expirationDate: c.expirationDate ?? null,
        })),
      };
    }

    default:
      throw new Error(`Unknown plugin tool: ${tool}`);
  }
}

function connectNative() {
  if (port) return;
  try {
    port = chrome.runtime.connectNative(NATIVE_HOST);
  } catch {
    scheduleReconnect();
    return;
  }

  port.onMessage.addListener(async (msg) => {
    if (!msg || !msg.id) return;
    try {
      const result = await handleCommand(msg);
      port?.postMessage({ id: msg.id, ok: true, result });
    } catch (err) {
      port?.postMessage({
        id: msg.id,
        ok: false,
        error: String(err?.message || err),
      });
    }
  });

  port.onDisconnect.addListener(() => {
    port = null;
    scheduleReconnect();
  });
}

function scheduleReconnect() {
  if (reconnectTimer) return;
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    connectNative();
  }, 3000);
}

chrome.runtime.onInstalled.addListener(() => {
  chrome.alarms.create(KEEPALIVE_ALARM, { periodInMinutes: 0.5 });
  connectNative();
});

chrome.runtime.onStartup.addListener(() => {
  chrome.alarms.create(KEEPALIVE_ALARM, { periodInMinutes: 0.5 });
  connectNative();
});

chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === KEEPALIVE_ALARM) {
    connectNative();
  }
});

connectNative();
