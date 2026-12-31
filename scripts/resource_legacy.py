"""仅检查显式指定的私有父目录及本项目直接关联工作树中的历史资源。"""

from contextlib import ExitStack
import fcntl
import hashlib
import os
from pathlib import Path
import re
import stat
import subprocess


_RELEASE = "exclusive-disposable-gocache"


def _git(repo, *args):
    return subprocess.run(
        ["git", *args], cwd=repo, capture_output=True, timeout=5, check=True,
        env={k: v for k, v in os.environ.items() if not k.startswith("GIT_")},
    ).stdout


_KINDS = {
    **dict.fromkeys((".gocache", "gocache", "go-cache", "go-build"), "legacy-go-cache"),
    **dict.fromkeys((".venv", "venv"), "legacy-venv"),
    **dict.fromkeys(("build", "dist", "bin", "relaygauge"), "legacy-build"),
}


def _candidates(repo, root):
    if (not root.is_absolute() or ".." in root.parts or root.resolve(strict=True) != root
            or root == Path.home() or root.parent == root
            or root.stat().st_uid != os.getuid() or root.stat().st_mode & 0o077):
        raise ValueError
    records = _git(repo, "worktree", "list", "--porcelain", "-z").split(b"\0\0")
    places = {root: None}
    for record in records[1:]:
        if not record.startswith(b"worktree "):
            continue
        path = Path(os.fsdecode(record.split(b"\0", 1)[0][9:]))
        if path == root or path.parent == root:
            places[path] = record
    for path, linked in places.items():
        if not path.is_symlink() and path.is_dir():
            for name in _KINDS:
                if os.path.lexists(path / name):
                    yield path / name, linked


_DIRECTORY = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
_README = (
    b'This directory holds cached build artifacts from the Go build system.\n'
    b'Run "go clean -cache" if the directory is getting too large.\n'
    b'Run "go clean -fuzzcache" to delete the fuzz cache.\n'
    b'See go.dev to learn more about Go.\n'
)


class _Protected(Exception):
    pass


