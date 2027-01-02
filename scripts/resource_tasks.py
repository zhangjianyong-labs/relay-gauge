"""检查已有工作树、建立任务分支并复核交付证据。"""

import argparse
from contextlib import ExitStack
import fcntl
import json
import os
from pathlib import Path
import re
import select
import stat
import subprocess
import sys

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import reg_push
import repair_security_hooks as hooks
import resource_inventory
import resource_worktrees as trees
import security_hooks


MAIN = trees.MAIN
LOCAL_ERRORS = (ValueError, TypeError, KeyError, OSError, RuntimeError, subprocess.SubprocessError)


HOOK_FILES = (
    "scripts/install-security-hooks.sh", "scripts/reg_push.py", "scripts/check-sensitive.sh",
    "scripts/check_sensitive.py", "scripts/security_hooks.py", "scripts/commit_preflight.py",
    ".gitleaks.toml", "scripts/reviewed-lines.json", *(".githooks/" + hook for hook in security_hooks.HOOKS),
)
UPGRADE = ".github/task-ci-upgrade.json"
# 交付脚本通过 run_tests 和 runner_evidence 加载的本机模块，包括按验证路径延迟导入的组件。
EVIDENCE_FILES = tuple(f"scripts/{name}.py" for name in (
    "run_tests", "test_manifest", "runner_evidence", "runner_docs", "runner_preflight", "runner_frontend",
    "runner_node", "runner_legacy", "runner_coordination", "check_mysql_faults", "exec_test_mysql", "mysql_repeat",
    "check_db_traffic", "db_traffic", "db_traffic_pools", "db_traffic_reads", "resource_dependencies",
    "resource_go", "resource_go_baseline", "resource_manager", "resource_admission", "resource_legacy",
    "resource_capacity", "resource_inventory", "resource_cleanup",
    "ci_delivery", "ci_evidence", "ci_go", "ci_quick", "run_python_suite",
))
COORDINATOR_STEPS = {
    "安全钩子与提交预检": HOOK_FILES,
    "任务分支与安全预检": ("scripts/test.sh", "scripts/resource_tasks.py", "scripts/resource_worktrees.py",
                             "scripts/resource_inventory.py", "scripts/repair_security_hooks.py"),
    "交付复核": ("scripts/delivery_check.py", "scripts/issue_check.py", "scripts/delivery_stats.py",
                 "scripts/delivery_graph.py", "scripts/delivery_review.py", "scripts/task_evidence.py", "scripts/task_ci.py"),
    "批量交付": ("scripts/resource_worktrees.py", "scripts/delivery_batch.py", "scripts/delivery_decisions.py", "scripts/delivery_history.py",
                 *EVIDENCE_FILES),
    "任务 PR 与队列跟踪": (*EVIDENCE_FILES, "scripts/resource_worktrees.py",
                           "scripts/check_task_pr.py", "scripts/check_pr_body.py", "scripts/main_release_gate.py",
                           "scripts/delivery_session.py", "scripts/delivery_queue.py", "scripts/delivery_retry.py"),
    "任务 CI 与来源门禁": (".github/workflows/task-ci.yml", ".github/workflows/main-source-branch.yml", UPGRADE),
}


def _matches_component(root, name, expected):
    path = root / name
    if name == UPGRADE and name not in expected:
        try:
            path.lstat()
        except FileNotFoundError:
            return True
        return False
    info = trees._owned(path)
    mode, kind, oid = expected[name]
    return (kind == b"blob" and mode in (b"100644", b"100755")
            and bool(info.st_mode & stat.S_IXUSR) == (mode == b"100755")
            and (mode != b"100755" or os.access(path, os.X_OK))
            and trees._saved(path, info, oid))


def _check_environment():
    if any(key in os.environ for key in ("GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_CONFIG",
                                         "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_INDEX_FILE",
                                         "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES")):
        raise ValueError


def _components(repo, base, files):
    expected = {}
    for entry in trees._git(repo, "ls-tree", "-rz", base, "--", *files).split(b"\0"):
        if entry:
            metadata, name = entry.split(b"\t", 1)
            expected[os.fsdecode(name)] = metadata.split()
    return expected


