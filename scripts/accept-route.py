"""使用隔离 Chromium 验收本地站点共享出口、关闭探测后的路线保留及工作台关键提示。"""
import json
import os
import sys
from importlib.metadata import version
from pathlib import Path
from tempfile import TemporaryDirectory

from playwright.sync_api import expect, sync_playwright

BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])
CHANNELS = {"gpt-5.5": ("alpha", "未评审"), "gpt-5.6-sol": ("sol", "过关")}


def fail(message):
    raise AssertionError(message)


def read_fixture(path):
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    for key in ("station_id", "station_name", "proxy_id"):
        if not data.get(key):
            fail(f"夹具缺少 {key}")
    return data


def model_row(page, model, *, selected=False):
    selector = "#codex-relay-models tr" + ('[aria-current="true"]' if selected else "")
    return page.locator(selector).filter(
        has=page.get_by_role("button", name=f"修改 {model} 的路由", exact=True))


def channel_detail(page, model, *, selected=False):
    group, judgment = CHANNELS[model]
    row = model_row(page, model, selected=selected)
    position = f"1. {station_name} / {station_name} {group}"
    return row.locator(".route-channel-details .route-channel-line").filter(
        has=page.get_by_text(position, exact=True)).filter(
        has=page.get_by_text(f"人工：{judgment}", exact=True))


def wait_channels(page, selected=None):
    # 等本轮读取结束，避免沿用上一轮内容相同的缓存详情。
    page.locator("#codex-relay-message[hidden]").wait_for(state="attached")
    for model, (group, judgment) in CHANNELS.items():
        try:
            expect(channel_detail(page, model, selected=model == selected)).to_be_visible(timeout=10000)
        except AssertionError:
            # 工作台入口只保留异常行号，标准输出仅记录合成夹具的预期值。
            print(f"{model} 渠道详情缺失或错配，预期分组 {group}、人工：{judgment}", flush=True)
            raise


def load_models(page):
    page.get_by_role("button", name="模型与接入").click()
    page.locator("#page-models:not([hidden])").wait_for()
    wait_channels(page)


def exercise_channel_delay(page):
    # 等概览缓存两条路由，走通知直达的入口选择模型，暂扣本轮渠道详情。
    page.locator("#route-key-status:not([hidden])").wait_for(state="attached")
    target = "gpt-5.6-sol"
    pattern = BASE + "api/codex/routes"
    pending = []
    page.route(pattern, lambda route: pending.append(route), times=1)
    with page.expect_request(pattern):
        page.evaluate("openWorkspaceRoute('gpt-5.5')")
    model_row(page, "gpt-5.5", selected=True).wait_for()
    # 两条渠道共用一次读取。响应在途时切换，返回后选中行仍须属于最后一个模型。
    page.evaluate("model => openWorkspaceRoute(model)", target)
    row = model_row(page, target, selected=True)
    row.wait_for()
    assert not row.locator(".route-channel-details").count(), "未复现缓存行早于渠道详情"
    held, = pending
    held.continue_()
    wait_channels(page, selected=target)

    # 负例沿用正式断言的定位条件，分别保留正确评审、保留正确站点或移除详情。
    for fault in ("站点错配", "评审过期", "缺失"):
        def inject(route):
            payload = route.fetch().json()
            item = next(item for item in payload["routes"] if item["model"] == target)
            if fault == "站点错配":
                item["channels"][0]["station_name"] = "过期渠道样本"
            elif fault == "评审过期":
                item["channels"][0]["judgment"] = "fail"
            else:
                item["channels"] = []
            route.fulfill(json=payload)

        page.get_by_role("button", name="中转概览").click()
        page.locator("#codex-relay-message[hidden]").wait_for(state="attached")
        page.route(pattern, inject, times=1)
        with page.expect_response(pattern):
            page.evaluate("model => openWorkspaceRoute(model)", target)
        page.locator("#codex-relay-message[hidden]").wait_for(state="attached")
        row.wait_for()
        if fault == "站点错配":
            row.locator(".route-channel-position").filter(has_text="过期渠道样本").wait_for()
        elif fault == "评审过期":
            row.locator(".route-channel-details").get_by_text("人工：不过关", exact=True).wait_for()
        else:
            assert not row.locator(".route-channel-details").count()
        assert not channel_detail(page, target, selected=True).count(), f"未检出 {target} 渠道详情{fault}"
    page.reload()
    page.locator("#route-key-status:not([hidden])").wait_for(state="attached")
    page.evaluate("model => openWorkspaceRoute(model)", target)
    wait_channels(page, selected=target)


