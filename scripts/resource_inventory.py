"""本机测试资源的只读盘点与独占租约。只管理本模块新建的可再生临时目录。"""

import argparse
from contextlib import contextmanager, ExitStack
from dataclasses import dataclass
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import uuid


ROOT = "relay-gauge-runs"
OWNER_FILE = ".run-owner"
KINDS = {"scratch", "test-instance", "browser-profile", "script", "log"}
SHARED = {"build-cache", "module-cache", "dependency", "browser"}
REFERENCES = SHARED | {"worktree", "process", "report", "evidence", "user-data", "backup"}
IDENTIFIER = re.compile("[0-9a-f]{32}")
DIRECTORY = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


@dataclass(frozen=True)
class Lease:
    path: Path
    fd: int
    parent_fd: int
    resource_id: str
    run_id: str
    task_id: str
    snapshot: dict = None
    retiring: str = None
    marker: os.stat_result = None
    marker_only: bool = False


def _opaque(value):
    return hashlib.sha256(os.fsencode(value)).hexdigest()[:32]


def _resource_id(record):
    # 目录名绑定不可变的登记字段，避免原位改写任务、类型或引用后仍被接纳。
    fields = {k: record[k] for k in ("task_id", "run_id", "kind", "references", "nonce")}
    return _opaque(json.dumps(fields, sort_keys=True))


def _identity(fd):
    info = os.fstat(fd)
    return [info.st_dev, info.st_ino]


def _open(stack, name, flags, parent=None, mode=0o600):
    fd = os.open(name, flags, mode, dir_fd=parent)
    stack.callback(os.close, fd)
    return fd


def _private(fd):
    info = os.fstat(fd)
    if info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise ValueError


def _mount(fd):
    # st_dev 不能区分同一文件系统上的绑定挂载。
    with open(f"/proc/self/fdinfo/{fd}", "rb") as info:
        for line in info:
            if line.startswith(b"mnt_id:"):
                return int(line.split(b":", 1)[1])
    raise ValueError


def common_dir(repo):
    # 不继承指向其他项目的 GIT_DIR、GIT_COMMON_DIR 等覆盖项。
    result = subprocess.run(
        ["git", "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir"],
        cwd=repo, env={k: v for k, v in os.environ.items() if not k.startswith("GIT_")},
        capture_output=True, check=True, timeout=5)
    top, common = map(Path, os.fsdecode(result.stdout).splitlines())
    if top != Path(repo).resolve() or not common.is_absolute() or common.resolve() != common:
        raise ValueError
    return common


def _root(stack, repo, create=False):
    common = common_dir(repo)
    base = _open(stack, common, DIRECTORY)
    if create:
        try:
            os.mkdir(ROOT, 0o700, dir_fd=base)
        except FileExistsError:
            pass
    try:
        root = _open(stack, ROOT, DIRECTORY, base)
    except FileNotFoundError:
        return None
    _private(root)
    if _mount(root) != _mount(base):
        raise ValueError
    return common / ROOT, root, _identity(base)


def worktree_id(root):
    """路径复用后，新工作树不能继承旧租约。调用方传入已核实的绝对路径。"""
    info = root.lstat()
    pointer = (root / ".git").lstat()
    stamp = pointer.st_ctime_ns if stat.S_ISREG(pointer.st_mode) else None
    return _opaque(repr((root, info.st_dev, info.st_ino, stamp)))