def check_coordinator(repo, candidate):
    """按本机已核实的主线快照逐项比对，不从候选树加载模块或调用命令。"""
    _check_environment()
    common = trees._common(repo)
    if candidate != common.parent or common.name != ".git":
        trees._admin(common, candidate)
    if (trees._common(candidate) != common or _origin(candidate) != _origin(repo)
            or not any(record["worktree"] == str(candidate) for record in trees._records(repo))):
        raise ValueError
    _check_main_ref(repo)
    base = trees._git(repo, "show-ref", "--verify", "--hash", MAIN).strip().decode()
    files = sorted({name for names in COORDINATOR_STEPS.values() for name in names})
    expected = _components(repo, base, files)
    issues = {}
    for root in dict.fromkeys((candidate, repo)):
        prefix = "" if root == candidate else "检查入口 "
        mismatches = set()
        for name in files:
            try:
                if _matches_component(root, name, expected):
                    continue
            except LOCAL_ERRORS:
                pass
            mismatches.add(name)
        for step, names in COORDINATOR_STEPS.items():
            if mismatches.intersection(names):
                issues[prefix + step] = sorted(mismatches.intersection(names))
    # 仅在可信入口运行标准诊断。候选的钩子、扫描器和规则须与该入口一致。
    config = security_hooks.inspect_config(candidate)
    diagnosis = security_hooks.diagnose()
    if not diagnosis.healthy:
        issues["检查入口安全钩子"] = ["请核对 docs/deployment.md 中的独立预检"]
    if config.owner != "managed" or config.state != "active":
        issues["候选树安全钩子"] = [config.state]
    elif config.mode != diagnosis.config.mode:
        issues["安全模式"] = ["与可信入口不一致，禁止降级"]
    _check_main_ref(repo)
    if trees._git(repo, "show-ref", "--verify", "--hash", MAIN).strip().decode() != base:
        raise ValueError
    return dict(status="incompatible" if issues else "compatible", baseline=base, mode=config.mode, issues=issues,
                next_step="保留原树和配置，核实检查入口与主线快照，另选匹配的可信协调树复查。" if issues else
                          "核对协调树来源和安全模式，提交前仍须独立预检。")


def _origin(repo):
    return reg_push.repository(trees._git(repo, "config", "--get", "remote.origin.url").decode().strip())


def _external_binding(root, admin, branch):
    binding = trees.task_binding(resource_inventory.worktree_id(root), admin, branch, _origin(root))
    return json.dumps(dict(branch=branch, binding=binding)).encode()


def _external(root, admin):
    marker = admin / trees.EXTERNAL_MARKER
    if not os.path.lexists(marker):
        return None
    info = trees._owned(marker)
    if info.st_size > 256 or stat.S_IMODE(info.st_mode) != 0o600:
        raise ValueError
    data = marker.read_bytes()
    branch = json.loads(data)["branch"]
    if not re.fullmatch(r"refs/heads/task/[1-9][0-9]{0,15}", branch) or data != _external_binding(root, admin, branch):
        raise ValueError
    return branch


def _occupied(root, common, records, number):
    ref = f"refs/heads/task/{number}"
    if (any(r.get("branch") == ref for r in records)
            or trees._git(root, "for-each-ref", "--format=%(refname)", ref, f"refs/remotes/origin/task/{number}")):
        return True
    try:
        location = _legacy_location(common, number)
    except FileNotFoundError:
        return False
    return os.path.lexists(location) or any(r["worktree"] == str(location) for r in records)


