"""main PR 来源门禁：迁移期隔离旧 reg 证据与任务级 CI 证据。"""

from datetime import datetime, timezone
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import sys
import time

sys.path.insert(0, os.path.dirname(__file__))
import task_ci
import delivery_check
from delivery_check import pages, positive, sha
from issue_check import NetworkError, RequestDenied, read_api
from check_pr_body import Blocked, check_remote, refs, require
from task_evidence import Identity, READ_ERRORS, matches_repositories, matches_side, verify_attempt


ROOT = Path(__file__).resolve().parents[1]
UPGRADE_PATH = ".github/task-ci-upgrade.json"
UPGRADE = ROOT / UPGRADE_PATH


class Pending(Exception):
    """单次只读查询尚无终态。"""


def source_marker(identity, pr):
    require(isinstance(pr.get("title"), str) and pr["title"].strip()
            and isinstance(pr.get("body"), str), "缺少可核实的 PR 标题或正文")
    declaration = json.dumps([pr["title"], pr["body"]]).encode()
    return task_ci.marker(identity) + " " + sha256(declaration).hexdigest()


def scope_marker(numbers):
    return "scope-v1 " + sha256(json.dumps(sorted(numbers)).encode()).hexdigest()


def timeout_marker(identity, pr):
    context = json.dumps([identity.repository, source_marker(identity, pr)]).encode()
    return f"wait-v2 {identity.run_id}/{identity.run_attempt} {sha256(context).hexdigest()}"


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
    # 整轮超过预算后仍需等待同轮证据，限制最后一次轮询引入的额外等待。
    return 2 if elapsed < 30 else 6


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
        self.run_heads = {}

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
        require(self.run_heads.setdefault((name, pair[0]), run["head_sha"]) == run["head_sha"],
                f"{name}同一运行的提交身份已变化")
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
    require(sum(row.get("id") == latest["id"] for row in rows) == 1, "任务 CI 最新运行重复或身份冲突")
    require(latest.get("path") == task_ci.WORKFLOW and latest["head_sha"] in (head["sha"], candidate)
            and same_pr_run(latest, number, repository, head["ref"], head["sha"], base["sha"]),
            "最新任务 CI 工作流、PR 或合并候选不符，请核实主线并更新任务分支完整重测")
    # 同一 head 和 base 转为待审后，等待新的正式候选，禁止回退到旧成功轮次。
    title = latest.get("display_title") or ""
    if re.fullmatch(r"Task CI pull_request [0-9a-f]{40} candidate", title):
        require(title == f"Task CI pull_request {candidate} candidate", "任务 CI 合并候选不符，请更新任务分支并完整重测")
    else:
        return None
    return latest


def confirm_task(get, pr, identity, history):
    final = latest_task_run(get, identity.repository, identity.pr, pr, identity.candidate_sha)
    require(final is not None and (final["id"], final["run_attempt"]) == (identity.run_id, identity.run_attempt)
            and delivery_check.verified_outcome(final, "任务 CI") == "success",
            "复查时任务 CI 运行、轮次或结论已变化")
    history.observe("任务 CI", final)


def pr_binding(identity, jobs, get, *, edited):
    if not edited:
        return task_ci.binding_from_jobs(jobs)
    # 编辑正文时只复用与可信基线完全一致的工作流。
    path = f"repos/{identity.repository}/actions/runs/{identity.run_id}/attempts/{identity.run_attempt}"

    def snapshot(endpoint, *options):
        if endpoint == f"{path}/jobs?per_page=100":
            return [dict(total_count=len(jobs), jobs=jobs)]
        return get(endpoint, *options)

    binding = task_ci.load_binding(identity.repository, identity.run_id, identity.run_attempt, get=snapshot)
    require(binding, "无法核实可信任务工作流，请以最新声明更新任务分支并完整重测")
    return binding


