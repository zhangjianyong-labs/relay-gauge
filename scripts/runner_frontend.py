"""前端按文件选测。结构检查不代替浏览器行为验收。"""

from html.parser import HTMLParser
from pathlib import Path
import re

from test_manifest import BROWSER_SCENARIOS


# 只标记确实依赖浏览器的入口，如扩展授权、跨页跳转、跨会话更新。
BROWSER_INPUTS = {
    "workspace": {
        "scripts/accept-browser.py", "scripts/seed-codex-overview-fixture.py",
        "browser-extension/worker.js", "browser-extension/manifest.json",
        "browser-extension/authorize.js", "browser-extension/authorize.html",
        "web/browser-relay.js", "internal/relaygauge/workspace_auth.go", "internal/relaygauge/browser_download.go",
        "browser-extension/embed.go", "browser-extension/request-control.js",
    },
    "review": {"scripts/review_checks.py", "scripts/review_controls.py", "scripts/review_probe.py",
               "scripts/seed-codex-overview-fixture.py", "web/notifications.js", "web/review-reminders.js",
               "internal/relaygauge/notification_events.go"},
    "desktop": {
        "scripts/accept-desktop-fixture.py", "scripts/seed-codex-overview-fixture.py",
        "web/desktop-notifications.js", "browser-extension/desktop.html",
        "browser-extension/desktop.js", "browser-extension/desktop-grant.js", "internal/relaygauge/browser_notifications.go",
    },
    "route": {
        "web/probe-budget.js", "internal/relaygauge/probe_budget.go", "internal/relaygauge/site_egress.go",
        "internal/relaygauge/site_egress_view.go", "internal/relaygauge/codex_routes_store.go",
        "internal/relaygauge/codex_routes_http.go", "internal/relaygauge/local_route_fixture_test.go",
    },
    "fingerprint": {"web/model-fingerprint.js", "internal/relaygauge/model_fingerprint_http.go"},
    "quality-override": {"scripts/accept-desktop-fixture.py", "internal/relaygauge/quality_closure.go",
                         "internal/relaygauge/codex_routes_quality.go",
                         "internal/relaygauge/codex_routes_override_test.go"},
    "service-nodes": {"web/relay-overview.js", "internal/relaygauge/node_identity.go",
                      "internal/relaygauge/codex_active_requests.go", "internal/relaygauge/service_node_browser_test.go"},
}


def browser_scenarios(path):
    if path in {"requirements.txt", "internal/relaygauge/local_workspace_test.go"}:
        return set(BROWSER_SCENARIOS)
    return {name for name, inputs in BROWSER_INPUTS.items() if path in inputs or path == f"scripts/accept-{name}.py"}


class Page(HTMLParser):
    """检查项目静态页面的配对标签和重复 ID。"""

    void = set("area base br col embed hr img input link meta param source track wbr".split())

    def __init__(self):
        super().__init__()
        self.stack = []
        self.ids = set()
        self.tags = 0

    def handle_starttag(self, tag, attrs):
        self.tags += 1
        if tag not in self.void:
            self.stack.append(tag)
        identifier = dict(attrs).get("id")
        if identifier:
            if identifier in self.ids:
                raise ValueError("重复 ID")
            self.ids.add(identifier)

    def handle_endtag(self, tag):
        if tag not in self.void and (not self.stack or self.stack.pop() != tag):
            raise ValueError("标签不匹配")

    def close(self):
        super().close()
        if not self.tags or self.stack:
            raise ValueError("标签缺失或未闭合")


def check_css(text):
    # 字符串、注释和转义中的分隔符不参与配对。
    tokens = re.finditer(r'''/\*.*?\*/|/\*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|\\.|["'{}()\[\]]''', text, re.S)
    pairs = {"{": "}", "(": ")", "[": "]"}
    stack = []
    rules = 0
    for token in tokens:
        value = token[0]
        if value in pairs:
            rules += value == "{"
            stack.append(pairs[value])
        elif value in pairs.values():
            if not stack or stack.pop() != value:
                raise ValueError("样式分隔符不匹配")
        elif value in ('"', "'", "/*"):
            raise ValueError("字符串或注释未闭合")
    if not rules or stack:
        raise ValueError("缺少样式规则或分隔符未闭合")


def read_asset(path, source):
    if source is not None:
        return source.read(path)
    file = Path(path)
    if file.is_symlink() or any(parent.is_symlink() for parent in file.parents):
        raise ValueError("静态文件不能是符号链接")
    return file.read_text(encoding="utf-8")


def check_removed(file, source):
    # Git 选测保留改名前后的路径，在旧路径上检查同目录是否还直接引用该文件。
    if source is None:
        remaining = file.parent.iterdir() if file.parent.is_dir() else ()
    else:
        remaining = (Path(path) for path in source.files if Path(path).parent == file.parent)
    reference = re.compile(r"(?<![\w.-])" + re.escape(file.name) + r"(?![\w.-])")
    for sibling in remaining:
        if sibling.suffix in {".html", ".css", ".js", ".json", ".go"}:
            if reference.search(read_asset(str(sibling), source)):
                raise ValueError("仍在引用已删除的静态文件")


def check_static(paths, source=None):
    checked = []
    for path in paths:
        try:
            exists = path in source if source is not None else Path(path).exists() or Path(path).is_symlink()
            if not exists:
                check_removed(Path(path), source)
            elif path.endswith(".css"):
                check_css(read_asset(path, source))
            elif path.endswith(".html"):
                page = Page()
                page.feed(read_asset(path, source))
                page.close()
            else:
                raise ValueError("未知类型")
        except (OSError, ValueError, AssertionError):
            raise RuntimeError(f"页面静态检查失败：{path}") from None
        checked.append(path)
    return checked


def node_suites(root, source):
    """从本次候选而非核验时的工作树读取同目录用例。"""
    if source is None:
        paths = [str(file) for file in Path(root).glob("*.test.cjs") if file.is_file() and not file.is_symlink()]
    else:
        paths = [name for name in source.files if name.endswith(".test.cjs") and Path(name).parent == Path(root)]
    return {name: read_asset(name, source) for name in sorted(paths)}


def select_asset(path, source, cache, selection, reason, scenarios):
    asset = Path(path)
    if path in {"browser-extension/authorize.html", "browser-extension/authorize.js"}:
        selection["gaps"].append(f"{path} 工作台场景未操作站点授权页，需另行核对授权与取消")
    static = asset.suffix in (".html", ".css")
    if static:
        selection["frontend_static"].add(path)
        reason(f"{path} → 页面静态结构检查")
        if asset.suffix == ".css":
            return

    root = asset.parts[0]
    if root not in cache:
        cache[root] = node_suites(root, source)
    suites = cache[root]
    # 例如 site.js 由 sub2api.test.cjs 测试，共享脚本可能被多组用例读取。
    target = str(asset.with_suffix(".test.cjs")) if asset.suffix == ".js" else path
    reference = re.compile(r"""['"`](?:\./)?""" + re.escape(asset.name) + r"""['"`]""")
    tests = {name for name, text in suites.items() if name == target or reference.search(text)}
    if tests:
        reason(f"{path} → 同名或直接引用的 Node 测试 " + "、".join(sorted(tests)))
    elif static or scenarios:
        return
    else:
        tests = set(suites)
        reason(f"{path} 无直接用例 → 扩到 {asset.parts[0]} 模块 Node 测试")
        selection.setdefault("gaps", []).append(f"{path} 缺少直接 Node 用例，需核对实际行为覆盖")
    selection["node_files"].update(tests)
    selection["node"] = True
