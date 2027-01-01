const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const appSource = readFileSync(join(__dirname, "app.js"), "utf8");
const detectionSource = readFileSync(join(__dirname, "detection.js"), "utf8");
const relaySource = readFileSync(join(__dirname, "relay-overview.js"), "utf8");
const fingerprintSource = readFileSync(join(__dirname, "model-fingerprint.js"), "utf8");
const workspaceSource = readFileSync(join(__dirname, "workspace-settings.js"), "utf8");
const indexSource = readFileSync(join(__dirname, "index.html"), "utf8");
const station = { id: 7, name: "测试站" };
const primary = { id: 9, name: "主分组", model: "gpt-5-nano", multiplier: 1 };
const secondary = { id: 10, name: "备用分组", model: "gpt-5-mini", multiplier: 2 };

class Element extends EventTarget {
  constructor(tag = "div") {
    super();
    this.tagName = tag.toUpperCase();
    this.children = [];
    if (this.tagName === "SELECT") this.options = this.children;
    this.dataset = {};
    this.className = "";
    this.classList = { toggle() {}, add() {}, remove() {} };
    this.style = { setProperty() {} };
    this.attributes = new Map();
    this.hidden = false;
    this.scrollLeft = 0;
    this.content = "";
    this.parent = null;
  }

  get textContent() {
    return this.content + this.children.map(node => node.textContent).join("");
  }

  set textContent(value) {
    this.replaceChildren();
    this.content = String(value ?? "");
  }

  get isConnected() { return this.tagName === "#DOCUMENT" || Boolean(this.parent?.isConnected); }
  get firstElementChild() { return this.children[0] ?? null; }
  get nextElementSibling() {
    const siblings = this.parent?.children;
    return siblings?.[siblings.indexOf(this) + 1] ?? null;
  }

  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  removeAttribute(name) { this.attributes.delete(name); }
  toggleAttribute(name, force) {
    const enabled = force === undefined ? !this.attributes.has(name) : Boolean(force);
    if (enabled) this.attributes.set(name, "");
    else this.attributes.delete(name);
    return enabled;
  }

  insertBefore(node, reference) {
    if (node === reference) return;
    node.remove();
    const index = reference === null ? this.children.length : this.children.indexOf(reference);
    assert.notEqual(index, -1, "reference is a child of the container");
    this.children.splice(index, 0, node);
    node.parent = this;
  }

  append(...nodes) {
    for (const node of nodes) this.insertBefore(node, null);
  }

  replaceChildren(...nodes) {
    for (const node of [...this.children]) node.remove();
    this.content = "";
    this.append(...nodes);
  }

  remove() {
    if (!this.parent) return;
    const siblings = this.parent.children;
    siblings.splice(siblings.indexOf(this), 1);
    this.parent = null;
  }

  querySelectorAll(selector) {
    const matches = [];
    for (const child of this.children) {
      const matched = selector.startsWith(".")
        ? child.className.split(" ").includes(selector.slice(1))
        : selector === "button[type=submit]" ? child.tagName === "BUTTON" && child.type === "submit"
          : child.tagName === selector.toUpperCase();
      if (matched) matches.push(child);
      matches.push(...child.querySelectorAll(selector));
    }
    return matches;
  }

  querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
  closest(selector) {
    assert.equal(selector, "[hidden]");
    return this.hidden ? this : this.parent?.closest(selector);
  }
  getBoundingClientRect() { return { top: 0 }; }
  click() { if (!this.disabled) this.dispatchEvent(new Event("click")); }
  showModal() { this.open = true; }
  close() {
    this.open = false;
    this.dispatchEvent(new Event("close"));
  }
  focus() {
    if (this.closest("[hidden]")) return;
    let document = this;
    while (document.parent) document = document.parent;
    if (document.tagName === "#DOCUMENT") document.activeElement = this;
  }
  scrollTo({ left }) { this.scrollLeft = left; }
  scrollIntoView(options) { this.scrollIntoViewOptions = options; }
}

class Option extends Element {
  constructor(text, value) {
    super("option");
    this.textContent = text;
    this.value = value;
  }
}

function run(id, group, status = "success", error) {
  return {
    id, station_id: station.id, station_name: station.name,
    group_id: group.id, group_name: group.name, group_multiplier: group.multiplier,
    model: group.model, created_at: new Date(Date.UTC(2026, 0, 1, 0, 0, id)).toISOString(),
    status, error,
  };
}

function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

const settle = () => new Promise(setImmediate);

async function generationPage(initialRuns = [], groups = [primary], readRankings, relayRequests, pageStorage = new Map(), IntersectionObserver, startOnOverview = false, fingerprint = {}) {
  const document = new Element("#document");
  document.visibilityState = "visible";
  const nodes = new Map();
  document.createElement = tag => new Element(tag);
  document.createTextNode = value => {
    const node = new Element("#text");
    node.textContent = value;
    return node;
  };
  document.body = new Element("body");
  document.append(document.body);
  document.activeElement = document.body;
  document.getElementById = id => {
    if (!nodes.has(id)) {
      const node = new Element();
      node.id = id;
      nodes.set(id, node);
      document.append(node);
      if (id === "page-groups") node.hidden = true;
    }
    return nodes.get(id);
  };
  const edit = document.getElementById("edit-station");
  edit.append(new Option("选择站点", ""));
  Object.defineProperty(edit, "options", { get: () => edit.children });
  const saveDefault = new Element("button");
  saveDefault.type = "submit";
  document.getElementById("default-model-form").append(saveDefault);

  const timers = new Map();
  const intervals = new Map();
  let timerId = 0;
  const window = new EventTarget();
  window.location = { origin: "https://fixture.example", hash: fingerprint.hash || "" };
  window.history = { replaceState(_, __, url) { window.location.hash = url.startsWith("#") ? url : ""; } };
  window.matchMedia = () => Object.assign(new EventTarget(), { matches: false });
  window.setTimeout = (callback, delay) => {
    if (delay === 0) return setImmediate(callback);
    timers.set(++timerId, { callback, delay });
    return timerId;
  };
  window.clearTimeout = id => timers.delete(id);
  window.setInterval = (callback, delay) => { intervals.set(++timerId, { callback, delay }); return timerId; };
  window.clearInterval = id => intervals.delete(id);
  window.scrollTo = (left, top) => { window.scrollX = left; window.scrollY = top; };
  const navigation = Object.entries({
    overview: "中转概览", groups: "全部分组", fingerprint: "模型指纹检测", models: "模型与接入", stations: "中转站", requests: "请求统计",
  }).map(([page, label]) => {
    if (page !== "groups") document.getElementById("page-" + page).append(new Element("h1"));
    const link = new Element("button");
    link.dataset.page = page;
    link.textContent = label;
    return link;
  });
  const groupsSection = document.getElementById("page-groups");
  groupsSection.append(document.getElementById("detection-timeout-open"), document.getElementById("detection-back"), document.getElementById("default-model-open"), document.getElementById("detection-prompt"), document.getElementById("detection-groups"));
  document.getElementById("detection-groups").append(document.getElementById("history-title"), document.getElementById("history"));
  const progress = document.getElementById("history-progress");
  progress.tagName = "DETAILS";
  const progressSummary = document.getElementById("history-progress-summary");
  progressSummary.tagName = "SUMMARY";
  const jobList = document.getElementById("detection-job-list");
  jobList.tagName = "UL";
  progress.append(progressSummary, jobList);
  document.querySelectorAll = selector => selector === "nav [data-page]" ? navigation : [];
  document.getElementById("page-channel-requests").append(new Element("h1"));
  const submissions = [];
  const defaultSaves = [];
  const workspaceSettings = {
    node_name: "node-a", node_id_short: "01234567", proxy_url: "",
    detection_timeouts: { total_timeout_ms: 600000, idle_timeout_ms: 120000 },
    auto_pelican_enabled: false, auto_pelican_validity_minutes: 120, auto_pelican_cooldown_minutes: 15,
    auto_pelican_request_threshold: 200, auto_pelican_retry_count: 3,
    auto_pelican_pending_limit: true,
  };
  const workspaceSaves = [];
  let saveError;
  const reviews = [];
  const fingerprintSubmissions = [];
  const fingerprintCancellations = [];
  let fingerprintRuns = [];
  const requests = [];
  let runs = initialRuns;
  let demands = [];
  let conclusions = [];
  let fingerprintState = {};
  let nextRead;
  let now = Date.now();
  function updateState(updatedRuns, updatedConclusions = conclusions, updatedGroups = groups, updatedDemands = []) {
    runs = updatedRuns;
    demands = updatedDemands;
    conclusions = updatedConclusions;
    groups = updatedGroups;
  }
  const ordered = () => [...runs].sort((a,b) => Date.parse(b.created_at) - Date.parse(a.created_at) || b.id - a.id);
  const active = work => ["running", "queued"].includes(work.status);
  const state = () => Response.json({
    ...fingerprintState, config: JSON.stringify(groups), works: JSON.stringify(runs.map(({id,status}) => [id,status])),
    reviews: JSON.stringify([conclusions,runs.map(w => w.judgment)]), runs: runs.filter(active), pelican_demands: demands,
  });
  function workbench(path) {
    const { pathname, searchParams: q } = new URL(path, window.location.origin);
    const ids = [...new Set(runs.map(w => w.group_id))];
    const history = id => ordered().filter(w => w.group_id === id);
    const historyVersion = id => JSON.stringify(history(id).filter(w => !active(w)).map(w => [w.id, w.status, w.judgment]));
    const judgments = ids.map(group_id => {
      const success = history(group_id).filter(w => w.status === "success");
      return {group_id, judgment: success.find(w => w.judgment)?.judgment, pending: !success[0]?.judgment};
    });
    switch (pathname) {
      case "/api/workbench/sync-config":
      case "/api/workbench/config": return Response.json({node_config:{node:"测试节点",last_sync:"2026-01-01T00:00:00Z"},stations: [{ ...station, groups }], prompt: "鹈鹕骑自行车", config: JSON.stringify(groups)});
      case "/api/workbench/changes": {
        const read = nextRead;
        nextRead = undefined;
        return read?.promise ?? state();
      }
      case "/api/workbench/filter": return Response.json({
        history_version: q.has("history_group") ? historyVersion(Number(q.get("history_group"))) : undefined,
        failed: judgments.filter(w => w.judgment === "fail").map(w => w.group_id), models: runs.map(w => w.model),
        archived: ids.filter(id => !groups.some(g => g.id === id)).map(id => history(id)[0]),
      });
      case "/api/workbench/summary": {
        const targets = q.get("groups").split(",").map(Number);
        const selected = targets.map(id => {
          const works = history(id).filter(w => !active(w) && (!q.get("model") || q.get("model") === w.model));
          return works.find(w => w.status === "success") || works[0];
        });
        return Response.json({runs: selected.filter(Boolean), groups: judgments.filter(w => targets.includes(w.group_id)),
          history_versions: Object.fromEntries(targets.map(id => [id, historyVersion(id)])),
          detection_conclusions: conclusions.filter(w => targets.includes(w.group_id))});
      }
      case "/api/workbench/history": {
        const items = history(Number(q.get("group_id")));
        const offset = q.has("anchor") ? items.findIndex(w => w.id === Number(q.get("anchor"))) : Number(q.get("cursor"));
        return Response.json({runs: items.slice(offset, offset + 4), history_version: historyVersion(Number(q.get("group_id"))), cursor: offset + 4 < items.length ? String(offset + 4) : ""});
      }
      case "/api/workbench/review": {
        const current = runs.find(w => w.id === Number(q.get("id")));
        const items = history(current?.group_id).filter(w => w.status === "success");
        const i = items.indexOf(current);
        return Response.json({current, previous: items[i-1], next: items[i+1], pending: items.slice(i+1).find(w => !w.judgment)});
      }
      default: throw new Error("unknown workbench read");
    }
  }

  const streams = [];
  const streamPaths = [];
  class EventSource extends EventTarget {
    constructor(path) {
      super();
      streamPaths.push(path);
      if (path === "/api/workbench/events") streams.push(this);
    }
    close() { this.closed = true; }
  }
  const context = vm.createContext({
    EventSource,
    createOfficialPrices: () => ({ open() {}, leave() {} }),
    document, window, Option, AbortController, URL, URLSearchParams, IntersectionObserver,
    localStorage: {
      getItem(key) { return pageStorage.get(key) ?? null; },
      setItem(key, value) { pageStorage.set(key, String(value)); },
    },
    Date: class extends Date { static now() { return now; } },
    crypto: { randomUUID: () => "00000000-0000-4000-8000-000000000001" },
    requestAnimationFrame(callback) { callback(); },
    setTimeout: window.setTimeout, clearTimeout: window.clearTimeout,
    setInterval: window.setInterval, clearInterval: window.clearInterval,
    async fetch(path, options) {
      requests.push(path);
      const mock = fingerprint.respond?.(path, options);
      if (mock) return mock;
      if (path.startsWith("/api/group-rankings?")) {
        return readRankings?.(new URLSearchParams(path.split("?")[1]), options.signal) ?? Response.json({ groups: [], models: [] });
      }
      if (path.startsWith("/api/group-rankings/requests?")) {
        return relayRequests(new URLSearchParams(path.split("?")[1]), options);
      }
      if (path.startsWith("/api/workbench/")) return workbench(path);
      if (path.startsWith("/api/codex/overview/live?")) return Response.json({
        as_of: "2026-12-11T06:26:27Z", rpm: 0, tpm: 0, cache_rate: null,
        output_tps: { samples: 0, average_tps: null }, duration: { samples: 0, average_ms: null },
      });
      switch (path) {
        case "/api/detection/runs": {
          const response = deferred();
          submissions.push({ body: JSON.parse(options.body), ...response });
          return response.promise;
        }
        case "/api/detection/default-model": {
          const body = JSON.parse(options.body);
          defaultSaves.push(body);
          if (saveError) return Response.json({ error: saveError }, { status: 400 });
          assert.equal(body.station_id, station.id);
          assert.ok(groups.some((group) => group.id === body.group_id));
          const settings = { default_generation_model: body.model };
          groups = groups.map((group) => group.id === body.group_id ? { ...group, ...settings } : group);
          return Response.json(settings);
        }
        case "/api/workspace-settings": {
          if (options.method === "POST") {
            const body = JSON.parse(options.body);
            workspaceSaves.push(body);
            const { total_timeout_ms, idle_timeout_ms, expected_auto_pelican, ...settings } = body;
            Object.assign(workspaceSettings, settings);
            if (!expected_auto_pelican) workspaceSettings.detection_timeouts = { total_timeout_ms, idle_timeout_ms };
          }
          return Response.json(workspaceSettings);
        }
        case "/api/relay/sync/status": return Response.json({ status: "idle" });
        case "/api/codex/relay-settings": return Response.json({ routes: {}, groups: [] });
        default: {
          if (path.startsWith("/api/model-fingerprint/status?work_id=")) return Response.json({ enabled: true, package: { version: "builtin-fixture", enabled: true, models: [{ id: "alpha" }, { id: "beta" }] }, current_route: { mode: "direct", node_name: "current" } });
          if (path.startsWith("/api/model-fingerprint/runs?work_id=")) {
            const workID = Number(path.split("=")[1]);
            return Response.json(fingerprintRuns.filter(run => run.work_id === workID));
          }
          if (path === "/api/model-fingerprint/runs") {
            const body = JSON.parse(options.body);
            fingerprintSubmissions.push(body);
            fingerprintRuns = [...fingerprintRuns, {
              id: 100, work_id: body.work_id, status: "running", created_at: new Date(now).toISOString(),
              result: { questions: [] },
            }];
            return Response.json({ id: 100 }, { status: 202 });
          }
          const fingerprintCancel = /^\/api\/model-fingerprint\/runs\/(\d+)\/cancel$/.exec(path);
          if (fingerprintCancel) {
            const body = JSON.parse(options.body);
            fingerprintCancellations.push({ id: Number(fingerprintCancel[1]), ...body });
            fingerprintRuns = fingerprintRuns.map(run => run.id === Number(fingerprintCancel[1]) ? { ...run, cancel_requested: true } : run);
            return Response.json({ id: Number(fingerprintCancel[1]) }, { status: 202 });
          }
          const detail = /^\/api\/runs\/(\d+)\/details$/.exec(path);
          if (detail) return Response.json(runs.find(run => run.id === Number(detail[1])) || {});
          const review = /^\/api\/runs\/(\d+)\/judgment$/.exec(path);
          if (!review) throw new Error(`Unexpected request ${path}`);
          const body = JSON.parse(options.body);
          reviews.push({ runId: Number(review[1]), ...body });
          return Response.json({ ...body, judgment_revision: body.judgment_revision + 1 });
        }
      }
    },
  });
  vm.runInContext(appSource, context);
  vm.runInContext(detectionSource, context);
  vm.runInContext(relaySource, context);
  vm.runInContext(fingerprintSource, context);
  vm.runInContext(workspaceSource, context);
  await settle();
  const startupRequests = [...requests];
  if (!startOnOverview) vm.runInContext("setWorkspaceDataPage('groups')", context);
  await settle();
  const workbenchTimers = () => [...timers].filter(([, timer]) => timer.callback.name === "loadState");
  const historyRow = (group) => vm.runInContext(
    `historyGroups.get(historyGroupKey(${JSON.stringify({ station_id: group.station_id ?? station.id, group_id: group.id })}))?.row`, context,
  );
  return {
    startupRequests,
    submissions,
    defaultSaves,
    workspaceSettings,
    workspaceSaves,
    rejectDefault(message) { saveError = message; },
    streams,
    streamPaths,
    timers,
    async event(name, revision, stream = streams.at(-1)) {
      assert.ok(stream);
      stream.dispatchEvent(Object.assign(new Event(name), { data: String(revision) }));
      for (const [id, timer] of [...timers]) {
        if (timer.delay !== 100) continue;
        timers.delete(id);
        await timer.callback();
      }
      await settle();
    },
    async fingerprintEvent(revision, fingerprints, fingerprint_results = 0, name = "change") {
      fingerprintState = { revision, fingerprints, fingerprint_results };
      await this.event(name, revision);
    },
    async finishFingerprint(expected = 1) {
      assert.ok(![...timers.values()].some(t => t.delay === 2500));
      if (!expected) return;
      vm.runInContext("receiveWorkbench({fingerprints: [], fingerprint_results: (workbenchSnapshot?.fingerprint_results || 0) + 1})", context);
      await settle();
    },
    fireRankingTimer() {
      const [id, timer] = [...timers].find(([, timer]) => timer.delay === 150);
      timers.delete(id);
      timer.callback();
    },
    setNow(time) { now = time; },
    reviews,
    fingerprintSubmissions,
    fingerprintCancellations,
    requests,
    pageStorage,
    node: document.getElementById,
    window,
    dialog() { return document.body.children.find((item) => item.id === "relay-request-dialog"); },
    navigation(page) { return navigation.find((link) => link.dataset.page === page); },
    document,
    context,
    progress: document.getElementById("history-progress"),
    progressSummary: document.getElementById("history-progress-summary"),
    jobList: document.getElementById("detection-job-list"),
    historyRow,
    row(group) { return historyRow(group)?.node; },
    openRow(group) {
      const row = this.row(group);
      assert.ok(row, `history row for group ${group.id}`);
      if (row.parent.hidden) row.parent.parent.querySelector(".history-toggle").click();
      return row;
    },
    selectModel(group, model) {
      const { model: input } = historyRow(group);
      assert.equal(input.disabled, false);
      input.value = model;
      input.dispatchEvent(new Event("input"));
    },
    delayState() {
      const response = deferred();
      nextRead = response;
      return updatedRuns => { runs = updatedRuns; response.resolve(state()); };
    },
    updateState,
    async refresh(...updatedState) {
      await settle();
      updateState(...updatedState);
      document.visibilityState = "visible";
      document.dispatchEvent(new Event("visibilitychange"));
      await settle();
    },
    hide() {
      document.visibilityState = "hidden";
      document.dispatchEvent(new Event("visibilitychange"));
      assert.equal(workbenchTimers().length, 0, "workbench polling pauses while the page is hidden");
    },
    async poll(updatedRuns, delay, updatedConclusions = conclusions) {
      runs = updatedRuns;
      conclusions = updatedConclusions;
      const scheduled = workbenchTimers();
      assert.equal(scheduled.length, 1, "one workbench refresh is scheduled");
      const [[id, timer]] = scheduled;
      timers.delete(id);
      if (delay !== undefined) assert.equal(timer.delay, delay);
      await timer.callback();
      await settle();
    },
  };
}

test("workbench settings hide the legacy proxy and preserve its value when saving timeouts", async () => {
  const page = await generationPage();
  assert.doesNotMatch(indexSource, /旧版代理回滚快照|workspace-proxy-|workspace-upstream-proxy/);
  page.workspaceSettings.proxy_url = "http://127.0.0.1:7890";
  page.node("detection-timeout-open").click();
  await settle();
  assert.ok(page.requests.includes("/api/workspace-settings"));
  assert.equal(page.node("workspace-node-identity").textContent, "node-a · 节点 ID 01234567");
  assert.equal(page.node("detection-total-timeout").value, 10);
  assert.equal(page.node("detection-idle-timeout").value, 120);
  page.node("detection-total-timeout").value = 15;
  const submit = new Event("submit", { cancelable: true });
  page.node("auto-pelican-enabled").checked = true;
  page.node("pelican-timeout-form").dispatchEvent(submit);
  await settle();
  assert.deepEqual(page.workspaceSaves, [{
    proxy_url: "http://127.0.0.1:7890", total_timeout_ms: 900000, idle_timeout_ms: 120000,
  }]);
});

test("作品预览可发起并取消活动模型指纹运行", async () => {
  const current = run(4, primary);
  const page = await generationPage([current], [primary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(4).preview.click();
  await settle();
  const panel = page.node("preview-fingerprint");
  const details = page.node("preview-fingerprint-details");
  assert.equal(panel.hidden, false);
  assert.equal(details.open, false);
  details.open = true;
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.deepEqual(page.fingerprintSubmissions, [{
    work_id: 4, submission_id: "00000000-0000-4000-8000-000000000001",
  }]);
  assert.match(page.node("preview-fingerprint-status").textContent, /采样中/);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  page.node("preview-fingerprint-cancel").click();
  await settle();
  assert.deepEqual(page.fingerprintCancellations, [{ id: 100, work_id: 4 }]);
  assert.match(page.node("preview-fingerprint-status").textContent, /正在取消/);
  const historyReads = () => page.requests.filter(path => path.startsWith("/api/model-fingerprint/runs?") || path.startsWith("/api/workbench/review?"));
  const before = historyReads();
  page.hide();
  await page.refresh([current]);
  assert.deepEqual(historyReads(), before);
  page.node("preview-dialog").close();
});

function groupsPageWithResponder(runs, groups, respond) {
  return generationPage(runs, groups, undefined, undefined, undefined, undefined, false, { respond });
}

test("作品预览：重连漏过整轮旁证时只补本作品历史，不重读路线或评审", async () => {
  const current = run(4, primary);
  const records = [];
  const page = await groupsPageWithResponder([current], [primary], path => {
    if (path === "/api/model-fingerprint/runs?work_id=4") return Response.json(records);
  });
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(4).preview.click();
  await settle();
  const start = page.requests.length;
  records.push(fpRun(18, primary, "cancelled", { work_id: 4, source: "work", batch_id: undefined }));
  await page.fingerprintEvent(7, [], 1, "ready");
  assert.match(page.node("preview-fingerprint-status").textContent, /已取消/);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/changes", "/api/model-fingerprint/runs?work_id=4"]);
  await page.fingerprintEvent(8, [], 1);
  assert.equal(page.requests.slice(start).length, 3);
  page.node("preview-dialog").close();
  await page.fingerprintEvent(9, [], 2);
  assert.deepEqual(page.requests.slice(start + 3), ["/api/workbench/changes"]);
});

test("workspace settings enable combined checks without overwriting other entries", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(page.node("auto-pelican-enabled").checked, false);
  assert.doesNotMatch(indexSource, /auto-pelican-(mode|interval|custom-interval|legacy-note)/);
  page.node("auto-pelican-enabled").checked = true;
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].proxy_url, "");
  assert.equal(page.workspaceSaves[0].auto_pelican_enabled, true);
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, undefined);
});

test("combined checks show rolling validity without sending a legacy timer", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const validity = page.node("auto-pelican-validity");
  assert.match(indexSource, /id="auto-pelican-validity"[^>]*min="5" max="1440" step="1" required/);
  assert.equal(validity.value, "120");
  validity.value = "60";
  page.node("auto-pelican-enabled").checked = true;
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_validity_minutes, 60);
  assert.equal(page.workspaceSaves[0].auto_pelican_mode, undefined);
  assert.equal(page.workspaceSaves[0].auto_pelican_interval_minutes, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_validity_minutes = 60;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(validity.value, "60");
});

test("combined checks share a base threshold and cap cooldown at the current validity", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const threshold = page.node("auto-pelican-request-threshold");
  const cooldown = page.node("auto-pelican-cooldown");
  assert.match(indexSource, /id="auto-pelican-request-threshold"[^>]*min="1" max="4294967295" step="1" required/);
  assert.equal(threshold.value, "200");
  assert.match(indexSource, /id="auto-pelican-cooldown"[^>]*min="1" max="120" step="1" required/);
  assert.equal(cooldown.value, "15");
  assert.equal(cooldown.max, "120");
  const validity = page.node("auto-pelican-validity");
  validity.value = "5";
  validity.dispatchEvent(new Event("input"));
  assert.equal(cooldown.max, "5");
  threshold.value = "4294967295";
  cooldown.value = "5";
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, 4294967295);
  assert.equal(page.workspaceSaves[0].auto_pelican_cooldown_minutes, 5);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_cooldown_minutes = 5;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(cooldown.value, "5");
});

test("combined checks save and restore pending limit independently", async () => {
  const page = await generationPage();
  assert.doesNotMatch(indexSource, /auto-pelican-pass-slowdown|连续过关降频/);
  const limit = page.node("auto-pelican-pending-limit");
  const open = async () => {
    page.node("detection-timeout-open").click();
    await settle();
  };
  const save = async () => {
    page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
    await settle();
    return page.workspaceSaves.at(-1);
  };
  await open();
  assert.match(indexSource, /<div id="auto-pelican-review-fields">/);
  assert.equal(limit.checked, true);
  limit.checked = false;
  const second = await save();
  assert.equal(second.auto_pelican_pending_limit, false);
  assert.equal(second.auto_pelican_pass_slowdown, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_pending_limit = false;
  await open();
  assert.equal(limit.checked, false);
});

test("workspace settings save retry-only changes without overwriting the shared threshold", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  const retries = page.node("auto-pelican-retry-count");
  assert.equal(retries.value, "3");
  const save = async () => {
    page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
    await settle();
    return page.workspaceSaves.at(-1);
  };
  retries.value = "2";
  const updated = await save();
  assert.equal(updated.auto_pelican_retry_count, 2);
  assert.deepEqual(Object.keys(updated).sort(), ["auto_pelican_retry_count", "expected_auto_pelican", "idle_timeout_ms", "proxy_url", "total_timeout_ms"]);
  await save();
  assert.equal(page.workspaceSaves.length, 1, "unchanged settings need no write");
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_retry_count = 10;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(retries.value, "10");
  page.node("auto-pelican-request-threshold").value = "37";
  const trigger = await save();
  assert.equal(trigger.auto_pelican_request_threshold, 37);
  assert.equal(trigger.auto_pelican_enabled, undefined);
  assert.equal(trigger.auto_pelican_retry_count, undefined);
  page.workspaceSettings.auto_pelican_request_threshold = 37;
  retries.value = "0";
  const disabled = await save();
  assert.equal(disabled.auto_pelican_retry_count, 0);
  assert.equal(disabled.auto_pelican_request_threshold, undefined);
  page.node("detection-timeout-close").click();
  page.workspaceSettings.auto_pelican_retry_count = 0;
  page.node("detection-timeout-open").click();
  await settle();
  assert.equal(retries.value, "0");
  retries.value = "";
  retries.dispatchEvent(new Event("input"));
  assert.match(page.node("auto-pelican-saved").textContent, /未保存/);
  assert.equal(page.node("detection-timeout-save").disabled, true);
  page.node("auto-pelican-reset").click();
  assert.equal(retries.value, "0");
});

test("workspace settings share threshold and retry limits even when disabled", async () => {
  const page = await generationPage();
  page.node("detection-timeout-open").click();
  await settle();
  assert.match(indexSource, /id="auto-pelican-retry-count"[^>]*min="0" max="10" step="1" required/);
  const retryNote = indexSource.match(/id="auto-pelican-retry-note"[^>]*>([^<]*)</)?.[1] ?? "";
  assert.match(retryNote, /新安装默认\s*3\s*次/);
  assert.match(retryNote, /升级保留原值/);
  assert.match(retryNote, /\b0\D*不重试/);
  assert.equal(page.node("auto-pelican-request-threshold").value, "200");
  page.node("auto-pelican-request-threshold").value = "37";
  page.node("auto-pelican-retry-count").value = "2";
  page.node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(page.workspaceSaves[0].auto_pelican_mode, undefined);
  assert.equal(page.workspaceSaves[0].auto_pelican_request_threshold, 37);
  assert.equal(page.workspaceSaves[0].auto_pelican_retry_count, 2);
});

test("history cards open request details and use the saved model in the preview heading", async () => {
  const item = { ...run(1, primary), metrics: { input_tokens: 120, cached_tokens: 96, output_tokens: 24, characters: 9, duration_ms: 1400 } };
  const page = await generationPage([item], [primary]);
  page.navigation("groups").click(); await settle();
  page.openRow(primary);
  await settle();
  const card = page.node("history").querySelector(".history-card");
  card.querySelector("button").click(); await settle();
  assert.equal(page.node("run-detail-dialog").open, true);
  assert.match(page.node("run-detail-content").textContent, /gpt-5/);
  assert.match(page.node("run-detail-content").textContent, /120/);
  assert.match(page.node("run-detail-content").textContent, /上游请求 ID未采集/);
  page.node("run-detail-dialog").close();
  item.upstream_request_id = "upstream-fixture-42";
  card.querySelector("button").click(); await settle();
  assert.match(page.node("run-detail-content").textContent, /上游请求 IDupstream-fixture-42/);
  card.querySelector(".history-card-footer").children.find(button => button.textContent === "放大").click();
  assert.equal(page.node("preview-title").textContent, item.model);
});

