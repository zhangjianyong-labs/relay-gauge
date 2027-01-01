"""在隔离工作台用两个独立登录会话验收评审中心。"""
from contextlib import contextmanager, nullcontext, suppress
import os
import re
import sys
from importlib import import_module
from importlib.metadata import version
from pathlib import Path

from playwright.sync_api import expect, sync_playwright

from review_checks import Diagnostics, ReviewReads
from review_controls import check_reads, check_evidence
from review_probe import check_browser

BASE = "http://127.0.0.1:" + str(int(os.environ["RELAYGAUGE_TEST_PORT"])) + "/"
CONFIG = Path(os.environ["RELAYGAUGE_TEST_WORKSPACE"])
fixture = import_module("seed-codex-overview-fixture")


def seed(connection):
    first, second = sys.argv[1:]
    groups = {}
    for number, pair in enumerate((first, second), 1):
        station_id, group_id = map(int, pair.split(":"))
        groups[number] = (station_id, group_id)
    if connection.query(f"""
        SELECT COUNT(DISTINCT station_id) FROM station_groups
        WHERE (station_id, id) IN ({groups[1]}, {groups[2]});
    """).strip() != "2":
        raise AssertionError("评审站点与分组归属不匹配")
    works = []
    for index, station in enumerate((1, 2, 1, 1)):
        station_id, group_id = groups[station]
        status = "error" if index == 3 else "success"
        outcome = "timeout" if index == 3 else status
        ids = connection.query(f"""
            INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
              SELECT id,name,base_url,'gpt-5',
              '2026-12-07T00:00:0{index}Z','{status}','<html><svg></svg></html>' FROM stations WHERE id={station_id};
            SET @work=LAST_INSERT_ID();
            INSERT INTO run_groups(run_id,group_id,group_name) VALUES (@work,{group_id},'组{station}');
            INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',@work,'{outcome}');
            SELECT @work,LAST_INSERT_ID();
        """)
        works.append(tuple(map(int, ids.split())))
    return works


def check_saved_judgments(connection, works, *, history):
    # 从独立于工作台的连接回读，按作品区分连续评审、历史评审和未操作的超时项。
    ids = ",".join(str(work) for work, _ in works)
    rows = connection.query(f"""
        SELECT r.id, COALESCE(d.judgment, '-'), COALESCE(j.revision, 0)
        FROM runs r
        LEFT JOIN run_detection d ON d.run_id=r.id
        LEFT JOIN run_judgment_revisions j ON j.run_id=r.id
        WHERE r.id IN ({ids}) ORDER BY r.id;
    """)
    first = "pass\t1" if history else "-\t0"
    expected = [f"{works[0][0]}\t{first}", f"{works[1][0]}\tfail\t1",
                f"{works[2][0]}\tpass\t1", f"{works[3][0]}\t-\t0"]
    if rows.splitlines() != expected:
        raise AssertionError("评审判断或修订号与逐件操作不一致")


