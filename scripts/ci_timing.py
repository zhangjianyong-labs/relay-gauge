"""只读统计当前仓库指定 Actions 运行的最新完整轮次。"""

import argparse
from datetime import datetime
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import delivery_check
from check_task_pr import TIMING_SOURCE_JOBS, verify_source_jobs
from issue_check import VerificationError, read_api
import task_ci
from test_manifest import CI_SHARD_COUNT, DELIVERY_SHARD_COUNT


BUDGET_SECONDS = 30


def timestamp(value):
    moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if moment.tzinfo is None:
        raise VerificationError("计时缺少时区")
    return moment


def check_shards(names, prefix, count, *, required):
    present = {name for name in names if name.startswith(prefix)}
    if (required or present) and present != {f"{prefix}{i})" for i in range(count)}:
        raise VerificationError("分片缺失或与计划不符")


def checked_jobs(run, jobs):
    """只检查计时所需的任务边界。测试并集及免测凭证由同轮汇总任务核验。"""
    path, event = run["path"], run["event"]
    scope = Path(path).stem
    baseline = False
    if (not delivery_check.positive(run["id"]) or not delivery_check.positive(run["run_attempt"])
            or not delivery_check.sha(run["head_sha"]) or not run["head_branch"]
            or delivery_check.verified_outcome(run, "CI") != "success"):
        raise VerificationError("未取得成功的完整轮次")
    delivery_check.select_jobs(run, jobs, (), strict=True)
    passed = {}
    for job in jobs:
        state = delivery_check.verified_outcome(job, "CI")
        if state == "success":
            passed[job["name"]] = job
        elif state != "skipped" or path != task_ci.WORKFLOW:
            raise VerificationError("任务未通过")
    if len({job["name"] for job in jobs}) != len(jobs):
        raise VerificationError("任务重复")

    if path == task_ci.WORKFLOW and event in ("pull_request", "push", "merge_group"):
        title = re.fullmatch(rf"Task CI {event} ([0-9a-f]{{40}})(?: (draft|candidate))?", run["display_title"])
        if not title or (title[2] == "draft" and event != "pull_request"):
            raise VerificationError("无法核实任务范围")
        baseline = title[2] is None
        if "Task affected" in passed:
            if title[2] != "draft" or set(passed) != {"Task identity", "Task security", "Task affected"}:
                raise VerificationError("日常 PR 选测任务不完整或混入其他任务")
            return "affected", passed.values(), False
        required = {*task_ci.REQUIRED_JOBS, "Task regression shard (quick)"}
        if baseline:
            required.add("Task regression plan")
        elif title[2] == "draft":
            scope = "draft-full"
        complete = not baseline and event != "push"
        if complete:
            required.update(("Task regression shard (traffic)", "Task regression shard (accept)"))
        for role in ("full", "race"):
            check_shards(passed, f"Task regression shard ({role}-", CI_SHARD_COUNT, required=complete)
        if any(job["name"] != "Task affected" and job["name"] not in passed for job in jobs):
            raise VerificationError("任务 CI 异常跳过")
    elif path == ".github/workflows/ci.yml" and event == "push":
        required = {*delivery_check.REQUIRED, *delivery_check.MATRIX}
        passed.pop("notify_feishu", None)
    elif path == ".github/workflows/integration-ci.yml" and event == "pull_request":
        required = {"Integration manifest", "Integration security", "Quick checks",
                    "Browser acceptance with isolated MySQL", "Integration evidence",
                    "Integration gate", *delivery_check.MATRIX}
    elif path == ".github/workflows/main-source-branch.yml" and event == "pull_request_target":
        if len(passed) != 1 or jobs[0]["name"] not in TIMING_SOURCE_JOBS:
            raise VerificationError("来源门禁任务缺失、重复或名称不符")
        required = set(passed)
        baseline = not re.fullmatch(r"Main source branch PR [1-9][0-9]* [0-9a-f]{40} [0-9a-f]{40}",
                                    run["display_title"])
    else:
        raise VerificationError("不支持的工作流或事件")
    if "Python delivery" in required:
        # 旧版在汇总任务内安装工具并直接跑全套。不能把整组分片消失当作旧版。
        baseline = any(step["name"] == "Install pinned Gitleaks CLI" and step["conclusion"] == "success"
                       for step in passed.get("Python delivery", {}).get("steps", []))
    check_shards(passed, "Python delivery shard (", DELIVERY_SHARD_COUNT,
                 required=not baseline and scope != "main-source-branch")
    if not required.issubset(passed):
        raise VerificationError("必要任务缺失")
    return scope, passed.values(), baseline


def interval(run, jobs):
    created = timestamp(run["created_at"])
    queued = created if run["run_attempt"] == 1 else timestamp(run["run_started_at"])
    finished = timestamp(run["updated_at"])
    spans = [(timestamp(job["started_at"]), timestamp(job["completed_at"])) for job in jobs]
    if not all(created <= queued <= start < end <= finished for start, end in spans):
        raise VerificationError("任务时间缺失或起止顺序错误")
    first = min(start for start, _ in spans)
    last = max(end for _, end in spans)
    return created, queued, first, last, finished


