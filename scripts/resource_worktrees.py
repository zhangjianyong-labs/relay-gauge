"""本机 Git 工作树盘点。只返回不含路径、分支名的资源摘要。

负责人从 preview(目标树, base) 的 current 项取得 resource_id，确认该临时树已交还且无后续用途，
在 git rev-parse --absolute-git-dir 对应的独立管理目录新建 0600 的 relay-gauge-release.json：
{"resource_id":"完整 ID","state":"integrated"}。集成树需交付结束后改用 delivered。
删除授权文件即可撤销，或用 git worktree lock 保留。执行须在目标树外重新预览并选取完整条目。
"""

from contextlib import ExitStack
from dataclasses import dataclass
import fcntl
import hashlib
import json
import os
import re
import stat
from pathlib import Path
import subprocess


def _git_command(repo, *args):
    env = dict(PATH=os.environ["PATH"], GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
               GIT_NO_REPLACE_OBJECTS="1", GIT_OPTIONAL_LOCKS="0", GIT_NO_LAZY_FETCH="1",
               GIT_ALLOW_PROTOCOL="")
    command = ["git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.devnull, *args]
    return command, dict(cwd=repo, env=env, stderr=subprocess.DEVNULL)


def _git(repo, *args, stdin=None):
    command, options = _git_command(repo, *args)
    return subprocess.check_output(command, **options, timeout=15, input=stdin)


def _id(*parts):
    return hashlib.sha256(os.fsencode(repr(parts))).hexdigest()


def _records(repo):
    for data in _git(repo, "worktree", "list", "--porcelain", "-z").split(b"\0\0"):
        if data:
            yield dict(field.partition(" ")[::2] for field in os.fsdecode(data).split("\0"))


def _inventory(repo):
    return [_id(ref) for ref in _git(repo, "for-each-ref", "--format=%(refname)", "refs/heads").splitlines()]


_RELEASE = "relay-gauge-release.json"
RETURN_MARKER = "relay-gauge-return.json"
TASK_MARKER = "relay-gauge-task.json"
EXTERNAL_MARKER = "relay-gauge-external.json"
MAIN = "refs/remotes/origin/main"


@dataclass(frozen=True)
class TaskDelivery:
    """仅供 task finish 的当次联合复核使用，手工预览不接受这种授权。"""
    root: Path
    branch: str
    origin: str
    head: str
    merge: str
    returned: str = ""
    proof: str = ""


def task_binding(task_id, admin, branch, origin):
    info = admin.lstat()
    return _id(task_id, admin, info.st_dev, info.st_ino, branch, origin)


def return_record(admin):
    path = admin / RETURN_MARKER
    info = _owned(path)
    if not 0 < info.st_size <= 1024 or stat.S_IMODE(info.st_mode) != 0o600:
        raise ValueError
    return path.read_bytes().decode("utf-8")


def _return_matches(admin, expected):
    if expected:
        return return_record(admin) == expected
    return not os.path.lexists(admin / RETURN_MARKER)


def _reference(base):
    if isinstance(base, TaskDelivery):
        return MAIN
    return "refs/heads/" + base.removeprefix("refs/heads/")


_ERRORS = (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError)


def _owned(path, directory=False):
    info = path.lstat()
    if (path.resolve(strict=True) != path or info.st_uid != os.getuid()
            or not (stat.S_ISDIR if directory else stat.S_ISREG)(info.st_mode)
            or not directory and info.st_nlink != 1):
        raise ValueError()
    return info


def _common(repo):
    common = Path(os.fsdecode(_git(repo, "rev-parse", "--path-format=absolute",
                                   "--git-common-dir").removesuffix(b"\n")))
    _owned(common, directory=True)
    return common


def _admin(common, root):
    _owned(root, directory=True)
    pointer = root / ".git"
    _owned(pointer)
    value = os.fsdecode(pointer.read_bytes().removesuffix(b"\n"))
    admin = Path(value.removeprefix("gitdir: "))
    if value != "gitdir: " + str(admin) or admin.parent != common / "worktrees":
        raise ValueError()
    _owned(admin, directory=True)
    for name in ("gitdir", "commondir", "HEAD", "index"):
        _owned(admin / name)
    if ((admin / "gitdir").read_bytes().removesuffix(b"\n") != os.fsencode(pointer)
            or (admin / "commondir").read_bytes().strip() != b"../.."
            or _common(root) != common):
        raise ValueError()
    if _git(root, "rev-parse", "--show-toplevel") != os.fsencode(root) + b"\n":
        raise ValueError()
    return admin


def _usage(root, admin, guard=None, *, denied=None):
    """同用户进程：不能读取活动进程时不证明闲置，仍继续找确定的占用。"""
    roots = (os.fsencode(root), os.fsencode(admin))
    prefixes = tuple(path + b"/" for path in roots)

    def inside(path):
        path = path.removesuffix(b" (deleted)")
        return path in roots or path.startswith(prefixes)

    try:
        pids = os.listdir("/proc")
    except OSError:
        return "proc_unavailable"
    uncertain = "proc_incomplete" if str(os.getpid()) not in pids else None
    for pid in pids:
        if not pid.isdigit():
            continue
        proc = Path("/proc") / pid
        stage = "stat"
        try:
            if proc.stat().st_uid != os.getuid():
                continue
            if (proc / "stat").read_bytes().rpartition(b") ")[2].startswith(b"Z "):
                continue
            stage = "cwd"
            if inside(os.fsencode(os.readlink(proc / "cwd"))):
                return "busy"
            stage = "fd"
            for fd in os.listdir(proc / "fd"):
                if pid == str(os.getpid()) and fd == str(guard):
                    continue
                try:
                    if inside(os.fsencode(os.readlink(proc / "fd" / fd))):
                        return "busy"
                except FileNotFoundError:
                    continue
            stage = "maps"
            with (proc / "maps").open("rb") as maps:
                for line in maps:
                    fields = line.rstrip(b"\n").split(None, 5)
                    if len(fields) == 6 and inside(fields[5].replace(b"\\012", b"\n")):
                        return "busy"
        except (FileNotFoundError, ProcessLookupError):
            if proc.exists():
                uncertain = uncertain or "process_changed"
        except PermissionError:
            # 仅统计每个进程首次受阻的检查阶段，不记录进程身份或路径。
            if denied is not None:
                denied[stage] = denied.get(stage, 0) + 1
            uncertain = "permission_denied"
        except OSError:
            uncertain = uncertain or "proc_unreadable"
    return uncertain or "idle"


def _usage_blocker(root, admin, guard=None):
    """每次都从本次检查生成诊断，避免沿用上一次的受阻阶段。"""
    denied = {}
    usage = _usage(root, admin, guard, denied=denied)
    if usage == "idle":
        return None
    if usage == "busy":
        return dict(reason="active")
    blocker = dict(reason="usage_unverified", usage_detail=usage)
    if denied:
        blocker["usage_denied"] = denied
    return blocker


def _task_settings(root, admin):
    """只认安装器的原始内容及当前工作树的唯一引用，文件名本身不构成授权。"""
    import security_hooks

    settings = admin / "relaygauge-security.config"
    if not os.path.lexists(settings):
        if security_hooks.values(f"includeIf.gitdir:{admin}.path", cwd=root):
            raise ValueError
        return None
    info = _owned(settings)
    if stat.S_IMODE(info.st_mode) != 0o600 or info.st_size > 8192:
        raise ValueError
    config = security_hooks.inspect_config(root)
    if config.owner != "managed" or config.state != "active":
        raise ValueError
    if settings.read_bytes() != _settings_bytes(config.mode):
        raise ValueError
    return settings


def _settings_bytes(mode):
    from repair_security_hooks import installer_settings

    private = None
    if mode == "private":
        private = Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config") / "relaygauge/sensitive-patterns.json"
        if not private.is_absolute() or re.search(r'[\n\r"\\#;]', str(private)):
            raise ValueError
    elif mode != "public":
        raise ValueError
    return installer_settings("relaygauge", private)


def _config_entries(data):
    return subprocess.check_output(["git", "config", "--no-includes", "--file", "-", "-z", "--list"],
                                   input=data, stderr=subprocess.DEVNULL, timeout=15).split(b"\0")[:-1]


def _hook_update(repo, settings, stack, *, installing=False):
    """只增删目标树的独立配置段。共享锁持有到安装完成或移除确认之后。"""
    import repair_security_hooks as hooks

    admin = settings.parent
    config = _common(repo) / "config"
    if (admin.parent != config.parent / "worktrees" or re.search(r'[\n\r*?\[\]"\\#;]', str(admin))
            or any(name in os.environ for name in ("GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE",
                                                    "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT"))):
        raise ValueError
    try:
        lock = stack.enter_context(hooks.git_lock(config, "共享配置"))
    except hooks.Refused as error:
        raise ValueError from error
    info = _owned(config)
    if (info.st_mode & 0o7002 or not info.st_mode & stat.S_IWUSR or info.st_gid != os.getegid()
            or os.listxattr(config) or os.listxattr(config.parent)):
        raise ValueError
    original = config.read_bytes()
    block = os.fsencode(f'[includeIf "gitdir:{admin}"]\n\tpath = {settings}\n')
    if installing:
        if not original.endswith(b"\n") or os.path.lexists(settings):
            raise ValueError
        updated = original + block
    else:
        before, found, after = original.partition(block)
        if (not found or (before and not before.endswith(b"\n"))
                or (after.strip() and not after.lstrip().startswith(b"["))):
            raise ValueError
        updated = before + after
    # 由 Git 自己解析，拒绝续行、同节追加字段或任何其他配置语义变化。
    with_hook, without_hook = (updated, original) if installing else (original, updated)
    entries = _config_entries(with_hook)
    expected = os.fsencode(f"includeif.gitdir:{admin}.path\n{settings}")
    if entries.count(expected) != 1 or [e for e in entries if e != expected] != _config_entries(without_hook):
        raise ValueError

    # Git 的共享配置锁不覆盖条件引用指向的其他文件，空文件和缺失目标也要复核。
    watched = {}

    def identity(path):
        try:
            current = path.stat()
        except FileNotFoundError:
            return None
        return current.st_dev, current.st_ino, current.st_ctime_ns

    def watch(path):
        if path not in watched:
            watched[path] = identity(path)

    def check():
        if any(identity(path) != stamp for path, stamp in watched.items()):
            raise ValueError
        hooks.verify_locks([lock])
        if _owned(config).st_ctime_ns != info.st_ctime_ns or not hooks.unchanged(config, info, original):
            raise ValueError

    def verify():
        try:
            hooks.worktree_state(config, settings, admin / "modelcheck-security.config", repo,
                                 installing=installing, watch=watch)
        except hooks.Refused as error:
            raise ValueError from error
        check()

    def apply():
        hooks.verify_locks([lock])
        hooks.publish(config, updated, stat.S_IMODE(info.st_mode), (info, original), preserve_group=True)

    return verify, check, apply


def _admin_safe(admin, marker):
    allowed = {"HEAD", "ORIG_HEAD", "gitdir", "commondir", "index", "COMMIT_EDITMSG",
               "FETCH_HEAD", "logs/HEAD", marker.name}
    if marker.name == TASK_MARKER:
        allowed.update(("relaygauge-security.config", RETURN_MARKER))
    if not os.access(admin.parent, os.W_OK | os.X_OK):
        return False
    pending = [admin]
    while pending:
        directory = pending.pop()
        if not directory.stat().st_mode & stat.S_IWUSR or not os.access(directory, os.W_OK | os.X_OK):
            return False
        for entry in directory.iterdir():
            name = str(entry.relative_to(admin))
            if name in ("refs", "logs"):
                _owned(entry, directory=True)
                pending.append(entry)
            elif name in allowed:
                _owned(entry)
            else:
                return False
    return True


def _saved(path, info, oid):
    # 直接核对 Git 原始 blob，不能让 clean 过滤器或索引时间戳隐藏未保存内容。
    try:
        return _blob(path, info, len(oid)) == oid
    except ValueError:
        return False


def _blob(path, info, length):
    digest = hashlib.new("sha1" if length == 40 else "sha256", usedforsecurity=False)
    digest.update(b"blob %d\0" % info.st_size)
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as file:
        if not os.path.samestat(info, os.fstat(file.fileno())):
            raise ValueError
        for chunk in iter(lambda: file.read(131072), b""):
            digest.update(chunk)
        if os.fstat(file.fileno()).st_ctime_ns != info.st_ctime_ns:
            raise ValueError
        return digest.hexdigest().encode()


def change_snapshot(root, head):
    """直接比对 HEAD、索引和文件字节。不调用过滤器，也不刷新索引。"""
    base, index, work = {}, {}, {}
    for entry in _git(root, "ls-tree", "-rz", head).split(b"\0")[:-1]:
        metadata, name = entry.split(b"\t", 1)
        mode, kind, oid = metadata.split()
        if kind != b"blob" or mode not in (b"100644", b"100755"):
            raise ValueError
        base[name] = mode, oid
    for entry in _git(root, "ls-files", "-v", "--stage", "-z").split(b"\0")[:-1]:
        metadata, name = entry.split(b"\t", 1)
        flag, mode, oid, stage = metadata.split()
        if flag != b"H" or stage != b"0" or mode not in (b"100644", b"100755"):
            raise ValueError
        index[name] = mode, oid
    others = _git(root, "ls-files", "--others", "--exclude-standard", "-z").split(b"\0")[:-1]
    for name in sorted(index.keys() | set(others)):
        path = root / os.fsdecode(name)
        try:
            info = _owned(path)
        except FileNotFoundError:
            if name not in index:
                raise
            continue
        mode = b"100755" if info.st_mode & stat.S_IXUSR else b"100644"
        work[name] = mode, _blob(path, info, len(head))
    staged = {k for k in base.keys() | index.keys() if base.get(k) != index.get(k)}
    # ls-files 会把意向添加显示为空 blob，不能与已暂存空文件共用核对结果。
    cached = _git(root, "diff-index", "--cached", "--no-ext-diff", "--no-textconv", "--no-renames",
                  "--name-only", "-z", "--ita-invisible-in-index", head, "--")
    if staged != set(cached.split(b"\0")[:-1]):
        raise ValueError
    unstaged = sum(work.get(k) != index[k] for k in index)
    return dict(staged=len(staged), unstaged=unstaged, untracked=len(others)), _id(index, work)


def _mount_safe(root, admin):
    # 同设备的绑定挂载不能靠 st_dev 识别，Git 递归移除前也须核实管理目录。
    mounts = Path("/proc/self/mountinfo").read_bytes().splitlines()
    for line in mounts:
        fields = line.split()
        if len(fields) < 6:
            return False
        mount = re.sub(rb"\\([0-7]{3})", lambda m: bytes([int(m[1], 8)]), fields[4])
        if any(mount == path or mount.startswith(path + b"/") for path in map(os.fsencode, (root, admin))):
            return False
    return bool(mounts)


def _snapshot(root, head, final_check=None):
    expected = {}
    for entry in _git(root, "ls-tree", "-rz", head).split(b"\0"):
        if not entry:
            continue
        metadata, path = entry.split(b"\t", 1)
        mode, kind, oid = metadata.split()
        if kind != b"blob" or mode not in (b"100644", b"100755"):
            return None
        expected[root / os.fsdecode(path)] = (mode, oid)
    root_info = root.lstat()
    device = root_info.st_dev
    stamps = [(root, device, root_info.st_ino, root_info.st_ctime_ns)]
    size = 0
    pending = [root]
    while pending:
        directory = pending.pop()
        if not directory.stat().st_mode & stat.S_IWUSR or not os.access(directory, os.W_OK | os.X_OK):
            return None
        paths = sorted(directory.iterdir())
        if not paths:
            return None
        for path in paths:
            info = path.lstat()
            if info.st_dev != device or info.st_uid != os.getuid():
                return None
            stamps.append((path, info.st_dev, info.st_ino, info.st_ctime_ns))
            if stat.S_ISDIR(info.st_mode):
                pending.append(path)
            elif stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
                if path != root / ".git":
                    if path not in expected:
                        return None
                    mode, oid = expected.pop(path)
                    if bool(info.st_mode & stat.S_IXUSR) != (mode == b"100755") or not _saved(path, info, oid):
                        return None
                size += info.st_blocks * 512
            else:
                raise ValueError()
    if expected or (final_check and not final_check()):
        return None
    # 先枚举的子目录在读取其余文件时仍可能变化；从叶到根复核，不只看根目录。
    for path, dev, inode, changed in reversed(stamps):
        info = path.lstat()
        if (info.st_dev, info.st_ino, info.st_ctime_ns) != (dev, inode, changed):
            return None
    return size, _id(head, stamps)


def _revision(root, admin, ref, oid, stamp, marker):
    settings = admin / "relaygauge-security.config"
    hook_stamp = _owned(settings).st_ctime_ns if marker.name == TASK_MARKER and os.path.lexists(settings) else None
    return _id(ref, oid, stamp, hook_stamp, _owned(marker).st_ctime_ns, admin.stat().st_ctime_ns,
               root.stat().st_ctime_ns, (admin / "index").stat().st_ctime_ns,
               (admin / "HEAD").stat().st_ctime_ns)


def resource_id(root, admin, head, branch):
    return _id(str(root), root.stat().st_dev, root.stat().st_ino, str(admin), admin.stat().st_dev,
               admin.stat().st_ino, (root / ".git").stat().st_ctime_ns, head, branch)


def _inspect(repo, common, record, base, selected):
    root = Path(record["worktree"])
    admin = _admin(common, root)
    identity = resource_id(root, admin, record["HEAD"], record.get("branch"))
    if selected is not None and identity != selected:
        return None
    item = dict(resource_id=identity, status="unknown", reason="no_release", estimated_bytes=None)
    branch = record.get("branch", "")
    integration = branch.startswith("refs/heads/integration/")
    item["role"] = "integration" if integration else "implementation"
    if os.path.lexists(root / ".relay-gauge-keep"):
        return dict(item, status="protected", reason="user_keep")
    if root == repo.resolve() or root in repo.resolve().parents:
        return dict(item, status="protected", reason="current")
    if os.path.lexists(admin / EXTERNAL_MARKER):
        return dict(item, status="protected", reason="external_worktree")
    if not integration and not re.fullmatch(r"refs/heads/task/[0-9]+", branch):
        return dict(item, reason="unknown_role", role="unknown")
    if "locked" in record or any(os.path.lexists(admin / name) for name in (
            "relay-gauge-keep", "MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply",
            "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_START", "sequencer", "index.lock", "HEAD.lock")):
        return dict(item, status="protected", reason="locked_or_keep")
    task = isinstance(base, TaskDelivery)
    marker = admin / (TASK_MARKER if task else _RELEASE)
    if not os.path.lexists(marker):
        return item
    info = _owned(marker)
    if info.st_size > 1024 or stat.S_IMODE(info.st_mode) != 0o600:
        return dict(item, reason="unsafe_release")
    state = "delivered" if integration else "integrated"
    if os.path.lexists(common / "info/grafts"):
        return dict(item, reason="grafted_history")
    ref = _reference(base)
    if task:
        from resource_inventory import worktree_id
        item["task_id"] = worktree_id(root)
        if not _return_matches(admin, base.returned):
            return dict(item, reason="return_changed")
        if (root != base.root or branch != "refs/heads/" + base.branch or record["HEAD"] != base.head
                or marker.read_text() != task_binding(item["task_id"], admin, base.branch, base.origin)):
            return dict(item, status="protected", reason="task_changed")
    else:
        if json.loads(marker.read_bytes()) != dict(resource_id=identity, state=state):
            return dict(item, status="protected", reason="release_required")
        target = base.removeprefix("refs/heads/")
        if not re.fullmatch(r"main|reg|integration/[0-9]+", target):
            return dict(item, reason="untrusted_base")
        if ref == branch or (integration and target not in ("main", "reg")):
            return dict(item, status="protected", reason="baseline")
    if _git(repo, "for-each-ref", "--format=%(symref)", ref) != b"\n":
        return dict(item, reason="untrusted_base")
    oid = _git(repo, "show-ref", "--verify", "--hash", ref).strip()
    if task:
        _git(repo, "merge-base", "--is-ancestor", base.merge, oid)
    try:
        _git(repo, "merge-base", "--is-ancestor", record["HEAD"], base.merge if task else oid)
    except subprocess.CalledProcessError as exc:
        if exc.returncode != 1:
            raise
        # squash 会更换提交身份。必须同时匹配同仓已验收 PR 的两个 SHA 和完整树。
        if not task or _git(repo, "rev-parse", base.head + "^{tree}") != _git(
                repo, "rev-parse", base.merge + "^{tree}"):
            return dict(item, status="protected", reason="unmerged")
    if not _mount_safe(root, admin):
        return dict(item, reason="mount_boundary")
    if not _admin_safe(admin, marker):
        return dict(item, status="protected", reason="admin_data")
    if task:
        try:
            _task_settings(root, admin)
        except _ERRORS:
            return dict(item, status="protected", reason="hook_config_unverified")
    if (_git(root, "diff-index", "--cached", "--raw", "--no-ext-diff", "--ignore-submodules=none",
             record["HEAD"], "--") or
            any(line and not line.startswith(b"H ") for line in _git(root, "ls-files", "-v", "-z").split(b"\0"))):
        return dict(item, status="protected", reason="unsaved")
    blocker = _usage_blocker(root, admin)
    if blocker:
        return dict(item, status="busy" if blocker["reason"] == "active" else "unknown", **blocker)
    snapshot = _snapshot(root, record["HEAD"])
    if snapshot is None:
        return dict(item, status="protected", reason="extra_content")
    item["estimated_bytes"], stamp = snapshot
    item["revision"] = _revision(root, admin, ref, oid, stamp, marker)
    if (_owned(marker).st_ctime_ns != info.st_ctime_ns or not _admin_safe(admin, marker)
            or (admin / "HEAD").read_bytes().rstrip(b"\n") != os.fsencode("ref: " + branch)
            or _git(repo, "show-ref", "--verify", "--hash", branch).strip() != record["HEAD"].encode()
            or _git(repo, "show-ref", "--verify", "--hash", ref).strip() != oid):
        return dict(item, reason="changed")
    item.update(status="eligible", reason=state)
    return item


def _scan(repo, base, selected=None):
    branches = _inventory(repo)
    common = _common(repo)
    records = list(_records(repo))
    if not records:
        raise ValueError()
    for index, record in enumerate(records):
        root = Path(record["worktree"])
        if isinstance(base, TaskDelivery) and root != base.root:
            continue
        item = dict(resource_id=_id(root), status="protected", reason="primary", estimated_bytes=0)
        if not index:
            item["branch_ids"] = branches
            item["remote_branch_ids"] = [_id(ref) for ref in _git(
                repo, "for-each-ref", "--format=%(refname)", "refs/remotes").splitlines()]
        else:
            try:
                item = _inspect(repo, common, record, base, selected)
                if item is None:
                    continue
            except _ERRORS:
                item.update(status="unknown", reason="unverified", estimated_bytes=None)
        item["local_branches"] = len(branches)
        yield root, item


def preview(repo: Path, base: str) -> list[dict]:
    try:
        return [item for _, item in _scan(repo, base)]
    except _ERRORS:
        return [dict(resource_id=_id(repo), status="unknown", reason="inventory_unavailable", estimated_bytes=None)]


def _remove(repo, base, item, stack):
    key = item["resource_id"]
    result = dict(resource_id=key, status="retained", reason="not_eligible",
                  estimated_bytes=item["estimated_bytes"], released_bytes=0)
    if item["status"] != "eligible":
        return result
    result["reason"] = "changed"
    for root, current in _scan(repo, base, key):
        if current["resource_id"] == key and current["status"] != "eligible":
            return dict(result, **{key: current[key] for key in ("reason", "usage_detail", "usage_denied")
                                   if key in current})
        if current != item:
            continue
        try:
            guard = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            stack.callback(os.close, guard)
            fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
            admin = _admin(_common(repo), root)
            marker = admin / (TASK_MARKER if isinstance(base, TaskDelivery) else _RELEASE)
            head = _git(root, "rev-parse", "--verify", "HEAD")
            blocker = _usage_blocker(root, admin, guard)
            if blocker:
                return dict(result, **blocker)
            if not _admin_safe(admin, marker):
                return dict(result, reason="usage_or_admin_changed")
            if isinstance(base, TaskDelivery):
                from resource_inventory import task_items
                remaining = task_items(repo, item["task_id"])
                if remaining is None:
                    return dict(result, reason="inventory_unverified")
                if remaining:
                    return dict(result, reason="runs_changed")
            if _git(root, "rev-parse", "--verify", "HEAD") != head:
                return result
            ref = _reference(base)
            oid = _git(repo, "show-ref", "--verify", "--hash", ref).strip()
            settings = _task_settings(root, admin) if isinstance(base, TaskDelivery) else None
            try:
                if settings:
                    verify_hooks, check_config, release_hooks = _hook_update(repo, settings, stack)
            except _ERRORS:
                return dict(result, reason="hook_config_unverified")
            # 占用与引用查询期间子目录可能新增忽略文件，不能复用之前的内容快照。
            # 最后核对完整内容，再通过 revision 确认授权仍有效。
            def final_check():
                # 跨树枚举可能耗时，放在最终进程检查和逐文件变更复核之前。
                if settings:
                    try:
                        verify_hooks()
                        if _task_settings(root, admin) != settings or not _admin_safe(admin, marker):
                            return False
                    except _ERRORS:
                        result["reason"] = "hook_config_unverified"
                        return False
                blocker = _usage_blocker(root, admin, guard)
                if blocker:
                    result.update(blocker)
                    return False
                return _mount_safe(root, admin) and os.path.samestat(root.lstat(), os.fstat(guard))

            snapshot = _snapshot(root, head.strip().decode(), final_check)
            if snapshot is None:
                return result
            _, stamp = snapshot
            if settings:
                check_config()
            if isinstance(base, TaskDelivery) and not _return_matches(admin, base.returned):
                return dict(result, reason="return_changed")
            if item["revision"] != _revision(root, admin, ref, oid, stamp, marker):
                return result
        except _ERRORS:
            return result
        try:
            _git(repo, "worktree", "remove", "--", root)
            if (os.path.lexists(root) or os.path.lexists(admin)
                    or any(Path(r["worktree"]) == root for r in _records(repo))):
                raise ValueError()
        except _ERRORS:
            return dict(result, status="failed", reason="removal_unconfirmed", released_bytes=None)
        # 删除失败的工作树仍须保留钩子。删除确认后才移除这一条精确引用。
        if settings:
            try:
                release_hooks()
            except _ERRORS:
                return dict(result, status="failed", reason="hook_reference_remaining", released_bytes=None)
        result.update(status="removed", reason="space_unmeasured", released_bytes=None)
        break
    return result


def cleanup(repo, base, items):
    """在 Git 公共目录的非阻塞互斥下重新核实完整预览，不接收路径作为执行依据。"""
    directory = None
    try:
        directory = os.open(_common(repo), os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        results = []
        stopped = False
        for item in items:
            if stopped:
                results.append(dict(resource_id=item["resource_id"], status="retained",
                                    reason="previous_failure", estimated_bytes=item["estimated_bytes"],
                                    released_bytes=0))
                continue
            try:
                with ExitStack() as stack:
                    result = _remove(repo, base, item, stack)
                results.append(result)
                stopped = results[-1]["status"] == "failed"
            except _ERRORS:
                stopped = True
                results.append(dict(resource_id=item["resource_id"], status="failed",
                                    reason="cleanup_unconfirmed", estimated_bytes=item["estimated_bytes"], released_bytes=None))
        return results
    except _ERRORS:
        return [dict(resource_id=item["resource_id"], status="retained",
                     reason="lock_unavailable", estimated_bytes=item["estimated_bytes"], released_bytes=0) for item in items]
    finally:
        if directory is not None:
            os.close(directory)