test("group rankings show one entry per site and group with the selected scope, source, and sample count", async () => {
  const historical = { ...primary, model: "openai/gpt-4.1" };
  const oldest = { ...run(1, historical), judgment: "pass" };
  const olderRanking = deferred();
  const rankedPrimary = { station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name };
  const rankedSecondary = { ...rankedPrimary, group_id: secondary.id, group_name: secondary.name };
  const otherSite = { station_id: 12, station_name: "另一站", group_id: 14, group_name: primary.name };
  const baseRankings = [
    { ...otherSite, multiplier: null, source: "unknown", total: 0, matched: 0, comparable: 0 },
    { ...rankedPrimary, multiplier: 1, ranking_cache_rate: 0.9, source: "estimated", estimated_count: 1, total: 2, matched: 1, comparable: 0 },
    { ...rankedSecondary, multiplier: 0, source: "estimated", estimated_count: 1, total: 3, matched: 2, comparable: 1 },
  ];
  const options = [primary.model, secondary.model, historical.model, "gpt-5.1"];
  const page = await generationPage([oldest, run(2, primary)], [primary, secondary], (query) => {
    if (query.get("period") === "30d" && !query.get("model")) return olderRanking.promise;
    const groups = query.get("model") ? [
      { ...rankedPrimary, multiplier: 0.25, source: "estimated", estimated_count: 1, total: 1, matched: 1, comparable: 1 },
      { ...rankedSecondary, multiplier: 2, source: "estimated", estimated_count: 1, total: 0, matched: 0, comparable: 0 },
    ] : baseRankings;
    return Response.json({ groups, models: options });
  });
  const node = page.node;
  const groupList = () => node("history").children.filter((group) => !group.hidden);
  const value = (group, name) => group.querySelector(`.history-ranking-${name}`).textContent;
  const setFilter = async (id, selected) => {
    node(id).value = selected;
    node(id).dispatchEvent(new Event("change"));
    await settle();
  };
  page.navigation("groups").click();
  await settle();
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=7d&page=1&page_size=10");
  assert.deepEqual(groupList().map((group) => group.querySelector(".history-station").textContent), [station.name, station.name, otherSite.station_name]);
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0", "×1", "—"]);
  assert.deepEqual(groupList().map((group) => value(group, "source")), ["计算倍率 · 80% 基准", "计算倍率 · 80% 基准 · 样本缓存率 90%", "缺少报价"]);
  assert.deepEqual(groupList().map((group) => value(group, "samples")), ["有效样本 1 / 3 笔", "有效样本 1 / 2 笔", "有效样本 0 / 0 笔"]);
  assert.equal(groupList()[1].querySelectorAll(".history-row").length, 1);
  assert.ok(node("history-ranking-model").children.some((option) => option.value === "gpt-5.1"));

  await setFilter("history-ranking-period", "30d");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=30d&page=1&page_size=10");
  await setFilter("history-ranking-model", historical.model);
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=30d&model=openai%2Fgpt-4.1&page=1&page_size=10");
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0.25", "×2"]);
  const row = page.openRow(primary);
  await settle();
  assert.equal(page.historyRow(primary).model.value, primary.model);
  const cards = row.querySelectorAll(".history-card");
  assert.deepEqual(cards.map((card) => card.querySelector(".run-model").textContent), [primary.model, historical.model]);
  assert.equal(cards[1].querySelector(".run-judgment").textContent, "过关");
  cards[1].querySelector(".history-preview").click();
  assert.equal(node("single-preview").src, "/api/runs/1/preview");

  olderRanking.resolve(Response.json({ groups: baseRankings, models: options }));
  await settle();
  assert.deepEqual(groupList().map((group) => value(group, "value")), ["×0.25", "×2"]);
  await setFilter("history-ranking-period", "all");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=all&model=openai%2Fgpt-4.1&page=1&page_size=10");
  await setFilter("history-ranking-model", "");
  assert.equal(page.requests.findLast(path => path.startsWith("/api/group-rankings?")), "/api/group-rankings?period=all&page=1&page_size=10");
  assert.equal(page.historyRow(primary).model.value, primary.model);
});

test("group rankings paginate while preserving the complete multiplier sort order", async () => {
  const manyGroups = Array.from({ length: 55 }, (_, index) => ({
    id: 100 + index, name: `分组 ${String(index).padStart(2, "0")}`, model: primary.model, multiplier: index + 1,
  }));
  const ranked = manyGroups.map((group) => ({
    station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
    multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
  }));
  let changed = false;
  const page = await generationPage([], manyGroups, query => {
    if (changed && query.has("snapshot")) return Response.json({ error: "历史数据已变化，请刷新。" }, { status: 409 });
    const size = Number(query.get("page_size"));
    const start = (Number(query.get("page")) - 1) * size;
    return Response.json({ groups: ranked.slice(start, start + size), models: [primary.model], total: ranked.length, snapshot: "fixed" });
  });
  const lastRanking = () => page.requests.findLast(path => path.startsWith("/api/group-rankings?"));
  page.navigation("groups").click();
  await settle();
  const visible = () => page.node("history").children.filter((group) => !group.hidden);
  assert.equal(visible().length, 10);
  assert.equal(page.node("history").children.length, 10);
  assert.match(page.node("history-pagination-count").textContent, /1–10 \/ 共 55 条/);
  page.node("history-page-next").click();
  await settle();
  assert.match(lastRanking(), /page=2&page_size=10&snapshot=fixed/);
  assert.equal(visible().length, 10);
  assert.equal(page.node("history").children.length, 10);
  assert.match(page.node("history-pagination-count").textContent, /11–20 \/ 共 55 条/);
  page.node("history-page-input").value = "99";
  page.node("history-page-go").click();
  await settle();
  assert.match(lastRanking(), /page=6&page_size=10&snapshot=fixed/);
  assert.equal(visible().length, 5);
  assert.equal(page.node("history").children.length, 5);
  assert.match(page.node("history-pagination-count").textContent, /51–55 \/ 共 55 条/);
  assert.equal(visible()[0].querySelector(".history-group-name").textContent, "分组 50");
  page.node("history-page-size").value = "50";
  page.node("history-page-size").dispatchEvent(new Event("change"));
  await settle();
  assert.match(lastRanking(), /page=1&page_size=50&snapshot=fixed/);
  assert.equal(visible().length, 50);
  assert.match(page.node("history-pagination-count").textContent, /1–50 \/ 共 55 条/);
  assert.equal(page.pageStorage.get("relay-page-size:rankings"), "50");
  changed = true;
  page.node("history-page-next").click();
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /历史数据已变化/);
  assert.equal(visible().length, 0);
  page.node("history-ranking-retry").click();
  await settle();
  assert.match(lastRanking(), /page=1&page_size=50$/);
  assert.equal(visible().length, 50);
  const reopened = await generationPage([], manyGroups, () => Response.json({ groups: ranked, models: [primary.model] }), undefined, page.pageStorage);
  reopened.navigation("groups").click();
  await settle();
  assert.equal(reopened.node("history-page-size").value, "50");
});

test("exclude failed targets but keep unreviewed groups and prior passes", async () => {
  const otherModel = { ...primary, model: secondary.model };
  const otherSite = { ...run(5, primary), station_id: 12, station_name: "另一站", group_id: 14, judgment: "fail" };
  const passed = { ...run(1, primary), judgment: "pass" };
  const pending = run(4, primary);
  const failed = { ...run(3, otherModel), judgment: "fail" };
  const conclusion = (work, latest = work) => ({
    station_id: work.station_id, group_id: work.group_id, model: work.model,
    judgment: work.judgment, judged_run_id: work.id, latest_work_id: latest.id, pending: work !== latest,
  });
  const page = await generationPage([otherSite, pending, failed, passed], [primary, secondary]);
  page.navigation("groups").click();
  await page.refresh([otherSite, pending, failed, passed], [conclusion(passed, pending), conclusion(failed), conclusion(otherSite)]);

  assert.match(indexSource, /隐藏最新判定不过关的分组/);
  const checkbox = page.node("history-passed-only");
  const groups = () => page.node("history").children.filter(group => !group.hidden);
  const model = page.node("history-ranking-model");
  assert.equal(groups().length, 3);
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(groups().length, 1);
  assert.match(groups()[0].textContent, /备用分组/);
  checkbox.checked = false;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.match(groups().find(group => group.textContent.includes(primary.name)).textContent, /上次不过关 · 新作品待判断/);
  page.openRow(primary);
  await settle();
  assert.deepEqual(page.row(primary).querySelectorAll(".history-card").map(card => card.querySelector(".run-model").textContent), [primary.model, otherModel.model, primary.model]);
  checkbox.checked = true;
  model.value = otherModel.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(groups().length, 1);
  assert.match(groups()[0].textContent, /备用分组/);
  checkbox.checked = false;
  checkbox.dispatchEvent(new Event("change"));
  assert.equal(groups().length, 3);
});

test("historical requests cannot override the latest group failure", async () => {
  const failed = { ...run(1, primary), judgment: "fail" };
  const page = await generationPage([failed], [primary], query => {
    const include = query.get("period") === "30d" && !query.has("model");
    return Response.json({ groups: include ? [{
      station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name, total: 1,
    }] : [] });
  });
  page.navigation("groups").click();
  await page.refresh([failed], [{
    station_id: station.id, group_id: primary.id, model: failed.model,
    judgment: "fail", judged_run_id: failed.id, latest_work_id: failed.id,
  }]);
  const filter = page.node("history-passed-only");
  filter.checked = true;
  filter.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "0");
});

test("a ranked group shows its request metrics and opens its latest successful work", async () => {
  const latestWork = run(1, primary);
  const attempts = [2, 3, 4, 5, 6].map((id) => run(id, primary, "timeout")).reverse();
  const page = await generationPage([...attempts, latestWork], [primary], () => Response.json({
    groups: [{
      station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
      multiplier: 0.45, source: "estimated", estimated_count: 1, total: 5, matched: 3, comparable: 1, success_rate: 2 / 3,
      avg_first_byte_ms: 250, avg_duration_ms: 2000, output_tps: 6.7, cache_rate: 0, cache_samples: 2,
    }],
  }));
  page.navigation("groups").click();
  await settle();
  const group = page.node("history").children[0];
  assert.match(group.textContent, /计算倍率 · 80% 基准.*有效样本 1 \/ 5 笔/);
  for (const label of [/成功率66.7%/, /平均首字耗时0.3 秒/, /平均完整耗时2\.0 秒/, /平均输出速度6.7 Token\/秒/, /缓存命中率0%.*2 \/ 5 笔/]) {
    assert.match(group.textContent, label);
  }
  const artwork = group.querySelector(".history-latest-work");
  assert.match(artwork.textContent, /gpt-5-nano/);
  assert.equal(artwork.querySelector("time").dateTime, latestWork.created_at);
  assert.equal(artwork.querySelector("time").textContent, "2026/01/01 08:00:01");
  assert.equal(artwork.querySelector("iframe").src, "/api/runs/1/preview");
  artwork.querySelector("button").click();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.equal(page.node("preview-dialog").open, true);
  page.node("preview-dialog").close();
  const row = page.row(primary);
  const toggle = group.querySelector(".history-toggle");
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  assert.equal(row.querySelector(".history-card"), null);
  toggle.click();
  await settle();
  const history = row.querySelector(".history-track");
  assert.equal(history.querySelectorAll(".history-card").length, 4);
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  assert.equal(row.querySelector(".history-detect"), null);
  assert.equal(row.querySelector(".history-generate").textContent, "生成");
  assert.equal(page.submissions.length, 0);
});

test("group history is lazy, expands independently, survives polling and resets on filter changes", async () => {
  const first = run(1, primary);
  const second = run(2, secondary);
  const page = await generationPage([first, second], [primary, secondary]);
  page.navigation("groups").click();
  await settle();
  const history = page.node("history");
  const [a, b] = history.querySelectorAll(".history-toggle");
  const cards = () => history.querySelectorAll(".history-card");
  assert.equal(page.node("history-count").textContent, "2");
  assert.equal(cards().length, 0);
  a.click();
  await settle();
  const firstCard = cards()[0];
  b.click();
  await settle();
  assert.equal(cards().length, 2);
  await page.refresh([first, second, run(3, secondary)]);
  assert.equal(cards()[0], firstCard);
  assert.equal(cards().length, 3);
  b.click();
  await settle();
  assert.equal(cards().length, 1);
  assert.equal(a.getAttribute("aria-expanded"), "true");
  assert.equal(b.getAttribute("aria-expanded"), "false");
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  assert.equal(a.getAttribute("aria-expanded"), "false");
  assert.equal(cards().length, 0);
});

test("one group track keeps both models' cards and judgments when the generation model changes", async () => {
  const alternative = { ...primary, model: "gpt-5.1" };
  const history = [
    { ...run(1, primary), judgment: "fail" },
    run(2, alternative),
    { ...run(3, primary), judgment: "pass" },
    { ...run(4, alternative), judgment: "fail" },
    run(5, primary),
    run(6, alternative),
  ];
  const group = { ...primary, models: [primary.model, alternative.model] };
  const page = await generationPage(history, [group]);
  await page.refresh(history, [
    { station_id: station.id, group_id: primary.id, model: primary.model, judgment: "pass", latest_work_id: 5, pending: true },
    { station_id: station.id, group_id: primary.id, model: alternative.model, judgment: "fail", latest_work_id: 6, pending: true },
  ]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const row = page.historyRow(group);
  const previewURLs = () => row.track.querySelectorAll("iframe").map((frame) => frame.src);
  const judgments = () => row.track.querySelectorAll(".run-judgment").map((label) => label.textContent);
  assert.deepEqual(previewURLs(), [6, 5, 4, 3].map((id) => `/api/runs/${id}/preview`));
  assert.deepEqual(judgments(), ["待判断", "待判断", "不过关", "过关"]);
  assert.match(row.conclusion.textContent, /上次过关/);
  assert.match(row.more.textContent, /显示更早记录/);
  row.more.click();
  await settle();
  assert.deepEqual(previewURLs(), [6, 5, 4, 3, 2, 1].map((id) => `/api/runs/${id}/preview`));

  const oldFrame = row.cards.get(1).node.querySelector("iframe");
  row.track.scrollLeft = 180;
  page.selectModel(group, alternative.model);
  assert.match(row.conclusion.textContent, /上次不过关/);
  assert.equal(row.track.scrollLeft, 180);
  assert.equal(row.cards.get(1).node.querySelector("iframe"), oldFrame);
  assert.equal(row.track.children.length, 6);
  row.cards.get(1).preview.click();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.match(page.node("preview-judgment").textContent, /不过关/);
});

test("generation picker opens the full group list and filters only while typing", async () => {
  const astra = "openai/GPT6.3Astra";
  const group = { ...primary, models: [
    primary.model, "gpt-6.2-astra", "gpt-6.3-mini", "gpt-5.9", astra, "gpt-5.10",
    "gpt-6.3-sol", "gpt-6.3-image", "gpt-5-2026-01-01", astra, "claude-sonnet",
  ] };
  const page = await generationPage([], [group, { ...secondary, models: [secondary.model] }]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const { model, options, generate } = page.historyRow(group);
  const visible = () => options.children.filter(item => !item.hidden).map(item => item.textContent);
  const key = key => model.dispatchEvent(Object.assign(new Event("keydown", { cancelable: true }), { key }));
  model.dispatchEvent(new Event("focus"));
  model.click();
  assert.equal(model.getAttribute("aria-expanded"), "true");
  assert.equal(model.value, primary.model);
  assert.deepEqual(visible(), [astra, "gpt-6.3-mini", "gpt-6.3-sol", "gpt-6.2-astra",
    "gpt-5.10", "gpt-5.9", primary.model, "gpt-5-2026-01-01"]);
  page.selectModel(group, "ASTRA");
  assert.deepEqual(visible(), [astra, "gpt-6.2-astra"]);
  key("ArrowUp");
  assert.equal(model.getAttribute("aria-activedescendant"), options.children[3].id);
  await page.refresh([]);
  key("ArrowDown");
  key("Enter");
  assert.equal(model.value, astra);
  assert.equal(options.hidden, true);
  assert.equal(page.submissions.length, 0);
  model.click();
  assert.equal(visible().length, 8);
  key("Escape");
  assert.equal(options.hidden, true);
  assert.equal(model.value, astra);
  model.click();
  options.children[1].click();
  assert.equal(model.value, "gpt-6.3-mini");
  model.click();
  options.children[0].click();
  generate.click();
  assert.equal(page.submissions[0].body.model, astra);
  assert.equal(options.hidden, true);
});

test("only thumbnails suppress scrolling and retain their sandbox", async () => {
  const page = await generationPage([run(1, primary)]);
  page.openRow(primary);
  await settle();
  const frames = page.node("history").querySelectorAll("iframe");
  assert.equal(frames.length, 2);
  for (const frame of frames) {
    assert.equal(frame.getAttribute("scrolling"), "no");
    assert.equal(frame.getAttribute("sandbox"), "allow-scripts");
  }
  page.row(primary).querySelector(".history-preview").click();
  assert.equal(page.node("single-preview").getAttribute("scrolling"), null);
});

test("only saving changes the selected group default", async () => {
  const alternative = "gpt-5.1";
  const manual = "gpt-5.2-codex";
  const group = { ...primary, models: [primary.model, alternative, "gpt-image-1", "gpt-5-realtime"] };
  const page = await generationPage([], [group, secondary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  page.openRow(secondary);
  await settle();
  const row = page.historyRow(group);
  const otherRow = page.historyRow(secondary);
  assert.equal(row.model.value, primary.model);
  assert.equal(otherRow.model.value, secondary.model);
  assert.deepEqual(row.options.children.map((option) => option.textContent).sort(), [alternative, primary.model].sort());

  page.selectModel(group, "gpt-5-realtime");
  assert.equal(row.generate.disabled, true);
  assert.equal(row.saveDefault.disabled, true);
  page.selectModel(group, alternative);
  row.generate.click();
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: primary.id, model: alternative });
  assert.deepEqual(page.defaultSaves, []);
  assert.equal(row.model.disabled, true);
  assert.equal(row.saveDefault.disabled, true);
  assert.equal(otherRow.model.disabled, false);
  page.updateState([run(1, { ...primary, model: alternative })]);
  page.submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  await settle();
  assert.equal(row.model.value, alternative);
  assert.equal(row.model.disabled, false);
  page.selectModel(group, manual);
  row.saveDefault.click();
  await settle();
  assert.deepEqual(page.defaultSaves, [{ station_id: station.id, group_id: primary.id, model: manual, expected: "" }]);
  assert.equal(row.model.value, manual);
  assert.equal(otherRow.model.value, secondary.model);
  assert.equal(row.defaultNote.hidden, false);
  assert.match(row.defaultNote.textContent, /模型/);
  assert.deepEqual(row.options.children.map((option) => option.textContent).sort(), [alternative, primary.model].sort());
  const syncedGroup = { ...group, model: alternative, models: [alternative], default_generation_model: manual };
  const freshPage = await generationPage([], [syncedGroup, secondary]);
  freshPage.navigation("groups").click();
  await settle();
  freshPage.openRow(syncedGroup);
  await settle();
  assert.equal(freshPage.historyRow(syncedGroup).model.value, manual);
  assert.equal(freshPage.historyRow(syncedGroup).defaultNote.hidden, false);
  assert.match(freshPage.historyRow(syncedGroup).defaultNote.textContent, /未找到/);
  assert.equal(freshPage.historyRow(secondary).model.value, secondary.model);
});

test("a rejected save retains the temporary model and leaves the saved default intact", async () => {
  const group = { ...primary, default_generation_model: "gpt-5.1" };
  const page = await generationPage([], [group]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  const row = page.historyRow(group);
  page.selectModel(group, "gpt-5.2");
  page.rejectDefault("暂时无法保存。");
  row.saveDefault.click();
  await settle();
  assert.equal(row.feedback.textContent, "暂时无法保存。");
  assert.equal(row.model.value, "gpt-5.2");
  assert.equal(row.saveDefault.disabled, false);
  assert.equal(row.generate.disabled, false);
  assert.match(row.defaultNote.textContent, /gpt-5\.1/);
  assert.deepEqual(page.submissions, []);
  assert.equal(page.historyRow(group).model.value, "gpt-5.2");
});

test("group detection expands the model selector without submitting", async () => {
  const first = { ...run(1, primary), judgment: "pass" };
  const second = run(2, { ...primary, model: secondary.model });
  const page = await generationPage([first, second], [primary]);
  page.navigation("groups").click();
  await page.refresh([first, second], [first, second].map(work => ({
    station_id: work.station_id, group_id: work.group_id, model: work.model,
    judgment: work.judgment, latest_work_id: work.id,
  })));
  const group = page.node("history").children[0];
  const count = group.querySelector(".history-passed-count");
  const judgment = group.querySelector(".history-judgment");
  const detect = group.querySelector(".history-group-detect");
  assert.equal(count.textContent, "1 个模型过关");
  assert.equal(count.hidden, false);
  assert.equal(judgment.textContent, "上次过关 · 新作品待判断");
  assert.equal(detect.textContent, "检测");
  assert.equal(group.querySelector(".history-group-models").hidden, true);
  detect.click();
  await settle();
  assert.equal(group.querySelector(".history-group-models").hidden, false);
  assert.equal(page.document.activeElement, page.historyRow(primary).model);
  assert.equal(page.historyRow(primary).model.value, primary.model);
  assert.equal(page.submissions.length, 0);
  page.openRow(primary);
  await settle();
  page.selectModel(primary, secondary.model);
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(count.hidden, true);
  assert.equal(judgment.textContent, "上次过关 · 新作品待判断");
  detect.click();
  assert.equal(page.historyRow(primary).model.value, secondary.model);
  assert.equal(page.submissions.length, 0);
});

test("the latest group work compares absolute generation times and breaks ties by ID", async () => {
  const mini = { ...primary, model: secondary.model };
  const other = { ...primary, model: "gpt-5.1" };
  const earlierWithLaterOffset = { ...run(4, mini), created_at: "2026-01-01T10:00:00+09:00" };
  const winner = { ...run(3, primary), created_at: "2026-01-01T02:00:00Z" };
  const tied = { ...run(2, other), created_at: "2026-01-01T11:00:00+09:00" };
  const page = await generationPage([earlierWithLaterOffset, winner, tied], [primary]);
  page.navigation("groups").click();
  await settle();

  const artwork = page.node("history").querySelector(".history-latest-work");
  assert.equal(artwork.querySelector("time").dateTime, winner.created_at);
  artwork.querySelector("button").click();
  assert.equal(page.node("single-preview").src, "/api/runs/3/preview");
});

test("opening a group's request details returns to the same reviewed ranking and scroll position", async () => {
  const work = { ...run(1, primary), judgment: "pass" };
  const from = "2026-11-11T04:56:00.123456Z";
  const expected = { station_id: String(station.id), group_id: String(primary.id), model: primary.model, from, exclude_failed: "true" };
  const ranking = {
    station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
    multiplier: 0.45, source: "estimated", estimated_count: 1, total: 1, comparable: 1,
  };
  const page = await generationPage([work], [primary],
    () => Response.json({ groups: [ranking], from }), (query) => {
      assert.deepEqual(Object.fromEntries(query), expected);
      return Response.json({ requests: [{
        id: "ranked-request", model: primary.model, protocol: "responses", status: "success",
        station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
        started_at: "2026-12-11T04:56:00Z", first_byte_ms: 250,
      }] });
    });
  page.navigation("groups").click();
  await page.refresh([work], [{
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: work.id, latest_work_id: work.id,
  }]);
  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  const model = page.node("history-ranking-model");
  model.value = primary.model;
  model.dispatchEvent(new Event("change"));
  const checkbox = page.node("history-passed-only");
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();

  page.window.scrollTo(0, 420);
  const group = page.node("history").children[0];
  const button = (node, text) => node.querySelectorAll("button").find((item) => item.textContent === text);
  group.querySelector(".history-toggle").click();
  button(group, "查看请求").click();
  await settle();
  const requests = page.node("relay-channel-requests");
  assert.equal(page.node("page-groups").hidden, true);
  assert.equal(page.node("page-channel-requests").hidden, false);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  assert.match(requests.textContent, /近 30 天/);
  assert.match(requests.textContent, /首字耗时.*0.3 秒/);
  button(requests, "查看详情").click();
  const dialog = page.dialog();
  assert.equal(dialog.open, true);
  assert.match(dialog.textContent, /ranked-request/);
  button(dialog, "查看模型当前路由").click();
  await settle();
  assert.equal(page.node("page-models").hidden, false);
  assert.equal(page.requests.includes("/api/codex/routes"), false);
  page.node("return-to-request").click();
  assert.equal(dialog.open, true);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  button(dialog, "返回分组列表").click();

  assert.equal(dialog.open, false);
  assert.equal(page.node("page-channel-requests").hidden, true);
  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.navigation("groups").getAttribute("aria-current"), "page");
  assert.equal(period.value, "30d");
  assert.equal(model.value, primary.model);
  assert.equal(checkbox.checked, true);
  assert.equal(page.window.scrollY, 420);
  assert.equal(group.hidden, false);
  assert.equal(group.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
});

test("a first failure refreshes filtered rankings and the request filter travels on each page", async () => {
  const reviewed = { ...run(3, primary), judgment: "pass" };
  const next = run(2, { ...primary, model: secondary.model });
  const conclusion = (work, judgment) => ({
    station_id: station.id, group_id: primary.id, model: work.model,
    judgment, judged_run_id: judgment ? work.id : null, latest_work_id: work.id, pending: !judgment,
  });
  const base = {
    station_id: station.id, station_name: station.name, group_id: primary.id, group_name: primary.name,
    source: "estimated", estimated_count: 1,
  };
  let newlyFailed = false;
  const page = await generationPage([reviewed, next], [primary], (query) => {
    const filtered = query.get("exclude_failed") === "true";
    const total = filtered && newlyFailed ? 1 : 2;
    return Response.json({ groups: [{ ...base, total, comparable: total, multiplier: total / 10 }] });
  }, (query) => {
    assert.equal(query.get("exclude_failed"), "true");
    if (query.has("before_id")) {
      assert.equal(query.get("before_id"), "first-page");
      assert.equal(query.get("before_time"), "2026-12-10T02:00:00Z");
      return Response.json({ requests: [], has_more: false });
    }
    return Response.json({ has_more: true, requests: [{
      id: "first-page", status: "success", model: primary.model, started_at: "2026-12-10T02:00:00Z",
    }] });
  });
  await page.refresh([reviewed, next], [conclusion(reviewed, "pass"), conclusion(next, null)]);
  page.navigation("groups").click();
  await settle();
  const checkbox = page.node("history-passed-only");
  const row = page.node("history").children[0];
  const multiplier = row.querySelector(".history-ranking-value");
  assert.equal(multiplier.textContent, "×0.2");
  checkbox.checked = true;
  checkbox.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(multiplier.textContent, "×0.2");
  newlyFailed = true;
  await page.poll([reviewed, { ...next, judgment: "fail" }], undefined, [conclusion(reviewed, "pass"), conclusion(next, "fail")]);
  assert.equal(multiplier.textContent, "×0.1");
  row.querySelectorAll("button").find(button => button.textContent === "查看请求").click();
  await settle();
  const more = page.node("relay-channel-requests").querySelectorAll("button").find(button => button.textContent === "加载更多请求");
  assert.equal(more.hidden, false);
  more.click();
  await settle();
  assert.equal(more.hidden, true);
});

test("returning from group requests reloads ranking invalidated by station changes", async () => {
  const changed = { ...primary, name: "更新后的分组", multiplier: 0.35 };
  const updatedRanking = deferred();
  let group = primary;
  const rankings = () => Response.json({
    groups: [{
      station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
      multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
    }],
    models: [group.model],
  });
  const page = await generationPage([], [primary], () => group === primary ? rankings() : updatedRanking.promise,
    () => Response.json({ requests: [] }));
  page.navigation("groups").click();
  await settle();
  const row = page.node("history").children[0];
  const viewRequests = row.querySelectorAll("button").find(button => button.textContent === "查看请求");
  let anchorPosition = 500;
  let focusRestored = false;
  viewRequests.getBoundingClientRect = () => ({ top: anchorPosition - page.window.scrollY });
  viewRequests.focus = () => { focusRestored = true; };
  page.window.scrollTo(0, 420);
  viewRequests.click();
  await settle();
  assert.equal(page.node("page-channel-requests").hidden, false);
  group = changed;
  page.updateState([], [], [changed]);
  page.node("relay-channel-requests").querySelectorAll("button")
    .find(button => button.textContent === "返回分组列表").click();
  await settle();
  assert.equal(focusRestored, false);
  anchorPosition = 750;
  updatedRanking.resolve(rankings());
  await settle();

  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.window.scrollY, 670);
  assert.equal(focusRestored, true);
  assert.equal(row.querySelector(".history-ranking-value").textContent, "×0.35");
  assert.equal(viewRequests.hidden, false);
});

test("station updates replace a pending ranking of the same scope and ignore its delayed results", async () => {
  const previousResponse = deferred();
  const updatedResponse = deferred();
  const readSignals = [];
  const updated = { ...primary, name: "更新后的分组", multiplier: 0.35 };
  const response = (groups) => Response.json({
    groups: groups.map((group) => ({
      station_id: station.id, station_name: station.name, group_id: group.id, group_name: group.name,
      multiplier: group.multiplier, source: "estimated", estimated_count: 1, total: 0, comparable: 0,
    })),
    models: [primary.model, secondary.model],
  });
  const page = await generationPage([], [primary, secondary], (query, signal) => {
    readSignals.push(signal);
    if (readSignals.length > 2) return Response.json({ error: "排名暂不可用。" }, { status: 503 });
    return readSignals.length === 1 ? previousResponse.promise : updatedResponse.promise;
  }, undefined, undefined, undefined, true);
  const history = page.node("history");
  const sources = () => history.querySelectorAll(".history-ranking-source").map((node) => node.textContent);
  const names = () => history.querySelectorAll(".history-group-name").map((node) => node.textContent);

  page.navigation("groups").click();
  assert.equal(history.hidden, true);
  assert.deepEqual(sources(), []);
  assert.equal(page.node("history-ranking-status").hidden, true);
  page.fireRankingTimer();
  assert.match(page.node("history-ranking-status").textContent, /正在读取/);
  await page.refresh([], [], [updated]);
  assert.equal(readSignals.length, 2);
  assert.equal(readSignals[0].aborted, true);
  assert.deepEqual(names(), []);
  assert.deepEqual(summaryReads(page), []);

  updatedResponse.resolve(response([updated]));
  await settle();
  previousResponse.resolve(response([primary, secondary]));
  await settle();
  assert.deepEqual(names(), [updated.name]);
  assert.deepEqual(sources(), ["计算倍率 · 80% 基准"]);
  assert.equal(history.querySelector(".history-ranking-value").textContent, "×0.35");

  page.node("history-ranking-retry").click();
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /当前显示上次结果/);
  assert.equal(history.querySelector(".history-ranking-value").textContent, "×0.35");

  const period = page.node("history-ranking-period");
  period.value = "30d";
  period.dispatchEvent(new Event("change"));
  await settle();
  assert.match(page.node("history-ranking-status").textContent, /读取分组倍率排名失败/);
  assert.equal(page.node("history-ranking-retry").hidden, false);
  assert.equal(history.querySelector(".history-ranking").hidden, true);
  assert.deepEqual(sources(), ["缺少报价"]);
});

test("the workbench exposes import, direct routing and generation controls without target-channel controls", async () => {
  assert.match(indexSource, /id="relay-browser-connect"/);
  assert.match(indexSource, /data-page="models"[^\n]*>模型与接入</);
  assert.match(indexSource, /data-page="groups"/);
  assert.match(indexSource, /id="page-groups"/);
  assert.match(indexSource, /id="default-model-open"/);
  assert.match(indexSource, /id="detection-prompt"/);
  assert.match(indexSource, /id="detection-back"/);
  assert.match(indexSource, /id="detection-groups"/);
  assert.doesNotMatch(indexSource, /data-page="detection"|id="page-detection"|id="detection-form"/);
  assert.match(indexSource, /src="\/detection\.js" defer/);
  assert.match(indexSource, /id="codex-relay-models"/);
  assert.doesNotMatch(indexSource, /channel-settings|channel-target|history-channel|New API 渠道/);

  const page = await generationPage([run(1, primary)]);
  assert.equal(page.navigation("detection"), undefined);
  assert.deepEqual(page.startupRequests.filter(path => path.startsWith("/api/workbench/")), ["/api/workbench/config"]);
  assert.ok(page.streamPaths.includes("/api/codex/active-requests/events?scope=current"));
  for (const name of ["overview/live", "overview/period", "relay-settings"]) {
    assert.equal(page.startupRequests.filter(path => path.split("?")[0] === `/api/codex/${name}`).length, 1);
  }
  const row = page.openRow(primary);
  await settle();
  assert.equal(page.requests.includes("/api/state"), false);
  assert.equal(page.requests.filter(p => p === "/api/workbench/config").length, 1);
  assert.equal(row.querySelector(".history-generate").hidden, false);
  assert.equal(row.querySelector(".history-preview").querySelector("iframe").src, "/api/runs/1/preview");
  assert.doesNotMatch(row.textContent, /切到此分组|使用中/);
});

test("station workspace rows expose batch, group, and egress state and keep search filters local", async () => {
  const page = await generationPage([], [primary]);
  vm.runInContext("workspaceDataPage = 'stations'", page.context);
  await page.refresh();
  const rows = page.node("station-rows").children;
  assert.equal(rows.length, 1);
  assert.deepEqual(rows[0].children.map(cell => cell.attributes.get("data-label")), ["站点", "可用分组", "出站方式", "最近更新", "操作"]);
  assert.equal(rows[0].children[1].textContent, "1 / 1");
  assert.equal(rows[0].children[2].textContent, "直连");
  assert.equal(rows[0].children[3].textContent, "暂无更新记录");
  assert.equal(rows[0].children[4].children[0].textContent, "同步");
  assert.equal(rows[0].children[4].children[1].textContent, "设置");
  const search = page.node("station-search");
  search.value = "absent";
  search.dispatchEvent(new Event("input"));
  assert.equal(rows[0].hidden, true);
  assert.match(page.node("station-list-empty").textContent, /没有匹配的站点/);
  search.value = "测试";
  search.dispatchEvent(new Event("input"));
  page.node("station-egress-filter").value = "proxy";
  page.node("station-egress-filter").dispatchEvent(new Event("change"));
  assert.equal(rows[0].hidden, true);
  page.node("station-egress-filter").value = "direct";
  page.node("station-egress-filter").dispatchEvent(new Event("change"));
  assert.equal(rows[0].hidden, false);
});

test("generation opens the first card immediately and keeps that card and both scroll positions through polling", async () => {
  const history = [run(2, primary), run(1, primary), run(4, secondary), run(3, secondary)];
  const page = await generationPage(history, [primary, secondary]);
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const otherTrack = page.openRow(secondary).querySelector(".history-track");
  await settle();
  const oldCard = track.firstElementChild;
  const generate = row.querySelector(".history-generate");
  track.scrollLeft = 240;
  otherTrack.scrollLeft = 180;

  generate.click();

  assert.equal(page.submissions.length, 1);
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: primary.id, model: primary.model });
  assert.equal(track.scrollLeft, 0);
  assert.equal(otherTrack.scrollLeft, 180);
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");
  assert.ok(card.querySelector(".history-preview").querySelector(".run-placeholder"));
  assert.equal(track.children.length, 3);
  assert.ok(track.children[1] === oldCard);
  generate.click();
  assert.equal(page.submissions.length, 1);

  track.scrollLeft = 175;
  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ ids: [5] }, { status: 202 }));
  await settle();
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "已受理");
  assert.equal(track.scrollLeft, 175);

  const active = [run(5, primary, "running"), ...history];
  releaseState(active);
  await settle();
  await page.poll(active);
  assert.ok(track.firstElementChild === card);
  assert.equal(track.children.length, 3);
  assert.equal(track.scrollLeft, 175);
  assert.equal(otherTrack.scrollLeft, 180);

  track.scrollLeft = 230;
  await page.poll([run(5, primary), ...history]);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "已完成");
  assert.equal(card.querySelector("iframe").src, "/api/runs/5/preview");
  assert.equal(track.children.length, 3);
  assert.ok(track.children[1] === oldCard);
  assert.equal(track.scrollLeft, 230);
  assert.equal(otherTrack.scrollLeft, 180);
  assert.equal(generate.disabled, false);
});