def inspect_tree(root, number=None, *, index_locked=False):
    """只按本地快照判断下一步。内容归属由执行者逐项核对。"""
    _check_environment()
    common = trees._common(root)
    records = list(trees._records(root))
    record, = (r for r in records if r["worktree"] == str(root))
    branch = record.get("branch")
    ref = f"refs/heads/task/{number}" if number else None
    primary = record == records[0]
    existing = number and (primary or branch != ref) and _occupied(root, common, records, number)
    if primary:
        return dict(status="existing_task" if existing else "primary")
    admin = trees._admin(common, root)
    config = security_hooks.inspect_config(root)
    external = _external(root, admin)
    ownership = "external" if external else "unregistered"
    if os.path.lexists(admin / trees.TASK_MARKER):
        if ownership == "external":
            raise ValueError
        ownership = "managed"
    report = dict(hooks=config.state, mode=config.mode, head=record["HEAD"], ownership=ownership)
    busy = ("HEAD.lock", "MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply",
            "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_START", "sequencer", trees.RETURN_MARKER)
    if not index_locked:
        busy += ("index.lock",)
    if "locked" in record or any(os.path.lexists(admin / name) for name in busy):
        return dict(report, status="busy")
    if existing:
        return dict(report, status="existing_task")
    if external and (branch or ref) != external:
        return dict(report, status="reserved")
    if branch:
        status = "resume" if branch == ref or not number and branch.startswith("refs/heads/task/") else "other_branch"
        return dict(report, status=status)
    if ("detached" not in record or (Path.home() / ".relay-gauge-tasks") in root.parents
            or os.path.lexists(admin / trees.TASK_MARKER)
            or os.path.lexists(admin / trees._RELEASE)):
        return dict(report, status="reserved")
    _check_main_ref(root)
    if trees._git(root, "rev-parse", "--verify", MAIN).strip().decode() != record["HEAD"]:
        return dict(report, status="stale")
    if config.state not in ("not-installed", "active"):
        return dict(report, status="hook_conflict")
    changes, files = trees.change_snapshot(root, record["HEAD"])
    binding = trees.task_binding(resource_inventory.worktree_id(root), admin, ref, _origin(root))
    return dict(report, status="review_changes" if any(changes.values()) else "ready",
                changes=changes, digest=trees._id(binding, record["HEAD"], files))


def _check_main_ref(repo):
    try:
        trees._git(repo, "symbolic-ref", "-q", "--no-recurse", MAIN)
    except subprocess.CalledProcessError as error:
        if error.returncode != 1:
            raise
    else:
        raise ValueError


def _remote_environment():
    return {k: v for k, v in os.environ.items() if not k.startswith("GIT_") or k == "GIT_ALLOW_PROTOCOL"}


def _legacy_location(common, number):
    # 只读识别旧任务目录，避免为未完成登记的历史任务另建同名分支。
    parent = Path.home() / ".relay-gauge-tasks"
    if stat.S_IMODE(trees._owned(parent, directory=True).st_mode) != 0o700:
        raise ValueError
    return parent / f"{trees._id(common)[:16]}-{number}"


def _attach_hooks(repo, root, mode, *, guard=None):
    admin = trees._admin(trees._common(repo), root)
    settings = admin / "relaygauge-security.config"
    with ExitStack() as stack:
        verify, apply = trees._hook_update(repo, settings, stack)
        if security_hooks.inspect_config(root).state != "not-installed":
            raise ValueError
        verify()
        data = trees._settings_bytes(mode)
        if guard:
            guard()
        info = hooks.publish(settings, data, 0o600)
        try:
            if guard:
                guard()
            if not hooks.unchanged(settings, info, data):
                raise ValueError
            apply()
        except Exception:
            # 只有共享配置仍可核实且文件仍归本次创建时才撤销。
            try:
                verify()
                if trees._admin(trees._common(repo), root) == admin and hooks.unchanged(settings, info, data):
                    settings.unlink()
            except (OSError, ValueError):
                pass
            raise
    if trees._task_settings(root, admin) != settings:
        raise ValueError


def _install_hooks(repo, root, mode):
    # 仅在安装器和检查入口与可信协调树一致时，按标准格式配置并运行检查。
    for name in HOOK_FILES:
        source, target = repo / name, root / name
        if trees._owned(source).st_size != trees._owned(target).st_size or source.read_bytes() != target.read_bytes():
            raise ValueError
    if security_hooks.inspect_config(repo) != security_hooks.Configuration("managed", "active", mode):
        raise ValueError
    _attach_hooks(repo, root, mode)
    _verify_hooks(root, mode)


def _verify_hooks(root, mode):
    subprocess.run(["./scripts/check-sensitive.sh", "working"], cwd=root, capture_output=True, check=True, timeout=120)
    subprocess.run([sys.executable, "-I", "-B", "scripts/commit_preflight.py"],
                   cwd=root, capture_output=True, check=True, timeout=45)
    if security_hooks.inspect_config(root) != security_hooks.Configuration("managed", "active", mode):
        raise ValueError


