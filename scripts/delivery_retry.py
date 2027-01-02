"""只允许原合并提交的 push 整轮补跑。来源门禁有独立的授权和超时凭证。"""

from argparse import Namespace
from contextlib import nullcontext
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import subprocess

import delivery_check as ci
import task_ci
from delivery_stats import stats
from issue_check import RequestDenied, VerificationError, rejected
from reg_push import repository
from resource_worktrees import _git, _owned
from task_evidence import matches_repositories


# 仅对已审查的完整工作流开放空绑定例外。升级时须重新核对跳过条件与任务清单。
IDENTITY_POLICY = "5bc40cf781a059c86f0c7848bdfd69122d21892730eada32fd391e75f51543c6"
RETRY_CAUSES = {"cancelled": "原运行已取消", "hosted_runner": "托管执行器未能分配",
                "identity_only": "首轮冻结时未匹配到唯一任务，当前已核实唯一合入 PR"}


class Blocked(Exception):
    pass


def require(condition, reason="drift", advice="目标或证据变化，请核对原提交、账号、工作流及轮次"):
    if not condition:
        raise Blocked(reason, advice)


def digest(*items):
    return sha256(json.dumps(items, sort_keys=True).encode()).hexdigest()


@dataclass(frozen=True)
class Target:
    name: str
    rid: int
    actor: int
    pr: int
    head: str
    ref: str
    scope: str
    branch: str
    merge: str


def target(args, repo, api):
    root = api(ci.ROOT)
    name = root["full_name"]
    require(re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", name)
            and root["html_url"] == f"https://github.com/{name}" and ci.positive(root["id"])
            and repository(_git(repo, "remote", "get-url", "origin").decode().strip()) == name.lower()
            and os.environ.get("GH_HOST", "github.com") == "github.com" and not os.environ.get("GITHUB_ACTIONS"))
    actor = api("user")
    require(ci.positive(actor["id"]) and root.get("permissions", {}).get("push") is True,
            "authorization", "核实账号与 Actions 写入权限")
    pr = api(f"{ci.ROOT}/pulls/{args.pr}")
    expected = Namespace(pr=args.pr, branch=args.branch, ci_only=True)
    require(ci.check_pr(pr, expected, name, ci.AuditResult()) == args.merge_sha)
    require(ci.sha(pr["head"]["sha"]) and pr["head"]["repo"]["full_name"] == name)
    report = ci.CIReport(args.pr, args.branch, merge_sha=args.merge_sha)
    task = ci.task_source(name, pr, report)
    tip = ci.branch_tip(args.branch, api)
    require(tip == args.merge_sha or ci.contains_merge(args.merge_sha, tip, api, strict=True))
    identity = Target(name, root["id"], actor["id"], args.pr, pr["head"]["sha"], pr["head"]["ref"],
                      digest(pr.get("body"), pr.get("title")), args.branch, args.merge_sha)
    return identity, tip, task, report


def reservation(folder, name, run):
    return folder / ("ci-retry-" + digest(name.lower(), run["path"], run["head_sha"]))


