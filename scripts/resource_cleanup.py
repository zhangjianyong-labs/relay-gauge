"""仅回收盘点复核通过且持有独占租约的本机临时资源。"""

from contextlib import contextmanager
import fcntl
import json
import os
import stat
import sys

import resource_inventory as inv


def _check_entry(parent, name, expected):
    current = os.stat(name, dir_fd=parent, follow_symlinks=False)
    if not os.path.samestat(current, expected):
        raise RuntimeError("目录项已替换")


def _guard(target, ancestors=()):
    _check_entry(target.parent_fd, target.resource_id, os.fstat(target.fd))
    current = target.path.lstat()
    if not os.path.samestat(current, os.fstat(target.fd)):
        raise RuntimeError("资源路径已变更")
    for parent, name, entry, stamp in ancestors:
        # 下层内容变化不应改变父层自身；新增保护项、替换或移走目录均须停止。
        if inv._stamp(os.fstat(parent)) != stamp:
            raise RuntimeError("上层目录已变更")
        _check_entry(parent, name, entry)
    for fd in (target.parent_fd, target.fd):
        try:
            os.stat(".keep", dir_fd=fd, follow_symlinks=False)
        except FileNotFoundError:
            continue
        raise RuntimeError("新增保留标记")


def _verify(fd, name, expected):
    current = os.stat(name, dir_fd=fd, follow_symlinks=False)
    if inv._stamp(current) != inv._stamp(expected) or inv.RETAIN.search(name):
        raise RuntimeError("目录项或保护状态已变更")


def _clear(target, fd, entries, progress, ancestors=()):
    # 仅遍历 claim 指纹对应的条目；实时枚举只能否决，不能扩大删除范围。
    remaining = set(entries)
    for name, (entry, children) in entries.items():
        if fd == target.fd and name == inv.OWNER_FILE:
            continue
        _guard(target, ancestors)
        _verify(target.fd, inv.OWNER_FILE, target.marker)
        if set(os.listdir(fd)) != remaining:
            raise RuntimeError("目录内容已变更")
        _verify(fd, name, entry)
        if stat.S_ISDIR(entry.st_mode):
            child = os.open(name, inv.DIRECTORY, dir_fd=fd)
            try:
                if inv._mount(child) != inv._mount(fd) or inv._stamp(os.fstat(child)) != inv._stamp(entry):
                    raise RuntimeError("子目录已替换")
                chain = ancestors + ((fd, name, entry, inv._stamp(os.fstat(fd))),)
                _clear(target, child, children, progress, chain)
                _guard(target, chain)
                _verify(target.fd, inv.OWNER_FILE, target.marker)
                os.rmdir(name, dir_fd=fd)
            finally:
                os.close(child)
        else:
            os.unlink(name, dir_fd=fd)
        remaining.remove(name)
        progress["status"] = "partial"


def _remove(target, progress):
    if target.marker_only:
        _finish_marker(target, target.retiring, target.marker)
        return
    _guard(target)
    if target.retiring:
        backup = target.retiring
        _verify(target.parent_fd, backup, target.marker)
    else:
        _clear(target, target.fd, target.snapshot, progress)
        _guard(target)
        if os.listdir(target.fd) != [inv.OWNER_FILE]:
            raise RuntimeError("目录内容已变更")
        _verify(target.fd, inv.OWNER_FILE, target.marker)
        backup = ".retiring-" + target.resource_id
        os.link(inv.OWNER_FILE, backup, src_dir_fd=target.fd,
                dst_dir_fd=target.parent_fd, follow_symlinks=False)
        progress["status"] = "partial"
    # 不回滚或重写登记。每一步中断都留下可由下次盘点重新核验的原始 inode。
    _guard(target)
    _check_entry(target.parent_fd, backup, target.marker)
    expected = [inv.OWNER_FILE] if inv.OWNER_FILE in target.snapshot else []
    if os.listdir(target.fd) != expected:
        raise RuntimeError("暂存期间目录已变更")
    if inv.OWNER_FILE in target.snapshot:
        _check_entry(target.fd, inv.OWNER_FILE, target.marker)
        os.unlink(inv.OWNER_FILE, dir_fd=target.fd)
        progress["status"] = "partial"
    # 从目录租约交接至登记文件租约，避免最后一步与遗留回收者竞争。
    fd = os.open(backup, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=target.parent_fd)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if not os.path.samestat(os.fstat(fd), target.marker):
            raise RuntimeError("暂存登记已替换")
        _guard(target)
        os.rmdir(target.resource_id, dir_fd=target.parent_fd)
        progress["status"] = "partial"
        _finish_marker(target, backup, os.fstat(fd))
    finally:
        os.close(fd)