def check_confirmation(page):
    writes = []

    def robot(route):
        if route.request.method == "POST":
            writes.append(route.request.post_data_json)
        status = {"configured": not writes, "signed": not writes, "last_result": ""}
        if not writes:
            status["version"] = "fixture-version"
        route.fulfill(json=status)

    page.route("**/api/notifications/feishu", robot)
    page.locator("#notification-bell").click()
    page.locator("#notification-settings").click()
    settings = page.locator("#notification-settings-dialog")
    webhook = page.locator("#feishu-webhook")
    secret = page.locator("#feishu-secret")
    webhook.fill("fixture-address")
    secret.fill("fixture-signature")
    remove = page.locator("#feishu-remove")
    expect(remove).to_have_attribute("aria-haspopup", "dialog")
    dialog = page.get_by_role("dialog", name="移除飞书机器人？")
    # close() 立即隐藏弹窗，原生 close 事件移除节点时才释放本次确认。
    pending = page.locator("dialog.action-confirm")
    cancel = dialog.get_by_role("button", name="取消")
    confirm = dialog.get_by_role("button", name="移除机器人")
    close = dialog.get_by_role("button", name="关闭")
    for dismissal in ("Enter", "Escape", "关闭", "遮罩", "取消"):
        remove.click()
        expect(dialog).to_have_accessible_description(re.compile("危险操作.*订阅偏好.*保留"))
        assert dialog.evaluate("d => d.matches(':modal') && !d.textContent.includes('fixture-')")
        expect(cancel).to_be_focused()
        webhook.focus()
        expect(cancel).to_be_focused()
        if dismissal == "关闭":
            close.click()
        elif dismissal == "遮罩":
            page.mouse.click(2, 2)
        elif dismissal == "取消":
            cancel.click()
        else:
            page.keyboard.press(dismissal)
        expect(pending).to_have_count(0)
        expect(remove).to_be_focused()
        expect(settings).to_be_visible()
        expect(webhook).to_have_value("fixture-address")
        expect(secret).to_have_value("fixture-signature")
        assert not writes

    # 从外层长按进入、内层长按退出：重复按键不能激活刚切换的焦点。
    page.keyboard.down("Enter")
    expect(cancel).to_be_focused()
    page.keyboard.down("Enter")
    page.keyboard.up("Enter")
    expect(cancel).to_be_focused()
    page.keyboard.down("Escape")
    expect(remove).to_be_focused()
    page.keyboard.down("Escape")
    page.keyboard.up("Escape")
    expect(pending).to_have_count(0)
    expect(remove).to_be_focused()
    assert not writes

    remove.click()
    expect(cancel).to_be_focused()
    page.keyboard.press("Tab")
    expect(confirm).to_be_focused()
    page.keyboard.press("Tab")
    expect(close).to_be_focused()
    page.keyboard.press("Shift+Tab")
    expect(confirm).to_be_focused()
    page.keyboard.press("Enter")
    expect(page.locator("#feishu-message")).to_contain_text("已移除")
    assert writes == [{"webhook": "", "version": "fixture-version"}]
    expect(webhook).to_be_focused()
    settings.locator("[data-close]").click()


def check_confirmation_content(page, diagnostics):
    colors = set()
    icons = set()
    sizes = [(1280, 568, "normal", "普通操作"), (390, 568, "warning", "警告"), (320, 568, "danger", "危险操作")]
    if diagnostics:
        sizes.extend((w, h, "normal", "普通操作") for w, h in (
            (1920, 1080), (1440, 900), (1366, 768), (768, 1024), (390, 844)))
    for width, height, risk, label in sizes:
        page.set_viewport_size({"width": width, "height": height})
        page.evaluate("""risk => {
            window.decision = confirmAction({
                title: "更新所选分组？", risk, description: "说明".repeat(500), confirmText: "更新分组",
                facts: [["名称", "<em>分组</em>" + "X".repeat(400)]],
                warnings: ["当前路线将切换。", "原分组将不再接收新请求。"],
                items: Array.from({length: 300}, (_, i) => "分组" + (i+1))
            });
        }""", risk)
        dialog = page.get_by_role("dialog", name="更新所选分组？")
        evidence = diagnostics.dialog_evidence(dialog, f"{width}x{height}") if diagnostics else nullcontext()
        with evidence:
            level = dialog.get_by_text(label, exact=True)
            expect(level).to_be_visible()
            color = level.evaluate("e => getComputedStyle(e).color")
            colors.add(color)
            icons.add(dialog.locator('[aria-hidden=true]').inner_text())
            expect(dialog.locator("em")).to_have_count(0)
            expect(dialog.locator("dd")).to_have_text("<em>分组</em>" + "X" * 400)
            expect(dialog).to_have_accessible_description(re.compile("当前路线将切换。.*原分组将不再接收新请求。"))
            expect(dialog.get_by_role("listitem")).to_have_count(300)
            assert dialog.evaluate("""d => document.documentElement.scrollWidth <= innerWidth &&
                [...d.querySelectorAll('*'), d].every(e => !e.clientWidth || e.scrollWidth <= e.clientWidth)""")
            apply = dialog.get_by_role("button", name="更新分组")
            expect(apply).to_be_in_viewport()
            apply.hover()
            assert apply.evaluate("e => getComputedStyle(e).backgroundColor") == color
            end = dialog.get_by_text("分组300", exact=True)
            expect(end).not_to_be_in_viewport()
            page.keyboard.press("Shift+Tab")
            page.keyboard.press("End")
            expect(end).to_be_in_viewport()
            expect(apply).to_be_in_viewport()
            dialog.get_by_role("button", name="取消").click()
            assert page.evaluate("window.decision") is False
    assert len(colors) == len(icons) == 3


