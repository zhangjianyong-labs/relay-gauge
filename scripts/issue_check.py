"""离线检查发布草稿，或只读核对 GitHub 父工单和直接子工单的验收清单。"""

import argparse
from dataclasses import dataclass, field
from html.parser import HTMLParser
import json
from pathlib import Path
import re
import subprocess
import sys
import time
from typing import Optional

sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_stats import stats


class VerificationError(Exception):
    """未取得可核实的完整工单数据。"""


class RequestDenied(VerificationError):
    """请求被拒，禁止重试或继续写入。"""


class RateLimited(RequestDenied):
    """明确的限流信号，优先于同时出现的超时诊断。"""


class ReadCommandError(VerificationError):
    """命令不可执行或没有可识别的瞬时故障。"""


class NetworkError(VerificationError):
    """可暂时重试的网络错误，不保留 gh 的原始诊断。"""


def pending_lines(body):
    """Line numbers understood by batch delivery, including historical lists."""
    if not isinstance(body, str) or re.search(r'(?m)^\s*(```|~~~)', body):
        raise VerificationError('正文含代码围栏或非文本，需人工核对清单')
    return [index for index, line in enumerate(body.splitlines(), 1)
            if re.match(r'^ *[-+*] \[ \] +\S', line)]


def check_draft(path):
    try:
        body = path.read_text(encoding="utf-8-sig")
    except (OSError, UnicodeError):
        raise VerificationError("无法读取 UTF-8 工单草稿") from None
    pending = pending_lines(body)
    if "<!--" in body or re.search(r'(?im)^\s*</?[a-z][\w-]*(?=[\s/>]|$)', body):
        raise VerificationError("草稿含隐藏或嵌套正文，请改用普通 Markdown")
    section = False
    items = []
    for index, line in enumerate(body.splitlines(), 1):
        if not line.strip():
            continue
        if line.startswith("## "):
            section = line[3:].strip().casefold() in {
                "testing decisions", "acceptance criteria", "验收标准", "验收条件", "验收清单", "测试决策"}
        elif section:
            if not re.match(r"^- \[ \] +\S", line):
                raise VerificationError(f"第 {index} 行验收项应使用 - [ ] 加空格及非空说明")
            items.append(index)
        elif re.match(r"^\s*(?:(?:>|[-+*]|\d+[.)])\s*)+\[[ xX]\]", line):
            raise VerificationError(f"第 {index} 行复选框应归入验收章节")
    if not items or items != pending:
        raise VerificationError("请在 ## Testing Decisions 或 ## Acceptance criteria 下列出未勾选的验收项")
    return len(items)


BACKOFF = (0.25, 0.5)


def rejected(diagnostic):
    return re.search(rb"http(?:/[\d.]+)? 4\d\d\b|rate[ _-]?limit|forbidden|unauthorized|permission|bad credentials|"
                     rb"not accessible|requires authentication|authentication failed|returned error: 4\d\d\b",
                     diagnostic, re.I)


def retry_read(read, *, deadline, backoff):
    """仅供只读网络命令使用，同一查询的各页共享截止时间和退避迭代器。"""
    retry = False
    while True:
        # 联合检查会汇总多项核验错误；拒绝或耗尽预算后，后续检查不得再发请求。
        if stats.stopped.is_set():
            raise VerificationError("已停止后续请求")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        try:
            result = read(remaining, retry)
            if time.monotonic() >= deadline:
                break
            return result
        except subprocess.TimeoutExpired:
            pass
        except subprocess.CalledProcessError as error:
            diagnostic = (error.stderr or b"").lower()
            # gh --include 可能只在 stdout 的首行给出拒绝状态，正文不参与诊断。
            status = re.match(rb"HTTP/[\d.]+ (4\d\d)\b", error.stdout or b"", re.I)
            if status:
                diagnostic = b"http " + status[1] + b"\n" + diagnostic
            if rejected(diagnostic):
                stats.stopped.set()
                if re.search(rb"(?:http(?:/[\d.]+)?|returned error:) 429\b|rate[ _-]?limit", diagnostic):
                    raise RateLimited("GitHub 请求被限流，请检查限流状态") from None
                raise RequestDenied("GitHub 请求被拒绝，请检查权限和限流状态") from None
            if error.returncode < 0 or not re.search(
                    rb"\btimeout\b|timed out|connection (reset|refused)|temporary failure|"
                    rb"\beof\b|stream error|broken pipe|network is unreachable|"
                    rb"(?:http(?:/[\d.]+)?|returned error:) (502|503|504)\b", diagnostic):
                raise ReadCommandError("GitHub 查询失败，请检查网络和读取权限") from None
        except OSError:
            raise ReadCommandError("无法执行查询命令，请检查安装和权限") from None
        delay = next(backoff, None)
        if delay is None or deadline - time.monotonic() <= delay:
            break
        stats.sleep(delay)
        retry = True
    stats.stopped.set()
    raise NetworkError("GitHub 网络异常，重试次数或时间预算耗尽，无法核实")


