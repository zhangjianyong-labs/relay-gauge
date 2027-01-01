"""只读复核 task/<工单号> → main 的正文、冻结候选、任务 CI 和来源门禁。"""

from pathlib import Path
import re
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import main_release_gate as gate
import task_ci
from check_pr_body import Blocked, add_inputs, check_remote, local_body, require
from delivery_check import ROOT, branch_tip, pages, positive, sha, verified_outcome
from issue_check import NetworkError, RequestDenied, read_api
from runner_evidence import SafeParser
from task_evidence import READ_ERRORS


WORKFLOW = ".github/workflows/main-source-branch.yml"
SOURCE_JOB = "Main release gate"
TIMING_SOURCE_JOBS = (SOURCE_JOB, "PR source branch is reg")


def source_runs(get, repository, args, history, validate=None):
    branch = f"task/{args.issue[0]}"
    url = (f"repos/{repository}/actions/workflows/main-source-branch.yml/runs?"
           f"branch={branch}&event=pull_request_target&head_sha={args.head_sha}&per_page=100")
    rows = pages(url, "workflow_runs", get)
    if not rows:
        history.observe("来源门禁", None)
        raise gate.Pending("来源门禁尚未出现")
    require(all(positive(row.get("id")) for row in rows), "来源门禁运行编号异常")
    latest = max(rows, key=lambda row: row["id"])
    require(sum(row["id"] == latest["id"] for row in rows) == 1
            and positive(latest.get("run_attempt")) and latest["path"] == WORKFLOW
            and latest["head_sha"] == args.head_sha
            and latest.get("display_title") == f"Main source branch PR {args.pr} {args.head_sha} {args.base_sha}"
            and gate.same_pr_run(latest, args.pr, repository, branch, args.head_sha,
                                 args.base_sha, event="pull_request_target"), "最新来源门禁与当前任务不符")
    history.observe("来源门禁", latest)
    if validate:
        validate(latest, rows)
    return latest, rows


def source_run(get, repository, args, history, validate=None):
    latest, _ = source_runs(get, repository, args, history, validate)
    state = verified_outcome(latest, "来源门禁")
    if state in ("waiting", "in_progress"):
        raise gate.Pending("来源门禁排队或运行中")
    require(state == "success", "最新来源门禁未通过，请检查当前轮次")
    return latest["id"], latest["run_attempt"]


def source_job(get, identity, source):
    run, attempt = source
    url = f"repos/{identity.repository}/actions/runs/{run}/attempts/{attempt}/jobs?per_page=100"
    jobs = pages(url, "jobs", get)
    return source_job_record(identity, source, jobs)


def source_job_record(identity, source, jobs, *, names=(SOURCE_JOB,)):
    run, attempt = source
    require(run != identity.run_id, "来源门禁与任务 CI 运行编号冲突")
    require(len(jobs) == 1, "来源门禁任务数量不符")
    job = jobs[0]
    require(all(positive(job.get(key)) for key in ("id", "run_id", "run_attempt"))
            and job.get("url") == f"https://api.github.com/repos/{identity.repository}/actions/jobs/{job['id']}"
            and job["name"] in names and job["run_id"] == run
            and job["run_attempt"] == attempt and job["head_sha"] == identity.head_sha
            and job["head_branch"] == identity.head_ref, "来源门禁任务或轮次不符")
    return job


def check_source_job(get, identity, source, pr):
    verify_success(identity, source_job(get, identity, source), pr)


def verify_source_jobs(identity, source, jobs):
    """仅用于历史计时，合入和补跑只认当前检查名。"""
    verify_success(identity, source_job_record(identity, source, jobs, names=TIMING_SOURCE_JOBS))


def verify_success(identity, job, pr=None):
    require(verified_outcome(job, "门禁任务") == "success", "来源门禁任务未通过")
    for step in job["steps"]:
        state = verified_outcome(step, "来源步骤")
        require(state == "skipped" or (state == "success" and not step["name"].startswith("Wait expired")),
                "来源门禁成功结论与步骤状态冲突")
    markers = [step for step in job["steps"] if step["name"].startswith("Verified task-v1 ")]
    # 历史计时只绑定任务轮次。合入前另须核对当前标题及正文摘要。
    if pr is None:
        pattern = re.escape("Verified " + task_ci.marker(identity)) + r"(?: [a-f0-9]{64})?"
    else:
        pattern = re.escape("Verified " + gate.source_marker(identity, pr))
    require(len(markers) == 1 and re.fullmatch(pattern, markers[0]["name"])
            and verified_outcome(markers[0], "门禁凭证") == "success",
            "来源门禁缺少当前任务轮次凭证，请核对可信主线版本和最近一次门禁")


