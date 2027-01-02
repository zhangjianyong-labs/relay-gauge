"""检查和复用已有工作树，或创建可在交付后回收的独占工作树。"""

import argparse
from contextlib import ExitStack
from dataclasses import replace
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
import resource_capacity
import resource_cleanup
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
    "ci_delivery", "ci_evidence", "ci_go", "ci_quick", "run_python_suite",
))
COORDINATOR_STEPS = {
    "安全钩子与提交预检": HOOK_FILES,
    "task start 创建与登记": ("scripts/test.sh", "scripts/resource_tasks.py", "scripts/resource_capacity.py",
                              "scripts/repair_security_hooks.py"),
    "task finish 占用诊断与回收": ("scripts/resource_tasks.py", "scripts/resource_worktrees.py",
                                    "scripts/resource_inventory.py", "scripts/resource_cleanup.py"),
    "交付复核": ("scripts/delivery_check.py", "scripts/issue_check.py", "scripts/delivery_stats.py",
                 "scripts/delivery_graph.py", "scripts/delivery_review.py", "scripts/task_evidence.py", "scripts/task_ci.py"),
    "批量交付": ("scripts/delivery_batch.py", "scripts/delivery_decisions.py", "scripts/delivery_history.py",
                 *EVIDENCE_FILES),
    "任务 PR 与队列跟踪": (*EVIDENCE_FILES,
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
        location = _location(common, number)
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


def _fetch(repo):
    # 只更新远端跟踪引用，不切换当前分支，不改写并行任务的 FETCH_HEAD。
    _check_main_ref(repo)
    subprocess.run(["git", "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules",
                    "--refmap=", "--no-write-fetch-head", "--no-auto-maintenance", "origin", "refs/heads/main:" + MAIN],
                   cwd=repo, env=_remote_environment(), check=True, capture_output=True, timeout=60)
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
            # 同名引用已锁定，才可登记外部目录。提交回执不明时保留保护标记。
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
    """由可信协调树执行，不把已有目录登记为项目可回收资源。"""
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
        notify_retained(repo, number, False)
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
    notify_retained(repo, number)
    return root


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
                           head=delivery.head, merge=delivery.merge,
                           **({"proof": delivery.proof} if delivery.proof else {})), sort_keys=True)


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
        proof = json.loads(trees.return_record(admin)).get("proof", "")
        if proof and proof != "independent" and not re.fullmatch("[1-9][0-9]{0,15}", proof):
            return False
        delivery = trees.TaskDelivery(root, f"task/{number}", _origin(repo), head, merge, proof=proof)
        return (trees._git(root, "symbolic-ref", "--no-recurse", "HEAD") == f"refs/heads/task/{number}\n".encode()
                and trees._git(root, "rev-parse", "--verify", "HEAD") == head.encode() + b"\n"
                and trees.return_record(admin) == _expected_return(admin, delivery, number, parent, pr))
    except LOCAL_ERRORS:
        return False


def retention_notice(rows, capacity_ok):
    from collections import Counter
    total = sum(row[2] or 0 for row in rows)
    triggers = []
    if any(row[3] > 7 * 86400 for row in rows):
        triggers.append("age")
    if total > 5_000_000_000:
        triggers.append("size")
    if not capacity_ok:
        triggers.append("capacity")
    if triggers:
        return dict(count=len(rows), bytes=total, unknown=sum(row[2] is None for row in rows),
                    reasons=dict(Counter(row[1] for row in rows)), triggers=triggers)