def _request(command, *, deadline, backoff, page=False, objects=None, payload=None, cwd=None):
    def read(remaining, retry):
        with stats.request(page=page, retry=retry, objects=objects):
            return subprocess.run(command, cwd=cwd, input=payload, capture_output=True,
                                  check=True, timeout=remaining).stdout

    return retry_read(read, deadline=deadline, backoff=backoff)


def _decode(body):
    try:
        return json.loads(body)
    except ValueError:
        raise VerificationError("GitHub 返回的 JSON 无效或不完整") from None


def read_graphql(query, variables, *, objects, timeout=60, page=False, backoff=None):
    """只执行显式 query。每页调用一次，objects 为本页请求的业务对象数。"""
    if (not isinstance(query, str) or not re.match(r"\s*query\b", query)
            or re.search(r"\b(?:mutation|subscription)\b", query)
            or not isinstance(variables, dict) or type(objects) is not int or objects < 1):
        raise VerificationError("GraphQL 仅支持只读查询和明确的对象数")
    if backoff is None:
        backoff = iter(BACKOFF)
    payload = json.dumps(dict(query=query, variables=variables)).encode()
    raw = _request(["gh", "api", "graphql", "--input", "-"], payload=payload, objects=objects,
                   deadline=time.monotonic() + min(60, timeout), backoff=backoff, page=page)
    result = _decode(raw)
    if not isinstance(result, dict) or result.get("errors") or not isinstance(result.get("data"), dict):
        stats.stopped.set()
        raise VerificationError("GraphQL 查询异常或数据不完整")
    return result["data"]


def _page_links(headers, current):
    # 只有完整解析各个 Link 才能确认末页。GitHub 可将多种关系放在同一行。
    relations = {}
    for value in re.findall(rb"(?im)^link:[ \t]*(.*)$", headers):
        for part in re.split(rb",\s*(?=<)", value):
            link = re.fullmatch(rb'<([^<>\s]+)>\s*;\s*rel\s*=\s*(?:"([a-z ]+)"|([a-z]+))\s*', part, re.I)
            if not link:
                raise VerificationError("GitHub 分页链接格式异常")
            pages = re.findall(rb"[?&]page=([^&]*)", link[1])
            names = (link[2] or link[3]).lower().split()
            if not names or len(pages) != 1 or not re.fullmatch(rb"[1-9]\d*", pages[0]):
                raise VerificationError("GitHub 分页链接缺少有效关系或页码")
            try:
                page = int(pages[0])
            except ValueError:
                raise VerificationError("GitHub 分页页码异常") from None
            for name in names:
                if name not in (b"next", b"last", b"prev", b"first") or name in relations:
                    raise VerificationError("GitHub 分页链接关系异常")
                relations[name] = page
    for name, page in ((b"first", 1), (b"prev", current - 1), (b"next", current + 1)):
        if name in relations and relations[name] != page:
            raise VerificationError("GitHub 分页不连续")
    return relations