test("an empty row shows the first submission and restores the empty state after rejection", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const empty = row.querySelector(".history-empty");
  const generate = row.querySelector(".history-generate");
  assert.equal(track.hidden, true);
  assert.equal(empty.hidden, false);

  generate.click();
  assert.equal(track.hidden, false);
  assert.equal(empty.hidden, true);
  assert.equal(track.children.length, 1);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "正在提交…");

  const reason = "该分组的 GPT 模型已变更。";
  page.submissions[0].resolve(Response.json({ error: reason }, { status: 400 }));
  await settle();
  assert.equal(track.children.length, 0);
  assert.equal(track.hidden, true);
  assert.equal(empty.hidden, false);
  const feedback = row.querySelectorAll(".history-row-feedback");
  assert.ok(feedback.some(node => !node.hidden && node.textContent === reason));
  assert.equal(generate.disabled, false);
});

test("an accepted generation displays the failure reason on the same card", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();
  const card = track.firstElementChild;
  assert.ok(card);

  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  await settle();
  releaseState([run(1, primary, "running")]);
  await settle();

  const reason = "上游请求超时。";
  await page.poll([run(1, primary, "error", reason)]);
  assert.equal(track.children.length, 1);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "失败");
  assert.equal(card.querySelector(".history-preview").textContent, reason);
  assert.equal(row.querySelector(".history-generate").disabled, false);
});

test("streaming cards show receipt and advance local timing during silent polls", async () => {
  const old = run(1, primary);
  const started = Date.parse("2026-01-01T00:00:02Z");
  const waiting = {
    ...run(2, primary, "running"),
    metrics: { started_at_ms: started, first_text_ms: null, last_output_at_ms: null, characters: 0 },
  };
  const page = await generationPage([old]);
  const track = page.openRow(primary).querySelector(".history-track");
  await settle();
  const oldPreview = track.firstElementChild.querySelector("iframe");
  assert.equal(track.firstElementChild.querySelector(".run-metrics").hidden, true);
  page.setNow(started + 1000);
  await page.poll([waiting, old], 30000);

  const card = track.firstElementChild;
  const metrics = card.querySelector(".run-metrics");
  const readMetrics = () => metrics.children.map((field) => field.children.map((part) => part.textContent));
  assert.equal(card.querySelector(".run-status").textContent, "等待模型输出");
  assert.equal(metrics.hidden, false);
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "—"], ["已用时间", "1.0 秒"], ["已接收字符", "0"], ["最近输出", "—"],
  ]);

  await page.poll([{ ...waiting, metrics: { ...waiting.metrics, characters: 2 } }, old], 2000);
  assert.equal(card.querySelector(".run-status").textContent, "等待模型输出");

  const streaming = {
    ...waiting,
    metrics: { ...waiting.metrics, first_text_ms: 1500, last_output_at_ms: started + 2000, characters: 1234 },
  };
  page.setNow(started + 3000);
  await page.poll([streaming, old], 2000);
  assert.equal(card.querySelector(".run-status").textContent, "正在生成");
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["已用时间", "3.0 秒"], ["已接收字符", "1,234"], ["最近输出", "1.0 秒前"],
  ]);
  page.setNow(started + 5000);
  await page.poll([streaming, old], 2000);
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["已用时间", "5.0 秒"], ["已接收字符", "1,234"], ["最近输出", "3.0 秒前"],
  ]);

  const finished = { ...streaming, status: "success", metrics: { ...streaming.metrics, duration_ms: 5200, output_tokens: 876 } };
  await page.poll([finished, old], 2000);
  assert.equal(track.firstElementChild, card);
  assert.equal(track.children[1].querySelector("iframe"), oldPreview);
  assert.equal(card.querySelector("iframe").src, "/api/runs/2/preview");
  assert.deepEqual(readMetrics(), [
    ["首字耗时", "1.5 秒"], ["总耗时", "5.2 秒"], ["正文字数", "1,234"], ["输出 Token", "876"],
  ]);
});

test("a state read that sees the new run before the submission response keeps one card for it", async () => {
  const history = run(1, primary);
  const page = await generationPage([history]);
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");

  const active = [run(2, primary, "running"), history];
  await page.refresh(active);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");
  assert.equal(track.children.length, 2);

  page.submissions[0].resolve(Response.json({ ids: [2] }, { status: 202 }));
  await settle();
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector(".run-status").textContent, "生成中");
  assert.equal(track.children.length, 2);

  await page.poll([run(2, primary), history]);
  assert.ok(track.firstElementChild === card);
  assert.equal(card.querySelector("iframe").src, "/api/runs/2/preview");
  assert.equal(track.children.length, 2);
});

test("a conflicting submission reports rejection and shows the active run from the workbench state", async () => {
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  const generate = row.querySelector(".history-generate");
  generate.click();
  const card = track.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "正在提交…");

  const reason = "该分组已有生成任务。";
  const releaseState = page.delayState();
  page.submissions[0].resolve(Response.json({ error: reason, code: "group_run_active" }, { status: 409 }));
  await settle();
  assert.equal(track.children.length, 0);
  assert.ok(row.querySelectorAll(".history-row-feedback").some(node => !node.hidden && node.textContent === reason));

  releaseState([run(1, primary, "running")]);
  await settle();
  assert.equal(track.children.length, 1);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "生成中");
  assert.equal(generate.disabled, true);
});

test("waiting pelican demand shows merged reasons without blocking manual generation", async () => {
  const page = await generationPage();
  const demand = { station_id: station.id, group_id: primary.id, model: primary.model, reasons: ["expired", "count"] };
  await page.refresh([], [], [primary], [demand]);
  assert.equal(page.progress.hidden, false);
  assert.equal(page.progressSummary.textContent, "1 个组合待测");
  assert.equal(page.jobList.children.length, 1);
  assert.match(page.jobList.firstElementChild.textContent, /测试站.*主分组.*gpt-5-nano.*检测过期.*请求量达标/);
  assert.equal(page.openRow(primary).querySelector(".history-generate").disabled, false);
  await settle();
  await page.refresh([]);
  assert.equal(page.progress.hidden, true);
});

test("separate workbench sessions follow the same queued run through completion", async () => {
  const pages = await Promise.all([generationPage(), generationPage()]);
  const tracks = pages.map(page => page.openRow(primary).querySelector(".history-track"));
  await settle();
  for (const page of pages) page.openRow(primary).querySelector(".history-generate").click();
  await settle();
  const cards = tracks.map(track => track.firstElementChild);
  const queued = [run(1, primary, "queued")];
  const releases = pages.map(page => page.delayState());
  pages[0].submissions[0].resolve(Response.json({ ids: [1] }, { status: 202 }));
  pages[1].submissions[0].resolve(Response.json({ error: "该分组已有生成任务。", code: "group_run_active" }, { status: 409 }));
  await settle();
  for (const release of releases) release(queued);
  await settle();

  for (const [index, page] of pages.entries()) {
    const track = tracks[index];
    const card = track.firstElementChild;
    const generate = page.openRow(primary).querySelector(".history-generate");
  await settle();
    assert.equal(track.children.length, 1);
    if (index === 0) assert.equal(card, cards[0]);
    else assert.notEqual(card, cards[1]);
    assert.equal(card.querySelector(".run-status").textContent, "排队中");
    assert.equal(page.progress.tagName, "DETAILS");
    assert.equal(page.progressSummary.tagName, "SUMMARY");
    assert.equal(page.progressSummary.id, "history-progress-summary");
    assert.equal(page.progressSummary.textContent, "1 个任务排队中");
    assert.equal(page.jobList.tagName, "UL");
  assert.ok(page.jobList.children.some((item) => /主分组.*gpt-5-nano.*排队中/.test(item.textContent)));
    assert.equal(generate.disabled, true);

    const running = [run(1, primary, "running")];
    await page.poll(running, 2000);
    assert.equal(card.querySelector(".run-status").textContent, "生成中");
    assert.equal(page.progressSummary.textContent, "1 个任务生成中");
    assert.ok(page.jobList.children.some((item) => /主分组.*gpt-5-nano.*生成中/.test(item.textContent)));

    await page.poll([run(1, primary)], 2000);
    assert.equal(track.children.length, 1);
    assert.equal(track.firstElementChild, card);
    assert.equal(card.querySelector("iframe").src, "/api/runs/1/preview");
    assert.equal(page.progress.hidden, true);
    assert.equal(generate.disabled, false);
  }
});

test("an idle page discovers remote runs and preserves visible cards and scroll positions", async () => {
  const history = [run(4, primary), run(3, primary), run(2, primary), run(1, primary), run(5, secondary)];
  const page = await generationPage(history, [primary, secondary]);
  const row = page.openRow(primary);
  await settle();
  const generate = row.querySelector(".history-generate");
  const track = row.querySelector(".history-track");
  const otherTrack = page.openRow(secondary).querySelector(".history-track");
  await settle();
  const previews = track.querySelectorAll("iframe");
  track.scrollLeft = 243;
  otherTrack.scrollLeft = 65;

  const failedRun = run(6, primary, "running");
  const successfulRun = run(7, secondary, "queued");
  await page.poll([failedRun, successfulRun, ...history], 30000);
  const card = track.firstElementChild;
  const otherCard = otherTrack.firstElementChild;
  assert.equal(card.querySelector(".run-status").textContent, "生成中");
  assert.equal(otherCard.querySelector(".run-status").textContent, "排队中");
  assert.equal(page.progressSummary.textContent, "1 个任务排队中 · 1 个任务生成中");
  assert.ok(page.jobList.children.some((item) => /主分组/.test(item.textContent)));
  assert.ok(page.jobList.children.some((item) => /备用分组/.test(item.textContent)));
  assert.equal(generate.disabled, true);
  assert.deepEqual(track.querySelectorAll("iframe"), previews);

  const failed = run(6, primary, "error", "上游请求超时。");
  const successful = run(7, secondary);
  await page.poll([failed, successful, ...history], 2000);
  assert.equal(track.firstElementChild, card);
  assert.equal(otherTrack.firstElementChild, otherCard);
  assert.equal(card.querySelector(".history-preview").textContent, failed.error);
  assert.equal(otherCard.querySelector("iframe").src, "/api/runs/7/preview");
  assert.deepEqual(track.querySelectorAll("iframe"), previews);
  assert.equal(track.scrollLeft, 243);
  assert.equal(otherTrack.scrollLeft, 65);
  assert.equal(generate.disabled, false);

  await page.poll([run(8, primary, "queued"), failed, successful, ...history], 30000);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "排队中");
  assert.equal(generate.disabled, true);

  page.hide();
  await page.refresh([run(8, primary), failed, successful, ...history]);
  assert.equal(track.firstElementChild.querySelector("iframe").src, "/api/runs/8/preview");
  assert.equal(generate.disabled, false);
});

test("a conflicting older-model run appears in the same group track and locks its generation controls", async () => {
  const olderModel = { ...primary, model: "gpt-4.1" };
  const page = await generationPage();
  const row = page.openRow(primary);
  await settle();
  const track = row.querySelector(".history-track");
  row.querySelector(".history-generate").click();

  const queued = run(1, olderModel, "queued");
  await page.refresh([queued]);
  assert.equal(track.firstElementChild.querySelector(".run-status").textContent, "正在提交…");
  const release = page.delayState();
  page.submissions[0].resolve(Response.json({ error: "该分组已有生成任务。", code: "group_run_active" }, { status: 409 }));
  await settle();
  const card = track.firstElementChild;
  assert.equal(track.children.length, 1);
  assert.equal(card.querySelector(".run-status").textContent, "排队中");
  assert.equal(card.querySelector(".run-model").textContent, olderModel.model);
  assert.equal(row.querySelector(".history-generate").disabled, true);
  assert.equal(page.historyRow(primary).model.disabled, true);
  release([run(1, olderModel)]);
  await settle();
  assert.equal(track.firstElementChild, card);
  assert.equal(card.querySelector("iframe").src, "/api/runs/1/preview");
  assert.equal(row.querySelector(".history-generate").disabled, false);
  assert.equal(page.historyRow(primary).model.disabled, false);
});

test("failed and timed-out cards retry their original model in place and respect their group lock", async () => {
  const old = { ...run(1, primary), judgment: "pass" };
  const retest = run(2, primary, "timeout");
  const first = {
    ...run(3, { ...secondary, model: "gpt-4.1" }, "error", "上游中断了输出。"),
    metrics: { first_text_ms: 1250, duration_ms: 6000, characters: 74, output_tokens: null },
  };
  const active = run(4, { ...primary, model: secondary.model }, "running");
  const conclusion = [{
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: old.id, latest_work_id: old.id,
  }];
  const page = await generationPage([old, retest, first, active], [primary, secondary]);
  page.navigation("groups").click();
  await page.refresh([old, retest, first, active], conclusion);
  page.openRow(secondary);
  await settle();
  page.openRow(primary);
  await settle();
  const firstRow = page.historyRow(secondary);
  const retestRow = page.historyRow(primary);
  const reviewed = retestRow.cards.get(old.id);
  const preview = reviewed.preview.querySelector("iframe");
  assert.equal(reviewed.model.textContent, old.model);
  assert.equal(reviewed.multiplier.textContent, `倍率 ×${old.group_multiplier}`);
  assert.equal(reviewed.multiplier.hidden, false);
  assert.equal(reviewed.judgment.textContent, "过关");
  const work = page.node("history").querySelector(".history-latest-work");
  assert.equal(work.querySelector("iframe").src, "/api/runs/1/preview");
  assert.match(retestRow.conclusion.textContent, /过关/);
  const retestCard = retestRow.cards.get(retest.id);
  assert.equal(retestCard.status.textContent, "超时");
  assert.equal(retestCard.retry.hidden, false);
  assert.equal(retestCard.retry.disabled, true);
  const firstCard = firstRow.cards.get(first.id);
  const firstRetry = firstCard.retry;
  assert.equal(firstCard.status.textContent, "失败");
  assert.equal(firstCard.preview.textContent, first.error);
  assert.deepEqual(firstCard.metrics.children.map((field) => field.children.map((part) => part.textContent)), [
    ["首字耗时", "1.3 秒"], ["总耗时", "6.0 秒"], ["正文字数", "74"], ["输出 Token", "—"],
  ]);
  assert.equal(firstCard.node.querySelectorAll("button").includes(firstRetry), true);
  assert.equal(firstRetry.disabled, false);
  const temporaryModel = "gpt-5.1";
  page.selectModel(secondary, temporaryModel);
  firstRetry.click();
  assert.deepEqual(page.submissions[0].body, { station_id: station.id, group_id: secondary.id, model: first.model });
  assert.equal(firstRow.model.value, temporaryModel);
  assert.equal(firstRow.model.disabled, true);
  assert.deepEqual(page.defaultSaves, []);
  assert.equal(page.node("page-groups").hidden, false);
  assert.ok(firstRetry.hidden || firstRetry.disabled);
  assert.equal(retestRow.cards.get(old.id).preview.querySelector("iframe"), preview);

  await page.refresh([old, retest, first], conclusion);
  assert.equal(retestCard.retry.disabled, false);
  retestCard.retry.click();
  assert.deepEqual(page.submissions[1].body, { station_id: station.id, group_id: primary.id, model: retest.model });
  assert.equal(retestRow.cards.get(old.id).preview.querySelector("iframe"), preview);

  await page.refresh([old, retest, first], conclusion, [{ ...primary, relay_unavailable: true }, secondary]);
  assert.equal(retestRow.node.parent.parent.hidden, true);
  assert.equal(retestCard.retry.disabled, true);
  assert.equal(work.querySelector("iframe").src, "/api/runs/1/preview");
});

test("group detection expands and focuses its model without submitting", async () => {
  const historicalModel = { ...primary, model: "openai/gpt-4.1" };
  const old = { ...run(1, historicalModel), judgment: "pass" };
  const timeout = run(2, historicalModel, "timeout", "上游请求超时。");
  const page = await generationPage([timeout, old], [primary, secondary]);
  const conclusion = {
    station_id: old.station_id, group_id: old.group_id, model: old.model,
    judgment: "pass", judged_run_id: 1, latest_work_id: 1, pending: false,
  };
  await page.refresh([timeout, old], [conclusion]);
  page.navigation("groups").click();
  const group = page.node("history").children[0];
  const detect = group.querySelector(".history-group-detect");
  const models = group.querySelector(".history-group-models");
  const row = page.historyRow(primary);
  page.selectModel(primary, historicalModel.model);
  assert.equal(detect.textContent, "检测");
  assert.equal(models.hidden, true);
  detect.click();
  await settle();
  assert.equal(models.hidden, false);
  assert.equal(page.document.activeElement, page.historyRow(primary).model);
  assert.equal(page.historyRow(primary).model.value, historicalModel.model);
  assert.equal(page.submissions.length, 0);
  assert.equal(row.node.querySelector(".history-detect"), null);
  assert.equal(row.node.querySelectorAll(".history-generate").length, 1);
  const cards = row.node.querySelectorAll(".history-card");
  assert.equal(cards.length, 2);
  assert.equal(cards[0].querySelector(".run-status").textContent, "超时");
  assert.equal(cards[1].querySelector("iframe").src, "/api/runs/1/preview");
});

test("opening and changing a historical review keeps the newer conclusion and follows later server changes", async () => {
  const oldest = { ...run(1, primary), judgment: "fail", judgment_revision: 4 };
  const judged = { ...run(2, primary), judgment: "pass" };
  const pending = run(3, primary);
  const page = await generationPage([pending, judged, oldest], [primary]);
  const conclusion = {
    station_id: station.id, group_id: primary.id, model: primary.model,
    judgment: "pass", judged_run_id: 2, latest_work_id: 3, pending: true,
  };
  await page.refresh([pending, judged, oldest], [conclusion]);
  const node = page.node;
  page.navigation("groups").click();
  const row = page.openRow(primary);
  await settle();
  assert.match(page.historyRow(primary).conclusion.textContent, /上次过关 · 新作品待判断/);
  row.querySelectorAll(".history-card")
    .find((card) => card.querySelector("iframe")?.src === "/api/runs/1/preview")
    .querySelector(".history-preview").click();
  assert.equal(node("preview-dialog").open, true);
  assert.equal(node("single-preview").src, "/api/runs/1/preview");
  assert.match(node("preview-judgment").textContent, /不过关/);
  node("preview-pass").click();
  assert.deepEqual(page.reviews, [{ runId: 1, judgment: "pass", judgment_revision: 4 }]);
  await page.refresh([pending, judged, { ...oldest, judgment: "pass", judgment_revision: 5 }], [conclusion]);
  assert.equal(node("preview-pass").getAttribute("aria-pressed"), "true");
  assert.match(page.historyRow(primary).conclusion.textContent, /上次过关 · 新作品待判断/);
  await page.refresh([pending, judged, { ...oldest, judgment_revision: 6 }], [conclusion]);
  assert.equal(node("preview-fail").getAttribute("aria-pressed"), "true");
  node("preview-dialog").close();
  assert.equal(node("page-groups").hidden, false);
  assert.equal(page.requests.includes("/api/codex/routes"), false);
});

test("评审保存成功后自动打开同组历史中下一张未判断作品", async () => {
  const alternative = { ...primary, model: "gpt-5.1" };
  const newest = run(3, primary);
  const current = run(2, alternative);
  const older = run(1, primary);
  const group = { ...primary, models: [primary.model, alternative.model] };
  const page = await generationPage([newest, current, older], [group]);
  page.navigation("groups").click();
  await settle();
  page.openRow(group);
  await settle();
  page.historyRow(group).cards.get(3).preview.click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/3/preview");
  assert.equal(page.node("preview-previous").disabled, true);
  assert.equal(page.node("preview-next").disabled, false);

  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, [{ runId: 3, judgment: "pass", judgment_revision: 0 }]);
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
  assert.equal(page.node("preview-title").textContent, alternative.model);
  assert.equal(page.node("preview-detail").textContent.includes("主分组"), true);
  assert.match(page.node("preview-judgment").textContent, /待判断/);

  page.node("preview-next").click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.deepEqual(page.reviews, [{ runId: 3, judgment: "pass", judgment_revision: 0 }]);
  page.node("preview-previous").click();
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
});

test("没有更多待判断作品时保留当前预览并明确提示，不回到更新的未评作品", async () => {
  const newer = run(3, primary);
  const current = run(2, primary);
  const older = { ...run(1, primary), judgment: "fail" };
  const page = await generationPage([newer, current, older], [primary]);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(2).preview.click();
  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, [{ runId: 2, judgment: "pass", judgment_revision: 0 }]);
  assert.equal(page.node("single-preview").src, "/api/runs/2/preview");
  assert.match(page.node("preview-review-message").textContent, /已保存判断/);
  assert.match(page.node("preview-review-message").textContent, /没有更多待判断作品/);
});