def check_continuous_review(browser, works, reads, diagnostics, *, direct):
    password = (CONFIG / "access-password").read_text().strip()

    def login(path, work=None):
        page = browser.new_page()
        if diagnostics:
            diagnostics.watch(page, BASE)
        reads.watch(page)
        if work is not None:
            reads.begin(page, work)
        page.set_default_timeout(8000)
        page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(BASE) else route.abort())
        page.goto(BASE + path)
        page.locator("#password").fill(password)
        with page.expect_response(lambda r: r.url == BASE + "api/login" and r.request.method == "POST") as login_response:
            page.locator("#submit").click()
        assert login_response.value.ok, login_response.value.status
        page.locator("#notification-bell").wait_for()
        return page

    observer = login("")
    observer.locator("#notification-bell").click()
    rows = observer.locator("#notification-list .notification-item")
    expect(rows).to_have_count(2)
    # The observer's filters use the same fixture in both runs. Exercise
    # them once, then keep both reviewer entry points on fresh pending data.
    if direct:
        observer.locator("#notification-exceptions").click()
        expect(rows).to_have_count(1)
        expect(rows.first).to_contain_text("超时")
        observer.locator("#notification-all").click()
        expect(rows).to_have_count(4)
        observer.locator("#notification-pending").click()
        expect(rows).to_have_count(2)
        reviewer = login(f"#notification={works[2][1]}", works[2][0])
    else:
        reviewer = login("")
        reviewer.locator("#notification-bell").click()
        reviewer.locator("#notification-pending").click()
        pending = reviewer.locator("#notification-list .notification-item")
        expect(pending).to_have_count(2)
        reads.begin_on_click(reviewer, works[2][0], "#notification-list .notification-item")
        pending.first.click()
    preview = reviewer.locator("#single-preview")
    expect(preview).to_be_visible()
    expect(preview).to_have_attribute("src", f"/api/runs/{works[2][0]}/preview")
    expect(rows.first).to_have_attribute("data-unread", "false", timeout=10000)
    expect(rows).to_have_count(2)
    reads.wait()
    reads.begin_on_click(reviewer, works[1][0], "#preview-pass")
    reviewer.locator("#preview-pass").click()
    expect(preview).to_have_attribute("src", f"/api/runs/{works[1][0]}/preview")
    expect(rows).to_have_count(1, timeout=10000)
    reads.wait()
    reads.leaving_preview(reviewer)
    reviewer.locator("#preview-fail").click()
    expect(reviewer.locator("#preview-review-message")).to_have_text("已保存判断，没有更多待评审作品。")
    expect(preview).to_be_visible()
    expect(preview).to_have_attribute("src", f"/api/runs/{works[1][0]}/preview")
    expect(rows).to_have_count(0, timeout=10000)
    reads.finish()
    reviewer.close()
    return observer