@contextmanager
def managed_run(repo=Path("."), task_id=None, run_id=None, kind="scratch", *, references=None):
    """登记且锁住全新目录；调用方须让使用目录的子进程持有 fd 或在释放前等待其退出。"""
    with ExitStack() as stack:
        try:
            run = uuid.uuid4().hex if run_id is None else run_id
            if kind not in KINDS or not IDENTIFIER.fullmatch(run):
                raise ValueError
            root = Path(repo).resolve()
            # 与工作树移除共用目录锁，允许并行测试，收尾期间拒绝新租约。
            guard = _open(stack, root, DIRECTORY)
            fcntl.flock(guard, fcntl.LOCK_SH | fcntl.LOCK_NB)
            if not os.path.samestat(os.fstat(guard), root.lstat()):
                raise ValueError
            task = worktree_id(root) if task_id is None else _opaque(task_id)
            if references is None:
                references = {}
            if not isinstance(references, dict) or not references.keys() <= REFERENCES:
                raise ValueError
            refs = {key: _opaque(key.encode() + b"\0" + os.fsencode(value))
                    for key, value in references.items()}
            path, parent, project = _root(stack, repo, create=True)
            record = dict(task_id=task, run_id=run, kind=kind, references=refs, nonce=uuid.uuid4().hex)
            name = _resource_id(record)
            os.mkdir(name, 0o700, dir_fd=parent)
            fd = _open(stack, name, DIRECTORY, parent)
            _private(fd)
            if _mount(fd) != _mount(parent):
                raise ValueError
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with ExitStack() as files:
                marker = _open(files, OWNER_FILE, os.O_WRONLY | os.O_CREAT | os.O_EXCL, fd)
                record["binding"] = [project, _identity(parent), _identity(fd), _identity(marker)]
                data = json.dumps(record).encode()
                if os.write(marker, data) != len(data):
                    raise OSError
        except (OSError, ValueError, TypeError, subprocess.SubprocessError):
            raise RuntimeError("无法登记私有运行目录，请检查仓库、权限和运行参数") from None
        yield Lease(path / name, fd, parent, name, run, task)


def _pending(parent, names):
    """旧版使用随机暂存名；只作候选索引，_owner 仍须验证全部绑定。"""
    pending = {}
    for name in names:
        if not re.fullmatch(r"\.retiring-[0-9a-f]{32}", name):
            continue
        try:
            with ExitStack() as stack:
                fd = _open(stack, name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, parent)
                _private(fd)
                if not stat.S_ISREG(os.fstat(fd).st_mode) or _mount(fd) != _mount(parent):
                    continue
                key = _resource_id(json.loads(os.read(fd, 2049)))
                pending[key] = name if key not in pending else None
        except (OSError, ValueError, KeyError, TypeError, RecursionError):
            continue
    return pending


def _owner(fd, parent, project, name, retiring, marker_only):
    _private(fd)
    with ExitStack() as stack:
        marker = _open(stack, retiring or OWNER_FILE, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                       parent if retiring else fd)
        _private(marker)
        info = os.fstat(marker)
        if not stat.S_ISREG(info.st_mode) or info.st_size > 2048 or _mount(marker) != _mount(fd):
            raise ValueError
        links = 1
        if retiring and not marker_only:
            # 仅恢复清空后的两个中断点：同一登记文件的双链接，或仅剩暂存链接。
            names = os.listdir(fd)
            if names:
                if names != [OWNER_FILE] or not os.path.samestat(
                        info, os.stat(OWNER_FILE, dir_fd=fd, follow_symlinks=False)):
                    raise ValueError
                links = 2
        if info.st_nlink != links:
            raise ValueError
        record = json.loads(os.read(marker, 2049))
        binding = record["binding"]
        if not isinstance(binding, list) or len(binding) != 4:
            raise ValueError
        if (binding[:2] != [project, _identity(parent)] or binding[3] != _identity(marker)
                or (not marker_only and binding[2] != _identity(fd))
                or (marker_only and not os.path.samestat(info, os.fstat(fd)))
                or _resource_id(record) != name or record["kind"] not in KINDS
                or not all(IDENTIFIER.fullmatch(record[key]) for key in ("task_id", "run_id"))):
            raise ValueError
        refs = record["references"]
        if (not isinstance(refs, dict) or not refs.keys() <= REFERENCES
                or not all(IDENTIFIER.fullmatch(value) for value in refs.values())):
            raise ValueError
        return dict(resource_id=name, task_id=record["task_id"], run_id=record["run_id"],
                    kind=record["kind"], references=refs), info


