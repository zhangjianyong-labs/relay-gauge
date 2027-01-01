"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { test } = require("node:test");
const { createContext, runInContext } = require("node:vm");
const { webcrypto } = require("node:crypto");

const workspace = "https://workbench.example/";
const second = "https://second.example/";
const channel = "relaygauge-desktop";

function event() {
  const listeners = new Set();
  return {
    addListener(listener) { listeners.add(listener); },
    fire(...args) { return Promise.all([...listeners].map(listener => listener(...args))); },
  };
}

function browser(previous) {
  const manifest = structuredClone(require("./manifest.json"));
  manifest.externally_connectable.matches.push(second + "*");
  const storage = new Map();
  const feeds = new Map();
  if (previous) storage.set(channel, previous);
  const tabs = [];
  const notices = [];
  const alarms = new Map();
  const items = [{ id: 1, event: "first", result: "success", round: 1 }];
  const system = { granted: false, focused: false, items, notices, tabs, feeds, requests: [] };
  function start() {
    const chrome = {
      runtime: {
        id: "test", getManifest: () => manifest, getURL: path => "chrome-extension://test/" + path,
        onMessage: event(), onMessageExternal: event(), onStartup: event(), onInstalled: event(),
      },
      permissions: {
        contains: async () => system.granted,
        async remove({ permissions }) {
          if (permissions.includes("notifications")) system.granted = false;
          return true;
        },
        onRemoved: event(),
      },
      notifications: {
        onClicked: event(), getPermissionLevel: async () => system.granted ? "granted" : "denied",
        async create(id, options) {
          if (system.fail) {
            system.fail = false;
            throw new Error("delivery failed");
          }
          notices.push({ id, options });
        },
        async clear() { return true; },
      },
      storage: { local: {
        async get(key) { return { [key]: structuredClone(storage.get(key)) }; },
        async set(values) {
          if (system.failSave) {
            system.failSave = false;
            throw new Error("storage unavailable");
          }
          for (const [key, value] of Object.entries(values)) storage.set(key, structuredClone(value));
        },
        async remove(key) { storage.delete(key); },
      } },
      webNavigation: { onCommitted: event() },
      alarms: {
        onAlarm: event(), create(name, settings) { alarms.set(name, settings); },
        async get(name) { return alarms.get(name); }, async clear(name) { return alarms.delete(name); },
      },
      tabs: { onRemoved: event(), async create(tab) { tabs.push(tab); }, async query() { return [{ url: workspace }]; } },
      windows: { async getLastFocused() { return { focused: system.focused, id: 1 }; } },
    };
    const context = createContext({
      chrome, URL, crypto: webcrypto, AbortSignal,
      async fetch(url, options) {
        assert.equal(options.credentials, "include");
        const target = new URL(url);
        const feed = feeds.get(target.origin + "/");
        if (feed) {
          assert.equal(target.pathname, "/api/notifications/browser");
          const request = Object.fromEntries(target.searchParams);
          feed.requests.push(request);
          if (feed.unavailable || (request.after !== undefined && feed.rejectAfter === request.after)) {
            throw new Error("server unavailable");
          }
          const cursor = feed.items.at(-1)?.id || 0;
          const matches = !("source_node" in request) || request.source_node === feed.node;
          const after = matches ? Number(request.after ?? cursor) : cursor;
          const pending = feed.items.filter(item => item.id > after);
          const items = pending.slice(0, feed.pageSize);
          return Response.json({ source_node: feed.node, cursor: items.at(-1)?.id ?? cursor,
            independent: !matches || !("after" in request), items, more: pending.length > items.length });
        }
        assert.equal(target.origin + target.pathname, workspace + "api/notifications/browser");
        system.requests.push(Object.fromEntries(target.searchParams));
        if (target.searchParams.has("after") && system.loseResponse) {
          system.loseResponse = false;
          throw new Error("response lost");
        }
        const cursor = items.at(-1).id;
        const after = Number(target.searchParams.get("after") ?? cursor);
        const independent = !system.oldServer && !target.searchParams.has("after") ? true : undefined;
        return Response.json({ cursor, independent, more: false, items: items.filter(item => item.id > after) });
      },
      importScripts(...paths) {
        for (const path of paths) runInContext(readFileSync(require.resolve("./" + path), "utf8"), context);
      },
    });
    context.importScripts("worker.js");
    system.startup = () => {
      alarms.clear();
      start();
      return system.wake();
    };
    system.wake = () => chrome.runtime.onStartup.fire();
    system.removePermission = () => chrome.permissions.onRemoved.fire({ permissions: ["notifications"] });
    system.install = () => chrome.runtime.onInstalled.fire({ reason: "update" });
    system.click = id => chrome.notifications.onClicked.fire(id);
    system.tick = () => Promise.all([...alarms.keys()].map(name => chrome.alarms.onAlarm.fire({ name })));
    system.request = (action, cursor, url = workspace) => new Promise(resolve => {
      const internal = action === "grant";
      const sender = internal ? { id: "test", url: tabs.at(-1).url } : {
        url, origin: new URL(url).origin, frameId: 0, tab: { id: 1 }, documentId: "doc", documentLifecycle: "active",
      };
      const port = internal ? chrome.runtime.onMessage : chrome.runtime.onMessageExternal;
      port.fire({ type: channel, action, cursor }, sender, resolve).then(results => {
        if (!results.includes(true)) resolve(null);
      });
    });
  }
  start();
  system.restart = start;
  return system;
}

