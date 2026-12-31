"""离线核对工作台功能地图的本地引用、静态入口及验收场景。"""

from pathlib import Path
import posixpath
import re
import sys
from urllib.parse import unquote

sys.path.insert(0, str(Path(__file__).resolve().parent))
from runner_docs import markdown
from runner_frontend import Page
from test_manifest import BROWSER_SCENARIOS


ROOT = Path(__file__).resolve().parents[1]
MAP = "docs/agents/feature-map.md"
HTML = "web/index.html"


class Workbench(Page):
    def __init__(self):
        super().__init__()
        self.pages = set()

    def handle_starttag(self, tag, attrs):
        super().handle_starttag(tag, attrs)
        if tag == "button" and (page := dict(attrs).get("data-page")):
            self.pages.add(page)


def local_file(root, name, location):
    # 先按仓库相对路径检查各级目录，不跟随文档给出的符号链接。
    path = root
    relative = Path(name)
    try:
        if relative.is_absolute() or {"..", ".git"}.intersection(relative.parts):
            raise ValueError
        for part in relative.parts:
            path /= part
            if path.is_symlink():
                raise ValueError
        if path.is_file():
            return path
    except (OSError, ValueError):
        pass
    raise ValueError(f"{location} 请核对仓库内普通文件，目标缺失或路径不安全")


def check_links(root, text):
    headings, links, fence = markdown(text)
    if fence or not links:
        raise ValueError(f"{MAP} 代码围栏未闭合或缺少链接")
    targets = set()
    anchors = {MAP: headings}
    for href in links:
        if re.match(r"(?:https?://|mailto:|//)", href, re.I):
            continue
        offset = text.find(f"]({href})")
        line = text.count("\n", 0, offset if offset >= 0 else max(0, text.find(href))) + 1
        location = f"{MAP}:{line} 本地链接"
        name, _, anchor = href.partition("#")
        name = unquote(name.partition("?")[0])
        target = posixpath.normpath(posixpath.join(posixpath.dirname(MAP), name)) if name else MAP
        file = local_file(root, target, location)
        targets.add(target)
        if anchor and file.suffix == ".md":
            if target not in anchors:
                try:
                    anchors[target] = markdown(file.read_text(encoding="utf-8"))[0]
                except (OSError, UnicodeError):
                    raise ValueError(f"{location} 无法读取目标文档") from None
            if unquote(anchor) not in anchors[target]:
                raise ValueError(f"{location} 标题锚点不存在")
    return targets


def check_references(text, page):
    in_table = False
    ids, pages, scenarios = set(), set(), set()
    fence = None
    for number, line in enumerate(text.splitlines(), 1):
        marker = re.match(r"^ {0,3}(`{3,}|~{3,})(.*)$", line)
        if fence:
            if marker and marker[1].startswith(fence) and not marker[2].strip():
                fence = None
            continue
        if marker:
            fence = marker[1]
            continue
        location = f"{MAP}:{number}"
        if not line.startswith("|"):
            in_table = False
        elif "相关浏览器场景" in line:
            in_table = True
        if in_table:
            names = re.findall(r"`([^`]+)`", line.rstrip().removesuffix("|").rsplit("|", 1)[-1])
            if any(name not in BROWSER_SCENARIOS for name in names):
                raise ValueError(f"{location} 表中浏览器场景未登记")
            scenarios.update(names)
        for code in re.findall(r"`([^`]+)`", line):
            if code.startswith("#"):
                identifier = re.split(r"[\s.\[:>]", code[1:], maxsplit=1)[0]
                if identifier not in page.ids:
                    raise ValueError(f"{location} {HTML} 中不存在该静态 ID")
                ids.add(identifier)
            if code.startswith("[data-page"):
                entry = re.fullmatch(r"""\[data-page\s*=\s*(["'])([\w-]+)\1\]""", code)
                if not entry or entry[2] not in page.pages:
                    raise ValueError(f"{location} {HTML} 中不存在该 data-page 入口")
                pages.add(entry[2])
            if "--scenario" in code:
                values = re.findall(r"--scenario(?:\s+|=)(\S+)", code)
                if len(values) != code.count("--scenario") or not set(values).issubset(BROWSER_SCENARIOS):
                    raise ValueError(f"{location} --scenario 示例未登记")
    if not ids or not pages or not scenarios:
        raise ValueError(f"{MAP} 缺少静态 ID、data-page 入口或表中浏览器场景")
    return len(ids), len(pages), len(scenarios)


def check(root=ROOT):
    try:
        text = local_file(root, MAP, MAP).read_text(encoding="utf-8")
    except (OSError, UnicodeError):
        raise ValueError(f"{MAP} 无法读取 UTF-8 文档") from None
    page = Workbench()
    try:
        page.feed(local_file(root, HTML, HTML).read_text(encoding="utf-8"))
        page.close()
    except (OSError, ValueError, AssertionError):
        raise ValueError(f"{HTML} 无法读取或页面结构无效") from None
    check_links(root, text)
    return check_references(text, page)


if __name__ == "__main__":
    try:
        ids, pages, scenarios = check()
    except ValueError as error:
        sys.exit(str(error))
    print(f"功能地图本地引用通过，静态 ID {ids} 个，页面入口 {pages} 个，表中场景 {scenarios} 个")
