"""只读核对集成基线、父子工单、PR、合并提交 CI 与交付证据。"""

import argparse
import base64
from contextlib import redirect_stdout
from dataclasses import asdict, dataclass, field
from datetime import datetime
from hashlib import sha256
from html.parser import HTMLParser
from itertools import zip_longest
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
from typing import Optional
from urllib.parse import quote

sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_stats import stats
from issue_check import NetworkError, VerificationError, check_issues, list_rows, print_report, read_api


ROOT = "repos/{owner}/{repo}"
REQUIRED = ("Security checks", "Quick checks", "Full suite with isolated MySQL",
            "Browser acceptance with isolated MySQL")
PARALLEL = ("Python delivery", "MySQL / full", "MySQL / traffic", "MySQL / race")
# 冻结版本的任务集合，不随当前检出版本的测试计划改变。
FULL_SHARDS = tuple(f"MySQL / full-{index}" for index in range(5))
RACE_SHARDS = tuple(f"MySQL / race-{index}" for index in range(5))
MATRIX = ("Python delivery", *FULL_SHARDS, "MySQL / traffic", *RACE_SHARDS)


NEXT_STEPS = {
    "stop": "暂停并核对原因",
    "baseline_checked": "基线已核对，合并授权与本机验收须另行核实",
    "push_checked": "直接推送基线核验通过，仍须核对本机验收、授权与推送保护",
    "merge_allowed": "允许合并：仅限已授权的冻结 PR 合入 reg；合并后另验实际提交 CI",
    "merged_pending": "已合并待验收，工单保持开放。用 --ci-only --pr 编号 --wait 跟踪合并提交的 CI，通过后按工单层级验收",
    "ci_accepted": "逐项验收，父单另须合入 main 并核实本地部署成功，关单前联合检查通过后按授权关闭并复核",
}


AUDIT_STEPS = {
    "pr": "核对 PR 目标、合并提交与工单声明",
    "issue": "核对工单状态、父子关系及验收清单",
    "ci": "核对原提交的运行、最新轮次与同轮必需任务",
    "commits": "核对原 PR 的提交列表与分页",
    "comment": "回读指定工单的可信交付评论、原文、渲染及后续更正",
}


@dataclass
class AuditResult:
    parent: Optional[int] = None
    pr: Optional[int] = None
    diagnostics: list = field(default_factory=list)
    history: list = field(default_factory=list)

    def add(self, status, source, reason, *, issue=None, field=None, line=None, comment_id=None, next_step=None):
        # 只允许检查器生成的原因和定位信息，不能拼入正文、远端错误或本地路径。
        self.diagnostics.append(dict(status=status, source=source, issue=issue or self.parent, pr=self.pr,
                                     field=field, line=line, comment_id=comment_id, reason=reason,
                                     recoverable=False, next_step=next_step or AUDIT_STEPS[source]))

    @property
    def blockers(self):
        return [item["reason"] for item in self.diagnostics if item["status"] == "blocked"]

    @property
    def pending(self):
        return [item["reason"] for item in self.diagnostics if item["status"] == "pending"]

    def skip(self, *sources):
        for source in sources:
            self.add("skipped", source, "前置证据不足，未完成核对")

    @property
    def code(self):
        if any(item["status"] == "unverified" for item in self.diagnostics):
            return 2
        return int(bool(self.diagnostics))

    def report(self, phase):
        labels = {"blocked": "阻塞", "pending": "待人工确认", "unverified": "无法核实", "skipped": "未检查"}
        for item in self.diagnostics:
            print(f"{labels[item['status']]}：{item['reason']}。下一步：{item['next_step']}")
        if self.diagnostics:
            return self.code
        print("关单后复核通过：已验收关闭" if phase == "after" else "关单前检查通过")
        return 0


def sha(value):
    return isinstance(value, str) and re.fullmatch(r"[a-f0-9]{40}", value)


def positive(value):
    return type(value) is int and value > 0


class VisibleBody(HTMLParser):
    excluded = ("pre", "code", "blockquote", "del", "s", "strike")

    def __init__(self, html, repository):
        super().__init__()
        if not isinstance(html, str):
            raise VerificationError("缺少渲染正文")
        self.repository = repository
        self.hidden = 0
        self.parts = []
        self.feed(html)
        self.close()
        self.text = "".join(self.parts)

    def handle_starttag(self, tag, attrs):
        if tag in self.excluded:
            self.hidden += 1
        elif tag == "br":
            self.parts.append("\n")
        elif tag in ("p", "li", "div"):
            self.parts.append("\n\n")
        elif tag == "a":
            if not self.hidden:
                href = dict(attrs).get("href") or ""
                prefix = f"https://github.com/{self.repository}/"
                match = re.fullmatch(rf"{re.escape(prefix)}issues/([0-9]+)", href)
                self.parts.append("#" + match[1] if match else " ")
            self.hidden += 1

    def handle_endtag(self, tag):
        if tag in self.excluded or tag == "a":
            self.hidden = max(0, self.hidden - 1)
        if tag in ("p", "li", "div"):
            self.parts.append("\n\n")

    def handle_data(self, data):
        if not self.hidden:
            # GitHub 的 <br> 后还可能有源码换行；不能因此划出新段落。
            if self.parts and self.parts[-1] == "\n":
                data = data.lstrip("\r\n")
            self.parts.append(data)


def numbers(values):
    return "、".join(f"#{number}" for number in sorted(values)) or "无"


def check_scope(pr, issues, result, *, quiet=False):
    parent = issues[0]
    body = VisibleBody(pr.get("body_html"), parent.repository)
    declared = set()
    keyword = re.compile(r"(?:refs?|close[sd]?|fix(?:es|ed)?|resolve[sd]?)\b\s*:?\s*", re.IGNORECASE)
    for line in body.text.splitlines():
        if not keyword.match(line.strip()):
            continue
        for part in re.split(r"[·,，;；、]", line):
            reference = keyword.sub("", part.strip(), count=1)
            if re.fullmatch(r"#[1-9][0-9]{0,15}", reference):
                declared.add(int(reference[1:]))
            else:
                result.add("pending", "pr", "PR 声明无法完整识别，请逐项使用 Refs #编号")
                break
    local = {issue.number for issue in issues if issue.repository == parent.repository}
    if not quiet:
        print(f"PR 声明：{numbers(declared)}；未声明：{numbers(local - declared)}")
    if parent.number not in declared:
        result.add("blocked", "pr", "PR 未声明父工单")
    undeclared = local - declared - {parent.number}
    if undeclared:
        result.add("pending", "pr", f"未声明子工单归属：{numbers(undeclared)}")
    if declared - local:
        result.add("pending", "pr", f"声明超出父子范围：{numbers(declared - local)}")
    return declared & local


def check_phase(args, issues, scope, result):
    closing = (args.closing or args.parent) if args.phase == "before" else None
    print(f"关单前：#{closing}" if closing else "关单后：复核全部工单")
    if closing and scope is not None and closing not in scope:
        result.add("blocked", "issue", f"PR 未声明待关工单 #{closing} 或不在父子范围")
    for issue in issues:
        if issue.repository != issues[0].repository:
            result.add("pending", "issue", f"跨仓库工单 #{issue.number} 需单独核对", issue=issue.number)
            continue
        current = issue.number == closing
        if closing and closing != args.parent and not current and issue.state == "open":
            continue
        if not issue.has_checklist:
            result.add("pending", "issue", f"#{issue.number} 无清单", issue=issue.number)
        elif not issue.complete:
            result.add("blocked", "issue", f"#{issue.number} 清单未完成", issue=issue.number)
        if issue.state == "closed":
            if issue.state_reason == "completed":
                continue
        elif current:
            continue
        result.add("blocked", "issue", f"#{issue.number} 未以完成状态关闭", issue=issue.number)


def check_target(pr, args, repository, result, *, strict):
    if (not isinstance(pr, dict) or pr.get("number") != args.pr or type(pr.get("merged")) is not bool
            or pr.get("state") not in ("open", "closed") or type(pr.get("draft")) is not bool
            or not isinstance(pr.get("base"), dict) or not isinstance(pr["base"].get("repo"), dict)):
        raise VerificationError("PR 编号或字段异常")
    base = pr["base"]
    if strict and (not positive(pr["number"]) or not isinstance(base.get("ref"), str) or not base["ref"]
                   or not isinstance(base["repo"].get("full_name"), str) or not base["repo"]["full_name"]):
        raise VerificationError("PR 目标字段异常")
    if base["repo"].get("full_name") != repository:
        result.add("blocked", "pr", "目标仓库不符")
    if base.get("ref") != args.branch:
        result.add("blocked", "pr", "目标分支不符")


def check_pr(pr, args, repository, result):
    check_target(pr, args, repository, result, strict=args.ci_only)
    if not pr["merged"]:
        state = "草稿" if pr["draft"] else "已提交" if pr["state"] == "open" else "已关闭"
        result.add("blocked", "pr", f"PR #{args.pr} {state}，未合并")
    elif pr["state"] != "closed" or pr["draft"] or not sha(pr.get("merge_commit_sha")):
        raise VerificationError("PR 合并提交或状态异常")
    elif not result.blockers:
        return pr["merge_commit_sha"]


def pages(endpoint, key, api=read_api):
    result = api(endpoint, "--paginate", "--slurp")
    if not isinstance(result, list) or not result:
        raise VerificationError(f"{key} 缺少分页")
    rows = []
    for page in result:
        if (not isinstance(page, dict) or not isinstance(page.get(key), list)
                or type(page.get("total_count")) is not int
                or page["total_count"] != result[0]["total_count"]):
            raise VerificationError(f"{key} 分页格式异常")
        rows.extend(page[key])
    if len(rows) != result[0]["total_count"] or any(not isinstance(row, dict) for row in rows):
        raise VerificationError(f"{key} 分页不完整")
    return rows


def attempt_path(run_id, attempt):
    return f"actions/runs/{run_id}/attempts/{attempt}"


def run_path(run, repository, branch, commit, *, workflow_path=".github/workflows/ci.yml"):
    if (not positive(run.get("id")) or not positive(run.get("run_attempt"))
            or not isinstance(run.get("repository"), dict) or run["repository"].get("full_name") != repository
            or run.get("path") != workflow_path or run.get("event") != "push"
            or run.get("head_branch") != branch or run.get("head_sha") != commit):
        raise VerificationError("CI 运行来源、提交或轮次不符")
    return attempt_path(run['id'], run['run_attempt'])


OUTCOMES = {"missing": "未运行", "in_progress": "运行中", "waiting": "等待", "unknown": "未知",
            "success": "成功", "failure": "失败", "cancelled": "取消", "skipped": "跳过",
            "timed_out": "超时", "action_required": "需操作", "neutral": "中性", "stale": "已过期"}


def outcome(item):
    if item is None:
        return "missing"
    if item.get("status") != "completed":
        if item.get("status") == "in_progress":
            return "in_progress"
        return "waiting" if item.get("status") in ("pending", "queued", "requested", "waiting") else "unknown"
    result = item.get("conclusion")
    return result if isinstance(result, str) and result in OUTCOMES else "unknown"


