"""用隔离页面和合成响应检查评审验收能否识别故障。"""
from contextlib import contextmanager, nullcontext
from tempfile import TemporaryDirectory
from unittest.mock import patch

from playwright.sync_api import sync_playwright

from review_checks import Diagnostics, ReviewReads


BASE = "https://fixture.test/"
DETAIL = "/api/workbench/review?id=42"
STATUS = "/api/model-fingerprint/status?work_id=42"


@contextmanager
def rejected(reason):
    try:
        yield
    except AssertionError as error:
        if reason not in str(error):
            raise
    else:
        raise AssertionError(f"验收漏报：{reason}")


@contextmanager
def reading_page(browser):
    """每组对照使用独立页面，关闭时释放该组的请求监听器。"""
    page = browser.new_page(service_workers="block")
    page.set_default_timeout(2000)
    responses = {DETAIL: {"current": {"id": 42}}, STATUS: {"current_route": {"mode": "direct"}}}
    held = []

    def serve(route):
        path = route.request.url.removeprefix(BASE[:-1])
        if path == "/":
            route.fulfill(content_type="text/html", body="""<!doctype html>
                <button id="preview-pass" onclick="control.abort();this.textContent='saved'">save</button>
                <script>const control = new AbortController()</script>""")
            return
        if path not in responses:
            return route.abort()
        data = responses[path]
        if data == "held":
            held.append(route)
        elif data in ("aborted", "failed"):
            route.abort(data)
        elif isinstance(data, int):
            route.fulfill(status=data, json={})
        elif isinstance(data, str):
            route.fulfill(content_type="application/json", body=data)
        else:
            route.fulfill(json=data)

    try:
        page.route("**/*", serve)
        page.goto(BASE)
        yield page, responses
    finally:
        try:
            for route in held:
                route.abort("aborted")
        finally:
            page.close()


def fetch(page, *paths):
    page.evaluate("""paths => Promise.all(paths.map(path =>
        fetch(path).then(r => r.text()).catch(() => null)))""", list(paths))


def start_refresh(page, responses, path=DETAIL):
    responses[path] = "held"
    with page.expect_request(BASE[:-1] + path):
        page.evaluate("""path => {
            window.pendingRead = fetch(path, {signal: control.signal}).catch(e => e.name)
        }""", path)


@contextmanager
def preview(browser):
    with reading_page(browser) as (page, responses):
        reads = ReviewReads(BASE)
        reads.watch(page)
        reads.begin(page, 42)
        fetch(page, DETAIL, STATUS)
        reads.wait()
        yield reads, page, responses


def delay_detail(page):
    delayed = []

    # request 事件可能早于路由回调，等到确实持有响应再交给用例。
    def hold(route):
        delayed.append(route)
        page.evaluate("console.debug('detail held')")

    page.route(BASE[:-1] + DETAIL, hold)
    with page.expect_event("console", predicate=lambda msg: msg.text == "detail held"):
        page.evaluate("u => { void fetch(u).then(r => r.text()) }", DETAIL)

    def finish(status=200):
        with page.expect_request_finished(predicate=lambda r: r.url == BASE[:-1] + DETAIL):
            delayed.pop().fulfill(status=status, json={"current": {"id": 42}})

    return finish


def check_interleaving(browser, status, *, elapsed=None):
    timer = nullcontext() if elapsed is None else patch("review_checks.monotonic", return_value=100.0)
    with reading_page(browser) as (page, _), timer as clock:
        reads = ReviewReads(BASE)
        reads.watch(page)
        reads.begin(page, 42)
        finish_detail = delay_detail(page)
        with page.expect_response(BASE[:-1] + STATUS) as fingerprint:
            fetch(page, STATUS)
        body = fingerprint.value.body

        # 固定事件交错顺序，仍由 Chromium 传输两份正文。
        def body_after_detail():
            if elapsed is not None:
                clock.return_value += elapsed
            finish_detail(status)
            return body()

        with patch.object(fingerprint.value, "body", body_after_detail):
            if elapsed is not None and elapsed > 2:
                with rejected("未完成"):
                    reads.finish()
            elif elapsed is not None:
                reads.finish()
            elif status == 200:
                reads.wait(timeout=1000)
                reads.finish()
            else:
                with rejected("HTTP 503"):
                    reads.finish()


