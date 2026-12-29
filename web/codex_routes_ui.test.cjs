const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const appSource = readFileSync(join(__dirname, "app.js"), "utf8");
const overviewSource = readFileSync(join(__dirname, "relay-overview.js"), "utf8");
const detectionSource = readFileSync(join(__dirname, "detection.js"), "utf8");
const workspaceSource = readFileSync(join(__dirname, "workspace-settings.js"), "utf8");
const primaryModel = "gpt-5";
const secondaryModel = "gpt-5-mini";
const unreviewedModel = "gpt-5.4";
const primaryGroup = { id: 10, name: "主分组", models: [primaryModel], codex_routable: true };
const secondaryGroup = { id: 20, name: "备用分组", models: [primaryModel, secondaryModel], codex_routable: true };
const unreviewedGroup = { id: 21, name: "待评审分组", models: [primaryModel, unreviewedModel], codex_routable: true };
const alternateUnreviewedGroup = { id: 22, name: "待检测备用组", models: [primaryModel, unreviewedModel], codex_routable: true };
const sidebarPreference = "relaygauge.workspace.sidebar-collapsed";
const settle = () => new Promise(setImmediate);

class Element extends EventTarget {
  children = [];
  dataset = {};
  value = "";
  open = false;
  classList = { toggle() {} };
  hidden = false;
  disabled = false;
  type = "";
  checked = false;

  constructor(tagName) {
    super();
    this.tagName = tagName;
  }

  get options() { return this.children; }
  get textContent() { return (this.text ?? "") + this.children.map(child => child?.textContent ?? "").join(""); }
  set textContent(text) { this.text = String(text ?? ""); this.replaceChildren(); }
  get firstElementChild() { return this.children[0] ?? null; }
  get nextElementSibling() {
    const siblings = this.parent?.children;
    return siblings?.[siblings.indexOf(this) + 1] ?? null;
  }

  replaceChildren(...children) {
    for (const child of [...this.children]) child?.remove();
    this.append(...children);
  }

  insertBefore(child, reference) {
    child?.remove();
    const index = reference === null ? this.children.length : this.children.indexOf(reference);
    assert.notEqual(index, -1);
    this.children.splice(index, 0, child);
    if (child) {
      child.parent = this;
      const assignDocument = node => {
        node.ownerDocument = this.ownerDocument ?? this.parent?.ownerDocument ?? node.ownerDocument;
        for (const descendant of node.children) assignDocument(descendant);
      };
      assignDocument(child);
    }
  }

  append(...children) {
    for (const child of children) this.insertBefore(child, null);
  }

  remove() {
    if (!this.parent) return;
    this.parent.children.splice(this.parent.children.indexOf(this), 1);
    this.parent = null;
  }

  get isConnected() { return Boolean(this.parent); }
  closest(selector) { return selector === "[hidden]" && this.hidden ? this : this.parent?.closest(selector) ?? null; }
  getBoundingClientRect() { return { top: 0 }; }

  contains(node) { return node === this || this.children.some(child => child?.contains(node)); }
  setAttribute(name, value) { this[name] = value; }
  getAttribute(name) { return this[name] ?? null; }
  removeAttribute(name) { delete this[name]; }
  showModal() { this.open = true; }
  close() {
    this.open = false;
    this.dispatchEvent(new Event("close"));
  }

  focus() {
    const document = this.ownerDocument ?? this.parent?.ownerDocument;
    if (document) document.activeElement = this;
  }
  scrollIntoView(options) { this.lastScrollIntoView = options; }
  querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
  querySelectorAll(selector) {
    const result = [];
    const matches = (node) => {
      if (!(node instanceof Element)) return false;
      if (selector.startsWith(".")) return node.className?.split(/\s+/).includes(selector.slice(1)) ?? false;
      const [tagName, attribute] = selector.split("[");
      if (node.tagName !== tagName.toLowerCase()) return false;
      if (!attribute) return true;
      const match = /^([^=\]]+)=['"]?([^'"\]]+)['"]?\]$/.exec(attribute);
      return Boolean(match && String(node[match[1]]) === match[2]);
    };
    const visit = (node) => {
      for (const child of node.children || []) {
        if (matches(child)) result.push(child);
        visit(child);
      }
    };
    visit(this);
    return result;
  }

  click() {
    if (!this.disabled && !this.hidden) this.dispatchEvent(new Event("click"));
  }
}

class Option extends Element {
  constructor(textContent, value) {
    super("option");
    this.textContent = textContent;
    this.value = value;
  }
}

