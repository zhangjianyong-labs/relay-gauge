"""核对 Git 实际送往 reg 的更新与冻结报告；只读复查基线 CI。"""

import json
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import delivery_check as delivery


def frozen_report():
    path = os.environ.get("RELAYGAUGE_REG_REPORT")
    if not path:
        raise ValueError
    with Path(path).open(encoding="utf-8") as source:
        report = json.load(source)
    if (not isinstance(report, dict) or report.get("result") != "passed" or report.get("branch") != "reg"
            or "pr" not in report or report["pr"] is not None or not delivery.sha(report.get("base_sha"))
            or not delivery.sha(report.get("head_sha")) or report["base_sha"] == report["head_sha"]
            or report.get("status") != "completed" or report.get("conclusion") != "success"
            or report.get("jobs") != dict.fromkeys(delivery.REQUIRED, "success")
            or not delivery.positive(report.get("run_id")) or not delivery.positive(report.get("run_attempt"))):
        raise ValueError
    return report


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
    source, head, _, base = target
    if source != head:
        print("直接推送 reg 必须以冻结候选的完整 SHA 为源，不能使用 HEAD、分支名或删除操作。", file=sys.stderr)
        return 1
    match = re.fullmatch(r"(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([\w.-]+/[\w.-]+?)(?:\.git)?/?", remote)
    if not match:
        print("无法确认 reg 推送目标，请核对 GitHub 仓库地址。", file=sys.stderr)
        return 2
    repository = match[1]
    report = frozen_report()
    path = delivery.attempt_path(report["run_id"], report["run_attempt"])
    url = f"https://github.com/{repository}/{path}"
    if (base != report["base_sha"] or head != report["head_sha"]
            or not isinstance(report.get("url"), str) or report["url"].lower() != url.lower()):
        print("推送仓库、远端 reg 或候选与冻结记录不符，停止推送；请同步并重新评估验收范围。", file=sys.stderr)
        return 1
    return delivery.main(["--pre-push", "--base-sha", base, "--head-sha", head], push_repository=repository)


if __name__ == "__main__":
    try:
        raise SystemExit(main(sys.argv[1], sys.stdin))
    except (OSError, ValueError, RecursionError):
        print("无法核实 Git 更新或 RELAYGAUGE_REG_REPORT，请按 docs/issue-check.md 保存 --pre-push 通过报告。",
              file=sys.stderr)
        raise SystemExit(2)