test("评审冲突仅重读当前作品，重新核对后才能主动改判", async () => {
  const work = run(1, primary);
  const page = await generationPage([work], [primary]);
  const originalFetch = page.context.fetch;
  const posts = [];
  page.context.fetch = async (path, options) => {
    if (path === "/api/runs/1/judgment") {
      posts.push(JSON.parse(options.body));
      if (posts.length === 1) return Response.json({ error: "判断已变化" }, { status: 409 });
      return Response.json({ judgment: "fail", judgment_revision: 2 });
    }
    if (path === "/api/workbench/review?id=1" && posts.length) {
      return Response.json({ current: { ...work, judgment: "pass", judgment_revision: 1 } });
    }
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(1).preview.click();
  page.node("preview-fail").click();
  await settle();
  assert.deepEqual(posts, [{ judgment: "fail", judgment_revision: 0 }]);
  assert.match(page.node("preview-review-message").textContent, /判断已变化/);
  assert.equal(page.node("preview-pass").getAttribute("aria-pressed"), "true");
  page.node("preview-fail").click();
  await settle();
  assert.deepEqual(posts[1], { judgment: "fail", judgment_revision: 1 });
  assert.equal(page.node("preview-fail").getAttribute("aria-pressed"), "true");
});

test("保存判断失败时不切换预览作品", async () => {
  const current = run(2, primary);
  const older = run(1, primary);
  const page = await generationPage([current, older], [primary]);
  const originalFetch = page.context.fetch;
  page.context.fetch = async (path, options) => {
    if (path === "/api/runs/1/judgment") return Response.json({ error: "判断保存失败" }, { status: 500 });
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(1).preview.click();
  page.node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, []);
  assert.equal(page.node("single-preview").src, "/api/runs/1/preview");
  assert.match(page.node("preview-review-message").textContent, /判断保存失败/);
});

test("通知设置独立加载与保存补提醒，拒绝越界间隔，关闭时保留分钟数", async () => {
  const { context, node } = await generationPage();
  const saves = [];
  context.fetch = async (path, options) => {
    assert.equal(path, "/api/notifications/reminder");
    if (options.body) saves.push(JSON.parse(options.body));
    return Response.json(saves.at(-1) ?? { enabled: true, interval_minutes: 15 });
  };
  vm.runInContext(readFileSync(join(__dirname, "review-reminders.js"), "utf8"), context);
  node("notification-settings").click();
  await settle();
  const enabled = node("review-reminder-enabled");
  const interval = node("review-reminder-interval");
  const submit = () => node("review-reminder-form").dispatchEvent(new Event("submit", { cancelable: true }));
  assert.equal(enabled.checked, true);
  assert.equal(interval.value, "15");
  for (const value of ["", "0", "1.5", "1441"]) {
    interval.value = value;
    submit();
    assert.match(node("review-reminder-status").textContent, /1–1440/);
  }
  interval.value = "1440";
  submit();
  await settle();
  enabled.checked = false;
  enabled.dispatchEvent(new Event("change"));
  assert.equal(interval.disabled, true);
  submit();
  await settle();
  assert.deepEqual(saves, [{ enabled: true, interval_minutes: 1440 }, { enabled: false, interval_minutes: 1440 }]);
  node("notification-settings").click();
  await settle();
  assert.equal(enabled.checked, false);
  assert.equal(interval.value, "1440");
  assert.equal(interval.disabled, true);
});

test("鹈鹕取消：其他任务触发重绘，提交中和受理后都不能重复取消", async () => {
  const a = run(52, primary, "running");
  const b = run(53, secondary, "queued");
  const held = deferred();
  const page = await groupsPageWithResponder([a, b], [primary, secondary], path => {
    if (path === "/api/runs/52/cancel") return held.promise;
  });
  const cancel = () => page.jobList.children.find(row => row.textContent.includes(primary.name)).querySelector("button");
  const start = page.requests.length;
  const original = cancel();
  original.click();
  page.updateState([a, { ...b, status: "running" }]);
  await page.event("change", 1);
  assert.notEqual(cancel(), original);
  cancel().click();
  assert.equal(cancel().disabled, true);
  held.resolve(Response.json({ id: 52 }, { status: 202 }));
  await settle();
  page.updateState([a, b]);
  await page.event("change", 2);
  assert.equal(cancel().disabled, true);
  assert.match(cancel().textContent, /正在取消/);
  assert.equal(page.requests.slice(start).filter(path => path.endsWith("/cancel")).length, 1);
});

test("鹈鹕取消：断线后先核对本节点快照，核对失败保持禁用，不重放请求", async () => {
  const running = run(52, primary, "running");
  let offline = false;
  const page = await groupsPageWithResponder([running], [primary], path => {
    if (path === "/api/runs/52/cancel") return Promise.reject(new TypeError("网络中断"));
    if (offline && path === "/api/workbench/changes") throw new TypeError("尚未恢复");
  });
  const start = page.requests.length;
  offline = true;
  const cancel = () => page.jobList.querySelector("button");
  cancel().click();
  await settle();
  assert.equal(cancel().disabled, true);
  assert.match(page.node("load-error").textContent, /尚未恢复/);
  offline = false;
  const finish = page.delayState();
  const read = page.event("change", 5);
  await settle();
  cancel().click();
  finish([running]);
  await read;
  assert.equal(cancel().disabled, false);
  assert.match(page.node("action-message").textContent, /取消未确认.*网络中断/);
  assert.deepEqual(page.requests.slice(start), ["/api/runs/52/cancel", "/api/workbench/changes", "/api/workbench/changes"]);
  page.updateState([{ ...running, cancel_requested: true }]);
  cancel().click();
  await settle();
  assert.equal(cancel().disabled, true);
  assert.equal(page.node("action-message").textContent, "");
  assert.deepEqual(page.requests.slice(start + 3), ["/api/runs/52/cancel", "/api/workbench/changes"]);
});

test("鹈鹕取消：旧任务迟到的错误不覆盖新操作提示，切页再返回不补过时提示", async () => {
  const a = run(52, primary, "running");
  const b = run(53, secondary, "running");
  const first = deferred();
  const second = deferred();
  const third = deferred();
  const attempts = [first, third];
  const page = await groupsPageWithResponder([a, b], [primary, secondary], path => {
    if (path === "/api/runs/52/cancel") return attempts.shift().promise;
    if (path === "/api/runs/53/cancel") return second.promise;
  });
  const cancel = group => page.jobList.children.find(row => row.textContent.includes(group.name)).querySelector("button");
  const message = page.node("action-message");
  cancel(primary).click();
  cancel(secondary).click();
  second.resolve(Response.json({ error: "新操作" }, { status: 503 }));
  await settle();
  assert.match(message.textContent, /新操作/);
  first.resolve(Response.json({ error: "旧操作" }, { status: 503 }));
  await settle();
  assert.match(message.textContent, /新操作/);
  assert.equal(cancel(primary).disabled, false);
  cancel(primary).click();
  page.navigation("stations").click();
  await settle();
  page.navigation("groups").click();
  await settle();
  assert.equal(cancel(primary).disabled, true);
  third.resolve(Response.json({ error: "已离开的页面" }, { status: 503 }));
  await settle();
  assert.equal(cancel(primary).disabled, false);
  assert.equal(message.textContent, "");
});

test("鹈鹕取消：后续事件确认取消时清除该任务的未确认提示", async () => {
  const running = run(52, primary, "running");
  const page = await groupsPageWithResponder([running], [primary], path => {
    if (path === "/api/runs/52/cancel") return Promise.reject(new TypeError("断线"));
  });
  page.jobList.querySelector("button").click();
  await settle();
  assert.match(page.node("action-message").textContent, /取消未确认/);
  page.updateState([{ ...running, cancel_requested: true }]);
  await page.event("change", 6);
  assert.equal(page.node("action-message").textContent, "");
  assert.equal(page.jobList.querySelector("button").disabled, true);
});

test("鹈鹕任务通过本机事件显示取消中，不重读作品或评审", async () => {
  const running = run(52, primary, "running");
  const page = await generationPage([running]);
  let cancelled = false;
  const fetch = page.context.fetch;
  page.context.fetch = async (path, options) => {
    if (path === "/api/runs/52/cancel" && options.method === "POST") {
      cancelled = true;
      return Response.json({});
    }
    return fetch(path, options);
  };
  const button = page.jobList.querySelector("button");
  assert.ok(button);
  button.click();
  await settle();
  assert.ok(cancelled);
  const start = page.requests.length;
  page.updateState([{ ...running, cancel_requested: true }]);
  await page.event("change", 42);
  assert.match(page.jobList.textContent, /正在取消/);
  assert.equal(page.jobList.querySelector("button").disabled, true);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/changes"]);
});

test("首页双标签：重连补齐错过的完成事件，后续心跳只更新内存指标", async () => {
  let revision = 0, requests = 0;
  const rates = { as_of: "2026-12-11T06:26:27Z", rpm: 1, tpm: 23 };
  function respond(path) {
    if (path === "/api/workbench/changes") return Response.json({ revision, requests, runs: [], fingerprints: [] });
    if (path.startsWith("/api/codex/overview/rates?")) return Response.json(rates);
    if (path.startsWith("/api/codex/overview/live?")) return Response.json({
      ...rates, request_revision: requests, cache_rate: null,
      output_tps: { samples: 0, average_tps: null }, duration: { samples: 0, average_ms: null },
    });
    if (path.startsWith("/api/codex/overview/period?")) {
      const count = requests + 1;
      const tokens = known_sum => ({ known_count: count, missing_count: 0, known_sum });
      return Response.json({
        as_of: rates.as_of, period: "today", request_revision: requests,
        requests: { total: count, success: count, error: 0, disconnected: 0, interrupted: 0, running: 0 },
        input_tokens: tokens(requests ? "24" : "20"), output_tokens: tokens(requests ? "4" : "3"), total_tokens: tokens(requests ? "28" : "23"),
        estimated_requests: 0, unestimated_requests: count,
      });
    }
  }
  const storage = new Map();
  const open = () => generationPage([], [primary], undefined, undefined, storage, undefined, true, { respond });
  const tabs = await Promise.all([open(), open()]);
  async function tick(page, delay) {
    const [id, timer] = [...page.timers].find(([, entry]) => entry.delay === delay);
    page.timers.delete(id);
    timer.callback();
    await settle();
  }
  function check(page, rpm, tpm) {
    const overview = page.node("relay-overview");
    const cards = overview.querySelectorAll("button");
    const value = key => cards.find(b => b.dataset.metric === key).querySelector("strong").textContent;
    assert.deepEqual([value("rpm"), value("tpm")], [rpm, tpm]);
    assert.match(overview.textContent, /时段更新/);
    assert.match(overview.textContent, requests ? /成功 2 · 失败 0/ : /成功 1 · 失败 0/);
  }
  for (const page of tabs) {
    await page.event("ready", revision);
    await tick(page, 1000);
    check(page, "1", "23");
    assert.deepEqual(page.requests.slice(page.startupRequests.length), ["/api/workbench/changes"]);
    page.requests.length = 0;
  }
  revision++;
  requests++;
  Object.assign(rates, { as_of: "2026-12-11T06:26:42Z", rpm: 2, tpm: 28 });
  await tabs[0].event("change", revision);
  await tabs[1].event("ready", revision);
  for (const page of tabs) {
    await tick(page, 1000);
    check(page, "2", "28");
    assert.deepEqual(page.requests.map(path => path.split("?")[0]).sort(), [
      "/api/codex/overview/live", "/api/codex/overview/period", "/api/workbench/changes",
    ]);
    page.requests.length = 0;
  }
  revision++; // 非请求变化，重连与心跳都只能校准当前版本。
  Object.assign(rates, { as_of: "2026-12-11T06:26:57Z", rpm: 1, tpm: 5 });
  for (const page of tabs) {
    await page.event("heartbeat", revision);
    await page.event("ready", revision);
    await tick(page, 1000);
    await tick(page, 15000);
    check(page, "1", "5");
    assert.deepEqual(page.requests, ["/api/workbench/changes", "/api/codex/overview/rates?scope=current"]);
  }
});

test("工作台全页共享一条事件流，重连与心跳不读历史，隐藏后只补一次通知", async () => {
  const page = await generationPage([], [primary], undefined, undefined, undefined, undefined, true);
  const { node, context, timers, streams } = page;
  let revision = 1;
  const reads = [];
  const toasts = node("notification-toasts");
  toasts.prepend = child => toasts.insertBefore(child, toasts.firstElementChild);
  node("notification-panel").hidden = true;
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    reads.push(path);
    const notifications = { latest_id: revision, unread: revision };
    if (path === "/api/notifications/summary") return Response.json(notifications);
    if (path === "/api/workbench/changes") return Response.json({ revision, notifications, runs: [], fingerprints: [] });
    if (path.startsWith("/api/notifications?after=")) return Response.json({ items: [{ id: revision, created_ms: Date.now(), run: run(7, primary) }] });
    return fetch(path, options);
  };
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  await page.event("ready", 1);
  assert.equal(streams.length, 1);
  assert.ok(![...timers.values()].some(timer => timer.delay === 5000));
  reads.length = 0;
  await page.event("heartbeat", 1);
  await page.event("ready", 1);
  assert.deepEqual(reads, []);
  revision++;
  await page.event("change", revision);
  assert.equal(toasts.children.length, 1);
  assert.deepEqual(reads, ["/api/workbench/changes", "/api/notifications?after=1&view=all"]);
  page.hide();
  assert.ok(streams[0].closed);
  revision++;
  await page.event("change", revision, streams[0]);
  assert.equal(toasts.children.length, 1);
  await page.refresh([]);
  await page.event("ready", revision);
  assert.equal(streams.length, 2);
  assert.equal(toasts.children.length, 2);
  assert.equal(node("notification-count").textContent, "3");
});

test("站内增量在途时收到新事件，保留未决编号并补齐后页且不重复提醒", async () => {
  const page = await generationPage([], [primary], undefined, undefined, undefined, undefined, true);
  const { node, context, window } = page;
  const held = deferred();
  const reads = [];
  const toasts = node("notification-toasts");
  toasts.prepend = child => toasts.insertBefore(child, toasts.firstElementChild);
  node("notification-panel").hidden = true;
  let latest = 1;
  const item = id => ({ id, created_ms: Date.now(), run: run(id, primary) });
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path === "/api/notifications/summary") return Response.json({ latest_id: latest, unread: latest });
    if (!path.startsWith("/api/notifications?after=")) return fetch(path, options);
    reads.push(Number.parseInt(path.split("=")[1], 10));
    if (reads.length === 1) return held.promise;
    return Response.json({ items: [item(reads.length)], more: reads.length === 2 });
  };
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  const first = window.relaygaugeBellUpdate({ latest_id: 2, unread: 2 });
  latest = 3;
  await window.relaygaugeBellUpdate({ latest_id: 3, unread: 3 });
  held.resolve(Response.json({ blocked: true, items: [] }));
  await first;
  await settle();
  await window.relaygaugeBellUpdate({ latest_id: 3, unread: 3 });
  assert.deepEqual(reads, [1, 1, 2]);
  assert.equal(toasts.children.length, 2);
  assert.equal(node("notification-count").textContent, "3");
});

async function startBell(node, context) {
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
}

test("铃铛增量读到其他节点的更大编号，连续两轮空闲检查不再读列表", async () => {
  const page = await generationPage();
  const { node, context } = page;
  const reads = [];
  const items = [];
  const notifications = { latest_id: 0, unread: 0, judged: 0 };
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path === "/api/workbench/changes") {
      const state = await (await fetch(path, options)).json();
      return Response.json({ ...state, notifications });
    }
    if (!path.startsWith("/api/notifications")) return fetch(path, options);
    reads.push(path);
    if (path.endsWith("/summary")) return Response.json(notifications);
    return Response.json({ items: path.includes("?after=") ? items : items.toReversed() });
  };
  await startBell(node, context);
  node("notification-bell").click();
  await settle();
  notifications.latest_id = notifications.unread = 1;
  items.push(...[1, 2].map(id => ({ id, created_ms: Date.now(), run: run(id, id === 1 ? primary : secondary), pending: true })));
  reads.length = 0;
  await page.poll([], 30000);
  assert.deepEqual(reads, ["/api/notifications?after=0&view=all", "/api/notifications?view=pending"]);
  assert.equal(node("notification-list").children.length, 2);
  reads.length = 0;
  await page.poll([], 30000);
  await page.poll([], 30000);
  assert.deepEqual(reads, []);
});

test("首页改判事件更新铃铛全部和当前预览，未读数不变时也不漏判或重发", async () => {
  let current = { ...run(7, primary), judgment: "fail", judgment_revision: 1 };
  const page = await generationPage([current], [primary], undefined, undefined, undefined, undefined, true);
  const { node, context, window } = page;
  const notifications = { latest_id: 1, unread: 0, judged: 1 };
  const reads = [];
  const seen = [];
  window.relaygaugeDesktop = { seen(id) { seen.push(id); } };
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path === "/api/workbench/changes") {
      const revision = current.judgment_revision;
      return Response.json({ revision, reviews: revision, notifications, runs: [], fingerprints: [] });
    }
    if (path.startsWith("/api/notifications") || path.startsWith("/api/workbench/review")) reads.push(path);
    if (path.endsWith("/notifications/summary")) return Response.json(notifications);
    if (path.endsWith("?view=pending")) return Response.json({ items: [] });
    if (path.endsWith("?view=all")) return Response.json({ items: [
      { id: 1, created_ms: Date.now(), run: current, read: true, result: "success" },
    ] });
    return fetch(path, options);
  };
  await startBell(node, context);
  await page.event("ready", 1);
  node("notification-bell").click();
  await settle();
  node("notification-all").click();
  await settle();
  const list = node("notification-list");
  assert.match(list.textContent, /不过关/);
  reads.length = 0;
  current = { ...current, judgment: "pass", judgment_revision: 2 };
  page.updateState([current]);
  await page.event("change", 2);
  assert.match(list.textContent, /已过关/);
  assert.deepEqual(reads, ["/api/notifications?view=all"]);
  list.children[0].click();
  await settle();
  assert.equal(node("preview-pass").disabled, true);
  reads.length = 0;
  current = { ...current, judgment: "fail", judgment_revision: 3 };
  page.updateState([current]);
  await page.event("change", 3);
  await page.event("heartbeat", 3);
  assert.equal(node("preview-fail").disabled, true);
  assert.deepEqual(reads, ["/api/workbench/review?id=7"]);
  assert.deepEqual(seen, [1]);
  node("preview-pass").click();
  await settle();
  assert.deepEqual(page.reviews, [{ runId: 7, judgment: "pass", judgment_revision: 3 }]);
});

test("铃铛共享校准失败保留刷新意图，校准成功后增量失败只补增量", async () => {
  const { node, context, timers } = await generationPage();
  const headers = [];
  const deltas = [];
  const item = { id: 1, created_ms: Date.now(), run: run(1, primary), pending: true };
  let cached = { latest_id: 0, unread: 0, judged: 0 };
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path === "/api/notifications/summary") {
      const cache = options.headers?.["Cache-Control"];
      headers.push(cache);
      if (headers.length === 2) throw new Error("断线");
      if (headers.length > 2 && cache === "no-cache") cached = { ...cached, latest_id: 1, unread: 1 };
      return Response.json(cached);
    }
    if (path.includes("/notifications?after=")) {
      deltas.push(path);
      if (deltas.length === 1) throw new Error("断线");
      return Response.json({ items: [item] });
    }
    if (path.endsWith("?view=pending")) return Response.json({ items: [item] });
    return fetch(path, options);
  };
  await startBell(node, context);
  node("notification-bell").click();
  await settle();
  await retryBell(timers);
  assert.deepEqual(headers, ["no-cache", "no-cache", "no-cache"]);
  await retryBell(timers);
  assert.equal(headers.length, 3);
  assert.deepEqual(deltas, Array(2).fill("/api/notifications?after=0&view=all"));
  assert.equal(node("notification-count").textContent, "1");
  assert.equal(node("notification-read-all").disabled, false);
  assert.equal(node("notification-list").children.length, 1);
  assert.ok(![...timers.values()].some(timer => timer.delay === 5000));
});

async function retryBell(timers) {
  const retries = [...timers].filter(([, timer]) => timer.delay === 5000);
  assert.equal(retries.length, 1);
  const [[id, timer]] = retries;
  timers.delete(id);
  await timer.callback();
  await settle();
}

test("首次校准连续失败后停止自动查库，重新打开铃铛可恢复", async () => {
  const page = await generationPage();
  const { node, context, timers } = page;
  const headers = [];
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path === "/api/notifications/summary") {
      headers.push(options.headers?.["Cache-Control"]);
      if (headers.length <= 6) throw new Error("断线");
      return Response.json({ latest_id: 1, unread: 1, judged: 0 });
    }
    if (path.endsWith("?view=pending")) return Response.json({ items: [] });
    return fetch(path, options);
  };
  await startBell(node, context);
  await retryBell(timers);
  await retryBell(timers);
  assert.ok(![...timers.values()].some(timer => timer.delay === 5000));
  assert.deepEqual(headers, Array(3).fill("no-cache"));
  node("notification-bell").click();
  await settle();
  await retryBell(timers);
  await retryBell(timers);
  assert.match(node("notification-status").textContent, /重新打开铃铛/);
  assert.ok(![...timers.values()].some(timer => timer.delay === 5000));
  node("notification-bell").click();
  node("notification-bell").click();
  await settle();
  assert.deepEqual(headers, Array(7).fill("no-cache"));
  assert.doesNotMatch(node("notification-status").textContent, /重新打开铃铛/);
  assert.equal(node("notification-count").textContent, "1");
  assert.equal(node("notification-read-all").disabled, false);
});

test("重新打开铃铛时旧列表迟到，不能覆盖共享历史中摘要不变的改判", async () => {
  const { node, context } = await generationPage();
  const held = deferred();
  const work = run(7, primary);
  const history = judgment => Response.json({ items: [{
    id: 1, created_ms: Date.now(), read: true, run: { ...work, judgment, judgment_revision: judgment === "fail" ? 1 : 2 },
  }] });
  let reads = 0;
  const fetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path.endsWith("/notifications/summary")) return Response.json({ latest_id: 1, unread: 0, judged: 1 });
    if (path.endsWith("?view=pending")) return Response.json({ items: [] });
    if (path.endsWith("?view=all")) {
      reads++;
      if (reads === 2) return held.promise;
      return history(reads === 1 ? "fail" : "pass");
    }
    return fetch(path, options);
  };
  await startBell(node, context);
  const bell = node("notification-bell");
  bell.click();
  await settle();
  node("notification-all").click();
  await settle();
  bell.click();
  bell.click();
  await settle();
  assert.equal(reads, 2);
  bell.click();
  bell.click();
  held.resolve(history("fail"));
  await settle();
  assert.match(node("notification-list").textContent, /已过关/);
});

test("站内通知只弹出新增消息，点击打开对应作品，全部已读限定在列表最新编号", async () => {
  const page = await generationPage();
  const { node, context, document } = page;
  const items = [{ id: 1, created_ms: Date.now(), run: run(7, primary), read: false }];
  const writes = [];
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({
      unread: items.filter(item => !item.read).length, latest_id: items.at(-1).id,
    });
    if (options.body) {
      writes.push([path, JSON.parse(options.body)]);
      for (const item of items) {
        if (path.endsWith("/" + item.id + "/read") || item.id <= JSON.parse(options.body).through_id) item.read = true;
      }
      return Response.json({ read: true });
    }
    if (path.includes("?after=")) return Response.json({ items: items.filter(item => item.id > Number.parseInt(path.split("=")[1], 10)) });
    return Response.json({ items: items.toReversed() });
  };
  const toasts = node("notification-toasts");
  toasts.prepend = child => toasts.insertBefore(child, toasts.firstElementChild);
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  assert.equal(node("notification-count").textContent, "1");
  assert.equal(toasts.children.length, 0);
  items.push({ id: 2, created_ms: Date.now(), run: run(19, primary), read: false });
  document.dispatchEvent(new Event("visibilitychange"));
  await settle();
  assert.equal(toasts.children.length, 1);
  toasts.querySelector(".notification-item").click();
  await settle();
  assert.equal(node("single-preview").src, "/api/runs/19/preview");
  assert.equal(node("notification-count").textContent, "1");
  node("preview-dialog").close();
  node("notification-bell").click();
  await settle();
  assert.equal(writes.length, 1);
  assert.equal(node("notification-list").children.length, 2);
  node("notification-read-all").click();
  await settle();
  assert.deepEqual(writes, [["/api/notifications/2/read", {}], ["/api/notifications/read-all", { through_id: 2 }]]);
  assert.equal(node("notification-count").hidden, true);
});

test("铃铛分类保留已读异常和历史，评审后跨组合继续，不回到旧作品", async () => {
  const latest = run(8, primary);
  const previous = run(7, primary);
  const other = { ...run(6, secondary), station_id: 12, station_name: "第二站" };
  const page = await generationPage([latest, previous, other]);
  const { node, context } = page;
  const records = [
    { id: 4, run: latest, event: "quality_paused", result: "fail" },
    { id: 3, run: latest, event: "count" },
    { id: 2, run: previous, event: "manual" },
    { id: 1, run: other, event: "recovery" },
  ].map(item => ({ ...item, created_ms: Date.now(), read: true }));
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({ latest_id: 4, unread: 0, judged: page.reviews.length });
    const view = new URL(path, "https://example.test").searchParams.get("view");
    const items = records.filter(item => view === "all" || (view === "exceptions" && item.id === 4) ||
      (view === "pending" && [1, 3].includes(item.id) && !page.reviews.some(review => review.runId === item.run.id)));
    return Response.json({ items });
  };
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  node("notification-bell").click();
  await settle();
  const list = node("notification-list");
  assert.equal(list.children.length, 2);
  node("notification-exceptions").click();
  await settle();
  assert.match(list.textContent, /质量暂停/);
  node("notification-all").click();
  await settle();
  assert.equal(list.children.length, 4);
  node("notification-pending").click();
  await settle();
  list.children[0].click();
  node("preview-pass").click();
  await settle();
  assert.equal(node("single-preview").src, "/api/runs/6/preview");
  node("preview-fail").click();
  await settle();
  assert.match(node("preview-review-message").textContent, /没有更多待评审作品/);
});

test("技术不可用与历史耗尽通知直达模型路由处理", async () => {
  const latest = run(8, primary);
  const { node, context } = await generationPage([latest]);
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({ latest_id: 1, unread: 0, judged: 1 });
    return Response.json({ items: [
      { id: 2, run: { id: 0, model: latest.model }, event: "route_unavailable", result: "alert", read: true, created_ms: Date.now() },
      { id: 1, run: latest, event: "recovery_exhausted", result: "fail", read: true, created_ms: Date.now() },
    ] });
  };
  node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  node("notification-bell").click();
  await settle();
  const [outage, item] = node("notification-list").children;
  assert.match(outage.textContent, /无可用渠道.*查看模型与接入/);
  assert.ok(outage.textContent.includes(latest.model));
  outage.click();
  await settle();
  assert.equal(node("page-crumb").textContent, "模型与接入");
  assert.match(item.textContent, /恢复额度耗尽.*仍不过关.*处理计划/);
  item.click();
  await settle();
  assert.equal(node("page-crumb").textContent, "模型与接入");
});

test("指纹通知链接和铃铛直达避让与恢复，预算汇总不限定组合", async () => {
  const target = { station_id: station.id, group_id: primary.id, model: primary.model };
  const { node, context, window, fp } = await fingerprintPage({ respond(route) {
    if (route === "policy") return Response.json({ policy: { revision: 1 }, targets: [target] });
    if (route === "/api/codex/routes") return Response.json({ routes: [] });
  } });
  const records = [
    { id: 1, event: "fingerprint_recovered", result: "resolved" },
    { id: 2, event: "fingerprint_budget", result: "alert" },
    { id: 3, event: "fingerprint_unsupported", result: "alert" },
  ].map(item => ({ ...item, run: { ...target, station_name: station.name, group_name: primary.name }, created_ms: Date.now() }));
  const read = [];
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (!path.startsWith("/api/notifications")) return originalFetch(path, options);
    if (path.endsWith("/summary")) return Response.json({ latest_id: 3, unread: 3 - read.length });
    if (path.endsWith("/read")) {
      read.push(path);
      return Response.json({ read: true });
    }
    return Response.json({ items: path.endsWith("?id=1") ? records.slice(0, 1) : records });
  };
  window.location.hash = "#notification=1";
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  assert.equal(window.location.hash, "");
  assert.equal(fp("recovery").getAttribute("aria-pressed"), "true");
  assert.match(fp("matches").textContent, /已定位.*主分组.*gpt-5-nano.*1 个组合/);
  node("notification-bell").click();
  node("notification-all").click();
  await settle();
  const [resolved, budget, unsupported] = node("notification-list").children;
  assert.match(resolved.textContent, /自动恢复成功.*测试站.*主分组.*gpt-5-nano/);
  assert.match(budget.textContent, /每日自动检测额度不足.*合并提醒/);
  assert.doesNotMatch(budget.textContent, /测试站|gpt-5-nano/);
  assert.match(unsupported.textContent, /不再收录.*恢复已暂停/);
  budget.click();
  await settle();
  assert.equal(fp("recovery").getAttribute("aria-pressed"), "true");
  assert.doesNotMatch(fp("matches").textContent, /已定位/);
  assert.deepEqual(read, ["/api/notifications/1/read", "/api/notifications/2/read"]);
});

const confirmation = document => document.body.querySelectorAll("dialog").find(dialog => dialog.open);
const actionButton = (dialog, label) => dialog.querySelectorAll("button").find(button => button.textContent === label);

test("工作台确认：取消不继续，只有明确激活指定操作才返回确认", async () => {
  const { context, document } = await generationPage();
  const options = {
    title: "切换分组？", description: "新请求将使用新分组。", confirmText: "切换分组", cancelText: "继续编辑",
    facts: [["目标", "备用组"]], warnings: ["可能改变费用。"], items: ["模型甲", "模型乙"],
  };
  const first = context.confirmAction(options);
  const dialog = confirmation(document);
  assert.match(dialog.textContent, /切换分组？/);
  assert.match(dialog.textContent, /新请求将使用新分组/);
  assert.equal(dialog.querySelector("dd").textContent, "备用组");
  assert.match(dialog.getAttribute("aria-describedby"), /confirm-warnings/);
  assert.match(dialog.textContent, /可能改变费用/);
  assert.deepEqual(dialog.querySelectorAll("li").map(item => item.textContent), ["模型甲", "模型乙"]);
  actionButton(dialog, "继续编辑").click();
  assert.equal(await first, false);
  const next = context.confirmAction(options);
  actionButton(confirmation(document), "切换分组").click();
  assert.equal(await next, true);
  assert.equal(confirmation(document), undefined);
});

test("工作台确认：并发请求直接取消，上下文撤销或旧按钮连击都不能批准下一次操作", async () => {
  const { context, document } = await generationPage();
  const controller = new AbortController();
  const first = { title: "移除甲？", description: "甲将停用。", confirmText: "移除甲", signal: controller.signal };
  const second = { title: "移除乙？", description: "乙将停用。", confirmText: "移除乙" };
  const pending = context.confirmAction(first);
  const old = actionButton(confirmation(document), "移除甲");
  const concurrent = context.confirmAction(second);
  assert.equal(document.body.querySelectorAll("dialog").filter(dialog => dialog.open).length, 1);
  assert.equal(await concurrent, false);
  controller.abort();
  assert.equal(await pending, false);
  assert.equal(await context.confirmAction(first), false);
  const current = context.confirmAction(second);
  old.click();
  const dialog = confirmation(document);
  assert.match(dialog.textContent, /移除乙？/);
  dialog.close();
  assert.equal(await current, false);
});

test("工作台确认：离开页面撤销未决操作，返回后不能沿用旧确认", async () => {
  const { context, window, document } = await generationPage();
  const pending = context.confirmAction({ title: "暂停同步？", description: "本批次将暂停。", confirmText: "暂停同步" });
  const button = actionButton(confirmation(document), "暂停同步");
  window.dispatchEvent(new Event("pagehide"));
  button.click();
  assert.equal(await pending, false);
  assert.equal(confirmation(document), undefined);
});

test("飞书机器人移除：保留订阅和取消前的输入，关闭设置使确认失效，重复确认只发送一次移除", async () => {
  const { context, document, node } = await generationPage();
  const posts = [];
  const removed = deferred();
  context.fetch = async (path, options) => {
    if (options.body) {
      posts.push([path, JSON.parse(options.body)]);
      return removed.promise;
    }
    return Response.json({ configured: true, version: "fixture-version", signed: true, last_result: "" });
  };
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  const outer = node("notification-settings-dialog");
  const remove = node("feishu-remove");
  function openSettings() {
    outer.showModal();
    node("notification-settings").click();
    return settle();
  }
  await openSettings();
  node("feishu-webhook").value = "fixture-address";
  node("feishu-secret").value = "fixture-signature";
  remove.click();
  remove.click();
  const dialog = confirmation(document);
  assert.match(dialog.textContent, /订阅偏好.*保留/);
  assert.doesNotMatch(dialog.textContent, /fixture-/);
  actionButton(dialog, "取消").click();
  await settle();
  assert.equal(node("feishu-webhook").value, "fixture-address");
  assert.equal(node("feishu-secret").value, "fixture-signature");
  assert.equal(remove.disabled, false);
  remove.click();
  const stale = actionButton(confirmation(document), "移除机器人");
  outer.close();
  await openSettings();
  stale.click();
  await settle();
  assert.deepEqual(posts, []);
  remove.click();
  const confirm = actionButton(confirmation(document), "移除机器人");
  confirm.click();
  confirm.click();
  await settle();
  remove.click();
  assert.equal(confirmation(document), undefined);
  assert.deepEqual(posts, [["/api/notifications/feishu", { webhook: "", version: "fixture-version" }]]);
  removed.resolve(Response.json({ configured: false, signed: false, last_result: "" }));
  await settle();
  assert.equal(remove.disabled, true);
  assert.match(node("feishu-message").textContent, /已移除/);
});

test("飞书机器人移除：写入期间重开设置，旧响应不回写或抢焦点，写完再读最新配置", async () => {
  const { context, document, node } = await generationPage();
  const removed = deferred();
  const fresh = deferred();
  const requests = [];
  context.fetch = async (path, options) => {
    requests.push(options.method || "GET");
    if (options.body) return removed.promise;
    if (requests.length > 1) return fresh.promise;
    return Response.json({ configured: true, signed: true, version: "first", last_result: "" });
  };
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  const outer = node("notification-settings-dialog");
  const remove = node("feishu-remove");
  const message = node("feishu-message");
  outer.showModal();
  node("notification-settings").click();
  await settle();
  remove.click();
  actionButton(confirmation(document), "移除机器人").click();
  await settle();
  outer.close();
  outer.showModal();
  node("notification-settings").click();
  await settle();
  assert.deepEqual(requests, ["GET", "POST"]);
  removed.resolve(Response.json({ configured: false, signed: false, last_result: "" }));
  await settle();
  assert.doesNotMatch(message.textContent, /已移除/);
  assert.equal(document.activeElement, document.body);
  assert.equal(node("feishu-save").disabled, true);
  assert.deepEqual(requests, ["GET", "POST", "GET"]);
  fresh.resolve(Response.json({ configured: true, signed: false, version: "new", last_result: "" }));
  await settle();
  assert.equal(message.textContent, "");
  assert.equal(remove.disabled, false);
  assert.equal(node("feishu-clear-label").hidden, true);
});