def reserve(path, record):
    # 同一工作流和提交共享一次额度。空文件、损坏记录及中断均不可覆盖。
    with path.open("x") as stream:
        json.dump(record, stream)
        stream.flush()
        os.fsync(stream.fileno())
    fd = os.open(path.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def send(name, run, api, output):
    endpoint = f"repos/{name}/actions/runs/{run['id']}/rerun"
    timeout = min(60, api.remaining())
    output["receipt"] = "unknown"
    try:
        with stats.request():
            subprocess.run(["gh", "api", "-X", "POST", endpoint], check=True, capture_output=True, timeout=timeout)
        output["receipt"] = "received"
    except subprocess.CalledProcessError as error:
        if rejected(error.stderr or b""):
            output["receipt"] = "denied"
            raise RequestDenied from None
    except (OSError, subprocess.TimeoutExpired):
        pass


def observe(identity, report, api, task, output):
    name, rid = identity.name, identity.rid
    current = ci.read_run(name, report, api, task=bool(task))
    require(current, "missing", "核对合并提交的工作流是否已触发")
    run, path, transition = current
    require(matches_repositories(run, name) and run["repository"]["id"] == rid
            and ci.positive(run["workflow_id"]) and transition != "conflict")
    if "workflow_id" in output:
        require(output["workflow_id"] == run["workflow_id"])
    output.update(workflow_id=run["workflow_id"], run_id=run["id"], run_attempt=run["run_attempt"], conclusion=run["conclusion"], workflow=run["path"])
    return run, path


def acquisition_failure(name, job, api):
    # 只采信尚未分配执行器、没有执行任何步骤时，Actions 在该任务上给出的平台注解。
    prefix = f"repos/{name}/check-runs/"
    check = re.fullmatch(re.escape("https://api.github.com/" + prefix) + r"([1-9][0-9]*)",
                         job.get("check_run_url") or "")
    if (not check or job.get("steps") != [] or type(job.get("runner_id")) is bool
            or job.get("runner_id", -1) not in (0, None)
            or job.get("runner_name", "-") not in ("", None)):
        return False
    endpoint = prefix + check[1]
    result = api.once(endpoint)
    if not (ci.positive(result["id"]) and result["id"] == int(check[1]) and result["head_sha"] == job["head_sha"]
            and result["app"]["slug"] == "github-actions" and ci.verified_outcome(result, "检查") == "failure"
            and result["output"]["annotations_count"] == 1):
        return False
    pages = api.once(endpoint + "/annotations?per_page=100", "--paginate", "--slurp")
    if len(pages) != 1 or len(pages[0]) != 1:
        return False
    note = pages[0][0]
    return (note["path"] == ".github" and note["annotation_level"] == "failure"
            and note["message"] in ("The job was not acquired by Runner of type hosted even after multiple attempts",
                                    "The job was not acquired by Runner of type hosted even after multiple attempts."))


def classify(name, run, jobs, api):
    ci.select_jobs(run, jobs, (), strict=True)
    failures = []
    for job in jobs:
        state = ci.verified_outcome(job, "CI")
        if any(step.get("conclusion") in ("failure", "timed_out") for step in job.get("steps", [])):
            raise Blocked("unknown", "核对失败步骤及日志，代码失败须先做最小复现")
        if state == "failure":
            failures.append(job)
        elif state not in ("success", "cancelled", "skipped"):
            raise Blocked("unknown", "核对异常任务、超时原因与平台事件")
    if run["conclusion"] == "cancelled" and not failures:
        return "cancelled"
    if (run["conclusion"] == "failure" and failures
            and all(acquisition_failure(name, job, api) for job in failures)):
        return "hosted_runner"
    raise Blocked("unknown", "核对失败步骤及平台事件，代码失败须先做最小复现")


def check_concurrency(url, api):
    # 先查等待及排队，最后查运行中，避免漏掉排队转运行的任务。
    for status in ("requested", "waiting", "pending", "queued", "in_progress"):
        require(not ci.pages(f"{url}&status={status}&per_page=100", "workflow_runs", api.once),
                "concurrent", "同一分支有并发运行，待其结束后重新预览")


def identity_only_evidence(identity, task, run, jobs, api):
    # 绑定步骤没有输出名称时 Actions 记录为 run。只接受完整的空绑定路径，
    # 单凭缺失 task-v1 或事后查到一个 PR 均不能推断首轮进入了此分支。
    # 在 eligible=false 时矩阵不会展开，两个模板名必须各有一条显式跳过记录。
    names = {*task_ci.REQUIRED_JOBS, "Task affected", "Python delivery shard (${{ matrix.executor }})",
             "Task regression shard (${{ matrix.key }})"}
    selected = ci.select_jobs(run, jobs, names, strict=True)
    frozen = selected["Task identity"]
    require(all(job["name"] in names for job in jobs) and jobs,
            "skip_unverified", "首轮任务清单为空或存在计划外任务")
    require(ci.outcome(frozen) == "success"
            and all(ci.outcome(selected[name]) == "skipped" for name in names if name != "Task identity"),
            "incomplete", "首轮身份未成功或其他任务及分片没有全部明确跳过")
    expected = (("Set up job", "success"), ("Freeze candidate", "success"), ("run", "success"),
                ("scope-v1 ", "skipped"), ("Complete job", "success"))
    steps = frozen.get("steps")
    require(isinstance(steps, list) and len(steps) == len(expected)
            and all(ci.positive(step.get("number")) and step["number"] == i
                    and (step.get("name"), ci.outcome(step)) == expected[i - 1]
                    for i, step in enumerate(steps, 1))
            and all(job.get("url") == f"https://api.github.com/repos/{identity.name}/actions/jobs/{job['id']}"
                    and (job is frozen or (ci.outcome(job) == "skipped" and job.get("steps") == []))
                    for job in jobs),
            "skip_unverified", "核对首轮冻结步骤、空绑定及全部跳过记录，不能推定平台故障")
    data = task_ci.workflow_bytes(identity.name, identity.merge, api.once)
    require(data == (Path(__file__).resolve().parents[1] / task_ci.WORKFLOW).read_bytes()
            and sha256(data).hexdigest() == IDENTITY_POLICY,
            "skip_unverified", "核对合并提交的可信任务工作流及跳过条件")

    check_association(identity, task, api)
    return digest(jobs, sha256(data).hexdigest(), task["merged_at"])


def check_association(identity, task, api):
    pages = api.once(f"repos/{identity.name}/commits/{identity.merge}/pulls?per_page=100", "--paginate", "--slurp")
    advice = "核实原合并提交只关联目标同仓任务 PR，无法确认时不补跑"
    require(isinstance(pages, list) and len(pages) == 1 and isinstance(pages[0], list)
            and len(pages[0]) == 1, "association", advice)
    row = pages[0][0]
    require(isinstance(row, dict) and ci.positive(row.get("number")) and row["number"] == identity.pr
            and row["state"] == "closed" and row["draft"] is False and row.get("merged", True) is True
            and row["merged_at"] == task["merged_at"] and isinstance(row["merged_at"], str)
            and row["merge_commit_sha"] == identity.merge and row["base"]["ref"] == "main"
            and row["head"]["ref"] == identity.ref and row["head"]["sha"] == identity.head != "0" * 40
            and all(side["repo"]["full_name"] == identity.name and side["repo"].get("id", identity.rid) == identity.rid
                    for pull in (task, row) for side in (pull["base"], pull["head"])),
            "association", advice)
    datetime.strptime(row["merged_at"], "%Y-%m-%dT%H:%M:%SZ")


def execute(args, repo, folder, api, output):
    identity, tip, task, report = target(args, repo, api)
    name, rid = identity.name, identity.rid
    run, path = observe(identity, report, api, task, output)
    ledger = reservation(folder, name, run)
    binding = digest(vars(identity), run["id"], run["path"], run["workflow_id"], run["created_at"])
    if os.path.lexists(ledger):
        require(not _owned(ledger).st_mode & 0o077)
        record = json.loads(ledger.read_bytes())
        require(record["binding"] == binding)
        original = api(f"{ci.ROOT}/{ci.attempt_path(run['id'], 1)}")
        ci.run_path(original, name, args.branch, args.merge_sha, workflow_path=run["path"])
        require(original["id"] == run["id"] and original["run_attempt"] == 1
                and original["workflow_id"] == run["workflow_id"] and original["created_at"] == run["created_at"]
                and matches_repositories(original, name)
                and original["repository"]["id"] == rid
                and ci.verified_outcome(original, "原运行") == record["original"])
        if record["original"] == "success":
            require(task and record["cause"] == "identity_only")
            output["original_reason"] = record["cause"]
        else:
            require(record["original"] in ("cancelled", "failure"))
        output["original"] = record["original"]
        return track(args, repo, api, identity, task, report, run, output, wait=args.wait)
    if run["conclusion"] == "success":
        jobs = verify(args, repo, api, identity, task, report, run, output)
        if jobs is None:
            return
    else:
        require(run["status"] == "completed", "pending", "已有在途运行，继续跟踪原提交")
        require(run["run_attempt"] == 1, "exhausted", "已有补跑轮次，只读核对最新完整轮次")
        require(run["conclusion"] in ("cancelled", "failure"), "unknown", "核对失败步骤及平台事件，代码失败须先做最小复现")
    created = datetime.strptime(run["created_at"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
    require(timedelta(0) <= datetime.now(timezone.utc) - created < timedelta(days=30),
            "expired", "核实 GitHub 补跑时限，保留原结论")
    if run["conclusion"] == "success":
        evidence = identity_only_evidence(identity, task, run, jobs, api)
        cause = "identity_only"
        output["original_reason"] = cause
    else:
        evidence = ci.pages(f"{ci.ROOT}/{path}/jobs?per_page=100", "jobs", api.once)
        cause = classify(name, run, evidence, api)
    url = ci.workflow(args.branch, Path(run["path"]).name)
    check_concurrency(url, api)
    approval = digest(binding, tip, run["conclusion"], cause, evidence)
    output["original"] = run["conclusion"]
    if args.apply is None:
        output["digest"] = approval
        raise Blocked(cause, RETRY_CAUSES[cause] + "，补跑可能取消并发任务，核实交付授权、专项限制及独占条件后使用本次摘要")
    require(args.apply == approval)
    confirmed, current_tip, current_task, _ = target(args, repo, api)
    require((confirmed, current_tip) == (identity, tip))
    if cause == "identity_only":
        rows = ci.pages(f"{ci.ROOT}/{path}/jobs?per_page=100", "jobs", api.once)
        require(identity_only_evidence(identity, current_task, run, rows, api) == evidence)
    latest, _ = observe(identity, report, api.once, task, output)
    require(latest["created_at"] == run["created_at"] and latest["run_attempt"] == 1
            and latest["status"] == "completed" and latest["conclusion"] == run["conclusion"])
    check_concurrency(url, api)
    reserve(ledger, dict(binding=binding, original=run["conclusion"], cause=cause))
    output.pop("jobs", None)
    send(name, run, api, output)
    with stats.phase("readback"):
        current, _ = observe(identity, report, api, task, output)
        return track(args, repo, api, identity, task, report, current, output, wait=True)


def track(args, repo, api, identity, task, report, run, output, *, wait):
    while True:
        require(run["run_attempt"] <= 2)
        if run["run_attempt"] == 2 and run["status"] == "completed":
            require(run["conclusion"] == "success", "exhausted", "补跑未通过，请定位该轮失败任务，禁止重复发送")
            return verify(args, repo, api, identity, task, report, run, output)
        require(run["run_attempt"] != 1 or run["conclusion"] == output["original"])
        require(wait, "reserved", "原尝试已登记，只读回查原运行，不重复补跑")
        api.pause()
        run, _ = observe(identity, report, api, task, output)


def verify(args, repo, api, identity, task, report, run, output):
    """核验绿色运行及合并 push 的完整任务与动态分片集合。"""
    name = identity.name
    # 与独立验收共用冻结工作流、同轮步骤及任务身份校验。末次回读还须核对工作流数字 ID。
    path = ci.attempt_path(run["id"], run["run_attempt"])
    if task:
        rows = ci.pages(f"{ci.ROOT}/{path}/jobs?per_page=100", "jobs", api)
        try:
            jobs = ci.task_merge_jobs(name, task, run, path, rows, api, original=output.get("original"))
        except ci.IncompleteMatrix as error:
            raise Blocked("incomplete", str(error)) from None
    else:
        jobs = ci.required_jobs(run, path, api, strict=True)
    output["jobs"] = {label: ci.verified_outcome(job, label) if job else "missing" for label, job in jobs.items()}
    if task and run["run_attempt"] == 1 and set(output["jobs"].values()) != {"success"}:
        return rows
    require(all(state == "success" for state in output["jobs"].values()),
            "incomplete", "核对本轮必需任务、身份及整体结论，不能拼接轮次")
    if output.get("original_reason") == "identity_only":
        output["jobs"] = {row["name"]: ci.outcome(row) for row in rows}
    require(target(args, repo, api)[0] == identity)
    expected = report.run
    observe(identity, report, api, task, output)
    require(report.run == expected)
    output["result"] = "passed"


def retry_ci(args, folder, repo, exclusive):
    stats.reset("retry_ci")
    output = dict(pr=args.pr, branch=args.branch, result="blocked")
    try:
        require(ci.positive(args.pr) and ci.sha(args.merge_sha) and args.merge_sha != "0" * 40
                and ci.positive(args.timeout_minutes))
        output["merge_sha"] = args.merge_sha
        require(args.apply is None or args.authorized_exclusive, "authorization", "须有授权并排除并发才可执行")
        api = ci.CIQuery(args.timeout_minutes)
        # 预览和回查可并行，同分支只允许一个执行者进行检查与补跑。
        with exclusive(folder, "retry-" + args.branch + ".lock") if args.apply is not None else nullcontext():
            execute(args, repo, folder, api, output)
        reason, advice = "verified", "原提交本轮 CI 全部通过，继续核实其余交付条件"
    except BlockingIOError:
        reason, advice = "concurrent", "本分支正在核实或执行补跑，只读回查原运行"
    except TimeoutError:
        reason, advice = "timeout", "核对超时，保留原尝试，只读回查原运行"
    except Blocked as error:
        reason, advice = error.args
    except RequestDenied:
        reason, advice = "denied", "核实权限与限流，保留登记，仅回查"
    except (VerificationError, OSError, LookupError, AttributeError, ValueError, TypeError,
            OverflowError, RuntimeError, subprocess.SubprocessError):
        output["result"] = "unverified"
        reason, advice = "unverified", "无法核实远端或本机记录，核实原运行和权限后仅回查"
    output.update(reason=reason, next_step=advice, stats=stats.snapshot())
    if args.json:
        print(json.dumps(output, ensure_ascii=False))
    else:
        print(f"PR #{args.pr} {args.branch}", output.get("merge_sha", "未知"), output["result"], reason, advice)
        if "run_id" in output:
            print(output["workflow"], "运行", output["run_id"], "首轮", output.get("original", "未知"),
                  "当前轮次", output["run_attempt"], output["conclusion"] or "等待中")
        if "receipt" in output:
            print("补跑回执", output["receipt"])
        if "original_reason" in output:
            print("首轮原因", output["original_reason"])
        for label, state in output.get("jobs", {}).items():
            print(label, state)
        if "digest" in output:
            print("补跑摘要", output["digest"])
        print(stats.summary())
    return {"passed": 0, "blocked": 1, "unverified": 2}[output["result"]]
