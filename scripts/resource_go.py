"""本机 Go 编译缓存。每个 Git 公共目录独立，锁随使用者退出而释放。"""
from contextlib import contextmanager, ExitStack
import fcntl
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

from resource_inventory import common_dir

ROOT = "relay-gauge-go"
MARKER = ".project"
BUSY = "项目 Go 缓存正在使用，请等待构建、测试或维护结束后重试。"
UNSAFE = "无法核实项目 Go 缓存，请检查 Git 工作树、目录归属、链接、权限及可用空间。"


def paths(env):
    # 与 Go 的用户配置优先级一致，显式环境覆盖 GOENV。不运行可能下载工具链的命令。
    config = Path(env.get("XDG_CONFIG_HOME") or Path.home() / ".config")
    settings = Path(env.get("GOENV") or config / "go/env")
    options = {}
    if settings != Path("off") and settings.is_file():
        for line in settings.read_text().splitlines():
            key, _, value = line.partition("=")
            if key in ("GOCACHE", "GOPATH", "GOMODCACHE", "GOTMPDIR"):
                options[key] = value
    options.update({k: v for k, v in env.items() if v})
    cache = Path(env.get("XDG_CACHE_HOME") or Path.home() / ".cache")
    modules = (options.get("GOPATH") or str(Path.home() / "go")).split(os.pathsep)[0]
    paths = dict(go_cache=options.get("GOCACHE") or cache / "go-build",
                 module_cache=options.get("GOMODCACHE") or Path(modules) / "pkg/mod")
    if options.get("GOTMPDIR"):
        paths["go_temp"] = options["GOTMPDIR"]
    return paths


def identity(path):
    info = path.lstat()
    if (not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid()
            or stat.S_IMODE(info.st_mode) != 0o700):
        raise ValueError
    return f"{info.st_dev}:{info.st_ino}"


def initialize(cache):
    # 原子发布带有目录身份的缓存，并发首次使用者可共用胜出的一份。
    with tempfile.TemporaryDirectory(dir=cache.parent) as directory:
        fresh = Path(directory)
        (fresh / MARKER).write_text(identity(fresh))
        try:
            fresh.rename(cache)
        except OSError:
            if not cache.exists():
                raise


def acquire(stack, repo, env, *, create, exclusive=False):
    try:
        common = common_dir(repo)
        root = common / ROOT
        cache = root / "build"
        modules = Path(paths(env)["module_cache"]).resolve()
        if modules.is_relative_to(root) or root.is_relative_to(modules):
            raise RuntimeError("项目编译缓存与模块缓存重叠，请核对 GOMODCACHE 和 GOPATH。")
        if create:
            root.mkdir(mode=0o700, exist_ok=True)
        elif not os.path.lexists(root):
            return cache, None
        identity(root)
        fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        stack.callback(os.close, fd)
        try:
            fcntl.flock(fd, (fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH) | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError(BUSY) from None
        if not os.path.samestat(root.lstat(), os.fstat(fd)) or root.stat().st_dev != common.stat().st_dev:
            raise ValueError
        if any(os.path.lexists(root / name) for name in ("partial", "recovery")):
            raise RuntimeError("上次维护中断，请核对 recovery、partial 及 build，恢复完整目录后重试。")
        if create and not os.path.lexists(cache):
            initialize(cache)
        if os.path.lexists(cache):
            stamp = identity(cache)
            marker = cache / MARKER
            info = marker.lstat()
            if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_size != len(stamp)
                    or info.st_uid != os.getuid() or marker.read_text() != stamp):
                raise ValueError
        return cache, fd
    except (OSError, ValueError, subprocess.SubprocessError):
        raise RuntimeError(UNSAFE) from None


@contextmanager
def use(repo, env, enabled=True):
    with ExitStack() as stack:
        if not enabled or env.get("GITHUB_ACTIONS") == "true":
            yield ()
            return
        cache, fd = acquire(stack, repo, env, create=True)
        env["GOCACHE"] = str(cache)
        yield (fd,)


