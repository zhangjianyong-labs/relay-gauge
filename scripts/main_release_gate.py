"""main PR 来源门禁：迁移期隔离旧 reg 证据与任务级 CI 证据。"""

from hashlib import sha256
import json
import os
import re
import sys
import time

sys.path.insert(0, os.path.dirname(__file__))
import task_ci
import delivery_check
from delivery_check import pages, positive, sha
from issue_check import NetworkError, RequestDenied, read_api
from check_pr_body import Blocked, check_remote, require
from task_evidence import Identity, READ_ERRORS, matches_repositories, matches_side, verify_attempt


class Pending(Exception):
    """单次只读查询尚无终态。"""


def timeout_marker(identity, body):
    context = json.dumps([identity.repository, task_ci.marker(identity), body]).encode()
    return f"wait-v1 {identity.run_id}/{identity.run_attempt} {sha256(context).hexdigest()}"


class TaskWaitTimeout(Blocked):
    def __init__(self, identity):
        self.identity = identity
        super().__init__("等待已识别的同轮任务 CI 超时，未放行")


def bounded_reader(get, deadline):
    """轮询、最后复查和 API 自身的重试共用同一个截止时间。"""
    def read(endpoint, *options):
        remaining = deadline - time.monotonic()
        require(remaining > 0, "等待发布证据超时")
        if get is read_api:
            return get(endpoint, *options, timeout=remaining)
        return get(endpoint, *options)

    return read


def poll_delay(elapsed):
    # 首个 30 秒内避免一次长等待跨过预算，超出后退避以控制 API 请求量。
    if elapsed < 30:
        return 2
    if elapsed < 34:
        return 4
    if elapsed < 42:
        return 8
    return 15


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
        sleep(min(poll_delay(timeout - remaining), remaining))


def same_pr_run(run, number, repository, head_ref, head_sha, base_sha, *, event="pull_request"):
    if (not isinstance(run, dict) or run.get("event") != event
            or run.get("head_branch") != head_ref or not matches_repositories(run, repository)):
        return False
    pulls = run.get("pull_requests")
    if not isinstance(pulls, list) or len(pulls) != 1:
        return False
    pull = pulls[0]
    return (isinstance(pull, dict) and positive(pull.get("number")) and pull["number"] == number
            and matches_side(pull.get("head"), head_ref, head_sha, run["head_repository"])
            and matches_side(pull.get("base"), "main", base_sha, run["repository"])
            and sha(run.get("head_sha")))


class RunHistory:
    """一次检查内只接受单调前进的运行和轮次，即使中途退出单次查询。"""

    def __init__(self, *, freeze_task=False):
        self.freeze_task = freeze_task
        self.latest = {}
        self.repository_id = None

    def observe_repositories(self, *repositories):
        for repo in repositories:
            if "id" in repo:
                require(positive(repo["id"]) and self.repository_id in (None, repo["id"]),
                        "任务 PR 与来源仓库编号不符")
                self.repository_id = repo["id"]

    def observe(self, name, run):
        previous = self.latest.get(name)
        if run is None:
            require(previous is None, f"{name}运行消失")
            return
        self.observe_repositories(run["repository"], run["head_repository"])
        pair = run["id"], run["run_attempt"]
        require(previous is None or pair >= previous, f"{name}运行或轮次倒退")
        if self.freeze_task and name == "任务 CI":
            require(previous in (None, pair), "任务 CI 运行或轮次已变化，禁止补跑")
        self.latest[name] = pair