class AdoptionBlocked(Exception):
    """可直接展示的接管诊断，不含本机路径或外部命令输出。"""


def _check_remote(repo, ref, head):
    result = subprocess.run(["git", "ls-remote", "--refs", "origin", "refs/heads/main", ref],
                            cwd=repo, env=_remote_environment(), check=True, capture_output=True, timeout=60)
    if result.stdout != f"{head}\trefs/heads/main\n".encode():
        raise AdoptionBlocked("远端主线不匹配或任务分支已存在，请核对原任务和主线。")


def _attach_branch(root, admin, ref, head, *, preview=False):
    # 只更新引用。Git 检查旧 OID 时无法区分同一提交上的分支和游离 HEAD，
    # 因此在 prepare 持有 HEAD.lock 期间还须核对 HEAD 原文。
    commands = (f"start\nverify {MAIN} {head}\ncreate {ref} {head}\n"
                f"symref-update HEAD {ref} oid {head}\nprepare\n").encode()
    if preview:
        # 写配置前验证当前 Git 支持该事务，且所需引用都能上锁。
        trees._git(root, "update-ref", "--stdin", stdin=commands + b"abort\n")
        return
    command, options = trees._git_command(root, "update-ref", "--stdin")
    with subprocess.Popen(command, **options, stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0) as git:
        try:
            git.stdin.write(commands)
            for step in (b"start: ok\n", b"prepare: ok\n"):
                if not select.select([git.stdout], [], [], 15)[0] or git.stdout.readline() != step:
                    raise ValueError
            if (admin / "HEAD").read_bytes() != head.encode() + b"\n":
                raise AdoptionBlocked("当前分支已发生变化，已取消创建任务分支。")
            # 同名引用已锁定，才可绑定任务分支。提交回执不明时保留保护标记。
            if not _external(root, admin):
                hooks.publish(admin / trees.EXTERNAL_MARKER, _external_binding(root, admin, ref), 0o600)
            if _external(root, admin) != ref:
                raise ValueError
            output, _ = git.communicate(b"commit\n", timeout=15)
            if git.returncode or output != b"commit: ok\n":
                raise ValueError
        finally:
            if git.poll() is None:
                # 未提交的事务在输入关闭时回滚。
                git.stdin.close()
                try:
                    git.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    git.kill()
    if (trees._git(root, "symbolic-ref", "--no-recurse", "HEAD") != ref.encode() + b"\n"
            or trees._git(root, "rev-parse", "HEAD").strip().decode() != head):
        raise ValueError


def _adoption_mode(repo, root, report):
    trusted = check_coordinator(repo, repo)
    if trusted["status"] != "compatible":
        raise AdoptionBlocked("请核实协调树版本与钩子，保留当前修改。")
    mode = trusted["mode"]
    resume = report["status"] == "resume"
    if not resume and trusted["baseline"] != report["head"]:
        raise AdoptionBlocked("请重新核实本地主线快照。")
    config = security_hooks.inspect_config(root)
    if config != security_hooks.Configuration("managed", "active", mode) and (
            resume or config != security_hooks.Configuration("none", "not-installed")):
        raise AdoptionBlocked("钩子配置或模式冲突，禁止覆盖或降级。")
    expected = _components(repo, trusted["baseline"], HOOK_FILES)
    if not all(_matches_component(root, name, expected) for name in HOOK_FILES):
        raise AdoptionBlocked("安全组件与主线不一致，请保留修改并核实。")
    return mode