test("desktop covers all subscribed events and uses the shared trigger labels", async () => {
  const { triggers, exceptions } = require("../testdata/pelican-events.json");
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  for (const event of [...Object.keys(triggers), ...exceptions]) {
    client.items.push({ id: client.items.length + 1, event, result: triggers[event] ? "success" : "error" });
  }
  await client.tick();
  assert.equal(client.notices.length, client.items.length - 1);
  for (const [index, label] of Object.values(triggers).entries()) {
    assert.equal(client.notices[index].options.message.split("，")[0], label);
  }
});

test("foreground summary cannot advance beyond the safe desktop cursor", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  client.focused = true;
  await client.request("seen", 3);
  client.focused = false;
  client.items.push({ id: 2, event: "count", result: "success", round: 1 });
  await client.tick();
  assert.equal(client.notices.length, 1);
});

test("desktop needs a separate grant, starts after history and only shows safe text", async () => {
  const client = browser();
  assert.equal((await client.request("authorize"))?.ok, true);
  assert.equal((await client.request("grant")).ok, false);
  await client.tick();
  assert.equal(client.notices.length, 0);
  client.granted = true;
  assert.equal((await client.request("grant")).ok, true);
  client.items.push({ id: 2, event: "recovery", result: "success", round: 1, name: "private-label" });
  await client.tick();
  assert.equal(client.notices.length, 1);
  assert.match(client.notices[0].options.message, /恢复检测/);
  assert.doesNotMatch(JSON.stringify(client.notices), /private-label|workbench/);
  assert.equal((await client.request("revoke")).ok, true);
  assert.equal(client.granted, false);
  assert.equal((await client.request("status")).granted, false);
});

test("foreground consumes events; overlapping alarms and worker restart never replay; a failed notification does not block the next", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  client.focused = true;
  client.items.push({ id: 2, event: "quality_paused", result: "fail" });
  await client.tick();
  client.focused = false;
  client.fail = true;
  client.items.push({ id: 3, event: "auto_failed", result: "error" }, { id: 4, event: "recovery_exhausted", result: "fail" });
  await Promise.all([client.tick(), client.tick()]);
  client.restart();
  await client.tick();
  assert.equal(client.notices.length, 1);
  assert.match(client.notices[0].options.message, /恢复额度耗尽.*仍不过关/);
  await client.click(client.notices[0].id);
  assert.equal(client.tabs.at(-1).url, workspace + "#notification=4");
  client.granted = false;
  client.items.push({ id: 5, event: "first", result: "success" });
  await client.tick();
  assert.equal(client.notices.length, 1);
});

test("desktop keeps the same workspace binding on a fingerprint batch page", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  const batch = "#fingerprint=00000000-0000-4000-8000-000000000001";
  const status = suffix => client.request("status", undefined, workspace + suffix);
  assert.equal((await status(batch))?.granted, true);
  assert.equal((await status("#notification=4"))?.granted, true);
  assert.equal(await status("#fingerprint=invalid"), null);
  assert.equal(await status("other" + batch), null);
});

