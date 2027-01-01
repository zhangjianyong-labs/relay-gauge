"""双会话评审场景的 API 验收和脱敏诊断。"""
from __future__ import annotations

from collections import Counter, deque
from contextlib import contextmanager, suppress
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import tempfile
from time import monotonic
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import Page, Request, TimeoutError as PlaywrightTimeoutError


@dataclass(frozen=True, eq=False)
class Preview:
    page: Page
    work: int | None


@dataclass
class ReviewRead:
    request: Request
    preview: Preview
    work: int | None
    path: str
    completed_at: float | None = None
    leaving: bool = False
    checked: bool = False


class ReviewReads:
    """按发起时的预览归属校验请求。每次打开同一作品也需要新的成功读取。"""

    def __init__(self, base):
        self.api = base + "api/"
        self.requests = {}
        self.completed = deque()
        self.previews = {}
        self.current = None

    def watch(self, page):
        # 首次打开前允许预取，仍检查响应，但不能满足后续预览的读取要求。
        self.previews[page] = Preview(page, None)

        def start(request):
            if not request.url.startswith(self.api):
                return
            url = urlsplit(request.url[len(self.api):])
            key = {"workbench/review": "id", "model-fingerprint/status": "work_id"}.get(url.path)
            if not key:
                return
            values = parse_qs(url.query, keep_blank_values=True).get(key, [])
            work = int(values[0]) if len(values) == 1 and re.fullmatch(r"[0-9]{1,19}", values[0]) else None
            self.requests[request] = ReviewRead(request, self.previews[page], work, url.path)

        def complete(request):
            read = self.requests.get(request)
            if read:
                read.completed_at = monotonic()
                self.completed.append(read)

        def clicked(next_work):
            previous = self.previews[page]
            if previous.work is not None:
                for read in self.requests.values():
                    if read.preview is previous and read.completed_at is None and read.work == previous.work:
                        read.leaving = True
            if next_work is not None:
                self.begin(page, int(next_work))

        page.expose_function("__reviewPreviewClick", clicked)
        page.on("request", start)
        page.on("requestfinished", complete)
        page.on("requestfailed", complete)

    def begin(self, page, work):
        self.current = self.previews[page] = Preview(page, work)

    def begin_on_click(self, page, work, selector):
        self.current = None
        self._on_click(page, selector, str(work))

    def leaving_preview(self, page):
        self._on_click(page, "#preview-pass, #preview-fail, #preview-dialog [data-close]", None)

    def _on_click(self, page, selector, next_work):
        # 等待可点击时仍可能刷新。在页面处理器 abort() 前标记旧请求，再切换作品。
        page.evaluate("""([selector, nextWork]) => {
            function onClick(event) {
                if (!event.isTrusted || !event.target.closest(selector)) return;
                document.removeEventListener('click', onClick, true);
                void window.__reviewPreviewClick(nextWork);
            }
            document.addEventListener('click', onClick, true);
        }""", [selector, next_work])

    def wait(self, timeout=8000):
        preview = self.current
        if preview is None:
            raise AssertionError("未捕获打开预览的点击")
        deadline = monotonic() + timeout / 1000
        for path, label in (("workbench/review", "评审详情"), ("model-fingerprint/status", "指纹状态")):
            def matches(request):
                read = self.requests.get(request)
                return read is not None and read.preview is preview and read.path == path

            self._validate_completed()
            while not any(read.checked and matches(read.request) for read in self.requests.values()):
                remaining = deadline - monotonic()
                if remaining <= 0:
                    raise AssertionError(f"当前页面本次操作缺少{label}成功读取")
                try:
                    preview.page.wait_for_event("requestfinished", predicate=matches, timeout=remaining * 1000)
                except PlaywrightTimeoutError:
                    # 超时边界也可能已收到完成事件，按校验后的实际状态判定。
                    deadline = monotonic()
                self._validate_completed()

    def finish(self, timeout=2000):
        # 通知列表归零时，另一窗口的详情刷新可能尚在传输。所有页面共用一个期限。
        deadline = monotonic() + timeout / 1000
        while True:
            self._validate_completed(deadline)
            pending = next((r for r in self.requests.values() if r.completed_at is None), None)
            remaining = deadline - monotonic()
            if pending is None or remaining <= 0:
                break
            try:
                pending.preview.page.wait_for_event(
                    "requestfinished", predicate=lambda req: req is pending.request,
                    timeout=remaining * 1000)
            except PlaywrightTimeoutError:
                # 失败和取消只触发 requestfailed。按最终状态复核，沿用取消规则。
                self._validate_completed(deadline)
                break

        reads = list(self.requests.values())
        for index, read in enumerate(reads):
            if read.completed_at is None:
                raise AssertionError("评审或指纹状态刷新未完成")
            if read.request.failure != "net::ERR_ABORTED" or read.leaving:
                continue
            if not any(later.checked and later.preview.page is read.preview.page
                       and later.work == read.work and later.path == read.path for later in reads[index + 1:]):
                raise AssertionError("评审或指纹状态刷新意外中止")

    def _validate_completed(self, deadline=None):
        # Playwright 在 response() 和 body() 期间会分派其他请求的完成事件。
        # 每次取队首校验，直到没有新完成的读取，避免遗漏先发后到的响应。
        while self.completed:
            read = self.completed[0]
            if deadline is not None and read.completed_at > deadline:
                raise AssertionError("评审或指纹状态刷新未完成")
            if read.work is None or not 0 < read.work < 2**63:
                raise AssertionError("评审请求作品编号无效")
            if read.preview.work is not None and read.work != read.preview.work:
                raise AssertionError("评审请求作品与当前预览不匹配")
            if not read.request.failure:
                validate(read.request.response(), read.work, read.path)
                read.checked = True
            elif read.request.failure != "net::ERR_ABORTED":
                raise AssertionError("评审或指纹状态请求失败")
            self.completed.popleft()