test("飞书机器人移除：冲突后重读并重新确认，断线后只核对状态不重试", async () => {
  const { context, document, node } = await generationPage();
  const requests = [];
  let version = "before";
  context.fetch = async (path, options) => {
    if (!options.body) {
      requests.push("GET");
      return Response.json({ configured: Boolean(version), signed: version === "before", version, last_result: "" });
    }
    requests.push(JSON.parse(options.body).version);
    if (version === "before") {
      version = "after";
      return Response.json({ error: "飞书机器人配置已变化，请刷新后重新确认。" }, { status: 409 });
    }
    version = undefined;
    throw new TypeError("Failed to fetch");
  };
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  node("notification-settings-dialog").showModal();
  node("notification-settings").click();
  await settle();
  const remove = node("feishu-remove");
  const message = node("feishu-message");
  node("feishu-webhook").value = "fixture-draft";
  node("feishu-clear").checked = true;
  node("feishu-robot").dispatchEvent(new Event("input"));
  remove.click();
  actionButton(confirmation(document), "移除机器人").click();
  await settle();
  assert.deepEqual(requests, ["GET", "before", "GET"]);
  assert.match(message.textContent, /配置已变化.*重新确认/);
  assert.equal(node("feishu-webhook").value, "fixture-draft");
  assert.equal(node("feishu-secret").disabled, false);
  remove.click();
  actionButton(confirmation(document), "移除机器人").click();
  await settle();
  assert.deepEqual(requests, ["GET", "before", "GET", "after", "GET"]);
  assert.equal(remove.disabled, true);
  assert.match(message.textContent, /未配置/);
});

test("飞书机器人移除：冲突后本节点仍是旧版本，提示同步配置而不沿用旧确认", async () => {
  const { context, document, node } = await generationPage();
  const requests = [];
  context.fetch = async (path, options) => {
    requests.push([path, options.method || "GET"]);
    if (options.body) return Response.json({ error: "配置已变化" }, { status: 409 });
    return Response.json({ configured: true, signed: true, version: "stale", last_result: "" });
  };
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  node("notification-settings-dialog").showModal();
  node("notification-settings").click();
  await settle();
  const remove = node("feishu-remove");
  remove.click();
  const dialog = confirmation(document);
  actionButton(dialog, "移除机器人").click();
  await settle();
  assert.match(node("feishu-message").textContent, /同步配置/);
  assert.match(dialog.textContent, /其他节点.*同步/);
  assert.equal(remove.disabled, true);
  assert.equal(node("feishu-test").disabled, true);
  assert.equal(node("feishu-save").disabled, true);
  assert.deepEqual(requests, ["GET", "POST", "GET"].map(method => ["/api/notifications/feishu", method]));
});

test("飞书机器人配置不回填凭据，测试只使用已保存的地址并展示失败", async () => {
  const { node, context } = await generationPage();
  const posts = [];
  context.fetch = async (path, options) => {
    if (options.body) posts.push([path, JSON.parse(options.body)]);
    return Response.json({ configured: posts.length > 0, signed: posts.length > 0, version: posts.length ? "saved" : undefined,
      origin: "https://workspace.example.test", last_ms: posts.length === 2 ? Date.now() : 0,
      last_result: posts.length === 2 ? "测试失败：连接飞书超时。" : "" });
  };
  assert.match(indexSource, /src="\/feishu.js"/);
  vm.runInContext(readFileSync(join(__dirname, "feishu.js"), "utf8"), context);
  node("notification-settings-dialog").showModal();
  node("notification-settings").click();
  await settle();
  assert.equal(node("feishu-test").disabled, true);
  node("feishu-webhook").value = "fixture-address";
  node("feishu-secret").value = "fixture-signature";
  node("feishu-robot").dispatchEvent(new Event("submit"));
  await settle();
  assert.equal(node("feishu-webhook").value, "");
  assert.equal(node("feishu-secret").value, "");
  assert.match(node("feishu-secret").placeholder, /已设置/);
  node("feishu-test").click();
  await settle();
  assert.match(node("feishu-result").textContent, /超时/);
  assert.deepEqual(posts, [
    ["/api/notifications/feishu", { webhook: "fixture-address", secret: "fixture-signature" }],
    ["/api/notifications/feishu/test", {}],
  ]);
});

test("通知设置分别保存浏览器和飞书订阅", async () => {
  const { node, context } = await generationPage();
  const saved = [];
  context.fetch = async (path, options) => {
    if (path.endsWith("/summary")) return Response.json({ latest_id: 0, unread: 0 });
    assert.equal(path, "/api/notifications/subscriptions");
    if (options.body) {
      saved.push(JSON.parse(options.body));
      return Response.json(saved.at(-1));
    }
    return Response.json({ browser: { enabled: false, events: ["first"] }, feishu: { enabled: true, events: ["count"] } });
  };
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  node("notification-settings").click();
  await settle();
  const form = node("notification-browser");
  const inputs = form.querySelectorAll("input");
  const { triggers, exceptions } = require("../testdata/pelican-events.json");
  const fingerprint = ["avoided", "recovered", "exhausted", "budget", "unsupported", "released", "paused", "fallback", "grant_expired"].map(kind => "fingerprint_" + kind);
  assert.deepEqual(Array.from(inputs).slice(1).map(input => input.value).sort(), [...Object.keys(triggers), ...exceptions, ...fingerprint].sort());
  for (const [event, label] of Object.entries(triggers)) {
    assert.ok(form.textContent.includes(label));
    assert.equal(context.pelicanReasonLabel([event]), label);
  }
  assert.equal(inputs[0].checked, false);
  assert.equal(node("notification-feishu").querySelector("input").checked, true);
  inputs[0].checked = true;
  inputs.find(input => input.value === "manual").checked = true;
  inputs.find(input => input.value === "fingerprint_recovered").checked = true;
  form.dispatchEvent(new Event("submit"));
  await settle();
  assert.deepEqual(saved, [{ channel: "browser", enabled: true, events: ["first", "manual", "fingerprint_recovered"] }]);
});

test("分组缩略图仅加载可见作品，并为连续刷新保留连接", async () => {
  let intersect;
  class Observer {
    constructor(callback) { intersect = callback; }
    observe() {}
    unobserve() {}
  }
  const { context } = await generationPage([], [primary], undefined, undefined, new Map(), Observer);
  const frames = Array.from({ length: 4 }, () => new Element("iframe"));
  context.document.body.append(...frames);
  frames.forEach((frame, i) => context.setGroupPreview(frame, { id: i + 1 }));
  intersect(frames.map((target, i) => ({ target, isIntersecting: i !== 3 })));
  assert.deepEqual(frames.map(frame => frame.src), ["/api/runs/1/preview", "/api/runs/2/preview", undefined, undefined]);
  frames[0].dispatchEvent(new Event("load"));
  assert.equal(frames[2].src, "/api/runs/3/preview");
  context.setGroupPreview(frames[3], null);
  intersect([{ target: frames[3], isIntersecting: true }]);
  frames[1].dispatchEvent(new Event("load"));
  assert.equal(frames[3].src, undefined);
});

function savedFingerprint(id = 41) {
  return {
    id, work_id: 8, status: "success", model: primary.model, package_version: "fixture-" + id,
    source_route: { mode: "direct", node_name: "original" }, sampling_route: { mode: "proxy", name: "sample" },
    parameters: { protocol: "responses", reasoning_effort: "low", stream: true, store: false, max_output_tokens: 4096 },
    result: {
      calibration: "calibrated", candidate_count: 4, requested_match: "exact", requested_rank: 4,
      ranking: ["alpha", "beta", "gamma", primary.model].map((name, index) => ({
        id: name, rank: index + 1, score: [4.0000002, 4.0000001, 2, 1][index], probability: [0.4, 0.3, 0.2, 0.1][index],
      })),
      questions: [296, 310, 327].map((parsed, index) => ({
        sent: true, completed: true, status: "completed", parsed, minimum_count: [163, 172, 180][index],
        returned_model: index ? "other" : "", input_tokens: 100, output_tokens: 32, cached_tokens: 0, duration_ms: 500,
      })),
    },
  };
}

async function fingerprintPreview(history) {
  const page = await generationPage([run(8, primary), run(7, primary)]);
  const original = page.context.fetch;
  page.context.fetch = async (path, options) => path === "/api/model-fingerprint/runs?work_id=8"
    ? Response.json(history) : original(path, options);
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  return page;
}

test("旁证新提交只预览当前入口路线，不复用历史路线", async () => {
  for (const history of [[], [savedFingerprint()]]) {
    const page = await fingerprintPreview(history);
    assert.equal(page.node("preview-fingerprint-route").textContent, "直连 · 节点 current · 实例 未采集 · API 端点 未采集");
    if (history.length) assert.match(page.node("preview-fingerprint-result").textContent, /本轮采样路线：代理 sample/);
    assert.equal(page.fingerprintSubmissions.length, 0);
  }
});

function visibleFingerprintText(node) {
  if (node.hidden) return "";
  if (node.tagName === "DETAILS" && !node.open) return node.querySelector("summary").textContent;
  return node.content + node.children.map(visibleFingerprintText).join(" ");
}

test("旁证旧排名按原请求模型精确回看，缺少依据不宣称未收录", async () => {
  const record = savedFingerprint();
  delete record.result.requested_match;
  delete record.result.requested_rank;
  const page = await fingerprintPreview([record]);
  assert.match(visibleFingerprintText(page.node("preview-fingerprint-result")), /gpt-5-nano.*第 4 名.*10\.00%/);
  record.result.ranking[3].id += "-alias";
  const unknown = await fingerprintPreview([record]);
  const visible = visibleFingerprintText(unknown.node("preview-fingerprint-result"));
  assert.match(visible, /gpt-5-nano.*历史依据不足/);
  assert.doesNotMatch(visible, /未收录|alias|10\.00%/);
});

test("旁证先显示前三外的所测模型概率和主要候选，完整排名保留原始分数", async () => {
  const record = savedFingerprint();
  const page = await fingerprintPreview([record]);
  const result = page.node("preview-fingerprint-result");
  const visible = visibleFingerprintText(result);
  assert.match(visible, /所测模型 · 库内概率.*gpt-5-nano.*第 4 名.*10\.00%.*首位.*alpha.*40\.00%.*beta.*30\.00%.*gamma.*20\.00%/);
  assert.match(visible, /成功 3 次.*估算费用合计：未知/);
  assert.doesNotMatch(visible, /4\.000000[12]|fixture-41|store=false|解析 296/);
  const ranking = result.querySelectorAll("details").find(item => item.textContent.includes("完整候选排名"));
  ranking.open = true;
  assert.match(visibleFingerprintText(result), /分数不是百分比.*alpha.*4\.0000002.*beta.*4\.0000001.*gamma.*第 4 名.*gpt-5-nano.*10\.00%/);
  const sampling = result.querySelectorAll("details").find(item => item.textContent.includes("采样详情"));
  sampling.open = true;
  assert.match(visibleFingerprintText(result), /fixture-41.*store=false.*解析 296/);
  await page.finishFingerprint();
  assert.equal(result.hidden, false);
  assert.equal(result.querySelector(".fp-result-sampling"), sampling);
  assert.equal(sampling.open, true);
  assert.equal(page.fingerprintSubmissions.length, 0);
});

test("旁证逐轮区分零值、极小正值和不完整校准，仍按服务端判定显示采纳情况", async () => {
  const records = [0, 0.000001, 0.0001, null].map((probability, index) => {
    const record = savedFingerprint(41 + index);
    record.result.ranking[0].probability = 0.5 - probability;
    record.result.ranking[3].probability = probability;
    record.decision = { verdict: "ignored", reason: "自动检测关闭" };
    return record;
  });
  const page = await fingerprintPreview(records);
  const choices = page.node("preview-fingerprint-history");
  const result = page.node("preview-fingerprint-result");
  assert.match(visibleFingerprintText(result), /第 4 名.*概率分布无效.*首位.*alpha.*校准记录不完整/);
  assert.doesNotMatch(result.textContent, /%/);
  for (const [index, expected] of ["0.00%", "<0.01%", "0.01%"].entries()) {
    choices.children[index].click();
    const text = visibleFingerprintText(result);
    assert.equal(text.match(/第 4 名\s*(\S+%)/)?.[1], expected);
    assert.match(text, /未采纳.*自动检测关闭/);
  }
});

test("旁证所测模型的收录标记与名次须和当轮完整排名一致", async () => {
  const wrongRank = savedFingerprint();
  wrongRank.result.requested_rank = 1;
  const conflict = savedFingerprint(42);
  Object.assign(conflict.result, { requested_match: "not_in_reference", requested_rank: -1 });
  const duplicate = savedFingerprint(43);
  duplicate.result.ranking[2].id = primary.model;
  const partial = savedFingerprint(44);
  partial.result.ranking.pop();
  const legacy = savedFingerprint(45);
  delete legacy.result.requested_match;
  legacy.result.requested_rank = 2;
  const negative = savedFingerprint(46);
  delete negative.result.requested_match;
  negative.result.requested_rank = -1;
  const partialRanks = savedFingerprint(47);
  delete partialRanks.result.ranking[1].rank;
  const invalidFlags = [false, 0].map((flag, i) => {
    const record = savedFingerprint(48 + i);
    record.result.requested_match = flag;
    return record;
  });
  const page = await fingerprintPreview([wrongRank, conflict, duplicate, partial, legacy, negative, partialRanks, ...invalidFlags]);
  for (const choice of page.node("preview-fingerprint-history").children) {
    choice.click();
    const visible = visibleFingerprintText(page.node("preview-fingerprint-result"));
    assert.match(visible, /gpt-5-nano.*历史依据不足/);
    assert.doesNotMatch(visible, /未收录|第 4 名|10\.00%/);
  }
});

test("旁证未收录且无校准时只显示候选排名", async () => {
  const uncalibrated = savedFingerprint();
  uncalibrated.result.calibration = "unavailable";
  uncalibrated.result.requested_match = "not_in_reference";
  uncalibrated.result.requested_rank = -1;
  uncalibrated.result.ranking[3].id += "-alias";
  uncalibrated.result.ranking.forEach(item => delete item.probability);
  const other = await fingerprintPreview([uncalibrated]);
  const text = visibleFingerprintText(other.node("preview-fingerprint-result"));
  assert.match(text, /gpt-5-nano.*未收录.*首位.*alpha.*无适用校准/);
  assert.doesNotMatch(text, /%|alias/);
});

test("旁证取消与失败不回填历史概率，旧版取消原因和新状态均可识别", async () => {
  for (const [status, error, reason] of [["cancelled", null, "已取消"], ["error", "模型指纹运行已取消。", "已取消"],
    ["timeout", "模型指纹运行已取消。", "超时"], ["error", null, "失败"]]) {
    const page = await fingerprintPreview([savedFingerprint(), { ...savedFingerprint(42), status, error }]);
    assert.ok(page.node("preview-fingerprint-status").textContent.includes(reason));
    const result = visibleFingerprintText(page.node("preview-fingerprint-result"));
    assert.ok(result.includes(reason));
    assert.doesNotMatch(result, /%|alpha/);
    assert.match(result, /估算费用合计：未知/);
  }
});

test("旁证失败仍显示两次路线、请求设置、逐题事实及未知费用，不给部分排名", async () => {
  const record = savedFingerprint();
  record.status = "error";
  record.error = "有效数字不足。";
  Object.assign(record.sampling_route, { instance_id: "worker-b", endpoint_url: "https://sample.fixture.example/v1" });
  record.result.questions.pop();
  record.result.questions[0].estimate_usd = "0.001";
  Object.assign(record.result.questions[1], { completed: false, status: "insufficient_numbers", parsed: 171, output_tokens: null });
  const page = await fingerprintPreview([record]);
  const text = page.node("preview-fingerprint-result").textContent;
  assert.match(visibleFingerprintText(page.node("preview-fingerprint-result")), /第 2 题.*有效数字不足.*未得到排名/);
  for (const label of ["有效数字不足", "请求 2 次", "成功 1 次", "估算费用合计：未知", "作品路线：直连", "采样路线：代理 sample", "实例 worker-b · API 端点 https://sample.fixture.example/v1", "store=false", "响应模型：未返回", "0.001 USD", "解析 171", "最低 172", "输出 未知", "不能据此判定换模"]) assert.ok(text.includes(label), label);
  assert.doesNotMatch(text, /alpha|%|第 1 名/);
});

test("旁证中断按结构化标记及两种旧描述显示未知发送与合计", async () => {
  for (const reason of ["受理实例已停止", "请求是否发出未知", "请求是否已发出未知"]) {
    const record = savedFingerprint();
    record.status = "error";
    record.error = reason;
    record.result.send_unknown = reason === "受理实例已停止";
    record.result.estimate_usd = "0.001";
    record.result.questions = [{ sent: true, completed: true, estimate_usd: "0.001" }, { sent: false, status: "send_unknown" }];
    const page = await fingerprintPreview([record]);
    const text = page.node("preview-fingerprint-result").textContent;
    assert.match(text, /请求次数未知.*估算费用合计：未知.*0.001 USD.*第 2 题 · 发送情况未知/);
    assert.doesNotMatch(text, /未发送/);
  }
});

test("旁证历史分别显示不同首位，回看旧包不替换最新运行操作", async () => {
  const first = savedFingerprint();
  const second = savedFingerprint(53);
  second.result.ranking[0].id = "delta";
  second.result.ranking[0].probability = 0.416;
  second.result.ranking[3].probability = 0.084;
  const history = [first, second, { ...savedFingerprint(54), work_id: 7 }, { id: 55, work_id: 8, status: "running" }];
  const page = await fingerprintPreview(history);
  const choices = page.node("preview-fingerprint-history");
  assert.equal(choices.children.length, 3);
  assert.match(choices.children[0].textContent, /第 1 次.*gpt-5-nano.*10\.00%.*首位 alpha.*40\.00%/);
  assert.match(choices.children[1].textContent, /第 2 次.*gpt-5-nano.*8\.40%.*首位 delta.*41\.60%/);
  assert.doesNotMatch(choices.children[2].textContent, /%/);
  assert.doesNotMatch(visibleFingerprintText(page.node("preview-fingerprint-result")), /%/);
  choices.children[0].click();
  assert.equal(page.node("preview-fingerprint-start").disabled, true);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  history.at(-1).status = "error";
  await page.refresh([run(8, primary), run(7, primary)]);
  assert.equal(page.node("preview-fingerprint-package").textContent, "fixture-41");
  assert.match(page.node("preview-fingerprint-library").textContent, /本节点.*builtin-fixture.*就绪.*2 个模型/);
  assert.match(page.node("preview-fingerprint-models").textContent, /alpha.*beta/);
  assert.equal(page.node("preview-fingerprint-start").textContent, "再次发起旁证");
  assert.equal(page.fingerprintSubmissions.length, 0);
});

test("旁证终态补读失败保持未核实，后续刷新可恢复", async () => {
  const pending = { id: 52, work_id: 8, status: "running", model: primary.model };
  const terminal = { ...pending, status: "success", result: savedFingerprint().result };
  const page = await fingerprintPreview([pending]);
  const original = page.context.fetch;
  let failNextHistory = false;
  let historyReads = 0;
  let history = [pending];
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") {
      historyReads++;
      if (failNextHistory) {
        failNextHistory = false;
        throw new Error("读取终态历史失败");
      }
      return Response.json(history);
    }
    return original(path, options);
  };
  failNextHistory = true;
  vm.runInContext("detectionView.progress([], true)", page.context);
  await settle();
  assert.equal(historyReads, 1);
  assert.match(page.node("preview-fingerprint-status").textContent, /尚未核实/);
  assert.equal(page.node("preview-fingerprint-start").disabled, true);
  assert.equal(page.fingerprintSubmissions.length, 0);

  history = [terminal];
  await page.refresh();
  assert.equal(historyReads, 2);
  assert.match(page.node("preview-fingerprint-status").textContent, /已完成/);
  assert.equal(page.node("preview-fingerprint-start").disabled, false);
  assert.equal(page.fingerprintSubmissions.length, 0);

  history = [{ ...terminal, status: "error", error: "模拟失败" }];
  vm.runInContext("detectionView.progress([], true)", page.context);
  await settle();
  assert.equal(historyReads, 3);
  assert.match(page.node("preview-fingerprint-status").textContent, /检测失败/);
  assert.equal(page.node("preview-fingerprint-start").disabled, false);
});

test("旁证核对期间禁用旧结果，补读失败只随本作品进度恢复并保留新轮次", async () => {
  const page = await fingerprintPreview([savedFingerprint()]);
  const start = page.node("preview-fingerprint-start");
  const status = page.node("preview-fingerprint-status");
  const original = page.context.fetch;
  const held = deferred();
  const reads = [];
  page.context.fetch = async (path, options) => {
    if (path.startsWith("/api/model-fingerprint/")) reads.push(path);
    if (path === "/api/model-fingerprint/runs?work_id=8") {
      return reads.length === 1 ? held.promise : Response.json([savedFingerprint(), fpRun(42, primary, "error", { work_id: 8 })]);
    }
    return original(path, options);
  };
  assert.equal(start.disabled, false);
  await page.fingerprintEvent(10, [], 1);
  assert.equal(start.disabled, true);
  assert.match(status.textContent, /尚未核实/);
  held.resolve(Response.json({ error: "暂时不可用" }, { status: 503 }));
  await settle();
  await page.fingerprintEvent(11, [fpRun(43, primary, "running", { work_id: 7 })], 1);
  assert.equal(reads.length, 1);
  assert.match(status.textContent, /尚未核实/);
  const live = fpRun(44, primary, "running", { work_id: 8 });
  await page.fingerprintEvent(12, [live], 1);
  assert.deepEqual(reads, Array(2).fill("/api/model-fingerprint/runs?work_id=8"));
  assert.match(status.textContent, /采样中/);
  assert.match(page.node("preview-fingerprint-history").textContent, /检测失败.*采样中/);
  assert.equal(start.disabled, true);
  assert.equal(page.fingerprintSubmissions.length, 0);
});

test("旁证迟到提交不覆盖另一作品或触发另一作品重读", async () => {
  const page = await fingerprintPreview([]);
  const original = page.context.fetch;
  const late = deferred();
  let reads = 0;
  page.context.fetch = (path, options) => {
    if (path === "/api/model-fingerprint/runs") return late.promise;
    if (path === "/api/model-fingerprint/runs?work_id=7") reads++;
    return original(path, options);
  };
  page.node("preview-fingerprint-start").click();
  page.node("preview-next").click();
  await settle();
  late.resolve(Response.json({ id: 77 }, { status: 202 }));
  await settle();
  assert.equal(reads, 1);
  assert.equal(page.node("preview-fingerprint-message").hidden, true);
  assert.equal(page.node("preview-fingerprint-details").open, false);
  assert.equal(page.node("single-preview").src, "/api/runs/7/preview");
});

test("作品预览旁证默认只读历史，明确点击后才提交", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  const fingerprint = [];
  const submissions = [];
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json(fingerprint);
    if (path === "/api/model-fingerprint/runs") {
      submissions.push(JSON.parse(options.body));
      fingerprint.push({ id: 11, work_id: 8, status: "queued", model: primary.model, created_at: new Date().toISOString() });
      return Response.json({ id: 11 }, { status: 202 });
    }
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  assert.equal(submissions.length, 0);
  assert.match(page.node("preview-fingerprint-status").textContent, /未运行/);
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.equal(submissions.length, 1);
  assert.equal(submissions[0].work_id, 8);
  assert.match(page.node("preview-fingerprint-status").textContent, /排队中/);
});

test("作品预览旁证显示运行中的当前题次和已记录事实", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json([{
      id: 11, work_id: 8, status: "running", model: primary.model,
      package_version: "dubias-fixed-zh-en-zh-v1", sampling_route: { mode: "direct" },
      created_at: new Date(Date.now() - 2500).toISOString(), started_at: new Date(Date.now() - 2000).toISOString(),
      result: { candidate_count: 89, questions: [{ sent: true, completed: true, parsed: 296, duration_ms: 700, returned_model: "gpt-5-nano" }] },
    }]);
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  assert.match(page.node("preview-fingerprint-status").textContent, /采样中/);
  assert.match(page.node("preview-fingerprint-result").textContent, /正在采样第 2\/3 题/);
  const result = page.node("preview-fingerprint-result");
  result.querySelector("details").open = true;
  await page.refresh([current]);
  assert.match(visibleFingerprintText(result), /gpt-5-nano.*解析 296/);
  assert.equal(page.fingerprintSubmissions.length, 0);
});

test("作品预览旁证可以取消排队中的运行", async () => {
  const current = run(8, primary);
  const page = await generationPage([current], [primary]);
  const originalFetch = page.context.fetch;
  const writes = [];
  let active = { id: 11, work_id: 8, status: "queued", model: primary.model, created_at: new Date().toISOString() };
  page.context.fetch = async (path, options) => {
    if (path === "/api/model-fingerprint/runs?work_id=8") return Response.json(active ? [active] : []);
    if (path === "/api/model-fingerprint/runs") {
      active = { ...active, status: "queued" };
      return Response.json({ id: active.id }, { status: 202 });
    }
    const fingerprintCancel = /^\/api\/model-fingerprint\/runs\/(\d+)\/cancel$/.exec(path);
    if (fingerprintCancel) {
      writes.push({ id: Number(fingerprintCancel[1]), ...JSON.parse(options.body) });
      active = { ...active, status: "error", error: "模型指纹运行已取消。" };
      return Response.json({ id: Number(fingerprintCancel[1]) }, { status: 202 });
    }
    return originalFetch(path, options);
  };
  page.navigation("groups").click();
  await settle();
  page.openRow(primary);
  await settle();
  page.historyRow(primary).cards.get(8).preview.click();
  await settle();
  page.node("preview-fingerprint-start").click();
  await settle();
  assert.equal(page.node("preview-fingerprint-cancel").hidden, false);
  page.node("preview-fingerprint-cancel").click();
  await settle();
  assert.deepEqual(writes, [{ id: 11, work_id: 8 }]);
  assert.equal(page.node("preview-fingerprint-cancel").hidden, true);
});

test("分组只读取当前页，游标和跨页评审不依赖全量状态，空闲和重复展开复用结果", async () => {
  const history = Array.from({length: 13}, (_, i) => run(i + 1, primary));
  const groups = [primary, ...Array.from({length: 12}, (_, i) => ({...secondary, id: 100 + i}))];
  const page = await generationPage(history, groups);
  page.navigation("groups").click();
  await settle();
  const calls = name => page.requests.filter(path => path.startsWith(`/api/workbench/${name}`));
  assert.ok(!page.requests.includes("/api/state"));
  assert.equal(calls("history").length, 0);
  assert.equal(new URLSearchParams(calls("summary").at(-1).split("?")[1]).get("groups").split(",").length, 10);
  page.openRow(primary);
  await settle();
  const row = page.historyRow(primary);
  assert.equal(row.cards.size, 4);
  const toggle = row.node.parent.parent.querySelector(".history-toggle");
  toggle.click(); toggle.click();
  await settle();
  assert.equal(calls("history").length, 1);
  const count = page.requests.length;
  await page.poll(history, 30000);
  assert.deepEqual(page.requests.slice(count), ["/api/workbench/changes"]);
  row.cards.get(10).preview.click();
  await settle();
  page.node("preview-pass").click();
  await settle();
  assert.equal(page.node("single-preview").src, "/api/runs/9/preview");
  page.node("preview-dialog").close();
  row.more.click();
  await settle();
  assert.ok(calls("history").some(path => path.includes("&cursor=")));
  assert.equal(row.cards.size, 8);
  const before = calls("config").length;
  page.node("history-refresh").click();
  await settle();
  assert.equal(calls("config").length, before + 1);
  await page.context.focusGroupDetectionTarget({...history[0], run_id: 1});
  assert.ok(calls("history").some(path => path.includes("&anchor=1")));
  assert.ok(row.cards.has(1));
  page.hide();
});

test("其他组生成或评审不重读已展开的多页历史，本组旧作改判仍更新", async () => {
  const works = Array.from({ length: 8 }, (_, i) => run(i + 1, primary));
  const page = await openRankedGroups(works, [primary, secondary], () => rankedPage([primary, secondary]));
  page.openRow(primary);
  await settle();
  const row = page.historyRow(primary);
  row.more.click();
  await settle();
  assert.equal(row.cards.size, 8);
  const start = page.requests.length;
  const other = run(9, secondary);
  await page.poll([...works, other]);
  const reviewed = { ...other, judgment: "pass" };
  await page.poll([...works, reviewed]);
  assert.deepEqual(page.requests.slice(start).filter(path => path.startsWith("/api/workbench/history?")), []);
  await page.poll([{ ...works[0], judgment: "fail" }, ...works.slice(1), reviewed]);
  assert.equal(row.cards.get(1).run.judgment, "fail");
  assert.equal(row.cards.size, 8);
});

test("刷新分组遇到新作品时，展开组只重读一次并显示新作品", async () => {
  const page = await openRankedGroups([run(1, primary)], [primary], () => rankedPage([primary]));
  page.openRow(primary);
  await settle();
  const start = page.requests.length;
  page.updateState([run(2, primary), run(1, primary)]);
  page.node("history-refresh").click();
  await settle();
  assert.ok(page.historyRow(primary).cards.has(2));
  assert.deepEqual(page.requests.slice(start).filter(path => path.startsWith("/api/workbench/history?")),
    ["/api/workbench/history?group_id=9"]);
});

test("刷新时历史先读到旧评审，随后返回的新摘要不能把旧作品标为已更新", async () => {
  const work = { ...run(1, primary), judgment: "pass" };
  const page = await openRankedGroups([work], [primary], () => rankedPage([primary]));
  page.openRow(primary);
  await settle();
  const original = page.context.fetch;
  const held = deferred();
  page.context.fetch = async (path, options) => {
    if (path.startsWith("/api/workbench/summary?")) await held.promise;
    return original(path, options);
  };
  page.node("history-refresh").click();
  await settle();
  const updated = [{ ...work, judgment: "fail" }];
  page.updateState(updated);
  held.resolve();
  await settle();
  await page.poll(updated);
  assert.equal(page.historyRow(primary).cards.get(1).run.judgment, "fail");
});