test("fingerprint notifications use safe labels and the common workspace link", async () => {
  const client = browser();
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  const events = ["avoided", "recovered", "exhausted", "budget", "unsupported", "released", "paused", "fallback", "grant_expired"];
  for (const kind of events) {
    const result = ["recovered", "released"].includes(kind) ? "resolved" : "alert";
    client.items.push({ id: client.items.length + 1, event: "fingerprint_" + kind, result, model: "private-label" });
  }
  await client.tick();
  assert.equal(client.notices.length, events.length);
  for (const { options } of client.notices) assert.match(options.title, /模型指纹.*避让与恢复/);
  assert.match(client.notices[1].options.message, /自动恢复成功/);
  assert.match(client.notices[5].options.message, /人工解除/);
  assert.doesNotMatch(JSON.stringify(client.notices), /private-label|鹈鹕|评审|生成失败/);
  await client.click(client.notices[2].id);
  assert.equal(client.tabs.at(-1).url, workspace + "#notification=4");
});

test("minute checks use a stable independent binding across worker restarts", async () => {
  const clients = [browser(), browser()];
  for (const client of clients) {
    client.granted = true;
    await client.request("authorize");
    await client.request("grant");
    await client.tick();
    client.restart();
    await client.tick();
    const subscriber = client.requests[1].subscriber;
    assert.match(subscriber, /^[0-9a-f-]{36}$/);
    assert.deepEqual(client.requests, [{}, { source_node: "", after: "1", subscriber }, { source_node: "", after: "1", subscriber }]);
  }
  assert.notEqual(clients[0].requests[1].subscriber, clients[1].requests[1].subscriber);
});

test("upgrading an existing grant fixes its shared claim boundary before the first delivery attempt", async () => {
  const binding = "00000000-0000-4000-8000-000000000001";
  const client = browser({ workspace, cursor: 0, binding });
  client.granted = true;
  await client.install();
  client.loseResponse = true;
  await client.tick();
  client.items.push({ id: 2, event: "expired", result: "success" });
  client.restart();
  await client.tick();
  await client.tick();
  assert.deepEqual(client.requests, [
    {},
    { source_node: "", after: "0", subscriber: binding, legacy_through: "1" },
    { source_node: "", after: "0", subscriber: binding, legacy_through: "1" },
    { source_node: "", after: "2", subscriber: binding },
  ]);
});

test("a caught-up grant switches on update, before the next minute's events", async () => {
  const binding = "00000000-0000-4000-8000-000000000001";
  const client = browser({ workspace, cursor: 1, binding });
  client.granted = true;
  await client.install();
  client.items.push({ id: 2, event: "expired", result: "success" });
  await client.tick();
  assert.deepEqual(client.requests, [{}, { source_node: "", after: "1", subscriber: binding }]);
  assert.equal(client.notices.length, 1);
});

test("a grant on an old server stays shared until the server switches", async () => {
  const client = browser();
  client.oldServer = true;
  client.granted = true;
  await client.request("authorize");
  await client.request("grant");
  client.items.push({ id: 2, event: "expired", result: "success" });
  client.loseResponse = true;
  await client.tick();
  assert.deepEqual(client.requests.at(-1), { source_node: "", after: "1" });
  client.oldServer = false;
  client.restart();
  await client.tick();
  const retry = client.requests.at(-1);
  assert.match(retry.subscriber, /^[0-9a-f-]{36}$/);
  assert.equal(retry.after, "1");
  assert.equal(retry.legacy_through, "2");
});

function source(node, ...ids) {
  const feed = { node, items: [], requests: [], add(id) { this.items.push({ id, event: "first", result: "success" }); } };
  ids.forEach(id => feed.add(id));
  return feed;
}

async function authorize(client, url) {
  assert.equal((await client.request("authorize", undefined, url))?.ok, true);
  assert.equal((await client.request("grant"))?.ok, true);
}

