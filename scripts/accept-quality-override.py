"""双入口工作台：从双渠道通知处理持久关闭与手动恢复。"""
import json
import sys
from importlib import import_module
from importlib.metadata import version
from tempfile import TemporaryDirectory

from playwright.sync_api import expect, sync_playwright


desktop = import_module("accept-desktop-fixture")


def configure(page, robot):
    def settings():
        page.locator("#notification-bell").click()
        page.locator("#notification-settings").click()

    settings()
    worker = desktop.authorize_desktop(page)
    interval = page.locator("#review-reminder-interval")
    expect(interval).to_have_value("15")
    interval.fill("7")
    page.locator("#review-reminder-save").click()
    expect(page.locator("#review-reminder-status")).to_contain_text("已保存")
    for field in ("webhook", "secret"):
        page.locator("#feishu-" + field).fill(robot[field])
    page.locator("#feishu-save").click()
    expect(page.locator("#feishu-message")).to_contain_text("已保存")
    page.locator("#feishu-test").click()
    expect(page.locator("#feishu-result")).to_contain_text("签名")
    form = page.locator("#notification-feishu")
    form.locator('input[value="feishu"]').check()
    form.locator('input[value="first"]').uncheck()
    form.locator('button[type="submit"]').click()
    expect(form.locator(".action-message")).to_contain_text("已保存")
    page.reload()
    settings()
    expect(interval).to_have_value("7")
    expect(page.locator("#review-reminder-enabled")).to_be_checked()
    expect(form.locator('input[value="feishu"]')).to_be_checked()
    expect(form.locator('input[value="first"]')).not_to_be_checked()
    expect(page.locator('#notification-browser input[value="first"]')).to_be_checked()
    expect(page.locator('#notification-browser input[value="browser"]')).to_be_checked()
    expect(page.locator("#feishu-result")).to_contain_text("签名")
    assert "fixture-" not in page.locator("#feishu-robot").inner_text()
    for field in ("webhook", "secret"):
        control = page.locator("#feishu-" + field)
        expect(control).to_have_value("")
        assert control.get_attribute("placeholder").startswith("已设置")
    page.locator("#notification-settings-dialog [data-close]").click()
    return worker


def check(context, base, robot):
    page = context.new_page()
    page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(base) else route.abort())
    page.goto(base)
    worker = configure(page, robot)
    row = page.locator("#codex-relay-models tr").filter(has=page.get_by_text("gpt-5.5", exact=True))
    channel = row.locator(".route-channel-line")
    issued = page.request.post(base + "api/codex/key/issue", data={})
    assert issued.ok
    key = issued.json()["client_key"]

    def relay(status):
        response = page.request.post(base + "v1/chat/completions", headers={"Authorization": "Bearer " + key},
                                     data={"model": "gpt-5.5", "messages": [{"role": "user", "content": "fixture"}]})
        assert response.status == status
        if status == 503:
            assert response.json()["error"]["code"] == "relay_quality_unavailable"

    other = context.new_page()
    other.bring_to_front()
    relay(503)
    relay(503)
    desktop.tick(worker, 1)
    assert worker.evaluate("mock.notices[0].message.includes('质量暂停')")
    other.close()
    page.locator("#notification-bell").click()
    page.locator("#notification-exceptions").click()
    paused = page.locator("#notification-list .notification-item").filter(has_text="因质量暂停转发")
    expect(paused).to_have_count(1)
    events = page.request.get(base + "api/notifications?view=exceptions").json()["items"]
    event, = [item for item in events if item["event"] == "quality_paused"]
    assert worker.evaluate("mock.notices[0].id.split(':').pop()") == str(event["id"])
    paused.click()
    expect(row).to_be_visible()
    expect(row).to_have_attribute("aria-current", "true")
    expect(row.locator(".route-actions").get_by_role("button", name="复测")).to_be_visible()
    expect(row.get_by_role("button", name="修改")).to_be_visible()
    expect(channel).to_contain_text("人工：不过关")
    restore = channel.get_by_role("button", name="手动恢复人工评审")
    page.once("dialog", lambda dialog: dialog.dismiss())
    restore.click()
    relay(503)
    page.once("dialog", lambda dialog: dialog.accept())
    with page.expect_request("**/api/workbench/quality/restore") as sent:
        restore.click()
    payload = sent.value.post_data_json
    assert payload["reason"] == "manual" and payload["revision"] > 0
    expect(restore).to_have_count(0)
    expect(channel).to_contain_text("人工：不过关")
    relay(200)


with TemporaryDirectory() as tmp, sync_playwright() as playwright:
    base = sys.argv[1] + "/"
    password, config = sys.stdin.read().splitlines()
    browser = desktop.desktop_context(playwright, tmp, base, password)
    try:
        check(browser, base, json.loads(config))
        chromium_version = browser.browser.version
    finally:
        browser.close()

print("browser_passed quality-override", chromium_version, version("playwright"))