test("生成完成后摘要暂时失败，下一轮例行检查恢复终态并停止重读", async () => {
  const page = await openRankedGroups([run(1, primary, "running")], [primary], () => rankedPage([primary]));
  page.openRow(primary);
  await settle();
  const original = page.context.fetch;
  let fail = true;
  page.context.fetch = (path, options) => {
    if (fail && path.startsWith("/api/workbench/summary?")) {
      fail = false;
      return Response.json({ error: "暂时不可用" }, { status: 503 });
    }
    return original(path, options);
  };
  const completed = [run(1, primary)];
  await page.poll(completed, 2000);
  assert.match(page.node("history-updated").textContent, /下次检查时重试/);
  await page.poll(completed, 30000);
  assert.match(page.node("history-updated").textContent, /^更新于/);
  assert.equal(page.historyRow(primary).cards.get(1).run.status, "success");
  const start = page.requests.length;
  await page.poll(completed, 30000);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/changes"]);
});

test("隐藏中止在途历史，恢复后补读；游标过期不拼接旧页", async () => {
  const history = Array.from({ length: 9 }, (_, i) => run(i + 1, primary));
  const page = await generationPage(history, [primary]);
  page.navigation("groups").click();
  await settle();
  const original = page.context.fetch;
  const held = deferred();
  const reads = [];
  page.context.fetch = (path, options) => {
    if (path.startsWith("/api/workbench/history?")) {
      reads.push(options.signal);
      if (reads.length === 1) return held.promise;
      if (reads.length === 3) return Response.json({ error: "历史已变化" }, { status: 409 });
    }
    return original(path, options);
  };
  page.openRow(primary);
  const row = page.historyRow(primary);
  page.hide();
  assert.equal(reads[0].aborted, true);
  await page.refresh(history);
  held.resolve(Response.json({runs: []}));
  await settle();
  assert.equal(row.cards.size, 4);
  row.more.click();
  await settle();
  assert.equal(reads.length, 4);
  assert.equal(row.cards.size, 4);
  row.more.click();
  await settle();
  assert.equal(row.cards.size, 8);
});

test("收起分组取消历史，关闭评审中止导航和旁证读取", async () => {
  const page = await generationPage([run(1, primary)], [primary]);
  page.navigation("groups").click();
  await settle();
  const original = page.context.fetch;
  const held = deferred();
  const signals = [];
  page.context.fetch = (path, options) => {
    if ((path.includes("/history?") && !signals.length) || path.includes("/review?") || path.includes("/model-fingerprint/")) {
      signals.push(options.signal);
      return held.promise;
    }
    return original(path, options);
  };
  page.openRow(primary);
  const row = page.historyRow(primary);
  const toggle = row.node.parent.parent.querySelector(".history-toggle");
  toggle.click();
  assert.equal(signals[0].aborted, true);
  toggle.click();
  await settle();
  row.cards.get(1).preview.click();
  page.node("preview-dialog").close();
  assert.equal(signals.length, 4);
  assert.ok(signals.every(signal => signal.aborted));
  held.resolve(Response.json({runs: []}));
  await settle();
});

test("异常通知可定位被筛掉的旧作，重试沿用原模型，返回最近作品恢复四条", async () => {
  const timeout = run(1, { ...primary, model: secondary.model }, "timeout");
  const history = [timeout, ...Array.from({ length: 8 }, (_, i) => run(i + 2, primary))];
  history.at(-1).judgment = "fail";
  const page = await generationPage(history, [primary, secondary]);
  page.navigation("groups").click();
  const hide = page.node("history-passed-only");
  hide.checked = true;
  hide.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(page.node("history-count").textContent, "1");
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    if (path === "/api/notifications/summary") return Response.json({ latest_id: 1, unread: 0 });
    if (path.startsWith("/api/notifications?")) return Response.json({ items: [
      { id: 1, event: "manual_failed", run: timeout, result: "timeout", read: true, created_ms: Date.now() },
    ] });
    return original(path, options);
  };
  page.node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), page.context);
  page.node("notification-bell").click();
  await settle();
  page.node("notification-list").children[0].click();
  await settle();
  const row = page.historyRow(primary);
  assert.equal(hide.checked, false);
  assert.equal(page.node("history-count").textContent, "2");
  assert.ok(row.cards.has(1));
  assert.equal(row.collapse.textContent, "返回最近作品");
  row.cards.get(1).retry.click();
  assert.equal(page.submissions[0].body.model, timeout.model);
  page.submissions[0].resolve(Response.json({ error: "合成拒绝" }, { status: 400 }));
  await settle();
  row.collapse.click();
  await settle();
  assert.deepEqual([...row.cards.keys()], [9, 8, 7, 6]);
});

function rankedPage(groups, page = 1, total = groups.length) {
  return Response.json({
    groups: groups.map(group => ({ station_id: station.id, station_name: station.name,
      group_id: group.id, group_name: group.name, total: 0, directory_only: true, source: "unknown" })),
    page, page_size: 10, total, snapshot: "fixed", models: [primary.model, secondary.model],
  });
}

async function openRankedGroups(runs, groups, rankings, excludeFailed = false) {
  const page = await generationPage(runs, groups, rankings, undefined, undefined, undefined, true);
  page.node("history-passed-only").checked = excludeFailed;
  page.navigation("groups").click();
  await settle();
  return page;
}

const summaryReads = page => page.requests.filter(path => path.startsWith("/api/workbench/summary?"));

test("服务端分页期间不从本地目录预取摘要，筛选后严格按返回顺序和范围加载", async () => {
  const filtered = deferred();
  const page = await openRankedGroups([run(1, primary), run(2, secondary)], [primary, secondary],
    q => q.has("model") ? filtered.promise : rankedPage([secondary, primary]));
  assert.deepEqual(summaryReads(page), ["/api/workbench/summary?groups=10,9"]);
  assert.equal(page.node("history").querySelector(".history-ranking").hidden, true);
  const model = page.node("history-ranking-model");
  model.value = secondary.model;
  model.dispatchEvent(new Event("change"));
  await settle();
  assert.equal(summaryReads(page).length, 1);
  assert.equal(page.node("history").hidden, true);
  assert.equal(page.node("history-pagination").hidden, true);
  filtered.resolve(rankedPage([secondary]));
  await settle();
  assert.deepEqual(summaryReads(page).slice(1), ["/api/workbench/summary?groups=10&model=gpt-5-mini"]);
  assert.equal(page.node("history-count").textContent, "1");
  assert.ok(!page.node("history").textContent.includes(primary.name));
});

test("异常通知解除不过关筛选时一次定位服务端目标页，只请求命中页的摘要和锚点", async () => {
  const failed = { ...run(1, primary), judgment: "fail" };
  const timeout = run(2, primary, "timeout");
  const first = Array.from({ length: 10 }, (_, i) => ({ ...secondary, id: 100 + i }));
  const page = await openRankedGroups([failed, timeout], [...first, primary], q => {
    if (q.has("exclude_failed")) return rankedPage(first);
    if (q.get("locate_group") === "9") return rankedPage([primary], 2, 11);
    return rankedPage(first, 1, 11);
  }, true);
  const start = page.requests.length;
  const focused = await page.context.focusGroupDetectionTarget({ ...timeout, run_id: 2 });
  assert.equal(focused, true);
  assert.equal(page.node("history-pagination-page").textContent, "第 2 / 2 页");
  assert.deepEqual(page.requests.slice(start), [
    "/api/group-rankings?period=7d&page=1&page_size=10&locate_group=9",
    "/api/workbench/summary?groups=9", "/api/workbench/history?group_id=9&anchor=2",
  ]);
  assert.equal(page.document.activeElement.textContent, "重试");
});

test("异常通知单独展示下架分组的历史，不能重试或改变排名", async () => {
  const older = run(1, primary);
  const timeout = run(2, primary, "timeout");
  const page = await openRankedGroups([timeout, older], [{ ...primary, relay_unavailable: true }, secondary], () => rankedPage([secondary]));
  const start = page.requests.length;
  assert.equal(await page.context.focusGroupDetectionTarget({ ...timeout, run_id: 2 }), true);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/history?group_id=9&anchor=2"]);
  assert.equal(page.node("history-count").textContent, "1");
  assert.ok(!page.node("history").textContent.includes(primary.name));
  const linked = page.node("notification-history");
  assert.equal(linked.hidden, false);
  assert.match(linked.textContent, /超时/);
  assert.equal(page.historyRow(primary).cards.get(2).retry.disabled, true);
  assert.equal(page.historyRow(primary).generate.disabled, true);
  const beforeUpdate = page.requests.length;
  await page.poll([timeout, older, run(3, secondary)]);
  assert.deepEqual(page.requests.slice(beforeUpdate).filter(path => path.startsWith("/api/workbench/history?")), []);
  assert.ok(page.historyRow(primary).cards.has(2));
  await page.poll([timeout, { ...older, judgment: "pass" }, run(3, secondary)]);
  assert.equal(page.historyRow(primary).cards.get(1).run.judgment, "pass");
  page.node("history-ranking-retry").click();
  await settle();
  assert.equal(linked.hidden, true);
});

test("刷新分组回到第一页，绕过旧缓存，不读取旧页或本地目录的作品", async () => {
  const first = Array.from({ length: 10 }, (_, i) => ({ ...secondary, id: 100 + i }));
  const next = deferred();
  let refreshing = false;
  const page = await openRankedGroups([run(1, primary)], [...first, primary, secondary], q => {
    if (refreshing) return next.promise;
    return q.get("page") === "2" ? rankedPage([primary], 2, 11) : rankedPage(first, 1, 11);
  });
  page.node("history-page-next").click();
  await settle();
  page.openRow(primary);
  await settle();
  const reads = [];
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    reads.push({path, cache: options.headers?.["Cache-Control"]});
    return original(path, options);
  };
  refreshing = true;
  page.node("history-refresh").click();
  await settle();
  assert.deepEqual(reads.filter(r => r.path.startsWith("/api/group-rankings?")), [
    {path: "/api/group-rankings?period=7d&page=1&page_size=10", cache: "no-cache"},
  ]);
  assert.ok(!reads.some(r => /summary|history/.test(r.path)));
  next.resolve(rankedPage(first, 1, 11));
  await settle();
  assert.equal(page.node("history-pagination-page").textContent, "第 1 / 2 页");
  assert.deepEqual(reads.filter(r => /summary|history/.test(r.path)).map(r => r.path), [`/api/workbench/summary?groups=${first.map(group => group.id).join(",")}`]);
  assert.ok(reads.every(r => r.cache === "no-cache"));
});

test("翻页立即中止旧摘要和展开历史，迟到响应及轮询不重启旧页读取", async () => {
  const next = deferred();
  const page = await openRankedGroups([], [primary, secondary], q => q.get("page") === "2" ? next.promise : rankedPage([primary], 1, 11));
  const held = deferred();
  const original = page.context.fetch;
  const signals = [];
  page.context.fetch = (path, options) => {
    if (/workbench\/(summary\?groups|history\?group_id)=9/.test(path)) {
      signals.push(options.signal);
      return held.promise;
    }
    return original(path, options);
  };
  await page.poll([run(1, primary)]);
  page.openRow(primary);
  assert.equal(signals.length, 2);
  page.node("history-page-next").click();
  assert.ok(signals.every(signal => signal.aborted));
  await page.poll([run(2, primary)]);
  assert.equal(signals.length, 2);
  next.resolve(rankedPage([secondary], 2, 11));
  await settle();
  held.resolve(Response.json({runs: [run(1, primary)]}));
  await settle();
  assert.equal(page.node("history").children.length, 1);
  assert.equal(page.node("history").querySelector(".history-group-name").textContent, secondary.name);
  assert.equal(summaryReads(page).at(-1), "/api/workbench/summary?groups=10");
});

test("重新进入分组等待本轮版本，排名先返回也不按上一轮版本读取新页摘要", async () => {
  let group = primary;
  const page = await openRankedGroups([run(1, primary)], [primary, secondary], () => rankedPage([group]));
  page.navigation("overview").click();
  await settle();
  const resume = page.delayState();
  group = secondary;
  page.navigation("groups").click();
  await settle();
  assert.equal(summaryReads(page).length, 1);
  resume([run(2, secondary)]);
  await settle();
  assert.deepEqual(summaryReads(page).slice(1), ["/api/workbench/summary?groups=10"]);
  assert.equal(page.requests.filter(path => path.startsWith("/api/group-rankings?")).length, 2);
});

test("首页通知可预选尚未挂载的模型，返回时不发起隐藏的排名或作品定位", async () => {
  const held = deferred();
  const timeout = run(1, primary, "timeout");
  const page = await generationPage([timeout], [primary], () => held.promise, undefined, undefined, undefined, true);
  const select = page.node("history-ranking-model");
  let value = "";
  Object.defineProperty(select, "value", {
    get: () => value,
    set: model => { value = select.children.some(option => option.value === model) ? model : ""; },
  });
  const original = page.context.fetch;
  page.context.fetch = (path, options) => {
    if (path === "/api/notifications/summary") return Response.json({ latest_id: 1, unread: 0 });
    if (path.startsWith("/api/notifications?")) return Response.json({ items: [
      { id: 1, event: "manual_failed", run: timeout, result: "timeout", read: true, created_ms: Date.now() },
    ] });
    return original(path, options);
  };
  page.node("notification-panel").hidden = true;
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), page.context);
  page.node("notification-bell").click();
  await settle();
  page.node("notification-list").children[0].click();
  await settle();
  const rankings = () => page.requests.filter(path => path.startsWith("/api/group-rankings?"));
  assert.deepEqual(rankings(), ["/api/group-rankings?period=7d&model=gpt-5-nano&group_ids=9&page=1&page_size=10"]);
  page.node("detection-back").click();
  held.resolve(rankedPage([primary]));
  await settle();
  assert.equal(rankings().length, 1);
  assert.equal(select.value, "");
  assert.equal(page.node("page-groups").hidden, true);
  assert.ok(!page.requests.some(path => path.startsWith("/api/workbench/history?")));
});

test("服务端页大小请求失败时保留原页，回滚选择且不覆盖偏好", async () => {
  const held = deferred();
  const page = await openRankedGroups([], [primary], q => q.get("page_size") === "50" ? held.promise : rankedPage([primary]));
  const size = page.node("history-page-size");
  size.value = "50";
  size.dispatchEvent(new Event("change"));
  assert.equal(page.pageStorage.has("relay-page-size:rankings"), false);
  held.resolve(Response.json({ error: "暂不可用" }, { status: 503 }));
  await settle();
  assert.equal(size.value, "10");
  assert.equal(page.pageStorage.has("relay-page-size:rankings"), false);
  assert.equal(page.node("history").children.length, 1);
  assert.equal(summaryReads(page).length, 1);
});

test("同轮分组排名合并并发与已完成的读取，手动刷新和下一轮不复用旧结果", async () => {
  let calls = 0;
  const page = await openRankedGroups([], [primary], () => { calls++; return rankedPage([primary]); });
  await settle();
  const read = page.context.loadGroupRankings;
  await Promise.all([read(), read()]);
  await read();
  assert.equal(calls, 2);
  page.node("history-ranking-retry").click();
  await read();
  assert.equal(calls, 3);
  await settle();
  await read();
  assert.equal(calls, 4);
  assert.equal(summaryReads(page).length, 1);
});

test("重进分组版本先更新时也只为新排名读取作品，不恢复旧页展开请求", async () => {
  const held = deferred();
  let returning = false;
  const page = await openRankedGroups([run(1, primary)], [primary, secondary], () => returning ? held.promise : rankedPage([primary]));
  page.openRow(primary);
  await settle();
  page.navigation("overview").click();
  await settle();
  page.updateState([run(2, secondary)]);
  const start = page.requests.length;
  returning = true;
  page.navigation("groups").click();
  await settle();
  const works = () => page.requests.slice(start).filter(path => /workbench\/(summary|history)/.test(path));
  assert.deepEqual(works(), []);
  held.resolve(rankedPage([secondary]));
  await settle();
  assert.deepEqual(works(), ["/api/workbench/summary?groups=10"]);
});

test("首次服务端排名失败不把配置目录当作第一页，重试成功才读取摘要", async () => {
  let retry = false;
  const page = await openRankedGroups([], [primary, secondary], () => retry ? rankedPage([secondary]) :
    Response.json({ error: "暂不可用" }, { status: 503 }));
  assert.deepEqual(summaryReads(page), []);
  assert.equal(page.node("history").hidden, true);
  assert.equal(page.node("history-ranking-retry").hidden, false);
  retry = true;
  page.node("history-ranking-retry").click();
  await settle();
  assert.deepEqual(summaryReads(page), ["/api/workbench/summary?groups=10"]);
});

const fpBatch = "00000000-0000-4000-8000-000000000002";
function fpRun(id, group, status, extra = {}) {
  return { ...run(id, group, status), source: "batch", batch_id: fpBatch, round: 1, work_id: 0, ...extra };
}

async function fingerprintPage({ groups = [primary, secondary], work = [], records = [], hash, respond, enabled = true } = {}) {
  const writes = [];
  const options = {
    hash,
    respond(path, request) {
      const url = new URL(path, "https://fixture.example");
      const query = url.searchParams;
      const route = url.pathname.replace(/^\/api\/model-fingerprint\//, "");
      const data = request.body && JSON.parse(request.body);
      if (path.startsWith("/api/model-fingerprint/")) assert.equal(request.method, data ? "POST" : "GET");
      if (data) writes.push({ route, data });
      const response = respond?.(route, query, data);
      if (response) return response;
      if (route === "targets") return Response.json(groups.map(group => ({
        group_id: group.id, station_id: station.id, models: group.models || [group.model],
      })));
      if (route === "package") return Response.json({ version: "fixture", enabled, calibrated: true,
        models: [{ id: primary.model }] });
      if (route === "batches") return Response.json({ batch_id: data.submission_id, run_ids: [1] });
      if (route === "batches/cancel") return Response.json({ cancelled: true });
      if (route === "history") {
        const filtered = records.filter(item => (!query.has("before_id") || item.id < Number(query.get("before_id"))) &&
          ["group_id", "batch_id", "model", "source"].every(name => !query.has(name) || String(item[name]) === query.get(name)));
        if (query.has("run_id")) return Response.json({ runs: filtered.filter(item => item.id === Number(query.get("run_id"))) });
        if (query.get("view") === "latest") {
          const latest = new Map();
          for (const { station_id, group_id, status, cancel_requested } of filtered) {
            const key = `${station_id}/${group_id}`;
            if (!latest.has(key)) latest.set(key, { station_id, group_id, status, cancel_requested });
          }
          return Response.json({ latest: [...latest.values()] });
        }
        const limit = query.has("batch_id") ? 300 : 100;
        const runs = filtered.slice(0, limit).map(({ result, ...run }) => ({ ...run, result: result && {
          first: result.ranking?.[0].id, probability: result.ranking?.[0].probability,
          completed: result.questions?.filter(question => question.completed).length, estimate_usd: result.estimate_usd,
        } }));
        return Response.json({ ids: runs.map(run => run.id), runs, has_more: filtered.length > limit });
      }
    },
  };
  const page = await generationPage(work, groups, undefined, undefined, undefined, undefined, true, options);
  page.window.confirm = () => true;
  const fp = name => page.node("fp-" + name);
  const change = (input, value) => {
    if (typeof value === "boolean") input.checked = value;
    else input.value = value;
    input.dispatchEvent(new Event(input.type === "search" ? "input" : "change"));
  };
  const click = (parent, pattern) => {
    const action = fp(parent).querySelectorAll("button").find(node => pattern.exec(node.textContent));
    assert.ok(action, `${pattern} in ${parent}`);
    action.click();
  };
  return { ...page, writes, fp, change, click, async enter() { page.navigation("fingerprint").click(); await settle(); } };
}

test("独立指纹：全部分组预选当前模型，不要求作品，不改变鹈鹕选择，目录外明确勾选后单次提交", async () => {
  const page = await fingerprintPage();
  const { fp, change, writes } = page;
  page.navigation("groups").click();
  await settle();
  page.selectModel(primary, "gpt-7-custom");
  page.row(primary).parent.parent.querySelector(".history-group-fingerprint").click();
  await settle();
  assert.equal(page.node("page-crumb").textContent, "模型指纹检测");
  assert.match(fp("library").textContent, /本节点.*fixture.*就绪.*其他节点.*同步.*重启/);
  assert.equal(fp("catalog").textContent, primary.model);
  const model = fp("models").querySelector("input");
  assert.equal(model.value, "gpt-7-custom");
  assert.match(fp("plan").textContent, /测试站.*主分组.*目录外.*未收录/);
  assert.equal(fp("submit").disabled, true);
  change(model, "");
  assert.equal(model.value, "");
  change(model, "gpt-5-image");
  assert.equal(fp("submit").disabled, true);
  change(model, secondary.model);
  assert.equal(page.historyRow(primary).model.value, "gpt-7-custom");
  change(fp("plan").querySelector("input"), true);
  assert.match(fp("cost").textContent, /最多 3 次.*费用未知/);
  assert.equal(writes.length, 0);
  fp("submit").click();
  fp("submit").click();
  await settle();
  assert.deepEqual(writes, [{ route: "batches", data: {
    submission_id: "00000000-0000-4000-8000-000000000001", confirmed: false, rounds: 1,
    targets: [{ station_id: 7, group_id: 9, model: secondary.model, outside_catalog: true }],
  } }]);
  assert.equal(page.window.location.hash, "#fingerprint=" + writes[0].data.submission_id);
});

test("独立指纹：两目录分别核对、重复模型去重，两目标三轮确认前不发送，返回修改重置确认", async () => {
  const { enter, fp, change, writes } = await fingerprintPage();
  await enter();
  fp("select").click();
  assert.equal(fp("models").querySelector("input").value, primary.model);
  fp("add").click();
  const input = fp("models").querySelectorAll("input")[1];
  change(input, primary.model);
  assert.equal(fp("plan").children.length, 2);
  change(input, secondary.model);
  assert.deepEqual(fp("plan").querySelectorAll("input").map(node => node.checked), [true, false, false, true]);
  assert.match(fp("plan").textContent, /目录内 · 特征库已收录.*目录外 · 特征库未收录.*目录外 · 特征库已收录.*目录内 · 特征库未收录/);
  change(fp("rounds"), "3");
  assert.match(fp("cost").textContent, /2 个目标 × 3 轮，最多 18 次/);
  fp("submit").click();
  assert.ok(fp("confirm").open);
  assert.equal(fp("confirm-list").children.length, 2);
  assert.doesNotMatch(fp("confirm-list").textContent, /目录外/);
  fp("execute").click();
  change(fp("risk"), true);
  fp("back").click();
  fp("submit").click();
  assert.equal(fp("execute").disabled, true);
  assert.equal(writes.length, 0);
  change(fp("risk"), true);
  fp("execute").click();
  await settle();
  assert.equal(writes.length, 1);
  assert.deepEqual(writes[0].data.targets, [primary, secondary].map(group => ({
    station_id: 7, group_id: group.id, model: group.model, outside_catalog: false,
  })));
  assert.equal(writes[0].data.confirmed, true);
  assert.equal(writes[0].data.rounds, 3);
});

test("指纹历史：按模型查询、展开明细和查看组合历史不提交检测", async () => {
  const page = await fingerprintPage({ records: [fpRun(2, secondary, "success"), fpRun(1, primary, "success")] });
  const { fp, click, writes } = page;
  await page.enter();
  fp("records").click();
  await settle();
  const rows = () => fp("runs").children.map(row => row.dataset.runId);
  assert.deepEqual(rows(), ["2", "1"]);
  fp("history-model").value = primary.model;
  fp("history-model").dispatchEvent(Object.assign(new Event("keydown"), { key: "Enter" }));
  await settle();
  assert.deepEqual(rows(), ["1"]);
  const detail = fp("runs").children[0].querySelector("details");
  detail.open = true;
  detail.dispatchEvent(new Event("toggle"));
  await settle();
  assert.ok(page.requests.includes("/api/model-fingerprint/history?run_id=1"));
  click("runs", /组合历史/);
  await settle();
  assert.equal(fp("history-group").value, String(primary.id));
  fp("all").click();
  await settle();
  assert.deepEqual(rows(), ["2", "1"]);
  assert.deepEqual(writes, []);
});

test("指纹历史：跨窗新增和逐题进度只合并本页，翻页不混入新任务", async () => {
  const records = Array.from({ length: 100 }, (_, i) => fpRun(100 - i, primary, "success"));
  const page = await fingerprintPage({ records });
  const { fp, click } = page;
  await page.enter();
  fp("records").click();
  await settle();
  const reads = () => page.requests.filter(path => path.includes("model-fingerprint/history"));
  const live = fpRun(101, primary, "running", { result: { questions: [{ completed: true }] } });
  await page.fingerprintEvent(1, [live]);
  const list = fp("runs");
  assert.equal(list.children[0].dataset.runId, "101");
  assert.match(list.children[0].textContent, /第 2\/3 题/);
  assert.equal(list.children.length, 100);
  assert.equal(list.children.at(-1).dataset.runId, "2");
  await page.fingerprintEvent(2, [{ ...live, cancel_requested: true }]);
  assert.match(list.children[0].textContent, /正在取消/);
  assert.equal(reads().length, 1);
  click("pages", /下一页/);
  await settle();
  assert.match(reads().at(-1), /before_id=2/);
  assert.deepEqual(list.children.map(row => row.dataset.runId), ["1"]);
});

test("指纹历史：跨窗插入不会关闭已展开的旧轮次或重新获取明细", async () => {
  const page = await fingerprintPage({ records: [fpRun(10, primary, "success")] });
  await page.enter();
  page.fp("records").click();
  await settle();
  const list = page.fp("runs");
  const detail = list.children[0].querySelector("details");
  detail.open = true;
  detail.dispatchEvent(new Event("toggle"));
  await settle();
  const start = page.requests.length;
  await page.fingerprintEvent(1, [fpRun(11, secondary, "running")]);
  assert.equal(list.children[1].querySelector("details"), detail);
  assert.equal(detail.open, true);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/changes"]);
});

test("指纹历史：跨窗生效的分组、模型、来源及批次筛选与历史接口一致", async () => {
  const page = await fingerprintPage({ hash: "#fingerprint=" + fpBatch });
  const { fp } = page;
  const work = { source: "workspace_admin", work_id: 7, work_available: false, batch_id: undefined, round: 0 };
  await page.fingerprintEvent(1, [
    fpRun(20, primary, "queued"),
    fpRun(21, primary, "queued", work),
    fpRun(22, secondary, "running", { ...work, work_id: 8, model: primary.model }),
    fpRun(23, primary, "running", { ...work, work_id: 9, model: secondary.model }),
  ]);
  const ids = () => fp("runs").children.map(row => row.dataset.runId);
  assert.deepEqual(ids(), ["20"]);
  fp("history-group").value = String(primary.id);
  fp("history-model").value = primary.model;
  fp("history-source").value = "work";
  fp("filter").click();
  await settle();
  assert.deepEqual(ids(), ["21"]);
  assert.match(fp("runs").textContent, /作品旁证.*关联作品 #7/);
});

test("指纹历史：重连合并跨窗终态与新进度，旧页没有活动行也按原版本增量校准", async () => {
  const reads = [];
  const page = await fingerprintPage({ respond(route, query) {
    if (route !== "history") return;
    reads.push(Object.fromEntries(query));
    if (!query.has("known")) return Response.json({ version: "A".repeat(16), ids: [1], runs: [fpRun(1, primary, "success")] });
    return Response.json({ version: "B".repeat(32) + "A".repeat(16), ids: [3, 2, 1], runs: [
      fpRun(3, secondary, "queued"), fpRun(2, primary, "cancelled"), fpRun(1, primary, "success"),
    ] });
  } });
  await page.enter();
  page.fp("records").click();
  await settle();
  const live = [fpRun(3, secondary, "running")];
  await page.fingerprintEvent(10, live, 2, "ready");
  assert.deepEqual(reads, [{ view: "summary" }, { view: "summary", known: "A".repeat(16) }]);
  const list = page.fp("runs");
  assert.deepEqual(list.children.map(row => row.dataset.runId), ["3", "2", "1"]);
  assert.match(list.textContent, /采样中.*已取消.*已完成/);
  await page.fingerprintEvent(10, live, 2, "heartbeat");
  await page.fingerprintEvent(11, live, 2);
  assert.equal(reads.length, 2);
});

test("指纹历史：整批均已归档，其他任务终态不重读该批", async () => {
  const page = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, records: [fpRun(1, primary, "success")] });
  assert.match(page.fp("progress").textContent, /历史已核实.*已结束 1 \/ 1 轮/);
  const start = page.requests.length;
  await page.fingerprintEvent(1, [], 1);
  assert.deepEqual(page.requests.slice(start), ["/api/workbench/changes"]);
});

test("独立指纹历史：终态补读失败显示尚未核实，手动刷新恢复且无定时轮询", async () => {
  let current = fpRun(11, primary, "running");
  let failNext = false;
  const historyReads = [];
  const page = await fingerprintPage({ records: [current], respond(route, query) {
    if (route !== "history" || query.get("view") !== "summary") return;
    historyReads.push(Object.fromEntries(query));
    if (failNext) {
      failNext = false;
      throw new Error("读取终态历史失败");
    }
    return Response.json({ ids: [current.id], runs: [current], has_more: false });
  } });
  await page.enter();
  page.fp("records").click();
  await settle();
  assert.equal(historyReads.length, 1);
  assert.match(page.fp("runs").textContent, /采样中/);

  current = { ...current, status: "success" };
  failNext = true;
  await page.finishFingerprint();
  assert.equal(historyReads.length, 2);
  assert.match(page.fp("progress").textContent, /尚未核实/);
  assert.equal(page.fp("runs").children.length, 0);

  page.fp("refresh").click();
  await settle();
  assert.equal(historyReads.length, 3);
  assert.match(page.fp("progress").textContent, /历史已核实.*已结束 1 \/ 1 轮/);
  assert.match(page.fp("runs").textContent, /已完成/);
  assert.equal(page.timers.size, 0);
});

