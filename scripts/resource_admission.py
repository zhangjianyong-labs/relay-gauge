"""本机重型任务容量准入，不替代重型回归协调。"""

from contextlib import contextmanager, ExitStack
import fcntl
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import time
from typing import Callable, Iterator

import resource_capacity


# 与重型预检的 1 GiB 底线对齐，每增加一个并发预留 256 MiB。
def _budget(parallel):
    return (3 + parallel) * 256 * 1024**2


def _registry(repo, stack):
    common = subprocess.check_output(["git", "rev-parse", "--git-common-dir"], cwd=repo,
                                     stderr=subprocess.DEVNULL)
    path = repo / os.fsdecode(common.removesuffix(b"\n")) / "relay-gauge-admission"
    path.mkdir(mode=0o700, exist_ok=True)
    directory = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
    stack.callback(os.close, directory)
    info = os.fstat(directory)
    if info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise OSError
    for _ in range(20):
        try:
            fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return directory
        except BlockingIOError:
            time.sleep(0.01)
    raise RuntimeError("暂停重型任务：容量登记繁忙，请稍后重试")


def _slot(directory, name, stack):
    flags = os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK
    fd = os.open(name, flags, 0o600, dir_fd=directory)
    stack.callback(os.close, fd)
    info = os.fstat(fd)
    if (info.st_uid != os.getuid() or info.st_mode & 0o077 or
            not stat.S_ISREG(info.st_mode) or info.st_nlink != 1):
        raise OSError
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)


def _reserved(directory):
    # 文件名只表示槽位规格，独占锁才是活动登记。退出或强杀后空槽可直接复用。
    busy = set()
    reserved = 0
    for name in os.listdir(directory):
        if not re.fullmatch(r"[1248]-[0-9]+", name):
            continue
        with ExitStack() as check:
            try:
                _slot(directory, name, check)
            except BlockingIOError:
                busy.add(name)
                reserved += _budget(int(name[0]))
    return reserved, busy


def _reserve(repo, limits, minimum, lease, paths):
    # 仅在采样、核算和登记期间持有目录锁，回收、延后和任务执行均在锁外。
    with ExitStack() as stack:
        directory = _registry(repo, stack)
        reserved, busy = _reserved(directory)
        options = {} if paths is None else {"paths": paths() if callable(paths) else paths}
        report = resource_capacity.probe(heavy=True, **options)
        if not report["ok"]:
            return None, report["reason"]
        # 可选的共享内存仅供展示，不能阻止临时库回退磁盘。
        capacity = [item["free_bytes"] for item in report["storage"].values() if item["writable"] is True]
        if not capacity:
            return None, "无法核实存储余量"
        free = min(report["memory_available_bytes"], *capacity) - reserved
        for actual in limits:
            if actual >= minimum and free >= _budget(actual):
                index = 0
                while f"{actual}-{index}" in busy:
                    index += 1
                _slot(directory, f"{actual}-{index}", lease)
                return actual, None
        return None, "扣除在途预算后内存或存储余量不足"


def _attempts(limits, reclaim):
    yield limits[0]
    print("容量不足，尝试回收受管遗留资源", file=sys.stderr)
    try:
        reclaim()
    except (OSError, RuntimeError):
        raise RuntimeError("暂停重型任务：请复核受管遗留资源回收结果后重试") from None
    yield limits[0]
    for limit in limits[1:]:
        print(f"尝试降低新增并发至 {limit}", file=sys.stderr)
        yield limit
    print("延后重型任务，稍后复核余量", file=sys.stderr)
    time.sleep(0.2)
    yield 1


@contextmanager
def admit(repo: Path, parallel: int, reclaim: Callable[[], object], *, paths=None) -> Iterator[int]:
    """在已有执行协调内使用。每次复核同一批写入目标，恢复后优先满足原请求。

    reclaim 只处理可回收的受管遗留，失败须抛出异常。任务退出或中断即释放预算。
    """
    if parallel not in (1, 2, 4, 8):
        raise ValueError("不支持的并发度")
    limits = [n for n in (8, 4, 2, 1) if n <= parallel]
    with ExitStack() as lease:
        for limit in _attempts(limits, reclaim):
            try:
                actual, reason = _reserve(repo, limits, limit, lease, paths)
            except (OSError, subprocess.CalledProcessError):
                raise RuntimeError("暂停重型任务：无法核实容量登记，请检查仓库及权限后重试") from None
            if actual is not None:
                yield actual
                return
        if reason.startswith("暂停"):
            raise RuntimeError(reason)
        raise RuntimeError(f"暂停重型任务：{reason}。请恢复可用容量及写权限后重试")
