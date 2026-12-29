"use strict";

const fingerprintNotificationTitles = {
  fingerprint_avoided: "模型指纹 · 已触发避让",
  fingerprint_recovered: "模型指纹 · 自动恢复成功",
  fingerprint_exhausted: "模型指纹 · 恢复计划额度耗尽",
  fingerprint_budget: "模型指纹 · 每日自动检测额度不足",
  fingerprint_unsupported: "模型指纹 · 特征库不再收录该模型，恢复已暂停",
  fingerprint_released: "模型指纹 · 已人工解除避让",
  fingerprint_paused: "模型指纹 · 因质量问题已暂停转发",
  fingerprint_fallback: "模型指纹 · 优先模式使用异常渠道兜底",
  fingerprint_grant_expired: "模型指纹 · 渠道临时放行已到期",
};

{
  const root = byId("notifications");
  const bell = byId("notification-bell");
  const count = byId("notification-count");
  const panel = byId("notification-panel");
  const list = byId("notification-list");
  const status = byId("notification-status");
  const more = byId("notification-more");
  const readAll = byId("notification-read-all");
  const toasts = byId("notification-toasts");
  const endpoint = "/api/notifications";
  const titles = { success: "鹈鹕测试完成", error: "鹈鹕测试失败", timeout: "鹈鹕测试超时" };
  const views = ["pending", "exceptions", "all"];
  const historyAttempts = 3;
  let view = "pending";
  let items = [];
  // Shared deltas may already include IDs beyond the local summary.
  let cursor;
  let latest;
  let unread;
  let judged;
  let timer;
  let polling = false;
  let pending = false;
  let reconcile = { remaining: historyAttempts };
  let listVersion = 0;
  let refreshNeeded = true;

  function setStatus(message) {
    if (reconcile?.remaining === 0) message = "未读数未能更新，请重新打开铃铛重试。" + message;
    status.textContent = message;
    status.hidden = !message;
  }

  function closePanel() {
    panel.hidden = true;
    bell.setAttribute("aria-expanded", "false");
  }

  async function markRead(id, all = false) {
    try {
      if (all) await request(endpoint + "/read-all", { through_id: id });
      else await request(endpoint + "/" + id + "/read", {});
      refreshNeeded = true;
      void poll();
    } catch (error) {
      if (panel.hidden) showActionMessage("通知未能标为已读。" + error.message, true);
      else setStatus("通知未能标为已读。" + error.message);
    }
  }

  async function nextReview() {
    void poll();
    const page = await request(endpoint + "?view=pending");
    return page.items.length ? () => void openItem(page.items[0]) : null;
  }

  async function openLinkedNotification() {
    const match = /^#notification=([1-9]\d*)$/.exec(window.location.hash);
    if (!match) return;
    try {
      const page = await request(endpoint + "?id=" + match[1]);
      if (window.location.hash !== match[0]) return;
      if (!page.items.length) throw new Error("该通知不存在。");
      await openItem(page.items[0]);
      if (window.location.hash === match[0]) window.history.replaceState(null, "", "/");
    } catch (error) {
      showActionMessage("打开通知失败。" + error.message, true);
    }
  }

  async function openItem(item) {
    closePanel();
    bell.focus({ preventScroll: true });
    if (!item.read) void markRead(item.id);
    const run = item.run;
    if (Object.hasOwn(fingerprintNotificationTitles, item.event)) {
      openWorkspaceFingerprint({ recovery: item.event === "fingerprint_budget" ? {} : {
        station_id: run.station_id, group_id: run.group_id, model: run.model,
        origin_run_id: item.event === "fingerprint_grant_expired" ? item.origin_run_id || 0 : run.id,
        judged_run_id: ["fingerprint_fallback", "fingerprint_grant_expired"].includes(item.event) ? item.judged_run_id : 0,
      } });
      return;
    }
    if (item.event === "route_unavailable" || item.event === "quality_paused" || item.event === "recovery_exhausted") {
      openWorkspaceRoute(run.model);
      return;
    }
    if (run.status === "success" && item.result !== "fail") {
      openPreview(run, nextReview);
      return;
    }
    openWorkspaceDetection({ ...run, run_id: run.id }, bell, "原页面");
  }

  function itemButton(item) {
    const run = item.run;
    const button = element("button", "notification-item");
    button.type = "button";
    button.dataset.unread = String(!item.read);
    button.addEventListener("click", () => void openItem(item));
    const details = [dateLabel(item.created_ms)];
    if (item.event === "route_unavailable") {
      button.dataset.status = "error";
      button.append(element("strong", "", "模型路由 · 无可用渠道"),
        element("span", "", run.model), element("small", "", details[0] + " · 查看模型与接入"));
      return button;
    }
    if (Object.hasOwn(fingerprintNotificationTitles, item.event)) {
      button.dataset.status = item.result === "resolved" ? "success" : "error";
      const target = item.event === "fingerprint_budget" ? "当日合并提醒 · 上海时间" : runTitle(run) + " · " + run.model;
      button.append(element("strong", "", fingerprintNotificationTitles[item.event]),
        element("span", "", target), element("small", "", details[0] + " · 查看异常与避让"));
      return button;
    }
    button.dataset.status = item.result === "fail" ? "error" : run.status;
    if (pelicanReasons[item.event]) details.push(pelicanReasons[item.event]);
    if (item.round === 2) details.push("再次提醒");
    if (Number.isFinite(item.duration_ms)) details.push("耗时 " + durationLabel(item.duration_ms));
    if (run.error) details.push(run.error);
    let title = titles[run.status];
    if (item.event === "quality_paused") title = "因质量暂停转发 · 无可用渠道";
    else if (item.event === "recovery_exhausted") {
      title = "恢复额度耗尽 · " + (item.result === "fail" ? "仍不过关" : titles[run.status]);
      details.push("前往模型与接入处理计划");
    } else if (run.status === "success") {
      title = run.judgment ? (run.judgment === "pass" ? "已过关" : "不过关") : item.pending ? "待评审" : "历史作品 · 未评审";
    }
    button.append(element("strong", "", title),
      element("span", "", runTitle(run) + " · " + run.model),
      element("small", "", details.join(" · ")));
    return button;
  }

  function toast(item) {
    const node = element("div", "notification-toast");
    const button = itemButton(item);
    const close = element("button", "notification-close", "✕");
    close.type = "button";
    close.setAttribute("aria-label", "关闭提醒");
    node.append(button, close);
    node.addEventListener("click", () => node.remove());
    toasts.prepend(node);
    if (toasts.childElementCount > 3) toasts.lastElementChild.remove();
    window.setTimeout(() => node.remove(), 5000);
  }

  async function loadPage(append = false) {
    const version = ++listVersion;
    more.disabled = true;
    if (!items.length) setStatus("正在读取通知…");
    try {
      const path = endpoint + "?view=" + view + (append ? "&before=" + items.at(-1).id : "");
      const page = await request(path);
      if (version !== listVersion) return;
      if (!append) {
        list.replaceChildren();
        items = [];
        refreshNeeded = false;
        panel.scrollTop = 0;
      }
      items.push(...page.items);
      list.append(...page.items.map(itemButton));
      more.hidden = !page.more;
      setStatus(items.length ? "" : "暂无通知");
      readAll.disabled = !unread;
    } catch (error) {
      if (version === listVersion) setStatus("读取通知失败。" + error.message);
    } finally {
      if (version === listVersion) more.disabled = false;
    }
  }

  async function poll(snapshot, { refresh = false, reviewed = false } = {}) {
    // A changed judgment can leave all three summary fields unchanged.
    if (refresh || reviewed) {
      listVersion++;
      refreshNeeded = true;
    }
    if (refresh) reconcile = { remaining: historyAttempts };
    window.clearTimeout(timer);
    if (document.visibilityState === "hidden") return;
    if (polling) {
      pending = true;
      return;
    }
    polling = true;
    const history = reconcile?.remaining ? reconcile : null;
    let summary;
    try {
      summary = history || !snapshot ? await request(endpoint + "/summary", undefined, { refresh: !!history }) : snapshot;
      // A later open may have requested another reconciliation in flight.
      if (history === reconcile) reconcile = null;
      if (summary.latest_id !== latest) window.relaygaugeDesktop?.seen(summary.latest_id);
      if (summary.latest_id !== latest || summary.unread !== unread || summary.judged !== judged) refreshNeeded = true;
      latest = summary.latest_id;
      judged = summary.judged;
      unread = summary.unread;
      count.hidden = !unread;
      count.textContent = unread > 99 ? "99+" : String(unread);
      bell.setAttribute("aria-label", unread ? "站内通知，" + unread + " 条未读" : "站内通知");
      readAll.disabled = !unread;
      // The first successful poll establishes a baseline without replaying history.
      cursor ??= latest;
      while (cursor < latest && document.visibilityState !== "hidden") {
        const page = await request(endpoint + "?after=" + cursor + "&view=all");
        for (const item of page.items) {
          cursor = item.id;
          if (!item.read && panel.hidden && (item.result !== "success" || item.pending)) toast(item);
        }
        if (page.blocked) throw new Error("等待较早通知提交");
        if (!page.more || !page.items.length) {
          cursor = Math.max(cursor, latest);
          break;
        }
      }
      if (!panel.hidden && refreshNeeded) await loadPage();
    } catch {
      if (history && history === reconcile && --history.remaining === 0) {
        setStatus("");
        return;
      }
      // Once reconciled, retry a failed delta without reloading shared history.
      if (document.visibilityState !== "hidden") timer = window.setTimeout(() => poll(summary), 5000);
    } finally {
      polling = false;
      if (pending) {
        pending = false;
        void poll();
      }
    }
  }

  bell.addEventListener("click", () => {
    if (!panel.hidden) return closePanel();
    toasts.replaceChildren();
    panel.hidden = false;
    bell.setAttribute("aria-expanded", "true");
    void poll(undefined, { refresh: true });
  });
  for (const name of views) {
    byId("notification-" + name).addEventListener("click", () => {
      view = name;
      for (const tab of views) byId("notification-" + tab).setAttribute("aria-pressed", String(tab === view));
      items = [];
      list.replaceChildren();
      more.hidden = true;
      void loadPage();
    });
  }
  readAll.addEventListener("click", () => void markRead(cursor, true));
  more.addEventListener("click", () => void loadPage(true));
  document.addEventListener("click", event => {
    if (!root.contains(event.target)) closePanel();
  });
  document.addEventListener("keydown", event => {
    if (event.key === "Escape" && !panel.hidden) {
      closePanel();
      bell.focus();
    }
  });
  window.relaygaugeBellUpdate = poll;
  document.addEventListener("visibilitychange", () => {
    if (!watchingGroups() || !workVersions?.notifications) void poll();
  });
  window.addEventListener("hashchange", openLinkedNotification);
  void openLinkedNotification();
  void poll();
}

