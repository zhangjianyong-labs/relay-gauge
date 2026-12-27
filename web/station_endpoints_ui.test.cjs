const { test } = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

function element(tag, className, textContent = '') {
  return { tag, className, textContent, children: [], value: '', checked: false, events: {},
    replaceChildren(...nodes) { this.children = nodes; }, append(...nodes) { this.children.push(...nodes); },
    addEventListener(event, fn) { this.events[event] = fn; }, setAttribute(k,v) { this[k] = v; }, focus() {} };
}

async function settings(data, backend, confirm = () => false) {
  const root = element('section');
  const window = { confirm };
  const request = async (path, body) => {
    assert.equal(path, '/api/station-endpoints');
    assert.equal(body.station_id, 7);
    return body.action === 'list' ? { active: true, ...data } : backend(body);
  };
  vm.runInNewContext(readFileSync(join(__dirname, 'station-endpoints.js'), 'utf8'), { window, element, request, URL });
  await window.relaygaugeStationEndpoints(root, { id: 7, name: '示例站' });
  const flatten = node => [node, ...node.children.flatMap(flatten)];
  const all = () => flatten(root);
  return { all, text: () => all().map(n => n.textContent).join(' '),
    click: label => all().find(n => n.tag === 'button' && !n.disabled && n.textContent === label).events.click() };
}

test('连接设置按行预览，只授权本次明确勾选的规范化地址', async () => {
  const actions = [];
  const form = await settings({ endpoints: [] }, input => {
    actions.push(input);
    if (input.action === 'preview') return { preview: [
      { base_url: 'https://a.example/v1', cross_origin: true, review: 'one', duplicates: 1, sources: ['manual'] },
      { base_url: 'https://b.example/api', review: 'two', sources: ['manual'] },
      { problem: '非公开 HTTPS 地址' },
    ] };
    return { message: '目录验证成功' };
  });
  await form.click('手动添加');
  form.all().find(n => n.tag === 'textarea').value = 'https://a.example\nhttps://a.example/v1\nhttps://b.example/api\nhttp://localhost';
  await form.click('去重预览');
  assert.match(form.text(), /示例站.*分组凭据.*跨域.*重复.*非公开 HTTPS/);
  assert.match(form.text(), /共库.*勾选.*分组凭据.*模型目录.*探测.*检测.*中转/);
  const boxes = form.all().filter(n => n.type === 'checkbox');
  assert.equal(boxes.length, 2);
  assert.ok(boxes.every(n => !n.checked));
  boxes[1].checked = true;
  boxes[1].events.change();
  await form.click('授权并验证');
  assert.deepEqual(actions.map(a => [a.action, a.base_url, a.review]), [
    ['preview', undefined, undefined], ['authorize', 'https://b.example/api', 'two'],
  ]);
  assert.match(form.text(), /目录验证成功/);
});

test('区分默认和本实例使用，停用前明确范围与阻断风险，失败项可单独重试', async () => {
  const actions = [], warnings = [];
  const form = await settings({ current: 2, backups: 0, endpoints: [
    { id: 1, version: 8, default: true, name: '主入口', base_url: 'https://api.example/v1', sources: ['api'], enabled: true, authorized: true, verified: true },
    { id: 2, version: 4, name: '', base_url: 'https://b.example/api', sources: ['manual'], enabled: true, authorized: true, verified: true },
    { id: 3, version: 6, base_url: 'https://c.example/v1', sources: ['manual'], status: 'failed_redirect', authorized: true },
    { id: 4, version: 1, base_url: 'https://gen.example/v1', sources: ['generation'], status: 'pending', legacy_generation: true },
  ] }, body => { actions.push(body); return {}; }, warning => { warnings.push(warning); return false; });
  assert.match(form.text(), /待确认 1.*主入口.*默认.*https:\/\/api.example\/v1.*已授权.*已验证.*b.example\/api.*本实例使用.*重定向.*放弃旧目标/);
  await form.click('停用');
  assert.match(warnings[0], /全部实例.*本实例.*排除该端点.*无合格备用.*停止发送/s);
  assert.equal(actions.length, 0);
  await form.click('重试验证');
  assert.deepEqual(actions.map(a => [a.action, a.id, a.version]), [['retry', 3, 6]]);
});

test('编辑时名称可单独保存，地址变更需要再次核准目标与备用风险', async () => {
  const actions = [];
  const form = await settings({ current: 8, backups: 2, endpoints: [
    { id: 8, version: 3, name: '备用', base_url: 'https://a.example/v1', sources: ['manual'], enabled: true, authorized: true, verified: true },
  ] }, input => {
    actions.push(input);
    if (input.action === 'preview') return { preview: [
      { base_url: 'https://b.example/v1', review: 'new', sources: ['manual'], cross_origin: true },
    ] };
    return { message: '已保存' };
  });
  await form.click('编辑');
  form.all().find(n => n['aria-label'] === '端点名称').value = '主入口';
  await form.click('保存名称');
  assert.equal(actions[0].name, '主入口');
  await form.click('编辑');
  form.all().find(n => n['aria-label'] === '替换基础地址').value = 'https://b.example';
  await form.click('预览换址');
  assert.match(form.text(), /全部实例.*排除该端点.*2 个合格备用组合.*跨域/s);
  const check = form.all().find(n => n.type === 'checkbox');
  assert.equal(check.checked, false);
  check.checked = true;
  check.events.change();
  await form.click('授权并验证');
  assert.deepEqual(actions.map(a => [a.action, a.id, a.version]), [['rename', 8, 3], ['preview', 8, 3], ['authorize', 8, 3]]);
  assert.equal(actions[2].base_url, 'https://b.example/v1');
  assert.equal(actions[2].review, 'new');
});