def _unknown(name):
    return dict(resource_id=_opaque(name), task_id=None, run_id=None, kind="unverified",
                ownership="unknown", status="unknown", reason="无法核实私有目录或登记身份", estimated_bytes=None)


class _Protected(Exception):
    pass


# 仅用于否决，名称不是可再生性或项目归属的证明。
RETAIN = re.compile(r"(^|[._-])(keep|retain|protected|evidence|formal|reports?|backup|user[._-]?data|git)([._-]|$)", re.I)


def _snapshot(fd, snapshot, marker, retiring):
    mount = _mount(fd)
    digest = hashlib.sha256()

    if retiring:
        digest.update(os.fsencode(retiring) + _stamp(marker))

    def visit(directory, info, entries):
        total = info.st_blocks * 512
        for name in sorted(os.listdir(directory)):
            if RETAIN.search(name):
                raise _Protected
            child = os.stat(name, dir_fd=directory, follow_symlinks=False)
            if child.st_dev != info.st_dev or child.st_uid != os.getuid():
                raise ValueError
            if directory == fd and name == OWNER_FILE and _stamp(child) != _stamp(marker):
                raise ValueError
            digest.update(os.fsencode(name) + b"\0")
            digest.update(_stamp(child))
            children = {} if entries is not None and stat.S_ISDIR(child.st_mode) else None
            if entries is not None:
                entries[name] = (child, children)
            if stat.S_ISDIR(child.st_mode):
                with ExitStack() as stack:
                    nested = _open(stack, name, DIRECTORY, directory)
                    if _mount(nested) != mount:
                        raise ValueError
                    total += visit(nested, child, children)
            elif stat.S_ISREG(child.st_mode) and (
                    child.st_nlink == 1 or directory == fd and name == OWNER_FILE and retiring):
                with ExitStack() as stack:
                    file_fd = _open(stack, name, os.O_PATH | os.O_NOFOLLOW, directory)
                    if _mount(file_fd) != mount or _stamp(os.fstat(file_fd)) != _stamp(child):
                        raise ValueError
                total += child.st_blocks * 512
            else:
                raise ValueError
        if _stamp(os.fstat(directory)) != _stamp(info):
            raise ValueError
        return total

    info = os.fstat(fd)
    digest.update(_stamp(info))
    size = visit(fd, info, snapshot)
    if retiring and marker.st_nlink == 1:
        size += marker.st_blocks * 512
    return size, digest.hexdigest()


def _stamp(info):
    return repr((info.st_dev, info.st_ino, info.st_ctime_ns, info.st_mtime_ns,
                 info.st_mode, info.st_size, info.st_nlink)).encode()


def _occupied(path, fd):
    """租约是受管使用者的强制协议；可见进程引用提供额外否决，不以进程列表判闲。

    同用户的其他沙箱进程也可能不允许读链接；不可见的引用不能替代传递租约。
    """
    prefix = str(path) + "/"
    own = str(os.getpid())
    for pid in os.listdir("/proc"):
        if not pid.isdecimal():
            continue
        try:
            process = "/proc/" + pid
            if os.stat(process).st_uid != os.getuid():
                continue
            links = ["cwd", "exe"] + ["fd/" + number for number in os.listdir(process + "/fd")]
        except (FileNotFoundError, PermissionError):
            continue
        for link in links:
            if pid == own and link == f"fd/{fd}":
                continue
            try:
                value = os.readlink(process + "/" + link)
            except (FileNotFoundError, PermissionError):
                continue
            if value == str(path) or value.startswith(prefix):
                return True
    return False


