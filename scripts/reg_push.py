"""检查任务和集成分支的待推送范围，直接更新 reg 另核实仓库、快进与审批。"""

import json
import os
from pathlib import Path
import re
import subprocess
import sys


def repository(url):
    match = re.fullmatch(r"(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([\w.-]+/[\w.-]+?)(?:\.git)?/?", url)
    if not match:
        raise ValueError
    return match[1].lower()


def emergency(repo, base, head):
    """仅采信同仓所有者公开记录的精确单次授权；仍须通过快进与范围扫描。"""
    comment = os.environ.get("RELAYGAUGE_REG_EMERGENCY_COMMENT", "")
    if not re.fullmatch(r"[1-9][0-9]*", comment):
        return False
    record = json.loads(subprocess.check_output(
        ["gh", "api", f"repos/{repo}/issues/comments/{comment}"], stderr=subprocess.DEVNULL, timeout=15))
    if (not isinstance(record, dict) or type(record.get("id")) is not int or record["id"] != int(comment)
            or record.get("author_association") != "OWNER" or not isinstance(record.get("body"), str)):
        return False
    command, _, reason = record["body"].replace("\r\n", "\n").partition("\n")
    return command == f"reg-emergency {repo} {base} {head}" and bool(reason.strip())


def push_hooks_ready():
    # Git 钩子有自己的运行环境。直接诊断当前树，保留提交预检对环境覆盖的独立约束。
    try:
        sys.path.insert(0, str(Path(__file__).resolve().parent))
        import security_hooks
        report = security_hooks.diagnose()
        if not report.healthy or report.config != security_hooks.inspect_config():
            return False
        grafts = security_hooks.git("rev-parse", "--git-path", "info/grafts")
        return not os.path.lexists(grafts)
    except (Exception, SystemExit):
        # 诊断模块即使提前以 0 退出，也没有完成预检。
        return False


def scan_branch(remote, head, base, baseline):
    # 新分支只排除目标仓库已公布的基线历史，不依据本地可能过期的跟踪引用。
    zero = "0" * 40
    if not all(re.fullmatch("[0-9a-f]{40}", oid) for oid in (head, base)):
        raise ValueError
    if head == zero:
        return 0
    env = dict(os.environ, GIT_NO_REPLACE_OBJECTS="1", GIT_NO_LAZY_FETCH="1")
    if base == zero:
        ref = f"refs/heads/{baseline}"
        row = subprocess.check_output(
            ["git", "ls-remote", "--exit-code", "--refs", "--", remote, ref],
            env=env, stderr=subprocess.DEVNULL, timeout=30, text=True)
        match = re.fullmatch(r"([0-9a-f]{40})\t" + re.escape(ref) + r"\n", row)
        if not match or match[1] == zero:
            raise ValueError
        base = match[1]
    return subprocess.run(["./scripts/check-sensitive.sh", "range", base, head], env=env).returncode


def main(remote, updates):
    target = None
    diagnosed = False
    for line in updates:
        fields = line.split()
        if len(fields) != 4:
            raise ValueError
        if fields[2].startswith(("refs/heads/task/", "refs/heads/integration/")):
            task = fields[2].startswith("refs/heads/task/")
            if not diagnosed:
                if not push_hooks_ready():
                    kind = "任务" if task else "集成"
                    print(f"{kind}推送预检未通过，请按 docs/deployment.md 核对当前树的安全钩子、规则和历史。", file=sys.stderr)
                    return 1
                diagnosed = True
            if scan_branch(remote, fields[1], fields[3], "main" if task else "reg"):
                return 1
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
    phase = os.environ.get("RELAYGAUGE_RELEASE_PHASE")
    if phase is None:
        print("无法确认发布阶段；请配置 RELAYGAUGE_RELEASE_PHASE，拒绝直接推送 reg。", file=sys.stderr)
        return 1
    if phase not in ("shadow", "dual", "task", "task-only"):
        raise ValueError
    if not emergency(repository(remote), base, head):
        print("请使用集成 PR；紧急直推须有仓库所有者对本次范围的明确授权记录。", file=sys.stderr)
        return 1
    return subprocess.run(["./scripts/check-sensitive.sh", "range", base, head]).returncode


if __name__ == "__main__":
    try:
        raise SystemExit(main(sys.argv[1], sys.stdin))
    except (OSError, ValueError, IndexError, subprocess.SubprocessError):
        print("无法核实推送目标或提交范围。", file=sys.stderr)
        raise SystemExit(2)
