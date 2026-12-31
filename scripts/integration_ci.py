"""核对 integration/<batch> → reg 的组合清单；不签发或改写任务证据。"""

import json
import os
from pathlib import Path
import re
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_check import pages, positive, sha
from issue_check import read_api
from runner_evidence import unique_fields
from task_evidence import Identity, READ_ERRORS, verify_attempt


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def commit(value):
    return sha(value) and value != "0" * 40


def parse_manifest(body):
    """唯一的 integration 围栏：纯基线同步或按合并顺序排列的任务清单。"""
    reason = "组合清单缺失、重复或格式无效"
    require(isinstance(body, str), reason)
    body = body.replace("\r\n", "\n")
    blocks = re.findall(r"(?ms)^```integration[ \t]*\n(.*?)^```[ \t]*$", body)
    # 只解析标准围栏，但计数时也包含缩进、加长和波浪号围栏。
    markers = re.findall(r"(?:```|~~~)[ \t]*integration", body)
    require(len(blocks) == 1 and len(markers) == 1, reason)
    batch = json.loads(blocks[0], object_pairs_hook=unique_fields)
    require(isinstance(batch, dict) and commit(batch.get("main"))
            and isinstance(batch.get("purpose"), str) and batch["purpose"].strip(), reason)
    if "sync" in batch:
        require(set(batch) == {"main", "purpose", "sync"} and batch["sync"] is True, reason)
        return batch
    require(set(batch) in ({"main", "purpose", "tasks"}, {"main", "purpose", "tasks", "bootstrap"})
            and isinstance(batch["tasks"], list) and batch["tasks"]
            and ("bootstrap" not in batch or isinstance(batch["bootstrap"], bool)), reason)
    for task in batch["tasks"]:
        require(isinstance(task, dict) and set(task) == {"pr", "head", "run_id", "run_attempt"}
                and all(positive(task[k]) for k in ("pr", "run_id", "run_attempt"))
                and commit(task["head"]), reason)
    for field in ("pr", "head", "run_id"):
        require(len({t[field] for t in batch["tasks"]}) == len(batch["tasks"]), reason)
    return batch


def git(*args):
    try:
        return subprocess.check_output(["git", "--no-replace-objects", *args], text=True,
                                       stderr=subprocess.DEVNULL, timeout=30).strip()
    except (OSError, subprocess.SubprocessError):
        raise ValueError("无法核实提交历史或存在合并冲突") from None