async function routePage({
  initialRoutes = {}, initialKeyID = "key-id", failRead = false, rankingOverrides = {},
  jointSite, channel = {}, avoiding = [], preview, afterWrite, readRoutes,
  sidebarStorage = new Map(), sidebarMobile = false,
} = {}) {
  const document = new Element("document");
  const nodes = new Map();
  const byId = document.getElementById = id => {
    if (!nodes.has(id)) nodes.set(id, Object.assign(new Element(), { id, ownerDocument: document }));
    return nodes.get(id);
  };
  document.createElement = tag => new Element(tag);
  document.body = new Element("body");
  document.activeElement = document.body;
  const window = new EventTarget();
  document.defaultView = window;
  const mobileLayout = Object.assign(new EventTarget(), { matches: sidebarMobile });
  window.matchMedia = () => mobileLayout;
  Object.defineProperty(window, "localStorage", {
    get() {
      if (!sidebarStorage) throw new Error("Storage unavailable");
      return {
        getItem: key => sidebarStorage.get(key),
        setItem: (key, value) => sidebarStorage.set(key, value),
      };
    },
  });
  const nav = ["overview", "groups", "models", "stations", "requests"].map(page => {
    const link = new Element("button");
    link.dataset = { page };
    link.textContent = page;
    return link;
  });
  byId("workspace-nav").append(...nav);
  byId("workspace-sidebar").append(byId("sidebar-toggle"), byId("sidebar-close"), byId("workspace-nav"), byId("sidebar-profile"));
  byId("sidebar-profile").append(byId("sidebar-admin-toggle"), byId("workspace-password-open"), byId("logout"));
  for (const { dataset: { page } } of nav) byId(`page-${page}`).append(new Element("h1"));
  const groupsPage = byId("page-groups");
  groupsPage.hidden = true;
  groupsPage.append(
    byId("detection-title"), byId("detection-back"), byId("default-model-open"), byId("detection-prompt"),
    byId("detection-form"), byId("detection-target-note"), byId("detection-message"), byId("detection-attempt"),
    byId("detection-jobs"), byId("detection-empty"), byId("detection-works"), byId("detection-work-actions"),
    byId("detection-groups"),
  );
  byId("detection-groups").append(
    byId("history-title"), byId("history-count"), byId("history-ranking-period"), byId("history-ranking-model"),
    byId("history-passed-only"), byId("history-ranking-status"), byId("history-ranking-retry"),
    byId("history-progress"), byId("history-placeholder"), byId("history"),
  );
  byId("route-model-step").append(new Element("label"));
  delete byId("codex-config-example").value;
  document.querySelectorAll = selector => selector === "nav [data-page]" ? nav : Element.prototype.querySelectorAll.call(document, selector);
  document.querySelector = selector => document.querySelectorAll(selector)[0] ?? null;
  window.location = { origin: "https://fixture.example" };
  window.scrollTo = () => {};
  window.clearTimeout = () => {};
  window.setInterval = () => 1;
  window.setTimeout = () => {};
  window.scrollX = 0;
  window.scrollY = 0;
  const confirmations = [];
  window.confirm = message => {
    assert.ok(confirmations.length, "unexpected confirmation");
    const { confirmed, expected } = confirmations.shift();
    if (expected) assert.match(message, expected);
    return confirmed;
  };
  const routes = new Map(Object.entries(initialRoutes).map(([model, ids]) => [model, [ids].flat()]));
  const overviewCalls = [];
  const mutations = [];
  const requests = [];
  let keyID = initialKeyID;
  let issuedKeyCount = 0;
  const copiedKeys = [];
  let state = {
    runs: [],
    detection_conclusions: [
      { station_id: 1, group_id: primaryGroup.id, model: primaryModel, judgment: "pass" },
      { station_id: 2, group_id: secondaryGroup.id, model: primaryModel, judgment: "pass" },
      { station_id: 2, group_id: secondaryGroup.id, model: secondaryModel, judgment: "pass" },
    ],
    stations: [
      { id: 1, name: "主站", imported: true, groups: [
        primaryGroup,
        { id: 11, name: "手动组", models: [primaryModel], codex_routable: false },
      ] },
      { id: 2, name: "备用站", imported: true, groups: [secondaryGroup, unreviewedGroup, alternateUnreviewedGroup] },
      { id: 3, name: "已下架站", imported: true, groups: [
        { id: 30, name: "已下架组", models: [primaryModel, "gpt-5.3", unreviewedModel], relay_unavailable: true, codex_routable: false },
      ] },
    ],
  };
  const rankingMetrics = new Map([
    [primaryGroup.id, { actual_multiplier: 0.1, estimated_count: 4, declared_multiplier: 1.1, avg_first_byte_ms: 1230, output_tps: 32, multiplier: 0.8, total: 10, matched: 3, comparable: 2 }],
    [secondaryGroup.id, { actual_multiplier: null, declared_multiplier: 0.9, avg_first_byte_ms: null, output_tps: 0, multiplier: null, total: 2, matched: 1, comparable: 0 }],
    [unreviewedGroup.id, { actual_multiplier: null, declared_multiplier: null, avg_first_byte_ms: null, output_tps: null, multiplier: null }],
    [alternateUnreviewedGroup.id, { actual_multiplier: null, declared_multiplier: null, avg_first_byte_ms: null, output_tps: null, multiplier: null }],
  ]);
  let saveError, outletMode = "direct";
  const context = vm.createContext({
    document, window, Option, AbortController, URLSearchParams,
    requestAnimationFrame(callback) { callback(); },
    createOfficialPrices: () => ({ open() {}, leave() {} }),
    createRelayOverview: () => ({
      renderSettings() {}, showPage() {},
      refreshRequests() { overviewCalls.push("requests"); },
      pageVisibilityChanged(visible) { overviewCalls.push(visible); },
    }),
    navigator: { clipboard: { async writeText(value) { copiedKeys.push(value); } } },
    async fetch(path, options) {
      requests.push(path);
      const url = new URL(path, window.location.origin);
      switch (url.pathname) {
        case "/api/site-egress": {
          if (options.body) {
            const input = JSON.parse(options.body);
            mutations.push(input);
            outletMode = input.mode === "stop" ? "direct" : input.mode;
          }
          return Response.json({node:"fixture", nodes:[], sites:state.stations.map(s => ({station_id:s.id,
            station_name:s.name, mode:s.id === 2 ? outletMode : "direct", current:"direct",config_version:0,routes:{}, ...(s.id === 2 && jointSite)}))});
        }
        case "/api/workbench/config": return Response.json({stations: state.stations, config: JSON.stringify(state.stations)});
        case "/api/workbench/changes": return Response.json({config: JSON.stringify(state.stations), reviews: JSON.stringify(state.detection_conclusions), works: 0, runs: []});
        case "/api/workbench/filter": return Response.json({failed: []});
        case "/api/workbench/summary": return Response.json({runs: [], detection_conclusions: state.detection_conclusions});
        case "/api/workbench/history": return Response.json({runs: [], cursor: ""});
        case "/api/relay/sync/status": return Response.json({ status: "idle" });
        case "/api/codex/relay-settings": {
          if (failRead && !byId("page-models").hidden) {
            failRead = false;
            return Response.json({ error: "暂不可用" }, { status: 503 });
          }
          const groups = state.stations.flatMap(station => station.groups.filter(group => group.codex_routable)
            .map(group => ({ id: group.id, station_id: station.id, station: station.name,
              name: group.name, models: group.models, judgments: Object.fromEntries(state.detection_conclusions
                .filter(c => c.group_id === group.id).map(c => [c.model, c.judgment])) })));
          const route_channels = Object.fromEntries(routes);
          return Response.json({ key_id: keyID, key_viewable: Boolean(keyID && issuedKeyCount), routes: Object.fromEntries([...routes].map(([model, [id]]) => [model, id])), groups, route_channels });
        }
        case "/api/group-rankings": {
          const model = url.searchParams.get("model");
          if (url.searchParams.has("group_ids")) {
            const ids = url.searchParams.get("group_ids").split(",").map(Number);
            const groups = state.stations.flatMap(station => station.groups.filter(group => ids.includes(group.id))
              .map(group => ({ station_id: station.id, station_name: station.name, group_id: group.id,
                group_name: group.name, ...rankingMetrics.get(group.id) })));
            return Response.json({ groups, page: 1, total: groups.length, snapshot: "selected" });
          }
          const groups = state.stations.flatMap(station => station.groups
            // This eligible group has no ranking sample.
            .filter(group => group.id !== alternateUnreviewedGroup.id)
            .filter(group => group.models.includes(model) && group.codex_routable && (!url.searchParams.has("passed_only") || state.detection_conclusions.some(review =>
              review.station_id === station.id && review.group_id === group.id && review.model === model && review.judgment === "pass")))
            .map(group => ({ station_id: station.id, station_name: station.name, group_id: group.id,
              group_name: group.name, ...rankingMetrics.get(group.id), ...rankingOverrides[group.id] })));
          return Response.json({ groups });
        }
        case "/api/codex/key/issue": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), { expected: keyID });
          issuedKeyCount += 1;
          keyID = `fixture-key-id-${issuedKeyCount}`;
          return Response.json({ key_id: keyID, client_key: `fixture-client-key-${issuedKeyCount}` });
        }
        case "/api/codex/key/reveal": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), {});
          assert.ok(keyID && issuedKeyCount);
          return Response.json({ key_id: keyID, client_key: `fixture-client-key-${issuedKeyCount}` });
        }
        case "/api/codex/key/revoke": {
          assert.equal(options.method, "POST");
          assert.deepEqual(JSON.parse(options.body), { expected: keyID });
          keyID = "";
          return Response.json({ ok: true });
        }
        case "/api/workbench/quality/restore": {
          assert.equal(options.method, "POST");
          const body = JSON.parse(options.body);
          mutations.push(body);
          channel.closures = channel.closures.filter(item => item.revision !== body.revision);
          return Response.json({ ok: true });
        }
        case "/api/codex/routes": {
          if (Object.keys(channel).length && !options.method) {
            return Response.json({ routes: [{ model: primaryModel, group_id: channel.group_id ?? primaryGroup.id,
              quality_status: channel.closures?.length ? "paused" : "fail",
              channels: [{ station_id: 1, station_name: "主站", group_id: primaryGroup.id, group_name: primaryGroup.name,
                judgment: "fail", status: "available", ...channel }] }] });
          }
          if (!options.method) {
            await readRoutes?.();
            const items = [...routes].map(([model, ids]) => ({model, group_id: ids[0],
              channels: ids.map((group_id, index) => ({group_id, position: index + 1, status: "available"})),
              quality_status: state.detection_conclusions.find(c => c.group_id === ids[0] && c.model === model)?.judgment || "pending"}));
            return Response.json({routes: items});
          }
          assert.ok(["POST", "DELETE"].includes(options.method));
          const data = JSON.parse(options.body);
          if (data.preview) {
            await preview?.(data);
            return Response.json({ avoiding });
          }
          mutations.push({ method: options.method, ...data });
          if (saveError) return Response.json({ error: saveError }, { status: 400 });
          if (options.method === "DELETE") routes.delete(data.model);
          else routes.set(data.model, data.channels || [data.group_id]);
          await afterWrite?.(routes);
          return Response.json({ ok: true });
        }
        default: throw new Error(`Unexpected request ${path}`);
      }
    },
  });
  const overviewStub = context.createRelayOverview;
  vm.runInContext(overviewSource, context);
  context.createRelayOverview = overviewStub;
  vm.runInContext(appSource, context);
  vm.runInContext(detectionSource, context);
  vm.runInContext(workspaceSource, context);
  await settle();
  const tableBody = byId("codex-relay-models");
  const modelsPage = byId("page-models");
  const modelSearch = byId("route-model");
  const candidateSearch = byId("route-search");
  const modelResults = byId("route-model-results");
  const candidates = byId("route-candidates");
  const setSearch = (input, value) => {
    input.value = value;
    input.dispatchEvent(new Event("input"));
  };
  const visibleCandidates = () => candidates.children.filter(row => row.tagName === "label" && !row.hidden);
  const updateState = async (changes) => {
    state = { ...state, ...changes };
    document.visibilityState = "visible";
    document.dispatchEvent(new Event("visibilitychange"));
    await vm.runInContext("loadState()", context);
    await settle();
  };
  return {
    overviewCalls,
    mutations,
    requests,
    node: byId,
    document,
    nav,
    mobileLayout,
    copiedKeys,
    message: byId("codex-relay-message"),
    retryButton: byId("codex-relay-retry"),
    keyState: byId("codex-key-state"),
    keyPanel: byId("codex-new-key"),
    keyValue: byId("codex-key-value"),
    issueButton: byId("codex-key-issue"),
    revokeButton: byId("codex-key-revoke"),
    copyButton: byId("codex-key-copy"),
    leaveModels: () => nav[0].click(),
    config: byId("codex-config-example"),
    configModel: byId("codex-config-model"),
    baseURL: byId("codex-base-url"),
    access: byId("route-access"),
    dialog: byId("route-dialog"),
    feedback: byId("route-feedback"),
    saveButton: byId("route-save"),
    cancelButton: byId("route-cancel"),
    confirmButton: byId("route-confirm"),
    detectButton: byId("route-detect"),
    answerConfirmation(confirmed, expected) { confirmations.push({ confirmed, expected }); },
    visibleModels() { return tableBody.children.filter(row => !row.hidden).map(row => row.children[0].textContent); },
    models() { return modelResults.children.filter(button => !button.hidden).map(button => button.textContent); },
    searchModels(query) { setSearch(modelSearch, query); },
    searchCandidates(query) { setSearch(candidateSearch, query); },
    rankingQueries() {
      return requests.filter(path => path.startsWith("/api/group-rankings?"))
        .map(path => Object.fromEntries(new URL(path, window.location.origin).searchParams));
    },
    candidates(caption) {
      return visibleCandidates().map(row => {
        const [radio, name, ...metrics] = row.children;
        const values = metrics.filter(metric => !caption || metric.dataset.caption === caption)
          .map(metric => metric.textContent);
        return { id: Number(radio.value), name: name.textContent, metrics: values };
      });
    },
    historyGroup(groupID) {
      const group = byId("history").children.find(entry =>
        entry.querySelector(".history-group-name")?.textContent ===
          state.stations.flatMap(station => station.groups).find(candidate => candidate.id === groupID)?.name);
      assert.ok(group, `history group ${groupID}`);
      return group;
    },
    visibleHistoryGroups() {
      return byId("history").children.filter(group => !group.hidden)
        .map(group => group.querySelector(".history-group-name")?.textContent);
    },
    async setRankingModel(model) {
      const select = byId("history-ranking-model");
      select.value = model;
      select.dispatchEvent(new Event("change"));
      await settle();
    },
    async chooseModel(model) {
      const choice = modelResults.children.find(button => button.textContent === model && !button.hidden);
      assert.ok(choice, `choice for ${model}`);
      choice.click();
      await settle();
    },
    chooseGroup(id) {
      const radio = visibleCandidates().map(row => row.children[0]).find(input => Number(input.value) === id);
      assert.ok(radio, `candidate group ${id}`);
      assert.equal(radio.disabled, false);
      for (const row of candidates.children) if (row.children[0]?.type === "radio") row.children[0].checked = false;
      radio.checked = true;
      radio.dispatchEvent(new Event("change"));
      return radio;
    },
    async save() {
      byId("route-save").click();
      await settle();
    },
    row(model) {
      const row = tableBody.children.find(row => row.children[0].textContent === model);
      assert.ok(row, `row for ${model}`);
      assert.deepEqual(row.children.map(cell => cell["data-label"]), ["模型", "中转站", "分组", "状态", "站点出口", "操作"]);
      const [, station, group, status, outlet, actions] = row.children;
      const buttons = actions.children[0].children;
      const editButton = buttons.find(button => button.textContent === "修改");
      const retestButton = buttons.find(button => button.textContent === "复测");
      const removeButton = buttons.find(button => button.textContent === "删除");
      return { station, group, status, outlet, editButton, retestButton, removeButton, details: actions.querySelector(".route-channel-details") };
    },
    async open() {
      nav.find((link) => link.dataset.page === "models").click();
      assert.equal(modelsPage.hidden, false);
      await settle();
    },
    async retry() {
      byId("codex-relay-retry").click();
      await settle();
    },
    updateStations(stations) { return updateState({ stations }); },
    review(stationID, groupID, model, judgment) {
      const conclusions = state.detection_conclusions.filter(review =>
        review.station_id !== stationID || review.group_id !== groupID || review.model !== model);
      if (judgment) conclusions.push({ station_id: stationID, group_id: groupID, model, judgment });
      return updateState({ detection_conclusions: conclusions });
    },
    rejectSave(reason) { saveError = reason; },
  };
}

