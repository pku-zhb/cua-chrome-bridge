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
    const m = /^tab_(\d+)$/.exec(raw.trim());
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
  const tid = parseTabId(args.tab_id);
  if (tid !== null) {
    return chrome.tabs.get(tid);
  }
  const tabs = await chrome.tabs.query({ active: true, lastFocusedWindow: true });
  if (tabs.length > 0) return tabs[0];
  const all = await chrome.tabs.query({});
  if (all.length > 0) return all[0];
  throw new Error("No open Chrome tab found");
}

async function evalInTab(tabId, expression) {
  await attachTab(tabId);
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
}

async function snapshotTab(tabId, opts = {}) {
  const maxElements = Number(opts.max_elements || 200);
  const maxTextChars = Number(opts.max_text_chars || 12000);
  const snapId = ++snapshotSeq;
  const st = getState(tabId);

  const expr = `(() => {
    const INTERACTIVE = 'a[href],button,input,textarea,select,summary,[role="button"],[role="link"],[role="textbox"],[role="checkbox"],[role="radio"],[role="tab"],[role="menuitem"],[role="option"],[role="combobox"],[contenteditable="true"],[tabindex]:not([tabindex="-1"])';
    const els = Array.from(document.querySelectorAll(INTERACTIVE));
    const items = [];
    const limit = ${maxElements};
    for (let i = 0; i < els.length && items.length < limit; i++) {
      const el = els[i];
      const rect = el.getBoundingClientRect();
      const style = window.getComputedStyle(el);
      if (style.display === 'none' || style.visibility === 'hidden' || style.opacity === '0') continue;
      if (rect.width <= 0 || rect.height <= 0) continue;
      const idx = items.length + 1;
      const ref = 'p${snapId}:' + idx;
      el.setAttribute('data-cua-ref', ref);
      const tag = el.tagName.toLowerCase();
      const role = el.getAttribute('role') || (tag === 'a' ? 'link' : tag === 'button' ? 'button' : tag === 'input' ? (el.type || 'textbox') : tag);
      const text = (el.innerText || el.getAttribute('aria-label') || el.getAttribute('placeholder') || el.getAttribute('title') || el.value || '').replace(/\\s+/g, ' ').trim().slice(0, 120);
      const item = {
        ref,
        tag,
        role,
        name: text,
        x: Math.round(rect.left + rect.width / 2),
        y: Math.round(rect.top + rect.height / 2),
        bounds: { x: Math.round(rect.left), y: Math.round(rect.top), width: Math.round(rect.width), height: Math.round(rect.height) },
      };
      if (tag === 'a' && el.href) item.href = el.href;
      if ('value' in el && typeof el.value === 'string' && el.value && tag !== 'button') item.value = el.value.slice(0, 120);
      if (el.disabled) item.disabled = true;
      if (el.checked) item.checked = true;
      items.push(item);
    }
    const bodyText = (document.body ? document.body.innerText : '').replace(/\\n{3,}/g, '\\n\\n').trim().slice(0, ${maxTextChars});
    return {
      url: location.href,
      title: document.title,
      ready_state: document.readyState,
      viewport: { width: window.innerWidth, height: window.innerHeight, scroll_x: window.scrollX, scroll_y: window.scrollY },
      elements: items,
      text: bodyText,
    };
  })()`;

  const snap = await evalInTab(tabId, expr);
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
  const refEsc = JSON.stringify(String(args.ref));
  const pt = await evalInTab(
    tabId,
    `(() => {
      const el = document.querySelector('[data-cua-ref=' + ${refEsc} + ']');
      if (!el) return null;
      el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
      const r = el.getBoundingClientRect();
      return { x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2), tag: el.tagName.toLowerCase() };
    })()`
  );
  if (!pt) throw new Error(`Element ref not found (take a fresh get_browser_state snapshot): ${args.ref}`);
  return pt;
}

async function dispatchClick(tabId, x, y, button = "left", clickCount = 1) {
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mouseMoved", x, y });
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mousePressed", x, y, button, clickCount });
  await cdp(tabId, "Input.dispatchMouseEvent", { type: "mouseReleased", x, y, button, clickCount });
}

