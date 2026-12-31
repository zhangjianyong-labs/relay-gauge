"""本机负载容量预检；不记录路径、系统错误原文或挂载信息。"""

import errno
import os
from pathlib import Path
import shutil
import stat
import sys
import tempfile


def _check_write(directory):
    try:
        # 匿名文件（不支持时创建后立即解除链接），同步以捕获延迟分配的配额错误。
        with tempfile.TemporaryFile(dir=directory, buffering=0) as stream:
            block = b"x" * 4096
            if stream.write(block) != len(block):
                return "写入不完整"
            os.fsync(stream.fileno())
    except OSError as error:
        return {
            errno.EDQUOT: "写入配额已耗尽",
            errno.ENOSPC: "空间或文件节点不足",
        }.get(error.errno, "不可写或无法确认写入")
    return None


def _limit(available, resource):
    if available is None:
        return None
    root = Path("/sys/fs/cgroup")
    try:
        groups = Path("/proc/self/cgroup").read_text().splitlines()
        relative = next((line[3:] for line in groups if line.startswith("0::")), "/")
        group = root / relative.lstrip("/")
        if ".." in group.parts:
            group = root
        while True:
            try:
                maximum = (group / (resource + ".max")).read_text().strip()
            except FileNotFoundError:
                maximum = "max"
            if maximum != "max":
                current = int((group / (resource + ".current")).read_text())
                available = min(available, max(0, int(maximum) - current))
            if group == root:
                return available
            group = group.parent
    except (OSError, ValueError):
        return None


def _memory():
    values = {}
    try:
        for line in Path("/proc/meminfo").read_text().splitlines():
            fields = line.split()
            if len(fields) == 3 and fields[2] == "kB" and fields[1].isdecimal():
                values[fields[0]] = int(fields[1]) * 1024
    except (OSError, ValueError):
        pass
    return _limit(values.get("MemAvailable:"), "memory"), _limit(values.get("SwapFree:"), "memory.swap")


def _mounts():
    devices = {}
    shm = False
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        fields, sep, fs = line.partition(" - ")
        fields = fields.split()
        if sep and len(fields) >= 5 and fs.split():
            devices[fields[2]] = fs.split()[0]
            if fields[4] == "/dev/shm":
                shm = fs.split()[0] == "tmpfs"
    return devices, shm


def _defaults():
    temp = next((os.environ[key] for key in ("TMPDIR", "TEMP", "TMP") if os.environ.get(key)), "/tmp")
    cache = os.environ.get("PYTHONPYCACHEPREFIX") or sys.pycache_prefix
    if not cache:
        try:
            base = os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache"
            cache = Path(base) / "relay-gauge" / "python"
        except (RuntimeError, OSError):
            cache = None
    try:
        workspace = Path.cwd()
    except OSError:
        workspace = None
    return dict(workspace=workspace, temp=temp, python_cache=cache)


def _existing(path, allow_parent):
    while allow_parent:
        try:
            path.lstat()
            break
        except FileNotFoundError:
            if path == path.parent:
                raise
            path = path.parent
    return path


def probe(heavy=False, paths=None):
    """返回当前快照，按 ok 判定；轻量只读，重型对指定目录逐一写入并同步。

    paths 为角色到目录的映射，替换默认目标；非标准角色只输出序号。
    缓存未建时仅测最近已有父目录。介质余量取最小值，不累加、不预留。
    重型下限参考现有浏览器和临时数据库预检，不能保证整轮峰值容量。
    """
    defaults = paths is None
    if defaults:
        paths = _defaults()
    memory, swap = _memory()
    failures = []
    if heavy and not paths:
        failures.append("未指定存储目标")
    if heavy and (memory is None or swap is None):
        failures.append("无法核实可用内存或交换空间")
    elif heavy and memory < 1024**3:
        failures.append("可用内存不足 1 GiB")
    storage = {}
    try:
        mounts, shm = _mounts()
    except (OSError, ValueError):
        mounts, shm = {}, False
    if defaults and shm:
        try:
            free = shutil.disk_usage("/dev/shm").free
        except OSError:
            free = None
        storage["shm"] = dict(free_bytes=free, kind="tmpfs", writable=None)
    for index, (label, directory) in enumerate(paths.items(), 1):
        name = label if label in ("workspace", "temp", "python_cache", "go_cache", "module_cache", "go_temp", "report", "tmpfs", "mysql") else f"target_{index}"
        try:
            target = Path(directory)
            directory = _existing(target, name in ("python_cache", "go_cache", "module_cache"))
            info = directory.stat()
            if not stat.S_ISDIR(info.st_mode):
                raise NotADirectoryError
            dev = info.st_dev
            fs = mounts[f"{os.major(dev)}:{os.minor(dev)}"]
            kind = "tmpfs" if fs in ("tmpfs", "ramfs") else "disk"
            free = shutil.disk_usage(directory).free
        except NotADirectoryError:
            storage[name] = dict(free_bytes=None, kind=None, writable=False)
            if heavy:
                failures.append(f"{name} 不是目录，不可写")
            continue
        except (KeyError, OSError, TypeError, ValueError):
            storage[name] = dict(free_bytes=None, kind=None, writable=None)
            if heavy:
                failures.append(f"{name} 无法核实存储状态")
            continue
        failure = _check_write(directory) if heavy else None
        storage[name] = dict(free_bytes=free, kind=kind, ancestor=target != directory,
                             writable=not failure if heavy else None)
        if failure:
            failures.append(f"{name} {failure}")
        elif heavy and free < 1024**3:
            failures.append(f"{name} 可用空间不足 1 GiB")

    def minimum(kind):
        return min((item["free_bytes"] for item in storage.values() if item["kind"] == kind
                    and item["free_bytes"] is not None), default=None)

    if failures:
        reason = "；".join(failures)
        reason = f"暂停重型操作：{reason}。请恢复资源、配额和写权限后重试"
    else:
        reason = "重型操作容量预检通过" if heavy else "仅允许按轻量负载继续，未验证写入能力"
    return dict(ok=not failures, reason=reason, memory_available_bytes=memory, swap_free_bytes=swap,
                storage=storage, disk_free_bytes=minimum("disk"), tmpfs_free_bytes=minimum("tmpfs"))