test("the desktop sidebar keeps its expanded preference while navigating and after reload", async () => {
  const storage = new Map();
  const page = await routePage({ sidebarStorage: storage });
  const shell = page.node("workspace-shell");
  const toggle = page.node("sidebar-toggle");
  assert.equal(shell.dataset.sidebarCollapsed, "false");
  assert.equal(toggle["aria-expanded"], "true");
  toggle.click();
  assert.equal(shell.dataset.sidebarCollapsed, "true");
  assert.equal(toggle["aria-expanded"], "false");
  assert.equal(toggle["aria-label"], "展开侧栏");
  assert.equal(storage.get(sidebarPreference), "true");
  const stations = page.nav.find(link => link.dataset.page === "stations");
  stations.click();
  assert.equal(shell.dataset.sidebarCollapsed, "true");
  assert.equal(stations["aria-current"], "page");
  const reloaded = await routePage({ sidebarStorage: storage });
  assert.equal(reloaded.node("workspace-shell").dataset.sidebarCollapsed, "true");
  reloaded.node("sidebar-toggle").click();
  assert.equal(storage.get(sidebarPreference), "false");
});

test("the desktop sidebar remains usable when local storage is blocked", async () => {
  const page = await routePage({ sidebarStorage: null });
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "true");
  page.node("sidebar-toggle").click();
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "false");
  page.node("sidebar-toggle").click();
  assert.equal(page.node("sidebar-toggle")["aria-expanded"], "true");
});

