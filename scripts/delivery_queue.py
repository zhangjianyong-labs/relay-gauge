"""在原合并计划上只读跟踪，队列和合入后 CI 共用一个等待预算。"""

from dataclasses import replace
from datetime import datetime
from pathlib import Path
import json
import re

import check_task_pr as review
import delivery_check as ci
import main_release_gate as gate
import task_ci
from delivery_session import check_local, exclusive, finish_intent, matches_plan, require
from issue_check import BACKOFF, NetworkError, ReadCommandError, RequestDenied, read_graphql
from task_evidence import READ_ERRORS, matches_repositories


ENTRY = """
query($owner:String!, $name:String!, $number:Int!) {
  repository(owner:$owner, name:$name) {
    nameWithOwner
    pullRequest(number:$number) {
      number headRefOid baseRefName
      mergeQueueEntry { id position state headCommit { oid } }
      timelineItems(last:1, itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT]) {
        nodes { __typename ... on RemovedFromMergeQueueEvent { createdAt } }
      }
    }
  }
}
"""


def queue_entry(plan, api):
    owner, name = plan["repository"].split("/")
    data = read_graphql(ENTRY, dict(owner=owner, name=name, number=plan["pr"]),
                        objects=2, timeout=api.remaining(), backoff=iter(BACKOFF[api.retries:]))
    api.remaining()
    repo = data["repository"]
    pr = repo["pullRequest"]
    require(repo["nameWithOwner"] == plan["repository"] and pr["number"] == plan["pr"]
            and pr["headRefOid"] == plan["head"] and pr["baseRefName"] == "main", "队列目标不符")
    return pr["mergeQueueEntry"], pr["timelineItems"]["nodes"]


def emit(state, next_step, **details):
    print(json.dumps(dict(state=state, next_step=next_step, **details), ensure_ascii=False), flush=True)


def main_ci(plan, pr, base, folder, api):
    merge = pr["merge_commit_sha"]
    require(pr["state"] == "closed" and ci.sha(merge)
            and (base == merge or ci.contains_merge(merge, base, api, strict=True)), "未证实主线包含合并提交")
    with exclusive(folder, "operations.lock"):
        # 其他会话可能已核实本次合入并登记了下一项，续查只交接原尝试。
        intent = folder / "merge-pending"
        if intent.exists() and json.loads(intent.read_bytes()) == plan:
            finish_intent(folder, plan, dict(pr=plan["pr"], merge=merge))
    emit("merged", "已合入，独立核实实际提交的主线 CI", merge=merge)
    report = ci.CIReport(plan["pr"], "main", merge_sha=merge)
    task = ci.task_source(plan["repository"], pr, report)
    previous = None
    while True:
        pending = ci.inspect_merge(plan["repository"], report, api, task)
        details = dict(merge=merge, run=[report.run.run_id, report.run.run_attempt])
        if not pending:
            if report.contains_merge is not True:
                raise ValueError("合并提交已脱离主线")
            if report.reasons:
                emit("main_failed", "主线 CI 未通过，暂停后续合并并核对原提交该轮检查", **details)
                return 1
            emit("main_passed", "主线 CI 已通过，另核实部署适用性和关单条件", **details)
            return 0
        if previous != report.run:
            emit("main_pending", "等待实际主线提交的 CI", **details)
            previous = report.run
        api.pause()
        report.query_count += 1
        report.reasons.clear()