def latest_task_run(get, repository, number, pr, candidate):
    head, base = pr["head"], pr["base"]
    workflow = os.path.basename(task_ci.WORKFLOW)
    endpoint = (f"repos/{repository}/actions/workflows/{workflow}/runs?"
                f"branch={head['ref']}&event=pull_request&per_page=100")
    rows = pages(endpoint, "workflow_runs", get)
    # 平台有时不返回 pull_requests。当前 head 或候选的更新记录身份不明时，不能退回旧成功。
    matches = [row for row in rows if row.get("head_sha") in (head["sha"], candidate)
               or same_pr_run(row, number, repository, head["ref"], head["sha"], base["sha"])]
    if not matches:
        return None
    require(all(positive(row.get("id")) and positive(row.get("run_attempt")) for row in matches),
            "任务 CI 运行身份无效")
    latest = max(matches, key=lambda row: row["id"])
    require(sum(row["id"] == latest["id"] for row in matches) == 1, "任务 CI 最新运行重复")
    require(latest.get("path") == task_ci.WORKFLOW and latest["head_sha"] in (head["sha"], candidate)
            and same_pr_run(latest, number, repository, head["ref"], head["sha"], base["sha"]),
            "最新任务 CI 工作流、PR 或合并候选不符")
    # 同一 head 和 base 转为待审后，等待新的正式候选，禁止回退到旧成功轮次。
    title = latest.get("display_title") or ""
    if re.fullmatch(r"Task CI pull_request [0-9a-f]{40} candidate", title):
        require(title == f"Task CI pull_request {candidate} candidate", "任务 CI 合并候选不符")
    else:
        return None
    return latest


def confirm_task(get, pr, identity, history):
    final = latest_task_run(get, identity.repository, identity.pr, pr, identity.candidate_sha)
    require(final is not None and (final["id"], final["run_attempt"]) == (identity.run_id, identity.run_attempt)
            and delivery_check.verified_outcome(final, "任务 CI") == "success",
            "复查时任务 CI 运行、轮次或结论已变化")
    history.observe_repositories(final["repository"], final["head_repository"])


def verify_task(event, repository, *, get=read_api, sleep=time.sleep, timeout=9 * 60, once=False, history=None):
    """等待并核对该 PR 当前 head/base 的最新 workflow run 与最新 attempt。"""
    pr = event["pull_request"]
    require(pr.get("draft") is False, "草稿 PR 不能作为正式合并候选")
    number, head, base = event["number"], pr["head"], pr["base"]
    require(head["repo"]["full_name"] == repository and base["repo"]["full_name"] == repository
            and re.fullmatch(r"task/[1-9][0-9]*", head["ref"])
            and base["ref"] == "main", "任务 PR 来源或目标无效")
    root = f"repos/{repository}"
    deadline = time.monotonic() + timeout
    get = bounded_reader(get, deadline)
    history = history or RunHistory()
    history.observe_repositories(head["repo"], base["repo"])

    def current_candidate():
        current = get(f"{root}/pulls/{number}")
        require(current.get("number") == number and current.get("state") == "open" and current.get("draft") is False
                and current["head"]["ref"] == head["ref"] and current["head"]["sha"] == head["sha"]
                and current["base"]["ref"] == "main" and current["base"]["sha"] == base["sha"]
                and current["head"]["repo"]["full_name"] == current["base"]["repo"]["full_name"] == repository,
                "等待期间任务 PR 或 main 基线已变化")
        history.observe_repositories(current["head"]["repo"], current["base"]["repo"])
        check_remote(current, repository)
        require(current["body"] == pr["body"], "等待期间任务 PR 正文已变化")
        candidate = current.get("merge_commit_sha")
        require(sha(candidate) and candidate not in ("0" * 40, head["sha"], base["sha"])
                and current.get("mergeable") is not False, "当前任务合并候选无法核实")
        return candidate

    # 预期合成提交由平台 PR 独立给出，不能从待核验的 job 标记反推。
    candidate = current_candidate()
    require(pr.get("merge_commit_sha") in (None, candidate), "任务事件与当前合并候选不符")
    first_task = None
    while True:
        latest = latest_task_run(get, repository, number, pr, candidate)
        history.observe("任务 CI", latest)
        if latest is not None:
            run_id, attempt = latest["id"], latest["run_attempt"]
            state = delivery_check.verified_outcome(latest, "任务 CI")
            identity = Identity(repository, number, head["ref"], "main", head["sha"], base["sha"],
                                candidate, "task", "pull_request", task_ci.WORKFLOW, run_id, attempt)
            first_task = first_task or identity
            if state == "success":
                path = f"{root}/actions/runs/{run_id}/attempts/{attempt}"
                run = get(path)
                jobs = pages(f"{path}/jobs?per_page=100", "jobs", get)
                require(run.get("display_title") == latest["display_title"], "任务 CI 轮次与候选标记不符")
                result = verify_attempt(identity, task_ci.candidate_jobs(), binding=task_ci.binding_from_jobs(jobs),
                                        run=run, jobs=jobs)
                require(result.state == "passed", "当前任务候选的同轮 required jobs 未全部通过")
                require(current_candidate() == candidate, "复查时任务合并候选已变化")
                history.observe_repositories(run["repository"], run["head_repository"])
                confirm_task(get, pr, identity, history)
                require(time.monotonic() < deadline, "等待当前任务 CI 超时")
                return identity
            require(state in ("waiting", "in_progress"), "当前任务候选的同轮 required jobs 未全部通过")
        if once:
            raise Pending("任务 CI 尚未出现" if latest is None else "任务 CI 排队或运行中")
        remaining = deadline - time.monotonic()
        require(remaining > 0, "任务 CI 查询耗尽预算，无法确认等待超时")
        sleep(min(poll_delay(timeout - remaining), remaining))
        # 只有已识别任务的正常等待耗尽预算才发凭证。读取、复查或缺证超时不得复用。
        if time.monotonic() >= deadline:
            require(latest is not None and identity.valid(), "等待超时，缺少可核实的任务 CI")
            require(first_task == identity, "等待超时，任务 CI 运行或轮次已变化")
            raise TaskWaitTimeout(identity)
        require(current_candidate() == candidate, "等待期间任务合并候选已变化")


