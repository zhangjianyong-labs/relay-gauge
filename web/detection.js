"use strict";

{
  const reviewPanel = byId("preview-review");
  const reviewLabel = byId("preview-judgment");
  const reviewMessage = byId("preview-review-message");
  const reviewButtons = { pass: byId("preview-pass"), fail: byId("preview-fail") };
  const navigationButtons = { previous: byId("preview-previous"), next: byId("preview-next") };
  const fingerprintPanel = byId("preview-fingerprint");
  const fingerprintDetails = byId("preview-fingerprint-details");
  const fingerprintStatus = byId("preview-fingerprint-status");
  const fingerprintGroup = byId("preview-fingerprint-group");
  const fingerprintModel = byId("preview-fingerprint-model");
  const fingerprintRoute = byId("preview-fingerprint-route");
  const fingerprintPackage = byId("preview-fingerprint-package");
  const fingerprintStart = byId("preview-fingerprint-start");
  const fingerprintCancel = byId("preview-fingerprint-cancel");
  const fingerprintMessage = byId("preview-fingerprint-message");
  const fingerprintHistory = byId("preview-fingerprint-history");
  const fingerprintResult = byId("preview-fingerprint-result");
  const savingReviews = new Set();
  let fingerprintRequest;
  let fingerprintTimer;
  let currentReview;

  function setMessage(label = "", error = false) {
    reviewMessage.textContent = label;
    reviewMessage.hidden = !label;
    reviewMessage.classList.toggle("is-error", error);
  }

  function setFingerprintMessage(label = "", error = false) {
    fingerprintMessage.textContent = label;
    fingerprintMessage.hidden = !label;
    fingerprintMessage.classList.toggle("is-error", error);
  }

  function submissionID() {
    if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
    const seed = `${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`.replace(/[^a-f0-9]/g, "");
    return `${seed.slice(0, 8).padEnd(8, "0")}-${seed.slice(8, 12).padEnd(4, "0")}-4${seed.slice(12, 15).padEnd(3, "0")}-8${seed.slice(15, 18).padEnd(3, "0")}-${seed.slice(18, 30).padEnd(12, "0")}`;
  }

  function fingerprintStatusLabel(run) {
    if (!run) return "未运行";
    if (run.status === "queued") return "排队中";
    if (run.status === "running") return run.cancel_requested ? "正在取消" : "采样中";
    if (run.status === "success") return "已完成";
    return "未得到排名";
  }

  function fingerprintElapsed(run) {
    const started = Date.parse(run.started_at || run.created_at);
    const finished = Date.parse(run.finished_at || new Date().toISOString());
    if (!Number.isFinite(started) || !Number.isFinite(finished)) return "—";
    return `${Math.max(0, ((finished - started) / 1000)).toFixed(1)} 秒`;
  }

  function fingerprintRouteLabel(route) {
    const mode = route?.mode === "direct" ? "直连" : route?.mode === "proxy" ? "代理 " + (route.name || route.node_id || "未采集") : "未采集";
    const node = route?.node_name && route.node_name !== route.instance_id ? ` · 节点 ${route.node_name}` : "";
    return `${mode}${node} · 实例 ${route?.instance_id || "未采集"} · API 端点 ${endpointLabel(route)}`;
  }

  function fingerprintResultData(run) {
    if (!run?.result) return null;
    try { return typeof run.result === "string" ? JSON.parse(run.result || "null") : run.result; }
    catch { return null; }
  }

  function fingerprintCost(run, result) {
    const unknown = result?.send_unknown || /是否已?发出未知/.test(run.error);
    const cost = unknown || result?.estimate_usd == null ? "未知" : result.estimate_usd + " USD";
    return { unknown, cost };
  }

  function fingerprintSourceLabel(source) {
    return { work: "作品旁证", manual: "手动", batch: "批量", first: "首次使用", count: "成功次数达标",
      expired: "有效期届满", review: "异常复核", recovery: "自动恢复" }[source] || "未知来源";
  }

  function fingerprintVerdict(verdict) {
    return { match: "匹配", mismatch: "不匹配", uncertain: "无法确定", ignored: "已忽略", error: "技术失败" }[verdict] || "无判定记录";
  }

  function calibratedRanking(result) {
    const ranking = result?.ranking;
    return result?.calibration === "calibrated" && ranking?.length && ranking.length === result.candidate_count &&
      ranking.every(({ probability }) => Number.isFinite(probability) && probability >= 0 && probability <= 1) &&
      Math.abs(ranking.reduce((sum, candidate) => sum + candidate.probability, 0) - 1) <= 1e-9;
  }

  function fingerprintPlan(plan) {
    if (!plan?.plan_id && !(plan?.plan_limit > 0)) return "";
    const end = { exhausted: "计划额度耗尽", recovered: "自动恢复成功", released: "人工解除" }[plan.plan_end];
    const usage = plan.plan_limit > 0 && Number.isInteger(plan.plan_used) &&
      `已用 ${plan.plan_used}/${plan.plan_limit} 轮 · 剩余 ${Math.max(0, plan.plan_limit - plan.plan_used)} 轮`;
    return [plan.plan_id ? `恢复计划 ${plan.plan_id}` : "恢复计划",
      plan.plan_created_ms > 0 && `创建于 ${dateLabel(plan.plan_created_ms)}`,
      plan.plan_started_ms > 0 && `开始于 ${dateLabel(plan.plan_started_ms)}`,
      plan.plan_ended_ms > 0 && `结束于 ${dateLabel(plan.plan_ended_ms)}`,
      usage, end || (plan.paused && "人工暂停"),
    ].filter(Boolean).join(" · ");
  }

  function historicalPlan(plan) {
    return [fingerprintPlan(plan), plan.affecting_run_id > 0 && `避让依据 #${plan.affecting_run_id}`,
      !plan.plan_end && plan.next_ms > 0 && `当时下次复测 ${dateLabel(plan.next_ms)}`,
    ].filter(Boolean).join(" · ");
  }

  function renderFingerprintEvidence(run, container) {
    renderFingerprintDecision(run, container);
    if (!run.actions?.length) return;
    const actions = { system: "恢复条件变化", pause: "暂停计划", resume: "继续计划", restart: "重新启动计划", release: "人工解除避让" };
    const reasons = { route_removed: "移出路由，恢复暂停", route_restored: "重新加入路由，恢复条件待复核",
      package_unavailable: "特征库未就绪，恢复暂停", model_unsupported: "模型未收录，恢复暂停",
      budget_unavailable: "当日额度不足，恢复暂停", target_unavailable: "渠道不可用，恢复暂停",
      conditions_restored: "恢复条件已满足", disabled: "自动检测关闭，恢复暂停", enabled: "自动检测开启，恢复条件待复核", verified: "其他方式确认正常", false_positive: "疑似误判", unsupported: "特征库不适用", other: "其他" };
    const list = element("div", "fp-operations");
    list.append(element("strong", "", "本轮后的管理操作"));
    for (const item of run.actions) {
      const facts = [dateLabel(item.created_at), actions[item.action] || "未知操作", reasons[item.reason],
        item.last_run_id && `${item.action === "system" ? "关联检测" : "依据最近结果"} #${item.last_run_id}`];
      list.append(element("p", "field-note", facts.filter(Boolean).join(" · ")));
      for (const [label, plan] of [["操作前", item.before], ["操作后", item.after]]) {
        const summary = plan && historicalPlan(plan);
        if (summary) list.append(element("p", "", `${label}：${summary}`));
      }
    }
    container.append(list);
  }

  function renderFingerprintDecision(run, container) {
    const d = run.decision;
    if (!d) return;
    const triggers = d.triggers?.length && `触发：${d.triggers.map(fingerprintSourceLabel).join("、")}`;
    const finished = !["queued", "running"].includes(run.status);
    const adopted = d.verdict === "match" || d.verdict === "mismatch";
    if (d.verdict || finished) {
      const reason = d.reason || (!d.verdict && run.error);
      const label = d.verdict === "ignored" ? "自动判定未采纳"
        : `本轮结论：${fingerprintVerdict(d.verdict)} · ${adopted ? "已采纳" : "未采纳"}`;
      container.append(element("p", "", reason ? `${label}：${reason}` : label));
    }
    const facts = [triggers, d.confidence_percent > 0 && `置信度阈值 ≥${d.confidence_percent}%`];
    // An ignored run can have a plan snapshot without an effective decision.
    if (d.last_run_id || (d.verdict && d.verdict !== "ignored")) {
      if (Number.isInteger(d.mismatches)) facts.push(`连续异常 ${d.mismatches} 次`);
      if (Number.isInteger(d.matches)) facts.push(`恢复匹配 ${d.matches} 次`);
      if (typeof d.avoiding === "boolean") facts.push(d.avoiding ? "当时避让中" : "当时未避让");
    }
    const summary = [...facts, historicalPlan(d)].filter(Boolean).join(" · ");
    if (summary) container.append(element("p", "field-note", summary));
  }

  function renderFingerprintResult(run, container = fingerprintResult) {
    container.replaceChildren();
    container.hidden = !run;
    if (!run) return;
    const result = fingerprintResultData(run);
    const questions = Array.isArray(result?.questions) ? result.questions : [];
    const success = questions.filter(question => question.completed).length;
    const sent = questions.filter(question => question.sent).length;
    const { unknown, cost } = fingerprintCost(run, result);
    if (container === fingerprintResult) renderFingerprintEvidence(run, container);
    if (run.status === "queued") {
      container.append(element("p", "", "正在排队等待执行…"));
    } else if (run.status === "running") {
      const current = questions.at(-1)?.status === "in_flight" ? questions.length : questions.length + 1;
      const progress = current <= 3 ? "正在采样第 " + current + "/3 题" : "正在处理采样结果";
      container.append(element("p", "", progress));
    } else if (run.status === "success") {
      renderRanking(result, run.model, container);
    } else {
      container.append(element("strong", "", run.error || "本轮未得到排名。"));
    }
    const settings = run.parameters;
    container.append(
      element("p", "", (unknown ? "请求次数未知，已记录 " : "请求 ") + sent + " 次 · 成功 " + success + " 次 · 用时 " + fingerprintElapsed(run)),
      element("p", "", "估算费用合计：" + cost + "（非账单，失败或取消仍可能计费）"),
      element("p", "field-note", (run.work_id ? "作品路线：" + fingerprintRouteLabel(run.source_route) + "；" : "") + "本轮采样路线：" + fingerprintRouteLabel(run.sampling_route)),
      element("p", "field-note", "本轮请求模型：" + (run.model || "未采集") + " · 发布包：" + (run.package_version || "未采集") + " · 价格版本：" + (run.price?.version || "未知") + " · 分组倍率：" + (run.price?.multiplier ?? "未知")),
    );
    if (settings) {
      container.append(element("p", "field-note", [settings.protocol, "reasoning.effort=" + settings.reasoning_effort,
        "max_output_tokens=" + settings.max_output_tokens, "stream=" + settings.stream, "store=" + settings.store].join(" · ")));
      if (settings.package_digest) container.append(element("p", "field-note", "特征库摘要：" + settings.package_digest));
      if (settings.question_set_sha256) container.append(element("p", "field-note", "题集 SHA-256：" + settings.question_set_sha256));
    }
    if (run.total_timeout_ms) container.append(element("p", "field-note", "排队 / 执行 / 无流时限（ms）：" + [run.queue_timeout_ms, run.total_timeout_ms, run.idle_timeout_ms].join(" / ")));
    for (const [index, question] of questions.entries()) {
      container.append(fingerprintQuestionFacts(question, index, run.model));
    }
  }

  function renderRanking(result, model, container) {
    const ranking = result?.ranking;
    if (!ranking?.length || ranking.length !== result.candidate_count) {
      container.append(element("p", "", "本轮未得到完整排名。"));
      return;
    }
    const requested = result.requested_match === "exact" ? result.requested_rank
      : !result.requested_match && model ? ranking.findIndex(candidate => candidate.id === model) + 1 : 0;
    const match = requested > 0 ? "请求模型在本轮排名第 " + requested + " 名"
      : result.requested_match === "not_in_reference" ? "请求模型未收录于参考库" : "请求模型在本轮的名次未知";
    container.append(element("p", "", match + "。参考库 " + ranking.length + " 个候选，原始分数越高排名越靠前，分数不是百分比，也不是概率。"));
    const list = element("ol", "preview-fingerprint-ranking");
    const probabilities = element("details");
    probabilities.append(element("summary", "", "参考库内概率（按全库分配，不对前三重算）"));
    const calibrated = calibratedRanking(result);
    const full = container !== fingerprintResult && ranking.length > 3 ? element("details") : null;
    if (full) full.append(element("summary", "", `完整候选排名（${ranking.length}）`));
    ranking.forEach((candidate, index) => {
      const rank = index + 1;
      const label = candidate.display_name && candidate.display_name !== candidate.id
        ? candidate.display_name + "（" + candidate.id + "）" : candidate.id;
      const name = "第 " + rank + " 名 · " + label + (rank === requested ? " · 请求模型" : "");
      const probability = calibrated ? (candidate.probability * 100).toFixed(2) + "%" : "";
      if (full) full.append(element("p", "", `${name} · 分数 ${candidate.score}` + (probability ? ` · 库内概率 ${probability}` : "")));
      if (rank > 3 && rank !== requested) return;
      const item = element("li");
      item.append(element("span", "", name), element("strong", "", String(candidate.score)));
      list.append(item);
      if (calibrated) probabilities.append(element("p", "", name + "：" + probability));
    });
    container.append(list, calibrated ? probabilities : element("p", "field-note", result.calibration === "unavailable"
      ? "无适用校准：本版本仅提供候选排序。" : "无适用校准：缺少有效的全库校准记录。"));
    if (full) container.append(full);
  }

  function fingerprintQuestionFacts(question, index, model) {
    const facts = element("div", "preview-fingerprint-question");
    const unsent = question.sent === false && !["in_flight", "send_unknown"].includes(question.status);
    const status = { completed: "成功", in_flight: "采样中", send_unknown: "发送情况未知", refused: "上游拒答", empty_answer: "缺答或无有效整数", insufficient_numbers: "数字不足",
      response_model_mismatch: "响应模型不一致", cancelled: "已取消", timeout: "超时", request_failed: "请求失败" };
    const differs = question.returned_model && question.returned_model !== model;
    const cost = question.estimate_usd == null ? "未知" : question.estimate_usd + " USD";
    const parsed = question.completed || ["insufficient_numbers", "empty_answer"].includes(question.status) || question.parsed > 0;
    facts.append(
      element("strong", "", "第 " + (question.number || index + 1) + " 题 · " + (unsent ? "未发送 · " : "") + (status[question.status] || question.error || (question.completed ? "成功" : "未完成"))),
      element("p", "", "响应模型：" + (question.returned_model || "未返回") + (differs ? "（与请求名不同，不能据此判定换模）" : "")),
      element("p", "", "解析 " + (parsed ? question.parsed ?? "未知" : "未解析") + " · 最低 " + (question.minimum_count || "未知") + " · 期望 " + (question.expected_count || "未知") + " · 耗时 " + (question.sent === false ? "—" : (question.duration_ms ?? "未知") + " ms")),
      element("p", "", "Token：输入 " + (question.input_tokens ?? "未知") + " · 缓存 " + (question.cached_tokens ?? "未知") + " · 输出 " + (question.output_tokens ?? "未知") + " · 总计 " + (question.total_tokens ?? "未知")),
      element("p", "", "估算费用：" + (unsent ? "未发送" : cost)),
    );
    return facts;
  }

  function renderFingerprint(run) {
    const current = currentReview?.run;
    fingerprintPanel.hidden = !current || current.status !== "success" || current.group_id == null;
    if (fingerprintPanel.hidden) return;
    fingerprintGroup.textContent = runGroupName(current);
    fingerprintModel.textContent = current.model || "未采集";
    fingerprintRoute.textContent = currentReview.route ? fingerprintRouteLabel(currentReview.route) : "当前路线不可用";
    fingerprintPackage.textContent = run?.package_version || "提交时冻结";
    const library = currentReview.library;
    const models = library?.models || [];
    byId("preview-fingerprint-library").textContent = library?.version
      ? `内置特征库 ${library.version} · 节点 ${library.ready_nodes}/${library.required_nodes} 就绪 · 收录 ${models.length} 个模型`
      : "内置特征库暂不可用";
    byId("preview-fingerprint-models").textContent = models.map(model => model.id).join("、");
    const history = currentReview.history || [];
    const latest = history.at(-1);
    const active = latest?.status === "queued" || latest?.status === "running";
    fingerprintStatus.textContent = fingerprintStatusLabel(latest);
    fingerprintStart.textContent = latest ? "再次发起旁证" : "发起旁证";
    fingerprintStart.disabled = active || currentReview.busy || !currentReview.history || !currentReview.enabled;
    fingerprintCancel.hidden = !active;
    fingerprintCancel.disabled = Boolean(latest?.cancel_requested || currentReview.busy);
    fingerprintCancel.textContent = "取消第 " + history.length + " 次旁证";
    for (const [index, item] of history.entries()) {
      let button = fingerprintHistory.children[index];
      if (!button) {
        button = element("button", "button button-quiet button-small");
        button.type = "button";
        button.addEventListener("click", () => {
          const selected = currentReview.history[index];
          currentReview.selected = selected.id;
          renderFingerprint(selected);
        });
        fingerprintHistory.append(button);
      }
      const saved = fingerprintResultData(item);
      const leader = item.status === "success" && saved?.ranking?.length === saved?.candidate_count ? saved?.ranking?.[0]?.id : null;
      button.textContent = ["第 " + (index + 1) + " 次", item.package_version, fingerprintStatusLabel(item), leader && "首位 " + leader].filter(Boolean).join(" · ");
      button.setAttribute("aria-current", String(item === run));
    }
    while (fingerprintHistory.children.length > history.length) fingerprintHistory.children[history.length].remove();
    const content = JSON.stringify(run);
    if (currentReview.content !== content || run?.status === "running" || !run) {
      currentReview.content = content;
      renderFingerprintResult(run);
    }
  }

  async function loadFingerprintRuns() {
    const review = currentReview;
    if (!review || document.visibilityState === "hidden") return;
    const workID = review.run.id;
    fingerprintRequest?.abort();
    fingerprintRequest = new AbortController();
    const { signal } = fingerprintRequest;
    window.clearTimeout(fingerprintTimer);
    try {
      const query = "?work_id=" + encodeURIComponent(workID);
      const [history, status] = await Promise.all([
        request("/api/model-fingerprint/runs" + query, undefined, { method: "GET", signal }),
        request("/api/model-fingerprint/status" + query, undefined, { method: "GET", signal }).catch(() => null),
      ]);
      if (signal.aborted || currentReview !== review) return;
      review.library = status?.package;
      review.route = status?.current_route;
      review.enabled = Boolean(status?.enabled && review.route);
      review.history = (history || []).filter(item => item.work_id === workID);
      const latest = review.history.at(-1);
      const selected = review.history.find(item => item.id === review.selected) || latest;
      if (!review.busy && !review.submission) setFingerprintMessage(!review.route ? "当前采样路线不可用，仍可查看历史。" : review.enabled ? "" : "特征库未就绪或旁证已停用，仍可查看历史。");
      renderFingerprint(selected);
      if ((latest?.status === "queued" || latest?.status === "running") && document.visibilityState !== "hidden") {
        fingerprintTimer = window.setTimeout(loadFingerprintRuns, 2000);
      }
    } catch (error) {
      if (currentReview === review && !signal.aborted) setFingerprintMessage(error.message, true);
    }
  }

  async function submitFingerprint(cancel) {
    const review = currentReview;
    if (!review || review.busy || (cancel ? fingerprintCancel.disabled || fingerprintCancel.hidden : fingerprintStart.disabled)) return;
    const workID = review.run.id;
    const latest = review.history.at(-1);
    const path = "/api/model-fingerprint/runs" + (cancel ? "/" + latest.id + "/cancel" : "");
    const data = { work_id: workID };
    if (!cancel) data.submission_id = review.submission ??= submissionID();
    review.busy = true;
    fingerprintStart.disabled = fingerprintCancel.disabled = true;
    setFingerprintMessage(cancel ? "正在请求取消…" : "正在提交旁证…");
    try {
      await request(path, data);
      if (currentReview !== review) return;
      review.busy = false;
      review.submission = undefined;
      review.selected = undefined;
      setFingerprintMessage();
      await loadFingerprintRuns();
    } catch (error) {
      if (currentReview !== review) return;
      review.busy = false;
      renderFingerprint(review.history.find(item => item.id === review.selected) || review.history.at(-1));
      setFingerprintMessage(error.message, true);
    }
  }

  async function readReview(review) {
    if (document.visibilityState === "hidden") return;
    review.controller?.abort();
    review.controller = new AbortController();
    const { signal } = review.controller;
    let data;
    try {
      data = await request(`/api/workbench/review?id=${review.run.id}`, undefined, { signal });
    } catch (error) {
      if (!signal.aborted) throw error;
      return;
    }
    if (currentReview !== review || signal.aborted) return;
    review.navigation = data;
    if (data.current) review.run = data.current;
    renderReview();
    return data;
  }

  function refreshReview() {
    const review = currentReview;
    if (!review || savingReviews.has(review.run.id)) return;
    void readReview(review).catch(error => {
      if (currentReview === review) setMessage(`读取相邻作品失败。${error.message}`, true);
    });
  }

  function renderNavigation(run) {
    for (const [direction, button] of Object.entries(navigationButtons)) {
      button.hidden = false;
      button.disabled = savingReviews.has(run.id) || !currentReview.navigation?.[direction];
    }
  }

  function renderReview() {
    if (!currentReview) return;
    const run = currentReview.run;
    const judgment = run.judgment;
    reviewLabel.textContent = `本作品的判断 · ${judgmentNames[judgment] || "待判断"}`;
    for (const [value, button] of Object.entries(reviewButtons)) {
      button.disabled = savingReviews.has(run.id) || judgment === value;
      button.setAttribute("aria-pressed", String(judgment === value));
    }
    renderNavigation(run);
  }

  function stopPreviewReads() {
    window.clearTimeout(fingerprintTimer);
    fingerprintRequest?.abort();
    currentReview?.controller?.abort();
  }

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") stopPreviewReads();
    else if (currentReview) {
      refreshReview();
      void loadFingerprintRuns();
    }
  });

  function showReview(run, nextReview) {
    stopPreviewReads();
    reviewPanel.hidden = run.status !== "success" || run.group_id == null;
    currentReview = reviewPanel.hidden ? null : { run, nextReview };
    fingerprintHistory.replaceChildren();
    fingerprintPanel.hidden = !currentReview;
    window.clearTimeout(fingerprintTimer);
    fingerprintDetails.open = false;
    byId("preview-fingerprint-catalog").open = false;
    setFingerprintMessage();
    setMessage();
    if (currentReview) {
      renderReview();
      refreshReview();
      renderFingerprint();
      void loadFingerprintRuns();
    }
    else {
      navigationButtons.previous.hidden = true;
      navigationButtons.next.hidden = true;
    }
  }

  function navigateReview(direction) {
    if (!currentReview) return;
    const target = currentReview.navigation?.[direction < 0 ? "previous" : "next"];
    if (target) openPreview(target, currentReview.nextReview);
  }

  async function saveReview(judgment) {
    const review = currentReview;
    if (!review || reviewButtons[judgment].disabled) return;
    const runId = review.run.id;
    review.controller?.abort();
    savingReviews.add(runId);
    setMessage("正在保存判断…");
    renderReview();
    try {
      const result = await request(`/api/runs/${runId}/judgment`, { judgment });
      review.run = { ...review.run, judgment: result.judgment };
      runs = runs.map((run) => run.id === runId ? { ...run, judgment: result.judgment } : run);
      for (const { row } of historyGroups.values()) {
        if (row?.history) row.history = row.history.map(run => run.id === runId ? { ...run, judgment: result.judgment } : run);
      }
      if (watchingGroups()) renderHistory();
      const refresh = watchingGroups() && loadState({ changed: true });
      if (currentReview === review && previewDialog.open) {
        if (review.nextReview) {
          try {
            const next = await review.nextReview();
            if (currentReview === review && previewDialog.open) {
              if (next) next();
              else setMessage("已保存判断，没有更多待评审作品。");
            }
          } catch {
            if (currentReview === review) setMessage("已保存判断，下一份作品读取失败，请从铃铛继续。", true);
          }
        } else {
          try {
            const nav = await readReview(review);
            if (nav && currentReview === review && previewDialog.open) {
              if (nav.pending) openPreview(nav.pending);
              else setMessage("已保存判断，当前历史中没有更多待判断作品。");
            }
          } catch {
            if (currentReview === review) setMessage("已保存判断，读取下一张作品失败，请重新打开预览。", true);
          }
        }
      }
      await refresh;
    } catch (error) {
      if (currentReview?.run.id === runId) setMessage(error.message, true);
    } finally {
      savingReviews.delete(runId);
      renderReview();
    }
  }

  for (const [value, button] of Object.entries(reviewButtons)) {
    button.addEventListener("click", () => void saveReview(value));
  }
  navigationButtons.previous.addEventListener("click", () => navigateReview(-1));
  navigationButtons.next.addEventListener("click", () => navigateReview(1));
  byId("preview-fingerprint-combination").addEventListener("click", () => {
    if (!currentReview) return;
    const { group_id, model } = currentReview.run;
    previewDialog.close();
    openWorkspaceFingerprint({ history: { group_id, model } });
  });
  fingerprintStart.addEventListener("click", () => void submitFingerprint(false));
  fingerprintCancel.addEventListener("click", () => void submitFingerprint(true));
  byId("detection-prompt").addEventListener("click", () => byId("prompt-dialog").showModal());
  detectionView = {
    render: renderReview,
    submissionID, fingerprintResultData, fingerprintElapsed, fingerprintCost, renderFingerprintResult,
    fingerprintSourceLabel, fingerprintVerdict, fingerprintPlan, calibratedRanking, renderFingerprintEvidence,
    showReview,
    refresh: refreshReview,
    closeReview() { stopPreviewReads(); currentReview = null; },
  };
}