def reject_constant(_):
    # Python 默认允许 NaN 和 Infinity，浏览器的 Response.json() 会拒绝它们。
    raise ValueError("非法 JSON 常量")


def validate(response, work, path):
    if response.status != 200:
        raise AssertionError(f"评审读取 HTTP {response.status}")
    try:
        data = json.loads(response.body().decode("utf-8-sig"), parse_constant=reject_constant)
    except ValueError:
        raise AssertionError("评审响应 JSON 无效") from None
    if not isinstance(data, dict):
        raise AssertionError("评审响应 JSON 应为对象")
    if path == "workbench/review":
        current = data.get("current")
        if not isinstance(current, dict) or type(current.get("id")) is not int or current["id"] != work:
            raise AssertionError("评审作品编号不匹配")
    else:
        route = data.get("current_route")
        if not isinstance(route, dict) or route.get("mode") != "direct":
            raise AssertionError("合成站点缺少预期的直连采样路线")


class Diagnostics:
    """仅在明确选择时保存合成弹窗和固定类别的计数。"""

    def __init__(self, output):
        root = Path(output).resolve(strict=True)
        if (not Path(output).is_absolute() or root.is_relative_to(Path.cwd().resolve())
                or not root.is_dir() or root.stat().st_uid != os.getuid() or root.stat().st_mode & 0o077):
            raise ValueError("诊断目录须为仓库外当前用户的私有绝对目录")
        self.directory = Path(tempfile.mkdtemp(prefix="review-", dir=root))
        self.counts = Counter()
        self.images = []
        self.durations = []

    def watch(self, page, base):
        def count(key):
            self.counts[key] += 1

        def console(message):
            if message.type in ("error", "warning"):
                count("console " + message.type)

        def category(request):
            # 仅保留固定类别，不记录动态段、参数、请求内容或浏览器消息。
            if not request.url.startswith(base + "api/"):
                return "other"
            path = request.url[len(base + "api/"):].split("?")[0]
            for group in ("notifications", "runs", "workbench", "codex", "relay", "login", "events",
                          "model-fingerprint", "stations", "settings", "billing", "config"):
                if path.split("/")[0] == group:
                    return group
            return "other"

        def response(res):
            if res.url.startswith(base + "api/"):
                count(f"API {category(res.request)} HTTP {res.status}")

        def finished(request):
            if request.url.startswith(base + "api/"):
                duration = request.timing["responseEnd"]
                if duration >= 0:
                    self.durations.append(round(duration))

        page.on("requestfinished", finished)
        page.on("console", console)
        page.on("response", response)
        page.on("pageerror", lambda _: count("pageerror"))

        def failed(request):
            # 跳转可能中止登录响应体读取，保留事件并区分未收到成功响应的失败。
            if (request.url == base + "api/login" and request.method == "POST"
                    and request.failure == "net::ERR_ABORTED"):
                res = request.response()
                if res and res.ok:
                    count("登录收到成功响应后中止读取")
                    return
            count("requestfailed " + category(request))

        page.on("requestfailed", failed)

    def capture(self, dialog, size, timeout=8000):
        name = f"dialog-{size}.png"
        dialog.screenshot(path=self.directory / name, animations="disabled", timeout=timeout)
        self.images.append(name)

    def finish(self, passed):
        status = "页面断言通过" if passed else "页面检查中断或失败"
        rows = "".join(f"<li>{key} × {count}</li>" for key, count in sorted(self.counts.items()))
        if self.durations:
            rows += f"<li>已完成 API 请求最长耗时 {max(self.durations)} ms</li>"
        images = "".join(f'<figure><img src="{name}" alt="{name}"><figcaption>{name}</figcaption></figure>'
                         for name in self.images)
        (self.directory / "index.html").write_text(
            '<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>评审诊断</title>'
            '<style>body{font:16px/1.6 sans-serif;max-width:64rem;margin:3em auto;padding:1em}'
            'img{max-width:100%}figure{margin:2em 0}</style>'
            f'<h1>评审中心 · {status}</h1><p>仅作本机诊断。含模拟接口，整体结果与清理以运行器为准。</p>'
            f'<ul>{rows}</ul>{images}</html>', encoding="utf-8")

    @contextmanager
    def dialog_evidence(self, dialog, size):
        try:
            self.capture(dialog, size)
            yield
        except Exception:
            # 只截取仍然可见的合成弹窗。浏览器或磁盘故障不能掩盖原始失败。
            with suppress(Exception):
                if dialog.is_visible():
                    self.capture(dialog, size + "-failed", timeout=1500)
            raise