def verify(event, phase, repository, *, get=read_api, output=None, sleep=time.sleep):
    require(isinstance(event, dict) and event.get("repository", {}).get("full_name") == repository
            and positive(event.get("number")) and isinstance(event.get("pull_request"), dict), "PR 事件无法核实")
    require(phase in ("shadow", "dual", "task", "task-only"), "发布阶段配置无效")
    branch = event["pull_request"]["head"]["ref"]
    if branch == "reg":
        require(phase != "task-only", "当前阶段已停止接收 reg 发布 PR")
        verify_reg(event, repository, get)
    else:
        require(phase != "shadow", "影子阶段尚未开放任务 PR 发布")
        try:
            identity = verify_task(event, repository, get=get, sleep=sleep)
        except TaskWaitTimeout as error:
            if output:
                with open(output, "a", encoding="utf-8") as stream:
                    print("timeout=" + timeout_marker(error.identity, event["pull_request"]["body"]), file=stream)
            raise
        if output:
            with open(output, "a", encoding="utf-8") as stream:
                print("binding=" + task_ci.marker(identity), file=stream)
    return "passed"


def main():
    event = json.loads(open(os.environ["GITHUB_EVENT_PATH"], encoding="utf-8").read())
    verify(event, os.environ.get("RELAYGAUGE_RELEASE_PHASE", ""), os.environ["GITHUB_REPOSITORY"],
           output=os.environ.get("GITHUB_OUTPUT"))
    print("main release source and evidence verified")


if __name__ == "__main__":
    try:
        main()
    except Blocked as error:
        sys.exit(str(error))
    except (NetworkError, RequestDenied):
        sys.exit("GitHub 请求失败，请核对网络、权限与限流状态")
    except READ_ERRORS + (KeyError, AttributeError, IndexError, TypeError, RecursionError):
        sys.exit("main 发布来源或同轮任务证据无法核实；拒绝放行。")