def notify_retained(repo, exclude, capacity_ok=True):
    """只做盘点。按工作树管理目录身份记录首次观察时间，交还以回执时间为准。"""
    import time
    import tempfile
    try:
        common = trees._common(repo)
        folder = _location(common, "0", create=True).parent
        state = folder / (trees._id(common) + ".inventory")
        with os.fdopen(os.open(str(state) + ".lock", os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600), "r+") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            previous = {}
            if os.path.lexists(state):
                trees._owned(state)
                previous = json.loads(state.read_text())
            now = time.time()
            seen, rows = {}, []
            for record in trees._records(repo):
                branch = record.get("branch", "")
                if not re.fullmatch("refs/heads/task/[0-9]+", branch) or branch == "refs/heads/task/" + exclude:
                    continue
                root = Path(record["worktree"])
                if root == repo or not root.is_dir() or root.is_symlink():
                    continue
                try:
                    admin = trees._admin(common, root)
                    if _external(root, admin):
                        continue
                    info = admin.lstat()
                    receipt = admin / trees.RETURN_MARKER
                    reason = "unregistered"
                    if os.path.lexists(admin / trees.TASK_MARKER):
                        reason = "returned" if os.path.lexists(receipt) else "not_returned"
                    key = trees._id(root, info.st_dev, info.st_ino, reason)
                    since = previous.get("seen", {}).get(key, now)
                    if reason == "returned":
                        since = trees._owned(receipt).st_mtime
                        reason = trees._usage(root, admin)
                        if reason == "idle":
                            reason = "retained"
                    seen[key] = since
                except LOCAL_ERRORS:
                    rows.append((trees._id(root), "unverified", None, 0))
                    continue
                try:
                    size = int(subprocess.check_output(["du", "-sx", "-B1", "--", str(root)],
                                                      stderr=subprocess.DEVNULL, timeout=5).split()[0])
                except LOCAL_ERRORS:
                    size = None
                rows.append((key, reason, size, now - since))
            notice = retention_notice(rows, capacity_ok)
            fingerprint = (trees._id(sorted((k, r) for k, r, _, _ in rows), notice["triggers"])
                           if notice else None)
            with tempfile.NamedTemporaryFile(mode="w", dir=folder, delete=False) as stream:
                json.dump(dict(seen=seen, last=fingerprint), stream)
            os.replace(stream.name, state)
            if notice and previous.get("last") != fingerprint:
                print("工作树保留汇总（仅供复查，不授权删除）", json.dumps(notice), file=sys.stderr)
    except LOCAL_ERRORS:
        print("工作树盘点未完成，保留现有资源。", file=sys.stderr)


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
                continue
            usage = trees._usage(root, admin)
            if usage == "process_changed":
                usage = trees._usage(root, admin)
            if usage != "idle":
                continue
            proof = details.get("proof")
            result = finish(repo, number, pr, parent, returned=record, independent=proof == "independent",
                            group_pr=None if proof == "independent" else proof)
            if result["status"] != "retained":
                print("已交还任务复查", number, result["status"], result["reason"], file=sys.stderr)
                break
        except LOCAL_ERRORS:
            continue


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
        if (group["parent"] != int(parent) or group["pr"] != int(group_pr)
                or group["repository"].lower() != _origin(repo)):
            raise ValueError
        task = group["child"]
    else:
        if issues[0].state != "open":
            raise ValueError
        task = _audit(repo, number, pr)
    if task.get("parent") != int(number):
        raise ValueError
    return dict(task, parent=int(parent))


def finish(repo, number, pr, parent, *, returned=None, independent=False, group_pr=None):
    try:
        if independent or group_pr:
            task = child_proof(repo, number, pr, parent, group_pr)
        else:
            task = _audit(repo, parent, pr)
    except LOCAL_ERRORS:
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
        return _finish_local(repo, number, pr, parent, task, branch, origin, returned,
                             group_pr or ("independent" if independent else ""))
    except LOCAL_ERRORS:
        return dict(status="failed", reason="cleanup_unverified")


def _finish_local(repo, number, pr, parent, task, branch, origin, returned, proof=""):
    common = trees._common(repo)
    for record in trees._records(repo):
        if record.get("branch") != "refs/heads/" + branch:
            continue
        candidate = Path(record["worktree"])
        try:
            external = candidate != common.parent and _external(candidate, trees._admin(common, candidate))
        except FileNotFoundError:
            return dict(status="retained", reason="registration_remaining")
        if external:
            matched = external == record["branch"] and record["HEAD"] == task["head"]
            reason = "external_worktree" if matched else "task_changed"
            return dict(status="retained", reason=reason)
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
    delivery = trees.TaskDelivery(root, branch, origin, task["head"], task["merge"], proof=proof)
    if returned is not None or os.path.lexists(receipt):
        try:
            expected = _expected_return(admin, delivery, number, parent, pr)
            actual = trees.return_record(admin)
            if returned is None and proof.isdecimal() and actual != expected:
                # 整组复核通过后可沿用同一副本的独立交还，更新前核对原回执。
                original = _expected_return(admin, replace(delivery, proof="independent"), number, parent, pr)
                if actual != original:
                    raise ValueError
                from repair_security_hooks import publish
                publish(receipt, expected.encode(), 0o600, replace=(trees._owned(receipt), original.encode()))
                actual = trees.return_record(admin)
            if (returned is not None and returned != expected) or actual != expected:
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
        for key in ("usage_detail", "usage_denied"):
            if key in item:
                retained[key] = item[key]
    if item["status"] == "eligible":
        retained = trees.cleanup(repo, delivery, rows)[0]
    return dict(retained, runs=runs)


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
    commands.add_parser("start").add_argument("issue")
    end = commands.add_parser("finish", allow_abbrev=False)
    end.add_argument("issue")
    end.add_argument("pr")
    end.add_argument("--parent")
    mode = end.add_mutually_exclusive_group()
    mode.add_argument("--independent", action="store_true", help="父单开放，已独立验收并明确交还该子任务")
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
    if args.command == "finish" and (args.independent or args.group_pr is not None) and not args.parent:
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
    if args.command == "finish":
        result = finish(Path.cwd(), args.issue, args.pr, args.parent or args.issue,
                        independent=args.independent, group_pr=args.group_pr)
        if result["status"] != "failed":
            recheck_returns(Path.cwd(), args.issue)
        notify_retained(Path.cwd(), "")
        print(json.dumps(dict(delivery="child_accepted_closed" if args.independent else "accepted_closed", worktree=result), ensure_ascii=False))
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
