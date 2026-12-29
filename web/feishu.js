"use strict";

{
  const endpoint = "/api/notifications/feishu";
  const dialog = byId("notification-settings-dialog");
  const form = byId("feishu-robot");
  const webhook = byId("feishu-webhook");
  const secret = byId("feishu-secret");
  const clear = byId("feishu-clear");
  const message = byId("feishu-message");
  const test = byId("feishu-test");
  const remove = byId("feishu-remove");
  const save = byId("feishu-save");
  let settings;
  let removal;
  let busy = false;
  let session = 0;

  function current(id) {
    return dialog.open && session === id;
  }

  function resetInputs() {
    webhook.value = "";
    secret.value = "";
    clear.checked = false;
  }

  function updateControls() {
    const locked = busy || !settings;
    webhook.disabled = clear.disabled = save.disabled = locked;
    secret.disabled = locked || clear.checked;
    remove.disabled = locked || !settings.configured || !settings.version;
    test.disabled = locked || !settings.configured || Boolean(webhook.value || secret.value || clear.checked);
    test.title = test.disabled ? "请先保存机器人设置" : "向已保存的机器人发送一条测试消息";
  }

  function showSettings(response) {
    settings = response;
    webhook.placeholder = settings.configured ? "已设置 · 留空保留原地址" : "粘贴飞书 Webhook 地址";
    webhook.required = !settings.configured;
    secret.placeholder = settings.signed ? "已设置 · 留空保留原密钥" : "开启签名校验时填写";
    byId("feishu-clear-label").hidden = !settings.signed;
    byId("feishu-origin").textContent = settings.origin ? "已保存的工作台入口：" + settings.origin : "尚未配置机器人";
    const result = byId("feishu-result");
    result.textContent = settings.last_ms ? `最近推送：${dateLabel(settings.last_ms)} · ${settings.last_result}` : "暂无推送记录";
    result.classList.toggle("is-error", settings.last_result.includes("失败"));
  }

  async function checkRemoval(id, conflictVersion) {
    settings = null;
    message.textContent = "正在核对机器人设置…";
    try {
      const response = await request(endpoint);
      if (!current(id)) return;
      if (conflictVersion && response.version === conflictVersion) {
        message.textContent = "机器人配置已变化，本节点仍使用旧配置。请先同步配置，再重新打开通知设置。";
        return;
      }
      clear.checked = false; // 移除旧密钥的勾选不能沿用到新配置。
      showSettings(response);
      const reason = conflictVersion ? "机器人配置已变化" : "未收到移除结果";
      message.textContent = reason + (settings.configured ? "，已刷新设置，请重新确认。" : "，当前未配置机器人。");
    } catch {
      if (current(id)) message.textContent = "无法核对机器人设置，请重新打开通知设置。";
    }
  }

  async function load(path, data, success = "") {
    if (busy) return;
    const id = session;
    removal?.abort();
    busy = true;
    updateControls();
    message.classList.remove("is-error");
    message.textContent = path.endsWith("/test") ? "正在测试发送…" : "正在处理…";
    try {
      const response = await request(path, data);
      if (!current(id)) return;
      resetInputs();
      showSettings(response);
      message.textContent = success;
    } catch (error) {
      if (!current(id)) return;
      message.classList.add("is-error");
      if (data?.webhook === "" && (!error.status || error.status === 408 || error.status === 409 || error.status >= 500)) {
        await checkRemoval(id, error.status === 409 ? data.version : null);
      } else {
        message.textContent = error.message;
      }
    } finally {
      busy = false;
      if (current(id)) {
        updateControls();
      } else if (dialog.open) {
        // 重开时若上次操作仍在途，等它结束后再读，避免读到写入前的状态。
        void load(endpoint);
      }
    }
  }

  byId("notification-settings").addEventListener("click", () => {
    session++;
    removal?.abort();
    settings = null;
    resetInputs();
    if (busy) {
      updateControls();
      message.textContent = "正在读取机器人设置…";
    } else {
      void load(endpoint);
    }
  });
  dialog.addEventListener("close", () => {
    if (dialog.open) return;
    removal?.abort();
    resetInputs();
  });
  form.addEventListener("input", updateControls);
  form.addEventListener("submit", event => {
    event.preventDefault();
    const data = {};
    if (webhook.value.trim()) data.webhook = webhook.value.trim();
    if (clear.checked || secret.value.trim()) data.secret = clear.checked ? "" : secret.value.trim();
    void load(endpoint, data, "机器人设置已保存。");
  });
  test.addEventListener("click", () => void load(endpoint + "/test", {}));
  remove.addEventListener("click", async () => {
    if (removal || remove.disabled || !dialog.open) return;
    const id = session;
    const { version } = settings;
    removal = new AbortController();
    const { signal } = removal;
    const confirmed = await confirmAction({
      title: "移除飞书机器人？",
      description: "将删除已保存的机器人地址和签名密钥，本节点将停止推送。其他节点同步配置或重启后才会生效。订阅偏好仍会保留。",
      confirmText: "移除机器人", risk: "danger", signal,
    });
    removal = null;
    if (confirmed && !signal.aborted && current(id) && !remove.disabled && settings.version === version) {
      await load(endpoint, { webhook: "", version }, "已移除机器人。请及时同步其他节点的配置。");
      if (current(id) && document.activeElement === document.body) {
        (remove.disabled ? webhook : remove).focus();
      }
    }
  });
}
