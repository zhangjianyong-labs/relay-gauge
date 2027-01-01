"""隔离 Chromium 诊断自检。仅运行合成页面，退出码表示检测器是否通过对照。"""
import argparse
from importlib.metadata import version
from pathlib import Path

from playwright.sync_api import sync_playwright


def require(ok, label):
    if not ok:
        raise RuntimeError(label)


def exercise(page, broken):
    errors, statuses = [], []
    page.on("pageerror", lambda _: errors.append(True))
    page.on("response", lambda r: statuses.append(r.status))
    page.set_default_timeout(3000)
    page.set_viewport_size({"width": 390, "height": 844})
    page.route("**/*", lambda r: r.fulfill(status=503 if broken else 200, body="fixture"))
    page.route("https://fixture.test/", lambda r: r.fulfill(content_type="text/html", body="""<!doctype html><style>body{margin:0}</style><input>
        <button onclick="this.textContent=document.querySelector('input').value">go</button>"""))
    page.goto("https://fixture.test/")
    statuses.clear()
    page.fill("input", "done")
    page.click("button")
    require(page.inner_text("button") == "done", "点击未生效")
    require(page.screenshot().startswith(b"\x89PNG"), "截图失败")
    if broken:
        page.evaluate("""() => {
          const cover = document.createElement('div');
          cover.style.cssText = 'position:absolute;inset:0;width:600px;background:white';
          document.body.append(cover);
        }""")
        with page.expect_event("pageerror"):
            page.add_script_tag(content="throw Error('fixture')")
    blocked, overflow = page.locator("button").evaluate("""b => {
      const r = b.getBoundingClientRect();
      return [!b.contains(document.elementFromPoint(r.x+r.width/2, r.y+r.height/2)),
              document.documentElement.scrollWidth > innerWidth];
    }""")
    with page.expect_response("https://fixture.test/api"):
        page.evaluate("fetch('/api').then(r => r.text())")
    require(blocked == broken, "遮挡检测不符")
    require(overflow == broken, "溢出检测不符")
    require(bool(errors) == broken, "脚本异常检测不符")
    require(statuses == [503 if broken else 200], "HTTP 状态检测不符")


def check_save(page, broken):
    """模拟保存后重新读取，证明只断言 HTTP 200 会漏掉持久化失败。"""
    stored = "old"

    def save(route):
        nonlocal stored
        if route.request.method == "POST" and not broken:
            stored = "new"
        route.fulfill(json={"value": stored})

    page.route("https://fixture.test/state", save)
    status = page.evaluate("async () => (await fetch('/state', {method:'POST'})).status")
    page.reload()
    actual = page.evaluate("async () => (await (await fetch('/state')).json()).value")
    require(status == 200 and actual == ("old" if broken else "new"), "保存回读对照不符")


def check_browser(browser):
    for broken in (False, True):
        page = browser.new_page(service_workers="block")
        try:
            exercise(page, broken)
            check_save(page, broken)
        finally:
            page.close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--headed", action="store_true")
    args = parser.parse_args()
    pin = "playwright==" + version("playwright")
    require(pin in (Path.cwd() / "requirements.txt").read_text().splitlines(), "Playwright 版本不匹配")
    with sync_playwright() as pw:
        browser = pw.chromium.launch(channel="chromium", headless=not args.headed,
                                     args=["--no-proxy-server", "--host-resolver-rules=MAP * ~NOTFOUND"])
        try:
            check_browser(browser)
        finally:
            browser.close()
    print("正常和故障对照通过，已验证交互、截图、遮挡、溢出、脚本异常、HTTP 状态及保存回读")


if __name__ == "__main__":
    main()
