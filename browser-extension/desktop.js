"use strict";

(() => {
  const channel = "relaygauge-desktop";
  const grantPage = chrome.runtime.getURL("desktop.html#");
  const iconUrl = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAADAAAAAwCAYAAABXAvmHAAAAp0lEQVR4nO3SSw6AIBRDUYYu0z24/2h0alC05X2gTRgq9ySUoj1v2dbdu+HaGWJ9UkbTMN7BEMI7FEJ4B0II7zAY4R01N4D145Z1QVjFMxE0ADIBUABjbgDmBBBAAAEEEOA34M/HEQAwwhswzhOaCmAxAQSIDECRzHsEECAqoIZg39EVYHHGAmRD3OIFiADIgqjGZ0C8xkdGNMdHRHyOj4CBoxnrHXIA0kGuCHOmoSMAAAAASUVORK5CYII=";
  const labels = {
    first: "首次使用", expired: "检测过期", count: "请求量达标", recovery: "恢复检测", manual: "手动检测",
    auto_failed: "自动任务最终失败", manual_failed: "手动检测失败", quality_paused: "因质量暂停转发",
    recovery_exhausted: "恢复额度耗尽",
    fingerprint_avoided: "已触发避让", fingerprint_recovered: "自动恢复成功",
    fingerprint_exhausted: "恢复计划额度耗尽", fingerprint_budget: "每日自动检测额度不足",
    fingerprint_unsupported: "特征库不再收录该模型，恢复已暂停", fingerprint_released: "已人工解除避让",
    fingerprint_paused: "因质量问题已暂停转发",
    fingerprint_fallback: "优先模式使用异常渠道兜底",
    fingerprint_grant_expired: "渠道临时放行已到期",
  };
  let queue = Promise.resolve();

  function serialize(action) {
    const result = queue.then(action);
    queue = result.catch(() => {});
    return result;
  }

  async function current() {
    const state = (await chrome.storage.local.get(channel))[channel];
    return workspacePages.has(state?.workspace) ? state : null;
  }

  async function allowed() {
    return await chrome.permissions.contains({ permissions: ["notifications"] }) &&
      await chrome.notifications.getPermissionLevel() === "granted";
  }

  async function read({ workspace, cursor, binding, legacyThrough }) {
    const endpoint = new URL("api/notifications/browser", workspace);
    if (cursor !== undefined) endpoint.searchParams.set("after", cursor);
    if (binding && legacyThrough !== undefined) endpoint.searchParams.set("subscriber", binding);
    if (legacyThrough > cursor) endpoint.searchParams.set("legacy_through", legacyThrough);
    const response = await fetch(endpoint.href, {
      credentials: "include", redirect: "error", cache: "no-store", signal: AbortSignal.timeout(10000),
    });
    if (!response.ok) throw new Error("desktop unavailable");
    return response.json();
  }

  async function grant(workspace) {
    if (!await allowed()) return { ok: false };
    const { cursor, independent } = await read({ workspace });
    const previous = await current();
    const binding = previous?.workspace === workspace ? previous.binding : crypto.randomUUID();
    const state = { workspace, cursor, binding };
    if (independent) state.legacyThrough = 0;
    await chrome.storage.local.set({ [channel]: state });
    await chrome.alarms.create(channel, { periodInMinutes: 1 });
    listenForClicks();
    return { ok: true };
  }

  async function revoke() {
    await chrome.storage.local.remove(channel);
    await chrome.alarms.clear(channel);
  }

  async function handle(workspace, { action, cursor }) {
    if (action === "authorize") {
      await chrome.tabs.create({ url: grantPage + encodeURIComponent(workspace) });
      return { ok: true };
    }
    const state = await current();
    if (action === "status") return { ok: true, granted: state?.workspace === workspace && await allowed() };
    if (state?.workspace !== workspace) return { ok: false };
    if (action === "revoke") {
      await revoke();
      await chrome.permissions.remove({ permissions: ["notifications"] });
    } else if (action === "seen" && Number.isSafeInteger(cursor) && cursor > state.cursor && await foreground()) {
      await poll();
    }
    return { ok: true };
  }

  chrome.runtime.onMessageExternal.addListener((message, sender, reply) => {
    if (message?.type !== channel || !sender.url) return false;
    const url = sender.url.replace(/#(?:notification=[1-9]\d*|fingerprint=[\da-fA-F]{8}-(?:[\da-fA-F]{4}-){3}[\da-fA-F]{12})$/, "");
    if (!validWorkspace({ ...sender, url })) return false;
    serialize(() => handle(url, message)).then(reply, () => reply({ ok: false }));
    return true;
  });

  chrome.runtime.onMessage.addListener((message, sender, reply) => {
    if (sender.id !== chrome.runtime.id || message?.type !== channel || message.action !== "grant") return false;
    const workspace = [...workspacePages].find(page => sender.url === grantPage + encodeURIComponent(page));
    if (!workspace) return false;
    serialize(() => grant(workspace)).then(reply, () => reply({ ok: false }));
    return true;
  });

  async function foreground() {
    const window = await chrome.windows.getLastFocused();
    if (!window.focused) return false;
    const [tab] = await chrome.tabs.query({ active: true, windowId: window.id });
    return workspacePages.has(tab?.url?.split("#")[0]);
  }

  async function show(state, page) {
    for (const item of page.items) {
      if (!Object.hasOwn(labels, item.event)) continue;
      if (await foreground() || !await allowed()) return;
      const title = item.event.startsWith("fingerprint_") ? "模型指纹 · 避让与恢复" :
        item.result === "success" ? "鹈鹕作品待评审" : "检测异常";
      const result = item.result === "fail" ? "仍不过关" : item.result === "timeout" ? "生成超时" : "生成失败";
      const detail = item.event === "recovery_exhausted" ? " · " + result : "";
      await chrome.notifications.create(state.binding + ":" + item.id, {
        type: "basic", iconUrl,
        title: "RelayGauge · " + title,
        message: labels[item.event] + detail + (item.round === 2 ? " · 再次提醒" : "") + "，点击前往工作台处理。",
      }).catch(() => {});
    }
  }

  async function preparePoll() {
    const state = await current();
    if (!state || !await allowed()) return;
    if (state.legacyThrough === undefined) {
      // Pre-1.15 grants have a binding but shared claims. Freeze the shared
      // interval before delivery so a lost response cannot extend it.
      const { cursor, independent } = await read({ workspace: state.workspace });
      if (independent) {
        state.legacyThrough = cursor;
        await chrome.storage.local.set({ [channel]: state });
      }
      if (cursor <= state.cursor) return;
    }
    return state;
  }

  async function poll() {
    const state = await preparePoll();
    if (!state) return;
    let page;
    do {
      page = await read(state);
      if (page.cursor === state.cursor) return;
      state.cursor = page.cursor;
      await chrome.storage.local.set({ [channel]: state });
      await show(state, page);
    } while (page.more);
  }

  async function open(id) {
    const state = await current();
    const [binding, number, extra] = id.split(":");
    if (!state || state.binding !== binding || extra !== undefined || !/^[1-9]\d*$/.test(number)) return;
    await chrome.tabs.create({ url: state.workspace + "#notification=" + number });
    await chrome.notifications.clear(id);
  }

  function listenForClicks() {
    chrome.notifications?.onClicked.addListener(open);
  }

  async function restore() {
    if (await current() && !await chrome.alarms.get(channel)) {
      await chrome.alarms.create(channel, { periodInMinutes: 1 });
    }
  }

  listenForClicks();
  chrome.runtime.onStartup.addListener(restore);
  chrome.runtime.onInstalled.addListener(() => serialize(async () => {
    await restore();
    await preparePoll();
  }).catch(() => {}));
  chrome.permissions.onRemoved.addListener(({ permissions }) => {
    if (permissions?.includes("notifications")) return serialize(revoke);
  });
  chrome.alarms.onAlarm.addListener(alarm => {
    if (alarm.name === channel) return serialize(poll).catch(() => {});
  });
})();