async function captureScreenshot(tabId, opts = {}) {
  await attachTab(tabId);
  const format = opts.format === "jpeg" ? "jpeg" : "png";
  const params = {
    format,
    fromSurface: true,
    optimizeForSpeed: true,
  };
  if (format === "jpeg") params.quality = Number(opts.quality || 80);
  if (opts.full_page) params.captureBeyondViewport = true;
  const res = await cdp(tabId, "Page.captureScreenshot", params);
  if (!res?.data) throw new Error("Page.captureScreenshot returned empty data");
  return { format, data_b64: res.data };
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
        const shot = await captureScreenshot(tab.id, args);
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
      await attachTab(tab.id);
      const pt = await resolvePoint(tab.id, args);
      const button = args.button || "left";
      const clickCount = Number(args.click_count || 1);
      await dispatchClick(tab.id, pt.x, pt.y, button, clickCount);
      return { ok: true, tab_id: `tab_${tab.id}`, clicked: pt };
    }

    case "browser_type": {
      const tab = await resolveTab(args);
      await attachTab(tab.id);
      if (args.ref) {
        const pt = await resolvePoint(tab.id, args);
        await dispatchClick(tab.id, pt.x, pt.y, "left", 1);
        if (args.clear) {
          const refEsc = JSON.stringify(String(args.ref));
          await evalInTab(
            tab.id,
            `(() => {
              const el = document.querySelector('[data-cua-ref=' + ${refEsc} + ']');
              if (el && 'value' in el) {
                el.value = '';
                el.dispatchEvent(new Event('input', { bubbles: true }));
              }
            })()`
          );
        }
      }
      const text = String(args.text ?? "");
      if (text) {
        await cdp(tab.id, "Input.insertText", { text });
      }
      if (args.submit) {
        await cdp(tab.id, "Input.dispatchKeyEvent", {
          type: "keyDown",
          key: "Enter",
          code: "Enter",
          windowsVirtualKeyCode: 13,
          nativeVirtualKeyCode: 13,
        });
        await cdp(tab.id, "Input.dispatchKeyEvent", {
          type: "keyUp",
          key: "Enter",
          code: "Enter",
          windowsVirtualKeyCode: 13,
          nativeVirtualKeyCode: 13,
        });
      }
      return { ok: true, tab_id: `tab_${tab.id}`, typed_length: text.length, submitted: Boolean(args.submit) };
    }

    case "browser_pointer": {
      const tab = await resolveTab(args);
      await attachTab(tab.id);
      const action = args.action || "hover";
      const pt =
        args.ref || (typeof args.x === "number" && typeof args.y === "number")
          ? await resolvePoint(tab.id, args)
          : { x: 200, y: 200 };
      if (action === "hover") {
        await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: pt.x, y: pt.y });
      } else if (action === "right_click") {
        await dispatchClick(tab.id, pt.x, pt.y, "right", 1);
      } else if (action === "double_click") {
        await dispatchClick(tab.id, pt.x, pt.y, "left", 2);
      } else if (action === "scroll") {
        await cdp(tab.id, "Input.dispatchMouseEvent", {
          type: "mouseWheel",
          x: pt.x,
          y: pt.y,
          deltaX: Number(args.delta_x || 0),
          deltaY: Number(args.delta_y || 400),
        });
      } else if (action === "drag") {
        const toX = Number(args.to_x ?? pt.x);
        const toY = Number(args.to_y ?? pt.y);
        await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: pt.x, y: pt.y });
        await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mousePressed", x: pt.x, y: pt.y, button: "left", clickCount: 1 });
        await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseMoved", x: toX, y: toY, button: "left" });
        await cdp(tab.id, "Input.dispatchMouseEvent", { type: "mouseReleased", x: toX, y: toY, button: "left", clickCount: 1 });
      } else {
        throw new Error(`Unsupported pointer action: ${action}`);
      }
      return { ok: true, tab_id: `tab_${tab.id}`, action, point: pt };
    }

    case "browser_select": {
      const tab = await resolveTab(args);
      if (!args.ref) throw new Error("ref is required");
      const refEsc = JSON.stringify(String(args.ref));
      const valEsc = args.value !== undefined ? JSON.stringify(String(args.value)) : "null";
      const lblEsc = args.label !== undefined ? JSON.stringify(String(args.label)) : "null";
      const res = await evalInTab(
        tab.id,
        `(() => {
          const el = document.querySelector('[data-cua-ref=' + ${refEsc} + ']');
          if (!el || el.tagName.toLowerCase() !== 'select') throw new Error('Target is not a <select>');
          const wantVal = ${valEsc};
          const wantLbl = ${lblEsc};
          const opts = Array.from(el.options).filter(o => !o.disabled);
          const matched = opts.filter(o => (wantVal !== null && o.value === wantVal) || (wantLbl !== null && o.text.trim() === wantLbl));
          if (matched.length !== 1) throw new Error('Expected 1 matching option, found ' + matched.length);
          el.value = matched[0].value;
          el.dispatchEvent(new Event('input', { bubbles: true }));
          el.dispatchEvent(new Event('change', { bubbles: true }));
          return { value: matched[0].value, label: matched[0].text.trim() };
        })()`
      );
      return { ok: true, tab_id: `tab_${tab.id}`, selected: res };
    }

    case "browser_screenshot": {
      const tab = await resolveTab(args);
      const shot = await captureScreenshot(tab.id, args);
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
      const value = await evalInTab(tab.id, String(args.expression));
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
      await attachTab(tab.id);
      const pt = await resolvePoint(tab.id, args);
      await dispatchClick(tab.id, pt.x, pt.y, "left", 1);
      return { ok: true, tab_id: `tab_${tab.id}`, triggered: pt };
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
      return { ok: true };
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
