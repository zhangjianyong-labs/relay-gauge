"""main PR 来源门禁：迁移期隔离旧 reg 证据与任务级 CI 证据。"""

import json
import os
import re
import sys
import time

sys.path.insert(0, os.path.dirname(__file__))
import task_ci
import delivery_check
from delivery_check import pages, positive, sha
from issue_check import read_api
from task_evidence import Identity, READ_ERRORS, verify_attempt


def require(ok, message):
    if not ok:
        raise ValueError(message)


def bounded_reader(get, deadline):
    """轮询、最后复查和 API 自身的重试共用同一个截止时间。"""
    def read(endpoint, *options):
        remaining = deadline - time.monotonic()
        require(remaining > 0, "等待发布证据超时")
        if get is read_api:
            return get(endpoint, *options, timeout=remaining)
        return get(endpoint, *options)

    return read


def verify_reg(event, repository, get, *, sleep=time.sleep, timeout=9 * 60):
    pr = event["pull_request"]
    require(pr["head"]["repo"]["full_name"] == repository and pr["head"]["ref"] == "reg",
            "兼容路径仅接受同仓库 reg 来源")
    base, head = pr["base"]["sha"], pr["head"]["sha"]
    root = f"repos/{repository}"
    deadline = time.monotonic() + timeout
    get = bounded_reader(get, deadline)
    runs_url = f"{root}/actions/workflows/ci.yml/runs?branch=reg&event=push"

    def check_source():
        current = get(f"{root}/pulls/{event['number']}")
        require(current.get("state") == "open" and current["base"]["ref"] == "main"
                and current["base"]["sha"] == base and current["head"]["ref"] == "reg"
                and current["head"]["sha"] == head
                and current["head"]["repo"]["full_name"] == current["base"]["repo"]["full_name"] == repository,
                "等待期间 reg 发布 PR 或 main 基线已变化")
        require(delivery_check.branch_tip("reg", get) == head, "reg 已变化，请更新并重新核验发布候选")
        require(delivery_check.contains_merge(base, head, get, strict=True),
                "reg 尚未包含当前 main 基线")

    while True:
        check_source()
        run = delivery_check.exact_run(runs_url, head, get)
        if run is not None:
            path = delivery_check.run_path(run, repository, "reg", head)
            selected = delivery_check.required_jobs(run, path, get, strict=True)
            states = {name: delivery_check.verified_outcome(job, name) if job else "missing"
                      for name, job in selected.items()}
            if run.get("status") == "completed":
                require(run.get("conclusion") == "success" and set(states.values()) == {"success"},
                        "reg 候选的旧路径 CI 或 required jobs 未全部通过")
                check_source()
                final = delivery_check.exact_run(runs_url, head, get)
                require(final is not None and delivery_check.run_path(final, repository, "reg", head) == path
                        and final.get("status") == "completed" and final.get("conclusion") == "success",
                        "复查时 reg CI 运行、轮次或结论已变化")
                require(time.monotonic() < deadline, "等待 reg 候选 CI 超时")
                return
            require(run.get("status") in ("queued", "in_progress", "waiting", "pending", "requested"),
                    "reg 候选 CI 状态无法核实")
        remaining = deadline - time.monotonic()
        require(remaining > 0, "等待 reg 候选 CI 超时")
        sleep(min(30, remaining))


def same_pr_run(run, number, repository, head_ref, head_sha, base_sha):
    if (not isinstance(run, dict) or run.get("event") != "pull_request"
            or run.get("head_branch") != head_ref or run.get("repository", {}).get("full_name") != repository
            or run.get("head_repository", {}).get("full_name") != repository):
        return False
    pulls = run.get("pull_requests")
    if not isinstance(pulls, list) or len(pulls) != 1:
        return False
    pull = pulls[0]
    head, base = pull.get("head"), pull.get("base")
    return (pull.get("number") == number and isinstance(head, dict) and isinstance(base, dict)
            and head.get("ref") == head_ref and head.get("sha") == head_sha
            and base.get("ref") == "main" and base.get("sha") == base_sha
            and sha(run.get("head_sha")))


