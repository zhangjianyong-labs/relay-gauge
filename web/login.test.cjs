const test = require("node:test");
const assert = require("node:assert/strict");
const {readFileSync} = require("node:fs");
const {runInNewContext} = require("node:vm");

const source = readFileSync(require.resolve("./login.js"), "utf8");

function page(hash = "") {
  const actions = {};
  const login = {addEventListener(name, listener) { actions[name] = listener; }};
  const reveal = {...login, setAttribute(name, value) { this[name] = value; }};
  const password = {type: "password", value: "fixture", focus() { this.focused = true; }};
  const controls = {login, reveal, password, submit: {}, error: {}};
  const location = {pathname: "/", hash, replace(url) { this.target = url; }};
  const requests = [];
  async function fetch(url, request) {
    requests.push({url, method: request.method, body: JSON.parse(request.body)});
    return {ok: requests.length > 1, json: async () => ({error: "请重试"})};
  }
  const document = {querySelector: selector => controls[selector.slice(1)]};
  runInNewContext(source, {document, window: {location}, fetch});
  return {...controls, location, requests, toggle: actions.click, send: () => actions.submit({preventDefault() {}})};
}

test("密码显示切换同步更新按钮状态", () => {
  const {password, reveal, toggle} = page();
  toggle();
  assert.equal(password.type, "text");
  assert.equal(reveal["aria-pressed"], "true");
  toggle();
  assert.equal(password.type, "password");
  assert.equal(reveal["aria-pressed"], "false");
});

test("失败允许重试，成功只保留有效通知锚点", async () => {
  for (const [hash, target] of [["#notification=12", "/#notification=12"], ["#other", "/"]]) {
    const {send, requests, location, password, error, submit} = page(hash);
    const first = send();
    assert.equal(submit.disabled, true);
    await first;
    assert.deepEqual(requests, [{url: "/api/login", method: "POST", body: {password: password.value}}]);
    assert.equal(error.textContent, "请重试");
    assert.equal(password.focused, true);
    assert.equal(submit.disabled, false);
    assert.equal(location.target, undefined);
    await send();
    assert.equal(error.textContent, "");
    assert.equal(location.target, target);
  }
});
