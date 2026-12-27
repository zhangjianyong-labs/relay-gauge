"use strict";

function fingerprintRunStatus(status) {
  return { queued: "排队中", running: "采样中", success: "已完成", cancelled: "已取消", error: "失败", timeout: "超时" }[status] || status;
}

// IDs and model spelling are part of the target. Names are display-only, including for deleted groups.
function createModelFingerprint() {
  const fp = name => byId("fp-" + name);
  const api = "/api/model-fingerprint/";
  const get = (path, signal) => request(path, undefined, { method: "GET", signal });
  const key = target => historyRowKey(target.station_id, target.group_id, target.model);
  const active = run => activeRunStatuses.has(run.status);
  const failed = run => ["error", "timeout"].includes(run.status) && !run.cancel_requested;
  const confirmDialog = fp("confirm");
  const selected = new Set();
  const choices = new Map();
  const groups = new Map();
  const names = new Map();
  const pickers = [];
  let library, candidates, retry, targets, pending, confirming, lastBatch;
  let busy = false;
  let hasDraft = false;
  let useDefault = true;
  let visit, presetRead, historyRead, historyTimer, historySnapshot, filter, management;
  const policyView = createFingerprintPolicyView({ fp, api, get, key, groupName, button, message, showHistory, historyPage, runSummary, renderRunDetail, appendScore, showManagement, openWork,
    renderLibrary, retest: target => open({ target }) });
  let cursors = [];

  function message(text = "", error = false) {
    fp("message").textContent = text;
    fp("message").hidden = !text;
    fp("message").classList.toggle("is-error", error);
  }

  function button(label, action, style = "text") {
    const node = element("button", `button button-small button-${style}`, label);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  function checkbox(label, checked, change) {
    const row = element("label", "fp-check");
    const input = element("input");
    input.type = "checkbox";
    input.checked = checked;
    input.addEventListener("change", () => change(input.checked));
    row.append(input, element("span", "", label));
    return row;
  }

  function groupName(target) {
    return names.get(historyGroupKey(target)) || `站点 #${target.station_id} · 分组 #${target.group_id}`;
  }

  function renderLibrary(pkg) {
    library = pkg;
    const models = pkg?.models || [];
    fp("library").textContent = pkg ? `内置特征库 ${pkg.version || "版本未知"} · ${pkg.enabled ? "就绪" : "未就绪或已停用"} · 节点 ${pkg.ready_nodes}/${pkg.required_nodes} · 收录 ${models.length} 个模型` : "内置特征库暂不可用，仍可查看历史";
    fp("version").textContent = pkg ? `${pkg.calibrated ? "支持库内概率" : "无适用校准"} · 摘要 ${pkg.digest || "未知"} · 随应用版本更新` : "";
    fp("catalog").replaceChildren(...models.map(model => element("span", "", model.id)));
  }

  function addModel(value = "") {
    const input = createModelPicker("请求模型");
    const row = element("div", "fp-model");
    input.model.value = value;
    enableModelPicker(input, model => {
      useDefault = false;
      input.model.value = model;
      updateSelection();
    });
    input.updateOptions(candidates);
    row.append(input.picker);
    if (pickers.length) row.append(button("移除", () => {
      pickers.splice(pickers.indexOf(input), 1);
      row.remove();
      updateSelection();
    }));
    fp("models").append(row);
    pickers.push(input);
    return input.model;
  }

  function modelValues() {
    return [...new Set(pickers.map(({ model }) => candidates.includes(model.value) ? model.value : model.value.trim()))];
  }

  function visibleGroups() {
    const text = fp("search").value.trim().toLowerCase();
    return [...groups.values()].filter(item => groupName(item).toLowerCase().includes(text));
  }

  function renderGroups() {
    const visible = visibleGroups();
    fp("groups").replaceChildren(...visible.map(group => {
      const id = historyGroupKey(group);
      return checkbox(groupName(group), selected.has(id), checked => {
        if (checked) selected.add(id);
        else selected.delete(id);
        updateSelection();
      });
    }));
    if (!visible.length) fp("groups").textContent = groups.size ? "没有匹配的分组" : "暂无技术可用的分组";
  }

  function describe(target) {
    const model = target.model;
    const included = library?.models?.some(item => item.id === model);
    const label = !library?.models?.length ? "收录未知" : included ? "特征库已收录" : "特征库未收录";
    return `${groupName(target)} · ${model} · ${target.outside_catalog ? "目录外" : "目录内"} · ${label}`;
  }

  function stopPreset() {
    if (!presetRead) return;
    presetRead.abort();
    presetRead = null;
    message();
  }

  function updateSelection() {
    stopPreset();
    fp("count").textContent = `已选 ${selected.size} / ${groups.size} 个分组`;
    if (useDefault && pickers.length === 1) {
      pickers[0].model.value = groups.get(selected.values().next().value)?.defaultModel || "";
    }
    const models = modelValues();
    const valid = models.length && models.every(isGPTModel);
    const pairs = retry || (valid ? [...selected].flatMap(id => models.map(model => ({ ...groups.get(id), model }))) : []);
    const current = new Map();
    const rows = [];
    for (const pair of pairs) {
      const { station_id, group_id, model } = pair;
      const group = groups.get(historyGroupKey(pair));
      if (!group) {
        rows.push(element("p", "field-note", `${groupName(pair)} · ${model} · 目标已不可用，不会提交`));
        continue;
      }
      const target = { station_id, group_id, model, outside_catalog: !group.models.includes(model) };
      const id = key(target);
      if (current.has(id)) continue;
      current.set(id, target);
      if (!choices.has(id)) choices.set(id, !target.outside_catalog);
      const item = checkbox(describe(target), choices.get(id), checked => {
        choices.set(id, checked);
        updateCost();
      });
      if (target.outside_catalog) item.classList.add("fp-outside");
      const row = element("div", "fp-pair");
      row.append(item, button("组合历史", () => showHistory({ group_id, model })));
      rows.push(row);
    }
    for (const id of choices.keys()) if (!current.has(id)) choices.delete(id);
    targets = [...current.values()];
    fp("plan").replaceChildren(...rows);
    if (!rows.length) fp("plan").textContent = !selected.size ? "请选择分组。" : "请选择或输入合法的 GPT 文本模型 ID。";
    updateCost();
  }

  function plan() {
    const items = targets.filter(target => choices.get(key(target)));
    const rounds = Number(fp("rounds").value);
    return { targets: items, rounds, confirmed: items.length * rounds > 1 };
  }

  function updateCost() {
    const { targets, rounds, confirmed } = plan();
    const count = targets.length;
    const blocked = !library?.enabled ? "特征库未就绪或已停用。" : count > 100 ? "一次最多 100 个目标。" : "";
    fp("cost").textContent = [
      `${count} 个目标 × ${rounds} 轮，最多 ${count * rounds * 3} 次额外请求。费用未知，失败或取消仍可能计费。`,
      "手动不占自动额度。自动指纹检测开启时，有效结果可能触发或解除避让，影响选路。",
      blocked,
    ].filter(Boolean).join(" ");
    fp("submit").textContent = busy ? "正在提交…" : confirmed ? "核对费用并确认" : "开始检测";
    fp("submit").disabled = Boolean(blocked || !count || busy || presetRead || ![1, 2, 3].includes(rounds));
  }

  function startDraft(target, failures) {
    hasDraft = true;
    retry = failures;
    switchView(false);
    selected.clear();
    choices.clear();
    pickers.length = 0;
    useDefault = !target?.model;
    fp("search").value = "";
    fp("rounds").value = "1";
    fp("selection").hidden = Boolean(retry);
    fp("plan-title").textContent = retry ? "仅重测失败目标 · 请重新核对" : "核对清单";
    fp("models").replaceChildren();
    if (target) {
      const id = historyGroupKey(target);
      if (groups.has(id)) selected.add(id);
      else message(`${groupName(target)} 当前不可用，未选择其他分组。`, true);
    }
    if (!retry) addModel(target?.model || "");
    renderGroups();
    updateSelection();
  }

  async function historyPage(params, before, signal, previous) {
    const query = new URLSearchParams({ view: "summary", ...params });
    if (before) query.set("before_id", before);
    if (previous?.version) query.set("known", previous.version);
    const page = await get(api + "history?" + query, signal);
    const byID = new Map(previous?.records.map(run => [run.id, run]));
    for (const run of page.runs) byID.set(run.id, run);
    const records = page.unchanged ? previous.records : (page.ids || []).map(id => byID.get(id));
    if (records.some(run => !run) || page.runs.length > records.length || (params.batch_id && page.has_more)) {
      throw new Error("历史摘要不完整，请刷新。");
    }
    const next = page.has_more ? records.at(-1)?.id : undefined;
    if (page.has_more && (!next || (before && next >= before))) throw new Error("历史分页游标无效。");
    return { records, next, version: page.unchanged ? previous.version : page.version };
  }

  async function preset(kind) {
    const [model] = modelValues();
    if (!isGPTModel(model)) return message("请先选择第一个 GPT 文本模型。", true);
    presetRead?.abort();
    const { signal } = presetRead = new AbortController();
    updateCost();
    message("正在筛选分组…");
    try {
      let matches;
      if (kind === "routed") {
        const settings = await get("/api/codex/relay-settings", signal);
        const ids = settings.route_channels?.[model] || [settings.routes?.[model]];
        matches = [...groups.values()].filter(group => ids.includes(group.group_id));
      } else if (kind === "suspect" || kind === "avoiding") {
        const { targets } = await get(api + "policy", signal);
        matches = targets.filter(t => t.model === model && groups.has(historyGroupKey(t)) &&
          (kind === "avoiding" ? t.avoiding : !t.avoiding && t.mismatches > 0));
      } else {
        const summary = await get(api + "history?" + new URLSearchParams({ view: "latest", model }), signal);
        if (!Array.isArray(summary.latest)) throw new Error("未取得完整的分组检测状态，请刷新。");
        const latest = new Map(summary.latest.map(run => [historyGroupKey(run), run]));
        matches = [...groups.values()].filter(group => {
          const last = latest.get(historyGroupKey(group));
          return kind === "untested" ? !last : last && failed(last);
        });
      }
      if (signal.aborted) return;
      fp("search").value = "";
      useDefault = false;
      selected.clear();
      choices.clear();
      for (const group of matches) selected.add(historyGroupKey(group));
      renderGroups();
      updateSelection();
      message(`按 ${model} 选中 ${matches.length} 个可用分组，请核对清单。`);
    } catch (error) {
      if (signal.aborted) return;
      stopPreset();
      updateCost();
      message(error.message, true);
    }
  }

  function prepare() {
    if (fp("submit").disabled || busy) return;
    const draft = plan();
    if (!draft.confirmed) return submit(draft);
    confirming = draft;
    fp("confirm-list").replaceChildren(...draft.targets.map(target => element("p", "", describe(target))));
    fp("confirm-cost").textContent = fp("cost").textContent;
    fp("risk").checked = false;
    fp("execute").disabled = true;
    confirmDialog.showModal();
  }

  async function submit(draft) {
    if (busy) return;
    busy = true;
    updateCost();
    const current = visit;
    // A lost response may already have created paid work. Repeat the same intent with the same UUID.
    const body = JSON.stringify(draft);
    if (pending?.body !== body) pending = { body, id: detectionView.submissionID() };
    const submission_id = pending.id;
    try {
      const result = await request(api + "batches", { submission_id, ...draft });
      if (result?.batch_id !== submission_id) throw new Error("批次编号不匹配，请检查历史。");
      pending = null;
      lastBatch = result.batch_id;
      if (current === visit) {
        hasDraft = false;
        if (!filter && !management) showHistory({ batch_id: lastBatch });
        else fp("last").hidden = false;
      }
    } catch (error) {
      if (current === visit) message(`${error.message} 请先核对检测历史，原清单再次提交将复用同一编号。`, true);
    } finally {
      busy = false;
      updateCost();
    }
  }

  function stopHistory() {
    historyRead?.abort();
    window.clearTimeout(historyTimer);
  }

  function clearHistory() {
    stopHistory();
    historySnapshot = null;
    for (const row of fp("runs").children) row.detailRead?.abort();
  }

  function switchView(history, tab) {
    clearHistory();
    stopPreset();
    policyView.leave();
    if (confirmDialog.open) confirmDialog.close();
    message();
    filter = history || null;
    management = tab;
    const creating = !filter && !management;
    const batch = filter?.batch_id;
    if (batch) lastBatch = batch;
    fp("new").textContent = !creating && hasDraft ? "返回清单" : creating && retry ? "重新选择" : "发起检测";
    fp("new").setAttribute("aria-pressed", String(creating));
    fp("records").setAttribute("aria-pressed", String(Boolean(filter)));
    for (const name of ["auto", "recovery"]) fp(name).setAttribute("aria-pressed", String(tab === name));
    fp("last").hidden = !lastBatch || Boolean(batch);
    fp("history").hidden = !filter;
    fp("create").hidden = !creating;
    if (batch || window.location.hash?.startsWith("#fingerprint=")) {
      window.history.replaceState(null, "", batch ? `#fingerprint=${batch}` : "/");
    }
    window.scrollTo(0, 0);
  }

  function showManagement(tab, target, initialPackage) {
    switchView(null, tab);
    void policyView.load(tab, target, initialPackage);
  }

  function showHistory(params, pages = []) {
    switchView(params);
    cursors = pages;
    const options = new Map([["", "全部分组"]]);
    for (const station of stations) {
      for (const group of stationGroups(station)) {
        if (!group.legacy) options.set(group.id, `${station.name} · ${group.name}`);
      }
    }
    if (params.group_id && !options.has(params.group_id)) options.set(params.group_id, `分组 #${params.group_id}`);
    fp("history-group").replaceChildren(...[...options].map(([id, name]) => new Option(name, id)));
    fp("history-group").value = String(params.group_id || "");
    fp("history-model").value = params.model || "";
    fp("history-source").replaceChildren(new Option("全部来源", ""),
      ...Object.entries(detectionView.fingerprintSources).map(([value, label]) => new Option(label, value)));
    fp("history-source").value = params.source || "";
    fp("history-title").textContent = params.batch_id ? `批次进度 · ${params.batch_id}` :
      [params.group_id && options.get(params.group_id), params.model, params.source && detectionView.fingerprintSourceLabel(params.source),
        params.before_id ? `截至 #${params.before_id - 1} 的历史` : "检测历史"].filter(Boolean).join(" · ");
    fp("progress").textContent = "正在读取历史…";
    fp("batch-actions").replaceChildren();
    fp("pages").replaceChildren();
    fp("runs").replaceChildren();
    void refreshHistory();
  }

  let workSequence = 0;
  async function openWork(run, signal = visit.signal) {
    const origin = filter;
    const sequence = ++workSequence;
    const current = () => sequence === workSequence && !signal.aborted && filter === origin && visit;
    try {
      const work = await get(`/api/runs/${run.work_id}/details`, signal);
      if (!current()) return;
      if (work.id !== run.work_id || key(work) !== key(run) || work.status !== "success") {
        throw new Error("关联作品已失效。");
      }
      openPreview(work);
    } catch (error) {
      if (current()) message(error.message + " 指纹历史仍保留。", true);
    }
  }

  async function cancel(batch_id, target) {
    const origin = filter;
    const data = { batch_id };
    if (target) Object.assign(data, { group_id: target.group_id, model: target.model });
    const scope = target ? `${groupName(target)} · ${target.model} 的剩余轮次` : "整批剩余轮次";
    if (!window.confirm(`取消${scope}？已发送的请求仍可能计费。`)) return;
    try {
      await request(api + "batches/cancel", data);
      if (origin === filter && visit) void refreshHistory();
    } catch (error) {
      if (origin === filter && visit) message(error.message, true);
    }
  }

  function appendScore(head, model, result) {
    const score = element("div", "fp-run-score");
    const value = detectionView.formatFingerprintProbability(result?.requested_probability);
    score.append(element("span", "field-note", "所测模型 · 库内概率"),
      element("strong", value ? "fp-run-percent" : "", value || detectionView.fingerprintProbabilityReason(result?.requested_reason)));
    if (result?.requested_rank > 0) score.append(element("span", "field-note", `第 ${result.requested_rank} 名`));
    head.append(score);
    if (result?.first && result.first !== model) {
      const leader = element("div", "fp-run-leader");
      leader.append(element("span", "", `本轮首位 · ${result.first}`),
        element("span", "", detectionView.formatFingerprintProbability(result.probability) || "概率不可用"));
      head.append(leader);
    }
  }

  function appendRunFacts(run, row, container, timeline) {
    const result = detectionView.fingerprintResultData(run);
    const { cost } = detectionView.fingerprintCost(run, result);
    const facts = [!timeline && `#${run.id}`, timeline && dateLabel(run.created_at), run.started_at && `开始 ${dateLabel(run.started_at)}`,
      run.finished_at && `结束 ${dateLabel(run.finished_at)}`, timeline && detectionView.fingerprintSourceLabel(run.source),
      timeline && run.round && `第 ${run.round} 轮`, run.package_version];
    const note = element("p", "field-note");
    row.updateElapsed = () => {
      note.textContent = [...facts, detectionView.fingerprintElapsed(run), `估算费用 ${cost}`].filter(Boolean).join(" · ");
    };
    row.updateElapsed();
    container.append(note);
    if (run.error) container.append(element("p", "fp-error", run.error));
    if (timeline && run.status === "success") appendScore(container, run.model, result);
    detectionView.renderFingerprintEvidence(run, container);
  }

  function runSummary(run, timeline = false) {
    const row = element("article", timeline ? "fp-event" : "fp-run");
    row.dataset.runId = String(run.id);
    const head = element("div", timeline ? "fp-bar" : "fp-run-heading");
    const result = detectionView.fingerprintResultData(run);
    const completed = result?.completed || 0;
    let status = fingerprintRunStatus(run.status);
    if (active(run) && run.cancel_requested) status = "正在取消";
    else if (run.status === "running") status = completed >= 3 ? "评分中" : `采样中 · 第 ${completed + 1}/3 题`;
    const target = element("div", "fp-run-target");
    target.append(element("strong", "", timeline ? `#${run.id}` : run.model));
    if (!timeline) target.append(element("span", "field-note", groupName(run)));
    head.append(target, element("span", failed(run) ? "fp-status fp-alert" : "fp-status", status));
    row.append(head);
    if (timeline) {
      appendRunFacts(run, row, row, true);
    } else {
      const when = element("div", "fp-run-when field-note");
      const source = detectionView.fingerprintSourceLabel(run.source);
      when.append(element("span", "", dateLabel(run.created_at)), element("span", "", run.round ? `${source} · 第 ${run.round} 轮` : source));
      head.append(when);
      if (run.status === "success") appendScore(head, run.model, result);
    }
    return row;
  }

  async function renderRunDetail(run, container, signal) {
    const page = await get(api + "history?run_id=" + run.id, signal);
    if (signal.aborted) return;
    const detail = page.runs?.[0];
    if (page.runs?.length !== 1 || detail?.id !== run.id || key(detail) !== key(run)) throw new Error("未找到对应轮次。");
    container.className = "preview-fingerprint-result";
    detectionView.renderFingerprintResult(detail, container);
  }

  function renderRun(run, canCancel) {
    const row = runSummary(run);
    const actions = element("div", "fp-bar");
    const { group_id, model, batch_id } = run;
    actions.append(button("组合历史", () => showHistory({ group_id, model })),
      button("路由影响", () => showManagement("auto", run)), button("立即复测", () => open({ target: run })));
    if (run.source === "work") {
      actions.append(run.work_available ? button(`关联作品 #${run.work_id}`, () => openWork(run)) :
        element("span", "field-note", `作品 #${run.work_id} 已失效，记录保留`));
    }
    if (batch_id && !filter.batch_id) actions.append(button("查看批次", () => showHistory({ batch_id })));
    if (canCancel) actions.append(button("取消目标", () => cancel(batch_id, run), "outline"));
    const details = element("details");
    details.append(element("summary", "", "本轮明细"));
    appendRunFacts(run, row, details, false);
    const container = element("div", "preview-fingerprint-result");
    async function loadDetail() {
      if (!details.open || row.detailRead) return;
      const { signal } = row.detailRead = new AbortController();
      container.textContent = "正在读取明细…";
      details.append(container);
      try {
        await renderRunDetail(run, container, signal);
      } catch (error) {
        if (signal.aborted) return;
        row.detailRead = null;
        container.replaceChildren(element("span", "fp-error", error.message), button("重试", loadDetail));
      }
    }
    details.addEventListener("toggle", loadDetail);
    row.append(actions, details);
    return { row, details, loadDetail };
  }

  function renderHistory(records, next) {
    const running = records.filter(active);
    const failures = new Map(records.filter(failed).map(run => [key(run), run]));
    const batch = filter.batch_id;
    const ended = records.length - running.length;
    fp("progress").textContent = !records.length ? "暂无检测记录" :
      `${batch ? "本批" : "本页"}已结束 ${ended} / ${records.length} 轮 · 失败 ${records.filter(failed).length} 轮 · 已取消 ${records.filter(run => run.status === "cancelled").length} 轮`;
    const actions = fp("batch-actions");
    actions.replaceChildren();
    if (batch && running.some(run => !run.cancel_requested)) actions.append(button("取消整批", () => cancel(batch), "outline"));
    if (batch && !running.length && failures.size) {
      actions.append(button(`仅重测失败目标（${failures.size}）`, () => open({ failures: [...failures.values()] }), "outline"));
    }
    const pages = fp("pages");
    pages.replaceChildren();
    if (cursors.length) pages.append(button("上一页", () => showHistory(filter, cursors.slice(0, -1)), "outline"));
    if (next) pages.append(button("下一页", () => showHistory(filter, [...cursors, next]), "outline"));
    const list = fp("runs");
    const cancellable = new Set();
    // Keep unchanged details (including open candidate lists) mounted while other rounds advance.
    records.forEach((run, index) => {
      const id = JSON.stringify([run.batch_id, key(run)]);
      const canCancel = Boolean(run.batch_id && active(run) && !run.cancel_requested && !cancellable.has(id));
      if (canCancel) cancellable.add(id);
      const old = list.children[index];
      if (old?.run === run && old.canCancel === canCancel) {
        if (active(run)) old.updateElapsed();
        return;
      }
      const { row, details, loadDetail } = renderRun(run, canCancel);
      row.run = run;
      row.canCancel = canCancel;
      if (old?.run.id === run.id) details.open = old.querySelector("details").open;
      list.insertBefore(row, old || null);
      old?.detailRead?.abort();
      old?.remove();
      if (details.open) void loadDetail();
    });
    while (list.children.length > records.length) {
      const extra = list.children[records.length];
      extra.detailRead?.abort();
      extra.remove();
    }
    return running.length > 0;
  }

  async function refreshHistory() {
    stopHistory();
    if (!visit || !filter || document.visibilityState === "hidden") return;
    const { signal } = historyRead = new AbortController();
    try {
      const page = await historyPage(filter, cursors.at(-1), signal, historySnapshot);
      if (signal.aborted) return;
      historySnapshot = page;
      if (renderHistory(page.records, page.next)) historyTimer = window.setTimeout(refreshHistory, 2500);
    } catch (error) {
      if (signal.aborted) return;
      fp("progress").textContent = `历史读取失败，进度可能过期：${error.message} 请刷新。`;
    }
  }

  function leave() {
    visit?.abort();
    visit = null;
    policyView.leave();
    stopPreset();
    clearHistory();
    if (confirmDialog.open) confirmDialog.close();
    if (window.location.hash?.startsWith("#fingerprint=")) window.history.replaceState(null, "", "/");
  }

  function restoreDraft() {
    switchView(false);
    // Refresh the catalogue without silently extending consent to a newly out-of-catalogue pair.
    for (const item of targets) {
      const group = groups.get(historyGroupKey(item));
      if (!group || !group.models.includes(item.model)) choices.set(key(item), false);
    }
    for (const id of selected) if (!groups.has(id)) selected.delete(id);
    for (const input of pickers) input.updateOptions(candidates);
    useDefault = false;
    renderGroups();
    updateSelection();
  }

  async function open({ target, history, failures, recovery, refresh = false } = {}) {
    visit?.abort();
    visit = new AbortController();
    const { signal } = visit;
    if (!refresh) hasDraft = false;
    switchView(history);
    for (const name of ["refresh", "new", "records", "auto", "recovery"]) fp(name).disabled = true;
    fp("create").hidden = fp("history").hidden = fp("last").hidden = true;
    message("正在读取指纹检测信息…");
    const [pkg, available] = await Promise.allSettled([
      get(api + "package", signal),
      get(api + "targets", signal),
      stateReadPromise || loadState(),
    ]);
    if (signal.aborted) return;
    renderLibrary(pkg.value);
    groups.clear();
    names.clear();
    const defaults = new Map();
    for (const station of stations) {
      for (const group of stationGroups(station)) {
        const id = historyGroupKey({ station_id: station.id, group_id: group.id });
        names.set(id, `${station.name} · ${group.name}`);
        defaults.set(id, generationDefault(group));
      }
    }
    for (const item of available.value || []) {
      const id = historyGroupKey(item);
      groups.set(id, { ...item, models: item.models || [], defaultModel: defaults.get(id) || "" });
    }
    candidates = generationCandidates([...groups.values()].flatMap(item => item.models));
    for (const name of ["refresh", "new", "records", "auto", "recovery"]) fp(name).disabled = false;
    if (hasDraft) restoreDraft();
    if (recovery) showManagement("recovery", recovery.model ? recovery : null, pkg.value ?? null);
    else if (history) showHistory(history, refresh ? cursors : []);
    else if (!hasDraft) startDraft(target, failures);
    if (!recovery && available.reason) message(`分组读取失败：${available.reason.message}，仍可查看历史。`, true);
  }

  fp("new").addEventListener("click", () => {
    if ((filter || management) && hasDraft) {
      switchView(false);
      updateSelection();
    } else if (filter || management || retry) startDraft();
  });
  for (const tab of ["auto", "recovery"]) fp(tab).addEventListener("click", () => {
    if (management !== tab) showManagement(tab);
  });
  fp("records").addEventListener("click", () => showHistory({}));
  fp("last").addEventListener("click", () => showHistory({ batch_id: lastBatch }));
  fp("refresh").addEventListener("click", () => management ? policyView.refresh() : open({ history: filter, refresh: true }));
  fp("search").addEventListener("input", renderGroups);
  fp("select").addEventListener("click", () => {
    for (const group of visibleGroups()) selected.add(historyGroupKey(group));
    renderGroups();
    updateSelection();
  });
  fp("clear").addEventListener("click", () => {
    selected.clear();
    renderGroups();
    updateSelection();
  });
  fp("add").addEventListener("click", () => {
    useDefault = false;
    addModel().focus();
    updateSelection();
  });
  for (const kind of ["untested", "suspect", "avoiding", "failed", "routed"]) fp(kind).addEventListener("click", () => preset(kind));
  fp("rounds").addEventListener("change", updateCost);
  fp("submit").addEventListener("click", prepare);
  fp("risk").addEventListener("change", () => { fp("execute").disabled = !fp("risk").checked; });
  fp("back").addEventListener("click", () => confirmDialog.close());
  fp("execute").addEventListener("click", () => {
    if (!confirmDialog.open || !fp("risk").checked || busy) return;
    confirmDialog.close();
    void submit(confirming);
  });
  fp("all").addEventListener("click", () => showHistory({}));
  fp("filter").addEventListener("click", () => {
    const params = {};
    if (fp("history-group").value) params.group_id = Number(fp("history-group").value);
    if (fp("history-source").value) params.source = fp("history-source").value;
    if (fp("history-model").value.trim()) params.model = fp("history-model").value.trim();
    showHistory(params);
  });
  fp("history-model").addEventListener("keydown", event => {
    if (event.key === "Enter" && !event.isComposing) fp("filter").click();
  });
  document.addEventListener("visibilitychange", () => {
    if (visit && filter) void refreshHistory();
  });
  return { open, leave, openSettings: policyView.openSettings };
}

// Read the control plane only on demand. A failed read must never turn into editable defaults.
function createFingerprintPolicyView({ fp, api, get, key, groupName, button, message, showHistory, historyPage, runSummary, renderRunDetail, appendScore, showManagement, openWork, renderLibrary, retest }) {
  const fields = [
    ["触发条件", [
      ["validity_minutes", "有效期（分钟）", 5, 1440], ["success_threshold", "成功请求数（次）", 1, 1000000],
      ["cooldown_minutes", "数量冷却（分钟）", 1, 1440], ["review_minutes", "复核间隔（分钟）", 1, 1440],
    ]],
    ["额度与并发", [
      ["daily_limit", "每日全局（轮）", 1, 100000], ["target_limit", "每日单组合（轮）", 1, 100000],
      ["reserve_percent", "复核与恢复预留（%）", 0, 100], ["concurrency", "全局并发", 1, 4],
    ]],
    ["连续判定", [
      ["confidence_percent", "置信度阈值（%）", 80, 100], ["mismatch_threshold", "连续异常（次）", 2, 5],
      ["recovery_threshold", "连续恢复匹配（次）", 2, 5], ["window_hours", "证据窗口（小时）", 1, 168],
    ]],
  ];
  const inputs = new Map();
  const dialog = fp("approval");
  // The shared confirmation must also work when the fingerprint page is hidden.
  document.body.append(dialog);
  let editing;
  const qualityLabels = { strict: "严格模式", prefer_pass: "优先过关", notify_only: "仅提醒，不改变选路" };
  const ordinaryLimit = p => Math.floor(p.daily_limit * (100 - p.reserve_percent) / 100);
  const lastRound = t => t.plan_limit > 0 && t.plan_used >= t.plan_limit;
  const exhausted = t => t.avoiding && !t.running_recovery_id && (t.plan_end === "exhausted" || (!t.plan_id && lastRound(t)));
  const suspect = t => !t.avoiding && t.mismatches > 0;
  const observing = t => t.avoiding && t.matches > 0;
  const waiting = t => !t.avoiding && (suspect(t) ? t.next_ms > 0 : t.waiting_ms > 0);
  let read, timelineRead, snapshot, channels, recovery, focusTarget, selectedKey, approval, writing;

  for (const [title, items] of fields) {
    const section = element("fieldset", "fp-fields");
    section.append(element("legend", "", title));
    for (const [name, label, min, max] of items) {
      const field = element("label");
      const input = element("input");
      Object.assign(input, { id: "fp-" + name.replaceAll("_", "-"), type: "number", min, max, step: 1, required: true });
      input.addEventListener("input", preview);
      field.append(element("span", "", label), input);
      section.append(field);
      inputs.set(name, input);
    }
    fp("fields").append(section);
  }

  function checkedSettings(data) {
    const p = data?.policy;
    if (!Number.isSafeInteger(p?.revision) || typeof p.enabled !== "boolean" || typeof p.all_clients !== "boolean" ||
        [...inputs.keys()].some(key => !Number.isSafeInteger(p[key])) || !Object.hasOwn(qualityLabels, data.quality_policy) ||
        !Array.isArray(data.targets) || !Array.isArray(data.paused_models)) {
      throw new Error("指纹策略不完整。");
    }
    return data;
  }

  async function readSettings(signal) {
    if (writing) await writing.catch(() => {});
    if (!signal.aborted) return checkedSettings(await get(api + "policy?view=settings", signal));
  }

  async function savePolicy(change) {
    const overview = read;
    let confirmed;
    try {
      writing = request(change.path, change.data);
      const data = checkedSettings(await writing);
      const sent = change.data.policy;
      const p = data.policy;
      if (p.revision !== sent.revision + 1 || Object.keys(sent).some(k => k !== "revision" && p[k] !== sent[k])) {
        throw new Error("指纹策略已变化。");
      }
      confirmed = data;
      return data;
    } finally {
      writing = null;
      // A newer reader waits for this write and fetches its own snapshot. Never retry an uncertain POST.
      if (overview && overview === read && !overview.signal.aborted) void refresh(null, undefined, confirmed);
    }
  }

  async function openSettings(signal, change) {
    editing = null;
    fp("editor").hidden = true;
    fp("save").disabled = true;
    if (!change) fp("advanced").open = false;
    fp("saved").textContent = change ? "保存中…" : "读取中…";
    fp("settings-message").hidden = true;
    try {
      const data = change ? await savePolicy(change) : await readSettings(signal);
      if (signal.aborted) return;
      editing = { ...data, signal };
      fp("editor").hidden = false;
      reset();
    } catch (error) {
      if (signal.aborted) return;
      fp("saved").textContent = change ? "保存未确认" : "读取失败";
      fp("settings-message").textContent = `${error.message} 请重新打开设置核对。`;
      fp("settings-message").hidden = false;
    }
  }

  function reset() {
    const p = editing.policy;
    fp("enabled").checked = p.enabled;
    fp("clients").value = p.all_clients ? "all" : "codex";
    for (const [name, input] of inputs) input.value = String(p[name]);
    preview();
  }

  function budget(p) {
    return `每日全局最多 ${p.daily_limit} 轮（${p.daily_limit * 3} 次额外请求），其中普通最多 ${ordinaryLimit(p)} 轮；单组合最多 ${p.target_limit} 轮。每轮最多 3 次请求，开始即扣额度，业务失败、检测失败或取消仍可能计费。`;
  }

  function preview() {
    const old = editing.policy;
    const p = { revision: old.revision, enabled: fp("enabled").checked, all_clients: fp("clients").value === "all" };
    let error = "";
    for (const [, items] of fields) {
      for (const [name, label, min, max] of items) {
        const value = inputs.get(name).value;
        p[name] = Number(value);
        if (!value || !Number.isInteger(p[name]) || p[name] < min || p[name] > max) error ||= `${label}须为 ${min}～${max} 的整数。`;
      }
    }
    if (p.cooldown_minutes > p.validity_minutes) error ||= "数量冷却不能超过有效期。";
    const stopped = p.enabled !== old.enabled && editing.paused_models.length ? `切换后可能暂停转发：${editing.paused_models.join("、")}。` : "";
    fp("budget-preview").textContent = error || stopped + budget(p);
    const dirty = Boolean(error) || Object.keys(p).some(name => p[name] !== old[name]);
    fp("saved").textContent = (old.enabled ? "已开启" : "已关闭") + (dirty ? " · 有未保存修改" : "");
    fp("save").disabled = Boolean(error) || !dirty;
    fp("reset").disabled = !dirty;
    return p;
  }

  function confirmPolicy() {
    const p = preview();
    if (fp("save").disabled) return;
    const old = editing.policy;
    const changes = fields.flatMap(([, items]) => items.filter(([name]) => p[name] !== old[name])
      .map(([name, label]) => `${label}：${old[name]} → ${p[name]}`));
    const quality = qualityLabels[editing.quality_policy];
    const notes = [`${p.enabled ? "开启" : "关闭"}自动指纹检测 · ${p.all_clients ? "全部符合条件的中转业务" : "仅 Codex CLI"}`,
      `全局质量策略：${quality || "未知"}（不修改）。`, ...changes];
    const change = { policy: p, confirmed: true, paused_models: editing.paused_models };
    if (old.enabled !== p.enabled) {
      notes.push(p.enabled ? "不扫描历史。已有避让将按质量策略生效；普通检测等待业务使用，未暂停的恢复计划可能继续。" :
        "停止累计与后续自动请求，已发题仍可能计费。清除未完成的连续计数和待复核需求，保留避让记录但不再据此选路。手动结果只留历史。");
      const affected = editing.targets.filter(t => t.avoiding && t.available);
      change.quality_policy = editing.quality_policy;
      change.affected_targets = affected.map(({ station_id, group_id, model, affecting_run_id }) =>
        ({ station_id, group_id, model, affecting_run_id }));
      if (affected.length) {
        const effect = editing.quality_policy === "notify_only" ? "仅提醒，不改变选路" :
          p.enabled ? "将按质量策略处理" : "不再受指纹限制，可能重新参与选路";
        notes.push(`当前可用渠道中有 ${affected.length} 个避让组合，${effect}：`);
        // The groups entry can open this dialog before the fingerprint catalogue has ever loaded.
        const labels = new Map(stations.flatMap(station => stationGroups(station).map(group =>
          [historyGroupKey({ station_id: station.id, group_id: group.id }), `${station.name} · ${group.name}`])));
        for (const t of affected) notes.push(`${labels.get(historyGroupKey(t)) || groupName(t)} · ${t.model}（避让依据 #${t.affecting_run_id}）`);
      }
      const stopped = editing.paused_models;
      notes.push(stopped.length ? `切换后可能暂停转发：${stopped.join("、")}` : "当前未预计切换后有模型暂停转发。");
    }
    if (["confidence_percent", "mismatch_threshold", "recovery_threshold"].some(name => p[name] !== old[name])) {
      notes.push("判定门槛变化会清零未完成的连续计数，不解除已有避让，也不补发计划额度。");
    }
    if (p.window_hours !== old.window_hours) notes.push("按新窗口检查未完成证据，不追溯重算。");
    notes.push("保留历史、普通成功请求进度和今日已用额度。", budget(p));
    confirmChange("保存指纹设置", notes, change);
  }

  function state(t) {
    if (observing(t)) return "恢复观察中";
    if (t.avoiding) return "连续异常 · 避让中";
    if (t.effective_verdict === "released") return "已人工解除";
    if (snapshot.ready && !t.supported) return "未收录或校准不可用";
    if (suspect(t)) return "疑似降智";
    if (t.effective_verdict === "match") return "匹配";
    return t.last_run_id || t.last_valid_ms ? "无法确定" : "未检测";
  }

  function indexChannels(routes) {
    if (!routes) return null;
    const index = new Map();
    for (const route of routes) {
      const list = route.channels || [];
      let preference;
      if (route.group_id) {
        const original = list.find(c => c.group_id === route.group_id);
        const selected = list.find(c => c.group_id === route.selected_group_id);
        preference = `原首选：${original ? groupName(original) : "未知"} · 新请求首选：${selected ? groupName(selected) : "未选中"}`;
      }
      for (const channel of list) {
        index.set(key({ ...channel, model: route.model }), { ...channel, preference, paused: route.quality_status === "paused" });
      }
    }
    return index;
  }

  function impact(t) {
    const channel = channels?.get(key(t));
    const until = channel?.fingerprint_override_until || t.override_until;
    const facts = [channel?.impact || (channels ? "不在当前路由中" : "路由信息暂不可用，请刷新核对"),
      channel?.paused && "模型已暂停转发", (channel?.judgment || t.judgment) === "fail" && "人工评审不过关",
      channel?.override_until && `人工放行至 ${dateLabel(channel.override_until)}`, until && `指纹放行至 ${dateLabel(until)}`];
    if (!snapshot.policy.enabled && t.avoiding) facts.push("保留避让记录但不影响选路");
    return facts.filter(Boolean).join(" · ");
  }

  function addOverride(actions, t) {
    const channel = channels?.get(key(t));
    if (!snapshot.policy.enabled || !["strict", "prefer_pass"].includes(snapshot.quality_policy) || !t.available || t.override_until ||
        channel?.status !== "available" || !channel.fingerprint_avoiding || channel.fingerprint_override_until ||
        (channel.fingerprint_run_id && channel.fingerprint_run_id !== t.affecting_run_id)) return;
    const minutes = [15, 30, 60, 120];
    const duration = element("select");
    duration.setAttribute("aria-label", `指纹放行时长 ${groupName(t)} · ${t.model}`);
    duration.append(...minutes.map(value => new Option(`${value} 分钟`, String(value))));
    duration.value = "30";
    actions.append(duration, button("临时放行", () => {
      if (!minutes.includes(Number(duration.value))) return message("请选择有效的放行时长。", true);
      const { station_id, group_id, model } = t;
      confirmChange("临时放行指纹限制", [`${groupName(t)} · ${model}`, impact(t), evidence(t),
        `仅放行指纹限制 ${duration.value} 分钟，可能重新参与中转。人工评审限制和技术限制仍生效，不改变结论或恢复计划。`],
        { station_id, group_id, model, minutes: Number(duration.value), manual: false, fingerprint: true });
    }, "outline"));
  }

  function schedule(t) {
    const p = snapshot.policy;
    const reasons = [];
    if (!p.enabled) reasons.push("自动检测已关闭");
    if (t.paused) reasons.push("人工暂停");
    if (t.running_recovery_id) {
      const stage = t.paused ? "正在取消" : lastRound(t) ? "末轮执行中" : "执行中";
      return [...reasons, `自动恢复${stage} #${t.running_recovery_id}`].join(" · ");
    }
    if (exhausted(t)) reasons.push("恢复计划额度耗尽，跨日不重启");
    if (!snapshot.ready) reasons.push("特征库未就绪或已停用");
    else if (!t.supported) reasons.push("未收录或校准不可用");
    if (!t.available) reasons.push("目标不可用或已移出路由");
    if (snapshot.used >= p.daily_limit) reasons.push("全局每日额度耗尽");
    if (t.target_used >= p.target_limit) reasons.push("单组合每日额度耗尽");
    if (!t.reason && !t.avoiding && !suspect(t) && snapshot.ordinary >= ordinaryLimit(p)) reasons.push("普通额度已用完");
    if (t.backoff_ms > Date.now()) reasons.push(`技术退避至 ${dateLabel(t.backoff_ms)}`);
    if (t.reason) reasons.push(t.reason);
    if (t.avoiding || suspect(t)) {
      const kind = t.avoiding ? "自动恢复" : "异常复核";
      if (t.next_ms && !exhausted(t)) reasons.push(`${kind}原定 ${dateLabel(t.next_ms)}`);
      return reasons.join(" · ") || `${kind}暂无下次时间`;
    }
    const due = t.last_valid_ms + p.validity_minutes * 60000;
    const cooldown = t.last_valid_ms + p.cooldown_minutes * 60000;
    const triggers = [];
    if (!t.last_valid_ms) triggers.push("首次使用");
    else if (due <= Date.now()) triggers.push("有效期届满");
    if (t.successes >= p.success_threshold && cooldown <= Date.now()) triggers.push("成功次数达标");
    if (reasons.length) return [...reasons, t.waiting_ms && triggers.join("、")].filter(Boolean).join(" · ");
    if (triggers.length) return `${t.waiting_ms ? "待测" : "等待业务使用"} · ${triggers.join("、")}`;
    return `${dateLabel(due)} 后使用，或成功次数达标${cooldown > Date.now() ? `且冷却至 ${dateLabel(cooldown)}` : ""}`;
  }

  function latestRound(t) {
    if (!t.last_run_id) return "最近一轮：暂无记录";
    const scored = t.last_status === "success";
    const ranking = !scored ? "无排名" : t.last_result?.first ? "有排名" : "排名依据不足";
    const adopted = ["match", "mismatch"].includes(t.last_verdict);
    return [`最近一轮 #${t.last_run_id} ${detectionView.fingerprintVerdict(t.last_verdict)}`, fingerprintRunStatus(t.last_status),
      t.last_source && detectionView.fingerprintSourceLabel(t.last_source), dateLabel(t.last_finished_at), ranking, adopted ? "已采纳" : "未采纳",
    ].filter(Boolean).join(" · ");
  }

  function progress(t) {
    const p = snapshot.policy;
    const count = t.avoiding ? `避让依据 #${t.affecting_run_id} · 恢复匹配 ${t.matches}/${p.recovery_threshold}` : `连续异常 ${t.mismatches}/${p.mismatch_threshold}`;
    return count + (t.since_ms ? ` · 证据起点 ${dateLabel(t.since_ms)}` : "");
  }

  function evidence(t) {
    return `${latestRound(t)} · ${progress(t)}`;
  }

  function action(t, name, title) {
    const { station_id, group_id, model, last_run_id, affecting_run_id } = t;
    const limit = snapshot.policy.recovery_threshold + 2;
    const warning = {
      pause: "停止后续自动恢复，已发题仍可能计费。暂停跨日保留，不解除避让，仍可手动复测。",
      resume: `沿用原到期时间和剩余额度，到期可能立即检测，最多 ${Math.max(0, t.plan_limit - t.plan_used) * 3} 次额外请求，可能计费。`,
      restart: `按当前门槛建立新计划，30 分钟后开始，最多 ${limit} 轮、${limit * 3} 次额外请求，可能计费。不重置每日额度。`,
      release: "结束本次避让与恢复计划，清零连续计数，该组合可能重新参与中转。不改写为匹配，不改变人工评审或当日用量，不立即付费检测。新证据达标仍可再次避让。",
    }[name];
    confirmChange(title, [`${groupName(t)} · ${model}（站点 #${station_id} / 分组 #${group_id}）`,
      `${state(t)} · ${impact(t)}`, evidence(t), detectionView.fingerprintPlan(t), schedule(t), warning],
      { station_id, group_id, model, action: name, confirmed: true, reason: "", last_run_id, affecting_run_id,
        ...(name === "restart" ? { policy_revision: snapshot.policy.revision, plan_limit: limit } : {}) });
  }

  function targetRow(t) {
    const p = snapshot.policy;
    const row = element("article", "fp-run");
    const head = element("div", "fp-bar");
    head.append(element("strong", "", `${groupName(t)} · ${t.model}`), element("span", t.avoiding || suspect(t) ? "fp-status fp-alert" : "fp-status", state(t)));
    const latest = element("div", "fp-latest");
    latest.append(element("span", "field-note", latestRound(t)));
    if (t.last_status === "success") appendScore(latest, t.model, t.last_result);
    row.append(head, element("p", "", `新请求：${impact(t)}`), latest);
    const more = element("details", "fp-target-more");
    more.open = recovery;
    more.append(element("summary", "", "判定依据与检测计划"), element("p", "", progress(t)),
      element("p", "field-note", `最近有效检测 ${dateLabel(t.last_valid_ms) || "无"} · 成功请求 ${t.successes}/${p.success_threshold} · 今日自动 ${t.target_used}/${p.target_limit} 轮`));
    const preference = channels?.get(key(t))?.preference;
    if (preference) more.append(element("p", "", preference));
    if (t.avoiding) more.append(element("p", "", detectionView.fingerprintPlan(t)));
    more.append(element("p", "", `${t.running_recovery_id ? "当前检测" : "下次检测"}：${schedule(t)}`));
    const history = { group_id: t.group_id, model: t.model };
    const primary = element("div", "fp-bar");
    if (!recovery && t.last_run_id) primary.append(button("排查详情", () => showManagement("recovery", t), "outline"));
    primary.append(button("立即复测", () => retest(t), "outline"), button("组合历史", () => showHistory(history)));
    const actions = element("div", "fp-bar");
    if (t.last_run_id) actions.append(button(`最近一轮 #${t.last_run_id}`, () => showHistory({ ...history, before_id: t.last_run_id + 1 })));
    if (t.effective_run_id && t.effective_run_id !== t.last_run_id && ["match", "mismatch"].includes(t.effective_verdict)) {
      actions.append(button(`最近有效判定 #${t.effective_run_id} · ${detectionView.fingerprintVerdict(t.effective_verdict)}`,
        () => showHistory({ ...history, before_id: t.effective_run_id + 1 })));
    }
    if (t.avoiding && t.affecting_run_id) actions.append(button(`避让证据 #${t.affecting_run_id}`, () => showHistory({ ...history, before_id: t.affecting_run_id + 1 })));
    if (channels?.has(key(t))) actions.append(button("查看路由", () => openWorkspaceRoute(t.model)));
    if (t.avoiding && [t.station_id, t.group_id, t.last_run_id, t.affecting_run_id].every(id => Number.isSafeInteger(id) && id > 0)) {
      const add = (name, label) => actions.append(button(label, () => action(t, name, label), "outline"));
      if (exhausted(t)) add("restart", "重新启动计划");
      else if (!t.paused) add("pause", "暂停计划");
      else if (!t.running_recovery_id) add("resume", "继续计划");
      addOverride(actions, t);
      add("release", "人工解除");
    }
    more.append(actions);
    row.append(primary, more);
    return row;
  }

  const failedRound = t => ["error", "timeout"].includes(t.last_status);
  const needsReview = t => t.avoiding || suspect(t) || failedRound(t);
  const states = new Map([
    ["最近失败", failedRound],
    ["避让中", t => t.avoiding], ["恢复观察中", observing], ["计划额度耗尽", exhausted], ["人工暂停", t => t.paused],
    ["不可用", t => !t.available], ["未收录或校准不可用", t => snapshot.ready && !t.supported],
    ["待测", waiting], ["疑似降智", suspect], ["未检测", t => state(t) === "未检测"],
    ["已人工解除", t => state(t) === "已人工解除"], ["匹配", t => state(t) === "匹配"], ["无法确定", t => state(t) === "无法确定"],
  ]);

  async function showOrigin(origin, target, signal) {
    const id = target.origin_run_id;
    const params = { group_id: target.group_id, model: target.model, before_id: id + 1 };
    const link = button(`通知依据 #${id}`, () => showHistory(params), "outline");
    link.id = "fp-origin";
    link.disabled = true;
    const content = element("div", "", "正在读取通知发生时的判定…");
    origin.append(link, content);
    try {
      const { records } = await historyPage(params, null, signal);
      if (signal.aborted) return;
      // before_id is an upper bound, not an exact lookup. Never substitute a neighbouring run.
      const run = records[0];
      if (run?.id !== id || key(run) !== key(target)) {
        content.textContent = "未找到该通知的原始判定，请核对组合历史。";
        return;
      }
      content.replaceChildren(runSummary(run, true));
      link.disabled = false;
    } catch (error) {
      if (!signal.aborted) content.textContent = `通知依据读取失败，请刷新：${error.message}`;
    }
  }

  function questionRecords(run, signal) {
    const section = element("div");
    const load = button("查看逐题记录", async () => {
      load.disabled = true;
      try {
        await renderRunDetail(run, section, signal);
      } catch (error) {
        if (signal.aborted) return;
        load.disabled = false;
        section.replaceChildren(element("span", "fp-error", error.message), load);
      }
    });
    section.append(load);
    return section;
  }

  function showTimeline(target) {
    timelineRead?.abort();
    const { signal } = timelineRead = new AbortController();
    const work = focusTarget?.judged_run_id;
    if (Number.isSafeInteger(work) && work > 0) {
      const link = button(`通知依据 · 人工评审作品 #${work}`, () => openWork({ ...target, work_id: work }, signal), "outline");
      link.id = focusTarget.origin_run_id > 0 ? "fp-origin-work" : "fp-origin";
      fp("detail").insertBefore(link, fp("detail").firstElementChild);
    }
    if (Number.isSafeInteger(focusTarget?.origin_run_id) && focusTarget.origin_run_id > 0) {
      const origin = element("section", "fp-origin");
      const detail = fp("detail");
      detail.insertBefore(origin, detail.firstElementChild);
      void showOrigin(origin, focusTarget, signal);
    }
    const params = { group_id: target.group_id, model: target.model };
    const timeline = element("section", "fp-stack");
    timeline.id = "fp-timeline";
    const entries = element("div");
    const footer = element("div", "fp-bar");
    timeline.append(element("h3", "", "证据时间线"), entries, footer);
    fp("detail").append(timeline);

    async function loadPage(before) {
      footer.textContent = "正在读取证据…";
      try {
        const { records, next } = await historyPage(params, before, signal);
        if (signal.aborted) return;
        for (const run of records) {
          if (key(run) !== key(target)) continue;
          const row = runSummary(run, true);
          if (["error", "timeout", "cancelled"].includes(run.status)) row.append(questionRecords(run, signal));
          row.append(button(`查看第 #${run.id} 轮`, () => showHistory({ ...params, before_id: run.id + 1 })));
          entries.append(row);
        }
        footer.textContent = entries.children.length ? "" : "暂无检测记录";
        if (next) footer.append(button("加载更早证据", () => loadPage(next), "outline"));
      } catch (error) {
        if (signal.aborted) return;
        footer.replaceChildren(element("span", "fp-error", `证据读取失败：${error.message}`), button("重试", () => loadPage(before)));
      }
    }
    void loadPage();
  }

  function selectTarget(target) {
    selectedKey = key(target);
    for (const item of fp("targets").children) item.setAttribute("aria-pressed", String(item.dataset.target === selectedKey));
    const detail = fp("detail");
    detail.hidden = false;
    detail.replaceChildren(element("h3", "", "当前组合"), targetRow(target));
    showTimeline(target);
  }

  function queueItem(t) {
    const item = button("", () => selectTarget(t));
    item.className = "fp-run fp-queue-item";
    item.dataset.target = key(t);
    item.setAttribute("aria-controls", "fp-detail");
    const stage = exhausted(t) ? "计划额度耗尽" : t.paused ? "人工暂停" : t.running_recovery_id ? "执行中" : "";
    item.append(element("strong", "", groupName(t)), element("span", "", t.model),
      element("span", "fp-status", [state(t), stage].filter(Boolean).join(" · ")));
    if (t.last_status) item.append(element("span", "field-note", `最近一轮 · ${fingerprintRunStatus(t.last_status)}`));
    return item;
  }

  function renderTargets() {
    const station = fp("station").value, model = fp("model").value;
    const accepts = states.get(fp("state").value);
    const filtered = snapshot.targets.filter(t => focusTarget ? key(t) === key(focusTarget) :
      (!recovery || needsReview(t)) && (!station || String(t.station_id) === station) && (!model || t.model === model) && (!accepts || accepts(t)));
    const list = fp("targets");
    timelineRead?.abort();
    fp("detail").hidden = true;
    fp("detail").replaceChildren();
    list.replaceChildren(...filtered.map(recovery ? queueItem : targetRow));
    if (recovery && filtered.length) selectTarget(filtered.find(t => key(t) === selectedKey) || filtered[0]);
    const focus = focusTarget ? `已定位 ${groupName(focusTarget)} · ${focusTarget.model} · ` : "";
    fp("matches").textContent = focus + (filtered.length ? `共 ${filtered.length} 个组合` : "暂无符合条件的组合");
    if (focusTarget && !filtered.length) {
      const { group_id, model } = focusTarget;
      list.append(button("查看组合历史", () => showHistory({ group_id, model })));
      if (recovery) {
        fp("detail").hidden = false;
        fp("detail").append(element("p", "field-note", "当前组合已不在概览中，仅展示历史记录。"));
        showTimeline(focusTarget);
      }
    }
  }

  function options(name, title, entries) {
    const node = fp(name);
    const previous = node.value;
    node.replaceChildren(new Option(title, ""), ...[...entries].map(([id, text]) => new Option(text, id)));
    node.value = entries.has(previous) ? previous : "";
  }

  function render() {
    const { policy: p, targets, used, ordinary, requests, estimate_usd, unknown_costs, quality_policy } = snapshot;
    const quality = qualityLabels[quality_policy];
    fp("policy-title").textContent = `自动检测${p.enabled ? "已开启" : "已关闭"} · ${p.all_clients ? "全部中转业务" : "仅 Codex CLI"}`;
    const counts = recovery ? ["避让中", "恢复观察中", "计划额度耗尽", "人工暂停"] : ["待测", "疑似降智", "避让中"];
    const metrics = [["今日自动轮数", `${used}/${p.daily_limit}`], ["全局剩余", `${Math.max(0, p.daily_limit - used)} 轮`],
      ["普通已用 / 上限", `${ordinary}/${ordinaryLimit(p)}`], ...counts.map(name => [name, targets.filter(states.get(name)).length])];
    fp("metrics").replaceChildren(...metrics.map(([label, value]) => {
      const cell = element("div");
      cell.append(element("span", "field-note", label), element("strong", "", value));
      return cell;
    }));
    fp("expense").textContent = `今日指纹请求 ${requests} 次 · 已知估算 ${estimate_usd || "0"} USD · 未知费用 ${unknown_costs} 笔。`;
    fp("thresholds").textContent = `首位置信度 ≥${p.confidence_percent}% · ${p.window_hours} 小时内连续异常 ${p.mismatch_threshold} 次避让，连续匹配 ${p.recovery_threshold} 次恢复。`;
    fp("routing").textContent = `质量策略：${quality || "未知"}。` +
      (p.enabled ? "" : "已保留的避让不参与选路，手动结果只留历史。") + (channels ? "" : "路由影响读取失败，请刷新。");
    fp("target-title").textContent = recovery ? "异常排查 · 避让与恢复" : "组合概览";
    const visible = targets.filter(t => !recovery || needsReview(t) || (focusTarget && key(t) === key(focusTarget)));
    const stationNames = new Map(stations.map(station => [station.id, station.name]));
    options("station", "全部站点", new Map(visible.map(t => [String(t.station_id), stationNames.get(t.station_id) || `站点 #${t.station_id}`])));
    options("model", "全部模型", new Map(visible.map(t => [t.model, t.model])));
    options("state", "全部状态", new Map([...states.keys()].filter(name => !recovery || counts.includes(name) || ["疑似降智", "最近失败", "不可用", "未收录或校准不可用"].includes(name)).map(name => [name, name])));
    renderTargets();
    fp("management").hidden = false;
  }

  function leave() {
    read?.abort();
    timelineRead?.abort();
    if (!approval?.data.policy) {
      if (dialog.open) dialog.close();
      approval = null;
    }
    snapshot = null;
    fp("management").hidden = true;
  }

  function clearFilters() {
    focusTarget = null;
    for (const id of ["station", "model", "state"]) fp(id).value = "";
  }

  function load(tab, target, initialPackage) {
    recovery = tab === "recovery";
    selectedKey = null;
    clearFilters();
    focusTarget = target;
    return refresh(null, initialPackage);
  }

  async function refresh(change, initialPackage, savedPolicy) {
    leave();
    const { signal } = read = new AbortController();
    message(change ? "正在提交…" : "正在读取自动检测信息…");
    let saved = false;
    try {
      // Never abort or replay a write on navigation. A returning reader waits for it to finish.
      if (change) {
        writing = request(change.path, change.data);
        try { await writing; } finally { writing = null; }
        saved = true;
      } else if (writing) await writing.catch(() => {});
      if (signal.aborted) return;
      const [data, routing, pkg] = await Promise.all([
        savedPolicy || get(api + "policy", signal),
        get("/api/codex/routes", signal).catch(() => null),
        initialPackage === undefined ? get(api + "package", signal).catch(() => null) : initialPackage,
      ]);
      if (signal.aborted) return;
      if (!Number.isSafeInteger(data?.policy?.revision)) throw new Error("缺少有效的策略版本。");
      renderLibrary(pkg);
      snapshot = { ...data, ready: Boolean(pkg?.enabled), targets: data.targets || [] };
      channels = indexChannels(routing?.routes);
      render();
      message(saved ? `已${change.title}。` : "");
    } catch (error) {
      if (signal.aborted) return;
      const status = saved ? "操作已提交，但刷新失败" : change ? "操作未确认，请先刷新核对" : "自动检测信息读取失败";
      message(`${status}：${error.message}`, true);
    }
  }

  function confirmChange(title, notes, data) {
    if (!(data.policy ? editing : snapshot) || writing || dialog.open) return;
    const path = data.policy ? api + "policy" : data.action ? api + "action" : "/api/codex/quality/override";
    approval = { title, path, data };
    fp("approval-title").textContent = title;
    fp("approval-detail").replaceChildren(...notes.map((text, i) => element("p", i === notes.length - 1 ? "fp-warning" : "", text)));
    fp("release-field").hidden = data.action !== "release";
    fp("release-reason").value = "";
    fp("ack-label").textContent = data.action === "release" ? "已核对目标、当前状态和最近结果，确认解除后可能重新参与中转" :
      data.fingerprint ? "确认只放行指纹限制" : "我已了解选路影响和额外请求的费用风险";
    fp("ack").checked = false;
    fp("apply").disabled = true;
    fp("apply").textContent = `确认${title}`;
    dialog.showModal();
  }

  function checkApproval() {
    const release = approval?.data.action === "release";
    const valid = ["verified", "false_positive", "unsupported", "other"].includes(fp("release-reason").value);
    fp("apply").disabled = !dialog.open || !approval || !fp("ack").checked || (release && !valid);
    return !fp("apply").disabled;
  }

  fp("apply").addEventListener("click", () => {
    if (!checkApproval() || writing) return;
    if (approval.data.policy) {
      dialog.close();
      void openSettings(editing.signal, approval);
      return;
    }
    if (approval.data.action === "release") approval.data.reason = fp("release-reason").value;
    void refresh(approval);
  });
  fp("ack").addEventListener("change", checkApproval);
  fp("release-reason").addEventListener("change", checkApproval);
  fp("dismiss").addEventListener("click", () => dialog.close());
  fp("enabled").addEventListener("change", preview);
  fp("clients").addEventListener("change", preview);
  fp("save").addEventListener("click", confirmPolicy);
  fp("reset").addEventListener("click", reset);
  fp("clear-filters").addEventListener("click", () => { clearFilters(); renderTargets(); });
  for (const id of ["station", "model", "state"]) fp(id).addEventListener("change", () => {
    focusTarget = null;
    renderTargets();
  });
  return { load, refresh, leave, openSettings };
}