def run_git_bytes(*args, accepted=(0,), with_status=False):
    try:
        result = subprocess.run([b"git", b"--no-replace-objects", *args],
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
    except (OSError, subprocess.SubprocessError):
        raise ValueError("无法核实提交历史或存在合并冲突") from None
    require(result.returncode in accepted, "无法核实提交历史或存在合并冲突")
    return (result.stdout, result.returncode) if with_status else result.stdout


def merged_tree(left, right):
    """返回 Git 合并的候选树及 Git 明确报告冲突的路径。"""
    output, status = run_git_bytes(b"merge-tree", b"--write-tree", b"--name-only", b"-z",
                                   left.encode("ascii"), right.encode("ascii"),
                                   accepted=(0, 1), with_status=True)
    fields = output.split(b"\0")
    require(fields and re.fullmatch(rb"[0-9a-f]{40,64}", fields[0]) is not None,
            "无法核实 Git 合并树")
    if status == 0:
        require(len(fields) == 1 or (len(fields) == 2 and not fields[1]), "无法核实 Git 合并树")
        return fields[0].decode("ascii"), set()
    try:
        end = fields.index(b"", 1)
    except ValueError:
        raise ValueError("无法核实 Git 冲突路径") from None
    conflicts = set(fields[1:end])
    require(conflicts and all(conflicts), "无法核实 Git 冲突路径")
    return fields[0].decode("ascii"), conflicts


def tree_blob(tree, path):
    """返回树中指定路径的 blob；目录、缺失项或非 blob 返回 None。"""
    entries = run_git_bytes(b"ls-tree", b"-z", tree.encode("ascii"), b"--", path)
    for entry in entries.split(b"\0"):
        if not entry:
            continue
        metadata, name = entry.split(b"\t", 1)
        mode, kind, oid = metadata.split(b" ", 2)
        if name == path and kind == b"blob":
            return run_git_bytes(b"cat-file", b"blob", oid)
    return None


def verify_history(main, reg, head, candidate, tasks, *, sync=False):
    """从 PR 合成提交倒推清单，并约束冲突解决只触及 Git 报告的冲突路径。"""
    def parents(oid):
        return git("show", "-s", "--format=%P", oid).split()

    def verify_tree(oid, left, right, *, allow_conflicts=True):
        expected, conflicts = merged_tree(left, right)
        actual = git("rev-parse", oid + "^{tree}")
        if not conflicts:
            require(actual == expected, "合并树与声明的输入不符")
            return
        require(allow_conflicts, "基线同步和 GitHub 合并候选必须无冲突")

        changed = set(run_git_bytes(b"diff", b"--no-ext-diff", b"--no-renames",
                                    b"--name-only", b"-z", expected.encode("ascii"),
                                    actual.encode("ascii")).split(b"\0"))
        changed.discard(b"")
        # Git's merge-tree provisional tree contains conflict markers for content
        # conflicts. A committed tree cannot carry unmerged index stages; still
        # reject a path that retains the provisional marker text. For modify/delete,
        # retaining the modified side is a valid resolution and cannot be told apart
        # from an un-staged worktree choice after it has been committed.
        require(all(any(path == conflict or path.startswith(conflict + b"/")
                        or conflict.startswith(path + b"/") for conflict in conflicts)
                    for path in changed), "冲突解决改动了未冲突路径")
        marker = re.compile(rb"(?m)^(?:<{7,}(?: |$)|\|{7,}(?: |$)|={7,}$|>{7,}(?: |$))")
        for path in conflicts:
            provisional = tree_blob(expected, path)
            resolved = tree_blob(actual, path)
            if provisional is not None and marker.search(provisional):
                require(resolved is None or not marker.search(resolved), "合并冲突尚未完整解决")

    require(all(commit(oid) for oid in (main, reg, head, candidate)), "提交格式无效")
    common = git("merge-base", main, reg)
    if sync:
        require(common != main and not tasks, "基线同步只允许引入缺少的 main")
        if head == main:
            require(common == reg, "分叉时必须先将当前 main 合入 reg 基线上的同步分支")
        else:
            require(parents(head) == [reg, main], "基线同步父提交不符")
            verify_tree(head, reg, main, allow_conflicts=False)
    else:
        require(common == main, "请先将 reg 更新至最新 main")
    require(parents(candidate) == [reg, head], "集成合并候选父提交不符")
    # GitHub 的 PR 候选是当前 reg 与集成分支头提交的精确合并。
    # reg 可以保留历史集成改动，因此候选树不要求等于集成分支本身。
    verify_tree(candidate, reg, head, allow_conflicts=False)
    if sync:
        return
    cursor = head
    # 冲突解决发生在 integration head 上时，它会先合入当前 reg，随后
    # GitHub 生成 [reg, head] 的 PR candidate。剥离这一层 reg merge 后，
    # 再按清单检查任务合并链，避免把 reg 当成一个未声明任务。
    head_parents = parents(head)
    if len(head_parents) == 2 and head_parents.count(reg) == 1:
        chain = head_parents[1] if head_parents[0] == reg else head_parents[0]
        verify_tree(head, chain, reg)
        cursor = chain
    for index in reversed(range(len(tasks))):
        task = tasks[index]["head"]
        require(commit(task) and task != main and git("merge-base", main, task) == main,
                "任务未基于当前 main")
        if index == 0 and cursor == task:
            return  # 首项可以快进
        pair = parents(cursor)
        require(len(pair) == 2 and pair[1] == task, "组合历史与任务顺序不符")
        verify_tree(cursor, *pair)
        cursor = pair[0]
    require(cursor == main, "组合并非从当前 main 开始")


def bootstrap_head_matches(head, reg, task_head):
    """允许候选策略直接承载任务，或在 head 中合入 reg 后解决冲突。"""
    if head == task_head:
        return True
    try:
        parents = git("show", "-s", "--format=%P", head).split()
    except ValueError:
        return False
    return len(parents) == 2 and set(parents) == {reg, task_head}


def check_pr(pr, repository, number, target, base, head):
    require(positive(pr["number"]) and pr["number"] == number and pr["state"] == "open"
            and pr["merged"] is False and pr["mergeable"] is True
            and pr["head"]["repo"]["full_name"] == pr["base"]["repo"]["full_name"] == repository
            and pr["base"]["ref"] == target and pr["base"]["sha"] == base and pr["head"]["sha"] == head
            and commit(pr["merge_commit_sha"]), "PR 来源、状态、基线或版本不符")


def check_task(repository, main, task, policy, get, *, bootstrap=False):
    root = f"repos/{repository}"
    number, head = task["pr"], task["head"]
    pr = get(f"{root}/pulls/{number}")
    check_pr(pr, repository, number, "main", main, head)
    ref = pr["head"]["ref"]
    require(re.fullmatch(r"task/[1-9][0-9]*", ref), "任务来源不符")
    expected = Identity(repository, number, ref, "main", head, main, pr["merge_commit_sha"],
                        "task", "pull_request", policy.WORKFLOW, task["run_id"], task["run_attempt"])
    # 只接受当前轮次；历史成功不能覆盖重跑中或已失败的新轮次。
    path = f"{root}/actions/runs/{expected.run_id}"
    run = get(path)
    jobs = pages(f"{path}/attempts/{expected.run_attempt}/jobs?per_page=100", "jobs", get)
    result = verify_attempt(expected, policy.REQUIRED_JOBS, binding=policy.binding_from_jobs(jobs),
                            run=run, jobs=jobs)
    require(result.state == "passed", f"任务 PR #{number} 的独立证据未通过")
    for path in (policy.WORKFLOW, "scripts/task_ci.py"):
        trusted = git("ls-tree", main, "--", path)
        candidate = git("ls-tree", head, "--", path)
        if bootstrap:
            require(not trusted and candidate, "引导集成任务必须新增任务验收策略")
        else:
            require(trusted and trusted == candidate, "任务工作流或身份来源与可信版本不同")


def verify(event, candidate, *, repository, policy, get=read_api):
    """只接受当前开放的集成候选；返回实跑组合风险选测所需的 main 基线。"""
    require(event["repository"]["full_name"] == repository and positive(event["number"])
            and git("rev-parse", "HEAD") == candidate, "集成事件或检出版本不符")
    root = f"repos/{repository}"
    original = event["pull_request"]
    pr = get(f"{root}/pulls/{event['number']}")
    head, reg = original["head"]["sha"], original["base"]["sha"]
    check_pr(pr, repository, event["number"], "reg", reg, head)
    branch = pr["head"]["ref"]
    require(re.fullmatch(r"integration/[A-Za-z0-9_-][A-Za-z0-9_.-]*", branch)
            and ".." not in branch and not branch.endswith((".", ".lock"))
            and original["head"]["ref"] == branch and original["base"]["ref"] == "reg"
            and original["head"]["repo"]["full_name"] == original["base"]["repo"]["full_name"] == repository
            and original["number"] == event["number"] and pr["merge_commit_sha"] == candidate
            and original["body"] == pr["body"], "集成 PR 已变化或不符合来源要求")
    batch = parse_manifest(pr["body"])
    main = batch["main"]
    tasks = batch.get("tasks", [])
    sync = batch.get("sync", False)
    if sync:
        require(os.environ.get("RELAYGAUGE_POLICY_SOURCE") == "main", "基线同步必须显式使用 main 策略")
        require(original.get("merge_commit_sha") in (None, candidate), "同步事件与当前合并候选不符")
    verify_history(main, reg, head, candidate, tasks, sync=sync)
    bootstrap = batch.get("bootstrap", False)
    if bootstrap:
        require(os.environ.get("RELAYGAUGE_POLICY_SOURCE") == "candidate-bootstrap"
                and len(tasks) == 1 and bootstrap_head_matches(head, reg, tasks[0]["head"]),
                "引导集成清单必须由候选策略单任务启动")
    for task in tasks:
        check_task(repository, main, task, policy, get, bootstrap=bootstrap)
    for name, oid in (("reg", reg), ("main", main)):
        tip = get(f"{root}/branches/{name}")
        require(tip["name"] == name and tip["commit"]["sha"] == oid, "分支已变化，请重建组合")
    return main


def main():
    import task_ci
    from test_manifest import race_scope, traffic_scope

    env = os.environ
    event = json.loads(Path(env["GITHUB_EVENT_PATH"]).read_bytes(), object_pairs_hook=unique_fields)
    require(env["GITHUB_EVENT_NAME"] == "pull_request" and env["GITHUB_REF"] == f"refs/pull/{event['number']}/merge",
            "非集成 PR 合并事件")
    policy_root = env.get("RELAYGAUGE_POLICY_ROOT")
    require(isinstance(policy_root, str) and policy_root, "可信集成验收策略目录未指定")
    trusted = git("-C", policy_root, "rev-parse", "HEAD")
    require(parse_manifest(event["pull_request"]["body"])["main"] == trusted, "可信策略基线不符")
    base = verify(event, env["GITHUB_SHA"], repository=env["GITHUB_REPOSITORY"], policy=task_ci)
    print(f"main={base}")
    print(f"race={race_scope(base)}")
    print(f"traffic={traffic_scope(base)}")
    print(f"attempt={int(env['GITHUB_RUN_ATTEMPT'])}")


if __name__ == "__main__":
    try:
        main()
    except READ_ERRORS + (ImportError, AttributeError, RecursionError):
        sys.exit("无法核实集成清单、候选历史或独立任务证据；请核对基线和任务轮次。")
