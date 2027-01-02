"""核对已有工作树、修改摘要和任务钩子配置。"""

import hashlib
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


# 旧任务标记仅用于识别需要保留的目录。
_RELEASE = "relay-gauge-release.json"
RETURN_MARKER = "relay-gauge-return.json"
TASK_MARKER = "relay-gauge-task.json"
EXTERNAL_MARKER = "relay-gauge-external.json"
MAIN = "refs/remotes/origin/main"


def task_binding(task_id, admin, branch, origin):
    info = admin.lstat()
    return _id(task_id, admin, info.st_dev, info.st_ino, branch, origin)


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


def _task_settings(root, admin):
    """只认安装器的原始内容及当前工作树的唯一引用，文件名本身不构成授权。"""
    import security_hooks

    settings = admin / "relaygauge-security.config"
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


def _hook_update(repo, settings, stack):
    """仅为已有工作树安装独立配置段，持锁核实所有配置引用。"""
    import repair_security_hooks as hooks

    admin = settings.parent
    config = _common(repo) / "config"
    if (admin.parent != config.parent / "worktrees" or re.search(r'[\n\r*?\[\]"\\#;]', str(admin))
            or any(name in os.environ for name in ("GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE",
                                                    "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT"))):
        raise ValueError
    locks = [stack.enter_context(hooks.git_lock(config, "共享配置"))]
    # 仅在仓库已启用独立配置时使用它，引用随 Git 管理目录一起消失。
    if _git(repo, "config", "--local", "--bool", "--default=false", "extensions.worktreeConfig") == b"true\n":
        config = admin / "config.worktree"
        locks.append(stack.enter_context(hooks.git_lock(config, "工作树配置")))
    try:
        info = _owned(config)
    except FileNotFoundError:
        if config.parent != admin:
            raise
        info = None
    if info and (info.st_mode & 0o7002 or not info.st_mode & stat.S_IWUSR or info.st_gid != os.getegid()
                 or os.listxattr(config) or os.listxattr(config.parent)):
        raise ValueError
    original = config.read_bytes() if info else b""
    block = os.fsencode(f'[includeIf "gitdir:{admin}"]\n\tpath = {settings}\n')
    if (original and not original.endswith(b"\n")) or os.path.lexists(settings):
        raise ValueError
    updated = original + block
    # 由 Git 自己解析，拒绝续行、同节追加字段或任何其他配置语义变化。
    entries = _config_entries(updated)
    expected = os.fsencode(f"includeif.gitdir:{admin}.path\n{settings}")
    if entries.count(expected) != 1 or [e for e in entries if e != expected] != _config_entries(original):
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
        hooks.verify_locks(locks)
        if info is None:
            if os.path.lexists(config):
                raise ValueError
        elif _owned(config).st_ctime_ns != info.st_ctime_ns or not hooks.unchanged(config, info, original):
            raise ValueError

    def verify():
        try:
            hooks.worktree_state(config, settings, admin / "modelcheck-security.config", repo,
                                 installing=True, watch=watch)
        except hooks.Refused as error:
            raise ValueError from error
        check()

    def apply():
        check()
        if info is None:
            hooks.publish(config, updated, 0o600)
        else:
            hooks.publish(config, updated, stat.S_IMODE(info.st_mode), (info, original), preserve_group=True)

    return verify, apply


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
