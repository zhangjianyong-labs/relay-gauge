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


def _git(repo, *args):
    env = dict(PATH=os.environ["PATH"], GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
               GIT_NO_REPLACE_OBJECTS="1", GIT_OPTIONAL_LOCKS="0", GIT_NO_LAZY_FETCH="1",
               GIT_ALLOW_PROTOCOL="")
    return subprocess.check_output(
        ["git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.devnull, *args],
        cwd=repo, env=env, timeout=15, stderr=subprocess.DEVNULL)


def _id(*parts):
    return hashlib.sha256(os.fsencode(repr(parts))).hexdigest()


def _records(repo):
    for data in _git(repo, "worktree", "list", "--porcelain", "-z").split(b"\0\0"):
        if data:
            yield dict(field.partition(" ")[::2] for field in os.fsdecode(data).split("\0"))


def _inventory(repo):
    return [_id(ref) for ref in _git(repo, "for-each-ref", "--format=%(refname)", "refs/heads").splitlines()]


_RELEASE = "relay-gauge-release.json"
TASK_MARKER = "relay-gauge-task.json"
MAIN = "refs/remotes/origin/main"


@dataclass(frozen=True)
class TaskDelivery:
    """仅供 task finish 的当次联合复核使用，手工预览不接受这种授权。"""
    root: Path
    branch: str
    origin: str
    head: str
    merge: str


def task_binding(task_id, admin, branch, origin):
    info = admin.lstat()
    return _id(task_id, admin, info.st_dev, info.st_ino, branch, origin)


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


def _usage(root, admin, guard=None):
    """同用户进程：不能读取活动进程时不证明闲置，仍继续找确定的占用。"""
    roots = (os.fsencode(root), os.fsencode(admin))
    prefixes = tuple(path + b"/" for path in roots)

    def inside(path):
        path = path.removesuffix(b" (deleted)")
        return path in roots or path.startswith(prefixes)

    pids = os.listdir("/proc")
    uncertain = str(os.getpid()) not in pids
    for pid in pids:
        if not pid.isdigit():
            continue
        proc = Path("/proc") / pid
        try:
            if proc.stat().st_uid != os.getuid():
                continue
            if (proc / "stat").read_bytes().rpartition(b") ")[2].startswith(b"Z "):
                continue
            if inside(os.fsencode(os.readlink(proc / "cwd"))):
                return "busy"
            for fd in os.listdir(proc / "fd"):
                if pid == str(os.getpid()) and fd == str(guard):
                    continue
                try:
                    if inside(os.fsencode(os.readlink(proc / "fd" / fd))):
                        return "busy"
                except FileNotFoundError:
                    continue
            with (proc / "maps").open("rb") as maps:
                for line in maps:
                    fields = line.rstrip(b"\n").split(None, 5)
                    if len(fields) == 6 and inside(fields[5].replace(b"\\012", b"\n")):
                        return "busy"
        except (FileNotFoundError, ProcessLookupError):
            if proc.exists():
                uncertain = True
        except OSError:
            uncertain = True
    return "unknown" if uncertain else "idle"


def _admin_safe(admin, marker):
    allowed = {"HEAD", "ORIG_HEAD", "gitdir", "commondir", "index", "COMMIT_EDITMSG",
               "FETCH_HEAD", "logs/HEAD", marker.name}
    pending = [admin]
    while pending:
        for entry in pending.pop().iterdir():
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
    digest = hashlib.new("sha1" if len(oid) == 40 else "sha256", usedforsecurity=False)
    digest.update(b"blob %d\0" % info.st_size)
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as file:
        if not os.path.samestat(info, os.fstat(file.fileno())):
            return False
        for chunk in iter(lambda: file.read(131072), b""):
            digest.update(chunk)
        return (digest.hexdigest().encode() == oid
                and os.fstat(file.fileno()).st_ctime_ns == info.st_ctime_ns)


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
    return _id(ref, oid, stamp, _owned(marker).st_ctime_ns, admin.stat().st_ctime_ns,
               root.stat().st_ctime_ns, (admin / "index").stat().st_ctime_ns,
               (admin / "HEAD").stat().st_ctime_ns)


def _inspect(repo, common, record, base, selected):
    root = Path(record["worktree"])
    admin = _admin(common, root)
    identity = _id(str(root), root.stat().st_dev, root.stat().st_ino, str(admin), admin.stat().st_dev,
                   admin.stat().st_ino, (root / ".git").stat().st_ctime_ns, record["HEAD"], record.get("branch"))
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
    if (_git(root, "diff-index", "--cached", "--raw", "--no-ext-diff", "--ignore-submodules=none",
             record["HEAD"], "--") or
            any(line and not line.startswith(b"H ") for line in _git(root, "ls-files", "-v", "-z").split(b"\0"))):
        return dict(item, status="protected", reason="unsaved")
    usage = _usage(root, admin)
    if usage != "idle":
        return dict(item, status=usage, reason="active" if usage == "busy" else "usage_unverified")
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
            return dict(result, reason=current["reason"])
        if current != item:
            continue
        try:
            guard = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            stack.callback(os.close, guard)
            fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
            admin = _admin(_common(repo), root)
            marker = admin / (TASK_MARKER if isinstance(base, TaskDelivery) else _RELEASE)
            head = _git(root, "rev-parse", "--verify", "HEAD")
            if _usage(root, admin, guard) != "idle" or not _admin_safe(admin, marker):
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
            # 占用与引用查询期间子目录可能新增忽略文件，不能复用之前的内容快照。
            # 最后核对完整内容，再通过 revision 确认授权仍有效。
            def final_check():
                return (_usage(root, admin, guard) == "idle" and _mount_safe(root, admin)
                        and os.path.samestat(root.lstat(), os.fstat(guard)))

            snapshot = _snapshot(root, head.strip().decode(), final_check)
            if snapshot is None:
                return result
            _, stamp = snapshot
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
                    results.append(_remove(repo, base, item, stack))
                stopped = results[-1]["status"] == "failed"
            except _ERRORS:
                results.append(dict(resource_id=item["resource_id"], status="retained",
                                    reason="unverified", estimated_bytes=item["estimated_bytes"], released_bytes=0))
        return results
    except _ERRORS:
        return [dict(resource_id=item["resource_id"], status="retained",
                     reason="lock_unavailable", estimated_bytes=item["estimated_bytes"], released_bytes=0) for item in items]
    finally:
        if directory is not None:
            os.close(directory)