def verify_task(event, repository, *, get=read_api, sleep=time.sleep, timeout=9 * 60, once=False, history=None):
    """等待并核对该 PR 当前 head/base 的最新 workflow run 与最新 attempt。"""
    pr = event["pull_request"]
    require(pr.get("draft") is False, "草稿 PR 不能作为正式合并候选")
    number, head, base = event["number"], pr["head"], pr["base"]
    require(positive(number) and pr.get("number", number) == number
            and all(sha(value) and value != "0" * 40 for value in (head["sha"], base["sha"]))
            and head["sha"] != base["sha"]
            and head["repo"]["full_name"] == repository and base["repo"]["full_name"] == repository
            and re.fullmatch(r"task/[1-9][0-9]*", head["ref"])
            and base["ref"] == "main", "任务 PR 来源或目标无效")
    root = f"repos/{repository}"
    deadline = time.monotonic() + timeout
    get = bounded_reader(get, deadline)
    history = history or RunHistory()
    history.observe_repositories(event.get("repository", {}), head["repo"], base["repo"])
    edited = event.get("action") == "edited"
    require(not edited or "base" not in event.get("changes", {}),
            "PR 目标分支变化，请更新任务分支并完整重测")

    def current_candidate():
        current = get(f"{root}/pulls/{number}")
        require(current.get("number") == number and current.get("state") == "open" and current.get("draft") is False
                and current["head"]["ref"] == head["ref"] and current["head"]["sha"] == head["sha"]
                and current["base"]["ref"] == "main" and current["base"]["sha"] == base["sha"]
                and current["head"]["repo"]["full_name"] == current["base"]["repo"]["full_name"] == repository,
                "等待期间任务 PR 或 main 基线已变化")
        history.observe_repositories(current["head"]["repo"], current["base"]["repo"])
        declared = check_remote(current, repository)
        require(refs(current["body"]) == declared,
                "正文与可见工单范围不符，请在正文开头逐行声明 Refs，更新任务分支并完整重测")
        require(isinstance(current.get("title"), str) and current["title"].strip()
                and current["title"] == pr.get("title"), "等待期间标题已变化或缺失")
        require(current["body"] == pr["body"], "等待期间任务 PR 正文已变化")
        candidate = current.get("merge_commit_sha")
        require(sha(candidate) and candidate not in ("0" * 40, head["sha"], base["sha"])
                and current.get("mergeable") is not False, "当前任务合并候选无法核实")
        return candidate, scope_marker(declared)

    # 预期合成提交由平台 PR 独立给出，不能从待核验的 job 标记反推。
    candidate, scope = current_candidate()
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
                require(run.get("display_title") == latest["display_title"] and run.get("head_sha") == latest["head_sha"],
                        "任务 CI 轮次与候选标记不符，请更新任务分支并完整重测")
                binding = pr_binding(identity, jobs, get, edited=edited)
                result = verify_attempt(identity, task_ci.candidate_jobs(), binding=binding, run=run, jobs=jobs)
                require(result.state == "passed", "当前任务候选的同轮 required jobs 未全部通过，请保留失败记录并排查后完整重测")
                verify_scope(jobs, scope)
                if not once:
                    # 交付端在来源检查后另查主线。Actions 自身也须对照当前主线顶端。
                    require(delivery_check.branch_tip("main", get) == base["sha"], "主线基线已变化，请同步主线并完整重测")
                require(current_candidate() == (candidate, scope), "复查时任务合并候选或工单范围已变化")
                history.observe_repositories(run["repository"], run["head_repository"])
                confirm_task(get, pr, identity, history)
                require(time.monotonic() < deadline, "等待当前任务 CI 超时")
                return identity
            require(state in ("waiting", "in_progress"), "当前任务候选的同轮 required jobs 未全部通过，请保留失败记录并排查后完整重测")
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
        require(current_candidate() == (candidate, scope), "等待期间任务合并候选或工单范围已变化")


def verify_scope(jobs, scope):
    markers = [step for job in jobs if job["name"] == "Task identity"
               for step in job["steps"] if step["name"].startswith("scope-v1 ")]
    require(len(markers) == 1 and delivery_check.verified_outcome(markers[0], "工单范围") == "success",
            "缺少唯一的工单范围凭证，请以最新主线创建新候选完整重测")
    require(scope == markers[0]["name"],
            "工单范围变化或首段声明不完整，请核对验收要求，在正文开头逐行声明 Refs 并更新任务分支完整重测")


def queue_scope(pr, repository, base):
    """正式报告仍绑定原基线。定向验收只允许已核实且互不重叠的普通文档前移。"""
    import check_pr_body
    from runner_docs import DOCUMENTS
    from runner_evidence import git

    body = pr["body"].replace("\r\n", "\n")
    header = check_pr_body.HEADER
    match = re.match(r"(?:Refs #[1-9][0-9]*\n\n)+" + re.escape(header)
                     + r"\n\n- 主线基线 `([a-f0-9]{40})`\n", body)
    require(match and body.count(header) == 1, "入队需要唯一的本机验证记录和基线")
    recorded = match[1]
    # PR 快照有时仍显示入队时的基线。复用判断始终以已核对的队列基线为准。
    require(pr["base"]["sha"] in (base, recorded), "PR 基线与主线和验收记录均不符")
    head = pr["head"]["sha"]
    if recorded != base:
        block = header + "\n\n" + check_pr_body.versions(recorded, head) + "\n" + check_pr_body.TARGETED + "\n"
        require(body.startswith(block, body.index(header)), "正式验收基线变化，请重新验收")
        require(git("merge-base", recorded, base) == git("merge-base", recorded, head) == recorded,
                "无法确认原基线属于主线和任务历史")
        changed = git("diff", "--raw", "-z", "--no-renames", recorded, base).split("\0")
        task = set(git("diff", "--name-only", "-z", "--no-renames", recorded, head).split("\0"))
        require(len(changed) > 1 and len(changed) % 2 == 1 and changed[-1] == ""
                and all(info.startswith(":100644 100644 ") and info.endswith(" M")
                        and path in DOCUMENTS and path not in task
                        for info, path in zip(changed[::2], changed[1::2])),
                "主线改动影响不明，请重新验收")
        pr = dict(pr, base=dict(pr["base"], sha=recorded))
    return check_remote(pr, repository), recorded