def latest_run(api, plan, candidate, base, workflow, history):
    url = (f"{ci.ROOT}/actions/workflows/{Path(workflow).name}/runs?"
           f"event=merge_group&head_sha={candidate}&per_page=100")
    rows = ci.pages(url, "workflow_runs", api)
    require(all(ci.positive(row["id"]) and ci.positive(row["run_attempt"]) for row in rows),
            "队列运行编号无效")
    row = max(rows, key=lambda item: item["id"], default=None)
    if row:
        title = (f"Task CI merge_group {candidate} candidate" if workflow == task_ci.WORKFLOW
                 else f"Main queue {candidate}")
        require(sum(item["id"] == row["id"] for item in rows) == 1
                and row["path"] == workflow and row["event"] == "merge_group"
                and row["head_sha"] == candidate and row["display_title"] == title
                and re.fullmatch(rf"gh-readonly-queue/main/pr-{plan['pr']}(?:-[\w-]+)?", row["head_branch"])
                and matches_repositories(row, plan["repository"]), "非当前候选的队列检查")
        pulls = row["pull_requests"]
        require(pulls == [] or (isinstance(pulls, list) and len(pulls) == 1
                and pulls[0]["number"] == plan["pr"]
                and gate.matches_side(pulls[0]["head"], plan["branch"], plan["head"], row["head_repository"])
                and any(gate.matches_side(pulls[0]["base"], "main", tip, row["repository"])
                        for tip in (plan["base"], base))), "队列关联任务不符")
        ci.verified_outcome(row, "队列运行")
    history.observe((candidate, workflow), row)
    return row


def candidate_status(api, plan, pr, base, entry, history):
    candidate = entry["headCommit"]["oid"]
    require(ci.sha(candidate) and candidate not in (base, plan["head"]), "候选版本异常")
    details = dict(base=base, candidate=candidate, position=entry["position"])
    commit = api(f"{ci.ROOT}/git/commits/{candidate}")
    parents = [parent["sha"] for parent in commit["parents"]]
    require(commit["sha"] == candidate and len(parents) == 2 and ci.sha(parents[0])
            and parents[1] == plan["head"], "队列候选双亲不符")
    if parents[0] != base:
        return "rebuilding", "主线变化，等待队列重建候选", details

    def runs():
        return [latest_run(api, plan, candidate, base, path, history) for path in (task_ci.WORKFLOW, review.WORKFLOW)]

    task, source = runs()
    for key, row in (("task", task), ("source", source)):
        if row:
            details[key] = [row["id"], row["run_attempt"]]
    states = {ci.outcome(row) for row in (task, source)}
    failed = states - {"missing", "waiting", "in_progress", "success"}
    if not failed and states != {"success"}:
        return "candidate_running", "等待当前队列候选的任务 CI 和来源门禁", details
    if not failed:
        verify_candidate(api, plan, pr, base, candidate, task, source)

    # 失败和成功都只对当前候选的最新轮次有效。重建期间旧引用可能已被移除。
    current, tip = snapshot(plan, api)
    if current["merged"] or tip != base or queue_entry(plan, api)[0] != entry:
        return "rebuilding", "队列条目或主线变化，重新核对当前候选", details
    require(current["state"] == "open" and current["body"] == pr["body"]
            and current["base"]["sha"] in (plan["base"], base), "队列声明已变化")

    def version(row):
        if row:
            return row["id"], row["run_attempt"], row["status"], row["conclusion"], row["head_branch"]

    if any(version(new) != version(old) for new, old in zip(runs(), (task, source))):
        return "candidate_running", "运行或轮次变化，重新核实完整证据", details
    branch = (task or source)["head_branch"]
    ref = api(f"{ci.ROOT}/git/ref/heads/{branch}")
    require(ref["ref"] == "refs/heads/" + branch and ref["object"]["type"] == "commit"
            and ref["object"]["sha"] == candidate
            and all(row["head_branch"] == branch for row in (task, source) if row), "队列引用不符")
    if failed:
        return "candidate_failed", "候选检查未通过，核对队列任务与来源门禁，禁止重发", details
    return "candidate_passed", "候选验证通过，等待确认实际合入", details