def exercise_model_switch(page):
    # 请求完成后暂扣已解析的旧结果，模拟切换目标时已来不及取消传输。
    page.evaluate("""() => {
        const read = Response.prototype.json;
        Response.prototype.json = async function () {
            const data = await read.call(this);
            const url = new URL(this.url);
            if (url.pathname === "/api/group-rankings" && url.searchParams.get("model") === "gpt-5.5") {
                Response.prototype.json = read;
                await new Promise(resolve => { window.releaseRanking = resolve; });
            }
            return data;
        };
    }""")
    model_row(page, "gpt-5.5").get_by_role("button", name="修改 gpt-5.5 的路由").click()
    page.wait_for_function("() => !!window.releaseRanking")
    cancel = page.locator("#route-cancel")
    cancel.click()
    for index, model in enumerate(("gpt-5.6-sol", "gpt-5.5", "gpt-5.6-sol")):
        group, judgment = CHANNELS[model]
        model_row(page, model).get_by_role("button", name=f"修改 {model} 的路由").click()
        expect(page.locator("#route-target-model")).to_have_text(model)
        name = f"{station_name} / {station_name} {group}"
        expect(page.locator("#route-draft-list")).to_contain_text(name)
        choices = page.locator("#route-candidates .route-choice")
        expect(choices).to_have_count(1)
        expect(choices).to_contain_text(name)
        choices.get_by_text(judgment, exact=True).wait_for()
        if index == 0:
            page.evaluate("""async () => {
                window.releaseRanking();
                delete window.releaseRanking;
                await new Promise(requestAnimationFrame);
            }""")
            assert page.locator("#route-target-model").inner_text() == model
            assert choices.count() == 1 and name in choices.inner_text(), "迟到的渠道候选覆盖当前模型"
        cancel.click()


def exercise_late_response(page):
    # 在真实页面控制两次读取的完成顺序，旧响应带有可见的错误站点名称。
    pattern = BASE + "api/site-egress"
    pending = []
    page.route(pattern, lambda route: pending.append(route), times=1)
    with page.expect_request(pattern):
        page.locator("#egress-refresh").click()
    page.get_by_role("button", name="全部分组").click()
    held, = pending
    payload = held.fetch().json()
    assert payload["sites"]
    for site in payload["sites"]:
        site["station_name"] = "过期站点样本"
    with page.expect_response(pattern) as current:
        load_models(page)
    assert current.value.ok
    current.value.finished()
    with page.expect_response(pattern) as old:
        held.fulfill(json=payload)
    old.value.finished()
    page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
    if page.locator('[aria-label*="过期站点样本"]').count():
        fail("迟到的站点详情覆盖当前出口")


def site_data(page, station_id):
    data = page.evaluate("""async () => (await fetch('/api/site-egress')).json()""")
    site = next((item for item in data.get("sites", []) if item["station_id"] == station_id), None)
    if site is None:
        fail(f"API 未返回夹具站点 {station_id}")
    return data, site


def post_and_json(page, action):
    with page.expect_response(lambda response: response.url.endswith("/api/site-egress") and response.request.method == "POST") as received:
        action()
    response = received.value
    if not response.ok:
        fail(f"站点出口请求失败: HTTP {response.status}")
    return response.json()