def verify_queue_workflow(identity, commit, get):
    """只读基线授权。候选必须在切换工作流的同一次合并中删除授权。"""
    current = (ROOT / task_ci.WORKFLOW).read_bytes()
    target = task_ci.workflow_bytes(identity.repository, identity.candidate_sha, get)
    if current == target:
        return None

    require(UPGRADE.is_file() and not UPGRADE.is_symlink(), "工作流升级缺少可信主线授权")
    raw = UPGRADE.read_bytes()
    expires = json.loads(raw)["expires"]
    expected = dict(repository=identity.repository, task=identity.head_ref, current=sha256(current).hexdigest(),
                    target=sha256(target).hexdigest(), expires=expires)
    # 唯一序列化格式同时拒绝重复键、多余字段和含混的授权记录。
    require(raw == (json.dumps(expected, indent=2) + "\n").encode(), "工作流升级授权与任务或版本不符")
    expiry = datetime.strptime(expires, "%Y-%m-%dT%H:%M:%SZ")
    require(expiry.isoformat() + "Z" == expires, "工作流升级授权时间格式无效")
    deadline = expiry.replace(tzinfo=timezone.utc).timestamp()
    require(time.time() < deadline, "工作流升级授权已过期")

    tree_sha = commit["tree"]["sha"]
    require(sha(tree_sha), "队列候选缺少文件树")
    tree = get(f"repos/{identity.repository}/git/trees/{tree_sha}?recursive=1")
    require(tree["sha"] == tree_sha and tree["truncated"] is False and isinstance(tree["tree"], list),
            "无法完整核实升级候选文件树")
    files = [item for item in tree["tree"] if item["path"] in (UPGRADE_PATH, task_ci.WORKFLOW)]
    require(len(files) == 1 and files[0]["path"] == task_ci.WORKFLOW
            and files[0]["type"] == "blob" and files[0]["mode"] == "100644",
            "升级候选必须保留常规工作流文件并删除授权")
    return deadline