def check_history_and_settings(observer, works, reads, diagnostics):
    rows = observer.locator("#notification-list .notification-item")
    observer.locator("#notification-all").click()
    expect(rows).to_have_count(4)
    reads.begin_on_click(observer, works[0][0], "#notification-list .notification-item")
    rows.last.click()
    expect(observer.locator("#single-preview")).to_have_attribute("src", f"/api/runs/{works[0][0]}/preview")
    reads.wait()
    reads.leaving_preview(observer)
    with observer.expect_response(lambda r: r.request.method == "POST" and
                                  r.url.endswith(f"/api/runs/{works[0][0]}/judgment"), timeout=15000) as saved:
        observer.locator("#preview-pass").click()
    assert saved.value.ok, f"历史评审保存失败，HTTP {saved.value.status}"
    expect(observer.locator("#preview-review-message")).to_contain_text("已保存判断", timeout=10000)
    reads.leaving_preview(observer)
    observer.locator("#preview-dialog [data-close]").click()
    observer.locator("#notification-bell").click()
    observer.locator("#notification-settings").click()
    form = observer.locator("#notification-browser")
    expect(form.locator('input[value="browser"]')).not_to_be_checked()
    expect(form.locator('input[value="manual"]')).not_to_be_checked()
    form.locator('input[value="manual"]').check()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    observer.locator("#notification-settings-dialog [data-close]").click()
    observer.locator("#notification-bell").click()
    observer.locator("#notification-settings").click()
    expect(form.locator('input[value="manual"]')).to_be_checked()
    expect(observer.locator('#notification-feishu input[value="manual"]')).not_to_be_checked()
    form.locator('input[value="manual"]').uncheck()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    observer.locator("#notification-settings-dialog [data-close]").click()
    check_confirmation(observer)
    check_confirmation_content(observer, diagnostics)
    reads.finish()


@contextmanager
def review_records(connection):
    connection.query("START TRANSACTION;")
    records = seed(connection)
    connection.query("COMMIT;")
    try:
        yield records
    finally:
        ids = ",".join(str(work) for work, _ in records)
        remaining = connection.query(f"""
            START TRANSACTION;
            DELETE FROM quality_closures WHERE reason='manual' AND run_id IN ({ids});
            DELETE FROM run_judgment_revisions WHERE run_id IN ({ids});
            DELETE FROM workspace_notifications WHERE source_id IN ({ids}) AND kind='detection';
            DELETE FROM notification_triggers WHERE run_id IN ({ids});
            DELETE FROM run_detection WHERE run_id IN ({ids});
            DELETE FROM run_groups WHERE run_id IN ({ids});
            DELETE FROM runs WHERE id IN ({ids});
            COMMIT;
            SELECT (SELECT COUNT(*) FROM run_judgment_revisions WHERE run_id IN ({ids})),
                   (SELECT COUNT(*) FROM quality_closures WHERE reason='manual' AND run_id IN ({ids}));
        """)
        if remaining.split() != ["0", "0"]:
            raise AssertionError("评审夹具残留判断修订或人工质量关闭记录")


def check_entry(browser, connection, diagnostics, *, direct):
    # 两个入口分别从两份未评作品开始，避免上一次判断影响待评顺序。
    with review_records(connection) as records:
        reads = ReviewReads(BASE)
        observer = check_continuous_review(browser, records, reads, diagnostics, direct=direct)
        try:
            if not direct:
                check_history_and_settings(observer, records, reads, diagnostics)
            check_saved_judgments(connection, records, history=not direct)
        finally:
            observer.close()


with fixture.open_connection(CONFIG) as connection, sync_playwright() as playwright:
    browser = playwright.chromium.launch(channel="chromium", args=[
        "--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
    ])
    try:
        check_browser(browser)
        check_reads(browser)
        check_evidence(browser)
        print("浏览器自检与评审故障对照通过", flush=True)
        output = os.environ.get("RG_REVIEW_OUTPUT")
        diagnostics = Diagnostics(output) if output else None
        try:
            check_entry(browser, connection, diagnostics, direct=True)
            check_entry(browser, connection, diagnostics, direct=False)
        except Exception:
            if diagnostics:
                with suppress(Exception):
                    diagnostics.finish(False)
            raise
        if diagnostics:
            diagnostics.finish(True)
        chromium_version = browser.version
    finally:
        browser.close()

print("评审中心通知直达与铃铛列表、分类、已读未评、跨站连续评审、跨设备移除、历史评审和判断回读通过")
print("browser_passed review", chromium_version, version("playwright"))