def usage(folder, *, cleaning=False):
    info = folder.lstat()
    if (info.st_uid != os.getuid() or not stat.S_ISDIR(info.st_mode)
            or cleaning and (not os.access(folder, os.W_OK) or os.path.lexists(folder / ".keep"))):
        raise ValueError
    total = info.st_blocks * 512
    for item in folder.iterdir():
        info = item.lstat()
        if stat.S_ISDIR(info.st_mode):
            total += usage(item, cleaning=cleaning)
        elif stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and info.st_nlink == 1:
            total += info.st_blocks * 512
        else:
            raise ValueError
    return total


def reclaim(cache):
    # 先以硬链接留存数据块，删除中途失败时整目录恢复，避免半份缓存重新投入使用。
    backup = cache.parent / "recovery"
    backup.mkdir(mode=0o700)
    try:
        shutil.copytree(cache, backup, copy_function=os.link, dirs_exist_ok=True,
                        ignore=lambda path, names: [MARKER] if Path(path) == cache else [])
        (backup / MARKER).write_text(identity(backup))
    except BaseException:
        shutil.rmtree(backup)
        raise
    try:
        shutil.rmtree(cache)
    except BaseException:
        if os.path.lexists(cache):
            cache.rename(cache.parent / "partial")
        backup.rename(cache)
        if os.path.lexists(cache.parent / "partial"):
            shutil.rmtree(cache.parent / "partial")
        raise
    # 活动目录已完整移除，回收已提交。单独报告备份释放状态，避免误报释放量。
    try:
        shutil.rmtree(backup)
    except OSError:
        print("项目缓存已移除，释放空间未完成。请核对 recovery 残留和权限。", file=sys.stderr)
        return False
    return True


def maintain(clean):
    from resource_legacy import _mounted

    print("仅限本项目。未封装的直接 Go 命令不受锁保护，请先停止使用该缓存。回收后需冷构建。",
          file=sys.stderr)
    if os.getenv("GITHUB_ACTIONS") == "true":
        raise RuntimeError("维护仅适用于本机开发环境。")
    with ExitStack() as stack:
        cache, fd = acquire(stack, Path.cwd(), os.environ, create=False, exclusive=clean)
        released = True
        total = 0
        try:
            if fd is not None:
                if _mounted(cache.parent) or clean and os.path.lexists(cache.parent / ".keep"):
                    raise ValueError
                if cache.exists():
                    total = usage(cache, cleaning=clean)
                    if clean:
                        released = reclaim(cache)
        except (OSError, ValueError, RecursionError):
            raise RuntimeError("缓存维护失败，请检查权限、挂载、链接、保留标记及恢复目录后重试。") from None
        print(json.dumps(dict(kind="clean" if clean else "snapshot", path=str(cache), bytes=total,
                              **({"released": released} if clean else {}))))
        if not released:
            sys.exit(2)


def main(args):
    if args == ["baseline"]:
        from resource_go_baseline import main as baseline
        return baseline()
    if args in (["clean"], ["status"]):
        return maintain(args == ["clean"])
    if len(args) >= 2 and args[0] == "go" and args[1] in ("build", "test", "run", "list", "version", "env"):
        if args[1] == "env" and any(arg.startswith("-") for arg in args[2:]):
            sys.exit("仅支持按变量名只读查询 Go 环境。")
        env = os.environ.copy()
        if args[1] in ("build", "test", "run"):
            args.insert(2, "-trimpath")
        with use(Path.cwd(), env) as descriptors:
            for fd in descriptors:
                os.set_inheritable(fd, True)
            os.execvpe("go", args, env)
    sys.exit("用法：resource_go.py status | clean | baseline | go (build|test|run|list|version|env) ...")


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except RuntimeError as error:
        sys.exit(str(error))
    except OSError:
        sys.exit("无法运行 Go，请核对工具链和 PATH。")