def verified_outcome(item, label):
    state = outcome(item)
    if (state == "unknown" or "conclusion" not in item
            or (item["status"] == "completed" and state in ("in_progress", "waiting", "missing"))
            or (item["status"] != "completed" and item["conclusion"] is not None)):
        raise VerificationError(f"{label} 状态或结论异常")
    return state


def require_success(label, item, result):
    status = outcome(item)
    message = f"{label}：{OUTCOMES[status]}"
    if status == "success":
        print(message)
    else:
        result.add("blocked", "ci", message)


def job_steps(job):
    steps = job.get("steps")
    if not isinstance(steps, list) or not all(isinstance(step, dict) and isinstance(step.get("name"), str)
                                              for step in steps):
        raise VerificationError(f"{job['name']} 步骤数据缺失或无效")
    return steps


def workflow_version(commit, api):
    """只按冻结提交选择规则，不能从返回的任务或步骤缺失推断旧版。"""
    path = ".github/workflows/ci.yml"
    if not sha(commit):
        raise VerificationError("工作流提交无效")
    try:
        data = subprocess.check_output(
            ["git", "--no-replace-objects", "cat-file", "blob", f"{commit}:{path}"],
            env=dict(os.environ, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL=""),
            stderr=subprocess.DEVNULL, timeout=10)
    except (OSError, subprocess.SubprocessError):
        file = api(f"{ROOT}/contents/{path}?ref={commit}")
        if (not isinstance(file, dict) or file.get("path") != path or file.get("type") != "file"
                or file.get("encoding") != "base64" or not isinstance(file.get("content"), str)):
            raise VerificationError("无法核实冻结提交的工作流")
        try:
            data = base64.b64decode("".join(file["content"].splitlines()), validate=True)
        except ValueError:
            raise VerificationError("工作流内容无效") from None
    lines = set(data.splitlines())
    matrix = (b"    name: MySQL / ${{ matrix.slot }}" in lines,
              b"      - name: Download MySQL matrix reports" in lines,
              b"scripts/ci_evidence.py matrix-require" in data,
              b"scripts/ci_evidence.py matrix-round" in data)
    if any(matrix):
        if not all(matrix):
            raise VerificationError("冻结提交的分片工作流标记不完整")
        return "matrix"
    if b"scripts/ci_evidence.py" in data or b"--ci-role " in data:
        return "round"
    if {b"  delivery:", b"  mysql:", b"  full:", b"    needs: [security, delivery, mysql]",
            b"      - name: Require parallel suites"} <= lines:
        return "parallel"
    if {b"  full:", b"      - name: Run full suite"} <= lines and not {b"  delivery:", b"  mysql:"} & lines:
        if b"      - name: Verify race (" in data:
            return "race"
        if b"      - name: Select database traffic smoke coverage" in lines:
            return "traffic"
    raise VerificationError("无法识别冻结提交的工作流版本")


def require_steps(job, *labels, expected="success"):
    if outcome(job) == "success":
        steps = job_steps(job)
        for label in labels:
            if [outcome(s) for s in steps if s["name"] == label] != [expected]:
                raise VerificationError(f"{job['name']} 必需步骤缺失、重复或状态不符：{label}")


def verify_round_steps(required, *, matrix):
    summary = required["Full suite with isolated MySQL"]
    upload = "Upload test report"
    require_steps(summary, "Verify same-round evidence",
                  *(f"Download {role} report" for role in ("delivery", "quick", "accept")),
                  "Download MySQL matrix reports" if matrix else "Download full report")
    require_steps(required["Security checks"], "Select database traffic and race coverage",
                  "Check all commits pending for main and current files")
    require_steps(required["Python delivery"], upload)
    require_steps(required["Quick checks"], "Test local deployment with mock commands", "Run quick suite", upload)
    require_steps(required["Browser acceptance with isolated MySQL"], "Run browser acceptance suite", upload)


def verify_mysql_report(job, status, *, matrix):
    require_steps(job, "Record matrix identity")
    if matrix:
        require_steps(job, "Record same-round exemption",
                      expected="success" if status == "skipped" else "skipped")
    require_steps(job, "Upload test report", expected="success" if matrix else status)


def verify_parallel_steps(required, version):
    matrix = version == "matrix"
    same_round = version in ("round", "matrix")
    summary = required["Full suite with isolated MySQL"]
    require_steps(summary, "Require parallel suites")
    require_steps(required["Python delivery"], "Verify and run all Python delivery suites")
    if same_round:
        verify_round_steps(required, matrix=matrix)
    for name in FULL_SHARDS if matrix else ("MySQL / full",):
        job = required[name]
        require_steps(job, "Run full suite", "Require real MySQL fault coverage")
        if same_round:
            verify_mysql_report(job, "success", matrix=matrix)

    traffic = required["MySQL / traffic"]
    if outcome(traffic) == "success":
        prefix = "Check paired database traffic smoke report ("
        checks = [(s["name"], outcome(s)) for s in job_steps(traffic) if s["name"].startswith(prefix)]
        if checks not in ([(prefix + "true)", "success")], [(prefix + "false)", "skipped")]):
            raise VerificationError("数据库流量检查缺失、重复或结果与风险范围不符")
        traffic_status = checks[0][1]
        if same_round:
            verify_mysql_report(traffic, traffic_status, matrix=matrix)
            require_steps(traffic, "Explain traffic exemption",
                          expected="success" if traffic_status == "skipped" else "skipped")
            if not matrix:
                require_steps(summary, "Download traffic report", expected=traffic_status)

    scopes = set()
    for name in RACE_SHARDS if matrix else ("MySQL / race",):
        race = required[name]
        if outcome(race) != "success":
            continue
        scope, status = verify_race_steps(race)
        scopes.add(scope)
        if same_round:
            verify_mysql_report(race, status, matrix=matrix)
            if not matrix:
                require_steps(summary, "Download race report", expected=status)
    if len(scopes) > 1:
        raise VerificationError("竞态分片风险范围不一致")


def verify_race_steps(job):
    steps = job_steps(job)
    runs = [step for step in steps if step["name"] == "Run full race suite"]
    checks = [step for step in steps if step["name"].startswith("Verify race (")]
    if len(runs) != 1 or len(checks) != 1 or outcome(checks[0]) != "success":
        raise VerificationError("竞态执行或核验步骤缺失、重复或未通过")
    expected = {"Verify race (exempt)": "skipped", "Verify race (required)": "success",
                "Verify race (unknown)": "success"}
    if outcome(runs[0]) != expected.get(checks[0]["name"]):
        raise VerificationError("竞态执行结果与风险范围不符")
    return checks[0]["name"], outcome(runs[0])


def select_jobs(run, jobs, names, *, strict, matrix=False):
    seen = set()
    for job in jobs:
        if strict or matrix:
            if (not isinstance(job.get("name"), str) or not job["name"].strip()
                    or not positive(job.get("id")) or job["id"] in seen):
                raise VerificationError("CI 任务名称或 ID 无效，或任务 ID 重复")
            seen.add(job["id"])
            if matrix and job["name"].startswith("MySQL / ") and job["name"] not in MATRIX:
                raise VerificationError("存在非预期的 MySQL 分片任务")
        if (job.get("head_sha") != run["head_sha"] or job.get("head_branch") != run["head_branch"]
                or not positive(job.get("run_id")) or job["run_id"] != run["id"]
                or not positive(job.get("run_attempt")) or job["run_attempt"] != run["run_attempt"]):
            raise VerificationError("CI 任务来源、提交或轮次不符")
    required = {}
    for name in names:
        matches = [job for job in jobs if job.get("name") == name]
        if len(matches) > 1:
            raise VerificationError(f"{name} 重复")
        required[name] = matches[0] if matches else None
    return required


def required_jobs(run, path, api=read_api, *, strict=False):
    jobs = pages(f"{ROOT}/{path}/jobs?per_page=100", "jobs", api)
    return workflow_jobs(run, jobs, workflow_version(run["head_sha"], api), strict=strict)


def workflow_jobs(run, jobs, version, *, strict):
    extra = {"parallel": PARALLEL, "round": PARALLEL, "matrix": MATRIX}.get(version, ())
    required = select_jobs(run, jobs, REQUIRED + extra, strict=strict, matrix=version == "matrix")
    full = required["Full suite with isolated MySQL"]
    if extra:
        verify_parallel_steps(required, version)
    elif version == "traffic":
        require_steps(required["Security checks"], "Select database traffic smoke coverage")
        require_steps(full, "Run full suite")
    elif outcome(full) == "success":
        verify_race_steps(full)
    return required


def contains_merge(merge, commit, api=read_api, *, strict=False):
    comparison = api(f"{ROOT}/compare/{merge}...{commit}?per_page=1")
    if (not isinstance(comparison, dict) or comparison.get("status") not in ("ahead", "behind", "diverged")
            or not isinstance(comparison.get("base_commit"), dict) or comparison["base_commit"].get("sha") != merge
            or not isinstance(comparison.get("merge_base_commit"), dict)
            or not sha(comparison["merge_base_commit"].get("sha"))):
        if strict:
            raise VerificationError("目标分支比较数据不完整或来源异常")
        return False
    ancestor = comparison["merge_base_commit"]["sha"]
    if strict and comparison["status"] != {merge: "ahead", commit: "behind"}.get(ancestor, "diverged"):
        raise VerificationError("目标分支比较状态与共同祖先矛盾")
    return comparison["status"] == "ahead" and ancestor == merge


def branch_tip(branch, api=read_api):
    ref = quote(branch, safe="")
    target = api(f"{ROOT}/branches/{ref}")
    if (not isinstance(target, dict) or target.get("name") != branch
            or not isinstance(target.get("commit"), dict) or not sha(target["commit"].get("sha"))):
        raise VerificationError("目标分支信息异常")
    return target["commit"]["sha"]


def workflow(branch, filename="ci.yml"):
    return f"{ROOT}/actions/workflows/{filename}/runs?branch={quote(branch, safe='')}&event=push"


def exact_run(runs_url, merge, api=read_api):
    runs = pages(f"{runs_url}&head_sha={merge}&per_page=100", "workflow_runs", api)
    if len(runs) > 1:
        raise VerificationError("目标提交 CI 运行不唯一")
    return runs[0] if runs else None


def checked_group_tip(merge, tips, previous=None):
    """图查询分页可能跨越分支推进；每个新顶端都须包含原合并提交。"""
    if not tips or not all(sha(tip) for tip in tips):
        raise VerificationError("批量目标分支提交异常")
    for tip in tips:
        if tip != previous and tip != merge and not contains_merge(merge, tip, strict=True):
            raise VerificationError("无法证明目标分支包含合并提交")
        previous = tip
    return tips[-1]


