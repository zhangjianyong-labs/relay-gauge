"""为新的 main 任务创建独占工作树，在交付复核后收尾。"""

import argparse
from contextlib import ExitStack
from dataclasses import replace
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
import security_hooks


MAIN = trees.MAIN
LOCAL_ERRORS = (ValueError, TypeError, KeyError, OSError, RuntimeError, subprocess.SubprocessError)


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


def _hook_mode(repo):
    config = security_hooks.inspect_config(repo)
    if config.state == "not-installed":
        print("协调树未配置安全钩子，仅创建开发工作树。提交前请核对 docs/deployment.md。", file=sys.stderr)
        return None
    if (repo != security_hooks.ROOT or Path.cwd() != repo or config.owner != "managed"
            or config.state != "active"):
        raise RuntimeError("请先按 docs/deployment.md 核对协调树的安全钩子配置。")
    diagnosis = security_hooks.diagnose()
    if diagnosis.config != config or not diagnosis.healthy:
        raise RuntimeError("无法核实协调树的标准钩子及规则，请先核对 docs/deployment.md。")
    return config.mode


def _attach_hooks(repo, root, mode):
    import repair_security_hooks as hooks

    admin = trees._admin(trees._common(repo), root)
    settings = admin / "relaygauge-security.config"
    with ExitStack() as stack:
        verify, check, apply = trees._hook_update(repo, settings, stack, installing=True)
        if security_hooks.inspect_config(root).state != "not-installed":
            raise ValueError
        verify()
        data = trees._settings_bytes(mode)
        info = hooks.publish(settings, data, 0o600)
        if not hooks.unchanged(settings, info, data):
            raise ValueError
        check()
        apply()
    if trees._task_settings(root, admin) != settings:
        raise ValueError


def _install_hooks(repo, root, mode):
    # 仅在安装器和检查入口与可信协调树一致时，按标准格式配置并运行检查。
    for name in ("scripts/install-security-hooks.sh", "scripts/reg_push.py", "scripts/check-sensitive.sh", "scripts/check_sensitive.py",
                 "scripts/security_hooks.py", "scripts/commit_preflight.py", ".gitleaks.toml",
                 "scripts/reviewed-lines.json", *(".githooks/" + hook for hook in security_hooks.HOOKS)):
        source, target = repo / name, root / name
        if trees._owned(source).st_size != trees._owned(target).st_size or source.read_bytes() != target.read_bytes():
            raise ValueError
    if security_hooks.inspect_config(repo) != security_hooks.Configuration("managed", "active", mode):
        raise ValueError
    _attach_hooks(repo, root, mode)
    subprocess.run(["./scripts/check-sensitive.sh", "working"], cwd=root, capture_output=True, check=True, timeout=120)
    subprocess.run([sys.executable, "-I", "-B", "scripts/commit_preflight.py"],
                   cwd=root, capture_output=True, check=True, timeout=45)
    if security_hooks.inspect_config(root).mode != mode:
        raise ValueError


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
    mode = _hook_mode(repo)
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
    if mode:
        try:
            _install_hooks(repo, root, mode)
        except (ValueError, OSError, subprocess.SubprocessError):
            raise RuntimeError("任务树已登记并保留，安全钩子未确认。用 git worktree list 核对并按 docs/deployment.md 诊断。") from None
    recheck_returns(repo, number)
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


def _expected_return(admin, delivery, number, parent, pr, item=None):
    root = delivery.root
    binding = trees.task_binding(resource_inventory.worktree_id(root), admin, delivery.branch, delivery.origin)
    marker = admin / trees.TASK_MARKER
    info = trees._owned(marker)
    if (info.st_size != len(binding) or stat.S_IMODE(info.st_mode) != 0o600
            or marker.read_bytes() != binding.encode()):
        raise ValueError
    ref = "refs/heads/" + delivery.branch
    resource = trees.resource_id(root, admin, delivery.head, ref)
    if item is not None and resource != item["resource_id"]:
        raise ValueError
    return json.dumps(dict(number=number, parent=parent, pr=pr, binding=binding, resource=resource,
                           head=delivery.head, merge=delivery.merge), sort_keys=True)


def valid_return(repo, root, number, parent, pr, head, merge):
    """只核对当前受管工作树的交还记录，交付证据与闲置情况须另行复核。"""
    try:
        if (not all(re.fullmatch("[1-9][0-9]{0,15}", n) for n in (number, parent, pr))
                or not all(re.fullmatch("[0-9a-f]{40}", oid) for oid in (head, merge))):
            return False
        common = trees._common(repo)
        if root != _location(common, number):
            return False
        admin = trees._admin(common, root)
        delivery = trees.TaskDelivery(root, f"task/{number}", _origin(repo), head, merge)
        return (trees._git(root, "symbolic-ref", "--no-recurse", "HEAD") == f"refs/heads/task/{number}\n".encode()
                and trees._git(root, "rev-parse", "--verify", "HEAD") == head.encode() + b"\n"
                and trees.return_record(admin) == _expected_return(admin, delivery, number, parent, pr))
    except LOCAL_ERRORS:
        return False


