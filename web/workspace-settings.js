"use strict";

{
  const passwordDialog = byId("workspace-password-dialog");
  const passwordForm = byId("workspace-password-form");
  const passwordMessage = byId("workspace-password-message");
  const detectionSettingsDialog = byId("detection-timeout-dialog");
  const pelicanForm = byId("detection-timeout-form");
  const pelicanMessage = byId("detection-timeout-message");
  const detectionSettingsOpen = byId("detection-timeout-open");
  const pelicanSave = byId("detection-timeout-save");
  const relayMessage = byId("codex-relay-message");
  const returnButton = byId("return-to-request");
  const relayRetry = byId("codex-relay-retry");
  const routesPath = "/api/codex/routes";
  const rankingDurationFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
  const accessPanel = byId("route-access");
  const routeDialog = byId("route-dialog");
  const modelSearch = byId("route-model");
  const routeSearch = byId("route-search");
  const routeFeedback = byId("route-feedback");
  const routeDetect = byId("route-detect");
  const routeSave = byId("route-save");
  const routeAddChannel = byId("route-add-channel");
  const routeDraftList = byId("route-draft-list");
  const candidates = byId("route-candidates");
  const modelStatus = byId("codex-relay-model-status");
  const models = byId("codex-relay-models");
  const issue = byId("codex-key-issue");
  const keyToggle = byId("codex-key-toggle");
  const revoke = byId("codex-key-revoke");
  const keyValue = byId("codex-key-value");
  const newKey = byId("codex-new-key");
  const keyState = byId("codex-key-state");
  const configModel = byId("codex-config-model");
  const baseURL = byId("codex-base-url");
  const routeFailureLabels = { connect: "连接失败", timeout: "上游总超时", upstream_timeout: "上游总超时", upstream_idle_timeout: "连续无流超时", format: "响应格式错误", http: "上游 HTTP 错误", stream: "响应流中断" };
  baseURL.value = window.location.origin + "/v1";
  const navigation = new Map(Array.from(document.querySelectorAll("nav [data-page]"), (link) => [link.dataset.page, link]));
  const shell = byId("workspace-shell");
  const sidebar = byId("workspace-sidebar");
  const workspaceContent = byId("workspace-content");
  const desktopToggle = byId("sidebar-toggle");
  const mobileToggle = byId("menu");
  const drawerClose = byId("sidebar-close");
  const adminMenu = byId("sidebar-profile");
  const adminToggle = byId("sidebar-admin-toggle");
  const openPassword = byId("workspace-password-open");
  const logout = byId("logout");
  const mobileLayout = window.matchMedia("(max-width: 760px)");
  const sidebarPreference = "relaygauge.workspace.sidebar-collapsed";
  let drawerOpen = false;
  let lastFocus;
  const overviewSubpages = new Map([["channels", "渠道统计"], ["channel-requests", "渠道请求明细"]]);
  const sections = new Map([...navigation.keys(), ...overviewSubpages.keys()].map((page) => [
    page, byId(`page-${page}`),
  ]));
  const groupsSection = byId("page-groups");
  let currentPage;
  let pageVisit = 0;
  let returnToRequest;
  let targetModel = "";
  let exampleModel = "";
  let settingsError = "";
  let settings;
  const routeRows = new Map();
  let reading = false;
  let writing = false;
  let dialogModel = "";
  let selectedGroup;
  let draftChannels = [];
  let originalChannels = [];
  let routeDetails = new Map();
  let routeQuality = new Map();
  let qualitySettings;
  const qualityPolicy = byId("route-quality-policy");
  const qualitySave = byId("route-quality-save");
  let candidateRead;
  let keyRevoked = false;
  let keyViewVersion = 0;
  let detectionResume;
  let relaySettingsRead;
  let groupViewOrigin;

  openWorkspaceRoute = (model, onReturn) => showWorkspacePage("models", { model, onReturn });
  const overview = createRelayOverview({
    showPage: showWorkspacePage,
    openRoute: openWorkspaceRoute,
    refreshSettings: readRelaySettings,
  });

  const officialPrices = createOfficialPrices();
  let fingerprints;
  openWorkspaceFingerprint = fingerprint => showWorkspacePage("fingerprint", { fingerprint });

  function updateOverview() {
    overview.renderSettings(settings, hasLoaded ? stations : null, settingsError);
  }

  function showWorkspacePage(page, {
    model = "", onReturn, step, fingerprint, preserveRoutes = false, refreshRankings = false, deferRankings = false, subpageParent = "overview",
  } = {}) {
    if (writing) return;
    const previousPage = currentPage;
    if (previousPage === "stations" && page !== "stations") {
      window.relaygaugeCloseRelayImportPanel?.();
      window.relaygaugeDiscardBrowserRelayProgress?.();
    }
    const subpageTitle = overviewSubpages.get(page);
    const section = sections.get(page);
    const groupsView = page === "groups";
    if (currentPage === "models" && page !== "models") showKey();
    for (const workspaceSection of sections.values()) workspaceSection.hidden = workspaceSection !== section;
    for (const [target, link] of navigation) {
      if (target === (subpageTitle ? subpageParent : page)) {
        link.setAttribute("aria-current", "page");
      } else {
        link.removeAttribute("aria-current");
      }
    }
    const pageTitle = subpageTitle || navigation.get(page).textContent.trim();
    document.title = "RelayGauge · " + pageTitle;
    byId("page-crumb").textContent = pageTitle;
    if (groupsView && !detectionResume) byId("detection-back").hidden = true;
    currentPage = page;
    setWorkspaceDataPage(page);
    pageVisit += 1;
    returnToRequest = onReturn;
    returnButton.hidden = !onReturn;
    targetModel = model;
    if (model) exampleModel = model;
    if (page === "models") {
      void readEgress();
      if (!preserveRoutes) accessPanel.open = step === "key";
      if (settings) renderRoutes();
    }
    window.scrollTo(0, 0);
    overview.showPage(page);
    if (page === "overview" || (page === "models" && (!preserveRoutes || qualitySettings))) relaySettingsRead = readRelaySettings();
    if (page === "fingerprint") {
      fingerprints ??= createModelFingerprint();
      void fingerprints.open(fingerprint);
    } else if (previousPage === "fingerprint") fingerprints.leave();
    if (page === "official-prices") void officialPrices.open();
    else if (previousPage === "official-prices") officialPrices.leave();
    if (page === "proxies") void proxyUI.open();
    else if (previousPage === "proxies") proxyUI.leave();
    if (groupsView && !deferRankings && (refreshRankings || rankingGroups === null)) void loadGroupRankings();
    if (step === "key") byId("codex-key-title").focus();
    else if (step === "route" || model) byId("codex-relay-models-title").focus();
    else if (previousPage) (groupsView ? byId("history-title") : section.querySelector("h1")).focus({ preventScroll: true });
    return true;
  }
  openWorkspaceDetection = (target, trigger, sourceLabel = "分组列表", onResume) => {
    if (currentPage === "groups") return focusGroupDetectionTarget(target);
    const origin = { page: currentPage, model: targetModel, onReturn: returnToRequest, x: window.scrollX, y: window.scrollY };
    groupViewOrigin = captureGroupView();
    detectionResume = async () => {
      restoreGroupView(groupViewOrigin);
      groupViewOrigin = undefined;
      if (!showWorkspacePage(origin.page, { model: origin.model, onReturn: origin.onReturn, preserveRoutes: true })) return;
      const visit = pageVisit;
      await relaySettingsRead;
      if (visit !== pageVisit) return;
      window.scrollTo(origin.x, origin.y);
      onResume?.();
      if (trigger.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) trigger.focus({ preventScroll: true });
    };
    const model = target.model || "";
    showWorkspacePage("groups", { deferRankings: true });
    byId("detection-back").textContent = `返回${sourceLabel}`;
    byId("detection-back").hidden = false;
    void setGroupDetectionScope({
      model, targets: [target],
      context: `正在查看 ${model} 在此分组的检测作品。`,
    }).then(loaded => loaded && focusGroupDetectionTarget(target));
    return true;
  };

  function captureGroupView() {
    return {
      model: byId("history-ranking-model").value,
      period: byId("history-ranking-period").value,
      excludeFailed: byId("history-passed-only").checked,
      x: window.scrollX, y: window.scrollY,
    };
  }

  function restoreGroupView(view) {
    if (!view) return;
    selectRankingModel(view.model);
    byId("history-ranking-period").value = view.period;
    byId("history-passed-only").checked = view.excludeFailed;
    clearGroupDetectionScope();
  }

  openWorkspaceGroupSelection = (model, trigger, sourceLabel, onResume) => {
    const groups = supportingGroups(model).filter(group => !group.relay_unavailable && !group.legacy);
    if (!groups.length) return goToStations();
    const origin = { page: currentPage, model: targetModel, onReturn: returnToRequest, x: window.scrollX, y: window.scrollY };
    groupViewOrigin = captureGroupView();
    detectionResume = async () => {
      restoreGroupView(groupViewOrigin);
      groupViewOrigin = undefined;
      if (!showWorkspacePage(origin.page, { model: origin.model, onReturn: origin.onReturn, preserveRoutes: true })) return;
      const visit = pageVisit;
      await relaySettingsRead;
      if (visit !== pageVisit) return;
      window.scrollTo(origin.x, origin.y);
      onResume?.();
      if (trigger?.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) trigger.focus({ preventScroll: true });
    };
    showWorkspacePage("groups", { deferRankings: true });
    byId("detection-back").textContent = `返回${sourceLabel}`;
    byId("detection-back").hidden = false;
    const targets = groups.map(group => ({ station_id: group.station_id, group_id: group.id, model }));
    void setGroupDetectionScope({
      model, targets, period: "all",
      context: `为 ${model} 选择分组。可比较倍率和性能，展开分组后生成检测作品。`,
    });
    return true;
  };

  function returnToGroups(trigger, refreshState = false) {
    const { scrollX, scrollY } = window;
    const triggerTop = trigger.getBoundingClientRect().top;
    return async () => {
      if (!showWorkspacePage("groups")) return;
      const visit = pageVisit;
      window.scrollTo(scrollX, scrollY);
      if (refreshState) await loadState();
      while (visit === pageVisit && rankingRead) await rankingRead;
      if (visit !== pageVisit) return;
      window.scrollTo(scrollX, scrollY);
      if (trigger.isConnected && !trigger.closest("[hidden]") && !trigger.disabled) {
        const offset = trigger.getBoundingClientRect().top - triggerTop;
        if (offset) window.scrollTo(scrollX, window.scrollY + offset);
        trigger.focus({ preventScroll: true });
      } else {
        byId("history-title").focus({ preventScroll: true });
      }
    };
  }

  openWorkspaceGroupRequests = (group, model, period, from, excludeFailed, trigger) => {
    overview.openGroupRequests(group, model, period, from, excludeFailed, returnToGroups(trigger, true));
  };

  function setMessage(node, text = "", error = false) {
    if (node.textContent !== text) node.textContent = text;
    node.classList.toggle("is-error", error);
    node.hidden = !text;
  }

  function showKey(key = "") {
    keyViewVersion += 1;
    keyValue.value = key;
    newKey.hidden = !key;
    keyToggle.textContent = key ? "隐藏 Key" : "查看 Key";
    keyToggle.setAttribute("aria-expanded", String(Boolean(key)));
  }

  function updateRelayControls() {
    qualityPolicy.disabled = reading || writing || !qualitySettings;
    qualitySave.disabled = qualityPolicy.disabled || (!qualitySettings.needs_confirmation && qualitySettings.policy === qualityPolicy.value);
    for (const row of routeRows.values()) {
      for (const button of row.buttons) button.disabled = reading || writing;
    }
    for (const id of ["route-add", "route-add-empty"]) byId(id).disabled = reading || writing || !settings;
    for (const id of ["route-cancel", "route-close", "route-reselect", "route-detect"]) {
      byId(id).disabled = writing;
    }
    routeSave.disabled = reading || writing || (!channelsChanged() && !(draftChannels.length <= 1 && selectedGroup && !draftChannels.includes(selectedGroup)));
    routeAddChannel.disabled = writing || !selectedGroup || draftChannels.includes(selectedGroup);
    byId("route-confirm").disabled = reading || writing;
    routeSearch.disabled = writing;
    for (const row of candidates.children) {
      const radio = row.firstElementChild;
      radio.disabled = writing || draftChannels.includes(Number(radio.value));
    }
    byId("route-key-status").hidden = !settings;
    byId("route-key-status").textContent = !settings ? "" : settings.key_id ? "Key 有效" : keyRevoked ? "已撤销" : "未生成";
    byId("route-key-status").classList.toggle("good", Boolean(settings?.key_id));
    byId("codex-config-copy").disabled = !settings;
    revoke.hidden = !settings?.key_id;
    keyToggle.hidden = !settings?.key_id || !settings.key_viewable;
    keyToggle.disabled = reading || writing;
    byId("codex-key-legacy").hidden = !settings?.key_id || settings.key_viewable;
    returnButton.disabled = writing;
    for (const link of navigation.values()) link.disabled = writing;
    issue.disabled = reading || writing || !settings;
    revoke.disabled = reading || writing || !settings?.key_id;
    issue.textContent = settings?.key_id ? "轮换 Key" : "生成 Key";
    keyState.textContent = settings ? (settings.key_id ? `当前标识 ${settings.key_id}` : "尚无有效 Key") : "";
  }

  async function runRelayAction(action, feedback = relayMessage) {
    if (reading || writing || !settings) return;
    writing = true;
    setMessage(feedback);
    updateRelayControls();
    try {
      await action();
    } catch (error) {
      setMessage(feedback, error.message, true);
    } finally {
      writing = false;
      updateRelayControls();
      updateOverview();
    }
  }

  function routeButton(label, model, action) {
    const button = element("button", "button button-text", label);
    button.type = "button";
    button.setAttribute("aria-label", `${label} ${model} 的路由`);
    button.addEventListener("click", () => action(button));
    return button;
  }

  const egressPath = "/api/site-egress";
  const otherSites = byId("egress-others");
  const egressMessage = byId("egress-message");
  const egressRows = [];
  let egressData, expandedRoute, savingEgress = false, egressRead = 0;
  const duration = ns => ns ? `${(ns / 1e6).toLocaleString("zh-CN", {maximumFractionDigits: 1})} ms` : "—";
  const clock = ms => ms ? new Date(ms).toLocaleString("zh-CN", {timeZone: "Asia/Shanghai", hour12: false}) : "待调度";
  function probeStateText(site) {
    const probe = site.probe || {};
    const progress = probe.total ? ` · ${probe.done || 0}/${probe.total}` : "";
    if (site.probing || probe.status === "running") return `${probe.phase || "正在准备候选"}${progress}`;
    if (probe.status === "waiting") return `本轮已完成 · ${probe.reason || "等待下一轮"}`;
    const status = {budget:"预算不足", changed:"配置变化", timeout:"本轮超时", unavailable:"无法比较"}[probe.status];
    if (status) return `${status} · ${probe.reason || "等待下一轮"}`;
    if (probe.status === "failed") return `本轮失败 · ${probe.error || probe.reason || "运行错误"}`;
    if (probe.status === "cancelled") return `本轮已取消 · ${probe.reason || "任务被取消"}`;
    return "等待首轮探测";
  }
  const currentKey = site => site.endpoint_id ? `${site.current}@${site.endpoint_id}` : site.current;
  const rankingViews = new Map();
  function routeName(site, key) {
    if (!key) return "—";
    const node = key.split("@")[0], route = site.routes?.[key];
    const name = node === "direct" ? "直连" : egressData.nodes.find(n => n.id === node)?.name || route?.name || "原节点";
    const endpoint = route?.endpoint_name || (key === currentKey(site) && site.endpoint_name);
    return key.includes("@") ? `${name} × ${endpoint || "端点已移除"}` : name;
  }
  const currentName = site => routeName(site, currentKey(site));
  function routeStatus(site, route) {
    if (route.removed) return "候选已移除";
    if (route.until) return "暂停";
    if (route.missing) return "缺模型";
    if (route.pending_coverage) return "待复验";
    const ttl = site.endpoint_id ? Math.min(15, 2 * (site.budget?.minutes || 5)) : 5;
    if (route.score && Date.now() - route.tested >= ttl * 60000) return "已过期";
    if (route.score && (!site.endpoint_id || route.eligible)) return "合格";
    if (route.groups?.length) return "待复验";
    if (route.header) return "仅初筛";
    if (route.screen_attempted || (!site.endpoint_id && route.screened)) return "初筛失败";
    return "待轮换";
  }

  function bestLabel(site) {
    const stale = site.mode !== "auto" || site.probing || site.probe?.started_at > site.comparison?.tested_at;
    return stale ? "上次排名最快" : "本轮最快";
  }

  function routeCard(site, key, number, expanded = false) {
    const route = site.routes[key];
    const rank = element("details", "eg-rank"), summary = element("summary");
    rank.open = expanded;
    const labels = [routeName(site, key)];
    if (!site.blocked && key === currentKey(site)) labels.push("当前出口");
    if (site.default_endpoint_id && site.default_endpoint_id === route.endpoint_id) labels.push("默认端点");
    if (site.comparison?.best === key) labels.push(bestLabel(site));
    const status = routeStatus(site, route);
    summary.append(element("strong", "", duration(route.score)),
      element("b", "", `${number && status === "合格" ? number + ". " : ""}${labels.join(" · ")}`),
      element("small", "", `${status} · 初筛 ${duration(route.header)} · 连续失败 ${route.failures?.length || 0} 次`));
    if (route.reason) summary.append(element("small", "", route.reason));
    if (route.until) summary.append(element("small", "", `${route.recovery_failed ? "恢复验证失败 · " : ""}暂停至 ${clock(route.until)}`));
    rank.append(summary);
    for (const g of route.groups || []) {
      const info = [g.name];
      if (site.endpoint_id) info.push(g.required ? "必要分组" : "普通分组");
      info.push(`${g.successes}/3 成功`, duration(g.score));
      if (site.endpoint_id) {
        info.push(g.common ? "共同分组 · 等权计分" : "不计分");
        if (g.missing?.length) info.push(`缺模型：${g.missing.join("、")}`);
        else if (g.required) info.push(g.successes >= 2 ? "在用模型已覆盖" : "在用模型未验证");
        if (g.changed) info.push("目录有差异");
        if (g.stale || route.tested && Date.now() - route.tested >= 86400000) info.push("目录待刷新");
      }
      if (g.reason) info.push(g.reason);
      rank.append(element("p", "field-note", info.join(" · ")));
    }
    if (route.tested) rank.append(element("small", "", "最近探测：" + clock(route.tested)));
    return rank;
  }

  function routeMatrix(site, routes, state) {
    const wrap = element("div"), matrix = element("div", "eg-matrix"), selection = element("div");
    const nodes = new Map(), endpoints = new Map();
    for (const [key, r] of routes) {
      if (!r.endpoint_id || r.removed) continue;
      nodes.set(key.split("@")[0], r.name);
      endpoints.set(r.endpoint_id, r.endpoint_name);
    }
    const row = label => {
      const line = element("div", "eg-matrix-row");
      line.append(element("b", "", label));
      matrix.append(line);
      return line;
    };
    const heading = row("出口 / 端点");
    for (const name of endpoints.values()) heading.append(element("b", "", name));
    for (const [node, name] of nodes) {
      const line = row(name);
      for (const ep of endpoints.keys()) {
        const key = `${node}@${ep}`, r = site.routes[key];
        if (!r) { line.append(element("span", "", "待轮换")); continue; }
        const cell = routeButton(`${!site.blocked && key === currentKey(site) ? "当前 · " : ""}${routeStatus(site, r)} ${duration(r.score)}`, routeName(site, key), () => {
          state.selected = key;
          selection.replaceChildren(routeCard(site, key, null, true));
        });
        line.append(cell);
      }
    }
    if (site.routes[state.selected]) selection.append(routeCard(site, state.selected, null, true));
    wrap.append(matrix, selection);
    return wrap;
  }

  function routeRanking(site) {
    const panel = element("div");
    const state = rankingViews.get(site.station_id) || {page:0, filter:"all"};
    rankingViews.set(site.station_id, state);
    const score = r => routeStatus(site, r) === "合格" ? r.score : Infinity;
    const routes = Object.entries(site.routes).sort(([,a],[,b]) => score(a) - score(b));
    function show() {
      const tools = element("div", "eg-controls");
      panel.replaceChildren(tools);
      if (site.endpoint_id) {
        tools.append(routeButton(state.matrix ? "组合排名" : "出口 × 端点矩阵", site.station_name, () => { state.matrix = !state.matrix; show(); }));
        if (state.matrix) { panel.append(routeMatrix(site, routes, state)); return; }
      }
      const filter = element("select");
      filter.setAttribute("aria-label", "筛选组合排名");
      const kinds = {all:"全部组合", qualified:"合格", paused:"暂停", missing:"缺模型", pending:"待复验", screened:"仅初筛", failed:"初筛失败", waiting:"待轮换", expired:"已过期", removed:"候选已移除"};
      for (const [value, label] of Object.entries(kinds)) filter.append(new Option(label, value));
      filter.value = state.filter;
      filter.addEventListener("change", () => { state.filter = filter.value; state.page = 0; show(); });
      const visible = routes.filter(([,r]) => state.filter === "all" || routeStatus(site,r) === kinds[state.filter]);
      const pages = Math.max(1, Math.ceil(visible.length / 10));
      state.page = Math.min(state.page, pages - 1);
      tools.append(filter);
      if (pages > 1) {
        const prev = routeButton("上一页", site.station_name, () => { state.page--; show(); });
        const next = routeButton("下一页", site.station_name, () => { state.page++; show(); });
        prev.disabled = state.page === 0;
        next.disabled = state.page + 1 === pages;
        tools.append(prev, element("small", "", `${state.page + 1} / ${pages}`), next);
      }
      if (!visible.length) panel.append(element("p", "field-note", "暂无匹配组合"));
      const start = state.page * 10;
      for (const [index,[key]] of visible.slice(start, start + 10).entries()) panel.append(routeCard(site, key, start + index + 1));
    }
    show();
    return panel;
  }

  function egressDetails(site) {
    const detail = element("div", "eg-detail");
    const left = element("div"), right = element("div");
    detail.append(left, right);
    const current = site.routes?.[currentKey(site)];
    left.append(element("strong", "", site.station_name + " · 所有分组和模型共用"),
      element("p", site.blocked ? "eg-warning" : "eg-decision", `${egressData.node} · ${site.blocked ? `暂无可用代理路线 · 原组合：${currentName(site)}` : `实际组合：${currentName(site)} · 等权延迟 ${duration(current?.score)}`}`));
    if (site.endpoint_id) {
      left.append(element("p", "field-note", `默认端点：${site.default_endpoint_name || "无可用默认入口"} · 合格备用 ${site.backup_count || 0} · 暂停 ${site.paused_count || 0}`));
      const last = site.last_switch;
      left.append(element("small", "", last?.at ? `最近切换：${clock(last.at)} · ${last.message}` : "最近切换：暂无记录"));
      const fault = site.history?.find(event => /站点异常|恢复|暂停/.test(event.message) && Date.now() - event.at < 600000);
      if (fault) left.append(element("p", "field-note", `近期事件：${fault.message} · ${clock(fault.at)}`));
    }
    const probe = site.probe || {}, comparison = site.comparison || {}, c = site.coverage;
    const auto = site.mode === "auto";
    if (auto) {
      left.append(element("p", "field-note", `${site.probing ? "探测中 · " : ""}${probeStateText(site)} · 北京时间`));
      right.append(element("p", "field-note", `开始：${clock(probe.started_at)} · 更新：${clock(probe.updated_at)} · 下轮：${clock(site.next)}`));
    } else {
      const inactive = site.locked ? "已锁定实际组合，不自动换线或恢复。" : "自动探测关闭。";
      const blocked = site.locked ? "锁定组合已失效，本站停止转发。请核对授权或重新开启探测。" : "本站停止转发，请核对默认入口和出口。";
      left.append(element("p", "field-note", site.blocked ? blocked : inactive));
    }
    if (auto || site.locked) {
      if (comparison.comparable) left.append(element("strong", "", `${bestLabel(site)}：${routeName(site, comparison.best)} · ${duration(comparison.best_score)}`));
      if (auto) left.append(element("p", "eg-decision", site.decision || comparison.decision || "等待首次完整选优，保留原可用路线。"));
      left.append(element("strong", "", "候选排名 · 共同分组等权平均"));
      if (site.endpoint_id && c) left.append(element("small", "", `${auto ? "本轮" : "上轮"}覆盖：初筛 ${c.screened}/${c.candidates} · 正式 ${c.compared} · 必要分组 ${c.required} · 共同分组 ${c.common} · 目录请求 ${c.requests}`));
      left.append(routeRanking(site));
      const admission = site.endpoint_id ? "必要分组须至少 2/3 次完整覆盖在用模型。" : "";
      const switching = site.endpoint_id ? "正常换线须同时快至少 20 ms 和 10%，间隔至少一周期。" : "探测成绩有效期为 5 分钟。";
      right.append(element("p", "field-note", `${admission}组内取有效首字节中位数，组间等权。目录可读不保证生成成功。${switching}`));
    }
    if (site.endpoint_id && window.renderProbeBudget) right.append(window.renderProbeBudget(site, request, readEgress));
    right.append(element("strong", "", "路线事件 · 北京时间"));
    if (!site.history?.length) right.append(element("p", "field-note", "暂无路线事件"));
    for (const event of site.history || []) {
      const line = element("p", "eg-event", event.message);
      if (site.endpoint_id) {
        const describe = pair => `${pair.name || "未采集"} × ${pair.endpoint_name || "未采集"} (#${pair.endpoint_id}) · ${pair.endpoint_url || "未采集"}`;
        const pairs = [];
        if (event.from) pairs.push(describe(event.from));
        if (event.to && event.to.key !== event.from?.key) pairs.push(describe(event.to));
        if (event.candidate) pairs.push(`候选：${describe(event.candidate)}`);
        line.append(element("small", "", pairs.join(event.candidate ? " · " : " → ") || "组合未采集"));
      }
      line.append(element("small", "", clock(event.at)));
      right.append(line);
    }
    return detail;
  }

  function renderEgress() {
    if (!egressData || currentPage !== "models") return;
    const sites = new Map(egressData.sites.map(s => [s.station_id, s]));
    const listed = new Set();
    const rendered = new Map();
    for (const row of egressRows) {
      const site = sites.get(row.id);
      if (site) listed.add(row.id);
      row.detail?.remove();
      row.cell.replaceChildren();
      if (!site) { row.cell.textContent = "—"; continue; }
      const first = rendered.get(site.station_id);
      if (first) {
        row.cell.append(element("span", "field-note", `与 ${first.model} 共用 ${site.blocked ? "不可用" : currentName(site)}`),
          routeButton("查看共享设置", site.station_name, () => { expandedRoute = first.model; renderEgress(); }));
        continue;
      }
      rendered.set(site.station_id, row);
      renderEgressControls(row, site);
    }
    otherSites.replaceChildren();
    for (const site of sites.values()) {
      if (listed.has(site.station_id)) continue;
      const cell = element("div", "eg-other");
      cell.append(element("b", "", site.station_name));
      otherSites.append(cell);
      renderEgressControls({cell, model: `#${site.station_id}`}, site);
    }
    byId("egress-extra").hidden = !otherSites.children.length;
  }

  function renderEgressControls(row, site) {
    const auto = site.mode === "auto", expanded = expandedRoute === row.model;
    const toggle = element("button", "eg-switch", auto ? "探测开" : "探测关");
    toggle.type = "button";
    toggle.setAttribute("role", "switch");
    toggle.setAttribute("aria-checked", String(auto));
    toggle.setAttribute("aria-label", `${site.station_name} 线路探测，所有分组共用`);
    toggle.disabled = savingEgress;
    toggle.addEventListener("click", () => void saveEgress(site, auto ? "stop" : "auto"));
    const more = routeButton(expanded ? "收起" : "详情", site.station_name, () => {
      expandedRoute = expanded ? null : row.model;
      renderEgress();
    });
    more.setAttribute("aria-expanded", String(expanded));
    const controls = element("div", "eg-controls");
    controls.append(toggle, more);
    row.cell.append(element("span", site.blocked ? "eg-warning" : "", site.blocked ? "不可用" : currentName(site)), controls);
    if (!expanded) return;
    const detail = egressDetails(site);
    if (!row.tr) { otherSites.append(detail); return; }
    row.detail = element("tr", "eg-expanded");
    const td = element("td");
    td.colSpan = 6;
    td.append(detail);
    row.detail.append(td);
    models.insertBefore(row.detail, row.tr.nextElementSibling);
  }

  async function saveEgress(site, mode, proxyID) {
    if (savingEgress) return;
    const candidates = egressData.nodes.filter(n => n.available && (mode === "auto" || n.id === proxyID));
    if (mode === "stop" && !window.confirm(`仅关闭本实例「${site.station_name}」的线路探测？所有分组和模型将锁定在 ${currentName(site)}。当前合格备用 ${site.backup_count || 0} 条，关闭后不自动切换或恢复，锁定组合失效将阻断本站转发。`)) return;
    if (mode === "auto" && !window.confirm(`为「${site.station_name}」所有分组开启探测？开启后立即通过直连和所有可用代理（含以后新增节点）执行首轮筛选，之后每 ${site.budget?.minutes || 5} 分钟刷新，再用分组凭据读取模型目录。不会生成模型请求。请仅使用可信代理。`)) return;
    if (candidates.length && !proxyUI.confirmRisk(candidates)) return;
    savingEgress = true;
    egressRead++;
    renderEgress();
    try {
      egressData = await request(egressPath, {station_id: site.station_id, mode,
        proxy_node_id: mode === "fixed" ? proxyID : "", config_version: site.config_version});
      setMessage(egressMessage, `${site.station_name} 的共享出口已更新。`);
    } catch (error) {
      setMessage(egressMessage, error.message, true);
    } finally {
      savingEgress = false;
      renderEgress();
    }
  }

  async function readEgress() {
    if (savingEgress || currentPage !== "models") return;
    const version = ++egressRead;
    try {
      const data = await request(egressPath);
      if (version !== egressRead || currentPage !== "models") return;
      if (JSON.stringify(data) !== JSON.stringify(egressData)) {
        egressData = data;
        renderEgress();
      }
    } catch (error) {
      if (version === egressRead) setMessage(egressMessage, `读取出口失败：${error.message}`, true);
    }
  }
  byId("egress-refresh").addEventListener("click", () => void readEgress());
  window.setInterval(() => {
    if (!document.hidden && egressData?.sites.some(s => s.mode === "auto")) void readEgress();
    if (!document.hidden && currentPage === "models" && !routeDialog.open &&
        [...routeDetails.values()].some(channel => Date.parse(channel.override_until) <= Date.now() || Date.parse(channel.fingerprint_override_until) <= Date.now())) {
      void readRelaySettings();
    }
  }, 5000);

  function strictPauses() {
    return [...routeQuality.values()].filter(route => route.strict_paused).map(route => route.model);
  }

  function qualityPreview() {
    const affected = strictPauses();
    return affected.length ? `严格模式可能暂停：${affected.join("、")}。` : "当前没有因严格模式暂停的模型。";
  }

  function showQualityPolicy() {
    byId("route-quality").hidden = !qualitySettings;
    if (!qualitySettings) return;
    const hints = {
      strict: "优先过关且无生效避让的渠道，其次是无生效避让的未评审历史渠道，最后使用全部限制均已放行的渠道；否则暂停。",
      prefer_pass: "指纹开启且有可用渠道避让时，先按严格模式选择，再按单项、双重异常兜底；其他情况人工过关优先，无过关则按原顺序。",
      notify_only: "仅提醒，未改变选路。按原顺序使用技术可用渠道。",
    };
    byId("route-quality-hint").textContent = `指纹避让：${qualitySettings.fingerprint_enabled ? "开启" : "关闭"}。${hints[qualityPolicy.value]}仅影响新请求。`;
    const upgrade = qualitySettings.needs_confirmation;
    const preview = upgrade || (qualityPolicy.value === "strict" && qualitySettings.policy !== "strict");
    setMessage(byId("route-quality-preview"), preview ?
      (upgrade ? "升级后保留仅提醒，不会自动切换。请选择并保存策略。" : "") + qualityPreview() : "", true);
  }

  function applyRouteOverview(result) {
    const routes = Array.isArray(result?.routes) ? result.routes : [];
    routeDetails = new Map(routes.flatMap(route =>
      (route.channels || []).map(channel => [`${route.model}:${channel.group_id}`, channel])));
    routeQuality = new Map(routes.map(route => [route.model, route]));
    qualitySettings = result?.quality;
    if (qualitySettings) qualityPolicy.value = qualitySettings.policy;
    showQualityPolicy();
  }

  qualityPolicy.addEventListener("change", () => {
    showQualityPolicy();
    updateRelayControls();
  });
  qualitySave.addEventListener("click", () => {
    const policy = qualityPolicy.value;
    if (policy === "strict" && !window.confirm(`${qualityPreview()}确认对所有新请求启用严格模式？`)) return;
    void runRelayAction(async () => {
      const confirmed_pauses = policy === "strict" && qualitySettings.policy !== policy ? strictPauses() : [];
      await request("/api/codex/quality", { policy, confirmed_pauses });
      applyRouteOverview(await request(routesPath));
      renderRoutes();
      setMessage(relayMessage, "质量策略已保存，所有入口的新请求已生效。");
    });
  });

  const overrideMinutes = [15, 30, 60, 120];

  function renderQualityOverride(parent, model, channel, buttons) {
    const scopes = [
      ["manual", "人工评审", channel.judgment === "fail", channel.override_until],
      ["fingerprint", "指纹避让", channel.fingerprint_avoiding && qualitySettings?.fingerprint_enabled, channel.fingerprint_override_until],
    ];
    const active = scopes.filter(([, , , until]) => until);
    const options = scopes.filter(([, , applies, until]) => applies && !until && channel.status === "available" && qualitySettings?.policy !== "notify_only");
    if (!active.length && !options.length) return;
    const label = `${channel.station_name} / ${channel.group_name} / ${model}`;
    const controls = element("div", "route-override");
    const submit = (ending, grant = {}) => void runRelayAction(async () => {
      const target = { station_id: channel.station_id, group_id: channel.group_id, model, ...grant };
      await request("/api/codex/quality/override", target, { method: ending ? "DELETE" : "POST" });
      applyRouteOverview(await request(routesPath));
      renderRoutes();
      setMessage(relayMessage, `${label} 已${ending ? "结束临时放行" : "临时放行"}，仅影响新请求。`);
    });
    if (active.length) {
      for (const [, name, , until] of active) controls.append(element("small", "", `${name}放行至 ${clock(Date.parse(until))}`));
      const end = routeButton("提前结束", label, () => submit(true));
      buttons.push(end);
      controls.append(end);
    }
    if (options.length) {
      const checks = options.map(([key, name]) => {
        const option = element("label");
        const check = element("input");
        check.type = "checkbox";
        check.checked = false;
        check.setAttribute("aria-label", `放行${name} ${label}`);
        option.append(check, element("span", "", name));
        controls.append(option);
        buttons.push(check);
        return { key, name, check };
      });
      const duration = element("select");
      duration.setAttribute("aria-label", `放行时长 ${label}`);
      duration.append(...overrideMinutes.map(minutes => new Option(`${minutes} 分钟`, String(minutes))));
      duration.value = "30";
      const action = routeButton("临时放行", label, () => {
        if (!overrideMinutes.some(minutes => String(minutes) === duration.value)) {
          setMessage(relayMessage, "请选择有效的临时放行时长。", true);
          return;
        }
        const selected = checks.filter(({ check }) => check.checked);
        if (!selected.length) {
          setMessage(relayMessage, "请勾选要放行的限制。", true);
          return;
        }
        const grant = { minutes: Number(duration.value), manual: false, fingerprint: false };
        for (const { key } of selected) grant[key] = true;
        if (!window.confirm(`临时放行「${label}」的${selected.map(s => s.name).join("、")}限制 ${grant.minutes} 分钟？未勾选的限制仍生效，不改变结论、技术限制和恢复计划。`)) return;
        submit(false, grant);
      });
      buttons.push(duration, action);
      controls.append(duration, action);
    }
    parent.append(controls);
  }

  function renderRecovery(parent, model, channel, buttons, multiple) {
    const plan = channel.recovery;
    if (!plan) return;
    const labels = { waiting: "等待复测", running: "恢复检测中", review: "等待人工评审", backoff: "技术退避", exhausted: "恢复额度耗尽" };
    const controls = element("div", "route-override");
    const due = plan.due_ms ? ` · 最早 ${clock(plan.due_ms)}` : "";
    controls.append(element("small", "", `${labels[plan.state]}${due} · 剩余 ${plan.remaining}/3`));
    const target = { station_id: channel.station_id, group_id: channel.group_id, model };
    const label = `${channel.station_name} / ${channel.group_name} / ${model}`;
    if (multiple && channel.group?.models.includes(model)) {
      const manual = routeButton("复测此渠道", label, trigger => openWorkspaceDetection(target, trigger, "模型与接入"));
      buttons.push(manual);
      controls.append(manual);
    }
    if (plan.state === "exhausted") {
      const restart = routeButton("重启恢复计划", label, () => {
        if (!window.confirm(`为「${label}」重启恢复计划？30 分钟后可自动复测，重新获得 3 个任务额度。含重试最多 33 次额外请求，可能收费。`)) return;
        void runRelayAction(async () => {
          await request("/api/codex/quality/recovery/restart", { ...target, confirm: true });
          applyRouteOverview(await request(routesPath));
          renderRoutes();
          setMessage(relayMessage, `${label} 已重启恢复计划。`);
        });
      });
      buttons.push(restart);
      controls.append(restart);
    }
    parent.append(controls);
  }

  function renderRoutes() {
    const groups = new Map(settings.groups.map(group => [group.id, group]));
    const known = new Map(stations.flatMap(station => stationGroups(station)
      .filter(group => !group.legacy)
      .map(group => [group.id, { ...group, station: station.name, station_id: station.id }])));
    const routeMap = { ...settings.routes, ...(settings.route_channels || {}) };
    const names = Object.keys(routeMap).sort(compareModels);
    const savedModels = [];
    routeRows.clear();
    egressRows.length = 0;
    models.replaceChildren();
    for (const model of names) {
      const ids = Array.isArray(routeMap[model]) ? routeMap[model] : [routeMap[model]];
      const channels = ids.map(id => routeDetails.get(`${model}:${id}`) || { group_id: id })
        .map(channel => ({ ...channel, group: groups.get(channel.group_id), known: known.get(channel.group_id) }));
      const primary = channels[0];
      const group = primary?.group;
      const saved = group || primary?.known;
      const route = routeQuality.get(model);
      const selected = channels.find(channel => channel.group_id === route?.selected_group_id);
      const testChannel = channels.find(channel => channel.group?.models.includes(model) && channel.status === "available") ||
        channels.find(channel => channel.group?.models.includes(model));
      const available = testChannel && route?.quality_status !== "unavailable";
      const judgment = route?.quality_status;
      const pausedByFingerprint = qualitySettings?.fingerprint_enabled && channels.some(channel =>
        channel.status === "available" && channel.fingerprint_avoiding && !channel.fingerprint_override_until);
      const [label, tone] = judgment === "paused" ? [pausedByFingerprint ? "质量暂停" : "无过关渠道", "warn"] :
        judgment === "override" ? ["临时放行中", "warn"] :
        judgment === "fallback_single" ? ["单项异常兜底", "warn"] :
        judgment === "fallback_double" ? ["双重异常兜底", "warn"] :
        !available ? ["不可用", "warn"] : judgment === "pass" ? ["可用", "good"] :
        judgment === "fail" ? ["复测不过关", "warn"] : ["未评审", "pending"];
      const tr = element("tr");
      if (model === targetModel) {
        tr.setAttribute("aria-current", "true");
        tr.tabIndex = -1;
      }
      const status = element("td");
      status.append(element("span", "route-tag " + tone, label));
      if (judgment === "paused") status.append(element("small", "", "已暂停，请复测、修改路由或临时放行"));
      else if (judgment === "override") status.append(element("small", "", "质量限制已放行，应急转发中"));
      else if (available && judgment !== "pass") status.append(element("small", "", "仍在转发，请复测"));
      if (selected && selected !== primary) status.append(element("small", "", `当前使用渠道 ${selected.position}`));
      const actions = element("div", "route-actions");
      const edit = routeButton("修改", model, () => editRoute(model));
      const remove = routeButton("删除", model, () => confirmRemoval(model));
      const buttons = [edit];
      let retest;
      if (testChannel) {
        if (available) savedModels.push(model);
        retest = routeButton("复测", model, trigger => {
          const target = { station_id: testChannel.group.station_id, group_id: testChannel.group_id, model };
          openWorkspaceDetection(target, trigger, "模型与接入", () => {
            routeRows.get(model)?.retest?.focus({ preventScroll: true });
          });
        });
        buttons.push(retest);
      }
      buttons.push(remove);
      actions.append(...buttons);
      const cell = element("td");
      const outlet = element("td", "eg-outlet", "—");
      egressRows.push({id: saved?.station_id, model, tr, cell: outlet});
      const routeCell = element("td", "", primary?.group?.name || primary?.known?.name || `分组 #${primary?.group_id || "—"}`);
      const channelDetails = element("div", "route-channel-details");
      channels.forEach((channel, index) => {
        const item = element("div", "route-channel-line");
        const name = channel.group?.name || channel.known?.name || `分组 #${channel.group_id}`;
        const station = channel.station_name || channel.group?.station || channel.known?.station || "—";
        const label = `${station} / ${name} / ${model}`;
        const target = { station_id: channel.station_id, group_id: channel.group_id, model };
        const title = element("div");
        title.append(element("b", "route-channel-position", `${index + 1}. ${station} / ${name}`));
        if (channel.status === "frozen") {
          const until = channel.frozen_until ? `，恢复 ${clock(Date.parse(channel.frozen_until))}` : "";
          title.append(element("small", "route-channel-frozen", `临时冻结${channel.freeze_reason ? ` · ${routeFailureLabels[channel.freeze_reason] || channel.freeze_reason}` : ""}${until}`));
        } else if (channel.status !== "available") {
          title.append(element("small", "route-channel-frozen", channel.status === "egress_unavailable" ? "出口不可用" : "不可用"));
        }
        const review = channel.judgment === "pass" ? "过关" : channel.judgment === "fail" ? "不过关" : "未评审";
        const manual = element("div", channel.judgment === "fail" ? "route-channel-frozen" : "", `人工：${review}`);
        const fp = channel.fingerprint_status || (channel.fingerprint_avoiding ? "避让中" : "无避让记录");
        const disabled = channel.fingerprint_avoiding && !qualitySettings?.fingerprint_enabled;
        const fingerprint = element("div", channel.fingerprint_avoiding ? "route-channel-frozen" : "", `指纹：${fp}${disabled ? "（开关已关，不生效）" : ""}`);
        const impact = element("div", "", channel.impact || "—");
        const evidence = element("div", "route-channel-actions");
        if (channel.station_id) {
          const work = routeButton("作品与复测", label, trigger => openWorkspaceDetection(target, trigger, "模型与接入"));
          const run = channel.fingerprint_run_id || channel.fingerprint_last_run_id;
          const history = routeButton(run ? `指纹证据 #${run}` : "指纹历史", label, () => openWorkspaceFingerprint({
            history: { group_id: channel.group_id, model, ...(run ? { before_id: run + 1 } : {}) },
          }));
          buttons.push(work, history);
          evidence.append(work, history);
          if (channel.status === "available") {
            const test = routeButton("指纹检测", label, () => openWorkspaceFingerprint({ target }));
            buttons.push(test);
            evidence.append(test);
          }
        }
        item.append(title, manual, fingerprint, impact, evidence);
        renderQualityOverride(item, model, channel, buttons);
        renderRecovery(item, model, channel, buttons, channels.length > 1);
        channelDetails.append(item);
      });
      const routeLabels = ["模型", "中转站", "分组", "状态", "站点出口", "操作"];
      const routeCells = [element("td", "mono", model), element("td", "", saved?.station || "—"),
        routeCell, status, outlet, cell];
      routeCells.forEach((routeCell, index) => routeCell.setAttribute("data-label", routeLabels[index]));
      cell.append(actions);
      if (route?.channels?.length) cell.append(channelDetails);
      tr.append(...routeCells);
      models.append(tr);
      routeRows.set(model, { tr, buttons, retest, channels: ids, label: channels.map(channel => `${channel.group?.station || channel.known?.station || "—"} / ${channel.group?.name || channel.known?.name || `分组 #${channel.group_id}`}`).join("，") });
    }
    renderEgress();
    byId("route-panel").hidden = false;
    byId("route-count").textContent = `${names.length} 条`;
    byId("route-table").hidden = byId("route-add").hidden = !names.length;
    byId("route-blank").hidden = byId("route-add-empty").hidden = Boolean(names.length);
    setMessage(modelStatus, targetModel && !routeRows.has(targetModel) ? `${targetModel} 当前没有配置路由。` : "");
    exampleModel = savedModels.includes(exampleModel) ? exampleModel : savedModels[0] || "";
    configModel.replaceChildren(...savedModels.map(name => new Option(name, name)));
    configModel.value = exampleModel;
    byId("codex-config-choice").hidden = savedModels.length < 2;
    renderConfigExample();
    updateRelayControls();
  }

  function compareModels(a, b) {
    return a.localeCompare(b, "en", { numeric: true });
  }

  function showRouteStep(step, title) {
    candidateRead?.abort();
    selectedGroup = null;
    byId("route-title").textContent = title;
    byId("route-model-step").hidden = step !== "model";
    byId("route-target-step").hidden = routeSave.hidden = step !== "target";
    byId("route-delete").hidden = byId("route-confirm").hidden = step !== "delete";
    byId("route-retry").hidden = true;
    routeSave.disabled = true;
    setMessage(routeFeedback);
    if (!routeDialog.open) routeDialog.showModal();
  }

  function chooseModel() {
    dialogModel = "";
    showRouteStep("model", "添加路由");
    modelSearch.value = "";
    const names = [...new Set(settings.groups.flatMap(group => group.models))]
      .filter(model => !Object.hasOwn(settings.routes, model)).sort(compareModels);
    modelSearch.hidden = !names.length;
    byId("route-stations").hidden = Boolean(names.length);
    byId("route-model-label").hidden = !names.length;
    byId("route-model-results").replaceChildren(...names.map(model => {
      const button = element("button", "button", model);
      button.type = "button";
      button.addEventListener("click", () => editRoute(model));
      return button;
    }));
    filterModels();
    (names.length ? modelSearch : byId("route-stations")).focus();
  }

  function filterModels() {
    const items = byId("route-model-results").children;
    const query = modelSearch.value.trim().toLowerCase();
    let found = false;
    for (const item of items) {
      item.hidden = !item.textContent.toLowerCase().includes(query);
      found ||= !item.hidden;
    }
    byId("route-model-empty").hidden = found;
    byId("route-model-note").textContent = items.length ? "没有符合条件的模型。" :
      settings.groups.some(group => group.models.length) ? "所有可用模型都已配置路由。" : "请先导入中转站及分组。";
  }

  function supportingGroups(model) {
    return settings.groups.filter(group => group.models.includes(model) && !group.relay_unavailable);
  }

  async function editRoute(model, { preserveSearch = false } = {}) {
    dialogModel = model;
    const current = routeRows.get(model);
    draftChannels = [...(current?.channels || (settings.route_channels?.[model] || [settings.routes[model]]).filter(Boolean))];
    originalChannels = [...draftChannels];
    showRouteStep("target", current ? "修改路由" : "添加路由");
    byId("route-target-model").textContent = model;
    byId("route-current").textContent = current ? "当前渠道　" + current.label : "";
    byId("route-reselect").hidden = Boolean(current);
    byId("route-change-note").hidden = !current;
    byId("route-results").hidden = byId("route-no-groups").hidden = true;
    if (!preserveSearch) routeSearch.value = "";
    candidates.replaceChildren();
    renderDraftChannels();
    setMessage(routeFeedback, "正在读取全部历史指标…");
    const controller = new AbortController();
    candidateRead = controller;
    try {
      const query = `period=all&model=${encodeURIComponent(model)}&passed_only=true`;
      const result = await request("/api/group-rankings?" + query, undefined, { signal: controller.signal });
      if (controller.signal.aborted || !routeDialog.open) return;
      // Preserve the server's estimated cost order, with missing estimates last.
      const supported = supportingGroups(model);
      const groups = new Map(supported.map(group => [group.id, group]));
      const choices = result.groups.filter(item => groups.get(item.group_id)?.station_id === item.station_id && !groups.get(item.group_id)?.relay_unavailable);
      for (const item of choices) candidates.append(candidateRow(item, groups.get(item.group_id)));
      setMessage(routeFeedback);
      byId("route-results").hidden = !choices.length;
      const other = choices.some(item => !draftChannels.includes(item.group_id));
      byId("route-no-groups").hidden = other;
      byId("route-empty-title").textContent = choices.length ? "暂无其他过关分组" : "暂无过关分组";
      byId("route-empty-note").textContent = supported.length ? "为这个模型生成检测作品，判定过关后即可选择分组。" :
        "当前没有支持此模型的可用分组，请先导入或更新中转站。";
      routeDetect.hidden = other;
      routeDetect.textContent = supported.length ? "去检测" : "前往中转站";
      filterChoices();
      (choices.length ? routeSearch : routeDetect).focus();
    } catch (error) {
      if (controller.signal.aborted) return;
      setMessage(routeFeedback, `读取分组失败。 ${error.message}`, true);
      byId("route-retry").hidden = false;
    }
  }

  function candidateRow(item, group) {
    const row = element("label", "route-choice");
    const radio = element("input");
    radio.type = "radio";
    radio.name = "route-target";
    radio.value = String(group.id);
    radio.disabled = draftChannels.includes(group.id);
    const label = `${group.station} / ${group.name}`;
    row.dataset.search = label.toLowerCase();
    const name = element("b", "", label);
    if (radio.disabled) name.append(element("small", "", "当前分组"));
    row.append(radio, name);
    const rate = value => Number.isFinite(value) ? rankingNumberFormat.format(value) + "×" : "—";
    const metrics = [
      ["计算倍率 · 80% 基准", rate(item.multiplier) + (item.ranking_cache_rate == null ? "" : ` · 缓存 ${formatRelayPercent(item.ranking_cache_rate)}`)],
      ["标称倍率", rate(item.declared_multiplier)],
      ["首字耗时", Number.isFinite(item.avg_first_byte_ms) ? rankingDurationFormat.format(item.avg_first_byte_ms / 1000) + " 秒" : "—"],
      ["输出速度", Number.isFinite(item.output_tps) ? item.output_tps.toFixed(1) + " Token/秒" : "—"],
      ["有效样本", item.multiplier == null ? rankingLabel(item) : `有效样本 ${item.estimated_count ?? 0} / ${item.total ?? 0} 笔`],
    ];
    for (const [caption, value] of metrics) {
      const span = element("span", "", value);
      span.dataset.caption = caption;
      row.append(span);
    }
    radio.addEventListener("change", () => {
      if (radio.checked && !radio.disabled && !row.hidden) {
        selectedGroup = group.id;
        routeAddChannel.disabled = false;
        routeSave.disabled = !channelsChanged() && !(draftChannels.length <= 1 && selectedGroup);
      }
    });
    return row;
  }

  function routeGroupLabel(groupID) {
    const detail = routeDetails.get(`${dialogModel}:${groupID}`);
    const group = settings.groups.find(item => item.id === groupID);
    if (group) return `${group.station_name || group.station || "站点"} / ${group.name}`;
    return detail ? `${detail.station_name || "站点"} / ${detail.group_name || `分组 #${groupID}`}` : `分组 #${groupID}`;
  }

  function renderDraftChannels() {
    routeDraftList.replaceChildren();
    draftChannels.forEach((groupID, index) => {
      const row = element("div", "route-draft-row");
      row.append(element("b", "route-channel-position", String(index + 1)), element("span", "", routeGroupLabel(groupID)));
      const moveUp = element("button", "button button-quiet button-small", "上移");
      const moveDown = element("button", "button button-quiet button-small", "下移");
      const remove = element("button", "button button-quiet button-small", "删除");
      moveUp.disabled = index === 0;
      moveDown.disabled = index === draftChannels.length - 1;
      moveUp.addEventListener("click", () => { [draftChannels[index - 1], draftChannels[index]] = [draftChannels[index], draftChannels[index - 1]]; renderDraftChannels(); });
      moveDown.addEventListener("click", () => { [draftChannels[index + 1], draftChannels[index]] = [draftChannels[index], draftChannels[index + 1]]; renderDraftChannels(); });
      remove.addEventListener("click", () => { draftChannels.splice(index, 1); renderDraftChannels(); });
      row.append(moveUp, moveDown, remove);
      routeDraftList.append(row);
    });
    routeSave.disabled = writing || (!channelsChanged() && !(draftChannels.length <= 1 && selectedGroup && !draftChannels.includes(selectedGroup)));
    routeAddChannel.disabled = writing || !selectedGroup || draftChannels.includes(selectedGroup);
  }

  function filterChoices() {
    const query = routeSearch.value.trim().toLowerCase();
    let found = false;
    for (const row of candidates.children) {
      row.hidden = !row.dataset.search.includes(query);
      found ||= !row.hidden;
      const radio = row.firstElementChild;
      if (row.hidden && radio.checked) {
        radio.checked = false;
        selectedGroup = null;
        routeAddChannel.disabled = true;
        routeSave.disabled = !channelsChanged();
      }
    }
    byId("route-no-match").hidden = found;
  }

  function channelsChanged() {
    return draftChannels.length !== originalChannels.length || draftChannels.some((id, index) => id !== originalChannels[index]);
  }

  function confirmRemoval(model) {
    dialogModel = model;
    byId("route-delete-model").textContent = model;
    byId("route-delete-group").textContent = routeRows.get(model).label;
    showRouteStep("delete", "删除路由");
    byId("route-cancel").focus();
  }

  function changeRoute(removing) {
    const model = dialogModel;
    if (!removing && !draftChannels.length && !selectedGroup) return;
    const saveChannels = !removing && selectedGroup && (draftChannels.length === 0 ||
      draftChannels.length === 1 && selectedGroup !== draftChannels[0]) ? [selectedGroup] : draftChannels;
    void runRelayAction(async () => {
      if (removing) {
        await request(routesPath, { model }, { method: "DELETE" });
        delete settings.routes[model];
        if (settings.route_channels) delete settings.route_channels[model];
        if (targetModel === model) targetModel = "";
        setMessage(relayMessage, `已删除 ${model} 的路由。`);
      } else {
        if (qualitySettings) {
          const { avoiding } = await request(routesPath, { model, channels: saveChannels, preview: true });
          if (avoiding?.length) {
            const affected = saveChannels.filter(id => avoiding.includes(id)).map(routeGroupLabel);
            if (!window.confirm(`${model} 的以下渠道存在指纹避让记录：${affected.join("、")}。保存不会解除避让，实际转发取决于开关和策略。继续保存？`)) return;
          }
        }
        const payload = saveChannels.length === 1 ? { model, group_id: saveChannels[0] } : { model, channels: saveChannels };
        await request(routesPath, payload);
        settings.routes[model] = saveChannels[0];
        settings.route_channels ||= {};
        settings.route_channels[model] = [...saveChannels];
        targetModel = exampleModel = model;
        if (!settings.key_id && !keyRevoked) accessPanel.open = true;
        setMessage(relayMessage, `已保存 ${model} 的路由。`);
      }
      routeDialog.close();
      if (qualitySettings) applyRouteOverview(await request(routesPath));
      renderRoutes();
      (routeRows.get(model)?.tr || byId("codex-relay-models-title")).focus();
    }, routeFeedback);
  }

  function goToStations() {
    routeDialog.close();
    showWorkspacePage("stations");
  }

  for (const id of ["route-add", "route-add-empty", "route-reselect"]) byId(id).addEventListener("click", chooseModel);
  for (const id of ["route-cancel", "route-close"]) byId(id).addEventListener("click", () => routeDialog.close());
  routeDialog.addEventListener("cancel", event => { if (writing) event.preventDefault(); });
  routeDialog.addEventListener("close", () => { if (!routeDialog.open) candidateRead?.abort(); });
  byId("route-stations").addEventListener("click", goToStations);
  byId("route-retry").addEventListener("click", () => editRoute(dialogModel));
  modelSearch.addEventListener("input", filterModels);
  routeSearch.addEventListener("input", filterChoices);
  routeSave.addEventListener("click", () => changeRoute(false));
  routeAddChannel.addEventListener("click", () => {
    if (!selectedGroup || draftChannels.includes(selectedGroup)) return;
    draftChannels.push(selectedGroup);
    selectedGroup = null;
    for (const row of candidates.children) row.firstElementChild.checked = false;
    renderDraftChannels();
    updateRelayControls();
  });
  byId("route-confirm").addEventListener("click", () => changeRoute(true));
  routeDetect.addEventListener("click", () => {
    const model = dialogModel;
    routeDialog.close();
    openWorkspaceGroupSelection(model, routeDetect, "模型与接入", () => editRoute(model, { preserveSearch: true }));
  });

  function renderConfigExample() {
    byId("codex-config-example").textContent = [
      "model = " + JSON.stringify(exampleModel || "填写已保存路由的模型名"),
      'model_provider = "relaygauge"',
      "",
      "[model_providers.relaygauge]",
      'name = "RelayGauge"',
      "base_url = " + JSON.stringify(baseURL.value),
      "model_catalog_url = " + JSON.stringify(baseURL.value + "/models"),
      'env_key = "RELAYGAUGE_API_KEY"',
      'wire_api = "responses"',
      "supports_websockets = false",
    ].join("\n");
  }

  refreshCodexRelayView = (stationsChanged) => {
    if (settings && (stationsChanged || (currentPage === "models" && qualitySettings)) && !reading && !writing) {
      void readRelaySettings();
    }
    if (settings && currentPage === "models" && !reading) renderRoutes();
    updateOverview();
  };

  async function readRelaySettings() {
    if (reading || writing) return;
    reading = true;
    settingsError = "";
    updateRelayControls();
    relayRetry.hidden = true;
    setMessage(relayMessage, "正在读取模型分组…");
    try {
      const result = await request("/api/codex/relay-settings");
      if (typeof result?.key_id !== "string" || !Array.isArray(result.groups) ||
          !result.routes || typeof result.routes !== "object" || Array.isArray(result.routes) ||
          Object.values(result.routes).some((id) => !Number.isInteger(id) || id <= 0)) {
        throw new Error("工作台返回的模型路由无法识别。");
      }
      const routeResult = currentPage === "models" && result.route_channels ? await request(routesPath) : null;
      applyRouteOverview(routeResult);
      if (settings?.key_id !== result.key_id || !result.key_viewable) showKey();
      settings = result;
      setMessage(relayMessage);
      if (currentPage === "models") {
        renderRoutes();
        if (routeDialog.open) {
          if (!dialogModel) chooseModel();
          else if (!routeSave.hidden) void editRoute(dialogModel);
          else routeDialog.close();
        }
        const target = routeRows.get(targetModel)?.tr;
        if (target && !routeDialog.open) {
          target.focus({ preventScroll: true });
          target.scrollIntoView({ block: "nearest" });
        }
      }
    } catch (error) {
      if (routeDialog.open) routeDialog.close();
      settings = null;
      showKey();
      settingsError = error.message;
      models.replaceChildren();
      routeRows.clear();
      byId("route-panel").hidden = true;
      modelStatus.textContent = "";
      byId("codex-config-choice").hidden = true;
      byId("codex-config-example").textContent = "";
      relayRetry.hidden = false;
      setMessage(relayMessage, `读取中转配置失败。 ${error.message}`, true);
    } finally {
      reading = false;
      updateRelayControls();
      updateOverview();
    }
  }

  function applyCollapsedSidebar(collapsed) {
    shell.dataset.sidebarCollapsed = String(collapsed);
    desktopToggle.setAttribute("aria-expanded", String(!collapsed));
    desktopToggle.setAttribute("aria-label", collapsed ? "展开侧栏" : "收起侧栏");
  }

  function setDrawer(open) {
    drawerOpen = open;
    workspaceContent.inert = open;
    sidebar.inert = mobileLayout.matches && !open;
    mobileToggle.setAttribute("aria-expanded", String(open));
    if (open) {
      shell.dataset.drawerOpen = "";
      sidebar.setAttribute("role", "dialog");
      sidebar.setAttribute("aria-modal", "true");
      sidebar.setAttribute("aria-label", "工作台菜单");
      drawerClose.focus();
    } else {
      delete shell.dataset.drawerOpen;
      sidebar.removeAttribute("role");
      sidebar.removeAttribute("aria-modal");
      sidebar.removeAttribute("aria-label");
      adminMenu.open = false;
    }
  }

  function dismissDrawer() {
    setDrawer(false);
    mobileToggle.focus();
  }

  let initiallyCollapsed = false;
  try {
    initiallyCollapsed = window.localStorage.getItem(sidebarPreference) === "true";
  } catch {
    // The current view can still be collapsed when browser storage is unavailable.
  }
  applyCollapsedSidebar(initiallyCollapsed);
  desktopToggle.addEventListener("click", () => {
    const collapsed = shell.dataset.sidebarCollapsed !== "true";
    shell.dataset.sidebarTransition = "";
    applyCollapsedSidebar(collapsed);
    try {
      window.localStorage.setItem(sidebarPreference, String(collapsed));
    } catch {
      // The current view already reflects the selected layout.
    }
  });

  setDrawer(false);
  mobileToggle.addEventListener("click", () => {
    if (mobileLayout.matches) setDrawer(true);
  });
  drawerClose.addEventListener("click", dismissDrawer);
  byId("sidebar-backdrop").addEventListener("click", dismissDrawer);
  document.addEventListener("focusin", (event) => { lastFocus = event.target; });
  mobileLayout.addEventListener("change", () => {
    const active = document.activeElement === document.body ? lastFocus : document.activeElement;
    setDrawer(false);
    if (mobileLayout.matches && sidebar.contains(active)) mobileToggle.focus();
    if (!mobileLayout.matches && (active === drawerClose || active === mobileToggle)) desktopToggle.focus();
    if (!mobileLayout.matches && (active === openPassword || active === logout)) adminToggle.focus();
  });

  document.addEventListener("click", (event) => {
    if (adminMenu.open && !adminMenu.contains(event.target)) adminMenu.open = false;
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && drawerOpen) {
      event.preventDefault();
      dismissDrawer();
    } else if (event.key === "Escape" && adminMenu.open && !document.querySelector("dialog[open]")) {
      event.preventDefault();
      adminMenu.open = false;
      adminToggle.focus();
    } else if (event.key === "Tab" && drawerOpen) {
      const navControls = Array.from(navigation.values());
      const lastControl = navControls[navControls.length - 1] || desktopToggle;
      if (event.shiftKey && document.activeElement === drawerClose) {
        event.preventDefault();
        lastControl.focus();
      } else if (!event.shiftKey && document.activeElement === lastControl) {
        event.preventDefault();
        drawerClose.focus();
      }
    }
  });

  openPassword.addEventListener("click", () => {
    if (drawerOpen) dismissDrawer();
    else if (adminMenu.open) {
      adminMenu.open = false;
      adminToggle.focus();
    }
    setMessage(passwordMessage);
    passwordDialog.showModal();
  });
  logout.addEventListener("click", () => { adminMenu.open = false; });
  byId("workspace-password-close").addEventListener("click", () => passwordDialog.close());
  passwordDialog.addEventListener("close", () => passwordForm.reset());
  passwordForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    const submit = passwordForm.querySelector('button[type="submit"]');
    submit.disabled = true;
    setMessage(passwordMessage);
    try {
      await request("/api/workspace/password", {
        current_password: byId("workspace-current-password").value,
        new_password: byId("workspace-new-password").value,
      });
      passwordForm.reset();
      setMessage(passwordMessage, "已更新访问密码。两个入口的新登录使用新密码。");
    } catch (error) {
      setMessage(passwordMessage, error.message, true);
    } finally {
      submit.disabled = false;
    }
  });

  for (const [page, link] of navigation) {
    link.addEventListener("click", () => {
      const wasOpen = drawerOpen;
      if (wasOpen) setDrawer(false);
      if (detectionResume) {
        restoreGroupView(groupViewOrigin);
        groupViewOrigin = undefined;
        detectionResume = undefined;
        byId("detection-back").hidden = true;
      }
      if (!showWorkspacePage(page, { refreshRankings: page === "groups" }) && wasOpen) mobileToggle.focus();
    });
  }
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible") {
      overview.pageVisibilityChanged(false);
      showKey();
      return;
    }
    if (currentPage === "overview") {
      overview.pageVisibilityChanged(true);
      void readRelaySettings();
    } else if (currentPage === "models") {
      void readEgress();
      if (qualitySettings && !routeDialog.open) void readRelaySettings();
    } else if (currentPage === "requests" || overviewSubpages.has(currentPage)) {
      overview.pageVisibilityChanged(true);
    }
  });
  returnButton.addEventListener("click", () => returnToRequest?.());
  byId("detection-back").addEventListener("click", () => {
    const resume = detectionResume;
    if (!resume) return;
    detectionResume = undefined;
    byId("detection-back").hidden = true;
    resume();
  });
  byId("browser-relay-models").addEventListener("click", () => {
    window.relaygaugeCloseRelayImportPanel?.();
    showWorkspacePage("models", { step: "route" });
  });
  relayRetry.addEventListener("click", () => void readRelaySettings());
  configModel.addEventListener("change", () => {
    exampleModel = configModel.value;
    renderConfigExample();
  });
  accessPanel.addEventListener("toggle", () => {
    if (!accessPanel.open) showKey();
  });
  window.addEventListener("pagehide", () => showKey());
  function loadClientKey(path) {
    void runRelayAction(async () => {
      showKey();
      const version = keyViewVersion;
      const result = await request(path, path.endsWith("/issue") ? { expected: settings.key_id } : {});
      settings.key_id = result.key_id;
      settings.key_viewable = true;
      keyRevoked = false;
      if (version === keyViewVersion && currentPage === "models" && accessPanel.open && !document.hidden) {
        showKey(result.client_key);
      }
    });
  }
  keyToggle.addEventListener("click", () => {
    if (newKey.hidden) loadClientKey("/api/codex/key/reveal");
    else showKey();
  });
  issue.addEventListener("click", () => {
    if (settings.key_id && !window.confirm("轮换仅在本节点立即生效。其他节点可能继续接受旧 Key，请逐节点同步。继续轮换？")) return;
    loadClientKey("/api/codex/key/issue");
  });
  revoke.addEventListener("click", () => {
    if (!window.confirm("撤销仅在本节点立即生效。其他节点的撤权延迟没有固定上限，请逐节点同步。继续撤销？")) return;
    void runRelayAction(async () => {
      await request("/api/codex/key/revoke", { expected: settings.key_id });
      showKey();
      settings.key_id = "";
      settings.key_viewable = false;
      keyRevoked = true;
      setMessage(relayMessage, "已撤销客户端 Key。");
    });
  });
  function copyField(button, input, label) {
    byId(button).addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(input.value ?? input.textContent);
        setMessage(relayMessage, `已复制${label}。`);
      } catch {
        if (input.select) input.select();
        else window.getSelection().selectAllChildren(input);
        setMessage(relayMessage, `请复制已选中的${label}。`);
      }
    });
  }
  byId("route-endpoints").addEventListener("click", () => {
    byId("route-endpoint-url").value = baseURL.value;
    byId("route-endpoint-dialog").showModal();
  });
  const autoEditor = byId("auto-pelican-editor");
  const autoSaved = byId("auto-pelican-saved");
  const autoReset = byId("auto-pelican-reset");
  const timeoutSave = byId("pelican-timeout-save");
  const timeoutMessage = byId("pelican-timeout-message");
  const totalTimeout = byId("detection-total-timeout");
  const idleTimeout = byId("detection-idle-timeout");
  const pelicanNumbers = {
    auto_pelican_validity_minutes: byId("auto-pelican-validity"),
    auto_pelican_cooldown_minutes: byId("auto-pelican-cooldown"),
    auto_pelican_request_threshold: byId("auto-pelican-request-threshold"),
    auto_pelican_retry_count: byId("auto-pelican-retry-count"),
  };
  const pelicanSwitches = {
    auto_pelican_enabled: byId("auto-pelican-enabled"),
    auto_pelican_pass_slowdown: byId("auto-pelican-pass-slowdown"),
    auto_pelican_pending_limit: byId("auto-pelican-pending-limit"),
    auto_pelican_recovery_enabled: byId("auto-pelican-recovery-enabled"),
  };
  const pelicanFields = { ...pelicanNumbers, ...pelicanSwitches };
  const workspacePath = "/api/workspace-settings";
  let detectionSettingsOpener, detectionRead, savedWorkspace, savingWorkspace;

  function pelicanChanges() {
    const changes = {};
    for (const [key, field] of Object.entries(pelicanFields)) {
      const value = key in pelicanSwitches ? field.checked : Number(field.value);
      if (value !== savedWorkspace[key]) changes[key] = value;
    }
    return changes;
  }

  function previewPelican() {
    if (!savedWorkspace) return;
    pelicanFields.auto_pelican_cooldown_minutes.max = pelicanFields.auto_pelican_validity_minutes.value;
    const incomplete = Object.values(pelicanNumbers).some(field => field.value === "");
    const dirty = incomplete || Object.keys(pelicanChanges()).length > 0;
    autoSaved.textContent = (savedWorkspace.auto_pelican_enabled ? "已开启" : "已关闭") + (dirty ? " · 有未保存修改" : "");
    autoReset.disabled = !dirty;
    pelicanSave.disabled = incomplete || !dirty;
    const retries = pelicanNumbers.auto_pelican_retry_count.value;
    const limit = retries && Number.isInteger(Number(retries)) && retries >= 0 && retries <= 10 ?
      `每个任务最多 ${Number(retries) + 1} 次额外请求（含重试）。` : "重试次数须为 0～10 的整数。";
    byId("auto-pelican-cost").textContent = limit + "即使业务失败也可能计费，恢复检测可在无流量时运行。";
    setMessage(pelicanMessage);
  }

  function resetPelican() {
    for (const [key, field] of Object.entries(pelicanFields)) {
      if (key in pelicanSwitches) field.checked = savedWorkspace[key];
      else field.value = String(savedWorkspace[key]);
    }
    previewPelican();
  }

  function timeoutDraft() {
    return { total_timeout_ms: Math.round(Number(totalTimeout.value) * 60000), idle_timeout_ms: Math.round(Number(idleTimeout.value) * 1000) };
  }

  function sameTimeouts(a, b) {
    return a?.total_timeout_ms === b.total_timeout_ms && a.idle_timeout_ms === b.idle_timeout_ms;
  }

  function previewTimeouts() {
    if (!savedWorkspace || savingWorkspace) return;
    timeoutSave.disabled = sameTimeouts(timeoutDraft(), savedWorkspace.detection_timeouts);
    setMessage(timeoutMessage);
  }

  function showWorkspaceSettings(settings) {
    if (typeof settings?.proxy_url !== "string" || !Number.isSafeInteger(settings.detection_timeouts?.total_timeout_ms) ||
        !Number.isSafeInteger(settings.detection_timeouts.idle_timeout_ms) ||
        Object.keys(pelicanNumbers).some(key => !Number.isSafeInteger(settings[key])) ||
        Object.keys(pelicanSwitches).some(key => typeof settings[key] !== "boolean")) {
      throw new Error("鹈鹕设置不完整。");
    }
    savedWorkspace = settings;
    byId("workspace-node-identity").textContent = `${settings.node_name} · 节点 ID ${settings.node_id_short}`;
    totalTimeout.value = settings.detection_timeouts.total_timeout_ms / 60000;
    idleTimeout.value = settings.detection_timeouts.idle_timeout_ms / 1000;
    resetPelican();
    autoEditor.hidden = autoEditor.disabled = totalTimeout.disabled = idleTimeout.disabled = false;
    timeoutSave.disabled = true;
    byId("pelican-timeouts").hidden = false;
  }

  async function openDetectionSettings(event) {
    detectionSettingsOpener = event.currentTarget;
    adminMenu.open = false;
    detectionRead?.abort();
    const { signal } = detectionRead = new AbortController();
    fingerprints ??= createModelFingerprint();
    void fingerprints.openSettings(signal);
    savedWorkspace = null;
    autoSaved.textContent = "读取中…";
    autoEditor.hidden = true;
    byId("auto-pelican-advanced").open = false;
    byId("pelican-timeouts").open = false;
    byId("pelican-timeouts").hidden = true;
    setMessage(timeoutMessage);
    setMessage(pelicanMessage);
    pelicanSave.disabled = true;
    detectionSettingsDialog.showModal();
    byId(detectionSettingsOpener === detectionSettingsOpen ? "auto-pelican-title" : "fp-settings-title").focus();
    try {
      if (savingWorkspace) await savingWorkspace.catch(() => {});
      if (signal.aborted) return;
      const settings = await request(workspacePath, undefined, { method: "GET", signal });
      if (!signal.aborted) showWorkspaceSettings(settings);
    } catch (error) {
      if (signal.aborted) return;
      autoSaved.textContent = "读取失败";
      setMessage(pelicanMessage, `${error.message} 请重新打开设置。`, true);
    }
  }

  async function updateWorkspace(expected, changes, timeouts, signal) {
    // This API has no revision and requires both timeouts and the rollback snapshot even for a toggle.
    const current = await request(workspacePath, undefined, { method: "GET", signal });
    const matches = (settings, auto, limits) => settings?.node_id_short === expected.node_id_short &&
      settings.proxy_url === expected.proxy_url && sameTimeouts(settings.detection_timeouts, limits) &&
      Object.keys(pelicanFields).every(key => settings[key] === auto[key]);
    if (!matches(current, expected, expected.detection_timeouts)) throw new Error("鹈鹕设置已变化。");
    if (signal.aborted || !detectionSettingsDialog.open) return;
    const body = { ...changes, proxy_url: current.proxy_url, ...timeouts };
    if (Object.keys(changes).length) {
      body.expected_auto_pelican = Object.fromEntries(Object.keys(pelicanFields).map(key => [key, expected[key]]));
    }
    const saved = await request(workspacePath, body);
    if (!matches(saved, { ...expected, ...changes }, timeouts)) throw new Error("鹈鹕设置已变化。");
    return saved;
  }

  async function saveWorkspaceSettings(event) {
    event.preventDefault();
    if (!savedWorkspace || savingWorkspace) return;
    const pelican = event.currentTarget === pelicanForm;
    const changes = pelican ? pelicanChanges() : {};
    if (pelican && !Object.keys(changes).length) return;
    const { signal } = detectionRead;
    const feedback = pelican ? pelicanMessage : timeoutMessage;
    const timeouts = pelican ? savedWorkspace.detection_timeouts : timeoutDraft();
    if (!pelican && sameTimeouts(timeouts, savedWorkspace.detection_timeouts)) return;
    autoEditor.disabled = totalTimeout.disabled = idleTimeout.disabled = timeoutSave.disabled = true;
    setMessage(feedback, "保存中…");
    try {
      savingWorkspace = updateWorkspace(savedWorkspace, changes, timeouts, signal);
      const saved = await savingWorkspace;
      if (signal.aborted || !detectionSettingsDialog.open) return;
      savedWorkspace = saved;
      if (pelican) resetPelican();
      setMessage(feedback, pelican ? "鹈鹕设置已保存。" : "生成时限已保存。仅影响新任务。");
    } catch (error) {
      if (signal.aborted) return;
      savedWorkspace = null;
      autoSaved.textContent = "保存未确认";
      pelicanSave.disabled = true;
      setMessage(feedback, `保存未确认：${error.message} 请重新打开设置核对。`, true);
    } finally {
      savingWorkspace = null;
      if (!signal.aborted) {
        autoEditor.disabled = totalTimeout.disabled = idleTimeout.disabled = !savedWorkspace;
        timeoutSave.disabled = !savedWorkspace || sameTimeouts(timeoutDraft(), savedWorkspace.detection_timeouts);
      }
    }
  }

  byId("fp-settings").addEventListener("click", openDetectionSettings);
  detectionSettingsOpen.addEventListener("click", openDetectionSettings);
  byId("detection-timeout-close").addEventListener("click", () => detectionSettingsDialog.close());
  detectionSettingsDialog.addEventListener("close", () => {
    if (detectionSettingsDialog.open) return;
    detectionRead.abort();
    detectionSettingsOpener?.focus();
  });
  for (const field of Object.values(pelicanFields)) {
    field.addEventListener("input", previewPelican);
    field.addEventListener("change", previewPelican);
  }
  for (const field of [totalTimeout, idleTimeout]) field.addEventListener("input", previewTimeouts);
  autoReset.addEventListener("click", resetPelican);
  pelicanForm.addEventListener("submit", saveWorkspaceSettings);
  byId("pelican-timeout-form").addEventListener("submit", saveWorkspaceSettings);
  byId("route-endpoint-close").addEventListener("click", () => byId("route-endpoint-dialog").close());
  copyField("codex-config-copy", byId("codex-config-example"), "Codex 配置");
  copyField("codex-key-copy", keyValue, "客户端 Key");
  copyField("codex-base-copy", baseURL, "接入地址");
  showKey();
  byId("workspace-nav").hidden = false;
  const batch = /^#fingerprint=([a-f\d]{8}-(?:[a-f\d]{4}-){3}[a-f\d]{12})$/i.exec(window.location.hash);
  if (batch) openWorkspaceFingerprint({ history: { batch_id: batch[1] } });
  else showWorkspacePage("overview");
}