def _verify_tree(repo, root, cache, record):
    tree = cache.parent
    top, common = map(Path, os.fsdecode(_git(
        repo, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")).splitlines())
    if (top != repo.resolve() or common.resolve(strict=True) != common or tree.resolve(strict=True) != tree
            or not stat.S_ISREG((tree / ".git").lstat().st_mode) or tree.stat().st_uid != os.getuid()):
        raise ValueError
    # 不在未经核实的工作树中运行 Git。核对 common dir 下的双向指针。
    gitfile = tree / ".git"
    raw = gitfile.read_bytes()
    admin = Path(os.fsdecode(raw.removeprefix(b"gitdir: ").rstrip(b"\n")))
    if (admin.parent != common / "worktrees" or admin.resolve(strict=True) != admin
            or raw != b"gitdir: " + os.fsencode(admin) + b"\n"
            or (admin / "gitdir").read_bytes() != os.fsencode(gitfile) + b"\n"
            or (admin / "commondir").read_bytes() != b"../..\n"):
        raise ValueError
    if (any(field.startswith((b"locked", b"prunable")) for field in record.split(b"\0"))
            or any(os.path.lexists(p / ".keep") for p in (tree, root, cache))
            or _git(repo, f"--git-dir={admin}", f"--work-tree={tree}", "ls-files", "-z", "--", cache.name)
            or _git(repo, f"--git-dir={admin}", "ls-tree", "-z", "HEAD", "--", cache.name)):
        raise _Protected
    return admin


def _open(stack, parent, name):
    fd = os.open(name, _DIRECTORY, dir_fd=parent)
    stack.callback(os.close, fd)
    return fd


def _stamp(info):
    return (info.st_dev, info.st_ino, info.st_ctime_ns, info.st_mtime_ns, info.st_size, info.st_mode)


def _stat(parent, name):
    return os.stat(name, dir_fd=parent, follow_symlinks=False)


def _verify_file(parent, name, info, outputs, references):
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise ValueError
    with os.fdopen(os.open(name, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=parent), "rb") as f:
        if _stamp(os.fstat(f.fileno())) != _stamp(info):
            raise ValueError
        if name == "README":
            if f.read(len(_README) + 1) != _README:
                raise ValueError
        elif name == "trim.txt":
            if not re.fullmatch(rb"[0-9]{1,12}", f.read(13)):
                raise ValueError
        elif name.endswith("-a"):
            # Go disk cache v1: action id, output id, byte length, timestamp.
            if info.st_size != 175:
                raise ValueError
            data = f.read(176)
            version, action, key, size, timestamp = data.split()
            if (version != b"v1" or action != name[:64].encode()
                    or not re.fullmatch(rb"[0-9a-f]{64}", key)
                    or not size.isdigit() or not timestamp.isdigit()
                    or data != b"v1 %s %s %20d %20d\n" % (action, key, int(size), int(timestamp))):
                raise ValueError
            references.add((key.decode(), int(size)))
        else:
            digest = hashlib.sha256()
            for chunk in iter(lambda: f.read(1024 * 1024), b""):
                digest.update(chunk)
            if digest.hexdigest() != name[:64]:
                raise ValueError
            outputs.add((name[:64], info.st_size))
        if _stamp(os.fstat(f.fileno())) != _stamp(info):
            raise ValueError


def _snapshot(fd):
    # 只接受两层内容；不递归探索未知子树，也不允许未被索引引用的数据。
    base = os.fstat(fd)
    outputs, references = set(), set()
    entries = {}
    total = base.st_blocks * 512
    for name in sorted(os.listdir(fd)):
        info = _stat(fd, name)
        entries[name] = _stamp(info)
        total += info.st_blocks * 512
        if info.st_uid != os.getuid() or info.st_dev != base.st_dev or info.st_mode & 0o022:
            raise ValueError
        if name in ("README", "trim.txt"):
            _verify_file(fd, name, info, outputs, references)
            continue
        if not re.fullmatch("[0-9a-f]{2}", name):
            raise ValueError
        with ExitStack() as stack:
            sub = _open(stack, fd, name)
            if _stamp(os.fstat(sub)) != entries[name]:
                raise ValueError
            for leaf in sorted(os.listdir(sub)):
                if not re.fullmatch(name + "[0-9a-f]{62}-[ad]", leaf):
                    raise ValueError
                child = _stat(sub, leaf)
                if child.st_uid != os.getuid() or child.st_dev != base.st_dev or child.st_mode & 0o022:
                    raise ValueError
                _verify_file(sub, leaf, child, outputs, references)
                entries[name + "/" + leaf] = _stamp(child)
                total += child.st_blocks * 512
            if _stamp(os.fstat(sub)) != entries[name]:
                raise ValueError
    if not outputs or outputs != references or "README" not in entries or _stamp(os.fstat(fd)) != _stamp(base):
        raise ValueError
    return total, entries


class _Unverified(Exception):
    pass


def _release(stack, admin, cache, fd):
    # 独立于缓存和检出内容的人工移交凭据，不由发现/清理过程推断或创建。
    # 仅限原任务确认已停用、不共享、无保留需求，之后不得脱锁复用。
    # 关联树 Git 管理目录下 0600 文件 exclusive-disposable-gocache：
    # 十进制 dev:ino:ctime_ns、空格、缓存目录 basename、换行。
    info = os.fstat(fd)
    if info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise _Unverified
    expected = f"{info.st_dev}:{info.st_ino}:{info.st_ctime_ns} ".encode() + os.fsencode(cache.name) + b"\n"
    base = _open(stack, None, admin)
    name = _RELEASE
    try:
        marker = _stat(base, name)
        if (not stat.S_ISREG(marker.st_mode) or marker.st_nlink != 1
                or marker.st_uid != os.getuid() or stat.S_IMODE(marker.st_mode) != 0o600):
            raise _Unverified
        token = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=base)
        stack.callback(os.close, token)
        fcntl.flock(token, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if os.read(token, len(expected) + 1) != expected or _stamp(os.fstat(token)) != _stamp(marker):
            raise _Unverified
    except FileNotFoundError:
        raise _Unverified from None
    return _stamp(marker)


_ERRORS = (OSError, ValueError, RuntimeError, subprocess.SubprocessError)


def _row(path, kind, reason):
    return dict(resource_id=hashlib.sha256(os.fsencode(path)).hexdigest()[:32],
                task_id=None, run_id=None, kind=kind, ownership="unknown",
                status="unknown", reason=reason, estimated_bytes=None)


def _occupied(cache, fd):
    # 文件锁和停用移交是前置条件。另以同用户可见的进程引用否决回收，
    # 不读取命令行，不输出进程信息，不能用它代替移交。
    for process in Path("/proc").iterdir():
        if not process.name.isdecimal():
            continue
        try:
            if process.stat().st_uid != os.getuid():
                continue
            links = [process / "cwd", process / "exe", *(process / "fd").iterdir()]
        except (FileNotFoundError, PermissionError, ProcessLookupError):
            continue
        try:
            with (process / "environ").open("rb") as stream:
                for field in stream.read().split(b"\0"):
                    if field.startswith(b"GOCACHE=/") and Path(os.fsdecode(field[8:])).resolve() == cache:
                        return True
        except (FileNotFoundError, PermissionError, ProcessLookupError):
            pass
        for link in links:
            if process.name == str(os.getpid()) and link.name == str(fd):
                continue
            try:
                value = os.readlink(link)
            except (FileNotFoundError, PermissionError, ProcessLookupError):
                continue
            if value == str(cache) or value.startswith(str(cache) + "/"):
                return True
    return False


def _mounted(cache):
    # st_dev 不能识别同文件系统的绑定挂载。
    target = os.fsencode(cache)
    with open("/proc/self/mountinfo", "rb") as mounts:
        for line in mounts:
            point = re.sub(rb"\\([0-7]{3})", lambda m: bytes([int(m[1], 8)]), line.split()[4])
            if point == target or point.startswith(target + b"/"):
                return True
    return False


def _configured(cache):
    xdg = Path(os.getenv("XDG_CACHE_HOME") or Path.home() / ".cache")
    paths = [xdg / "go-build", Path.home() / ".cache/go-build"]
    paths.extend(Path(os.environ[k]) for k in ("GOCACHE", "GOMODCACHE") if os.environ.get(k))
    return any(path == cache or cache in path.parents or path in cache.parents
               for path in map(Path.resolve, paths))


def _inspect(stack, repo, root, cache, linked):
    row = _row(cache, _KINDS[cache.name], "无法核实关联工作树归属")
    if row["kind"] != "legacy-go-cache":
        row.update(reason="历史环境或产物无法证明可再生且独占，保留")
    elif linked is not None:
        try:
            admin = _verify_tree(repo, root, cache, linked)
            parent = _open(stack, None, cache.parent)
            fd = _open(stack, parent, cache.name)
            if os.fstat(fd).st_dev != os.fstat(parent).st_dev or _mounted(cache):
                raise _Protected
            if _configured(cache):
                row.update(status="protected", reason="可能是当前或共享缓存")
                return row, None
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            marker = _release(stack, admin, cache, fd)
            base = _stamp(os.fstat(fd))
            size, entries = _snapshot(fd)
            identity = (root, _stamp(root.stat())[:2], _stamp(os.fstat(parent))[:2],
                        admin, linked, marker, base)
            digest = hashlib.sha256()
            for value in identity:
                digest.update(repr(value).encode())
            for pair in entries.items():
                digest.update(repr(pair).encode())
            fingerprint = digest.hexdigest()
            if _occupied(cache, fd):
                raise BlockingIOError
            # 全量校验可能耗时；交出持锁 fd 前再次核对路径、授权、Git 和保留条件。
            if (not os.path.samestat(os.fstat(parent), cache.parent.lstat())
                    or _stamp(cache.lstat()) != base or _mounted(cache)
                    or _stamp((admin / _RELEASE).lstat()) != marker
                    or _verify_tree(repo, root, cache, linked) != admin
                    or (cache, linked) not in _candidates(repo, root)):
                raise _Unverified
            row.update(status="eligible", ownership="exclusive", estimated_bytes=size, fingerprint=fingerprint,
                       reason="关联树已移交独占可删除的 Go 编译缓存，内容已核验")
            return row, (parent, fd, entries)
        except BlockingIOError:
            row.update(status="busy", reason="锁冲突或仍有进程占用")
        except _Unverified:
            row.update(reason="缺少绑定当前缓存实例的独占可删除移交凭据")
        except _Protected:
            row.update(status="protected", reason="工作树锁定、挂载点、保留标记或版本控制内容")
        except _ERRORS:
            row.update(status="protected", reason="无法核实工作树、链接或 Go 缓存白名单")
    return row, None


def preview(repo: Path, root: Path) -> list[dict]:
    rows = []
    try:
        for cache, linked in _candidates(repo, root):
            with ExitStack() as stack:
                row, _ = _inspect(stack, repo, root, cache, linked)
                rows.append(row)
    except _ERRORS:
        return [_row(root, "legacy-scope", "无法核实项目私有父目录")]
    return rows


def _result(row, status, reason):
    result = {k: row[k] for k in ("resource_id", "task_id", "run_id", "kind", "estimated_bytes")}
    retained = status == "retained"
    result.update(status=status, reason=reason, actual_bytes=0 if retained else None,
                  actual_reason="未删除" if retained else "无法单独测量实际释放空间")
    return result


def _remove(row, cache, parent, fd, entries):
    changed = False
    try:
        names = sorted(os.listdir(fd))
        if set(names) != {k for k in entries if "/" not in k}:
            raise ValueError
        for name in names:
            if (not os.path.samestat(os.fstat(fd), _stat(parent, cache.name))
                    or not os.path.samestat(os.fstat(parent), cache.parent.lstat())
                    or _stamp(_stat(fd, name)) != entries[name]):
                raise ValueError
            if name in ("README", "trim.txt"):
                os.unlink(name, dir_fd=fd)
            else:
                with ExitStack() as stack:
                    sub = _open(stack, fd, name)
                    if _stamp(os.fstat(sub)) != entries[name]:
                        raise ValueError
                    for leaf in os.listdir(sub):
                        if _stamp(_stat(sub, leaf)) != entries[name + "/" + leaf]:
                            raise ValueError
                        os.unlink(leaf, dir_fd=sub)
                        changed = True
                    if not os.path.samestat(os.fstat(sub), _stat(fd, name)):
                        raise ValueError
                    os.rmdir(name, dir_fd=fd)
            changed = True
        if not os.path.samestat(os.fstat(fd), _stat(parent, cache.name)):
            raise ValueError
        os.rmdir(cache.name, dir_fd=parent)
    except (OSError, ValueError, KeyError):
        return _result(row, "partial" if changed else "failed", "目录变化或删除失败，需重新核实")
    return _result(row, "removed", "已移除独占历史编译缓存")


def _cleanup_one(repo, root, item):
    key = item.get("resource_id") if isinstance(item, dict) else None
    fallback = _row(root, "legacy-scope", "无效预览")
    if isinstance(key, str) and re.fullmatch("[0-9a-f]{32}", key):
        fallback["resource_id"] = key
        try:
            for cache, linked in _candidates(repo, root):
                if hashlib.sha256(os.fsencode(cache)).hexdigest()[:32] != key:
                    continue
                with ExitStack() as stack:
                    row, target = _inspect(stack, repo, root, cache, linked)
                    if not target or row != item:
                        reason = "预览已失效" if target else row["reason"]
                        return _result(row, "retained", reason)
                    return _remove(row, cache, *target)
        except _ERRORS:
            pass
    return _result(fallback, "retained", "目标不存在或无法核实预览")


def cleanup(repo: Path, root: Path, items) -> list[dict]:
    """只执行仍与完整预览条目匹配的操作，永不把传入的条目作为路径。"""
    return [_cleanup_one(repo, root, item) for item in items]