def check_ci(repository, branch, merge, merged_at, result, *, tips=None, strict=False,
             include_candidates=False, recheck=True):
    print(f"已合并：{merge}")
    tip = branch_tip(branch) if tips is None else checked_group_tip(merge, tips)
    runs_url = workflow(branch)
    run = exact_run(runs_url, merge)
    if run is not None:
        path = run_path(run, repository, branch, merge)
        print(f"CI：https://github.com/{repository}/{path}")
    success = outcome(run) == "success"
    if not success:
        require_success("合并提交 CI", run, result)
        if run is None or run.get("status") != "completed":
            if run is not None:
                verified_outcome(run, "合并提交 CI")
            result.add("pending", "ci", NEXT_STEPS["merged_pending"])
            return
    if run is not None:
        for name, job in required_jobs(run, path, strict=strict).items():
            require_success(name, job, result)
    if not isinstance(merged_at, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", merged_at):
        raise VerificationError("缺少有效合并时间")
    relations = (dict.fromkeys(tips, True) if tips is not None else
                 {tip: tip == merge or contains_merge(merge, tip, strict=strict)})
    if not relations[tip]:
        result.add("blocked", "ci", "无法证明目标分支包含合并提交")
    if include_candidates or (not success and tips is None):
        if not inspect_history(repository, runs_url, branch, merge, merged_at, run, tip, relations, result):
            success = False
    if recheck:
        latest = exact_run(runs_url, merge)
        if not latest:
            raise VerificationError("合并提交 CI 运行消失")
        if not same_run(repository, branch, merge, run, latest, result):
            success = False
    if success:
        require_success("合并提交 CI", run, result)
    return run


def same_run(repository, branch, merge, run, latest, result):
    path = run_path(latest, repository, branch, merge)
    if all(latest.get(key) == run.get(key) for key in ("id", "run_attempt", "status", "conclusion")):
        return True
    print(f"复查 CI：{OUTCOMES[outcome(latest)]} https://github.com/{repository}/{path}")
    result.add("blocked", "ci", "合并提交 CI 在检查期间发生变化，请重新检查")
    return False


def inspect_history(repository, runs_url, branch, merge, merged_at, run, tip, relations, result):
    candidates = pages(f"{runs_url}&created={quote('>=' + merged_at)}&per_page=100", "workflow_runs")
    seen = set()
    stable = True
    for candidate in candidates:
        commit = candidate.get("head_sha")
        if not sha(commit):
            raise VerificationError("候选运行提交异常")
        path = run_path(candidate, repository, branch, commit)
        if candidate["id"] in seen:
            raise VerificationError("候选运行重复")
        seen.add(candidate["id"])
        if commit == merge:
            if not same_run(repository, branch, merge, run, candidate, result):
                stable = False
            continue
        if commit not in relations:
            relations[commit] = contains_merge(merge, commit)
        result.history.append(dict(sha=commit, run_id=candidate["id"], attempt=candidate["run_attempt"],
                                   outcome=outcome(candidate), contains_merge=relations[commit]))
        relation = "包含合并提交" if relations[commit] else "未证实包含合并提交"
        print(f"替代候选：{commit} {relation}，不能替代原提交 CI")
        label = "分支最新提交" if commit == tip else "后续提交"
        print(f"{label} CI：{OUTCOMES[outcome(candidate)]} https://github.com/{repository}/{path}")
    if tip != merge and not any(candidate["head_sha"] == tip for candidate in candidates):
        print(f"分支最新提交 CI：未运行 {tip}")
    return stable


@dataclass(frozen=True)
class RunSnapshot:
    run_id: Optional[int] = None
    run_attempt: Optional[int] = None
    status: Optional[str] = None
    conclusion: Optional[str] = None

    def transition(self, previous):
        if previous.run_id is None:
            return "first"
        if self.run_id != previous.run_id or self.run_attempt < previous.run_attempt:
            raise VerificationError("CI 运行 ID 变化或轮次倒退")
        if self.run_attempt != previous.run_attempt:
            return "new_attempt"
        if self == previous:
            return "stable"
        return "conflict" if previous.status == "completed" else "advanced"


def job_seconds(job):
    times = (job.get("started_at"), job.get("completed_at"))
    utc = r"[0-9]{4}-[0-9]{2}-[0-9]{2}T(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](?:\.[0-9]{1,6})?Z"
    if not all(isinstance(value, str) and re.fullmatch(utc, value) for value in times):
        return None
    try:
        start, end = (datetime.fromisoformat(value[:-1]) for value in times)
    except ValueError:
        return None
    if end >= start:
        seconds = (end - start).total_seconds()
        return int(seconds) if seconds.is_integer() else seconds


def job_label(job, required):
    name = job["name"]
    if (name in required or name in ("Task regression plan", "Task affected")
            or re.fullmatch(r"Task regression shard \((?:quick|accept|traffic|(?:full|race)-[0-9]{1,2})\)", name)
            or re.fullmatch(r"Python delivery shard \([0-9]{1,2}\)", name)):
        return name
    return f"job #{job['id']}"


@dataclass
class JobProgress:
    total: int = 0
    completed: int = 0
    running: list[str] = field(default_factory=list)
    other_failures: list[str] = field(default_factory=list)
    slowest_job: Optional[dict] = None
    over_600s: list[dict] = field(default_factory=list)

    @classmethod
    def from_jobs(cls, jobs, required):
        """仅汇总 select_jobs 已核对来源和轮次的全部行，不扩充必需任务集合。"""
        progress = cls(total=len(jobs))
        for job in jobs:
            name = job_label(job, required)
            try:
                state = verified_outcome(job, name)
            except VerificationError:
                # 必需任务已严格核验；额外任务的异常状态不能用作计时依据。
                continue
            if state == "in_progress":
                progress.running.append(name)
            if job["status"] != "completed":
                continue
            progress.completed += 1
            if state == "skipped":
                continue
            if state != "success" and job["name"] not in required:
                progress.other_failures.append(f"{name}：{OUTCOMES[state]}")
            seconds = job_seconds(job)
            if seconds is None:
                continue
            timing = {"name": name, "seconds": seconds}
            if not progress.slowest_job or seconds > progress.slowest_job["seconds"]:
                progress.slowest_job = timing
            if seconds > 600:
                progress.over_600s.append(timing)
        return progress

    def summary(self):
        parts = []
        if self.slowest_job:
            parts.append(f"最慢任务：{self.slowest_job['name']} {self.slowest_job['seconds']} 秒")
        if self.over_600s:
            parts.append("耗时 >600s：" + "，".join(f"{item['name']} {item['seconds']} 秒" for item in self.over_600s))
        if self.other_failures:
            parts.append("其他任务异常，请核对失败步骤：" + "，".join(self.other_failures))
        return "；".join(parts)


@dataclass
class CIReport:
    pr: Optional[int]
    branch: str
    base_sha: Optional[str] = None
    head_sha: Optional[str] = None
    merge_sha: Optional[str] = None
    contains_merge: Optional[bool] = None
    run: RunSnapshot = field(default_factory=RunSnapshot)
    url: Optional[str] = None
    jobs: dict = field(default_factory=lambda: dict.fromkeys(REQUIRED, "unknown"))
    result: str = "blocked"
    decision: str = "stop"
    reasons: list[str] = field(default_factory=list)
    query_count: int = 1
    retries: int = 0
    elapsed_seconds: float = 0
    job_progress: JobProgress = field(default_factory=JobProgress)

    @property
    def label(self):
        return "基线 CI" if self.base_sha else "合并提交 CI"

    def observe(self, run, url):
        snapshot = RunSnapshot(run["id"], run["run_attempt"], run["status"], run["conclusion"])
        transition = snapshot.transition(self.run)
        if transition in ("new_attempt", "conflict"):
            self.job_progress = JobProgress()
        if transition == "new_attempt":
            self.jobs = dict.fromkeys(self.jobs, "unknown")
        if transition == "conflict":
            self.reasons.append(f"同轮已完成的 CI 状态或结论变化：{OUTCOMES[self.run.conclusion]} → {OUTCOMES[outcome(run)]}")
            self.jobs = {name: "unknown" if state == "success" else state for name, state in self.jobs.items()}
            if self.run.conclusion != "success":
                return transition
        self.run = snapshot
        self.url = url
        return transition

    def failed_jobs(self):
        return [f"{name}：{OUTCOMES[state]}" for name, state in self.jobs.items()
                if state not in ("success", "missing", "in_progress", "waiting", "unknown")]

    def progress(self):
        if not self.run.run_id:
            return "等待 CI：未出现"
        if not self.base_sha:
            info = self.job_progress
            pending = [f"{name}：运行中" for name in info.running]
            pending.extend(f"{name}：{OUTCOMES[state]}" for name, state in self.jobs.items()
                           if state in ("waiting", "missing"))
            parts = [f"等待 CI：{self.url} {self.run.status}", f"已完成 {info.completed}/{info.total}",
                     "，".join(pending), info.summary()]
            return "；".join(filter(None, parts))
        jobs = "，".join(f"{name}：{OUTCOMES[state]}" for name, state in self.jobs.items())
        return f"等待 CI：{self.url} {self.run.status}；{jobs}"

    def output(self, machine, *, tracking=False):
        if tracking:
            failures = self.failed_jobs()
            if self.run.conclusion not in (None, "success"):
                failures.insert(0, f"运行：{OUTCOMES[self.run.conclusion]}")
            if failures:
                print(f"CI 未通过：{self.url} {'，'.join(failures)}；请核对该轮失败步骤和日志，先做最小复现", file=sys.stderr)
            summary = self.job_progress.summary()
            if summary and (failures or self.result == "passed"):
                print(summary, file=sys.stderr)
        if machine:
            fields = asdict(self)
            if tracking:
                fields["slowest_job"] = fields["job_progress"].pop("slowest_job")
            else:
                del fields["job_progress"]
            fields["stats"] = stats.snapshot()
            fields.update(fields.pop("run"), next_step=NEXT_STEPS[self.decision])
            for key in (("merge_sha", "contains_merge") if self.base_sha else ("base_sha", "head_sha")):
                del fields[key]
            print(json.dumps(fields, ensure_ascii=False))
        else:
            if self.base_sha:
                candidate = "仅预查，未核对 PR"
                if self.head_sha:
                    source = f"PR #{self.pr}" if self.pr else "直接推送"
                    candidate = f"{source} 预期 head：{self.head_sha}"
                print(f"{self.branch} 预期基线：{self.base_sha}，{candidate}；CI 仅对应基线")
            else:
                relation = {None: "未知", True: "是", False: "否"}[self.contains_merge]
                print(f"PR #{self.pr} → {self.branch}，合并提交：{self.merge_sha or '未知'}，目标分支包含：{relation}")
            print(f"CI：{self.url or '无'} {self.run.status or ''} {self.run.conclusion or ''}")
            for name, state in self.jobs.items():
                print(f"{name}：{OUTCOMES[state]}")
            print(f"查询 {self.query_count} 轮；{stats.summary()}")
            print({"passed": "CI 验收通过", "pending": "基线 CI 未完成", "blocked": "阻塞",
                   "unverified": "无法核实"}[self.result],
                  "；".join(self.reasons))
            print(NEXT_STEPS[self.decision])
        return {"passed": 0, "pending": 0, "blocked": 1, "unverified": 2}[self.result]


class CIQuery:
    def __init__(self, minutes):
        self.started = time.monotonic()
        self.deadline = self.started + minutes * 60 if minutes else None
        self.workflow_versions = {}
        self.ancestors = set()

    @property
    def retries(self):
        return stats.snapshot()["retries"]

    def remaining(self):
        if self.deadline is None:
            return 60
        seconds = self.deadline - time.monotonic()
        if seconds <= 0:
            raise TimeoutError
        return seconds

    def pause(self):
        stats.sleep(min(30, self.remaining()))
        self.remaining()

    def once(self, endpoint, *options, retries=0):
        try:
            result = read_api(endpoint, *options, timeout=self.remaining(), retries=retries)
        except NetworkError:
            self.remaining()  # 耗尽等待总时限才是等待超时，单次请求超时仍是网络异常。
            raise
        self.remaining()
        return result

    def __call__(self, endpoint, *options):
        return self.once(endpoint, *options, retries=max(0, 2 - self.retries))


def check_push_candidate(report, api):
    def git(*args):
        try:
            return subprocess.run(["git", "--no-replace-objects", *args], stdin=subprocess.DEVNULL,
                                  capture_output=True, timeout=min(10, api.remaining()))
        finally:
            api.remaining()

    try:
        head = git("cat-file", "-t", report.head_sha)
        head.check_returncode()
        if head.stdout.strip() != b"commit":
            raise VerificationError("冻结候选不是提交")
        ancestor = git("merge-base", "--is-ancestor", report.base_sha, report.head_sha)
        if ancestor.returncode == 1:
            report.reasons.append("候选提交不包含冻结基线，请先同步并重评验收范围")
        else:
            ancestor.check_returncode()
    except TimeoutError:
        raise
    except (OSError, subprocess.SubprocessError):
        raise VerificationError("无法核实本地候选或提交包含关系，请检查本地历史") from None


def check_baseline(args, repository, report, api):
    if report.pr is not None:
        pr = api(f"{ROOT}/pulls/{args.pr}")
        result = AuditResult()
        check_target(pr, args, repository, result, strict=True)
        report.reasons.extend(result.blockers)
        preview_draft = args.base_ci and pr["draft"]
        state = pr.get("mergeable_state")
        if pr["merged"] or pr["state"] != "open" or (args.pre_merge and pr["draft"]):
            report.reasons.append("需要开放的未合并 PR，合并前不能是草稿")
        elif pr.get("mergeable") is False or state in ("dirty", "behind", "blocked", "unstable"):
            report.reasons.append("PR 存在冲突或合并受阻")
        elif pr.get("mergeable") is not True or (state != "clean" and not (preview_draft and state == "draft")):
            raise VerificationError("PR 可合并状态尚未核实")
        if (not sha(pr["base"].get("sha")) or not isinstance(pr.get("head"), dict)
                or not sha(pr["head"].get("sha"))):
            raise VerificationError("PR 基线或源提交信息异常")
        if pr["base"]["sha"] != args.base_sha or pr["head"]["sha"] != args.head_sha:
            report.reasons.append("PR base 或 head 与冻结版本不符，请重新评估验收范围")
    if branch_tip(args.branch, api) != args.base_sha:
        report.reasons.append("目标分支顶端与冻结基线不符，请重新核对远端")
    if args.pre_push and not report.reasons:
        check_push_candidate(report, api)


def inspect_ci(args, report, api):
    repo = api(ROOT)
    repository = repo.get("full_name") if isinstance(repo, dict) else None
    if not isinstance(repository, str) or not re.fullmatch(r"[\w.-]+/[\w.-]+", repository):
        raise VerificationError("目标仓库信息异常")
    if args.pre_push and repo.get("html_url") != f"https://github.com/{repository}":
        raise VerificationError("无法确认查询仓库位于 github.com")
    if args.push_repository and repository.lower() != args.push_repository.lower():
        report.reasons.append("推送目标与 GitHub 查询仓库不符")
        return
    task_pr = None
    if args.ci_only:
        result = AuditResult()
        pr = api(f"{ROOT}/pulls/{args.pr}")
        report.merge_sha = check_pr(pr, args, repository, result)
        if result.blockers:
            report.reasons = result.blockers
            return
        task_pr = task_source(repository, pr, report)
    if args.authorized != args.local_verified:
        report.reasons.append("合并资格检查须同时确认已有授权与冻结版本的本机验收")
        return
    qualified = args.pre_merge and args.authorized and args.local_verified
    previous = None
    while True:
        if report.base_sha:
            check_baseline(args, repository, report, api)
            if report.reasons:
                return
            if report.pr and report.query_count == 1 and not contains_merge(args.base_sha, args.head_sha, api, strict=True):
                report.reasons.append("候选提交不包含冻结基线，请先同步并重评验收范围")
                return
            pending = inspect_run(repository, report, api, baseline=args.base_ci or args.pre_merge)
        else:
            pending = inspect_merge(repository, report, api, task_pr)
        if pending and args.ci_only:
            report.decision = "merged_pending"
        # PR 基线可未完成，只有另行核实授权与本机验收时才报告允许合并。
        allow_pending = (pending and not args.wait and (args.base_ci or args.pre_merge)
                         and report.run.status in (None, "queued", "in_progress"))
        if allow_pending or (not pending and not report.reasons):
            if report.base_sha:
                retries = api.retries
                before = len(report.reasons)
                check_baseline(args, repository, report, api)
                if len(report.reasons) != before:
                    return
                if api.retries != retries:
                    report.query_count += 1
                    report.reasons.clear()
                    continue
                if qualified:
                    report.decision = "merge_allowed"
                else:
                    report.decision = "push_checked" if args.pre_push else "baseline_checked"
            else:
                report.decision = "ci_accepted"
            report.result = "pending" if pending else "passed"
        if not args.wait or not pending:
            return
        progress = report.progress()
        if progress != previous:
            print(progress, file=sys.stderr)
            previous = progress
        api.pause()
        report.query_count += 1
        report.reasons.clear()
        report.decision = "stop"


def read_run(repository, report, api, *, task=False):
    commit = report.base_sha or report.merge_sha
    workflow_path = ".github/workflows/ci.yml"
    if task:
        import task_ci
        workflow_path = task_ci.WORKFLOW
    run = exact_run(workflow(report.branch, Path(workflow_path).name), commit, api)
    if run is None:
        if report.run.run_id is not None:
            raise VerificationError(f"{report.label} 运行消失")
        return
    path = run_path(run, repository, report.branch, commit, workflow_path=workflow_path)
    if task and (not isinstance(run.get("head_repository"), dict)
                 or run["head_repository"].get("full_name") != repository):
        raise VerificationError("任务合并提交 CI 来源仓库不符")
    verified_outcome(run, report.label)
    transition = report.observe(run, f"https://github.com/{repository}/{path}")
    return run, path, transition


def inspect_run(repository, report, api, *, baseline=False, task_pr=None):
    task = task_pr is not None
    tracking = not report.base_sha and api.deadline is not None
    current = read_run(repository, report, api, task=task)
    if not current:
        report.reasons.append(f"{report.label} 未出现")
        return True
    initial_attempt = report.run.run_attempt
    while True:
        run, path, _ = current
        if not report.base_sha and api.deadline is None and report.run.status != "completed":
            report.reasons.append(f"{report.label}：{OUTCOMES[outcome(run)]}")
            return True
        failed_run = report.run.conclusion not in (None, "success")
        get = api.once if failed_run else api
        rows = pages(f"{ROOT}/{path}/jobs?per_page=100", "jobs", get)
        if task:
            jobs = task_merge_jobs(repository, task_pr, run, path, rows, api)
        else:
            # 仅复用冻结 SHA 对应的规则，不复用运行、任务或步骤。
            versions = api.workflow_versions if tracking else {}
            commit = run["head_sha"]
            if commit not in versions:
                versions[commit] = workflow_version(commit, get)
            jobs = workflow_jobs(run, rows, versions[commit], strict=True)
        report.jobs = {name: verified_outcome(job, name) if job else "missing" for name, job in jobs.items()}
        failures = report.failed_jobs()
        if tracking:
            report.job_progress = JobProgress.from_jobs(rows, jobs)
        # 只有任务 CI 明确仍在执行且未发现失败时，才把复查留到下轮的首读。
        # 此快照只能用于等待；终态必须重新读取整轮任务、身份绑定并复核运行。
        if (task and tracking and run["status"] != "completed" and not failures
                and not report.job_progress.other_failures
                and (report.job_progress.running or any(state != "success" for state in report.jobs.values()))):
            break
        # 即使首次读取就成功，身份核验期间分支也可能漂移。先复核包含关系，最后复核运行。
        if (task and run["conclusion"] == "success" and all(state == "success" for state in report.jobs.values())
                and not check_merge_branch(repository, report, api)):
            return False
        current = read_run(repository, report, api.once if failed_run or failures else api, task=task)
        transition = current[2]
        if transition == "new_attempt":
            if api.deadline is None and run["run_attempt"] != initial_attempt:
                report.reasons.append("CI 轮次连续变化，请重新检查")
                return False
            continue
        if transition == "conflict":
            return False
        if transition == "advanced":
            if failures:
                report.reasons.extend(failures)
                return False
            # 同轮首次完成可重读一次任务；已完成后再变化由 conflict 拒绝。
            if report.run.conclusion == "success" and (baseline or api.deadline is not None):
                continue
            report.reasons.append(f"复查时 CI 状态或结论变化：{OUTCOMES[outcome(current[0])]}")
            return report.run.status != "completed"
        break
    for name, state in report.jobs.items():
        if state == "missing" and report.run.status == "completed":
            raise VerificationError(f"缺少必需任务：{name}")
    state = outcome(run)
    if state != "success":
        report.reasons.append(f"{report.label}：{OUTCOMES[state]}")
    for name, state in report.jobs.items():
        if state != "success":
            report.reasons.append(f"{name}：{OUTCOMES[state]}")
    return report.run.status != "completed" and not failures


def task_source(repository, pr, report):
    """只按已核对的 main PR 来源分流，任务证据缺失时不回退到 ci.yml。"""
    if report.branch != "main":
        return None
    head = pr.get("head")
    if not isinstance(head, dict) or not isinstance(head.get("ref"), str) or not head["ref"].strip():
        raise VerificationError("无法核实 main PR 来源分支")
    if not head["ref"].startswith("task/"):
        return None
    if (not re.fullmatch(r"task/[1-9][0-9]*", head["ref"]) or not sha(head.get("sha"))
            or not isinstance(head.get("repo"), dict) or head["repo"].get("full_name") != repository):
        raise VerificationError("任务 PR 来源仓库、分支或提交异常")
    import task_ci
    report.jobs = dict.fromkeys(task_ci.REQUIRED_JOBS, "unknown")
    return pr


def check_merge_branch(repository, report, api):
    report.contains_merge = None
    tip = branch_tip(report.branch, api)
    # 分支每次都重读。只复用本次核验中同仓、相同两个固定 SHA 的已证实祖先关系。
    pair = (repository, report.merge_sha, tip)
    report.contains_merge = (tip == report.merge_sha or pair in api.ancestors
                             or contains_merge(report.merge_sha, tip, api, strict=True))
    if report.contains_merge:
        api.ancestors.add(pair)
    if not report.contains_merge:
        report.reasons.append("目标分支不包含合并提交")
    return report.contains_merge


def inspect_merge(repository, report, api, task_pr):
    if (not task_pr or report.query_count == 1) and not check_merge_branch(repository, report, api):
        return False
    return inspect_run(repository, report, api, task_pr=task_pr)


class IncompleteMatrix(VerificationError):
    """补跑快照无法证明分片全部成功。"""


PUSH_SELECTORS = ("task_ci.py", "test_manifest.py", "run_tests.py", "runner_evidence.py",
                  "runner_docs.py", "runner_frontend.py")


def verify_retry_matrix(expected, jobs):
    import task_ci
    from test_manifest import DELIVERY_SHARD_COUNT

    # 任务工作流的完整矩阵包含所有可能的角色。精简的 push 必须按冻结版本重建，
    # 不能从已返回的名称猜测整组分片是否可以免测。
    all_names = set(task_ci.candidate_jobs()) | {"Task affected"}
    found = {job["name"] for job in jobs}
    required = {*task_ci.REQUIRED_JOBS, "Task affected", "Task regression shard (quick)"}
    required.update(f"Python delivery shard ({i})" for i in range(DELIVERY_SHARD_COUNT))
    if (not required <= found <= all_names or len(found) != len(jobs)
            or any(outcome(job) != ("skipped" if job["name"] == "Task affected" else "success")
                   for job in jobs)):
        raise IncompleteMatrix("补跑轮次缺少必需任务、分片或任务结论不符")
    if found != all_names:
        try:
            from runner_evidence import git

            # 只读比较合并提交中的策略，绝不加载历史版本的代码。
            if (git("rev-parse", "--verify", expected.candidate_sha + "^1") != expected.base_sha
                    or any(git("cat-file", "blob", f"{expected.candidate_sha}:scripts/{name}", strip=False)
                           != Path(__file__).with_name(name).read_text() for name in PUSH_SELECTORS)):
                raise IncompleteMatrix("精简分片的选测规则或基线不符，须按原合并版本核对")
            plan = task_ci.plan(expected, matrix_only=True)
        except (OSError, ImportError, RuntimeError, LookupError, TypeError, ValueError, subprocess.SubprocessError):
            raise IncompleteMatrix("无法复核精简分片，请在具备原合并提交、基线及对应选测脚本的工作树核对") from None
        required.update(f"Task regression shard ({unit['key']})" for unit in plan["units"])
        if found != required:
            raise IncompleteMatrix("补跑轮次与冻结提交的分片计划不符")


def task_merge_jobs(repository, pr, run, path, jobs, api, *, original=None):
    import task_ci
    from task_evidence import Identity, matches_repositories, verify_attempt

    selected = select_jobs(run, jobs, task_ci.REQUIRED_JOBS, strict=True)
    # 排队及执行中的身份步骤可能尚未产生绑定；此时只观察任务，不据此放行。
    if outcome(run) != "success" or any(outcome(job) != "success" for job in selected.values()):
        return selected

    def snapshot(endpoint, *options):
        # 身份和必需任务必须来自同一份分页快照。
        if endpoint == f"repos/{repository}/{path}/jobs?per_page=100":
            return [dict(total_count=len(jobs), jobs=jobs)]
        return api(endpoint, *options)

    binding = task_ci.load_binding(repository, run["id"], run["run_attempt"], get=snapshot,
                                   merged_sha=pr["merge_commit_sha"])
    # load_binding 会把 TimeoutError 当作 OSError 捕获，须先区分总时限耗尽和身份读取失败。
    api.remaining()
    if not binding:
        raise VerificationError("任务合并提交 CI 缺少可信身份绑定")
    expected = Identity(repository, pr["number"], pr["head"]["ref"], "main", pr["head"]["sha"],
                        binding["base_sha"], run["head_sha"], "main", "push", task_ci.WORKFLOW,
                        run["id"], run["run_attempt"])
    evidence = verify_attempt(expected, task_ci.REQUIRED_JOBS, binding=binding, run=run, jobs=jobs)
    if evidence.state != "passed":
        raise VerificationError("任务合并提交身份或同轮任务证据未通过")
    if run["run_attempt"] > 1:
        # 独立与批量检查不能依赖某个工作树里的补跑登记。只用首轮结论选择核验规则。
        if original is None:
            first = api(f"{ROOT}/{attempt_path(run['id'], 1)}")
            try:
                datetime.strptime(first.get("created_at"), "%Y-%m-%dT%H:%M:%SZ")
            except (AttributeError, TypeError, ValueError):
                raise VerificationError("无法核实首轮运行身份") from None
            run_path(first, repository, "main", run["head_sha"], workflow_path=task_ci.WORKFLOW)
            if (first["id"] != run["id"] or first["run_attempt"] != 1
                    or not matches_repositories(first, repository)
                    or first["repository"].get("id") != run["repository"].get("id")
                    or not positive(first.get("workflow_id")) or not positive(run.get("workflow_id"))
                    or first["workflow_id"] != run["workflow_id"]
                    or first["created_at"] != run.get("created_at")):
                raise VerificationError("无法核实首轮运行身份")
            original = verified_outcome(first, "首轮任务 CI")
        if original == "success":
            if run["run_attempt"] != 2:
                raise IncompleteMatrix("首轮绿色运行仅接受一次完整补跑")
            verify_retry_matrix(expected, jobs)
        elif original not in ("failure", "cancelled", "timed_out"):
            raise VerificationError("无法核实首轮任务 CI 结论")
    return selected


def ci_only(args):
    api = CIQuery((args.timeout_minutes or 60) if args.wait else None)
    report = CIReport(args.pr, args.branch, base_sha=args.base_sha, head_sha=args.head_sha)
    try:
        inspect_ci(args, report, api)
    except TimeoutError:
        report.reasons.append("等待 CI 超时")
    except VerificationError as error:
        report.result = "unverified"
        report.reasons.append(str(error))
    report.elapsed_seconds = round(time.monotonic() - api.started, 3)
    report.retries = api.retries
    return report.output(args.json, tracking=args.ci_only and args.wait)


def pr_commits(pr):
    rows = list_rows(f"{ROOT}/pulls/{pr['number']}/commits?per_page=100", "PR 提交")
    if (not positive(pr.get("commits")) or len(rows) != pr["commits"]
            or any(not isinstance(row, dict) or not sha(row.get("sha")) for row in rows)
            or len({row["sha"] for row in rows}) != len(rows)):
        raise VerificationError("PR 提交列表不完整或重复")
    return {pr["merge_commit_sha"], *(row["sha"] for row in rows)}


COMMENT_FIELDS = ("改动摘要", "提交证据", "验证对象", "历史异常及处理结果", "最终验收结论")
COMMENT_LABEL = re.compile(r"^[ \t]*(" + "|".join(COMMENT_FIELDS) + r")[ \t]*[：:][ \t]*(.*)$")
TEMPLATE_RECORD = re.compile(r"^[ \t]*(?:验证对象|最终验收结论)[ \t]*[：:]", re.MULTILINE)
COMMIT_LINK = re.compile(
    r"(?:^|(?<=[\s:：（(]))https://github\.com/([A-Za-z0-9-]+/[A-Za-z0-9_.-]+)/commit/[a-f0-9]{40}(?=$|[\s。，；）)])")
MANUAL = re.compile(r"(?:人工|手动)验收")


UNRESOLVED = re.compile(
    r"(?:未|没(?:有)?|不)(?:全部|能|完全|能全部|实际)?(?:通过|完成|成功|覆盖|验证|验收|测试|运行|执行|跑|结束|成立|属实)"
    r"|(?:仅|只)(?:有|通过|完成|执行)?了?(?:一|少|大)?部分|部分(?:用例|测试|检查|验证|回归)?(?:通过|成功)"
    r"|(?:尚未|还未|未|没有)部署|待(?:修复|部署|跑|确认|验收|验证|测试|复核|人工|上线|办|执行|补充|处理)|仍需|尚需|未解决|阻塞|撤销|撤回|作废|否定"
    r"|不认可|不同意|反对(?:关单|关闭|结案|验收)|(?:提出|仍有|存在|有|持|保留)异议|异议(?:[：:]|(?:尚|仍)?未)"
    r"|(?:结论|结果|验收|记录|证据)(?:已)?(?:无效|有误|错误|失效|不正确)|仍(?:然)?(?:无法|不能|不可)使用"
    r"|(?:[1-9]\d*|[一二两三四五六七八九十百千万]+)\s*(?:个|项|条|例)?\s*失败用例"
    r"|失败用例(?:数)?\s*(?:为|[：:])?\s*(?:0*[1-9]|[一二两三四五六七八九十百千万])"
    r"|(?:仍有|还有|存在|发现|出现)\s*失败用例|(?:验收|测试|回归|检查|CI)\s*(?:取消|跳过)、(?!跳过和)"
    r"|(?:已|被)(?:取消|跳过)|(?:取消|跳过)(?:用例\s*[：:]|(?!、|和|用例|场景|状态))"
    r"|已(?:经)?(?:自动|手动|执行|发生)?回滚|版本(?:不明|未知|(?:无法|未能|未)(?:确认|核实))"
    r"|(?:运行版本|部署版本|健康(?:检查|状态|探测)?)[:： ]*(?:异常|不正常|错误|有误|不匹配|未核实|无法核实|不明)"
    r"|服务不健康|回滚至(?:上一|原)版本"
    r"|(?:无法|未能|未)(?:确认|核实)(?:实际)?(?:运行|部署)?版本"
    r"|(?:证据|结论|结果|提交|版本)[^。；，\n]{0,16}(?:冲突|矛盾|不符|不一致)"
    r"|未能解决|未决|待定|待填写|仍在排队|等待(?:超时)?|(?:检查|测试|回归|验收|CI|当前|仍|轮)\s*超时"
    r"|预计|[?？]|失败(?!即停|用例|场景|回滚)|\b(?:failed|pending|blocked|skipped)\b",
    re.IGNORECASE)


CHANGE = re.compile(r"(?:改动|变更|修改|实现|修复|新增|摘要|交付内容|改动摘要|变更摘要)\s*[：:]")
CONDITIONAL = re.compile(r"如果|假如|若|当(?!前|天|日|时)|只要|除非")
HTTP_STATUS_PAIR = re.compile(
    r"(?<![a-z0-9_])HTTP[ \t]+(?:状态码[ \t]*[：:]?[ \t]*)?[1-5][0-9]{2}\s*/\s*[1-5][0-9]{2}"
    r"(?![\d/]|\s*(?:项|个|条|组|次|例|用例))", re.IGNORECASE)
TEST_COUNTS = re.compile(r"(?<![\d/])(\d+)\s*/\s*(\d+)(?![\d/])")
RESULT_END = r"(?=$|[\s，。；、：！,.;:!（(])"
MANUAL_RESULT = re.compile(r"(?:人工|手动)验收[：: ]*已?(?:通过|完成|不适用)" + RESULT_END)
VERIFIED = re.compile(r"(?:测试|回归|检查|实测|复验|验收|失败恢复流程验证|模拟回滚验证|affected|full|race|accept|\bCI)"
                      r"[ ：:、，\d项均已全部]{0,14}(?:通过|成功)" + RESULT_END, re.IGNORECASE)


# Match test subjects and explicit examples in change summaries or coverage lists.
# Keep the rest of the text intact so later corrections still block delivery.
TEST_SUBJECT = re.compile(
    r"(?:^|(?<=[：:，。；、])|(?<=覆盖))[ \t]*"
    r"(?:(取消)保存功能测试|请求(取消)功能测试|(失败)恢复流程验证)通过", re.MULTILINE)
COVERED_CANCEL = re.compile(
    r"(?:^|(?<=[：:，。；]))[ \t]*覆盖[：:]?[ \t]*(?:[^。；\n]*?[、，][ \t]*)?(取消)保存(?=[、，。；和及\n]|$)", re.MULTILINE)
# A nested label (e.g. 验收标准) can introduce a requirement even alongside a green CI.
RESULT_START = r"(?:\A|^[ \t]*(?:验证对象|验证|实测)[ \t]*[：:])[ \t]*"
EVIDENCE_TEST = re.compile(rf"{RESULT_START}(证据失效)反例测试通过{RESULT_END}", re.MULTILINE)
EVIDENCE_EXAMPLE = re.compile(
    rf"(?:^[ \t]*{CHANGE.pattern}|{RESULT_START}(?:{VERIFIED.pattern}[，,][ \t]*)?覆盖[：:]?)"
    r"(?:[^。；\n]*?[、，和及])?[ \t]*(证据失效)反例(?=[、，。；和及\n]|$)", re.MULTILINE)
CONDITION_AFTER = re.compile(r"(?:通过|成功)[，,\s]*才(?:可|能|允许)")
CONDITION_LINE = re.compile(r"(?:如果|若|满足)[^。；\n]*条件[：:]?\s*\n")
EXCLUDED_COMBINATION = re.compile(
    rf"(?:^[ \t]*{CHANGE.pattern}|{RESULT_START}(?:[\w \t-]*{VERIFIED.pattern}[，,][ \t]*)?覆盖[：:]?)"
    r"[ \t]*(?:自动)?排除(未通过)组合(?=[、，。；和及\n]|$)", re.MULTILINE)
RESOLVED_TIMEOUT = re.compile(
    r"(?:^|(?<=[。；：:]))[ \t]*来源检查[ \t]*(?:首轮|第一轮)[ \t]*(等待超时)"
    r"[，,；;][ \t]*(?:来源检查)?第二轮[ \t]*已?通过(?=[，,。；;！!]|[ \t]*$)", re.MULTILINE)


# 只豁免明确的动作描述或已闭环的历史句，其他匹配仍逐项检查。
RENDER_WAIT = re.compile(r"(?:^|[：:，。；])(?:现|改为|已改为)(等待)渠道详情渲染后再断言(?=[。，；]|$)", re.M)
RESOLVED_HISTORY = re.compile(
    r"^(?:历史|历史异常及处理结果)[：:][ \t]*(?:首(?:次|轮)|第一轮)(?:测试|回归|检查|验收)(失败)[，,；;][ \t]*已修复(?:并|，)复测通过(?=[。；，]|$)", re.M)


RESOLVED_CI = re.compile(
    r"^(?:历史|历史异常及处理结果)[：:][ \t]*(?:首轮|第一轮)[ \t]*CI[ \t]*(被取消|已取消|取消)[，,；;][ \t]*"
    r"原(?:合并)?提交[ \t]*第[ \t]*[二2][ \t]*轮[ \t]*(?:复测|重跑)通过(?=[。；，]|$)", re.M)


def unresolved_problems(text):
    patterns = (TEST_SUBJECT, COVERED_CANCEL, EVIDENCE_TEST, EVIDENCE_EXAMPLE,
                EXCLUDED_COMBINATION, RESOLVED_TIMEOUT, RENDER_WAIT, RESOLVED_HISTORY, RESOLVED_CI)
    subjects = {match.start(match.lastindex) for pattern in patterns for match in pattern.finditer(text)}
    for match in UNRESOLVED.finditer(text):
        if match.start() not in subjects:
            yield match.start(), "否定、未决事项或证据歧义"
    for pattern in (CONDITION_AFTER, CONDITION_LINE):
        for match in pattern.finditer(text):
            yield match.start(), "条件描述不能证明实测结果"
    offset = 0
    structured = TEMPLATE_RECORD.search(text)
    for paragraph in text.split("\n\n"):
        if structured or VERIFIED.search(paragraph) or re.search(r"通过|更正|实际|仅|只|测试|回归|验证", paragraph):
            counts = HTTP_STATUS_PAIR.sub(lambda m: " " * len(m[0]), paragraph)
            for match in TEST_COUNTS.finditer(counts):
                if match[1] != match[2]:
                    yield offset + match.start(), "测试比例未全部通过"
        offset += len(paragraph) + 2


def has_unresolved(text):
    return any(unresolved_problems(text))


def verified_result(line):
    evidence = VERIFIED.search(line)
    return (evidence and not CONDITIONAL.search(line, 0, evidence.start())
            and not re.search(r"预期|验收标准|验收要求|前提|人工|手动", line[:evidence.start()]))


def template_problems(lines):
    fields = {}
    for number, line in enumerate(lines, 1):
        match = COMMENT_LABEL.match(line)
        if not match:
            continue
        label, value = match.groups()
        if label in fields:
            yield number, label, "字段重复，无法确定唯一证据"
        if label == "提交证据" and not value.strip():
            # 新模板将永久链接独立成段，兼容原来的同行链接。
            value = next((s.strip() for s in lines[number:] if s.strip()), "")
        fields[label] = number, value.strip()
    for label in COMMENT_FIELDS:
        number, value = fields.get(label, (len(lines) + 1, ""))
        if not value:
            yield number, label, "缺少内容"
        elif label == "改动摘要" and len(value) < 3:
            yield number, label, "请具体说明改动"
        elif label == "提交证据" and not COMMIT_LINK.fullmatch(value):
            yield number, label, "须提供含完整 SHA 的 GitHub 提交永久链接"
        elif label == "验证对象" and not verified_result(value):
            yield number, label, "缺少独立的测试对象与实测通过结果"
        elif label == "历史异常及处理结果" and not re.search(
                r"^无(?:异常)?。?$|通过|成功|已(?:修复|处理|恢复|解决|更正|消除)", value):
            yield number, label, "请保留原异常并说明处理结果，无异常写“无”"
        elif label == "最终验收结论" and value.rstrip("。") not in ("通过", "已通过"):
            yield number, label, "缺少明确的通过结论"


def legacy_problems(lines):
    summary = verified = False
    summary_line = verification_line = len(lines) + 1
    for number, raw in enumerate(lines, 1):
        line = raw.strip()
        if CHANGE.match(line):
            summary_line = number
        if re.match(r"(?:验证|测试|回归|实测|验收|CI)", line):
            verification_line = number
        if line.startswith(("历史复核：", "复核清单第")):
            continue
        if VERIFIED.search(line) and not CHANGE.match(line):
            if not re.match(r"(?:历史|人工验收|手动验收|最终验收结论)", line) and verified_result(line):
                verified = True
        elif len(line) >= 6 and not re.match(
                r"(?:合并提交|相关提交|主要提交|提交证据|历史|验证|测试|回归|验收|人工|手动验收|CI|PR|\d{4}-|https?://)", line):
            summary = True
    if not summary:
        yield summary_line, "改动摘要", "缺少改动摘要"
    if not verified:
        yield verification_line, "验证", "验证说明缺失或没有独立实测结果"


def draft_problems(lines, *, structured):
    repositories = set()
    commit_line = len(lines) + 1
    for number, line in enumerate(lines, 1):
        if re.search(r"^(?: {4}|\t|\s*>)|[\x60<>]|~~", line):
            yield number, "评论正文", "请用可见的纯文本分行记录，离线无法确认 Markdown 渲染"
        if "提交" in line or "/commit/" in line:
            commit_line = number
        repositories.update(COMMIT_LINK.findall(line))
        if len(repositories) > 1:
            yield number, "提交证据", "提交链接指向不同仓库"
            break
    if not structured and not repositories:
        yield commit_line, "提交证据", "缺少完整的 GitHub 提交永久链接"


def manual_result(line, *, structured):
    line = line.strip()
    if MANUAL_RESULT.match(line):
        return True
    # 旧格式允许在独立的验证结果句后同一行补充人工结论。
    verification, _, conclusion = line.partition("。")
    return (not structured and re.match(r"(?:验证|实测)[：:]", verification)
            and verified_result(verification) and MANUAL_RESULT.match(conclusion.strip()))


def comment_problems(text, *, manual_required, draft=False):
    lines = text.split("\n")
    structured = TEMPLATE_RECORD.search(text)
    if draft:
        yield from draft_problems(lines, structured=structured)
    if structured:
        yield from template_problems(lines)
    else:
        yield from legacy_problems(lines)
    for offset, reason in unresolved_problems(text):
        number = 1 + text.count("\n", 0, offset)
        line = lines[number - 1].strip()
        field = COMMENT_LABEL.match(line)
        label = "验证" if line.startswith(("验证", "实测")) else "评论正文"
        yield number, field[1] if field else label, "验证说明需复核，" + reason
    if manual_required and not any(manual_result(line, structured=structured) for line in lines):
        number = next((n for n, line in enumerate(lines, 1) if MANUAL.search(line)), len(lines) + 1)
        yield number, "人工验收", "人工验收未确认"


def check_comment_draft(path, manual_required):
    try:
        text = path.read_text(encoding="utf-8")
    except (OSError, UnicodeError):
        print("无法读取 UTF-8 评论草稿", file=sys.stderr)
        return 2
    problems = dict.fromkeys(comment_problems(text, manual_required=manual_required or MANUAL.search(text), draft=True))
    for number, label, reason in problems:
        print(f"第 {number} 行 {label}：{reason}")
    if problems:
        return 1
    print("草稿本地检查通过，未核验远端或授权")
    return 0


def needs_manual_review(issue, text):
    requirements = VisibleBody(issue.body_html, issue.repository).text
    return bool(MANUAL.search(text + "\n" + requirements))


def check_explanation(issue, text, result, *, comment_id=None):
    manual = needs_manual_review(issue, text)
    if manual:
        print(f"人工验收：#{issue.number} 仅核对记录，不代替人工判断")
    for line, label, reason in dict.fromkeys(comment_problems(text, manual_required=manual)):
        result.add("pending", "comment", f"#{issue.number} {reason}（渲染文本第 {line} 行 {label}）",
                   issue=issue.number, field=label, line=line, comment_id=comment_id)


class RenderedComment(HTMLParser):
    """保留每个可见链接的位置、标题和实际目标。代码示例不能作证，GitHub 自动链接内部的代码样式除外。"""

    def __init__(self, html, repository, *, historical=False):
        super().__init__()
        if not isinstance(html, str):
            raise VerificationError("缺少渲染正文")
        self.root = f"https://github.com/{repository}/"
        self.historical = historical
        self.links = []
        self.parts = []
        self.excluded = []
        self.anchor = None
        self.commits = set()
        self.render_difference = None
        self.feed(html)
        self.close()
        self.lines = [s.strip() for s in "".join(self.parts).splitlines() if s.strip()]
        self.text = "\n\n".join(self.display(line) for line in self.lines)

    def handle_starttag(self, tag, attrs):
        attributes = dict(attrs)
        if (tag in ("pre", "blockquote", "del", "s", "strike", "details", "script", "style", "template")
                or tag == "code" and self.anchor is None and not self.historical or "hidden" in attributes
                or attributes.get("aria-hidden") == "true" or "style" in attributes):
            self.excluded.append(tag)
        if self.excluded:
            return
        if tag == "a":
            self.anchor = (attributes.get("href") or "", [])
        elif tag == "code" and self.anchor is None:
            # 旧进度中的行内代码只供比对原文，不提供提交或验收证据。
            self.parts.append("\x60")
        elif tag in ("p", "li", "div", "br"):
            self.parts.append("\n")

    def handle_endtag(self, tag):
        if self.excluded:
            if self.excluded[-1] == tag:
                self.excluded.pop()
            return
        if tag == "a" and self.anchor is not None:
            href, title = self.anchor
            self.anchor = None
            self.parts.append(f"\0{len(self.links)}\0")
            self.links.append((href, "".join(title).strip()))
        elif tag == "code" and self.anchor is None:
            self.parts.append("\x60")
        elif tag in ("p", "li", "div"):
            self.parts.append("\n")

    def handle_data(self, data):
        if not self.excluded:
            target = self.parts if self.anchor is None else self.anchor[1]
            target.append(data.replace("\0", "\ufffd"))

    def display(self, line):
        return re.sub(r"\0(\d+)\0", lambda m: self.links[int(m[1])][1], line)

    def reference(self, href, title, raw, commits):
        """只还原目标和原文都能证明的简写。短号本身不能充当提交证据。"""
        if self.historical and title.startswith("https://github.com/") and raw.startswith(title):
            # GitHub 有时把尾随句号并入旧运行链接。只比对原文，不认作本次提交证据。
            if href == title or title.endswith("。") and href == title[:-1] + "%E3%80%82":
                return title
        if not title or not href.startswith(self.root):
            return None
        path = href[len(self.root):]
        issue = re.fullmatch(r"(?:issues|pull)/([1-9][0-9]*)", path)
        if issue:
            short = "#" + issue[1]
            if title in (short, href):
                return href if raw.startswith(href) else short
        elif path.startswith("commit/") and sha(path[7:]):
            commit = path[7:]
            if title == href or title == "链接" or (len(title) >= 7 and commit.startswith(title)):
                if raw.startswith(href):
                    self.commits.add(commit)
                    return href
                prefix = re.match(r"[a-f0-9]{7,40}(?![a-zA-Z0-9])", raw)
                if prefix and commit.startswith(prefix[0]) and (sha(prefix[0]) or
                        {value for value in commits if value.startswith(prefix[0])} == {commit}):
                    return prefix[0]
        elif title == href:
            return href
        return None

    def matches(self, raw, line, commits):
        # 只有紧邻真实链接的横向空白可以改变，正文和字段之间的边界保持不变。
        start = 0
        for match in re.finditer(r"\0(\d+)\0", line):
            before = line[start:match.start()].rstrip()
            if not raw.startswith(before):
                return False
            raw = raw[len(before):].lstrip()
            reference = self.reference(*self.links[int(match[1])], raw, commits)
            if not reference or not raw.startswith(reference):
                return False
            raw = raw[len(reference):].lstrip()
            start = match.end()
            while start < len(line) and line[start].isspace():
                start += 1
        return raw == line[start:]

    def compare(self, raw, commits, template):
        if not isinstance(raw, str) or not raw.strip():
            return "缺少有效原文"
        source = ((n, line.strip()) for n, line in enumerate(raw.splitlines(), 1) if line.strip())
        evidence = set()
        next_link = False
        for expected, rendered in zip_longest(source, self.lines):
            if expected is None:
                return "渲染多出内容"
            number, line = expected
            label = COMMENT_LABEL.match(line) or re.match(
                r"^(改动|验证|人工验收|历史|当前结论)[：:]\s*(.*)$", line)
            field = label[1] if label else "提交证据" if next_link else "评论正文"
            if rendered is None or not self.matches(line, rendered, commits):
                return f"原文第 {number} 行 {field}"
            if field == "提交证据":
                value = label[2] if label else line
                if COMMIT_LINK.fullmatch(value) and "\0" in rendered:
                    evidence.add(value[-40:])
            next_link = bool(label and label[1] == "提交证据" and not label[2])
        if template:
            self.commits &= evidence
        self.text = raw
        return None


def review_comments(issue, comments, commits=(), *, reviewing=None):
    repository, number = issue.repository, issue.number
    seen = set()
    record = last_trusted = None
    pending = []
    for comment in comments:
        if (not isinstance(comment, dict) or not positive(comment.get("id")) or comment["id"] in seen
                or comment.get("issue_url") != f"https://api.github.com/repos/{repository}/issues/{number}"):
            raise VerificationError(f"#{number} 评论来源或编号异常")
        seen.add(comment["id"])
        if comment.get("author_association") not in ("OWNER", "MEMBER", "COLLABORATOR"):
            continue
        last_trusted = comment["id"]
        raw = comment.get("body")
        body = RenderedComment(comment.get("body_html"), repository)
        if (has_unresolved(body.text) or isinstance(raw, str) and has_unresolved(raw)
                or re.search(r"(?:^|\n)\s*更正[：:]", body.text)):
            pending.append(comment["id"])
        template = TEMPLATE_RECORD.search(body.text) or (isinstance(raw, str) and TEMPLATE_RECORD.search(raw))
        if template or any(href.startswith(body.root + "commit/") for href, _ in body.links) or re.search(
                r"(?:交付|改动|变更|提交|验证|测试|验收)[：:]", body.text):
            body.render_difference = body.compare(raw, commits, template)
            record = comment["id"], body
    if type(issue.comment_count) is not int or issue.comment_count != len(seen):
        raise VerificationError(f"#{number} 评论数量不符")
    if reviewing is not None:
        import delivery_review as review
        if reviewing != last_trusted or pending != [reviewing]:
            raise review.failure(number, reviewing, "须指定最后一条可信评论，且无其他否定或待办")
    # 当前交付记录由正文检查定位到具体字段。更早的否定或后续异议不能被新记录冲掉。
    return record, next((ident for ident in reversed(pending) if not record or ident != record[0]), None)


def render_problem(number, record_id, body):
    location = re.fullmatch(r"原文第 (\d+) 行 (.+)", body.render_difference)
    return dict(source="comment", reason=f"#{number} 评论原文与渲染不符（{body.render_difference}）",
                issue=number, field=location[2] if location else "评论正文",
                line=int(location[1]) if location else None, comment_id=record_id)


def check_record(issue, commits, result, *, comments=None, merge=None):
    import delivery_review as review

    repository, number = issue.repository, issue.number
    endpoint = f"{ROOT}/issues/{number}/comments?per_page=100"
    if comments is None:
        comments = list_rows(endpoint, f"#{number} 评论")
    record, correction = review_comments(issue, comments, commits or ())
    if not record:
        if correction:
            result.add("pending", **review.problem(issue, comments, correction, correction=True))
        result.add("pending", "comment", f"#{number} 缺少可信交付记录", issue=number)
        return
    record_id, body = record
    permalink = f"https://github.com/{repository}/issues/{number}#issuecomment-"
    print(f"交付评论：{permalink}{record_id}")
    if commits is None:
        result.add("skipped", "comment", f"#{number} 提交列表无法核实，无法检查链接归属和渲染简写",
                   issue=number, field="提交证据", comment_id=record_id, next_step=AUDIT_STEPS["commits"])
    elif body.render_difference:
        result.add("pending", **render_problem(number, record_id, body))
    links = body.commits & commits if commits is not None else set()
    if commits is not None and not links:
        result.add("pending", "comment", f"#{number} 缺少本次交付的永久提交链接",
                   issue=number, field="提交证据", comment_id=record_id)
    for commit in sorted(links):
        print(f"  https://github.com/{repository}/commit/{commit}")
    check_explanation(issue, body.text, result, comment_id=record_id)
    try:
        review.check_history(issue, comments, record, correction, merge, links, commits or (), joint=True)
    except review.CommentError as error:
        result.add("pending", **error.problem)


def check_supplement(args, repository, merge, scope, result):
    """只补充 CI 证据，PR 声明、提交和交付记录仍按原 PR 检查。"""
    api = CIQuery(None)
    original = CIReport(args.pr, "reg", merge_sha=merge)
    if not read_run(repository, original, api) or original.run.conclusion != "cancelled":
        result.add("blocked", "ci", "仅原合并提交 CI 已取消时可补充验收")
        return
    print(f"原合并提交 CI：取消 {original.url}")
    target = argparse.Namespace(pr=args.supplement_pr, branch="reg", ci_only=True)
    successor = check_pr(api(f"{ROOT}/pulls/{target.pr}"), target, repository, result)
    if not successor:
        return
    if successor == merge or not contains_merge(merge, successor, api, strict=True):
        result.add("blocked", "ci", "后继合并提交未包含原合并提交")
        return
    tip = branch_tip("reg", api)
    if tip != successor and not contains_merge(successor, tip, api, strict=True):
        result.add("blocked", "ci", "reg 未包含后继合并提交")
        return
    evidence = CIReport(target.pr, "reg", merge_sha=successor)
    inspect_run(repository, evidence, api)
    print(f"后继 PR #{target.pr}：{successor} CI：{evidence.url or '未出现'}")
    if evidence.reasons:
        for reason in evidence.reasons:
            result.add("blocked", "ci", f"后继 {reason}")
        return
    if read_run(repository, original, api)[2] != "stable":
        result.add("blocked", "ci", "原合并提交 CI 已变化，请重新核验")
        return
    binding = [repository, args.parent, sorted(scope), args.pr, merge, asdict(original.run),
               target.pr, successor, asdict(evidence.run)]
    digest = sha256(json.dumps(binding).encode()).hexdigest()
    print(f"补充验收摘要：{digest}")
    if not (args.diff_reviewed and args.coverage_reviewed and args.confirm_supplement == digest):
        result.add("pending", "ci", "须审查实际差异与测试覆盖，并取得用户对本批补充验收摘要的一次性确认")
        return
    print("补充验收通过，原 CI 仍为取消")


def audit_records(repository, issues, scope, commits, child_number, child_commits, result, merge, child_merge):
    from delivery_graph import read_comments
    remaining = {issue.number: issue for issue in issues
                 if issue.repository == repository and issue.number in scope}
    try:
        for issue, comments, failure in read_comments(repository, list(remaining.values())):
            remaining.pop(issue.number)
            if failure:
                result.add("unverified", "comment", failure, issue=issue.number)
                continue
            try:
                allowed = child_commits if issue.number == child_number else commits
                check_record(issue, allowed, result, comments=comments,
                             merge=child_merge if issue.number == child_number else merge)
            except VerificationError as error:
                result.add("unverified", "comment", f"交付评论 #{issue.number}：{error}", issue=issue.number)
    except VerificationError as error:
        result.add("unverified", "comment", str(error))
    for number in remaining:
        result.add("skipped", "comment", f"#{number} 评论读取未完成", issue=number)


def audit(args, result, *, accepted=None, evidence=None):
    task_pr = None
    try:
        issues = check_issues(args.parent)
    except VerificationError as error:
        result.add("unverified", "issue", str(error))
        result.skip("pr", "ci", "commits", "comment")
        return
    print_report(issues)
    repository = issues[0].repository
    print(f"PR #{args.pr} 预期目标：{repository}:{args.branch}")
    try:
        pr = read_api(f"{ROOT}/pulls/{args.pr}")
        merge = check_pr(pr, args, repository, result)
        declared = check_scope(pr, issues, result)
    except VerificationError as error:
        result.add("unverified", "pr", str(error))
        check_phase(args, issues, None, result)
        result.skip("ci", "commits", "comment")
        return
    check_phase(args, issues, declared, result)
    child = {}
    child_commits = set()
    child_number = None
    if getattr(args, "child_pr", None):
        child_number, original = args.child_pr
        if child_number == args.parent or child_number not in declared:
            raise VerificationError("原任务不在已声明的直接子单中")
        single = argparse.Namespace(**dict(vars(args), parent=child_number, pr=original, child_pr=None))
        child_result = AuditResult(child_number, original)
        audit(single, child_result, accepted=child, evidence=child_commits)
        result.diagnostics.extend(child_result.diagnostics)
        if child_result.code:
            child_commits = None
        elif (child.get("repository") != repository or child.get("branch") != f"task/{child_number}"
                or child.get("head") not in child_commits):
            raise VerificationError("缺少原任务的同仓合入证据")
    scope = declared
    if args.phase == "before" and len(issues) > 1 and (args.closing or args.parent) == args.parent:
        print("父单另须核实合入 main 和本地部署成功，本检查不验证部署")
    if args.closing and args.closing != args.parent:
        print(f"本次仅检查 #{args.closing} 的交付记录，不代表父单可关闭")
        scope = declared & {args.closing}
    if not pr["merged"]:
        result.add("pending", "ci", "合并后再核对 CI 与交付记录")
    if not merge:
        result.skip("ci", "commits", "comment")
        return
    print(f"永久链接：https://github.com/{repository}/commit/{merge}")
    try:
        if getattr(args, "supplement_pr", None):
            check_supplement(args, repository, merge, declared, result)
        else:
            report = CIReport(args.pr, args.branch, merge_sha=merge)
            task_pr = task_source(repository, pr, report)
            if task_pr:
                pending = inspect_merge(repository, report, CIQuery(None), task_pr)
                if report.url:
                    print(f"CI：{report.url}")
                for reason in report.reasons:
                    result.add("blocked", "ci", reason)
                if pending:
                    result.add("pending", "ci", NEXT_STEPS["merged_pending"])
                elif not report.reasons:
                    print("任务合并提交 CI：成功")
            else:
                check_ci(repository, args.branch, merge, pr.get("merged_at"), result,
                         include_candidates=getattr(args, "history", False))
    except VerificationError as error:
        result.add("unverified", "ci", f"CI：{error}")
    if stats.stopped.is_set():
        result.skip("commits", "comment")
        return
    try:
        commits = pr_commits(pr)
    except VerificationError as error:
        result.add("unverified", "commits", f"PR 提交：{error}")
        commits = None
    if stats.stopped.is_set():
        result.skip("comment")
        return
    audit_records(repository, issues, scope, commits, child_number, child_commits, result, merge, child.get("merge"))
    if (not result.code and args.phase == "after" and task_pr and accepted is not None
            and task_pr["head"]["ref"] in {f"task/{number}" for number in declared}):
        accepted.update(repository=repository, parent=args.parent, pr=args.pr,
                        branch=task_pr["head"]["ref"], head=task_pr["head"]["sha"], merge=merge)
        if evidence is not None:
            evidence.update(commits)
        if child:
            accepted["child"] = child


class DeliveryParser(argparse.ArgumentParser):
    def error(self, message):
        super().error("参数无效，请用 --help 核对参数名称和取值")

    def invalid(self, message):
        super().error(message)


def main(argv=None, *, push_repository=None):
    parser = DeliveryParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("parent", type=int, nargs="?", help="父工单编号")
    parser.add_argument("pr", type=int, nargs="?", help="PR 编号")
    parser.add_argument("--phase", choices=("before", "after"))
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--comment-template", action="store_true", help="离线输出单工单交付评论模板")
    modes.add_argument("--comment-draft", type=Path, help="离线检查单工单交付评论草稿")
    parser.add_argument("--manual-required", action="store_true", help="离线评论须单列人工验收结论")
    modes.add_argument("--ci-only", action="store_true", help="仅核实合并提交 CI")
    modes.add_argument("--base-ci", action="store_true", help="正式验收前仅预查 reg 基线 CI")
    modes.add_argument("--pre-merge", action="store_true", help="合并前核对开放 PR、冻结版本与 reg 基线 CI")
    modes.add_argument("--pre-push", action="store_true", help="直接推送前核对本地候选提交与 reg 基线 CI")
    parser.add_argument("--authorized", action="store_true", help="确认已获本次 PR 合入 reg 的授权")
    parser.add_argument("--local-verified", action="store_true", help="确认已核验冻结版本的全部必要本机报告")
    parser.add_argument("--base-sha", help="预期 reg 基线完整 SHA")
    parser.add_argument("--head-sha", help="预期候选提交完整 SHA")
    parser.add_argument("--wait", action="store_true", help="等待对应 CI 完成")
    parser.add_argument("--timeout-minutes", type=int, help="等待总时限（默认 60 分钟）")
    parser.add_argument("--pr", type=int, dest="ci_pr", help="独立验收的 PR 编号")
    parser.add_argument("--json", action="store_true", help="以 JSON 输出检查结果和请求统计")
    parser.add_argument("--branch", help="预期目标分支（默认 reg）")
    parser.add_argument("--child-pr", type=int, nargs=2, metavar=("CHILD", "PR"),
                        help="整组关单后单独核验该子单的原任务 PR")
    parser.add_argument("--history", action="store_true", help="诊断合并后同工作流的后续运行和包含关系")
    parser.add_argument("--closing", type=int, help="关单前本次要关闭的工单（默认父单）")
    parser.add_argument("--supplement-pr", type=int, help="原 CI 取消时用于补充验收的后继 PR")
    parser.add_argument("--diff-reviewed", action="store_true", help="已核实取消原因并审查实际差异")
    parser.add_argument("--coverage-reviewed", action="store_true", help="已审查后继测试对原验收要求的覆盖")
    parser.add_argument("--confirm-supplement", help="经用户集中确认的本批补充验收摘要")
    args = parser.parse_args(argv)
    if args.comment_template or args.comment_draft:
        if any(value is not None and value is not False for name, value in vars(args).items()
               if name not in ("comment_template", "comment_draft", "manual_required")):
            parser.invalid("离线评论模式不接受远端检查选项")
        if args.comment_draft:
            return check_comment_draft(args.comment_draft, args.manual_required)
        for label in COMMENT_FIELDS:
            print(label + "：")
        if args.manual_required:
            print("人工验收：")
        return 0
    if args.manual_required:
        parser.invalid("--manual-required 只适用于离线评论模式")
    if args.branch is None:
        args.branch = "reg"
    args.push_repository = push_repository
    if args.timeout_minutes is not None and (not args.wait or not 1 <= args.timeout_minutes <= sys.maxsize):
        parser.invalid("--timeout-minutes 仅限 --wait，须为正整数")
    if (args.authorized or args.local_verified) and not args.pre_merge:
        parser.invalid("合并资格声明仅限 --pre-merge")
    if args.base_ci or args.pre_merge or args.pre_push:
        if args.branch != "reg" or not sha(args.base_sha):
            parser.invalid("基线检查需要 reg 和完整 --base-sha")
        if (args.pre_merge or args.pre_push) and (not sha(args.head_sha) or args.head_sha == args.base_sha):
            parser.invalid("候选检查需要与基线不同的完整 --head-sha")
        if args.pre_push and args.ci_pr is not None:
            parser.invalid("--pre-push 不接受 PR 编号")
        if args.base_ci and (args.ci_pr is not None or args.head_sha is not None):
            if not positive(args.ci_pr) or not sha(args.head_sha) or args.head_sha == args.base_sha:
                parser.invalid("预查 PR 时须同时指定有效的 --pr 和 --head-sha")
    elif args.base_sha is not None or args.head_sha is not None:
        parser.invalid("冻结版本参数仅用于基线检查")
    independent = args.ci_only or args.base_ci or args.pre_merge or args.pre_push
    if independent:
        if any(value is not None for value in (args.parent, args.phase, args.closing)):
            parser.invalid("独立检查不接受工单和阶段参数")
        args.pr = args.ci_pr
    elif args.pr is None or not args.phase or args.ci_pr is not None or args.wait:
        parser.invalid("联合检查需要父工单、PR 和 --phase，不接受独立验收选项")
    if args.history and (independent or args.supplement_pr or args.child_pr):
        parser.invalid("--history 仅用于原提交联合检查，不能与补充验收或跨 PR 检查混用")
    if args.child_pr and (independent or args.phase != "after" or args.branch != "main"
                          or not all(map(positive, args.child_pr)) or args.pr == args.child_pr[1]):
        parser.invalid("--child-pr 仅适用于主线整组关单后核对不同的原任务 PR")
    if args.supplement_pr is not None:
        if independent or args.branch != "reg" or not positive(args.supplement_pr) or args.pr == args.supplement_pr:
            parser.invalid("补充验收只适用于 reg 联合检查，须指定不同的后继 PR")
    elif args.diff_reviewed or args.coverage_reviewed or args.confirm_supplement is not None:
        parser.invalid("补充验收声明需要 --supplement-pr")
    if args.closing is not None and (args.phase != "before" or args.closing < 1):
        parser.invalid("--closing 仅限关单前的正整数编号")
    if (not (args.base_ci or args.pre_push) and not positive(args.pr)) or not re.fullmatch(r"[\w./-]+", args.branch):
        parser.invalid("PR 编号或分支名无效")
    stats.reset("ci" if independent else args.phase)
    if independent:
        return ci_only(args)
    accepted = {}
    result = AuditResult(args.parent, args.pr)
    with redirect_stdout(None if args.json else sys.stdout):
        try:
            audit(args, result, accepted=accepted)
        except VerificationError as error:
            result.add("unverified", "pr", str(error))
        code = result.report(args.phase)
    if args.json:
        report = dict(result=("passed", "blocked", "unverified")[code], phase=args.phase, stats=stats.snapshot(),
                      diagnostics=result.diagnostics)
        if args.history or result.history:
            report["history"] = result.history
        if code == 0 and args.phase == "after":
            report["decision"] = "accepted_closed"
            if accepted:
                report["task"] = accepted
        print(json.dumps(report))
    else:
        print(stats.summary())
    return code


if __name__ == "__main__":
    raise SystemExit(main())