def read_api(endpoint, *options, timeout=60, retries=2, cwd=None):
    deadline = time.monotonic() + min(60, timeout)
    backoff = iter(BACKOFF[:max(0, retries)])
    command = ["gh", "api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
    if not options:
        return _decode(_request([*command, endpoint], deadline=deadline, backoff=backoff, cwd=cwd))
    if options != ("--paginate", "--slurp"):
        raise VerificationError("未知的只读查询参数")
    # 一次只取一页，失败只重试本页。绝不把响应里的 URL 直接交给 gh。
    pages = []
    last = None
    target = endpoint
    while True:
        raw = _request([*command, target, "--include"], deadline=deadline, backoff=backoff, page=True, cwd=cwd)
        headers, split, body = raw.replace(b"\r\n", b"\n").partition(b"\n\n")
        if not split or not re.match(rb"HTTP/\S+ 200\b", headers):
            raise VerificationError("GitHub 分页响应头异常")
        pages.append(_decode(body))
        links = _page_links(headers, len(pages))
        if b"last" in links:
            if last is not None and links[b"last"] != last:
                raise VerificationError("GitHub 分页总数变化")
            last = links[b"last"]
        if b"next" not in links:
            if last is not None and len(pages) != last:
                raise VerificationError("GitHub 分页缺少下一页")
            return pages
        if last is not None and len(pages) >= last:
            raise VerificationError("GitHub 分页超出末页")
        target = f"{endpoint}&page={len(pages) + 1}"


def list_rows(endpoint, label, *, cwd=None):
    result = read_api(endpoint, "--paginate", "--slurp", cwd=cwd)
    if (not isinstance(result, list) or not result
            or any(not isinstance(page, list) or (not page and len(result) > 1) for page in result)):
        raise VerificationError(f"{label} 分页格式异常")
    return [row for page in result for row in page]


class Checklist(HTMLParser):
    def __init__(self):
        super().__init__()
        self.checked = 0
        self.missing = []
        self.labels = []

    def handle_starttag(self, tag, attrs):
        if tag == "li":
            self.labels.append(None)
        elif tag == "input" and self.labels and dict(attrs).get("type") == "checkbox":
            if "checked" in dict(attrs):
                self.checked += 1
            else:
                self.labels[-1] = []
                self.missing.append(self.labels[-1])

    def handle_data(self, data):
        if self.labels and self.labels[-1] is not None:
            self.labels[-1].append(data)

    def handle_endtag(self, tag):
        if tag == "li" and self.labels:
            self.labels.pop()


@dataclass
class Issue:
    repository: str
    number: int
    state: str
    state_reason: Optional[str]
    checked: int
    missing: list[str]
    body_html: str = field(default="", repr=False)
    comment_count: Optional[int] = None

    @property
    def has_checklist(self):
        return bool(self.checked or self.missing)

    @property
    def complete(self):
        return self.checked > 0 and not self.missing

    @property
    def closed_with_gaps(self):
        return self.state == "closed" and bool(self.missing)


def parse_issue(raw):
    if (not isinstance(raw, dict) or "pull_request" in raw
            or type(raw.get("number")) is not int or raw["number"] < 1
            or raw.get("state") not in ("open", "closed")
            or not isinstance(raw.get("repository_url"), str)):
        raise VerificationError("工单字段不完整或类型异常")
    match = re.fullmatch(r"https://api\.github\.com/repos/([\w.-]+/[\w.-]+)", raw["repository_url"])
    if not match:
        raise VerificationError("无法识别工单所在仓库")
    html = raw.get("body_html")
    if html is None and "body" in raw and raw["body"] in (None, ""):
        html = ""
    if not isinstance(html, str):
        raise VerificationError("缺少工单渲染正文")
    checklist = Checklist()
    checklist.feed(html)
    checklist.close()
    missing = []
    for parts in checklist.missing:
        text = " ".join("".join(parts).split())
        missing.append("".join(char for char in text if char.isprintable()))
    return Issue(match[1], raw["number"], raw["state"], raw.get("state_reason"),
                 checklist.checked, missing, html, raw.get("comments"))


def check_issues(parent_number: int) -> list[Issue]:
    """返回父工单及所有直接子工单；无法核实时抛出 VerificationError。"""
    if type(parent_number) is not int or parent_number < 1:
        raise VerificationError("父工单编号必须是正整数")
    endpoint = f"repos/{{owner}}/{{repo}}/issues/{parent_number}"
    raw = read_api(endpoint)
    parent = parse_issue(raw)
    if parent.number != parent_number:
        raise VerificationError("返回的父工单编号不符")
    summary = raw.get("sub_issues_summary")
    if not isinstance(summary, dict) or type(summary.get("total")) is not int or summary["total"] < 0:
        raise VerificationError("缺少有效的子工单总数")
    expected = summary["total"]
    rows = list_rows(endpoint + "/sub_issues?per_page=100", "子工单")
    children = [parse_issue(child) for child in rows]
    if len(children) != expected:
        raise VerificationError(f"应有 {expected} 个子工单，实际返回 {len(children)} 个")
    issues = [parent, *children]
    if len({(issue.repository.lower(), issue.number) for issue in issues}) != len(issues):
        raise VerificationError("工单重复，请重新核对分页结果")
    return issues


def counts(checked, missing):
    return f"共 {checked + missing} 项，已勾选 {checked}，未勾选 {missing}"


def print_report(issues):
    repository = issues[0].repository
    print(f"仓库：{repository}")
    for index, issue in enumerate(issues):
        role = "子工单" if index else "父工单"
        prefix = "" if issue.repository == repository else issue.repository
        status = "已关闭" if issue.state == "closed" else "开放"
        note = "" if issue.has_checklist else "（无清单，待人工核实）"
        print(f"{role} {prefix}#{issue.number} {status}：{counts(issue.checked, len(issue.missing))}{note}")
        for label in issue.missing:
            print(f"  - [ ] {label}")
    closed = sum(issue.state == "closed" for issue in issues)
    complete = sum(issue.complete for issue in issues)
    print(f"汇总：已关闭 {closed}/{len(issues)}，清单完成 {complete}/{len(issues)}，"
          + counts(sum(issue.checked for issue in issues), sum(len(issue.missing) for issue in issues)))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("parent_number", nargs="?", type=int, help="父工单编号")
    mode.add_argument("--draft", type=Path, help="离线检查一份待发布的父规格或子工单")
    args = parser.parse_args()
    try:
        if args.draft is not None:
            print(f"草稿格式通过，共 {check_draft(args.draft)} 项未勾选")
            raise SystemExit(0)
        issues = check_issues(args.parent_number)
    except VerificationError as error:
        print(f"无法核实：{error}", file=sys.stderr)
        raise SystemExit(2)
    print_report(issues)
    raise SystemExit(1 if any(issue.closed_with_gaps for issue in issues) else 0)