test("the mobile drawer restores focus and leaves the desktop sidebar preference intact", async () => {
  const storage = new Map([[sidebarPreference, "true"]]);
  const { node, document, nav, mobileLayout } = await routePage({ sidebarStorage: storage, sidebarMobile: true });
  const sidebar = node("workspace-sidebar");
  const launcher = node("menu");
  const close = node("sidebar-close");
  const requestsNav = nav.find(link => link.dataset.page === "requests");
  const press = (key, shiftKey = false) => {
    const event = Object.assign(new Event("keydown", { cancelable: true }), { key, shiftKey });
    assert.equal(document.dispatchEvent(event), false);
  };
  assert.equal(sidebar.inert, true);
  launcher.click();
  assert.equal(launcher["aria-expanded"], "true");
  assert.equal(sidebar.role, "dialog");
  assert.equal(sidebar.inert, false);
  assert.equal(node("workspace-content").inert, true);
  assert.equal(document.activeElement, close);
  press("Tab", true);
  assert.equal(document.activeElement, requestsNav);
  press("Tab");
  assert.equal(document.activeElement, close);
  press("Escape");
  assert.equal(launcher["aria-expanded"], "false");
  assert.equal(document.activeElement, launcher);
  assert.equal(node("workspace-content").inert, false);
  launcher.click();
  node("sidebar-backdrop").click();
  assert.equal(document.activeElement, launcher);
  launcher.click();
  const requests = nav.find(link => link.dataset.page === "requests");
  requests.click();
  assert.equal(requests["aria-current"], "page");
  assert.equal(sidebar.inert, true);
  assert.equal(document.activeElement, node("page-requests").querySelector("h1"));
  launcher.click();
  mobileLayout.matches = false;
  mobileLayout.dispatchEvent(new Event("change"));
  assert.equal(sidebar.inert, false);
  assert.equal(launcher["aria-expanded"], "false");
  assert.equal(document.activeElement, node("sidebar-toggle"));
  assert.equal(storage.get(sidebarPreference), "true");
});

test("retesting locates and expands the saved group, preselects its model, and returns to models", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  page.access.open = true;
  page.row(primaryModel).retestButton.click();
  await settle();
  assert.equal(page.node("page-models").hidden, true);
  assert.equal(page.node("page-groups").hidden, false);
  assert.equal(page.nav.find(link => link.dataset.page === "groups").getAttribute("aria-current"), "page");
  assert.equal(page.node("history-ranking-model").value, primaryModel);
  const group = page.historyGroup(primaryGroup.id);
  assert.equal(group.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
  assert.equal(group.querySelector(".history-row").querySelector(".history-model").value, primaryModel);
  assert.equal(group.lastScrollIntoView?.block, "center");
  assert.equal(page.document.activeElement, group.querySelector(".history-model"));
  assert.equal(page.node("detection-back").hidden, false);
  assert.equal(page.requests.includes("/api/detection/runs"), false);

  page.node("detection-back").click();
  assert.equal(page.node("page-models").hidden, false);
  assert.equal(page.node("page-groups").hidden, true);
  assert.equal(page.access.open, true);
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  assert.equal(page.row(primaryModel).group.textContent, primaryGroup.name);
});

test("a digest-only client key stays valid and explains why it cannot be shown", async () => {
  const page = await routePage();
  await page.open();
  assert.equal(page.node("codex-key-toggle").hidden, true);
  assert.equal(page.node("codex-key-legacy").hidden, false);
  assert.equal(page.issueButton.textContent, "轮换 Key");
  assert.equal(page.requests.some(path => path.startsWith("/api/codex/key/")), false);
});

test("a Codex client key can be revealed on demand, copied, hidden, rotated, and revoked", async () => {
  const page = await routePage({ initialKeyID: "" });
  await page.open();
  page.access.open = true;
  const toggle = page.node("codex-key-toggle");
  assert.equal(toggle.hidden, true);
  assert.equal(page.node("codex-key-legacy").hidden, true);
  assert.equal(page.keyState.textContent, "尚无有效 Key");
  assert.equal(page.issueButton.textContent, "生成 Key");
  assert.equal(page.revokeButton.disabled, true);
  assert.equal(page.keyPanel.hidden, true);

  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, false);
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  page.copyButton.click();
  await settle();
  assert.deepEqual(page.copiedKeys, ["fixture-client-key-1"]);
  assert.equal(page.message.textContent, "已复制客户端 Key。");

  page.leaveModels();
  assert.equal(page.keyValue.value, "");
  await page.open();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(page.keyValue.value, "");
  assert.equal(page.issueButton.textContent, "轮换 Key");
  assert.equal(page.revokeButton.disabled, false);
  page.access.open = true;
  assert.equal(toggle.hidden, false);
  assert.equal(toggle.textContent, "查看 Key");
  assert.equal(page.requests.includes("/api/codex/key/reveal"), false);
  toggle.click();
  await settle();
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  assert.equal(toggle.textContent, "隐藏 Key");
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  toggle.click();
  assert.equal(page.keyValue.value, "");
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(toggle.getAttribute("aria-expanded"), "false");
  toggle.click();
  page.access.open = false;
  page.access.dispatchEvent(new Event("toggle"));
  page.access.open = true;
  await settle();
  assert.equal(page.keyValue.value, "");
  toggle.click();
  await settle();
  assert.equal(page.keyValue.value, "fixture-client-key-1");
  page.document.visibilityState = "hidden";
  page.document.dispatchEvent(new Event("visibilitychange"));
  assert.equal(page.keyValue.value, "");
  page.document.visibilityState = "visible";

  page.answerConfirmation(false);
  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-1");
  assert.equal(page.keyPanel.hidden, true);

  page.answerConfirmation(true);
  page.issueButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-2");
  assert.equal(page.keyPanel.hidden, false);
  assert.equal(page.keyValue.value, "fixture-client-key-2");

  page.answerConfirmation(false);
  page.revokeButton.click();
  await settle();
  assert.equal(page.keyState.textContent, "当前标识 fixture-key-id-2");

  page.answerConfirmation(true);
  page.revokeButton.click();
  await settle();
  assert.equal(page.message.textContent, "已撤销客户端 Key。");
  assert.equal(toggle.hidden, true);
  assert.equal(page.keyPanel.hidden, true);
  assert.equal(page.keyValue.value, "");
  await page.open();
  assert.equal(page.keyState.textContent, "尚无有效 Key");
  assert.equal(page.revokeButton.disabled, true);
});