def _inspect(stack, root, name, pending, snapshot=None):
    path, parent, project = root
    if not IDENTIFIER.fullmatch(name):
        raise ValueError
    retiring = pending.get(name)
    marker_only = False
    try:
        fd = _open(stack, name, DIRECTORY, parent)
    except FileNotFoundError:
        # 目录已移除时只授权回收与资源编号、项目和自身 inode 绑定的暂存文件。
        if retiring != ".retiring-" + name:
            raise
        fd = _open(stack, retiring, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, parent)
        marker_only = True
    if _mount(fd) != _mount(parent):
        raise ValueError
    row, marker = _owner(fd, parent, project, name, retiring, marker_only)
    target_path = path / (retiring if marker_only else name)
    if marker_only:
        row["kind"] = "registration"
    row.update(ownership="exclusive", estimated_bytes=None)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        row.update(status="busy", reason="独占租约仍在使用")
    else:
        try:
            if _occupied(target_path, fd):
                row.update(status="busy", reason="仍有进程占用运行目录或文件")
            else:
                if marker_only:
                    size = marker.st_blocks * 512
                    fingerprint = hashlib.sha256(b"marker-only" + _stamp(marker)).hexdigest()
                else:
                    size, fingerprint = _snapshot(fd, snapshot, marker, retiring)
                try:
                    os.stat(".keep", dir_fd=parent, follow_symlinks=False)
                except FileNotFoundError:
                    row.update(status="eligible", estimated_bytes=size, fingerprint=fingerprint,
                               reason=("中断遗留登记已核验，仅移除暂存文件" if marker_only else
                                       "受管可再生目录，已取得独占租约且未发现占用"))
                else:
                    raise _Protected
        except _Protected:
            row.update(status="protected", reason="包含保留标记、证据或受保护内容")
        except (OSError, ValueError, RecursionError):
            row.update(status="unknown", reason="目录变化、链接或内容无法安全核实")
    return row, Lease(target_path, fd, parent, name, row["run_id"], row["task_id"],
                      snapshot, retiring, marker, marker_only)


@contextmanager
def claim(repo, item):
    """仅在原预览仍完全匹配时交出持锁目录或遗留登记；绝不使用输入中的路径。"""
    with ExitStack() as stack:
        target = None
        if isinstance(item, dict) and item.get("status") == "eligible":
            try:
                root = _root(stack, repo)
                if root:
                    pending = _pending(root[1], os.listdir(root[1]))
                    row, lease = _inspect(stack, root, item["resource_id"], pending, {})
                    if row == item:
                        target = lease
            except (OSError, ValueError, TypeError, KeyError, RecursionError, subprocess.SubprocessError):
                pass
        yield target


def inventory(repo=Path(".")):
    rows = []
    references = {}
    with ExitStack() as stack:
        try:
            root = _root(stack, repo)
            if not root:
                return []
            names = set(os.listdir(root[1])) - {".keep"}
            pending = _pending(root[1], names)
            for key, staged in pending.items():
                if staged and (key in names or staged == ".retiring-" + key):
                    names.discard(staged)
                    names.add(key)
            names = sorted(names)
        except (OSError, ValueError, subprocess.SubprocessError):
            return [_unknown(ROOT)]
        for name in names:
            with ExitStack() as entry:
                try:
                    row, _ = _inspect(entry, root, name, pending)
                except (OSError, ValueError, TypeError, KeyError, RecursionError):
                    row = _unknown(name)
                rows.append(row)
                for kind, key in row.get("references", {}).items():
                    shared = kind in SHARED
                    ref = references.setdefault((kind, key), dict(
                        resource_id=key, kind=kind, task_id=None, run_id=None, run_ids=[],
                        ownership="shared" if shared else "unknown", status="protected",
                        reason="跨轮共享依赖，不清理" if shared else "仅登记关联，不授权回收",
                        estimated_bytes=None))
                    if row["run_id"] not in ref["run_ids"]:
                        ref["run_ids"].append(row["run_id"])
    return rows + list(references.values())


def task_items(repo, task):
    """返回本任务的独占登记。无法排除遗漏时返回 None，区别于确认没有登记。"""
    rows = inventory(repo)
    if any(row["status"] == "unknown" and row.get("task_id") is None for row in rows):
        return None
    return [row for row in rows if row.get("task_id") == task]


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("list", "preview"), nargs="?", default="list")
    parser.parse_args()
    print(json.dumps(inventory(), ensure_ascii=False))
