(() => {
  const sources = { manual: '手动添加', 'manual-input': '手动录入', api: '原 API', generation: '旧生成地址' };
  const origin = e => e.sources.map(s => sources[s] || `官网：${s}`).join('、');
  const statuses = {
    replacing: '换址验证未完成，可删除后重新操作', pending: '待确认', revoked: '已撤销', removed: '官网已移除', conflict: '请先核对绑定账号',
    failed_catalog: '目录为空或读取失败，请检查地址和凭据', failed_redirect: '上游返回重定向，未跟随',
    failed_credentials: '本站无可用分组凭据', failed_egress: '当前出口不可用', failed_pending: '验证未完成',
    duplicate: '重复地址，仅兼容原入口', local: '本地兼容入口', unreachable: '暂时无法解析', unsafe: '地址不安全',
  };
  const identity = e => ({ id: e.id, version: e.version });
  const note = text => element('p', 'field-note', text);
  function button(label, run, primary = false) {
    const b = element('button', `button button-small ${primary ? 'button-primary' : 'button-outline'}`, label);
    b.type = 'button';
    b.addEventListener('click', run);
    return b;
  }

  window.relaygaugeStationEndpoints = async (root, station) => {
    const panel = element('div', 'endpoint-stack');
    const message = element('div', 'endpoint-result');
    message.setAttribute('role', 'status');
    root.replaceChildren(panel);
    const send = (action, data) => request('/api/station-endpoints', { station_id: station.id, action, ...data });
    async function run(work) {
      if (panel.inert) return;
      panel.inert = true;
      message.textContent = '处理中…';
      try { await work(); } catch (err) { message.textContent = err.message; }
      finally { panel.inert = false; }
    }

    function add(editor) {
      const input = element('textarea');
      input.rows = 3;
      input.placeholder = 'https://api.example/v1';
      input.setAttribute('aria-label', 'API 基础地址，每行一个');
      const review = element('div', 'endpoint-stack');
      input.addEventListener('input', () => review.replaceChildren());
      const preview = button('去重预览', () => run(async () => {
        const addresses = input.value.split('\n').map(s => s.trim()).filter(Boolean);
        const result = await send('preview', { addresses });
        message.textContent = '';
        showReview(review, result.preview);
      }));
      editor.replaceChildren(note('输入一个或多个公开 HTTPS 基础地址，每行一个。'), input, preview, review);
      input.focus();
    }

    function showReview(box, rows, target = {}) {
      box.replaceChildren(
        note(`${station.name} · 允许所有共库实例向勾选的地址发送分组凭据，读取模型目录。`),
        note('验证通过后可用于探测、检测与中转，不代表已取得全站资格。'),
      );
      const choices = [];
      const submit = button('授权并验证', () => run(async () => {
        const results = [];
        for (const { check, row } of choices) {
          if (panel.isConnected === false) return;
          if (!check.checked) continue;
          try {
            const result = await send('authorize', { ...target, base_url: row.base_url, review: row.review });
            results.push(`${row.base_url}：${result.message}`);
          } catch (err) { results.push(`${row.base_url}：${err.message}`); }
        }
        await load(results.join('\n'));
      }), true);
      submit.disabled = true;
      for (const row of rows) {
        if (row.problem) { box.append(note(row.problem)); continue; }
        const label = element('label', 'endpoint-review');
        const check = element('input');
        check.type = 'checkbox';
        check.addEventListener('change', () => { submit.disabled = !choices.some(item => item.check.checked); });
        choices.push({ check, row });
        const title = `${row.base_url} · ${origin(row)} · ${row.cross_origin ? '跨域' : '同域'}${row.existing ? ' · 已有同址记录' : ''}${row.duplicates ? ` · 重复 ${row.duplicates} 条` : ''}`;
        label.append(check, element('span', row.cross_origin ? 'endpoint-cross' : '', title));
        box.append(label);
      }
      if (choices.length) box.append(submit);
    }

    function impact(view, e) {
      const backups = view.backups > 0 ? `仍有 ${view.backups} 个合格备用组合` : '无合格备用组合';
      return `变更影响全部实例。${e.base_url}\n本实例${view.current === e.id ? `已选择此端点，排除该端点的所有出口后${backups}` : '未选择此端点'}。当前组合失效且无可用替代时将停止发送，锁定模式不会自动换线。`;
    }

    function edit(editor, view, e) {
      const name = element('input');
      name.setAttribute('aria-label', '端点名称');
      name.value = e.name;
      name.maxLength = 80;
      name.placeholder = '名称留空时显示域名与路径';
      const rename = button('保存名称', () => run(async () => {
        await send('rename', { ...identity(e), name: name.value });
        await load('名称已保存。');
      }));
      editor.replaceChildren(note('端点名称'), name, rename);
      name.focus();
      if (!e.compatibility && !e.legacy_generation) {
        const url = element('input');
        url.setAttribute('aria-label', '替换基础地址');
        url.value = e.base_url;
        const review = element('div', 'endpoint-stack');
        url.addEventListener('input', () => review.replaceChildren());
        const preview = button('预览换址', () => run(async () => {
          const result = await send('preview', { ...identity(e), addresses: [url.value.trim()] });
          message.textContent = '';
          showReview(review, result.preview, identity(e));
        }));
        editor.append(note('换址单独审核，验证通过后才替换原地址，不继承成绩。'), url, preview,
          element('div', 'endpoint-cross', impact(view, e)), review);
      }
      editor.append(button('取消编辑', () => editor.replaceChildren()));
    }

    function card(view, e) {
      const box = element('div', 'endpoint-card');
      const head = element('div', 'endpoint-row');
      head.append(element('strong', '', e.name || e.base_url.replace(/^https?:\/\//, '')));
      if (e.default) head.append(element('span', 'endpoint-badge', '默认'));
      box.append(head, element('div', 'endpoint-address', e.base_url));
      if (view.current === e.id) box.append(element('strong', view.blocked ? 'endpoint-cross' : 'endpoint-current', view.blocked ? '本实例已选 · 已阻断' : '本实例使用'));
      box.append(note([origin(e), e.enabled ? '启用' : '停用', e.authorized ? '已授权' : '未授权', e.verified ? '已验证' : '未验证'].join(' · ')));
      const status = statuses[e.status?.replace(/_disabled$/, '')];
      if (status) box.append(element('div', 'endpoint-cross', status));
      const tools = element('div', 'endpoint-row');
      const editor = element('div', 'endpoint-stack');
      const target = identity(e);
      const action = (label, name, warn = false) => tools.append(button(label, () => {
        if (warn && !window.confirm(`${label}？${impact(view, e)}`)) return;
        return run(async () => {
          const result = await send(name, target);
          await load(result.message || `已${label}`);
        });
      }));
      if (e.status !== 'replacing') tools.append(button('编辑', () => edit(editor, view, e)));
      if (e.authorized && e.status?.startsWith('failed_')) action('重试验证', 'retry');
      if (!e.authorized && !e.compatibility) tools.append(button('审核地址', () => run(async () => {
        const result = await send('preview', { ...target, addresses: [e.base_url] });
        message.textContent = '';
        showReview(editor, result.preview, target);
      })));
      if (e.enabled && !e.default) {
        action('设为默认', 'default', true);
        action('停用', 'disable', true);
      } else if (!e.enabled && e.verified && e.authorized) action('启用', 'enable');
      if (e.authorized) action('撤销授权', 'revoke', true);
      if (!e.default) action(e.legacy_generation ? '放弃旧目标' : '删除', 'delete', true);
      box.append(tools, editor);
      return box;
    }

    async function load(result = '') {
      panel.replaceChildren(message, button('刷新端点', () => run(load)));
      const view = await send('list');
      message.textContent = result;
      if (!view.active) return panel.replaceChildren();
      const editor = element('div', 'endpoint-stack');
      const discovery = element('div');
      const header = element('div', 'endpoint-row');
      const pending = view.endpoints.filter(e => e.status === 'pending').length;
      header.append(element('h4', '', '站点 API 端点'), element('span', 'endpoint-badge', `待确认 ${pending}`), button('刷新端点', () => run(load)), button('手动添加', () => add(editor), true));
      panel.replaceChildren(header, note('默认端点只作初始入口，不加权、不自动回退。停用或删除前须另选默认。'), discovery, message, editor);
      if (view.blocked) panel.append(element('strong', 'endpoint-cross', '本实例当前组合不可用，已停止发送。'));
      for (const e of view.endpoints) if (e.status !== 'ignored') panel.append(card(view, e));
      window.relaygaugeEndpointDiscovery?.(discovery, station, () => run(load), view.endpoints);
    }
    await run(load);
  };
})();