test("an empty route table can add a model from the all-history rankings", async () => {
  const page = await routePage();
  await page.open();
  assert.deepEqual(page.visibleModels(), []);
  assert.equal(page.access.open, false);
  assert.equal(page.node("route-blank").hidden, false);

  page.node("route-add-empty").click();
  assert.equal(page.dialog.open, true);
  page.searchModels("mini");
  assert.deepEqual(page.models(), [secondaryModel]);
  page.searchModels("");
  await page.chooseModel(primaryModel);
  assert.equal(page.saveButton.disabled, true);
  const [query] = page.rankingQueries();
  assert.equal(query.period, "all");
  assert.equal(query.model, primaryModel);
  assert.equal(query.passed_only, undefined);
  assert.deepEqual(page.candidates().slice(2).map(c => c.id), [unreviewedGroup.id, alternateUnreviewedGroup.id]);
  assert.deepEqual(page.candidates().slice(0, 2), [
    { id: primaryGroup.id, name: "主站 / 主分组过关", metrics: ["0.8×", "1.1×", "1.2 秒", "32.0 Token/秒", "有效样本 4 / 10 笔"] },
    { id: secondaryGroup.id, name: "备用站 / 备用分组过关", metrics: ["—", "0.9×", "—", "0.0 Token/秒", "暂无有效样本"] },
  ]);
  page.chooseGroup(primaryGroup.id);
  page.searchCandidates("备用站 / 备用分组");
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  assert.equal(page.saveButton.disabled, true);
  page.searchCandidates("");
  page.chooseGroup(primaryGroup.id);

  await page.save();
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, group_id: primaryGroup.id }]);
  assert.equal(page.dialog.open, false);
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  const saved = page.row(primaryModel);
  assert.equal(saved.station.textContent, "主站");
  assert.equal(saved.group.textContent, primaryGroup.name);
  assert.equal(saved.status.textContent, "可用");
  await page.open();
  assert.deepEqual(page.visibleModels(), [primaryModel]);

  page.node("route-add").click();
  assert.equal(page.models().includes(primaryModel), false);
  await page.chooseModel(secondaryModel);
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();
  assert.deepEqual(page.mutations.at(-1), { method: "POST", model: secondaryModel, group_id: secondaryGroup.id });
  assert.deepEqual(page.visibleModels(), [primaryModel, secondaryModel]);
});

test("editing a saved route uses all history and separates estimated and declared multipliers", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: primaryGroup.id },
    rankingOverrides: {
      [primaryGroup.id]: { actual_multiplier: 0.01, declared_multiplier: 0.12, multiplier: 0.01 },
      [secondaryGroup.id]: { actual_multiplier: 0.02, declared_multiplier: 0.25, multiplier: 0.02 },
      [unreviewedGroup.id]: { declared_multiplier: 0.048, multiplier: null },
    },
  });
  await page.review(2, unreviewedGroup.id, primaryModel, "pass");
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();

  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-title").textContent, "修改路由");
  assert.equal(page.node("route-results").hidden, false);
  assert.deepEqual(page.rankingQueries(), [{ period: "all", model: primaryModel }]);
  assert.deepEqual(page.candidates("计算倍率 · 80% 基准").map(({ id, metrics }) => [id, ...metrics]), [
    [primaryGroup.id, "0.01×"],
    [secondaryGroup.id, "0.02×"],
    [unreviewedGroup.id, "—"],
    [alternateUnreviewedGroup.id, "—"],
  ]);
  assert.deepEqual(page.candidates("标称倍率").map(({ id, metrics }) => [id, ...metrics]), [
    [primaryGroup.id, "0.12×"],
    [secondaryGroup.id, "0.25×"],
    [unreviewedGroup.id, "0.048×"],
    [alternateUnreviewedGroup.id, "—"],
  ]);
  assert.deepEqual(page.mutations, []);
});

test("zero multipliers stay visible and deleting the last route makes its model selectable again", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: primaryGroup.id },
    rankingOverrides: {
      [primaryGroup.id]: { actual_multiplier: 0, declared_multiplier: null, multiplier: 0 },
      [secondaryGroup.id]: { actual_multiplier: null, declared_multiplier: 0, multiplier: 0 },
    },
  });
  await page.open();
  page.row(primaryModel).removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  page.node("route-add-empty").click();
  await page.chooseModel(primaryModel);
  assert.deepEqual(page.candidates().slice(0, 2).map(({ metrics }) => metrics.slice(0, 2)), [["0×", "—"], ["0×", "0×"]]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();
  assert.deepEqual(page.visibleModels(), [primaryModel]);
  assert.equal(page.row(primaryModel).group.textContent, secondaryGroup.name);
});

test("client access starts collapsed and copies the base URL and selected Codex config", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id, [secondaryModel]: secondaryGroup.id } });
  await page.open();
  assert.equal(page.access.open, false);
  assert.equal(page.baseURL.value, "https://fixture.example/v1");
  page.access.open = true;
  page.node("codex-base-copy").click();
  page.configModel.value = secondaryModel;
  page.configModel.dispatchEvent(new Event("change"));
  assert.match(page.config.textContent, /model = "gpt-5-mini"/);
  assert.match(page.config.textContent, /^model_provider = "relaygauge"$/m);
  assert.match(page.config.textContent, /^\[model_providers\.relaygauge\]\nname = "RelayGauge"$/m);
  assert.match(page.config.textContent, /^env_key = "RELAYGAUGE_API_KEY"$/m);
  assert.match(page.config.textContent, /model_catalog_url = "https:\/\/fixture\.example\/v1\/models"/);
  page.node("codex-config-copy").click();
  await settle();
  assert.deepEqual(page.copiedKeys, [page.baseURL.value, page.config.textContent]);
});

test("adding or editing a route without passing candidates visits matching groups and resumes its filtered dialog", async () => {
  for (const entry of ["add", "edit"]) {
    const page = await routePage({
      initialRoutes: entry === "edit" ? { [unreviewedModel]: unreviewedGroup.id } : {},
    });
    await page.open();
    if (entry === "add") {
      page.node("route-add-empty").click();
      await page.chooseModel(unreviewedModel);
    } else {
      page.row(unreviewedModel).editButton.click();
      await settle();
    }

    assert.deepEqual(page.candidates().map(c => c.id), [unreviewedGroup.id, alternateUnreviewedGroup.id]);
    assert.match(page.candidates()[1].name, /未评审/);
    assert.equal(page.node("route-no-groups").hidden, true);
    assert.equal(page.saveButton.disabled, true);
    page.searchCandidates("待评审");
    page.detectButton.click();
    await settle();

    assert.equal(page.dialog.open, false);
    assert.equal(page.node("page-groups").hidden, false);
    assert.equal(page.node("history-ranking-model").value, unreviewedModel);
    assert.deepEqual(page.visibleHistoryGroups().sort(), [unreviewedGroup.name, alternateUnreviewedGroup.name].sort());
    const firstGroup = page.historyGroup(unreviewedGroup.id);
    const otherGroup = page.historyGroup(alternateUnreviewedGroup.id);
    assert.equal(firstGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "false");
    assert.equal(otherGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "false");
    assert.equal(page.node("detection-back").hidden, false);
    assert.equal(page.requests.includes("/api/detection/runs"), false);

    if (entry === "add") {
      firstGroup.querySelector(".history-group-detect").click();
      await settle();
    } else {
      firstGroup.querySelector(".history-toggle").click();
      assert.equal(firstGroup.querySelector(".history-row").querySelector(".history-model").value, unreviewedModel);
    }
    assert.equal(page.node("page-groups").hidden, false);
    assert.equal(firstGroup.querySelector(".history-toggle").getAttribute("aria-expanded"), "true");
    assert.equal(firstGroup.querySelector(".history-row").querySelector(".history-model").value, unreviewedModel);
    if (entry === "add") {
      assert.equal(firstGroup.lastScrollIntoView?.block, "center");
      assert.equal(page.document.activeElement, firstGroup.querySelector(".history-model"));
    }
    assert.equal(page.node("detection-back").id, "detection-back");
    assert.equal(page.node("detection-back").hidden, false);
    assert.equal(page.requests.includes("/api/detection/runs"), false);


    page.node("detection-back").click();
    await settle();
    assert.equal(page.node("page-models").hidden, false);
    assert.equal(page.dialog.open, true);
    assert.equal(page.node("route-model-step").hidden, true);
    assert.equal(page.node("route-target-model").textContent, unreviewedModel);
    assert.equal(page.node("route-search").value, "待评审");
    assert.deepEqual(page.rankingQueries()
      .filter(query => query.period === "all" && !query.passed_only && !query.group_ids)
      .map(query => query.model), [unreviewedModel, unreviewedModel]);
    assert.deepEqual(page.candidates().map(candidate => candidate.id), [unreviewedGroup.id]);
    page.searchCandidates("");
    page.chooseGroup(alternateUnreviewedGroup.id);
    await page.save();
    assert.deepEqual(page.mutations, [{ method: "POST", model: unreviewedModel, group_id: alternateUnreviewedGroup.id }]);
    assert.match(page.row(unreviewedModel).status.textContent, /可用.*未评审/);
  }
});