def current_pr(get, repository, args, body, candidate, history):
    pr = get(f"repos/{repository}/pulls/{args.pr}")
    require(pr["number"] == args.pr and pr["state"] == "open" and pr["draft"] is False
            and pr["merged"] is False and pr["merged_at"] is None
            and pr["head"]["ref"] == f"task/{args.issue[0]}" and pr["base"]["ref"] == "main"
            and pr["head"]["sha"] == args.head_sha and pr["base"]["sha"] == args.base_sha
            and pr["head"]["repo"]["full_name"] == pr["base"]["repo"]["full_name"] == repository,
            "PR 状态、任务或基线已变化，请重新核实")
    history.observe_repositories(pr["head"]["repo"], pr["base"]["repo"])
    require(pr["body"].replace("\r\n", "\n").rstrip("\n") == body.rstrip("\n")
            and check_remote(pr, repository) == set(args.issue), "远端正文或渲染后的工单范围与本地不一致")
    require(pr["mergeable"] is not False, "候选存在合并冲突")
    if candidate:
        require(candidate == pr["merge_commit_sha"], "合并候选已变化，请重新核实")
    if pr["mergeable"] is None and not candidate:
        raise gate.Pending("平台正在计算候选")
    require(pr["mergeable"] is True and sha(pr["merge_commit_sha"]), "无法确认合并候选")
    return pr


def verify_final(get, repository, args, body, pr, identity, source, history, deadline, *, validate_sources=None):
    check_source_job(get, identity, source, pr)
    require(source_run(get, repository, args, history, validate_sources) == source, "来源门禁轮次已变化")
    require(branch_tip("main", get) == args.base_sha, "主线已前移，请重新核实基线")
    candidate = identity.candidate_sha
    current = current_pr(get, repository, args, body, candidate, history)
    require(current.get("title") == pr.get("title") and current["body"] == pr["body"], "PR 声明已变化")
    require(current["mergeable_state"] == "clean", "平台尚未确认可合并，请检查保护规则及审批")
    gate.confirm_task(get, pr, identity, history)
    require(time.monotonic() < deadline, "核实任务 PR 超时")
    print(f"核验通过，候选 {candidate}，任务 CI {identity.run_id}/{identity.run_attempt}，"
          f"来源门禁 {source[0]}/{source[1]}。合并授权另行核实")
    return 0


def check(args, body, *, get=read_api, sleep=time.sleep):
    deadline = time.monotonic() + args.timeout
    get = gate.bounded_reader(get, deadline)
    root = get(ROOT)
    repository = root["full_name"]
    require(re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", repository), "无法核实目标仓库")
    candidate = previous = None
    history = gate.RunHistory()
    history.observe_repositories(root)

    while True:
        try:
            pr = current_pr(get, repository, args, body, candidate, history)
            candidate = pr["merge_commit_sha"]
            identity = gate.verify_task(dict(number=args.pr, pull_request=pr), repository,
                                        get=get, once=True, history=history)
            source = source_run(get, repository, args, history)
            return verify_final(get, repository, args, body, pr, identity, source, history, deadline)
        except gate.Pending as pending:
            if str(pending) != previous:
                previous = str(pending)
                print(previous, flush=True)
            if not args.wait:
                return 1
            remaining = deadline - time.monotonic()
            require(remaining > 0, "等待任务 PR 超时")
            sleep(min(15, remaining))


def main():
    parser = SafeParser(description=__doc__, allow_abbrev=False)
    add_inputs(parser)
    parser.add_argument("--pr", type=int, required=True)
    parser.add_argument("--body-file", type=Path, required=True)
    parser.add_argument("--wait", action="store_true", help="等待计算候选或 CI 结束")
    parser.add_argument("--timeout", type=int, default=900, help="远端查询和等待总秒数，默认 900")
    args = parser.parse_args()
    if not positive(args.pr) or not positive(args.timeout):
        parser.error("需要正整数")
    return check(args, local_body(args))


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Blocked as error:
        sys.exit(str(error))
    except (NetworkError, RequestDenied):
        print("GitHub 请求失败，请核对网络、权限与限流状态", file=sys.stderr)
        sys.exit(2)
    except READ_ERRORS + (AttributeError, OverflowError):
        print("无法核实本地文件、Git 版本或远端证据", file=sys.stderr)
        sys.exit(2)