def adopt(repo, root, number, reviewed):
    """由可信协调树核实修改并在原地建立任务分支。"""
    _check_environment()
    common = trees._common(repo)
    admin = trees._admin(common, root)
    if repo == root or _origin(root) != _origin(repo):
        raise ValueError
    ref = f"refs/heads/task/{number}"
    with ExitStack() as stack:
        lock = os.open(admin, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        stack.callback(os.close, lock)
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        report = inspect_tree(root, number)
        if report["status"] == "resume" and report["ownership"] == "external":
            _verify_hooks(root, _adoption_mode(repo, root, report))
            if inspect_tree(root, number) != report:
                raise ValueError
            return report
        if report["status"] not in ("ready", "review_changes"):
            raise AdoptionBlocked("当前树不可接管，请按 task inspect 核对原任务、分支和基线。")
        if (reviewed is not None or report["status"] == "review_changes") and report["digest"] != reviewed:
            raise AdoptionBlocked("请逐项核实本次修改，用 task inspect 的当前摘要指定 --reviewed。")
        mode = _adoption_mode(repo, root, report)
        head = report["head"]
        _check_remote(repo, ref, head)
        index = stack.enter_context(hooks.git_lock(admin / "index", "索引"))
        if inspect_tree(root, number, index_locked=True) != report:
            raise ValueError
        _attach_branch(root, admin, ref, head, preview=True)
        if report["hooks"] == "not-installed":
            _install_hooks(repo, root, mode)
        else:
            _verify_hooks(root, mode)
        checked = inspect_tree(root, number, index_locked=True)
        if checked != dict(report, hooks="active", mode=mode):
            raise ValueError
        hooks.verify_locks([index])
        _attach_branch(root, admin, ref, head)
        return dict(status="adopted", ownership="external", head=head, mode=mode)


def _adopt_from_current(number, reviewed):
    # 默认仅转到同仓主工作树，核实入口和组件后按协调树自身的安全模式运行。
    _check_environment()
    root = Path.cwd()
    common = trees._common(root)
    trees._admin(common, root)
    coordinator = common.parent
    if common.name != ".git" or next(trees._records(root), {}).get("worktree") != str(coordinator):
        raise ValueError
    _check_main_ref(root)
    base = trees._git(root, "show-ref", "--verify", "--hash", MAIN).strip().decode()
    files = sorted({name for names in COORDINATOR_STEPS.values() for name in names})
    expected = _components(root, base, files)
    if (not all(_matches_component(coordinator, f, expected) for f in files)
            or not _matches_component(root, "scripts/resource_tasks.py", expected)):
        raise AdoptionBlocked("入口或主工作树与可信主线不匹配，请从已核实的新版协调树指定 --worktree。")
    args = ["adopt", number, "--worktree", str(root)]
    if reviewed is not None:
        args.extend(["--reviewed", reviewed])
    os.chdir(coordinator)
    os.execv(sys.executable, [sys.executable, "-I", "-B", "scripts/resource_tasks.py", *args])


def _audit(repo, parent, pr, *extra):
    result = subprocess.run([sys.executable, "-I", "-B", "scripts/delivery_check.py", parent, pr,
                             "--phase", "after", "--branch", "main", "--json", *extra],
                            cwd=repo, capture_output=True, check=True, timeout=300)
    report = json.loads(result.stdout)
    if (not isinstance(report, dict) or report.get("decision") != "accepted_closed"
            or report.get("result") != "passed" or report.get("phase") != "after"
            or not isinstance(report.get("task"), dict)):
        raise ValueError
    return report["task"]


def child_proof(repo, number, pr, parent, group_pr):
    """子单 PR 单独走完整关单后复核，不把父单检查降级成子单检查。"""
    from issue_check import check_issues, VerificationError
    try:
        issues = check_issues(int(parent))
    except VerificationError:
        raise ValueError from None
    if not issues or not any(i.number == int(number) and i.repository.lower() == _origin(repo)
                             and i.complete and i.state == "closed" and i.state_reason == "completed"
                             for i in issues[1:]):
        raise ValueError
    if issues[0].repository.lower() != _origin(repo):
        raise ValueError
    if group_pr:
        group = _audit(repo, parent, group_pr, "--child-pr", number, pr)
        if (not isinstance(group.get("child"), dict) or group["parent"] != int(parent) or group["pr"] != int(group_pr)
                or str(group.get("repository")).lower() != _origin(repo)):
            raise ValueError
        task = group["child"]
    else:
        if issues[0].state != "open":
            raise ValueError
        task = _audit(repo, number, pr)
    if task.get("parent") != int(number):
        raise ValueError
    return dict(task, parent=int(parent))


def verify(repo, number, pr, parent, *, independent=False, group_pr=None):
    """只核验交付，不依赖任务工作树或本地任务分支仍然存在。"""
    try:
        if independent or group_pr:
            task = child_proof(repo, number, pr, parent, group_pr)
        else:
            task = _audit(repo, parent, pr)
    except LOCAL_ERRORS:
        raise RuntimeError("关单后联合检查未通过或缺少任务证据，请核对工单、PR 和主线 CI。") from None
    if (type(task.get("parent")) is not int or type(task.get("pr")) is not int
            or task["parent"] != int(parent) or task["pr"] != int(pr) or task.get("branch") != f"task/{number}"
            or str(task.get("repository")).lower() != _origin(repo)
            or not all(isinstance(task.get(k), str) and re.fullmatch("[0-9a-f]{40}", task[k])
                       for k in ("merge", "head"))):
        raise RuntimeError("交付证据与仓库、任务或 PR 不匹配。")
    return dict(delivery="child_accepted_closed" if independent else "accepted_closed")


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="command", required=True)
    check = commands.add_parser("check-coordinator", help="只读核对候选协调树与本地主线快照")
    check.add_argument("candidate", type=Path, help="同仓候选工作树根目录")
    inspect = commands.add_parser("inspect", help="只读判断当前工作树能否承接任务")
    inspect.add_argument("issue", nargs="?")
    attach = commands.add_parser("adopt", allow_abbrev=False, help="在已有独立工作树原地建立任务分支")
    attach.add_argument("issue")
    attach.add_argument("--worktree", type=Path, help="从可信协调树指定已有工作树")
    attach.add_argument("--reviewed", help="已逐项核实的本地修改摘要")
    end = commands.add_parser("verify", allow_abbrev=False, help="只读复核关单后的交付证据")
    end.add_argument("issue")
    end.add_argument("pr")
    end.add_argument("--parent")
    mode = end.add_mutually_exclusive_group()
    mode.add_argument("--independent", action="store_true", help="父单开放，单独复核已验收关闭的子任务")
    mode.add_argument("--group-pr", help="另行核实整组交付的任务 PR")
    args = parser.parse_args()
    if os.environ.get("GITHUB_ACTIONS") == "true":
        parser.error("仅供本机使用")
    if args.command == "check-coordinator":
        try:
            report = check_coordinator(Path.cwd(), args.candidate.absolute())
        except LOCAL_ERRORS:
            report = dict(status="unverified", next_step="核对同仓工作树登记、origin 与本地 origin/main 快照，保留原树和配置。")
        print(json.dumps(report, ensure_ascii=False))
        return {"compatible": 0, "incompatible": 1, "unverified": 2}[report["status"]]
    if args.command == "verify" and (args.independent or args.group_pr is not None) and not args.parent:
        parser.error("独立子任务必须指定 --parent")
    numbers = (getattr(args, key, None) for key in ("issue", "pr", "parent", "group_pr"))
    if any(not re.fullmatch(r"[1-9][0-9]{0,15}", value) for value in numbers if value is not None):
        parser.error("仅供本机使用，请指定有效的工单编号")
    if args.command == "adopt":
        try:
            if args.reviewed is not None and not re.fullmatch("[0-9a-f]{64}", args.reviewed):
                raise AdoptionBlocked("请指定 task inspect 返回的完整摘要。")
            if args.worktree is None:
                _adopt_from_current(args.issue, args.reviewed)
            report = adopt(Path.cwd(), args.worktree.absolute(), args.issue, args.reviewed)
        except AdoptionBlocked as error:
            report = dict(status="blocked", reason=str(error))
        except (*LOCAL_ERRORS, hooks.Refused):
            report = dict(status="blocked", reason="请重新 inspect，核对工作树、Git 版本、远端和预检。"
                                                   "可能已安装钩子，保留现场并按 docs/deployment.md 诊断。")
        print(json.dumps(report, ensure_ascii=False))
        return int(report["status"] == "blocked")
    if args.command == "inspect":
        try:
            report = inspect_tree(Path.cwd(), args.issue)
        except LOCAL_ERRORS:
            report = dict(status="unverified", next_step="核对工作树登记、文件、索引、钩子与本地主线。")
        print(json.dumps(report, ensure_ascii=False))
        return 2 if report["status"] == "unverified" else 0
    result = verify(Path.cwd(), args.issue, args.pr, args.parent or args.issue,
                    independent=args.independent, group_pr=args.group_pr)
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except RuntimeError as error:
        sys.exit(str(error))
    except (ValueError, OSError, subprocess.SubprocessError):
        sys.exit("无法核实任务，请检查 origin、Git 登记与权限。")