test("available routes show unreviewed or explicitly restored status", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  await page.review(1, primaryGroup.id, primaryModel, "");
  assert.match(page.row(primaryModel).status.textContent, /可用.*未评审/);
  await page.review(1, primaryGroup.id, primaryModel, "fail");
  assert.match(page.row(primaryModel).status.textContent, /不过关.*已恢复/);
  assert.equal(page.row(primaryModel).retestButton.hidden, false);
  assert.deepEqual(page.mutations, []);
});

test("质量关闭时可立即复测或修改路由，无策略切换", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
    channel: { closures: [{ reason: "manual", revision: 8, run_id: 11 }] } });
  await page.open();
  assert.doesNotMatch(workspaceSource, /route-quality-policy|api\/codex\/quality/);
  assert.match(page.row(primaryModel).status.textContent, /质量暂停.*已关闭.*逐项手动恢复/);
  assert.doesNotMatch(page.row(primaryModel).status.textContent, /仍在转发/);
  assert.equal(page.row(primaryModel).editButton.disabled, false);
  page.row(primaryModel).retestButton.click();
  await settle();
  assert.equal(page.node("history-ranking-model").value, primaryModel);
  assert.deepEqual(page.mutations, []);
});

test("手动恢复只提交确认过的原因和修订，保留另一项关闭", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
    channel: { closures: [
      { reason: "manual", revision: 8, run_id: 11 }, { reason: "fingerprint", revision: 9, run_id: 15 },
    ] } });
  await page.open();
  const details = () => page.row(primaryModel).details;
  assert.match(details().textContent, /人工评审.*#11.*指纹异常.*#15/);
  const action = details().querySelectorAll("button").find(b => b.textContent === "手动恢复指纹异常");
  page.answerConfirmation(false, /指纹异常.*#15.*其他/);
  action.click();
  assert.deepEqual(page.mutations, []);
  page.answerConfirmation(true);
  action.click();
  await settle();
  assert.deepEqual(page.mutations, [{ station_id: 1, group_id: primaryGroup.id, model: primaryModel, reason: "fingerprint", revision: 9 }]);
  assert.match(details().textContent, /手动恢复人工评审/);
  assert.doesNotMatch(details().textContent, /手动恢复指纹异常|放行|恢复计划/);
});

test("an unavailable saved route can be rebound and requires confirmation to delete", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id } });
  await page.open();
  await page.updateStations([
    { id: 1, name: "主站", imported: true, groups: [{ ...primaryGroup, relay_unavailable: true, codex_routable: false }] },
    { id: 2, name: "备用站", imported: true, groups: [secondaryGroup] },
  ]);
  const unavailable = page.row(primaryModel);
  assert.equal(unavailable.group.textContent, primaryGroup.name);
  assert.match(unavailable.status.textContent, /不可用/);
  assert.equal(unavailable.retestButton, undefined);
  unavailable.editButton.click();
  await settle();
  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-model-step").hidden, true);
  assert.equal(page.node("route-target-model").textContent, primaryModel);
  assert.equal(page.saveButton.disabled, true);
  assert.deepEqual(page.candidates().map(candidate => candidate.id), [secondaryGroup.id]);
  page.chooseGroup(secondaryGroup.id);
  await page.save();

  const rebound = page.row(primaryModel);
  assert.equal(rebound.station.textContent, "备用站");
  assert.equal(rebound.group.textContent, secondaryGroup.name);
  rebound.removeButton.click();
  assert.equal(page.dialog.open, true);
  assert.equal(page.node("route-delete-model").textContent, primaryModel);
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, group_id: secondaryGroup.id }]);
  page.cancelButton.click();
  assert.equal(page.dialog.open, false);
  assert.deepEqual(page.visibleModels(), [primaryModel]);

  rebound.removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  assert.equal(page.node("route-blank").hidden, false);
  assert.deepEqual(page.mutations, [
    { method: "POST", model: primaryModel, group_id: secondaryGroup.id },
    { method: "DELETE", model: primaryModel },
  ]);
});

test("a saved model whose group no longer exists stays visible and can be deleted", async () => {
  const retiredModel = "gpt-5-retired";
  const page = await routePage({ initialRoutes: { [retiredModel]: 99 } });
  await page.open();
  const row = page.row(retiredModel);
  assert.match(row.group.textContent, /#99/);
  assert.match(row.status.textContent, /不可用/);
  row.removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.deepEqual(page.visibleModels(), []);
  assert.deepEqual(page.mutations, [{ method: "DELETE", model: retiredModel }]);
});

test("a failed read can retry and a rejected save keeps the saved route and selection", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id }, failRead: true });
  await page.open();
  assert.deepEqual(page.visibleModels(), []);
  assert.match(page.message.textContent, /读取中转配置失败/);
  await page.retry();
  assert.equal(page.retryButton.hidden, true);
  const row = page.row(primaryModel);
  row.editButton.click();
  await settle();
  const selection = page.chooseGroup(secondaryGroup.id);
  page.rejectSave("所选分组不可用。");
  await page.save();
  assert.equal(page.dialog.open, true);
  assert.equal(selection.checked, true);
  assert.equal(page.row(primaryModel).group.textContent, primaryGroup.name);
  assert.equal(page.feedback.textContent, "所选分组不可用。");
});

test("visibility changes resume the overview stream and refresh history only on requests", async () => {
  const page = await routePage();
  const switchTabs = () => {
    for (const state of ["hidden", "visible"]) {
      page.document.visibilityState = state;
      page.document.dispatchEvent(new Event("visibilitychange"));
    }
  };
  page.nav.find(link => link.dataset.page === "overview").click();
  page.overviewCalls.length = 0;
  switchTabs();
  assert.deepEqual(page.overviewCalls, [false, true]);
  page.nav.find(link => link.dataset.page === "requests").click();
  page.overviewCalls.length = 0;
  switchTabs();
  assert.deepEqual(page.overviewCalls, [false, true]);
});