def check_preview_boundary(browser):
    with reading_page(browser) as (page, _):
        reads = ReviewReads(BASE)
        reads.watch(page)
        reads.begin_on_click(page, 42, "#preview-pass")
        fetch(page, DETAIL, STATUS)
        page.locator("#preview-pass").click()
        with rejected("缺少评审详情"):
            reads.wait(timeout=300)
        fetch(page, DETAIL, STATUS)
        reads.wait()
        reads.finish()


def check_late_refresh(browser):
    with preview(browser) as (reads, page, responses):
        finish_detail = delay_detail(page)
        detail = "/api/workbench/review?id=43"
        status = "/api/model-fingerprint/status?work_id=43"
        responses[detail] = {"current": {"id": 43}}
        responses[status] = responses[STATUS]
        reads.begin_on_click(page, 43, "#preview-pass")
        page.locator("#preview-pass").click()
        fetch(page, detail, status)
        finish_detail()
        reads.wait()
        reads.finish()


def check_final_refresh(browser):
    # 待评数归零时，最后一份作品的详情刷新可能才刚发出。
    for extra_failure in (False, True):
        with preview(browser) as (reads, page, _), reading_page(browser) as (other, responses):
            finish_detail = delay_detail(page)
            reads.watch(other)
            reads.begin(other, 42)

            def release_during_wait(event, **kwargs):
                with page.expect_event(event, **kwargs) as done:
                    if extra_failure:
                        # 归零后到达的另一条刷新也必须校验。
                        responses[STATUS] = 503
                        fetch(other, STATUS)
                    finish_detail()
                return done.value

            with patch.object(page, "wait_for_event", release_during_wait):
                if extra_failure:
                    with rejected("HTTP 503"):
                        reads.finish()
                else:
                    reads.finish()


def check_refresh_owner(browser):
    with preview(browser) as (reads, page, responses):
        path = "/api/workbench/review?id=43"
        responses[path] = {"current": {"id": 43}}
        fetch(page, path)
        with rejected("当前预览"):
            reads.finish()


def check_id_limit(browser):
    with reading_page(browser) as (page, responses):
        reads = ReviewReads(BASE)
        reads.watch(page)
        for work in (2**63 - 1, 2**63):
            path = f"/api/model-fingerprint/status?work_id={work}"
            responses[path] = responses[STATUS]
            reads.begin(page, work)
            fetch(page, path)
            if work == 2**63 - 1:
                reads.finish()
            else:
                with rejected("编号无效"):
                    reads.finish()