test("独立指纹历史：失败后按当前筛选恢复，补读期间不展示旧操作，迟到响应不覆盖更新的轮次", async () => {
  const held = deferred();
  const reads = [];
  const page = await fingerprintPage({ respond(route, query) {
    if (route !== "history" || !query.has("model")) return;
    reads.push(Object.fromEntries(query));
    if (reads.length === 2) throw new Error("暂时不可用");
    if (reads.length === 3) return held.promise;
    const run = reads.length === 1 ? fpRun(1, primary, "running") : fpRun(2, primary, "error");
    return Response.json({ ids: [run.id], runs: [run], version: "current" });
  } });
  const { fp } = page;
  await page.enter();
  fp("records").click();
  fp("history-model").value = primary.model;
  fp("filter").click();
  await settle();
  const active = fpRun(1, primary, "running");
  await page.fingerprintEvent(10, [active], 1);
  assert.match(fp("progress").textContent, /尚未核实/);
  await page.fingerprintEvent(11, [active, fpRun(3, secondary, "running")], 1);
  assert.equal(reads.length, 2);
  await page.fingerprintEvent(12, [fpRun(2, primary, "queued")], 1);
  await page.fingerprintEvent(13, [fpRun(2, primary, "running")], 1);
  assert.equal(reads.length, 3);
  assert.equal(fp("runs").hidden, true);
  assert.equal(fp("batch-actions").children.length, 0);
  await page.fingerprintEvent(14, [], 2);
  held.resolve(Response.json({ ids: [1], runs: [fpRun(1, primary, "success")] }));
  await settle();
  assert.equal(reads.length, 4);
  for (const read of reads.slice(1)) assert.deepEqual(read, { view: "summary", model: primary.model, known: "current" });
  assert.equal(fp("runs").hidden, false);
  assert.deepEqual(fp("runs").children.map(row => row.dataset.runId), ["2"]);
  assert.match(fp("progress").textContent, /历史已核实.*失败 1 轮/);
  assert.equal(page.writes.length, 0);
});

test("指纹历史：每轮先读所测模型及其名次，另列不同的首位，不为列表加载明细", async () => {
  const runs = [
    fpRun(3, primary, "success", { result: { first: "alpha", probability: 0.916,
      requested_match: "exact", requested_rank: 4, requested_probability: 0.084 } }),
    fpRun(2, primary, "success", { result: { first: primary.model, probability: 1,
      requested_match: "exact", requested_rank: 1, requested_probability: 1 } }),
    fpRun(1, primary, "success", { result: { first: "alpha", probability: 0.8, requested_reason: "insufficient_history" } }),
  ];
  const { fp, requests, writes } = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, respond(route, query) {
    if (route === "history" && query.get("view") === "summary") return Response.json({ ids: [3, 2, 1], runs, has_more: false });
  } });
  const [fourth, first, unknown] = fp("runs").children;
  assert.match(fourth.textContent, /gpt-5-nano.*所测模型 · 库内概率.*8\.40%.*第 4 名.*首位.*alpha.*91\.60%/);
  assert.match(first.textContent, /所测模型 · 库内概率.*100\.00%.*第 1 名/);
  assert.equal(first.textContent.match(/100\.00%/g).length, 1);
  assert.match(unknown.textContent, /历史依据不足.*首位.*alpha.*80\.00%/);
  assert.equal(requests.filter(path => path.includes("model-fingerprint/history")).length, 1);
  assert.equal(writes.length, 0);
});

test("指纹历史：区分零值、极小正值与不可用原因，保留可信名次", async () => {
  const runs = [
    { requested_match: "exact", requested_rank: 2, requested_probability: 0, first: "alpha", probability: 1 },
    { requested_match: "exact", requested_rank: 2, requested_probability: 0.000099, first: "alpha", probability: 0.999901 },
    { requested_match: "exact", requested_rank: 2, requested_reason: "uncalibrated", first: "alpha" },
    { requested_match: "exact", requested_rank: 1, requested_reason: "invalid_distribution", first: primary.model },
    { requested_match: "not_in_reference", requested_rank: -1, requested_reason: "not_in_reference", first: "alpha", probability: 1 },
  ].map((result, i) => fpRun(5 - i, primary, "success", { result }));
  const { fp } = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, respond(route) {
    if (route === "history") return Response.json({ ids: runs.map(run => run.id), runs, has_more: false });
  } });
  const [zero, tiny, uncalibrated, invalid, outside] = fp("runs").children;
  assert.match(zero.textContent, /库内概率0\.00%/);
  assert.match(tiny.textContent, /库内概率<0\.01%/);
  assert.match(uncalibrated.textContent, /无适用校准.*第 2 名.*首位.*alpha/);
  assert.match(invalid.textContent, /概率分布.*第 1 名/);
  assert.doesNotMatch(uncalibrated.textContent + invalid.textContent, /%/);
  assert.match(outside.textContent, /未收录.*首位.*alpha.*100\.00%/);
  assert.doesNotMatch(outside.textContent, /第 -1 名/);
});

test("指纹历史在隐藏期间返回，恢复可见后展示同一结果而不重复查库", async () => {
  const pending = deferred();
  let queries = 0;
  const page = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, respond(route) {
    if (route === "history") {
      queries++;
      return pending.promise;
    }
  } });
  page.hide();
  pending.resolve(Response.json({ ids: [1], runs: [fpRun(1, primary, "error")] }));
  await page.refresh([]);
  assert.equal(page.fp("runs").children.length, 1);
  assert.equal(queries, 1);
});

test("指纹历史：批次轮数和采样题次分列，三答后等待评分，取消与失败不展示概率", async () => {
  const records = [fpRun(4, primary, "running", { round: 2, result: { questions: [{ completed: true }, { completed: false }] } }),
    fpRun(3, secondary, "running", { result: { questions: Array(3).fill({ completed: true }) } }),
    fpRun(2, primary, "cancelled"), fpRun(1, secondary, "error")];
  const { fp, writes } = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, records });
  assert.match(fp("progress").textContent, /已结束 2 \/ 4 轮/);
  const [sampling, scoring, cancelled, failed] = fp("runs").children;
  assert.match(sampling.textContent, /第 2\/3 题/);
  assert.match(sampling.textContent, /批量 · 第 2 轮/);
  assert.match(scoring.textContent, /评分中/);
  assert.match(cancelled.textContent, /已取消/);
  assert.match(failed.textContent, /失败/);
  assert.doesNotMatch(fp("runs").textContent, /%|第 4\/3 题/);
  assert.equal(writes.length, 0);
});

test("独立指纹：单轮明细拒绝混入其他组合或额外轮次，重试只读取原编号", async () => {
  const record = fpRun(8, primary, "error");
  const reads = [];
  const { fp, click } = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, records: [record], respond(route, query) {
    if (route !== "history" || !query.has("run_id")) return;
    reads.push(query.get("run_id"));
    return Response.json({ runs: reads.length === 1 ? [fpRun(8, secondary, "error")] : [record, fpRun(7, primary, "error")] });
  } });
  const details = fp("runs").children[0].querySelector("details");
  details.open = true;
  details.dispatchEvent(new Event("toggle"));
  await settle();
  assert.match(details.textContent, /未找到对应轮次/);
  click("runs", /重试/);
  await settle();
  assert.match(details.textContent, /未找到对应轮次/);
  assert.deepEqual(reads, ["8", "8"]);
});

test("独立指纹：300 轮只取一份摘要，终态事件按版本合并，展开按编号取一次完整明细", async () => {
  const records = Array.from({ length: 300 }, (_, i) => fpRun(300 - i, primary, "queued"));
  records[0] = fpRun(300, primary, "success", { ...savedFingerprint(300), work_id: 0,
    sampling_route: { mode: "proxy", node_id: "proxy-b", node_name: "worker-b", instance_id: "worker-b",
      endpoint_name: "线路乙", endpoint_url: "https://b.fixture.example/v1" } });
  const reads = [];
  let version = "first";
  const page = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, records, respond(route, query) {
    if (route !== "history") return;
    reads.push(Object.fromEntries(query));
    if (query.get("view") !== "summary") return;
    if (query.get("known") === version) return Response.json({ unchanged: true, runs: [], has_more: false });
    const runs = query.has("known") ? records.slice(1) : [
      { ...records[0], result: { first: "alpha", probability: 0.4 } }, ...records.slice(1),
    ];
    return Response.json({ ids: records.map(run => run.id), version, runs, has_more: false });
  } });
  const { fp, finishFingerprint } = page;
  const summary = { view: "summary", batch_id: fpBatch };
  assert.deepEqual(reads, [summary]);
  assert.match(fp("progress").textContent, /已结束 1 \/ 300 轮/);
  assert.match(fp("runs").textContent, /本轮首位 · alpha.*40\.00%/);
  const details = fp("runs").children[0].querySelector("details");
  details.open = true;
  details.dispatchEvent(new Event("toggle"));
  details.dispatchEvent(new Event("toggle"));
  await settle();
  assert.match(details.textContent, /完整候选排名.*gamma/);
  await finishFingerprint();
  assert.deepEqual(reads, [summary, { run_id: "300" }, { ...summary, known: "first" }]);
  assert.match(fp("progress").textContent, /已结束 1 \/ 300 轮/);
  version = "finished";
  for (const run of records.slice(1)) run.status = "cancelled";
  records[299].status = "error";
  await finishFingerprint();
  assert.equal(reads.length, 4);
  assert.deepEqual(reads.at(-1), { ...summary, known: "first" });
  assert.equal(fp("runs").children[0].querySelector("details") === details, true);
  assert.ok(details.textContent.includes("本轮采样路线：代理 proxy-b · 实例 worker-b · API 端点 线路乙 · https://b.fixture.example/v1"));
  assert.doesNotMatch(details.textContent, /作品路线/);
  assert.match(fp("progress").textContent, /已结束 300 \/ 300 轮.*失败 1 轮.*已取消 298 轮/);
  assert.match(fp("batch-actions").textContent, /仅重测失败目标（1）/);
  await finishFingerprint(0);
});

test("独立指纹：按批次刷新找回全部轮次，取消仅发组合或整批，失败重测不扩大成笛卡尔积", async () => {
  const records = [fpRun(103, primary, "running"), fpRun(102, primary, "queued", { round: 2 }),
    ...Array.from({ length: 98 }, (_, i) => fpRun(101 - i, primary, "cancelled", {
      model: `gpt-5-test-${Math.floor(i / 3)}`, round: 3 - i % 3,
    })),
    fpRun(3, secondary, "error"), fpRun(2, secondary, "error", { round: 2 }), fpRun(1, primary, "error")];
  const page = await fingerprintPage({ hash: "#fingerprint=" + fpBatch, records });
  const { fp, click, change, writes } = page;
  assert.deepEqual(page.requests.filter(path => path.startsWith("/api/workbench/")), ["/api/workbench/config"]);
  assert.ok(!page.requests.includes("/api/state"));
  assert.match(fp("progress").textContent, /已结束 101 \/ 103 轮/);
  assert.ok(page.requests.includes(`/api/model-fingerprint/history?view=summary&batch_id=${fpBatch}`));
  assert.doesNotMatch(fp("batch-actions").textContent, /重测/);
  click("runs", /取消目标/);
  await settle();
  records[0].status = records[1].status = "cancelled";
  click("batch-actions", /取消整批/);
  await settle();
  assert.deepEqual(writes, [
    { route: "batches/cancel", data: { batch_id: fpBatch, group_id: primary.id, model: primary.model } },
    { route: "batches/cancel", data: { batch_id: fpBatch } },
  ]);
  click("batch-actions", /仅重测失败目标（2）/);
  await settle();
  assert.equal(fp("plan").children.length, 2);
  assert.equal(fp("selection").hidden, true);
  change(fp("plan").querySelector("input"), false);
  assert.equal(writes.length, 2); // Selecting failed targets alone must not send a paid request.
  assert.match(fp("cost").textContent, /最多 3 次额外请求/);
  fp("submit").click();
  await settle();
  assert.equal(Boolean(fp("confirm").open), false);
  assert.equal(writes.length, 3);
  assert.notEqual(writes[2].data.submission_id, fpBatch);
  assert.equal(writes[2].data.confirmed, false);
  assert.deepEqual(writes[2].data.targets, [{ station_id: 7, group_id: 9, model: primary.model, outside_catalog: false }]);
});