test("same-site model rows share one egress switch and one inline detail", async () => {
  const page = await routePage({initialRoutes: {[primaryModel]: 20, [secondaryModel]: 20}});
  await page.open();
  page.answerConfirmation(true);
  page.row(primaryModel).outlet.querySelector(".eg-switch").click();
  await settle();
  assert.deepEqual(page.mutations, [{station_id: 2, mode: "auto", proxy_node_id: "", config_version: 0}]);
  const other = page.row(secondaryModel).outlet;
  assert.equal(other.querySelector(".eg-switch"), null);
  assert.match(other.textContent, /共用 直连/);
  other.querySelector(".button-text").click();
  assert.match(page.node("codex-relay-models").querySelector(".eg-expanded").textContent, /共同分组等权平均/);
  page.answerConfirmation(true);
  page.row(primaryModel).outlet.querySelector(".eg-switch").click();
  await settle();
  assert.equal(page.row(primaryModel).outlet.querySelector(".eg-switch").getAttribute("aria-checked"), "false");
});

test("joint route details separate current, default and fastest; matrix only inspects coverage", async () => {
  const routes = {};
  for (let i = 1; i <= 12; i++) {
    routes[`direct@${i}`] = {name:"直连", endpoint_name:`线路${i}`, endpoint_id:i, tested:Date.now(),
      eligible:i < 12, score:i < 12 ? (100 + i) * 1e6 : 0, missing:i === 12,
      groups:[{name:"主组", required:true, common:true, successes:2, score:1e8, missing:i === 12 ? [primaryModel] : []}]};
  }
  const page = await routePage({initialRoutes:{[primaryModel]:20}, sidebarMobile:true, jointSite:{mode:"auto", current:"direct",
    endpoint_id:2, endpoint_name:"线路2",default_endpoint_id:3,default_endpoint_name:"线路3",routes,backup_count:10,
    comparison:{comparable:true,best:"direct@1",best_score:101e6,current:"direct@2",current_score:102e6,tested_at:Date.now(),decision:"未达切换条件"}}});
  await page.open();
  page.row(primaryModel).outlet.querySelector(".button-text").click();
  const detail = page.node("codex-relay-models").querySelector(".eg-detail");
  assert.match(detail.textContent,/实际组合：直连 × 线路2/);
  assert.match(detail.textContent,/默认端点：线路3/);
  assert.match(detail.textContent,/本轮最快：直连 × 线路1/);
  const click = label => detail.querySelectorAll("button").find(b => b.textContent === label).click();
  click("下一页");
  assert.match(detail.querySelector(".eg-rank").textContent,/线路11/);
  const filter = detail.querySelector("select");
  filter.value = "missing";
  filter.dispatchEvent(new Event("change"));
  assert.equal(detail.querySelectorAll(".eg-rank").length,1);
  assert.match(detail.querySelector(".eg-rank").textContent,/缺模型.*gpt-5/);
  click("出口 × 端点矩阵");
  const cells = detail.querySelector(".eg-matrix").querySelectorAll("button");
  assert.equal(cells.length,12);
  cells[0].click();
  assert.match(detail.textContent,/必要分组.*2\/3 成功.*共同分组/);
  page.answerConfirmation(false);
  page.row(primaryModel).outlet.querySelector(".eg-switch").click();
  await settle();
  assert.deepEqual(page.mutations,[]);
});

test("invalid locked routes remain inspectable without suggesting a fallback on any row", async () => {
  const page = await routePage({initialRoutes:{[primaryModel]:20,[secondaryModel]:20}, jointSite:{mode:"fixed",locked:true,blocked:true,
    current:"gateway",endpoint_id:1,endpoint_name:"原端点",default_endpoint_name:"默认线",paused_count:1,
    history:[{at:Date.now(),message:"站点异常 · 保留当前组合"}],
    routes:{"gateway@1":{name:"出口甲",endpoint_name:"原端点",endpoint_id:1,until:Date.now()+60000}}}});
  await page.open();
  const other = page.row(secondaryModel).outlet;
  assert.match(other.textContent,/不可用/);
  other.querySelector(".button-text").click();
  const detail = page.node("codex-relay-models").querySelector(".eg-detail");
  assert.match(detail.textContent,/锁定组合已失效/);
  assert.match(detail.textContent,/近期事件：站点异常/);
  assert.match(detail.querySelector(".eg-rank").textContent,/出口甲 × 原端点.*暂停/);
  assert.doesNotMatch(detail.textContent,/当前出口|下轮：/);
  assert.deepEqual(page.mutations,[]);
});

test("joint details distinguish rotation, failed screening, waived groups and immutable event targets", async () => {
  const pair = id => ({key:`direct@${id}`, name:"直连", endpoint_id:id, endpoint_name:"同名", endpoint_url:`https://e${id}.example/v1`});
  const page = await routePage({initialRoutes:{[primaryModel]:20}, jointSite:{mode:"auto",current:"direct",endpoint_id:2,
    routes:{
      "direct@1":{...pair(1), screened:Date.now()-60000, reason:"待轮换"},
      "direct@2":{...pair(2), tested:Date.now(), eligible:true, score:1e8, groups:[{name:"排除组", required:true, successes:0, reason:"全部端点凭据错误，本轮排除"}]},
      "direct@3":{...pair(3), screen_attempted:true, screened:Date.now()},
    },history:[{at:Date.now(),message:"保留当前组合",from:pair(2),to:pair(2),candidate:pair(4)}, {at:Date.now(),message:"历史事件"}]}});
  await page.open();
  page.row(primaryModel).outlet.querySelector(".button-text").click();
  const detail = page.node("codex-relay-models").querySelector(".eg-detail");
  const ranks = [...detail.querySelectorAll(".eg-rank")];
  assert.equal(ranks.filter(r => r.textContent.includes("初筛失败")).length, 1);
  assert.ok(ranks.some(r => r.textContent.includes("待轮换")));
  assert.match(detail.textContent,/0\/3 成功.*未验证.*凭据错误/);
  assert.doesNotMatch(detail.textContent,/在用模型已覆盖/);
  assert.match(detail.textContent,/保留当前组合.*e2\.example.*e4\.example.*历史事件.*未采集/);
});

test("legacy probe details keep five-minute expiry and original switching rules", async () => {
  const page = await routePage({initialRoutes:{[primaryModel]:20}, jointSite:{mode:"auto",current:"direct",
    routes:{direct:{name:"直连",score:1e8,tested:Date.now()-360000}}}});
  await page.open();
  page.row(primaryModel).outlet.querySelector(".button-text").click();
  const detail = page.node("codex-relay-models").querySelector(".eg-detail");
  assert.match(detail.querySelector(".eg-rank").textContent,/已过期/);
  assert.doesNotMatch(detail.textContent,/20 ms|10%|间隔至少一周期/);
});