def check_reads(browser):
    check_interleaving(browser, 503)
    check_interleaving(browser, 200)
    for elapsed in (1.9, 2.0, 2.1):
        check_interleaving(browser, 200, elapsed=elapsed)
    check_preview_boundary(browser)
    check_late_refresh(browser)
    check_final_refresh(browser)
    check_refresh_owner(browser)
    check_id_limit(browser)
    for path, value, reason in [
        (DETAIL, "invalid", "JSON"),
        (DETAIL, {"current": {"id": 43}}, "作品编号"),
        (STATUS, {}, "采样路线"),
        (DETAIL, "failed", "请求失败"),
        (DETAIL + "&refresh=1", 503, "HTTP 503"),
        ("/api/model-fingerprint/status?refresh=1&work_id=42", 503, "HTTP 503"),
    ]:
        with preview(browser) as (reads, page, responses):
            responses[path] = value
            fetch(page, path)
            with rejected(reason):
                reads.finish()

    with preview(browser) as (reads, page, responses):
        responses[DETAIL] = '{"current":{"id":42,"judgment_revision":NaN}}'
        failed = page.evaluate("""u => fetch(u).then(r => r.json()).then(() => false, () => true)""", DETAIL)
        assert failed, "浏览器未拒绝无效 JSON"
        with rejected("JSON"):
            reads.finish()

    with preview(browser) as (reads, page, responses):
        responses[DETAIL] = "aborted"
        fetch(page, DETAIL)
        with rejected("意外中止"):
            reads.finish()
        responses[DETAIL] = {"current": {"id": 42}}
        fetch(page, DETAIL)
        reads.finish()

    with preview(browser) as (reads, page, responses):
        start_refresh(page, responses)
        with rejected("未完成"):
            reads.finish(timeout=150)

    for before in (True, False):
        with preview(browser) as (reads, page, responses):
            if before:
                start_refresh(page, responses)
            reads.leaving_preview(page)
            if not before:
                start_refresh(page, responses)
            with page.expect_event("requestfailed"):
                page.locator("#preview-pass").click()
            assert page.evaluate("window.pendingRead") == "AbortError"
            assert page.locator("button").inner_text() == "saved"
            reads.finish()

    # 已经中止的读取和其他作品的刷新都不能被当前操作豁免。
    with preview(browser) as (reads, page, responses):
        reads.leaving_preview(page)
        responses[DETAIL] = "aborted"
        fetch(page, DETAIL)
        page.locator("#preview-pass").click()
        with rejected("意外中止"):
            reads.finish()

    with preview(browser) as (reads, page, responses):
        reads.leaving_preview(page)
        start_refresh(page, responses, "/api/workbench/review?id=43")
        with page.expect_event("requestfailed"):
            page.locator("#preview-pass").click()
        with rejected("当前预览"):
            reads.finish()

    with reading_page(browser) as (page, responses):
        detail = DETAIL + "&refresh=1"
        status = "/api/model-fingerprint/status?refresh=1&work_id=42"
        responses[detail], responses[status] = responses[DETAIL], responses[STATUS]
        reads = ReviewReads(BASE)
        reads.watch(page)
        reads.begin(page, 42)
        fetch(page, detail, status)
        reads.wait()
        reads.finish()

    with preview(browser) as (reads, page, responses), reading_page(browser) as (other, _):
        reads.watch(other)
        for target in (other, page):
            reads.begin(target, 42)
            fetch(target, STATUS)
            with rejected("缺少评审详情"):
                reads.wait(timeout=250)


def check_evidence(browser):
    page = browser.new_page(service_workers="block", viewport={"width": 320, "height": 568})
    try:
        page.set_content('<dialog open style="height:80px;overflow:auto"><div style="height:400px">fixture</div>end</dialog>')
        dialog = page.get_by_role("dialog")
        with TemporaryDirectory() as directory:
            diagnostics = Diagnostics(directory)
            with rejected("末项被遮挡"):
                with diagnostics.dialog_evidence(dialog, "320x568"):
                    dialog.evaluate("d => d.scrollTop = d.scrollHeight")
                    raise AssertionError("末项被遮挡")
            diagnostics.finish(False)
            report = diagnostics.directory
            failed = report / "dialog-320x568-failed.png"
            if not failed.exists() or failed.name not in (report / "index.html").read_text():
                raise AssertionError("未记录失败截图")
            if failed.read_bytes() == (report / "dialog-320x568.png").read_bytes():
                raise AssertionError("未记录滚动后的画面")
    finally:
        page.close()


if __name__ == "__main__":
    with sync_playwright() as pw:
        browser = pw.chromium.launch(channel="chromium", args=["--host-resolver-rules=MAP * ~NOTFOUND", "--no-proxy-server"])
        try:
            check_reads(browser)
            check_evidence(browser)
        finally:
            browser.close()
    print("评审故障对照通过")