def verify_queue(event, repository, get, sleep, timeout=540):
    """一次只合入一个任务。以平台队列引用和双亲独立确定候选身份。"""
    group = event["merge_group"]
    candidate, base = group["head_sha"], group["base_sha"]
    match = re.fullmatch(r"refs/heads/(gh-readonly-queue/main/pr-([1-9][0-9]*)(?:-[\w-]+)?)", group["head_ref"])
    require(event.get("action") == "checks_requested" and match and group["base_ref"] == "refs/heads/main"
            and sha(candidate) and sha(base) and candidate != base, "队列事件、引用或目标无效")
    branch, number = match[1], int(match[2])
    root = f"repos/{repository}"
    deadline = time.monotonic() + timeout
    get = bounded_reader(get, deadline)
    commit = get(f"{root}/git/commits/{candidate}")
    parents = [parent["sha"] for parent in commit["parents"]]
    require(commit["sha"] == candidate and len(parents) == 2 and parents[0] == base and sha(parents[1]) and parents[1] != base,
            "需要单个 PR 的双亲合并候选")
    history = RunHistory()
    history.observe_repositories(event["repository"])

    def current():
        ref = get(f"{root}/git/ref/heads/{branch}")
        require(ref["ref"] == group["head_ref"] and ref["object"]["type"] == "commit"
                and ref["object"]["sha"] == candidate
                and get(f"{root}/branches/main")["commit"]["sha"] == base, "队列引用或主线已变化")
        pr = get(f"{root}/pulls/{number}")
        head, target = pr["head"], pr["base"]
        require(pr["number"] == number and pr["state"] == "open" and pr["draft"] is False
                and head["repo"]["full_name"] == target["repo"]["full_name"] == repository
                and re.fullmatch(r"task/[1-9][0-9]*", head["ref"]) and head["sha"] == parents[1]
                and target["ref"] == "main", "队列任务来源或版本不符")
        history.observe_repositories(head["repo"], target["repo"])
        declared, recorded = queue_scope(pr, repository, base)
        require(refs(pr["body"]) == declared, "队列任务的可见工单范围不符")
        return head["ref"], pr["title"], pr["body"], scope_marker(declared), recorded

    def linked(run):
        pulls = run.get("pull_requests")
        return pulls == [] or (isinstance(pulls, list) and len(pulls) == 1
                and pulls[0]["number"] == number and matches_side(pulls[0]["head"], task_ref, parents[1], run["head_repository"])
                and any(matches_side(pulls[0]["base"], "main", value, run["repository"])
                        for value in (base, recorded_base)))

    def latest():
        url = f"{root}/actions/workflows/task-ci.yml/runs?event=merge_group&head_sha={candidate}&per_page=100"
        rows = pages(url, "workflow_runs", get)
        require(all(positive(row["id"]) and positive(row["run_attempt"]) for row in rows), "队列运行编号无效")
        row = max(rows, key=lambda item: item["id"], default=None)
        if row:
            require(sum(item["id"] == row["id"] for item in rows) == 1
                    and row["path"] == task_ci.WORKFLOW and row["event"] == "merge_group"
                    and row["head_sha"] == candidate and row["head_branch"] == branch
                    and row["display_title"] == f"Task CI merge_group {candidate} candidate"
                    and matches_repositories(row, repository) and linked(row), "队列 CI 与候选不符")
        history.observe("队列 CI", row)
        return row

    frozen = current()
    task_ref, title, body, scope, recorded_base = frozen
    while True:
        row = latest()
        if row:
            state = delivery_check.verified_outcome(row, "队列 CI")
            if state == "success":
                break
            require(state in ("waiting", "in_progress"), "队列 CI 未通过")
        remaining = deadline - time.monotonic()
        require(remaining > 0, "等待队列 CI 超时")
        sleep(min(remaining, poll_delay(timeout - remaining)))

    identity = Identity(repository, number, task_ref, "main", parents[1], base, candidate,
                        "task", "merge_group", task_ci.WORKFLOW, row["id"], row["run_attempt"])
    path = f"{root}/actions/runs/{identity.run_id}/attempts/{identity.run_attempt}"
    run = get(path)
    history.observe_repositories(run["repository"], run["head_repository"])
    jobs = pages(f"{path}/jobs?per_page=100", "jobs", get)
    evidence = verify_attempt(identity, task_ci.candidate_jobs(), binding=task_ci.binding_from_jobs(jobs),
                              run=run, jobs=jobs)
    require(linked(run) and run["head_branch"] == branch and run["display_title"] == row["display_title"]
            and evidence.state == "passed", "队列候选缺少完整同轮任务证据")
    verify_scope(jobs, scope)
    expiry = verify_queue_workflow(identity, commit, get)
    require(current() == frozen, "队列来源或声明已变化")
    final = latest()
    require(final and (final["id"], final["run_attempt"]) == (identity.run_id, identity.run_attempt)
            and delivery_check.verified_outcome(final, "队列 CI") == "success"
            and time.monotonic() < deadline, "队列 CI 轮次或结论已变化")
    require(expiry is None or time.time() < expiry, "复核期间工作流升级授权已过期")
    return identity, dict(title=title, body=body)


def verify(event, phase, repository, *, get=read_api, output=None, sleep=time.sleep):
    if isinstance(event, dict) and "merge_group" in event:
        require(phase == "task-only" and event.get("repository", {}).get("full_name") == repository,
                "队列仅支持当前仓库的独立任务发布")
        identity, pr = verify_queue(event, repository, get, sleep)
        if output:
            with open(output, "a", encoding="utf-8") as stream:
                print("binding=" + source_marker(identity, pr), file=stream)
        return "passed"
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
                    print("timeout=" + timeout_marker(error.identity, event["pull_request"]), file=stream)
            raise
        if output:
            with open(output, "a", encoding="utf-8") as stream:
                print("binding=" + source_marker(identity, event["pull_request"]), file=stream)
    return "passed"


def main():
    event = json.loads(open(os.environ["GITHUB_EVENT_PATH"], encoding="utf-8").read())
    if os.environ.get("GITHUB_EVENT_NAME") == "merge_group":
        group = event["merge_group"]
        require(group["head_sha"] == os.environ["GITHUB_SHA"] and group["head_ref"] == os.environ["GITHUB_REF"],
                "队列上下文与平台候选不符")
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