def check_workspace_guidance(page, station_name):
    page.get_by_role("button", name="修改 gpt-5.5 的路由", exact=True).click()
    route = page.locator("#route-dialog")
    route.locator("#route-candidates").get_by_text("未评审", exact=True).wait_for()
    for width in (375, 1440):
        page.set_viewport_size({"width": width, "height": 850})
        assert route.evaluate("el => el.scrollWidth <= el.clientWidth")
        summary = route.inner_text()
        for text in ("按配置顺序", "未评审", "已关闭", "跳过冻结", "暂停转发并提醒", "新请求"):
            assert text in summary, text
    page.locator("#route-cancel").click()

    page.get_by_role("button", name="全部分组").click()
    groups = page.locator("#page-groups")
    groups.get_by_text("标称倍率 ×1", exact=True).first.wait_for()
    for width in (1440, 375):
        page.set_viewport_size({"width": width, "height": 850})
        summary = groups.inner_text()
        assert "估算有效倍率" in summary and "按标称倍率排序" in summary
        formula = groups.get_by_text("输入 Token 加权", exact=False)
        formula.wait_for(state="hidden")
        toggle = groups.get_by_text("倍率怎么算", exact=True)
        if width == 1440:
            toggle.press("Enter")
        else:
            toggle.tap()
        formula.wait_for()
        assert "80%" in groups.inner_text()
        toggle.press("Enter")
        formula.wait_for(state="hidden")

    groups.get_by_role("button", name=f"检测 · {station_name} · {station_name} alpha", exact=True).tap()
    groups.get_by_role("button", name="生成动画").first.wait_for()
    summary = groups.inner_text()
    for text in ("最多 1 次请求", "费用未知", "可能收费"):
        assert text in summary, text

    page.locator("#menu").tap()
    page.get_by_role("button", name="中转站", exact=True).tap()
    page.get_by_role("button", name="导入中转站", exact=True).tap()
    panel = page.locator("#browser-relay-panel")
    assert "专用 Key" in panel.inner_text() and "开发者模式" not in panel.inner_text()
    panel.get_by_text("扩展安装与导入步骤").tap()
    assert "开发者模式" in panel.inner_text()
    panel.get_by_label("接入方式").select_option("personal")
    assert "开发者模式" not in panel.inner_text() and "查看完整密钥" in panel.inner_text()

    # 仅模拟首次审核，不向官网发送令牌，也不确认或写入端点。
    review = dict(name="合成站", origin="https://long-station-name-for-narrow-screen.example", base_url="https://api.example/v1")
    page.route("**/api/relay/access/save", lambda route: route.fulfill(json={"endpoint_review": review}))
    panel.get_by_label("站点地址").fill(review["origin"])
    panel.get_by_label("个人访问令牌").fill("fixture")
    panel.get_by_role("button", name="验证并导入").tap()
    dialog = page.locator("#relay-endpoint-review")
    dialog.wait_for()
    for width in (375, 1440):
        page.set_viewport_size({"width": width, "height": 850})
        summary = dialog.inner_text()
        for text in (review["origin"], review["base_url"], "跨域", "专用 Key", "模型目录", "共库", "默认端点", "中转"):
            assert text in summary, text
        assert not dialog.get_by_role("checkbox").is_checked()
        assert dialog.evaluate("el => el.scrollWidth <= el.clientWidth")
    dialog.get_by_role("button", name="取消").click()
    panel.get_by_text("未授权", exact=False).wait_for()

    page.get_by_role("button", name="代理管理", exact=True).click()
    page.locator("#proxy-add").click()
    proxy = page.get_by_role("dialog")
    assert "整份校验" in proxy.inner_text() and "Base64" not in proxy.inner_text()
    proxy.get_by_text("订阅格式").press("Enter")
    assert "Base64" in proxy.inner_text() and "Mihomo" in proxy.inner_text()
    page.keyboard.press("Escape")


fixture_path = sys.argv[1]
fixture = read_fixture(fixture_path)
station_id = fixture["station_id"]
station_name = fixture["station_name"]
proxy_id = fixture["proxy_id"]

