"use strict";

{
  // A route status poll can rebuild the surrounding panel while a draft is open.
  // Never carry a draft across a station or configuration version change.
  let draft;
  window.renderProbeBudget = (site, request, readEgress) => {
    if (!site.endpoint_id) return document.createDocumentFragment();
    const {station_id, config_version} = site;
    if (draft?.station_id === station_id && draft.config_version === config_version) return draft.panel;
    const panel = element("details", "eg-rank");
    draft = {station_id, config_version, panel};
    const presets = {saving: "节省", balanced: "均衡", performance: "性能优先", custom: "自定义"};
    const saved = site.budget || {preset: "balanced", minutes: 5, screen: 40, formal: 6, catalog: 180};
    const title = element("summary", "", `本站探测预算 · ${presets[saved.preset]} · 每 ${saved.minutes} 分钟`);
    const select = element("select");
    select.setAttribute("aria-label", "本站探测预算");
    for (const [id, name] of Object.entries(presets)) select.add(new Option(name, id));
    select.value = saved.preset;
    const fields = element("div", "eg-controls");
    const inputs = {};
    for (const [id, label, min, max] of [["minutes", "周期（分钟）", 1, 1440], ["screen", "初筛组合", 2, 1000],
        ["formal", "正式组合", 2, 1000], ["catalog", "常规目录请求", 1, 10000]]) {
      const control = element("label", "", label);
      const input = element("input");
      Object.assign(input, {type: "number", required: true, min, max, value: saved[id]});
      inputs[id] = input;
      control.append(input);
      fields.append(control);
    }
    const estimate = element("p", "field-note");
    estimate.setAttribute("role", "status");
    const save = element("button", "button secondary", "保存本站预算");
    save.type = "button";
    save.disabled = true;
    panel.append(title, select, fields, estimate, save,
      element("small", "", "仅本实例、本站生效。按当前候选估算每轮请求，不含故障与恢复的紧急额度。"));
    let timer, revision = 0, saving = false, approved;
    function preview() {
      if (saving) return;
      const version = ++revision;
      clearTimeout(timer);
      save.disabled = true;
      fields.hidden = select.value !== "custom";
      if (!panel.open) return;
      const budget = {preset: select.value};
      if (!fields.hidden) {
        for (const [id, input] of Object.entries(inputs)) {
          if (!input.validity.valid) {
            estimate.textContent = `请输入 ${input.min} 至 ${input.max} 之间的整数。`;
            return;
          }
          budget[id] = input.valueAsNumber;
        }
      }
      estimate.textContent = "正在估算请求量…";
      timer = setTimeout(async () => {
        try {
          const p = await request("/api/probe-budget", {station_id, config_version, budget, save: false});
          if (revision !== version) return;
          estimate.textContent = `预计初筛 ${p.headers} 次，正式比较 ${p.combinations} 条组合，常规目录 ${p.requests} 次。` +
            (p.insufficient ? "预算不足，无法完整比较必要分组，将保留原排名。" :
              p.combinations ? `含 ${p.optional} 个普通分组。` : "暂无可比较的组合或分组。");
          approved = budget;
          save.disabled = false;
        } catch (error) {
          if (revision === version) estimate.textContent = error.message;
        }
      }, 200);
    }
    panel.addEventListener("toggle", preview);
    select.addEventListener("change", preview);
    fields.addEventListener("input", preview);
    save.addEventListener("click", async () => {
      if (saving || save.disabled) return;
      saving = save.disabled = select.disabled = true;
      for (const input of Object.values(inputs)) input.disabled = true;
      try {
        await request("/api/probe-budget", {station_id, config_version, budget: approved, save: true});
        estimate.textContent = "本站探测预算已保存。";
        await readEgress();
      } catch (error) {
        estimate.textContent = error.message;
        save.disabled = false;
      } finally {
        saving = select.disabled = false;
        for (const input of Object.values(inputs)) input.disabled = false;
      }
    });
    return panel;
  };
}