{
  const endpoint = "/api/notifications/subscriptions";
  const dialog = byId("notification-settings-dialog");
  const message = byId("notification-settings-message");
  const channels = { browser: "浏览器桌面通知", feishu: "飞书通知" };
  const events = {
    ...pelicanTriggers,
    auto_failed: "自动任务最终失败或超时", quality_paused: "因质量暂停转发", recovery_exhausted: "恢复额度耗尽",
    manual: "手动检测成功", manual_failed: "手动检测失败或超时",
    ...fingerprintNotificationTitles,
  };

  function checkbox(name, title, checked) {
    const label = element("label");
    const input = element("input");
    input.type = "checkbox";
    input.value = name;
    input.checked = checked;
    label.append(input, element("span", "", title));
    return label;
  }

  for (const [channel, title] of Object.entries(channels)) {
    const form = byId("notification-" + channel);
    form.addEventListener("submit", async event => {
      event.preventDefault();
      const [enabled, ...choices] = form.querySelectorAll("input");
      const selected = choices.filter(input => input.checked).map(input => input.value);
      const save = form.querySelector("button");
      const status = form.querySelector(".action-message");
      save.disabled = true;
      status.textContent = "正在保存…";
      status.classList.remove("is-error");
      try {
        await request(endpoint, { channel, enabled: enabled.checked, events: selected });
        status.textContent = title + "订阅已保存。";
      } catch (error) {
        status.textContent = error.message;
        status.classList.add("is-error");
      } finally {
        save.disabled = false;
      }
    });
  }

  byId("notification-settings").addEventListener("click", async () => {
    message.hidden = false;
    message.textContent = "正在读取通知设置…";
    for (const channel of Object.keys(channels)) byId("notification-" + channel).replaceChildren();
    dialog.showModal();
    try {
      const settings = await request(endpoint);
      for (const [channel, title] of Object.entries(channels)) {
        const sub = settings[channel];
        const choices = element("div", "notification-events");
        for (const [name, label] of Object.entries(events)) choices.append(checkbox(name, label, sub.events.includes(name)));
        const save = element("button", "button button-outline button-small", "保存" + title);
        save.type = "submit";
        const status = element("span", "action-message");
        status.setAttribute("role", "status");
        const actions = element("div", "modal-actions");
        actions.append(status, save);
        byId("notification-" + channel).replaceChildren(checkbox(channel, "启用" + title, sub.enabled), choices, actions);
        if (channel === "browser") window.relaygaugeDesktop?.attach(byId("notification-browser"));
      }
      message.hidden = true;
    } catch (error) {
      message.textContent = error.message;
    }
  });
}