test("独立指纹：连续查看关联作品时先点击的响应迟到不覆盖当前作品", async () => {
  const late = deferred();
  const work = [run(8, primary), run(9, secondary)];
  const records = work.map(item => ({ ...item, id: item.id + 30, work_id: item.id, source: "work", work_available: true }));
  const { enter, fp, click, node, requests } = await fingerprintPage({ work, records, respond(route) {
    if (route === "/api/runs/8/details") return late.promise;
    if (route === "/api/runs/9/details") return Response.json(work[1]);
  } });
  await enter();
  fp("records").click();
  await settle();
  click("runs", /关联作品 #8/);
  click("runs", /关联作品 #9/);
  await settle();
  assert.equal(node("preview-title").textContent, secondary.model);
  late.resolve(Response.json(work[0]));
  await settle();
  assert.equal(node("preview-title").textContent, secondary.model);
  assert.deepEqual(requests.filter(path => path.includes("/workbench/review?")), ["/api/workbench/review?id=9"]);
});

test("独立指纹：作品和组合双向定位；停用后仍查原版、完整候选与失效作品，不混入独立轮次", async () => {
  const work = run(8, primary);
  const record = fpRun(41, primary, "success", { ...savedFingerprint(), source: "work", work_available: true, batch_id: "" });
  record.result.ranking.splice(3, 0, { id: "fourth", score: 1.5, probability: 0 });
  record.result.ranking.forEach((candidate, i) => { candidate.rank = i + 1; });
  record.result.requested_rank = record.result.candidate_count = 5;
  const records = [fpRun(42, primary, "error", { source: "manual" }), record,
    { ...record, id: 40, work_id: 7, work_available: false }, fpRun(39, secondary, "queued")];
  const page = await fingerprintPage({ work: [work], enabled: false, records, respond(route, query) {
    if (route === "runs" && query.has("work_id")) return Response.json([record]);
  } });
  const { fp, click, node, writes } = page;
  await page.enter();
  fp("select").click();
  assert.equal(fp("submit").disabled, true);
  click("plan", /组合历史/);
  await settle();
  assert.equal(fp("runs").children.length, 3);
  assert.match(fp("runs").textContent, /手动.*作品旁证.*fixture-41.*作品 #7 已失效/);
  const details = fp("runs").children[1].querySelector("details");
  details.open = true;
  details.dispatchEvent(new Event("toggle"));
  await settle();
  const expected = /所测模型 · 库内概率.*gpt-5-nano.*第 5 名.*10\.00%.*首位.*alpha.*40\.00%/;
  assert.match(visibleFingerprintText(details), expected);
  assert.match(details.textContent, /完整候选排名.*fourth.*估算费用合计：未知/);
  click("runs", /关联作品 #8/);
  await settle();
  assert.equal(node("preview-dialog").open, true);
  assert.equal(node("preview-fingerprint-details").open, false);
  assert.equal(node("preview-fingerprint-history").children.length, 1);
  assert.match(visibleFingerprintText(node("preview-fingerprint-result")), expected);
  assert.match(node("preview-fingerprint-library").textContent, /builtin-fixture/);
  assert.ok(page.requests.includes("/api/workbench/review?id=8"));
  assert.ok(!page.requests.some(path => path.startsWith("/api/workbench/history?")));
  node("preview-fingerprint-combination").click();
  await settle();
  assert.equal(node("preview-dialog").open, false);
  assert.equal(fp("runs").children.length, 3);
  assert.equal(page.requests.filter(path => path.endsWith(`history?view=summary&group_id=9&model=${primary.model}`)).length, 2);
  assert.equal(writes.length, 0);
});

test("独立指纹：模型筛选单次读取每组最新状态，未检测、失败和路由快捷项只预选可用组", async () => {
  const third = { ...primary, id: 11, name: "第三组" };
  const records = [...Array.from({ length: 100 }, (_, i) => fpRun(101 - i, primary, i ? "error" : "success")),
    fpRun(1, secondary, "error", { model: primary.model })];
  const page = await fingerprintPage({ groups: [primary, secondary, third], records, respond(route) {
    if (route === "/api/codex/relay-settings") return Response.json({ key_id: "", groups: [], routes: {},
      route_channels: { [primary.model]: [9, 11, 99] } });
  } });
  const { fp, change, click, writes } = page;
  await page.enter();
  change(fp("models").querySelector("input"), primary.model);
  const checked = () => fp("groups").querySelectorAll("input").map(item => item.checked);
  fp("untested").click();
  await settle();
  assert.deepEqual(checked(), [false, false, true]);
  fp("failed").click();
  await settle();
  assert.deepEqual(checked(), [false, true, false]);
  const latest = `/api/model-fingerprint/history?view=latest&model=${primary.model}`;
  assert.deepEqual(page.requests.filter(path => path.startsWith("/api/model-fingerprint/history")), [latest, latest]);
  assert.match(fp("plan").textContent, /备用分组.*目录外/);
  assert.equal(fp("submit").disabled, true);
  fp("routed").click();
  await settle();
  assert.deepEqual(checked(), [true, false, true]);
  fp("records").click();
  await settle();
  assert.equal(fp("runs").children.length, 100);
  click("pages", /下一页/);
  await settle();
  assert.equal(fp("runs").children.length, 1);
  click("pages", /上一页/);
  await settle();
  assert.equal(fp("runs").children.length, 100);
  assert.equal(writes.length, 0);
});

test("独立指纹：最多 100 组合，单目标多轮也须确认，提交响应丢失只手动复用同一编号", async () => {
  let attempts = 0;
  const page = await fingerprintPage({ groups: Array.from({ length: 101 }, (_, id) => ({ ...primary, id: id + 1 })),
    respond(route) {
      if (route === "batches" && !attempts++) return Promise.reject(new Error("响应中断"));
    } });
  const { fp, change, writes } = page;
  let uuid = 0;
  page.context.crypto.randomUUID = () => `00000000-0000-4000-8000-${String(++uuid).padStart(12, "0")}`;
  await page.enter();
  fp("select").click();
  assert.equal(fp("submit").disabled, true);
  assert.match(fp("cost").textContent, /最多 100 个目标/);
  change(fp("plan").querySelector("input"), false);
  assert.equal(fp("submit").disabled, false);
  fp("clear").click();
  change(fp("groups").querySelector("input"), true);
  change(fp("rounds"), "2");
  fp("submit").click();
  assert.equal(writes.length, 0);
  assert.match(fp("confirm-cost").textContent, /最多 6 次/);
  change(fp("risk"), true);
  fp("execute").click();
  await settle();
  assert.match(fp("message").textContent, /响应中断/);
  assert.equal(writes.length, 1);
  fp("submit").click();
  change(fp("risk"), true);
  fp("execute").click();
  await settle();
  assert.deepEqual(writes[1], writes[0]);
  assert.equal(uuid, 1);
});

test("独立指纹：来源筛选沿用到分页和增量读取，换来源或清空不复用旧版本", async () => {
  const reads = [];
  const { enter, fp, click, finishFingerprint } = await fingerprintPage({ respond(route, query) {
    if (route !== "history") return;
    reads.push(Object.fromEntries(query));
    if (query.get("source") !== "review") return;
    const id = query.has("before_id") ? 8 : 9;
    return Response.json({ version: `page${id}`, ids: [id], runs: [fpRun(id, primary, "running", { source: "review" })], has_more: id === 9 });
  } });
  await enter();
  fp("records").click();
  const source = fp("history-source");
  assert.deepEqual(Array.from(source.children, option => option.value), ["", "work", "manual", "batch", "first", "count", "expired", "review", "recovery"]);
  source.value = "review";
  fp("filter").click();
  await settle();
  click("pages", /下一页/);
  await settle();
  assert.equal(source.value, "review");
  await finishFingerprint();
  source.value = "work";
  fp("filter").click();
  await settle();
  fp("all").click();
  await settle();
  assert.equal(source.value, "");
  const summary = { view: "summary" };
  const review = { ...summary, source: "review" };
  assert.deepEqual(reads, [summary, review, { ...review, before_id: "9" }, { ...review, before_id: "9", known: "page8" },
    { ...summary, source: "work" }, summary]);
});

test("独立指纹：迟到历史不覆盖新筛选，回到前台不读历史，终态事件只更新当前查询", async () => {
  const late = deferred();
  const page = await fingerprintPage({ records: [fpRun(9, secondary, "running")], respond(route, query) {
    if (route === "history" && !query.has("model")) return late.promise;
  } });
  const { fp, writes } = page;
  await page.enter();
  fp("records").click();
  fp("history-model").value = secondary.model;
  fp("filter").click();
  await settle();
  late.resolve(Response.json({ runs: [fpRun(8, primary, "error")], has_more: false }));
  await settle();
  assert.match(fp("runs").textContent, /备用分组.*采样中/);
  assert.doesNotMatch(fp("runs").textContent, /主分组/);
  const reads = () => page.requests.filter(path => path.includes("model-fingerprint/history"));
  page.hide();
  assert.equal(reads().length, 2);
  await page.refresh([]);
  assert.equal(reads().length, 2);
  await page.finishFingerprint();
  assert.equal(reads().length, 3);
  assert.equal(reads().at(-1), `/api/model-fingerprint/history?view=summary&model=${secondary.model}`);
  page.navigation("stations").click();
  await page.refresh([]);
  assert.equal(reads().length, 3);
  assert.equal(writes.length, 0);
});

test("独立指纹：筛选期间不能提交旧清单；手改中止迟到的预选，历史往返保留草稿，刷新重核目录", async () => {
  const late = deferred();
  let removed = false;
  const page = await fingerprintPage({ respond(route) {
    if (route === "history" && !removed) return late.promise;
    if (route === "targets" && removed) return Response.json([{ station_id: 7, group_id: primary.id, models: [] }]);
  } });
  const { fp, change, click, writes } = page;
  await page.enter();
  fp("select").click();
  assert.equal(fp("submit").disabled, false);
  fp("failed").click();
  assert.equal(fp("submit").disabled, true);
  fp("submit").click();
  change(fp("groups").querySelectorAll("input")[1], false);
  assert.equal(fp("message").hidden, true);
  late.resolve(Response.json({ runs: [], has_more: false }));
  await settle();
  assert.equal(fp("submit").disabled, false);
  change(fp("rounds"), "2");
  removed = true;
  click("plan", /组合历史/);
  await settle();
  fp("new").click();
  assert.match(fp("cost").textContent, /1 个目标 × 2 轮/);
  fp("refresh").click();
  await settle();
  assert.match(fp("plan").textContent, /主分组.*目录外/);
  assert.equal(fp("plan").querySelector("input").checked, false);
  assert.equal(fp("submit").disabled, true);
  assert.equal(writes.length, 0);
});

function fpOverview() {
  const target = { station_id: station.id, group_id: primary.id, model: primary.model, available: true, supported: true,
    last_valid_ms: 1735689600000, last_run_id: 18, affecting_run_id: 12, last_verdict: "match", matches: 1, mismatches: 0,
    avoiding: true, paused: false, successes: 25, plan_limit: 4, plan_used: 2, target_used: 3, next_ms: 1735693200000 };
  return {
    policy: { revision: 3, enabled: true, all_clients: false, validity_minutes: 120, success_threshold: 200,
      cooldown_minutes: 15, review_minutes: 5, concurrency: 2,
      confidence_percent: 90, mismatch_threshold: 2, window_hours: 24 },
    used: 8, ordinary: 6, requests: 23, estimate_usd: "0.01234000", unknown_costs: 1,
    targets: [target, { ...target, group_id: secondary.id, model: secondary.model, avoiding: false, affecting_run_id: 0,
      matches: 0, mismatches: 1, last_verdict: "uncertain", plan_limit: 0, plan_used: 0 }],
  };
}

async function fpManagementPage(view, respond, records) {
  const page = await fingerprintPage({ records, respond(route, query, data) {
    const response = respond?.(route, data);
    if (response) return response;
    if (route === "policy") return Response.json(view);
    if (route === "/api/codex/routes") return Response.json({ routes: view.targets.map(t => ({ model: t.model, channels: [{
      station_id: t.station_id, group_id: t.group_id, status: "available", judgment: "fail", fingerprint_avoiding: t.avoiding,
      fingerprint_override_until: t.override_until, impact: "质量限制",
    }] })) });
  } });
  await page.enter();
  return page;
}

test("独立指纹：疑似和避让预选按首个模型和可检测分组取交集，不自动请求", async () => {
  const view = fpOverview();
  const { fp, change, writes } = await fpManagementPage(view);
  change(fp("models").querySelector("input"), primary.model);
  fp("suspect").click();
  await settle();
  assert.equal(fp("plan").querySelectorAll("input").length, 0);
  view.targets[1].model = primary.model;
  view.targets.push({ ...view.targets[1], group_id: 99 });
  fp("suspect").click();
  await settle();
  assert.match(fp("message").textContent, /选中 1 个/);
  assert.match(fp("plan").textContent, /备用分组.*目录外/);
  assert.equal(fp("submit").disabled, true);
  fp("avoiding").click();
  await settle();
  assert.match(fp("plan").textContent, /主分组/);
  assert.doesNotMatch(fp("plan").textContent, /备用分组/);
  assert.equal(writes.length, 0);
});

test("自动检测：保存鹈鹕开关不提交指纹和时限草稿，撤销后仍显示已保存状态", async () => {
  const { node, fp, writes, change } = await fpManagementPage(fpOverview());
  fp("settings").click();
  await settle();
  change(fp("enabled"), false);
  change(node("auto-pelican-enabled"), true);
  assert.match(node("auto-pelican-saved").textContent, /已关闭.*未保存/);
  node("detection-total-timeout").value = 25;
  node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.deepEqual(writes, [{ route: "/api/workspace-settings", data: {
    auto_pelican_enabled: true, proxy_url: "", total_timeout_ms: 600000, idle_timeout_ms: 120000,
    expected_auto_pelican: {
      auto_pelican_enabled: false, auto_pelican_validity_minutes: 120, auto_pelican_cooldown_minutes: 15,
      auto_pelican_request_threshold: 200, auto_pelican_retry_count: 3,
      auto_pelican_pending_limit: true,
    },
  } }]);
  assert.match(node("auto-pelican-saved").textContent, /已开启/);
  assert.match(fp("saved").textContent, /已开启.*未保存/);
  assert.equal(node("detection-total-timeout").value, 25);
  change(node("auto-pelican-enabled"), false);
  node("auto-pelican-reset").click();
  assert.equal(node("auto-pelican-enabled").checked, true);
  assert.doesNotMatch(node("auto-pelican-saved").textContent, /未保存/);
});

test("自动检测：非整分钟旧值回显不因浮点误差产生时限草稿", async () => {
  const { node, fp, workspaceSettings, requests } = await fpManagementPage(fpOverview());
  workspaceSettings.detection_timeouts.total_timeout_ms = 960002;
  fp("settings").click();
  await settle();
  node("detection-total-timeout").dispatchEvent(new Event("input"));
  assert.equal(node("pelican-timeout-save").disabled, true);
  node("pelican-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(requests.filter(path => path === "/api/workspace-settings").length, 1);
});

test("自动检测：相同毫秒时限不预读不写入，保存时限只预读一次并保留开关草稿", async () => {
  const { node, fp, change, writes, requests } = await fpManagementPage(fpOverview());
  const calls = () => requests.filter(path => path === "/api/workspace-settings").length;
  const total = node("detection-total-timeout");
  const save = node("pelican-timeout-save");
  const submit = () => node("pelican-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  fp("settings").click();
  await settle();
  assert.equal(save.disabled, true);
  change(node("auto-pelican-enabled"), true);
  total.value = "10.0";
  total.dispatchEvent(new Event("input"));
  submit();
  await settle();
  assert.equal(save.disabled, true);
  assert.equal(calls(), 1);
  total.value = "15";
  total.dispatchEvent(new Event("input"));
  assert.equal(save.disabled, false);
  submit();
  submit();
  await settle();
  assert.equal(save.disabled, true);
  assert.equal(calls(), 3);
  assert.deepEqual(writes, [{ route: "/api/workspace-settings", data: {
    proxy_url: "", total_timeout_ms: 900000, idle_timeout_ms: 120000,
  } }]);
  assert.match(node("auto-pelican-saved").textContent, /已关闭.*未保存/);
  assert.equal(node("auto-pelican-enabled").checked, true);
});

test("自动检测：预读完成前关闭时限设置，不发送 POST，重开只读取新值", async () => {
  const late = deferred();
  let reads = 0;
  const { node, fp, writes, workspaceSettings } = await fpManagementPage(fpOverview(), (route, data) => {
    if (route === "/api/workspace-settings" && !data && ++reads === 2) return late.promise;
  });
  fp("settings").click();
  await settle();
  const total = node("detection-total-timeout");
  total.value = 20;
  node("pelican-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  assert.equal(reads, 2);
  // The browser clears open before dispatching the queued close event.
  const dialog = node("detection-timeout-dialog");
  dialog.open = false;
  late.resolve(Response.json(workspaceSettings));
  await settle();
  dialog.dispatchEvent(new Event("close"));
  assert.equal(writes.length, 0);
  workspaceSettings.detection_timeouts.total_timeout_ms = 900000;
  fp("settings").click();
  await settle();
  assert.equal(reads, 3);
  assert.equal(total.value, 15);
  assert.equal(total.disabled, false);
  assert.equal(node("pelican-timeout-save").disabled, true);
});

test("自动检测：时限确认失败后锁住两项输入并保留提示，重开恢复编辑", async () => {
  const { node, fp, writes } = await fpManagementPage(fpOverview(), (route, data) => {
    if (route === "/api/workspace-settings" && data) return Response.json({ error: "响应丢失" }, { status: 503 });
  });
  fp("settings").click();
  await settle();
  const total = node("detection-total-timeout"), idle = node("detection-idle-timeout");
  idle.value = 90;
  node("pelican-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(total.disabled, true);
  assert.equal(idle.disabled, true);
  idle.dispatchEvent(new Event("input"));
  assert.match(node("pelican-timeout-message").textContent, /保存未确认.*重新打开/);
  assert.equal(node("pelican-timeout-save").disabled, true);
  node("detection-timeout-close").click();
  fp("settings").click();
  await settle();
  assert.equal(total.disabled, false);
  assert.equal(idle.disabled, false);
  assert.equal(idle.value, 120);
  assert.equal(writes.length, 1);
});

test("自动检测：时限已被他人修改时，保存鹈鹕开关不能覆盖新时限或显示生效", async () => {
  const { node, fp, writes, change, workspaceSettings } = await fpManagementPage(fpOverview());
  fp("settings").click();
  await settle();
  change(node("auto-pelican-enabled"), true);
  workspaceSettings.detection_timeouts.total_timeout_ms = 900000;
  node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.equal(writes.length, 0);
  assert.match(node("detection-timeout-message").textContent, /变化/);
  assert.doesNotMatch(node("auto-pelican-saved").textContent, /已开启/);
  assert.match(fp("saved").textContent, /已开启/);
});

test("自动检测：指纹版本冲突或鹈鹕读取失败时不显示错误的开关状态", async () => {
  const view = fpOverview();
  const { node, fp, change, writes } = await fpManagementPage(view, (route, data) => {
    if (route === "policy" && data) return Response.json({ error: "检测策略已更新，请刷新后再确认。" }, { status: 400 });
    if (route === "/api/workspace-settings") return Response.json({ error: "设置暂不可用" }, { status: 503 });
  });
  fp("settings").click();
  await settle();
  assert.match(node("auto-pelican-saved").textContent, /读取失败/);
  assert.equal(node("auto-pelican-editor").hidden, true);
  assert.match(fp("saved").textContent, /已开启/);
  change(fp("enabled"), false);
  fp("save").click();
  change(fp("ack"), true);
  fp("apply").click();
  await settle();
  assert.match(fp("saved").textContent, /保存未确认/);
  assert.match(fp("settings-message").textContent, /策略已更新/);
  assert.equal(fp("save").disabled, true);
  assert.equal(writes.length, 1);
});

test("自动检测：鹈鹕保存结果不确定时不能拿旧状态继续编辑，重新打开从服务端恢复", async () => {
  const { node, fp, change, workspaceSettings } = await fpManagementPage(fpOverview(), (route, data) => {
    if (route === "/api/workspace-settings" && data) return Response.json({ error: "保存失败" }, { status: 500 });
  });
  fp("settings").click();
  await settle();
  change(node("auto-pelican-enabled"), true);
  node("detection-timeout-form").dispatchEvent(new Event("submit", { cancelable: true }));
  await settle();
  assert.match(node("auto-pelican-saved").textContent, /保存未确认/);
  assert.equal(node("detection-timeout-save").disabled, true);
  assert.match(fp("saved").textContent, /已开启/);
  node("detection-timeout-close").click();
  workspaceSettings.auto_pelican_enabled = true;
  fp("settings").click();
  await settle();
  assert.match(node("auto-pelican-saved").textContent, /已开启/);
  assert.equal(node("auto-pelican-enabled").checked, true);
});

test("自动检测：无效开关或缺少判定参数不能当成关闭或可保存配置", async () => {
  const view = fpOverview();
  delete view.policy.success_threshold;
  const { node, fp, workspaceSettings } = await fpManagementPage(view);
  workspaceSettings.auto_pelican_enabled = 0;
  fp("settings").click();
  await settle();
  assert.match(fp("saved").textContent, /读取失败/);
  assert.match(node("auto-pelican-saved").textContent, /读取失败/);
  assert.equal(fp("editor").hidden, true);
  assert.equal(node("auto-pelican-editor").hidden, true);
});

test("自动检测：两个入口读取各自开关，打开设置不发起检测", async () => {
  const view = fpOverview();
  const { node, fp, enter, writes, navigation, change, submissions, requests } = await fingerprintPage({ respond(route) {
    if (route === "policy") return Response.json(view);
  } });
  node("page-fingerprint").append(fp("approval"));
  navigation("groups").click();
  await settle();
  node("detection-timeout-open").click();
  await settle();
  assert.equal(node("detection-timeout-dialog").open, true);
  assert.match(fp("saved").textContent, /已开启/);
  assert.match(node("auto-pelican-saved").textContent, /已关闭/);
  change(fp("enabled"), false);
  fp("save").click();
  assert.equal(fp("approval").open, true);
  assert.ok(!fp("approval").closest("[hidden]"));
  assert.match(fp("approval-detail").textContent, /不解除已有关闭/);
  fp("dismiss").click();
  assert.equal(fp("approval").open, false);
  assert.equal(node("detection-timeout-dialog").open, true);
  node("detection-timeout-close").click();
  view.policy.enabled = false;
  await enter();
  fp("settings").click();
  await settle();
  assert.equal(node("detection-timeout-dialog").open, true);
  assert.match(fp("saved").textContent, /已关闭/);
  assert.equal(fp("enabled").checked, false);
  assert.equal(writes.length + submissions.length, 0);
  assert.deepEqual(requests.filter(path => path.includes("/model-fingerprint/policy")),
    Array(2).fill("/api/model-fingerprint/policy?view=settings"));
});

test("自动检测：页面初始化迟到，不关闭独立设置的确认框", async () => {
  const late = deferred();
  const { enter, fp, change, writes } = await fingerprintPage({ respond(route) {
    if (route === "targets") return late.promise;
    if (route === "policy") return Response.json(fpOverview());
  } });
  await enter();
  fp("settings").click();
  await settle();
  change(fp("enabled"), false);
  fp("save").click();
  assert.ok(fp("approval").open);
  late.resolve(Response.json([]));
  await settle();
  assert.ok(fp("approval").open);
  change(fp("ack"), true);
  assert.equal(fp("apply").disabled, false);
  assert.equal(writes.length, 0);
});

async function submitFingerprintToggle({ fp, change }) {
  fp("auto").click();
  await settle();
  fp("settings").click();
  await settle();
  change(fp("enabled"), false);
  fp("save").click();
  change(fp("ack"), true);
  fp("apply").click();
}

test("指纹策略：保存迟到时新视图只读一次最新策略，不被旧提交覆盖", async () => {
  const late = deferred();
  const view = fpOverview();
  let reads = 0;
  const page = await fpManagementPage(view, (route, data) => {
    if (route !== "policy") return;
    if (data) return late.promise;
    reads++;
  });
  const { fp, node, writes } = page;
  await submitFingerprintToggle(page);
  node("detection-timeout-close").click();
  fp("recovery").click();
  await settle();
  assert.equal(reads, 2);
  view.policy.revision = 5;
  late.resolve(Response.json({ ...view, policy: { ...writes[0].data.policy, revision: 4 } }));
  await settle();
  assert.match(fp("policy-title").textContent, /已开启/);
  assert.equal(reads, 3);
  assert.equal(writes.length, 1);
});

test("指纹策略：提交结果未知时刷新原概览，设置仍待核对且不重放写入", async () => {
  const late = deferred();
  const view = fpOverview();
  let reads = 0;
  const page = await fpManagementPage(view, (route, data) => {
    if (route !== "policy") return;
    if (data) return late.promise;
    reads++;
  });
  const { fp, writes } = page;
  await submitFingerprintToggle(page);
  assert.equal(reads, 2);
  view.policy.enabled = false;
  view.policy.revision++;
  late.resolve(Response.json({ error: "响应中断" }, { status: 502 }));
  await settle();
  assert.match(fp("saved").textContent, /保存未确认/);
  assert.match(fp("policy-title").textContent, /已关闭/);
  assert.equal(reads, 3);
  assert.equal(writes.length, 1);
});

test("指纹策略：校验整数、冷却和阈值，确认停转及费用后按读取版本保存，手动清单不丢失", async () => {
  const view = fpOverview();
  view.policy.enabled = false;
  const { node, fp, change, writes, requests } = await fpManagementPage(view, (route, data) => {
    if (route === "policy" && data) return Response.json({ ...view, policy: { ...data.policy, revision: 4 } });
  });
  assert.equal(requests.includes("/api/model-fingerprint/policy"), false);
  change(fp("groups").querySelector("input"), true);
  change(fp("rounds"), "3");
  fp("auto").click();
  await settle();
  assert.match(fp("metrics").textContent, /今日自动轮数8.*普通轮数6.*待测1.*疑似降智1.*避让中1/);
  assert.match(fp("expense").textContent, /23 次.*0\.01234000 USD.*未知费用 1/);
  assert.doesNotMatch(fp("expense").textContent, /重置|账单/);
  assert.match(fp("routing").textContent, /关闭.*手动恢复/);
  assert.doesNotMatch(fp("routing").textContent, /置信度/);
  assert.match(fp("thresholds").textContent, /90%.*24 小时.*2 次关闭/);
  fp("settings").click();
  await settle();
  change(node("auto-pelican-enabled"), true);
  assert.equal(fp("save").disabled, true);
  const edit = (name, value) => {
    const field = fp("fields").querySelectorAll("input").find(node => node.id === "fp-" + name);
    field.value = value;
    field.dispatchEvent(new Event("input"));
  };
  change(fp("enabled"), true);
  change(fp("clients"), "all");
  assert.doesNotMatch(fp("fields").textContent, /每日全局|每日单组合|预留/);
  for (const [field, invalid, valid] of [["cooldown-minutes", "121", "15"], ["confidence-percent", "79", "95"],
    ["concurrency", "5", "4"]]) {
    edit(field, invalid);
    assert.equal(fp("save").disabled, true);
    edit(field, valid);
    assert.equal(fp("save").disabled, false);
  }
  fp("save").click();
  assert.match(fp("approval-detail").textContent, /不解除已有关闭/);
  assert.match(fp("approval-detail").textContent, /全部符合条件.*清零.*无每日轮数上限.*3 次额外请求/);
  change(fp("ack"), true);
  fp("dismiss").click();
  assert.match(fp("saved").textContent, /已关闭.*未保存/);
  fp("save").click();
  fp("apply").click();
  assert.equal(writes.length, 0);
  change(fp("ack"), true);
  fp("apply").click();
  fp("apply").click();
  await settle();
  assert.deepEqual(writes, [{ route: "policy", data: { confirmed: true, policy: { ...view.policy, enabled: true, all_clients: true,
    confidence_percent: 95, concurrency: 4 } } }]);
  assert.match(fp("saved").textContent, /已开启/);
  assert.doesNotMatch(fp("saved").textContent, /未保存/);
  assert.equal(node("auto-pelican-enabled").checked, true);
  assert.match(fp("policy-title").textContent, /已开启/);
  change(fp("enabled"), false);
  fp("save").click();
  assert.match(fp("approval-detail").textContent, /关闭.*不解除已有关闭/);
  fp("dismiss").click();
  node("detection-timeout-close").click();
  fp("new").click();
  assert.match(fp("cost").textContent, /1 个目标 × 3 轮.*影响选路/);
});

test("指纹关闭后复测匹配仍提示在路由中手动恢复", async () => {
  const view = fpOverview();
  Object.assign(view.targets[0], { last_verdict: "match", matches: 2, avoiding: true });
  const { fp } = await fpManagementPage(view);
  fp("recovery").click();
  await settle();
  assert.match(fp("detail").textContent, /避让依据 #12.*手动恢复/);
  assert.doesNotMatch(fp("detail").textContent, /临时放行|重新启动计划|继续计划|暂停计划/);
});

test("指纹判定：按服务端采纳结论呈现，不按显示概率重算；历史定位组合并安全预填复测", async () => {
  const view = fpOverview();
  const record = fpRun(41, primary, "success", { ...savedFingerprint(), source: "review", batch_id: "", decision: {
    verdict: "uncertain", reason: "首位置信度不足", confidence_percent: 90, triggers: ["expired", "count"],
    mismatches: 1, matches: 0, avoiding: false, next_ms: 1735693200000,
  } });
  record.result.ranking.forEach((item, index) => { item.probability = [0.899999, 0.1, 0.000001, 0][index]; });
  const { fp, click, writes } = await fpManagementPage(view, null, [record, fpRun(40, primary, "error", { source: "first", decision: null })]);
  fp("records").click();
  await settle();
  assert.match(fp("runs").textContent, /已完成.*异常复核.*本轮首位 · alpha.*90\.00%.*无法确定.*未采纳.*首位置信度不足.*有效期届满、成功次数达标.*阈值 ≥90%.*连续异常 1 次.*下次复测.*首次使用/);
  click("runs", /路由影响/);
  await settle();
  assert.equal(fp("targets").children.length, 1);
  fp("clear-filters").click();
  assert.match(fp("targets").textContent, /疑似降智.*无法确定.*异常复核/);
  click("targets", /立即复测/);
  await settle();
  assert.equal(fp("models").querySelector("input").value, primary.model);
  assert.match(fp("cost").textContent, /最多 3 次额外请求.*选路/);
  assert.equal(writes.length, 0);
});

test("指纹通知定位：已恢复目标不误跳到其他避让；预算入口显示汇总", async () => {
  const view = fpOverview();
  const { fp, context, writes, requests } = await fpManagementPage(view);
  const packages = () => requests.filter(path => path === "/api/model-fingerprint/package").length;
  const initial = packages();
  context.recoveredTarget = { station_id: station.id, group_id: secondary.id, model: secondary.model };
  vm.runInContext("openWorkspaceFingerprint({ recovery: recoveredTarget })", context);
  await settle();
  assert.equal(fp("recovery").getAttribute("aria-pressed"), "true");
  assert.equal(packages(), initial + 1);
  fp("refresh").click();
  await settle();
  assert.equal(packages(), initial + 2);
  assert.match(fp("detail").textContent, /备用分组.*组合历史/);
  assert.doesNotMatch(fp("detail").textContent, /主分组|人工解除/);
  vm.runInContext("openWorkspaceFingerprint({ recovery: {} })", context);
  await settle();
  assert.match(fp("detail").textContent, /主分组/);
  assert.doesNotMatch(fp("detail").textContent, /备用分组/);
  assert.equal(writes.length, 0);
});

test("指纹历史：逐轮列出管理操作、时间、依据和解除原因，空判定不伪造匹配", async () => {
  const actions = ["pause", "resume", "restart", "release"].map((action, i) => ({
    action, reason: action === "release" ? "unsupported" : "", last_run_id: 30,
    created_at: `2026-01-01T00:0${i}:00Z`,
  }));
  const { fp, enter, writes } = await fingerprintPage({ records: [
    fpRun(31, primary, "running", { source: "recovery", decision: { triggers: ["recovery"], verdict: "" } }),
    fpRun(30, primary, "success", { source: "count", decision: null, actions }),
  ] });
  await enter();
  fp("records").click();
  await settle();
  assert.doesNotMatch(fp("runs").children[0].textContent, /管理操作|本轮结论/);
  assert.match(fp("runs").children[1].textContent, /本轮后的管理操作.*08:00:00.*暂停计划.*继续计划.*重新启动计划.*人工解除避让.*特征库不适用.*#30/);
  assert.doesNotMatch(fp("runs").textContent, /本轮结论|已采纳/);
  assert.equal(writes.length, 0);
});

test("指纹概览：所测模型与首位分列，最新轮未采纳仍保留当前避让，刷新失败轮不沿用旧概率", async () => {
  const view = fpOverview();
  const target = view.targets[0];
  Object.assign(target, { last_status: "success", last_verdict: "ignored", last_source: "manual", last_finished_at: "2026-01-01T00:04:00Z",
    last_result: { first: "alpha", probability: 0.916, requested_rank: 2, requested_probability: 0.084 } });
  Object.assign(view.targets[1], { last_status: "success", last_verdict: "mismatch",
    last_result: { first: "beta", probability: 1, requested_rank: 4, requested_probability: 0 } });
  const { fp, requests, writes } = await fpManagementPage(view);
  fp("auto").click();
  await settle();
  const [ignored, adopted] = fp("targets").children;
  assert.match(ignored.textContent, /测试站.*主分组.*gpt-5-nano.*避让中.*新请求.*质量限制/);
  assert.match(ignored.textContent, /08:04:00.*有排名.*未采纳/);
  assert.match(ignored.textContent, /所测模型.*库内概率.*8\.40%.*第 2 名.*首位.*alpha.*91\.60%/);
  assert.match(adopted.textContent, /疑似降智.*已采纳.*0\.00%.*第 4 名/);
  Object.assign(target, { last_run_id: 19, last_status: "error", last_verdict: "error", last_result: { requested_reason: "error", completed: 1 } });
  fp("refresh").click();
  await settle();
  const failed = fp("targets").children[0];
  assert.match(failed.textContent, /避让中.*质量限制.*#19.*失败.*无排名.*未采纳/);
  assert.doesNotMatch(failed.textContent, /%|alpha/);
  assert.equal(requests.some(path => path.includes("/model-fingerprint/history")), false);
  assert.equal(writes.length, 0);
});

test("指纹概览：最近失败不覆盖有效匹配，人工解除不等于匹配，关闭期间的手动检测可追溯", async () => {
  const view = fpOverview();
  const target = { ...view.targets[1], last_finished_at: "2026-01-01T00:04:00Z", mismatches: 0, next_ms: 0 };
  view.policy.enabled = false;
  view.targets = [
    { ...target, last_status: "error", last_source: "review", last_verdict: "error", effective_verdict: "match" },
    { ...target, model: "gpt-5", last_status: "success", last_source: "manual", last_verdict: "match", effective_verdict: "released", last_run_id: 19 },
    { ...target, model: "gpt-5-nano", last_status: "success", last_source: "manual", last_verdict: "ignored", effective_verdict: "", last_run_id: 20, last_valid_ms: 0 },
  ];
  const { fp, writes } = await fpManagementPage(view);
  fp("auto").click();
  await settle();
  const [failed, released, ignored] = fp("targets").children;
  assert.equal(failed.querySelector(".fp-status").textContent, "匹配");
  assert.match(failed.textContent, /最近一轮 #18 技术失败.*失败.*异常复核.*08:04:00/);
  assert.equal(released.querySelector(".fp-status").textContent, "已人工解除");
  assert.match(ignored.textContent, /最近一轮 #20 已忽略.*已完成.*手动/);
  assert.doesNotMatch(ignored.textContent, /未检测|暂无记录/);
  ignored.querySelectorAll("button").find(b => b.textContent === "最近一轮 #20").click();
  await settle();
  assert.match(fp("history-title").textContent, /备用分组.*gpt-5-nano.*截至 #20/);
  assert.equal(writes.length, 0);
});

test("指纹排查：最近失败仍保留有效判定，对照原首选和新请求首选，不把当前预览当作历史快照", async () => {
  const view = fpOverview();
  const target = view.targets[1];
  Object.assign(target, { mismatches: 0, last_status: "error", last_verdict: "error", effective_run_id: 16, effective_verdict: "match" });
  const route = { model: target.model, group_id: primary.id, selected_group_id: target.group_id, quality_status: "pass", channels: [
    { station_id: station.id, group_id: primary.id, status: "available", judgment: "fail", impact: "质量限制" },
    { station_id: station.id, group_id: target.group_id, status: "available", judgment: "pass", impact: "当前首选" },
  ] };
  const { fp, change } = await fpManagementPage(view, path => path === "/api/codex/routes" && Response.json({ routes: [route] }));
  fp("recovery").click();
  await settle();
  change(fp("state"), "最近失败");
  await settle();
  const detail = fp("detail").textContent;
  assert.match(detail, /备用分组.*匹配.*当前首选/);
  assert.match(detail, /有效判定 #16.*匹配/);
  assert.match(detail, /原首选.*主分组.*新请求首选.*备用分组/);
  assert.doesNotMatch(detail, /实际渠道|暂停计划|人工解除/);
});

test("指纹排查：从概览定位最新失败，按需查看失败题次，与疑似组合切换不混用证据", async () => {
  const view = fpOverview();
  Object.assign(view.targets[0], { last_status: "error", last_verdict: "error", last_result: { completed: 1, requested_reason: "error" } });
  const failed = fpRun(18, primary, "error", { decision: { verdict: "error", reason: "采样未完成" }, result: { questions: [
    { number: 1, completed: true, sent: true }, { number: 2, completed: false, sent: true, status: "timeout" },
  ] } });
  const { fp, click, requests, writes } = await fpManagementPage(view, null, [failed]);
  fp("auto").click();
  await settle();
  click("targets", /排查详情/);
  await settle();
  assert.match(fp("detail").textContent, /主分组.*无排名.*避让依据 #12.*未采纳：采样未完成/);
  assert.equal(requests.some(path => path.includes("history?run_id=")), false);
  click("detail", /查看逐题记录/);
  await settle();
  assert.match(fp("detail").textContent, /第 2 题.*超时/);
  assert.equal(requests.filter(path => path.includes("history?run_id=18")).length, 1);
  fp("clear-filters").click();
  click("targets", /备用分组/);
  await settle();
  assert.match(fp("detail").textContent, /备用分组.*疑似降智/);
  assert.doesNotMatch(fp("detail").textContent, /第 2 题|采样未完成|人工解除/);
  assert.equal(writes.length, 0);
});

test("指纹恢复：队列仅为选中组合显示详情和操作，刷新后不跳到首项", async () => {
  const view = fpOverview();
  Object.assign(view.targets[1], { avoiding: true, mismatches: 0, affecting_run_id: 42, last_run_id: 43,
    plan_limit: 4, plan_used: 1, plan_id: "plan-b", plan_created_ms: 1735689600000 });
  const { fp, click, change } = await fpManagementPage(view);
  fp("recovery").click();
  await settle();
  assert.equal(fp("targets").querySelectorAll("button").length, 2);
  assert.match(fp("detail").textContent, /主分组.*避让依据 #12/);
  click("targets", /备用分组/);
  assert.equal(fp("targets").querySelectorAll("button")[1].getAttribute("aria-pressed"), "true");
  assert.match(fp("detail").textContent, /备用分组.*避让依据 #42.*手动恢复/);
  assert.doesNotMatch(fp("detail").textContent, /主分组/);
  fp("refresh").click();
  await settle();
  assert.match(fp("detail").textContent, /备用分组.*#42/);
  change(fp("state"), "疑似降智");
  assert.equal(fp("detail").hidden, true);
  assert.doesNotMatch(fp("detail").textContent, /人工解除/);
});

test("指纹历史：区分采样失败与自动判定未采纳", async () => {
  const record = fpRun(31, primary, "error", { error: "Responses 流式响应超过 8 MiB 上限（含事件信息）。",
    decision: { verdict: "ignored", reason: "提交时自动检测未开启" } });
  const { fp, enter } = await fingerprintPage({ records: [record] });
  await enter();
  fp("records").click();
  await settle();
  assert.match(fp("runs").textContent, /自动判定未采纳：提交时自动检测未开启/);
  assert.match(fp("runs").textContent, /Responses 流式响应超过 8 MiB/);
});

test("指纹历史：取消未采纳也保留计划和费用，重启及解除展示前后快照，不用当前策略回填", async () => {
  const before = { plan_id: "plan-1", plan_created_ms: 1735689600000, plan_limit: 4, plan_used: 4, plan_end: "exhausted", affecting_run_id: 12 };
  const after = { plan_id: "plan-2", plan_created_ms: 1735693200000, plan_limit: 7, plan_used: 0, next_ms: 1735695000000, affecting_run_id: 12 };
  const record = fpRun(30, primary, "cancelled", { source: "recovery", decision: { ...before, reason: "已取消", verdict: "ignored", confidence_percent: 90 },
    actions: [{ action: "restart", before, after, last_run_id: 30, created_at: "2025-01-01T01:00:00Z" },
      { action: "release", reason: "verified", before: after, after: { ...after, next_ms: 0, plan_end: "released" }, last_run_id: 30, created_at: "2025-01-01T01:01:00Z" }] });
  const { fp, enter } = await fingerprintPage({ records: [record,
    fpRun(29, primary, "cancelled", { decision: { verdict: "", reason: "排队取消", confidence_percent: 90 } })] });
  await enter();
  fp("records").click();
  await settle();
  const [cancelled, queued] = fp("runs").children;
  assert.match(cancelled.textContent, /估算费用 未知.*未采纳：已取消.*计划 plan-1.*08:00:00.*4\/4 轮.*额度耗尽.*避让依据 #12/);
  assert.match(cancelled.textContent, /重新启动计划.*操作前.*plan-1.*操作后.*plan-2.*09:00:00.*0\/7 轮.*下次复测.*09:30:00.*人工解除避让.*其他方式确认正常.*操作后.*plan-2.*人工解除/);
  assert.match(queued.textContent, /未采纳：排队取消.*阈值 ≥90%/);
  assert.doesNotMatch(fp("runs").textContent, /undefined|NaN|当时未避让/);
});

test("指纹恢复：时间线按所选组合展示轮次、判定、费用、操作，迟到响应不能覆盖切换后的证据", async () => {
  const view = fpOverview(), late = deferred();
  Object.assign(view.targets[1], { avoiding: true, mismatches: 0, affecting_run_id: 42, last_run_id: 43, plan_limit: 4, plan_used: 1 });
  const plan = { plan_id: "plan-b", plan_used: 1, plan_limit: 4, affecting_run_id: 42, avoiding: true };
  const record = fpRun(43, secondary, "success", { source: "recovery", package_version: "fixture-b", started_at: "2026-01-01T00:00:44Z",
    finished_at: "2026-01-01T00:00:49Z", result: { ...savedFingerprint().result, estimate_usd: "0.24" },
    decision: { ...plan, verdict: "uncertain", reason: "置信度不足" },
    actions: [{ action: "pause", last_run_id: 43, before: plan, after: { ...plan, paused: true }, created_at: "2026-01-01T00:05:00Z" }] });
  let first = true;
  const { fp, click, writes, requests } = await fpManagementPage(view, route => {
    if (route === "history" && first) { first = false; return late.promise; }
  }, [record, fpRun(42, secondary, "success"), fpRun(18, primary, "error")]);
  fp("recovery").click();
  await settle();
  click("targets", /备用分组/);
  await settle();
  late.resolve(Response.json({ runs: [fpRun(18, primary, "error")] }));
  await settle();
  assert.match(fp("detail").textContent, /证据时间线.*#43.*08:00:44.*08:00:49.*自动恢复.*fixture-b.*0\.24 USD.*本轮首位 · alpha.*40\.00%.*未采纳：置信度不足.*plan-b.*暂停计划.*人工暂停/);
  assert.doesNotMatch(fp("detail").textContent, /#18|主分组/);
  assert.ok(requests.includes("/api/model-fingerprint/history?view=summary&group_id=10&model=gpt-5-mini"));
  click("detail", /查看第 #43 轮/);
  await settle();
  assert.match(fp("history-title").textContent, /备用分组.*截至 #43/);
  assert.equal(writes.length, 0);
});

test("指纹通知：旧通知固定原判定与管理操作，当前已再次避让也不替换来源编号", async () => {
  const view = fpOverview();
  Object.assign(view.targets[0], { last_run_id: 152, affecting_run_id: 151 });
  const original = fpRun(7, primary, "success", { decision: { verdict: "mismatch", reason: "旧判定", avoiding: true, affecting_run_id: 7 },
    actions: [{ action: "release", last_run_id: 7, reason: "verified", created_at: "2026-01-01T00:00:10Z" }] });
  const { context, window, fp, click } = await fpManagementPage(view, null, [
    ...Array.from({ length: 100 }, (_, i) => fpRun(152 - i, primary, "success")), original]);
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path.endsWith("/notifications?id=3")) return Response.json({ items: [
      { id: 3, read: true, event: "fingerprint_avoided", run: original, result: "alert" }] });
    if (path.endsWith("/notifications/summary")) return Response.json({ latest_id: 3, unread: 0 });
    return originalFetch(path, options);
  };
  window.location.hash = "#notification=3";
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  assert.match(fp("detail").textContent, /通知依据 #7.*旧判定.*其他方式确认正常/);
  assert.match(fp("detail").textContent, /当前组合.*避让依据 #151/);
  assert.doesNotMatch(fp("detail").textContent, /通知依据 #151/);
  click("detail", /通知依据 #7/);
  await settle();
  assert.match(fp("history-title").textContent, /主分组.*截至 #7/);
  assert.match(fp("runs").children[0].textContent, /旧判定/);
});

test("指纹恢复：特征库未就绪不误报模型移除，刷新后再按就绪的库确认收录状态", async () => {
  const view = fpOverview();
  view.targets[0].supported = false;
  let ready = false;
  const { fp, change } = await fpManagementPage(view, route => {
    if (route === "package") return Response.json({ enabled: ready, version: "fixture", models: ready ? [{ id: secondary.model }] : [] });
  });
  fp("recovery").click();
  await settle();
  assert.match(fp("detail").textContent, /特征库未就绪/);
  assert.doesNotMatch(fp("detail").textContent, /未收录/);
  change(fp("state"), "未收录或校准不可用");
  assert.equal(fp("targets").children.length, 0);
  ready = true;
  fp("refresh").click();
  await settle();
  assert.match(fp("library").textContent, /本节点.*就绪.*1 个模型/);
  assert.match(fp("detail").textContent, /未收录或校准不可用/);
});

test("指纹历史：计划创建、开始与结束时间分开显示，零时间不虚构起止", async () => {
  const plan = { plan_id: "plan-3", plan_created_ms: 1735689600000, plan_limit: 4, plan_used: 0,
    plan_started_ms: 0, plan_ended_ms: 0, plan_end: "", verdict: "mismatch", avoiding: true };
  const { fp, enter } = await fingerprintPage({ records: [
    fpRun(40, primary, "success", { source: "recovery", decision: { ...plan, plan_used: 2, plan_started_ms: 1735691400000,
      plan_ended_ms: 1735691700000, plan_end: "recovered", verdict: "match", avoiding: false } }),
    fpRun(38, primary, "success", { decision: plan }),
  ] });
  await enter();
  fp("records").click();
  await settle();
  const [finished, waiting] = fp("runs").children;
  assert.match(finished.textContent, /计划 plan-3.*创建于 .*08:00:00.*开始于 .*08:30:00.*结束于 .*08:35:00.*自动恢复成功/);
  assert.match(waiting.textContent, /计划 plan-3.*创建于 .*08:00:00/);
  assert.doesNotMatch(waiting.textContent, /开始于|结束于|1970/);
});

async function fingerprintNotification(event) {
  const view = fpOverview();
  const work = run(8, primary);
  const { context, fp, click, window, requests, node } = await fingerprintPage({ work: [work], respond(route) {
    if (route === "policy") return Response.json(view);
    if (route === "/api/codex/routes") return Response.json({ routes: [] });
  } });
  const originalFetch = context.fetch;
  context.fetch = async (path, options) => {
    if (path.endsWith("/notifications?id=5")) return Response.json({ items: [{ id: 5, read: true, event,
      run: { ...work, id: 0 }, judged_run_id: 8, result: "alert" }] });
    if (path.endsWith("/notifications/summary")) return Response.json({ latest_id: 5, unread: 0 });
    return originalFetch(path, options);
  };
  window.location.hash = "#notification=5";
  vm.runInContext(readFileSync(join(__dirname, "notifications.js"), "utf8"), context);
  await settle();
  click("detail", /通知依据 · 人工评审作品 #8/);
  await settle();
  assert.equal(node("single-preview").src, "/api/runs/8/preview");
  assert.equal(requests.some(path => path.includes("before_id=9")), false);
}

test("指纹通知：fingerprint_fallback 定位当时的评审作品，不把作品编号当成指纹轮次", () => fingerprintNotification("fingerprint_fallback"));
test("指纹通知：fingerprint_grant_expired 定位当时的评审作品，不把作品编号当成指纹轮次", () => fingerprintNotification("fingerprint_grant_expired"));

test("同步配置仅由管理员显式触发，并提示逐节点撤权", async () => {
  const page = await generationPage([], [primary]);
  const get = id => page.document.getElementById(id);
  assert.equal(page.requests.includes("/api/workbench/sync-config"), false);
  get("config-sync-open").click();
  assert.match(get("config-sync-status").textContent, /测试节点.*上次成功/);
  assert.match(indexSource, /撤权延迟没有固定上限/);
  get("config-sync").click();
  await settle();
  assert.equal(page.requests.filter(p => p === "/api/workbench/sync-config").length, 1);
  assert.match(get("config-sync-result").textContent, /当前节点已同步/);
});
