"""直接推送 reg 时检查目标、快进关系和实际推送范围，不依赖远端 CI。"""

import re
import subprocess
import sys


def repository(url):
    match = re.fullmatch(r"(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([\w.-]+/[\w.-]+?)(?:\.git)?/?", url)
    if not match:
        raise ValueError
    return match[1].lower()


def main(remote, updates):
    target = None
    for line in updates:
        fields = line.split()
        if len(fields) != 4:
            raise ValueError
        if fields[2] == "refs/heads/reg":
            if target is not None:
                raise ValueError
            target = fields
    if target is None:
        return 0

    # Git 已将分支、HEAD 或其他来源解析为实际发送的对象 ID。
    _, head, _, base = target
    if not all(re.fullmatch("[0-9a-f]{40}", oid) and oid != "0" * 40 for oid in (base, head)):
        print("拒绝创建、删除 reg 或使用无效的提交编号。", file=sys.stderr)
        return 1
    origin = subprocess.check_output(["git", "remote", "get-url", "--push", "origin"],
                                     text=True, stderr=subprocess.DEVNULL).strip()
    if repository(remote) != repository(origin):
        print("推送仓库与 origin 不一致。", file=sys.stderr)
        return 1
    if subprocess.run(["git", "merge-base", "--is-ancestor", base, head], stderr=subprocess.DEVNULL).returncode:
        print("无法确认 reg 快进更新，请先同步远端提交。", file=sys.stderr)
        return 1
    return subprocess.run(["./scripts/check-sensitive.sh", "range", base, head]).returncode


if __name__ == "__main__":
    try:
        raise SystemExit(main(sys.argv[1], sys.stdin))
    except (OSError, ValueError, IndexError, subprocess.SubprocessError):
        print("无法核实 reg 推送目标或提交范围。", file=sys.stderr)
        raise SystemExit(2)
