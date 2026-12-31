"""仅回收盘点复核通过且持有独占租约的本机临时资源。"""

from contextlib import contextmanager
import json
import os
import stat
import sys
import uuid

import resource_inventory as inv


def _check_entry(parent, name, expected):
    current = os.stat(name, dir_fd=parent, follow_symlinks=False)
    if not os.path.samestat(current, expected):
        raise RuntimeError("目录项已替换")


def _clear(fd, progress, root=False):
    device = os.fstat(fd).st_dev
    for name in os.listdir(fd):
        if root and name == inv.OWNER_FILE:
            continue
        entry = os.stat(name, dir_fd=fd, follow_symlinks=False)
        if name == ".keep" or entry.st_dev != device:
            raise RuntimeError("保护状态或文件系统已变更")
        if stat.S_ISDIR(entry.st_mode):
            child = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            try:
                if not os.path.samestat(os.fstat(child), entry):
                    raise RuntimeError("子目录已替换")
                _clear(child, progress)
                _check_entry(fd, name, entry)
                os.rmdir(name, dir_fd=fd)
            finally:
                os.close(child)
        elif stat.S_ISREG(entry.st_mode) and entry.st_nlink == 1:
            os.unlink(name, dir_fd=fd)
        else:
            raise RuntimeError("不明目录项")
        progress["status"] = "partial"


def _remove(target, progress):
    identity = os.fstat(target.fd)
    _check_entry(target.parent_fd, target.resource_id, identity)
    _clear(target.fd, progress, root=True)
    _check_entry(target.parent_fd, target.resource_id, identity)
    # 登记绑定文件 inode，不能通过重写内容恢复。暂存原件，失败时无覆盖地放回。
    backup = ".retiring-" + uuid.uuid4().hex
    os.link(inv.OWNER_FILE, backup, src_dir_fd=target.fd,
            dst_dir_fd=target.parent_fd, follow_symlinks=False)
    try:
        os.unlink(inv.OWNER_FILE, dir_fd=target.fd)
        progress["status"] = "partial"
        _check_entry(target.parent_fd, target.resource_id, identity)
        os.rmdir(target.resource_id, dir_fd=target.parent_fd)
    except BaseException:
        try:
            os.link(backup, inv.OWNER_FILE, src_dir_fd=target.parent_fd,
                    dst_dir_fd=target.fd, follow_symlinks=False)
        except FileExistsError:
            pass
        os.unlink(backup, dir_fd=target.parent_fd)
        raise
    os.unlink(backup, dir_fd=target.parent_fd)


def cleanup(repo, items):
    """执行完整预览条目，不根据调用者提供的路径删除。"""
    results = []
    for item in items:
        row = {key: item.get(key) for key in
               ("resource_id", "task_id", "run_id", "kind", "estimated_bytes")}
        results.append(row)
        row.update(status="retained", reason="复核未通过，可能已占用、变更或移除",
                   actual_bytes=0, actual_reason="未执行删除")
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
        except (OSError, RuntimeError):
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