test("two grants advance distinct source cursors and clicks return to the delivering workspace", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 100);
  const b = source("b", 1);
  client.feeds.set(workspace, a);
  client.feeds.set(second, b);
  await authorize(client, workspace);
  await authorize(client, second);
  assert.equal((await client.request("status")).granted, true);
  a.add(101);
  b.add(2);
  await Promise.all([client.tick(), client.tick()]);
  client.restart();
  await client.tick();
  assert.equal(client.notices.length, 2);
  assert.deepEqual(a.requests.slice(1).map(r => [r.source_node, r.after]), [["a", "100"], ["a", "101"], ["a", "101"]]);
  assert.deepEqual(b.requests.slice(1).map(r => [r.source_node, r.after]), [["b", "1"], ["b", "2"], ["b", "2"]]);
  for (const notice of client.notices) await client.click(notice.id);
  assert.deepEqual(client.tabs.slice(-2).map(tab => tab.url), [workspace + "#notification=101", second + "#notification=2"]);
  assert.equal((await client.request("revoke")).ok, true);
  assert.equal(client.granted, true);
  await client.click(client.notices[0].id);
  assert.equal(client.tabs.length, 4);
  a.add(102);
  b.add(3);
  await client.tick();
  assert.equal(client.notices.length, 3);
  assert.equal(a.requests.length, 4);
  assert.equal((await client.request("revoke", undefined, second)).ok, true);
  assert.equal(client.granted, false);
});

test("aliases share the source subscriber, including after delivery interruption and revocation", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 1);
  const alias = source("a", 1, 2);
  client.feeds.set(workspace, a);
  client.feeds.set(second, alias);
  await authorize(client, workspace);
  a.add(2);
  await authorize(client, second);
  await client.tick();
  assert.equal(client.notices.length, 1);
  const { subscriber } = a.requests[1];
  assert.match(subscriber, /^[0-9a-f-]{36}$/);
  a.unavailable = true;
  alias.add(3);
  await client.tick();
  assert.equal(client.notices.length, 2);
  await client.click(client.notices[1].id);
  assert.equal(client.tabs.at(-1).url, second + "#notification=3");
  await client.request("revoke");
  client.restart();
  await client.tick();
  assert.equal(alias.requests.at(-1).subscriber, subscriber);
  assert.equal(alias.requests.at(-1).after, "3");
  assert.equal(client.notices.length, 2);
});

test("a workspace changing nodes resumes each saved cursor without consuming a mismatched page", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 90);
  const b = source("b", 1);
  client.feeds.set(workspace, a);
  await authorize(client, workspace);
  a.add(91);
  await client.tick();
  client.feeds.set(workspace, b);
  await client.tick();
  assert.equal(client.notices.length, 1);
  b.add(2);
  await client.tick();
  assert.equal(b.requests.at(-1).source_node, "b");
  assert.equal(b.requests.at(-1).after, "1");
  assert.equal(client.notices.length, 2);
  a.add(92);
  client.restart();
  client.feeds.set(workspace, a);
  await client.tick();
  await client.tick();
  assert.equal(client.notices.length, 3);
  assert.equal(a.requests.at(-1).after, "92");
  assert.equal(a.requests.at(-1).subscriber, a.requests[1].subscriber);
  assert.equal(a.requests.some(r => r.source_node === "a" && r.after === "91"), true);
});

test("legacy single cursors are discarded at source discovery while the grant survives upgrade", async () => {
  const binding = "00000000-0000-4000-8000-000000000002";
  for (const legacy of [{ cursor: 800, legacyThrough: 900 }, { cursor: 0 }]) {
    const client = browser({ workspace, binding, ...legacy });
    const feed = source("a", 1);
    client.feeds.set(workspace, feed);
    client.granted = true;
    await client.install();
    assert.deepEqual(feed.requests, [{}]);
    feed.add(2);
    client.restart();
    await client.tick();
    assert.deepEqual(feed.requests.at(-1), { source_node: "a", subscriber: binding, after: "1" });
    assert.equal(client.notices.length, 1);
    await client.tick();
    assert.equal(client.notices.length, 1);
  }
});