def recheck_returns(repo, exclude):
    # 仅使用本仓库的受管登记。每次最多移除一棵，避免拖慢新的开工。
    try:
        common = trees._common(repo)
        admins = common / "worktrees"
        trees._owned(admins, directory=True)
        entries = sorted(admins.iterdir())
    except (OSError, ValueError, subprocess.SubprocessError):
        return
    for admin in entries:
        if not os.path.lexists(admin / trees.RETURN_MARKER):
            continue
        try:
            trees._owned(admin, directory=True)
            record = trees.return_record(admin)
            details = json.loads(record)
            number, pr, parent = (details[key] for key in ("number", "pr", "parent"))
            if number == exclude:
                continue
            if not all(isinstance(n, str) and re.fullmatch("[1-9][0-9]{0,15}", n) for n in (number, pr, parent)):
                raise ValueError
            root = _location(common, number)
            if (trees._admin(common, root) != admin
                    or not valid_return(repo, root, number, parent, pr, details["head"], details["merge"])):
                raise ValueError
            if os.path.lexists(root / ".relay-gauge-keep") or os.path.lexists(admin / "locked"):
                print("已交还任务", number, "标记保留", file=sys.stderr)
                continue
            if trees._usage(root, admin) != "idle":
                print("已交还任务", number, "仍有占用或无法核实，保留", file=sys.stderr)
                continue
            result = finish(repo, number, pr, parent, returned=record)
            print("已交还任务复查", number, result["status"], result["reason"], file=sys.stderr)
            if result["status"] != "retained":
                break
        except LOCAL_ERRORS:
            print("已交还任务无法复核，保留原资源。", file=sys.stderr)


def finish(repo, number, pr, parent, *, returned=None):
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
    try:
        return _finish_local(repo, number, pr, parent, task, branch, origin, returned)
    except LOCAL_ERRORS:
        return dict(status="failed", reason="cleanup_unverified")


def _finish_local(repo, number, pr, parent, task, branch, origin, returned):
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
        # Git 在管理目录名冲突时可能追加数字。只报告缺失的同名前缀配置，不自动改写。
        prefix = common / "worktrees" / root.name
        for entry in trees._git(repo, "config", "--local", "-z", "--list").split(b"\0"):
            key, _, value = os.fsdecode(entry).partition("\n")
            if not key.startswith("includeif.") or not value.endswith("/relaygauge-security.config"):
                continue
            admin = Path(value).parent
            if (re.fullmatch(re.escape(str(prefix)) + r"[0-9]*", str(admin))
                    and not os.path.lexists(admin)):
                return dict(status="failed", reason="hook_reference_remaining")
        return dict(status="absent", reason="no_task_directory")
    try:
        _fetch(repo)
    except LOCAL_ERRORS:
        return dict(status="failed", reason="fetch_failed")
    admin = trees._admin(common, root)
    marker = admin / trees.TASK_MARKER
    receipt = admin / trees.RETURN_MARKER
    if returned is not None and not os.path.lexists(marker):
        return dict(status="retained", reason="unregistered")
    delivery = trees.TaskDelivery(root, branch, origin, task["head"], task["merge"])
    if returned is not None or os.path.lexists(receipt):
        try:
            expected = _expected_return(admin, delivery, number, parent, pr)
            if (returned is not None and returned != expected) or trees.return_record(admin) != expected:
                raise ValueError
        except LOCAL_ERRORS:
            return dict(status="retained", reason="return_changed")
        delivery = replace(delivery, returned=expected)
    rows = trees.preview(repo, delivery)
    if len(rows) != 1:
        return dict(status="retained", reason="unregistered")
    item = rows[0]
    retained = dict(status="retained", reason=item["reason"])
    if returned is not None and item["status"] != "eligible":
        return retained
    if item["reason"] in ("active", "usage_unverified") and not delivery.returned:
        try:
            expected = _expected_return(admin, delivery, number, parent, pr, item)
        except LOCAL_ERRORS:
            return dict(status="retained", reason="task_changed")
        try:
            from repair_security_hooks import publish
            publish(receipt, expected.encode(), 0o600)
            if trees.return_record(admin) != expected:
                raise ValueError
        except LOCAL_ERRORS:
            return dict(status="failed", reason="return_unconfirmed")
        delivery = replace(delivery, returned=expected)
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
    if item["reason"] == "usage_unverified":
        # 进程退出或权限变化可能只是瞬时现象。清理独占租约后，用原身份完整复查一次。
        rows = trees.preview(repo, delivery)
        if len(rows) != 1 or rows[0]["resource_id"] != item["resource_id"]:
            return dict(status="retained", reason="task_changed", runs=runs)
        item = rows[0]
        retained["reason"] = item["reason"]
        if "usage_detail" in item:
            retained["usage_detail"] = item["usage_detail"]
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
        if result["status"] != "failed":
            recheck_returns(Path.cwd(), args.issue)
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