test("同一路由展开和收起联合探测时保留指纹证据和手动恢复入口", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: secondaryGroup.id },
    jointSite: { mode: "auto", current: "direct", endpoint_id: 2, endpoint_name: "线路乙",
      routes: { "direct@2": { name: "直连", endpoint_id: 2, endpoint_name: "线路乙" } } },
    channel: { station_id: 2, station_name: "备用站", group_id: secondaryGroup.id, group_name: secondaryGroup.name,
      judgment: "pass", fingerprint_avoiding: true, fingerprint_run_id: 17, closures: [{ reason: "fingerprint", revision: 3, run_id: 17 }] },
  });
  await page.open();
  const row = () => page.row(primaryModel);
  row().outlet.querySelector(".button-text").click();
  const table = page.node("codex-relay-models");
  assert.match(table.querySelector(".eg-detail").textContent, /实际组合：直连 × 线路乙/);
  assert.match(row().details.textContent, /指纹：避让中.*指纹证据 #17/);
  row().outlet.querySelector(".button-text").click();
  assert.equal(table.querySelectorAll(".eg-expanded").length, 0);
  assert.match(row().details.textContent, /手动恢复指纹异常/);
  assert.deepEqual(page.mutations, []);
});

test("保存前检查新加入渠道的质量关闭，确认不会解除关闭", async () => {
  const page = await routePage({ initialRoutes: { [primaryModel]: primaryGroup.id },
    avoiding: [secondaryGroup.id] });
  await page.open();
  const row = page.row(primaryModel);
  row.editButton.click();
  await settle();
  page.chooseGroup(secondaryGroup.id);
  const confirmation = () => page.document.body.querySelector(".action-confirm");
  await page.save();
  assert.ok(confirmation()?.open);
  assert.match(confirmation().textContent, /gpt-5.*已关闭.*保存不会解除.*手动恢复/);
  assert.match(confirmation().textContent, /备用站 \/ 备用分组/);
  confirmation().querySelectorAll("button").find(button => button.textContent === "取消").click();
  await settle();
  assert.equal(page.dialog.open, true);
  assert.equal(page.saveButton.disabled, false);
  assert.deepEqual(page.mutations, []);
  await page.save();
  confirmation().querySelectorAll("button").find(button => button.textContent === "保存路由").click();
  await settle();
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, group_id: secondaryGroup.id }]);
});

test("多渠道保存从预览到写入锁定同一顺序，重复点击不重发", async () => {
  const previews = [];
  let resume;
  const page = await routePage({
    initialRoutes: { [primaryModel]: [10, 20, 21] },
    preview(data) {
      previews.push(data);
      return new Promise(resolve => { resume = resolve; });
    },
  });
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();
  const rows = page.node("route-draft-list").children;
  rows[2].querySelector("button").click();
  await page.save();
  assert.deepEqual(previews, [{ model: primaryModel, channels: [10, 21, 20], preview: true }]);
  rows[1].querySelector("button").click();
  page.saveButton.click();
  assert.ok(rows.every(row => row.querySelectorAll("button").every(button => button.disabled)));
  assert.deepEqual(page.mutations, []);
  resume();
  await settle();
  assert.equal(previews.length, 1);
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, channels: [10, 21, 20] }]);
  assert.match(page.row(primaryModel).details.textContent, /1\. 主站 \/ 主分组.*2\. 备用站 \/ 待评审分组.*3\. 备用站 \/ 备用分组/);
});

test("离开页面后迟到的预览不能写入或在新编辑中弹出确认", async () => {
  let resume;
  const page = await routePage({
    initialRoutes: { [primaryModel]: 10 },
    preview: () => new Promise(resolve => { resume = resolve; }),
  });
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();
  page.chooseGroup(20);
  await page.save();
  page.document.defaultView.dispatchEvent(new Event("pagehide"));
  resume();
  await settle();
  assert.deepEqual(page.mutations, []);
  assert.equal(page.dialog.open, false);
  assert.equal(page.document.body.querySelector(".action-confirm"), null);
});

test("整组保存回执丢失后只回读一次，核对完成前不允许重交", async () => {
  let lost = false, resume;
  const page = await routePage({
    initialRoutes: { [primaryModel]: [10, 20, 21] },
    afterWrite() { lost = true; throw new TypeError("断线"); },
    readRoutes() {
      if (lost) return new Promise(resolve => { resume = resolve; });
    },
  });
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();
  page.node("route-draft-list").children[2].querySelector("button").click();
  const start = page.requests.length;
  await page.save();
  assert.deepEqual(page.requests.slice(start), Array(3).fill("/api/codex/routes"));
  assert.equal(page.saveButton.disabled, true);
  page.saveButton.click();
  lost = false;
  resume();
  await settle();
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, channels: [10, 21, 20] }]);
  assert.equal(page.dialog.open, false);
  assert.match(page.message.textContent, /已核对.*本节点/);
  assert.match(page.row(primaryModel).details.textContent, /待评审分组.*备用分组/);
  await page.open();
  assert.match(page.row(primaryModel).details.textContent, /待评审分组.*备用分组/);
});

test("回执丢失后即使首选相同也按回读的新顺序显示，不把其他编辑当成本次成功", async () => {
  const page = await routePage({
    initialRoutes: { [primaryModel]: [10, 20, 21] },
    afterWrite(routes) {
      routes.set(primaryModel, [10, 22, 20]);
      throw new TypeError("断线");
    },
  });
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();
  page.node("route-draft-list").children[2].querySelector("button").click();
  await page.save();
  assert.equal(page.dialog.open, false);
  assert.match(page.message.textContent, /不一致.*重新核对/);
  assert.match(page.row(primaryModel).details.textContent, /主分组.*待检测备用组.*备用分组/);
  assert.deepEqual(page.mutations, [{ method: "POST", model: primaryModel, channels: [10, 21, 20] }]);
});

test("删除断线且回读失败时不能依据旧值重交，重新读取只取最新配置", async () => {
  let offline = false;
  const page = await routePage({
    initialRoutes: { [primaryModel]: 10 },
    afterWrite() { offline = true; throw new TypeError("断线"); },
    readRoutes() { if (offline) throw new TypeError("断线"); },
  });
  await page.open();
  page.row(primaryModel).removeButton.click();
  page.confirmButton.click();
  await settle();
  assert.equal(page.dialog.open, false);
  assert.equal(page.node("route-panel").hidden, true);
  assert.equal(page.retryButton.hidden, false);
  assert.match(page.message.textContent, /无法核对.*重新读取/);
  offline = false;
  await page.retry();
  assert.deepEqual(page.visibleModels(), []);
  assert.equal(page.node("route-panel").hidden, false);
  assert.deepEqual(page.mutations, [{ method: "DELETE", model: primaryModel }]);
});

test("关闭路由弹窗时撤销质量确认，迟到的预览错误不再反馈", async () => {
  let rejectPreview;
  const page = await routePage({
    initialRoutes: { [primaryModel]: 10 }, avoiding: [21],
    preview: data => data.channels.includes(20) && new Promise((_, reject) => { rejectPreview = reject; }),
  });
  await page.open();
  page.row(primaryModel).editButton.click();
  await settle();
  page.chooseGroup(21);
  await page.save();
  const confirmation = page.document.body.querySelector(".action-confirm");
  assert.ok(confirmation.open);
  page.dialog.close();
  await settle();
  assert.equal(confirmation.open, false);
  page.row(primaryModel).editButton.click();
  await settle();
  page.chooseGroup(20);
  await page.save();
  page.dialog.close();
  rejectPreview(new TypeError("断线"));
  await settle();
  assert.equal(page.feedback.hidden, true);
  assert.deepEqual(page.mutations, []);
});