with TemporaryDirectory(prefix="relaygauge-route-browser-") as tmp, sync_playwright() as playwright:
    api = playwright.request.new_context(base_url=BASE)
    access_credential = (CONFIG / "access-password").read_text(encoding="utf-8").strip()
    login = api.post("api/login", data={"pass" + "word": access_credential}, max_redirects=0)
    if not login.ok:
        fail(f"工作台登录失败: HTTP {login.status}")
    state = api.get("api/state")
    if not state.ok:
        fail(f"工作台状态读取失败: HTTP {state.status}")
    initial_runs = len(state.json().get("runs") or [])

    context = playwright.chromium.launch_persistent_context(
        Path(tmp) / "profile", channel="chromium", headless=True, has_touch=True,
        args=["--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"],
    )
    context.add_cookies(api.storage_state()["cookies"])
    context.route("**/*", lambda route: route.continue_() if route.request.url.startswith(BASE) else route.abort())
    context.on("dialog", lambda dialog: dialog.accept())
    page = context.new_page()
    page.goto(BASE)
    page.locator("#workspace-nav:not([hidden])").wait_for()
    exercise_channel_delay(page)
    exercise_model_switch(page)

    rows = page.locator("#codex-relay-models tr")
    if rows.count() != 2:
        fail(f"夹具模型路由行数为 {rows.count()}，预期 2")
    rows.nth(1).get_by_text("与 gpt-5.5 共用", exact=False).wait_for()
    first_text = rows.nth(0).inner_text()
    second_text = rows.nth(1).inner_text()
    if "人工：未评审" not in first_text or "人工：过关" not in second_text:
        fail("两条路线应分别显示未评审和过关")
    if "gpt-5.5" not in first_text or "gpt-5.6-sol" not in second_text:
        fail(f"模型路由未按夹具显示: {first_text!r} / {second_text!r}")

    exercise_late_response(page)
    shared_button = page.get_by_role("button", name=f"查看共享设置 {station_name} 的路由")
    shared_button.wait_for()
    if shared_button.count() != 1:
        fail("第二条模型路由没有显示唯一的共享设置入口")
    if f"与 gpt-5.5 共用" not in second_text:
        fail(f"第二条模型路由没有显示共享出口: {second_text!r}")
    shared_button.click()

    detail = page.locator(".eg-expanded .eg-detail")
    detail.wait_for()
    toggle = page.locator(f'button[aria-label="{station_name} 线路探测，所有分组共用"]')
    if toggle.get_attribute("aria-checked") != "false":
        fail("夹具初始探测状态不是关闭")
    auto = post_and_json(page, lambda: toggle.click())
    auto_site = next(item for item in auto["sites"] if item["station_id"] == station_id)
    if auto_site["mode"] != "auto":
        fail(f"开启探测后的模式为 {auto_site['mode']!r}")
    detail.get_by_text("候选排名 · 共同分组等权平均", exact=True).wait_for()
    endpoint_id = auto_site.get("endpoint_id")
    if not endpoint_id:
        fail("新库开启探测后没有实际端点")
    detail.get_by_text("缺少合格组合或共同有效分组，未更新排名").wait_for()

    if detail.locator('select[aria-label="固定站点出口"]').count() != 0:
        fail("详情仍显示手动固定路线选择器")
    if detail.get_by_role("button", name=f"固定所选路线 {station_name} 的路由").count() != 0:
        fail("详情仍显示“固定所选路线”按钮")

    stopped = post_and_json(page, lambda: toggle.click())
    stopped_site = next(item for item in stopped["sites"] if item["station_id"] == station_id)
    if stopped_site["mode"] != "fixed" or stopped_site["current"] != proxy_id:
        fail("关闭探测后没有保留当前代理路线")

    page.reload()
    load_models(page)
    second_row = page.locator("#codex-relay-models tr").nth(1)
    second_row.get_by_text("与 gpt-5.5 共用", exact=False).wait_for(
        state="visible", timeout=10000
    )
    if "与 gpt-5.5 共用" not in second_row.inner_text():
        fail(f"刷新后同站两条模型路由没有共同显示出口: {second_row.inner_text()!r}")
    data, persisted = site_data(page, station_id)
    if (persisted["mode"] != "fixed" or persisted["current"] != proxy_id
            or persisted.get("endpoint_id") != endpoint_id or not persisted.get("locked")):
        fail("刷新后的 API 状态没有锁定关闭探测前的代理与端点")
    check_workspace_guidance(page, station_name)
    final_state = api.get("api/state").json()
    if len(final_state.get("runs") or []) != initial_runs:
        fail("页面验收期间运行作品数量发生变化")
    print("本地页面验收通过：渠道延迟、错配与缺失、快速切换后的迟到响应、两模型同站共享出口、候选排名空样本提示、关闭探测保留当前路线、桌面及窄屏工作台提示；未生成作品")
    chromium_version = context.browser.version
    context.close()
    api.dispose()
print("browser_passed route", chromium_version, version("playwright"))