def verify_pair(task, jobs, gate, gate_jobs):
    identity = task_ci.binding_from_jobs(jobs)
    if not identity or identity["event"] != "pull_request":
        raise VerificationError("任务 PR 身份不完整")
    pr, head, base = identity["pr"], identity["head_sha"], identity["base_sha"]
    if (task["display_title"] != f"Task CI pull_request {identity['candidate_sha']} candidate"
            or gate["display_title"] != f"Main source branch PR {pr} {head} {base}"
            or gate["head_sha"] != head or gate["id"] == task["id"]):
        raise VerificationError("任务与来源门禁未绑定同一候选")
    verify_source_jobs(task_ci.Identity(**identity), (gate["id"], gate["run_attempt"]), gate_jobs)
    for run in (task, gate):
        if (run["head_branch"] != identity["head_ref"]
                or run["repository"]["full_name"] != identity["repository"]
                or run["head_repository"]["full_name"] != identity["repository"]):
            raise VerificationError("候选来源不一致")
        # 分支删除后 Actions 可能清空关联列表。仍保留时必须与冻结的身份一致。
        if run["pull_requests"] != []:
            pull, = run["pull_requests"]
            if (pull["number"] != pr or pull["head"]["ref"] != identity["head_ref"]
                    or pull["head"]["sha"] != head or pull["base"]["ref"] != "main"
                    or pull["base"]["sha"] != base):
                raise VerificationError("关联 PR 与冻结的身份不一致")


def measure(run, jobs, pair=None):
    scope, passed, baseline = checked_jobs(run, jobs)
    created, queued, first, last, finished = interval(run, passed)
    result = dict(run_id=run["id"], attempt=run["run_attempt"], workflow=Path(run["path"]).stem,
                  event=run["event"], scope=scope, baseline=baseline, budget_seconds=BUDGET_SECONDS)
    needs_pair = ((scope == "task-ci" and run["event"] == "pull_request")
                  or (scope == "main-source-branch" and run["head_branch"] != "reg"))
    if pair is not None:
        gate, gate_jobs = pair
        other, checks, legacy = checked_jobs(gate, gate_jobs)
        if (baseline or legacy or scope != "task-ci" or run["event"] != "pull_request"
                or other != "main-source-branch"):
            raise VerificationError("仅接受正式任务 PR 与来源门禁")
        verify_pair(run, jobs, gate, gate_jobs)
        creation, queue, start, end, finish = interval(gate, checks)
        created, queued = min(created, creation), min(queued, queue)
        first, last, finished = min(first, start), max(last, end), max(finished, finish)
        result.update(scope="pr-pair", gate_run_id=gate["id"], gate_attempt=gate["run_attempt"])
    elapsed = (last - first).total_seconds()
    result.update(queue_seconds=(first - queued).total_seconds(), execution_seconds=elapsed,
                  end_to_end_seconds=(finished - queued).total_seconds(), total_seconds=(finished - created).total_seconds())
    if not baseline and (pair is not None or not needs_pair):
        result["within_budget"] = result["end_to_end_seconds"] <= BUDGET_SECONDS
    return result


def fetch(run_id, get):
    endpoint = f"{delivery_check.ROOT}/actions/runs/{run_id}"
    run = get(endpoint)
    if run["id"] != run_id or not delivery_check.positive(run["run_attempt"]):
        raise VerificationError("CI 运行或轮次不匹配")
    path = delivery_check.attempt_path(run_id, run["run_attempt"])
    jobs = delivery_check.pages(f"{delivery_check.ROOT}/{path}/jobs?per_page=100", "jobs", get)
    return run, jobs


def latest(run_id, get, gate_id=None):
    run, jobs = fetch(run_id, get)
    pair = fetch(gate_id, get) if gate_id else None
    result = measure(run, jobs, pair)
    for original in ([run, pair[0]] if pair else [run]):
        current = get(f"{delivery_check.ROOT}/actions/runs/{original['id']}")
        for key in ("id", "run_attempt", "head_sha", "head_branch", "path", "event", "display_title",
                    "status", "conclusion", "updated_at", "created_at", "run_started_at", "pull_requests"):
            if current[key] != original[key]:
                raise VerificationError("读取期间 CI 运行发生变化")
    return result


def main(argv=None, *, get=read_api):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run_ids", metavar="RUN_ID", nargs="*", type=int)
    parser.add_argument("--pr-pair", metavar=("TASK_ID", "GATE_ID"), nargs=2, type=int)
    args = parser.parse_args(argv)
    if bool(args.pr_pair) == bool(args.run_ids):
        parser.error("请提供运行编号或 --pr-pair TASK_ID GATE_ID")
    if any(n <= 0 for n in args.pr_pair or args.run_ids):
        parser.error("运行编号须为正整数")
    status = 0
    for run_id in args.pr_pair[:1] if args.pr_pair else args.run_ids:
        try:
            result = latest(run_id, get, args.pr_pair[1] if args.pr_pair else None)
            if "within_budget" not in result:
                status = 2
            elif not result["within_budget"]:
                status = max(status, 1)
        except (VerificationError, ValueError, TypeError, LookupError, AttributeError, OverflowError):
            result = dict(run_id=run_id, error="未取得成功且完整的同轮计时证据")
            status = 2
        print(json.dumps(result, ensure_ascii=False))
    return status


if __name__ == "__main__":
    sys.exit(main())