test("server upgrade between checks cannot consume using the old unscoped cursor", async () => {
  const client = browser();
  client.granted = true;
  await authorize(client, workspace);
  const feed = source("new", 2, 3);
  client.feeds.set(workspace, feed);
  await client.tick();
  assert.equal(feed.requests[0].source_node, "");
  assert.equal(client.notices.length, 0);
  feed.add(4);
  client.restart();
  await client.tick();
  assert.equal(feed.requests.at(-1).source_node, "new");
  assert.equal(feed.requests.at(-1).after, "3");
  assert.equal(client.notices.length, 1);
});

test("a rollback response without a source cannot replace a committed source cursor", async () => {
  const client = browser();
  client.granted = true;
  const feed = source("a", 1);
  client.feeds.set(workspace, feed);
  await authorize(client, workspace);
  feed.add(2);
  await client.tick();
  client.feeds.delete(workspace);
  client.items.push({ id: 100, event: "count", result: "success" });
  await client.tick();
  assert.equal(client.notices.length, 1);
  client.feeds.set(workspace, feed);
  feed.add(3);
  client.restart();
  await client.tick();
  assert.equal(feed.requests.at(-1).after, "2");
  assert.equal(client.notices.length, 2);
});

test("foreground hints cannot consume another source or bypass notification permission", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 1);
  const b = source("b", 1);
  client.feeds.set(workspace, a);
  client.feeds.set(second, b);
  await authorize(client, workspace);
  await authorize(client, second);
  a.add(2);
  b.add(2);
  client.focused = true;
  client.granted = false;
  await client.request("seen", 2);
  assert.equal(a.requests.length, 1);
  client.granted = true;
  await client.request("seen", 20);
  assert.equal(a.requests.length, 2);
  assert.equal(b.requests.length, 1);
  client.focused = false;
  await client.tick();
  assert.equal(client.notices.length, 1);
  await client.click(client.notices[0].id);
  assert.equal(client.tabs.at(-1).url, second + "#notification=2");
});

test("an unrelated successful grant cannot persist a failed source checkpoint", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 1);
  const b = source("b", 1);
  client.feeds.set(workspace, a);
  client.feeds.set(second, b);
  await authorize(client, workspace);
  await authorize(client, second);
  a.add(2);
  b.add(3);
  client.failSave = true;
  await client.tick();
  assert.equal(client.notices.length, 1);
  client.restart();
  await client.tick();
  assert.equal(a.requests.at(-1).after, "1");
  assert.equal(b.requests.at(-1).after, "3");
});

test("confirming a grant again picks up a replaced node immediately and keeps known source progress", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 10);
  const b = source("b", 2);
  client.feeds.set(workspace, a);
  await authorize(client, workspace);
  a.add(11);
  client.feeds.set(workspace, b);
  await authorize(client, workspace);
  b.add(3);
  await client.tick();
  assert.equal(client.notices.length, 1);
  client.feeds.set(workspace, a);
  await authorize(client, workspace);
  await client.tick();
  assert.equal(client.notices.length, 2);
  assert.equal(a.requests.at(-1).after, "10");
});

test("a failed second page resumes after browser startup without replaying the first", async () => {
  const client = browser();
  client.granted = true;
  const feed = source("a", 1);
  feed.pageSize = 1;
  client.feeds.set(workspace, feed);
  await authorize(client, workspace);
  feed.add(2);
  feed.add(3);
  feed.rejectAfter = "2";
  await client.tick();
  assert.equal(client.notices.length, 1);
  assert.equal(feed.requests.at(-1).after, "2");
  delete feed.rejectAfter;
  await client.startup();
  await client.tick();
  assert.equal(client.notices.length, 2);
  assert.deepEqual(client.notices.map(notice => notice.id.split(":")[1]), ["2", "3"]);
  assert.deepEqual(feed.requests.map(r => r.after), [undefined, "1", "2", "2"]);
});

test("browser-wide permission removal clears every entry and cancels polling", async () => {
  const client = browser();
  client.granted = true;
  const a = source("a", 1);
  const b = source("b", 1);
  client.feeds.set(workspace, a);
  client.feeds.set(second, b);
  await authorize(client, workspace);
  await authorize(client, second);
  await client.removePermission();
  await client.startup();
  await client.tick();
  assert.equal((await client.request("status")).granted, false);
  assert.equal((await client.request("status", undefined, second)).granted, false);
  assert.equal(a.requests.length + b.requests.length, 2);
});