def _finish_marker(target, backup, marker):
    for name in (".keep", target.resource_id):
        try:
            os.stat(name, dir_fd=target.parent_fd, follow_symlinks=False)
        except FileNotFoundError:
            continue
        raise RuntimeError("新增保护或目录已重建")
    if not os.path.samestat((target.path.parent / backup).lstat(), marker):
        raise RuntimeError("暂存登记路径已变更")
    _verify(target.parent_fd, backup, marker)
    os.unlink(backup, dir_fd=target.parent_fd)


def cleanup(repo, items):
    """执行完整预览条目，不根据调用者提供的路径删除。"""
    results = []
    stopped = False
    for item in items:
        row = {key: item.get(key) for key in
               ("resource_id", "task_id", "run_id", "kind", "estimated_bytes")}
        results.append(row)
        row.update(status="retained", reason="复核未通过，可能已占用、变更或移除",
                   actual_bytes=0, actual_reason="未执行删除")
        if stopped:
            row["reason"] = "前项回收失败，已停止后续写入"
            continue
        if item.get("status") != "eligible" or item.get("ownership") != "exclusive":
            row["reason"] = {
                "busy": "资源仍在使用",
                "protected": "资源受保护或共享，不允许回收",
                "unknown": "无法核实资源归属或使用状态",
            }.get(item.get("status"), "不是可回收的独占资源")
            continue
        try:
            with inv.claim(repo, item) as target:
                if target is None:
                    continue
                row["status"] = "failed"
                _remove(target, row)
        except (OSError, RuntimeError, ValueError):
            stopped = True
            if row["status"] != "partial":
                row["status"] = "failed"
            row.update(reason="回收未完成，请检查权限及资源状态后重新预览",
                       actual_bytes=None, actual_reason="回收中断，无法确认实际释放量")
            continue
        row.update(status="removed", reason="已回收独占临时资源",
                   actual_bytes=None, actual_reason="无法将文件系统可用空间变化准确归因于单个资源")
    return results


def sweep(repo, lease=None):
    """准入回收回调；指定租约时只清理同任务同轮次资源。失败抛 RuntimeError。"""
    items = inv.inventory(repo)
    if lease is not None:
        items = [item for item in items if item.get("task_id") == lease.task_id
                 and item.get("run_id") == lease.run_id]
    results = cleanup(repo, items)
    for row in results:
        print("资源回收:", json.dumps(row, ensure_ascii=False), file=sys.stderr)
    if any(row["status"] in ("failed", "partial") for row in results):
        raise RuntimeError("临时资源回收未完成，请重新预览并重试")


@contextmanager
def run_scope(repo, run_id, *, references=None):
    """启动复核遗留；租约释放之后，只回收同一任务本轮的资源。"""
    sweep(repo)
    lease = None
    try:
        with inv.managed_run(repo, run_id=run_id, references=references) as lease:
            yield lease
    except BaseException:
        if lease is not None:
            try:
                sweep(repo, lease)
            except Exception:
                print("任务异常退出且资源回收未完成，请重新预览", file=sys.stderr)
        raise
    else:
        sweep(repo, lease)
