"""为新的 main 任务创建独占工作树，在交付复核后收尾。"""

import argparse
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import reg_push
import resource_capacity
import resource_cleanup
import resource_inventory
import resource_worktrees as trees


MAIN = trees.MAIN


def _origin(repo):
    return reg_push.repository(trees._git(repo, "config", "--get", "remote.origin.url").decode().strip())


def _fetch(repo):
    # 只更新远端跟踪引用，不切换当前分支，不改写并行任务的 FETCH_HEAD。
    try:
        trees._git(repo, "symbolic-ref", "-q", "--no-recurse", MAIN)
    except subprocess.CalledProcessError as error:
        if error.returncode != 1:
            raise
    else:
        raise ValueError
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_") or k == "GIT_ALLOW_PROTOCOL"}
    subprocess.run(["git", "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules",
                    "--refmap=", "--no-write-fetch-head", "--no-auto-maintenance", "origin", "refs/heads/main:" + MAIN],
                   cwd=repo, env=env, check=True, capture_output=True, timeout=60)
    return trees._git(repo, "show-ref", "--verify", "--hash", MAIN).strip().decode()


def _location(common, number, create=False):
    parent = Path.home() / ".relay-gauge-tasks"
    if create:
        parent.mkdir(mode=0o700, exist_ok=True)
    if stat.S_IMODE(trees._owned(parent, directory=True).st_mode) != 0o700:
        raise ValueError
    return parent / f"{trees._id(common)[:16]}-{number}"


def start(repo, number):
    common = trees._common(repo)
    origin = _origin(repo)
    root = _location(common, number, create=True)
    branch = f"task/{number}"
    if os.path.lexists(root) or trees._git(repo, "branch", "--list", branch):
        if root.is_dir() and not root.is_symlink():
            admin = trees._admin(common, root)
            if not os.path.lexists(admin / trees.TASK_MARKER):
                raise RuntimeError("工作树登记未完成，请保留现场并核对 Git 记录")
        raise RuntimeError("任务目录或分支已存在，请核对原工作树后继续")
    capacity = resource_capacity.probe(heavy=True, paths=dict(workspace=root.parent, python_cache=common))
    if not capacity["ok"]:
        raise RuntimeError(capacity["reason"])
    head = _fetch(repo)
    # 独占创建，失败时保留现场，不把已存在的空目录登记为本轮资产。
    root.mkdir(mode=0o700)
    trees._git(repo, "worktree", "add", "--no-track", "-b", branch, root, head)
    admin = trees._admin(common, root)
    marker = admin / trees.TASK_MARKER
    with os.fdopen(os.open(marker, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as stream:
        stream.write(trees.task_binding(resource_inventory.worktree_id(root), admin, branch, origin))
    return root


def _audit(repo, parent, pr):
    result = subprocess.run([sys.executable, "-I", "-B", "scripts/delivery_check.py", parent, pr,
                             "--phase", "after", "--branch", "main", "--json"],
                            cwd=repo, capture_output=True, check=True, timeout=300)
    report = json.loads(result.stdout)
    if (not isinstance(report, dict) or report.get("decision") != "accepted_closed"
            or report.get("result") != "passed" or report.get("phase") != "after"
            or not isinstance(report.get("task"), dict)):
        raise ValueError
    return report["task"]


def finish(repo, number, pr, parent):
    try:
        task = _audit(repo, parent, pr)
    except (OSError, ValueError, subprocess.SubprocessError):
        raise RuntimeError("关单后联合检查未通过或缺少任务证据，已保留资源。可单独复核："
                           f"python3 -I -B scripts/delivery_check.py {parent} {pr} --phase after --branch main") from None
    branch = f"task/{number}"
    origin = _origin(repo)
    if (type(task.get("parent")) is not int or type(task.get("pr")) is not int
            or task["parent"] != int(parent) or task["pr"] != int(pr) or task.get("branch") != branch
            or str(task.get("repository")).lower() != origin
            or not all(isinstance(task.get(k), str) and re.fullmatch("[0-9a-f]{40}", task[k])
                       for k in ("merge", "head"))):
        raise RuntimeError("交付证据与仓库、任务或 PR 不匹配，已保留资源。")
    common = trees._common(repo)
    root = _location(common, number)
    try:
        root.lstat()
    except FileNotFoundError:
        # gitdir 丢失时 Git 会跳过残缺登记。无法一一对应时不能报告已清空。
        records = list(trees._records(repo))
        try:
            entries = os.listdir(common / "worktrees")
        except FileNotFoundError:
            entries = []
        if len(entries) != len(records) - 1 or any(
                Path(r["worktree"]) == root or r.get("branch") == "refs/heads/" + branch
                for r in records):
            return dict(status="retained", reason="registration_remaining")
        return dict(status="absent", reason="no_task_directory")
    _fetch(repo)
    delivery = trees.TaskDelivery(root, branch, origin, task["head"], task["merge"])
    rows = trees.preview(repo, delivery)
    if len(rows) != 1:
        return dict(status="retained", reason="unregistered")
    item = rows[0]
    retained = dict(status="retained", reason=item["reason"])
    # 仅在任务身份和合入证据都已核对时收尾。进程不可见时仍可按独立租约回收临时缓存。
    if item["status"] != "eligible" and item["reason"] != "usage_unverified":
        return retained
    if resource_inventory.worktree_id(root) != item["task_id"]:
        return dict(status="retained", reason="task_changed")
    items = resource_inventory.task_items(repo, item["task_id"])
    if items is None:
        return dict(status="retained", reason="inventory_unverified")
    runs = resource_cleanup.cleanup(repo, items)
    if any(row["status"] in ("partial", "failed") for row in runs):
        return dict(status="failed", reason="cleanup_incomplete", runs=runs)
    if any(row["status"] != "removed" for row in runs):
        return dict(status="retained", reason="runs_retained", runs=runs)
    if item["status"] == "eligible":
        retained = trees.cleanup(repo, delivery, rows)[0]
    return dict(retained, runs=runs)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("start").add_argument("issue")
    end = commands.add_parser("finish", allow_abbrev=False)
    end.add_argument("issue")
    end.add_argument("pr")
    end.add_argument("--parent")
    args = parser.parse_args()
    if (os.environ.get("GITHUB_ACTIONS") == "true" or any(
            not re.fullmatch(r"[1-9][0-9]{0,15}", value)
            for key, value in vars(args).items() if key != "command" and value is not None)):
        parser.error("仅供本机使用，请指定有效的工单编号")
    if args.command == "finish":
        result = finish(Path.cwd(), args.issue, args.pr, args.parent or args.issue)
        print(json.dumps(dict(delivery="accepted_closed", worktree=result), ensure_ascii=False))
        return int(result["status"] == "failed")
    print(start(Path.cwd(), args.issue))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except RuntimeError as error:
        sys.exit(str(error))
    except (ValueError, OSError, subprocess.SubprocessError):
        sys.exit("无法核实任务，请检查 origin、工作树登记、权限与可用空间。")