def verify_candidate(api, plan, pr, base, candidate, task, source):
    def jobs(row):
        path = ci.attempt_path(row["id"], row["run_attempt"])
        return ci.pages(f"{ci.ROOT}/{path}/jobs?per_page=100", "jobs", api)

    identity = gate.Identity(plan["repository"], plan["pr"], plan["branch"], "main", plan["head"],
                             base, candidate, "task", "merge_group", task_ci.WORKFLOW, task["id"], task["run_attempt"])
    rows = jobs(task)
    evidence = gate.verify_attempt(identity, task_ci.candidate_jobs(), binding=task_ci.binding_from_jobs(rows),
                                   run=task, jobs=rows)
    require(evidence.state == "passed", "队列 CI 同轮证据不完整")
    declared, recorded = gate.queue_scope(pr, plan["repository"], base)
    require(recorded == plan["base"] and declared == gate.refs(pr["body"]), "验收范围或基线变化")
    gate.verify_scope(rows, gate.scope_marker(declared))
    require(task_ci.workflow_bytes(plan["repository"], candidate, api) == Path(task_ci.WORKFLOW).read_bytes(),
            "队列工作流与当前任务不符")
    source_identity = replace(identity, head_ref=source["head_branch"], head_sha=candidate)
    job = review.source_job_record(source_identity, (source["id"], source["run_attempt"]), jobs(source))
    review.verify_success(identity, job, pr)


def snapshot(plan, api):
    pr = api(ci.ROOT + f"/pulls/{plan['pr']}")
    base = ci.branch_tip("main", api)
    require(matches_plan(plan, plan["head"], pr, base) and pr["draft"] is False
            and type(pr["merged"]) is bool, "PR 声明或来源变化")
    return pr, base


def track(plan, repo, folder, minutes):
    api = ci.CIQuery(minutes)
    history = gate.RunHistory()
    previous = None
    try:
        while True:
            check_local(repo, plan, api)
            require(plan["repository"] == api(ci.ROOT)["full_name"] and ci.positive(plan["pr"])
                    and re.fullmatch(r"task/[1-9][0-9]*", plan["branch"]), "目标变化")
            pr, base = snapshot(plan, api)
            if pr["merged"]:
                return main_ci(plan, pr, base, folder, api)
            with exclusive(folder, "operations.lock"):
                intent = folder / "merge-pending"
                if intent.exists():
                    require(json.loads(intent.read_bytes()) == plan, "登记已变化")
            entry, events = queue_entry(plan, api)
            if entry is None:
                # 条目可能在两次查询之间随合入消失，再读一次实际 PR 与实时主线。
                pr, base = snapshot(plan, api)
                if pr["merged"]:
                    return main_ci(plan, pr, base, folder, api)
                if (events and events[-1]["__typename"] == "RemovedFromMergeQueueEvent"
                        and "prepared_at" in plan
                        and datetime.fromisoformat(events[-1]["createdAt"].replace("Z", "+00:00")).timestamp()
                        >= plan["prepared_at"]):
                    emit("dequeued", "已出队，核对移除原因与原请求，禁止自动重新入队")
                    return 1
                emit("entry_missing", "未找到队列条目且尚未确认合入，保留登记，用原计划只读续查")
                return 2
            require(pr["state"] == "open" and ci.positive(entry["position"]), "队列状态异常")
            if entry["headCommit"] is None:
                status = ("queued", "已入队，等待 GitHub 构建候选", dict(position=entry["position"], base=base))
            else:
                status = candidate_status(api, plan, pr, base, entry, history)
            if previous != status:
                emit(status[0], status[1], **status[2])
                previous = status
            if status[0] == "candidate_failed":
                return 1
            api.pause()
    except TimeoutError:
        emit("timeout", "等待超时，保留原计划，稍后只读续查，禁止重发")
        return 1
    except (NetworkError, ReadCommandError, RequestDenied):
        emit("query_error", "查询异常，核对网络、权限和限流后用原计划只读续查")
        return 2
    except READ_ERRORS + (AttributeError, OverflowError):
        emit("unverified", "证据不足，核对原计划、当前版本与完整轮次，禁止重发")
        return 2
