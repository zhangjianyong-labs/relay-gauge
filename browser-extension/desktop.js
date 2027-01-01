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
    const saved = (await chrome.storage.local.get(channel))[channel];
    const grants = saved?.grants ?? (saved?.workspace ? [saved] : []);
    const state = { grants: grants.filter(grant => workspacePages.has(grant.workspace)), sources: saved?.sources ?? [] };
    prune(state);
    return state;
  }

  function prune(state) {
    const retained = new Set(state.grants.flatMap(grant => grant.nodes || []));
    state.sources = state.sources.filter(source => retained.has(source.node));
  }

  // The grant owns the click target. Aliases share one subscriber and
  // cursor, including when the first endpoint to see a page disappears.
  function attach(state, entry, node, cursor) {
    let source = state.sources.find(source => source.node === node);
    if (!source) {
      source = { node, cursor, subscriber: entry.binding };
      state.sources.push(source);
    }
    entry.nodes ??= [];
    if (!entry.nodes.includes(node)) entry.nodes.push(node);
    entry.node = node;
    delete entry.cursor;
    delete entry.legacyThrough;
    return source;
  }

  function progress(state, entry) {
    return state.sources.find(source => source.node === entry.node) || entry;
  }

  function save(state) {
    return chrome.storage.local.set({ [channel]: state });
  }

  async function allowed() {
    return await chrome.permissions.contains({ permissions: ["notifications"] }) &&
      await chrome.notifications.getPermissionLevel() === "granted";
  }

  async function read(workspace, { cursor, binding, subscriber, legacyThrough, node } = {}) {
    const endpoint = new URL("api/notifications/browser", workspace);
    if (cursor !== undefined) {
      // Old servers ignore this parameter. The empty expectation forces
      // a non-consuming handshake if the server upgraded between checks.
      endpoint.searchParams.set("source_node", node ?? "");
      endpoint.searchParams.set("after", cursor);
    }
    if (subscriber || legacyThrough !== undefined) endpoint.searchParams.set("subscriber", subscriber ?? binding);
    if (legacyThrough > cursor) endpoint.searchParams.set("legacy_through", legacyThrough);
    const response = await fetch(endpoint.href, {
      credentials: "include", redirect: "error", cache: "no-store", signal: AbortSignal.timeout(10000),
    });
    if (!response.ok) throw new Error("desktop unavailable");
    const page = await response.json();
    if (!Array.isArray(page.items) || !Number.isSafeInteger(page.cursor) || page.cursor < 0 ||
        (page.source_node !== undefined && (typeof page.source_node !== "string" || !page.source_node.trim()))) {
      throw new Error("invalid desktop page");
    }
    return page;
  }

  async function grant(workspace) {
    if (!await allowed()) return { ok: false };
    const state = await current();
    const { cursor, independent, source_node: node } = await read(workspace);
    let entry = state.grants.find(grant => grant.workspace === workspace);
    if (!entry) {
      entry = { workspace, binding: crypto.randomUUID() };
      state.grants.push(entry);
    }
    if (node) attach(state, entry, node, cursor);
    else if (!entry.node && entry.cursor === undefined) {
      entry.cursor = cursor;
      if (independent) entry.legacyThrough = 0;
    }
    await save(state);
    await chrome.alarms.create(channel, { periodInMinutes: 1 });
    listenForClicks();
    return { ok: true };
  }

  async function revokeAll() {
    await chrome.storage.local.remove(channel);
    await chrome.alarms.clear(channel);
  }

  async function handle(workspace, { action, cursor }) {
    if (action === "authorize") {
      await chrome.tabs.create({ url: grantPage + encodeURIComponent(workspace) });
      return { ok: true };
    }
    const state = await current();
    const entry = state.grants.find(grant => grant.workspace === workspace);
    if (action === "status") return { ok: true, granted: !!entry && await allowed() };
    if (!entry) return { ok: false };
    if (action === "revoke") {
      state.grants = state.grants.filter(grant => grant !== entry);
      if (state.grants.length) {
        prune(state);
        await save(state);
        return { ok: true };
      }
      await revokeAll();
      await chrome.permissions.remove({ permissions: ["notifications"] });
    } else if (action === "seen" && Number.isSafeInteger(cursor) && cursor > progress(state, entry).cursor &&
               await allowed() && await foreground()) {
      await pollEntry(state, entry);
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

  async function show(entry, page) {
    for (const item of page.items) {
      if (!Object.hasOwn(labels, item.event)) continue;
      if (await foreground() || !await allowed()) return;
      const title = item.event.startsWith("fingerprint_") ? "模型指纹 · 避让与恢复" :
        item.result === "success" ? "鹈鹕作品待评审" : "检测异常";
      const result = item.result === "fail" ? "仍不过关" : item.result === "timeout" ? "生成超时" : "生成失败";
      const detail = item.event === "recovery_exhausted" ? " · " + result : "";
      await chrome.notifications.create(entry.binding + ":" + item.id, {
        type: "basic", iconUrl,
        title: "RelayGauge · " + title,
        message: labels[item.event] + detail + (item.round === 2 ? " · 再次提醒" : "") + "，点击前往工作台处理。",
      }).catch(() => {});
    }
  }

  async function pollEntry(state, entry, installing = false) {
    if (!entry.node && (installing || entry.legacyThrough === undefined)) {
      const { cursor, independent, source_node: node } = await read(entry.workspace);
      if (node) {
        // The old global position has no proven owner. Keep the grant
        // and establish a source watermark before any incremental reads.
        attach(state, entry, node, cursor);
        await save(state);
        return;
      }
      if (independent && entry.legacyThrough === undefined) {
        entry.legacyThrough = cursor;
        await save(state);
      }
      if (cursor <= entry.cursor) return;
    }
    if (installing) return;
    let source = progress(state, entry);
    let changed = false;
    for (;;) {
      const page = await read(entry.workspace, source);
      if (entry.node !== page.source_node) {
        // A mismatch only supplies the new node's watermark. Resume a
        // known source at its own cursor. Bound retries for flapping URLs.
        if (changed || !page.source_node || page.items.length) return;
        changed = true;
        source = attach(state, entry, page.source_node, page.cursor);
        await save(state);
        if (source.cursor >= page.cursor) return;
        continue;
      }
      if (page.cursor <= source.cursor) return;
      source.cursor = page.cursor;
      await save(state);
      await show(entry, page);
      if (!page.more) return;
    }
  }

  async function poll(installing = false) {
    let state = await current();
    if (!state.grants.length || !await allowed()) return;
    for (const { workspace } of state.grants) {
      const entry = state.grants.find(grant => grant.workspace === workspace);
      if (!entry) continue;
      try {
        await pollEntry(state, entry, installing);
      } catch {
        // A failed read or write must neither block another grant nor
        // let its next save persist uncommitted progress from this one.
        state = await current();
      }
    }
  }

  async function open(id) {
    const state = await current();
    const [binding, number, extra] = id.split(":");
    const entry = state.grants.find(grant => grant.binding === binding);
    if (!entry || extra !== undefined || !/^[1-9]\d*$/.test(number)) return;
    await chrome.tabs.create({ url: entry.workspace + "#notification=" + number });
    await chrome.notifications.clear(id);
  }

  function listenForClicks() {
    chrome.notifications?.onClicked.addListener(open);
  }

  async function restore() {
    if ((await current()).grants.length && !await chrome.alarms.get(channel)) {
      await chrome.alarms.create(channel, { periodInMinutes: 1 });
    }
  }

  listenForClicks();
  chrome.runtime.onStartup.addListener(() => serialize(restore).catch(() => {}));
  chrome.runtime.onInstalled.addListener(() => serialize(async () => {
    await restore();
    await poll(true);
  }).catch(() => {}));
  chrome.permissions.onRemoved.addListener(({ permissions }) => {
    if (permissions?.includes("notifications")) return serialize(revokeAll);
  });
  chrome.alarms.onAlarm.addListener(alarm => {
    if (alarm.name === channel) return serialize(() => poll()).catch(() => {});
  });
})();