def verify_task(event, repository, *, get=read_api, sleep=time.sleep, timeout=9 * 60):
    """等待并核对该 PR 当前 head/base 的最新 workflow run 与最新 attempt。"""
    pr = event["pull_request"]
    number, head, base = event["number"], pr["head"], pr["base"]
    require(head["repo"]["full_name"] == repository and base["repo"]["full_name"] == repository
            and re.fullmatch(r"task/[1-9][0-9]*", head["ref"])
            and base["ref"] == "main", "任务 PR 来源或目标无效")
    root = f"repos/{repository}"
    deadline = time.monotonic() + timeout
    get = bounded_reader(get, deadline)
    workflow = os.path.basename(task_ci.WORKFLOW)
    endpoint = f"{root}/actions/workflows/{workflow}/runs?branch={head['ref']}&event=pull_request&per_page=100"

    def current_candidate():
        current = get(f"{root}/pulls/{number}")
        require(current.get("number") == number and current.get("state") == "open"
                and current["head"]["ref"] == head["ref"] and current["head"]["sha"] == head["sha"]
                and current["base"]["ref"] == "main" and current["base"]["sha"] == base["sha"]
                and current["head"]["repo"]["full_name"] == current["base"]["repo"]["full_name"] == repository,
                "等待期间任务 PR 或 main 基线已变化")
        candidate = current.get("merge_commit_sha")
        require(sha(candidate) and candidate not in ("0" * 40, head["sha"], base["sha"])
                and current.get("mergeable") is not False, "当前任务合并候选无法核实")
        return candidate

    def latest_run():
        runs = pages(endpoint, "workflow_runs", get)
        matches = [run for run in runs if same_pr_run(run, number, repository, head["ref"], head["sha"], base["sha"])]
        if not matches:
            return None
        require(all(positive(row.get("id")) and positive(row.get("run_attempt")) for row in matches),
                "任务 CI 运行身份无效")
        latest_id = max(row["id"] for row in matches)
        latest_rows = [row for row in matches if row["id"] == latest_id]
        require(len(latest_rows) == 1, "任务 CI 最新运行重复")
        latest = latest_rows[0]
        require(latest.get("path") == task_ci.WORKFLOW and latest["head_sha"] in (head["sha"], candidate),
                "任务 CI 工作流或合并候选不符")
        return latest

    # 预期合成提交由平台 PR 独立给出，不能从待核验的 job 标记反推。
    candidate = current_candidate()
    require(pr.get("merge_commit_sha") in (None, candidate), "任务事件与当前合并候选不符")
    previous = None
    while True:
        latest = latest_run()
        if latest is not None:
            run_id, attempt = latest["id"], latest["run_attempt"]
            require(previous is None or (run_id, attempt) >= previous, "任务 CI 运行或轮次倒退")
            previous = (run_id, attempt)
            state = delivery_check.verified_outcome(latest, "任务 CI")
            if state == "success":
                path = f"{root}/actions/runs/{run_id}/attempts/{attempt}"
                run = get(path)
                jobs = pages(f"{path}/jobs?per_page=100", "jobs", get)
                identity = Identity(repository, number, head["ref"], "main", head["sha"], base["sha"],
                                    candidate, "task", "pull_request", task_ci.WORKFLOW, run_id, attempt)
                result = verify_attempt(identity, task_ci.REQUIRED_JOBS, binding=task_ci.binding_from_jobs(jobs),
                                        run=run, jobs=jobs)
                require(result.state == "passed", "当前任务候选的同轮 required jobs 未全部通过")
                require(current_candidate() == candidate, "复查时任务合并候选已变化")
                final = latest_run()
                require(final is not None and (final["id"], final["run_attempt"]) == previous
                        and delivery_check.verified_outcome(final, "任务 CI") == "success",
                        "复查时任务 CI 运行、轮次或结论已变化")
                require(time.monotonic() < deadline, "等待当前任务 CI 超时")
                return
            require(state in ("waiting", "in_progress"), "当前任务候选的同轮 required jobs 未全部通过")
        else:
            require(previous is None, "任务 CI 运行消失")
        remaining = deadline - time.monotonic()
        require(remaining > 0, "等待当前任务 CI 超时")
        sleep(min(30, remaining))
        require(current_candidate() == candidate, "等待期间任务合并候选已变化")


def verify(event, phase, repository, *, get=read_api):
    require(isinstance(event, dict) and event.get("repository", {}).get("full_name") == repository
            and positive(event.get("number")) and isinstance(event.get("pull_request"), dict), "PR 事件无法核实")
    require(phase in ("shadow", "dual", "task", "task-only"), "发布阶段配置无效")
    branch = event["pull_request"]["head"]["ref"]
    if branch == "reg":
        require(phase != "task-only", "当前阶段已停止接收 reg 发布 PR")
        verify_reg(event, repository, get)
    else:
        require(phase != "shadow", "影子阶段尚未开放任务 PR 发布")
        verify_task(event, repository, get=get)
    return "passed"


def main():
    event = json.loads(open(os.environ["GITHUB_EVENT_PATH"], encoding="utf-8").read())
    verify(event, os.environ.get("RELAYGAUGE_RELEASE_PHASE", ""), os.environ["GITHUB_REPOSITORY"])
    print("main release source and evidence verified")


if __name__ == "__main__":
    try:
        main()
    except READ_ERRORS + (KeyError, AttributeError, IndexError, TypeError, RecursionError):
        sys.exit("main 发布来源或同轮任务证据无法核实；拒绝放行。")
