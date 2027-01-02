"""生成或复查任务 PR 正文，按需核验 affected 正式报告。仅本地文件操作。"""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_check import VisibleBody, sha
from issue_check import VerificationError


class Blocked(ValueError):
    """只传入固定的脱敏原因。"""


def require(condition, reason):
    if not condition:
        raise Blocked(reason)


HEADER = "## 本机验证记录"
TARGETED = "- 本次采用定向验证，范围和结果见下文，未核验正式报告"
REFERENCE = re.compile(r"Refs #([1-9][0-9]{0,15})")
COMMAND = "- `./scripts/test.sh affected --formal` 及 `verify-report` 核验通过"
CLOSING = re.compile(r"\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)\b\s*:?\s*"
                     r"(?:(?:[\w.-]+/[\w.-]+)?#|<?https?://github\.com/[\w.-]+/[\w.-]+/issues/)[0-9]", re.I)


def refs(text):
    numbers = []
    for line in text.splitlines():
        if re.match(r"refs?\b", line.strip(), re.I):
            match = REFERENCE.fullmatch(line.strip())
            require(match, "请逐行使用 Refs #编号")
            numbers.append(int(match[1]))
    require(numbers and len(numbers) == len(set(numbers)), "缺少或重复的工单声明")
    return set(numbers)


def versions(base, head):
    return f"- 主线基线 `{base}`\n- 任务提交 `{head}`"


def check_remote(pr, repository):
    """校验工单声明与生成区的版本，不信任 PR 自报的验收结论。"""
    body = pr["body"].replace("\r\n", "\n")
    visible = VisibleBody(pr["body_html"], repository).text
    require(not CLOSING.search(body) and not CLOSING.search(visible), "任务 PR 含自动关单指令，请改用 Refs")
    declared = refs(visible)
    require(int(pr["head"]["ref"].split("/")[1]) in declared, "缺少当前任务的可见 Refs 声明")
    if HEADER in body:
        block = HEADER + "\n\n" + versions(pr["base"]["sha"], pr["head"]["sha"])
        require(body.count(HEADER) == 1 and any(block + "\n" + line + "\n" in body for line in (COMMAND, TARGETED)),
                "正文验收版本缺失或已过期")
    return declared


def prefix(issues, base, head, report):
    lines = [*(f"Refs #{number}\n" for number in issues), HEADER, "", versions(base, head)]
    if report is None:
        return "\n".join([*lines, TARGETED]) + "\n\n"
    selection = report["selection"]
    lines.append(COMMAND)
    if "documentation_only" in report:
        lines.append("- 仅文档检查，未运行业务回归")
    if selection["accept"]:
        from test_manifest import browser_scenarios
        lines.append("- 浏览器场景 " + "、".join(browser_scenarios(selection)))
    if selection["gaps"]:
        lines.append(f"- 选测有 {len(selection['gaps'])} 项覆盖缺口，详见下文")
    return "\n".join(lines) + "\n\n"


def validate_body(body, expected, issues):
    require(body.startswith(expected), "工单、提交或验收摘要不匹配，请重新生成正文")
    notes = body[len(expected):]
    require(notes.strip() and "\x00" not in body and HEADER not in notes, "缺少变更说明或重复生成区")
    require(not CLOSING.search(body) and refs(body) == set(issues), "工单范围不符或含自动关单指令")
    require(len(body) <= 65536, "正文过长")


def scan(body):
    with tempfile.TemporaryDirectory() as folder:
        path = Path(folder) / "body.md"
        path.write_text(body, encoding="utf-8")
        # 扫描器会另建内容副本。即使超时被终止，也由本进程统一清理。
        result = subprocess.run(["./scripts/check-sensitive.sh", "message", str(path)],
                                env=dict(os.environ, TMPDIR=str(path.parent.resolve())),
                                capture_output=True, timeout=60)
        require(result.returncode == 0, "正文敏感信息检查未通过，请单独核实 message 检查")


def add_inputs(parser):
    parser.add_argument("--base-sha", required=True)
    parser.add_argument("--head-sha", required=True)
    parser.add_argument("--issue", type=int, action="append", required=True, help="任务号在前，可重复追加关联工单")
    verification = parser.add_mutually_exclusive_group(required=True)
    verification.add_argument("--report", type=Path, help="当前任务的 affected 正式报告")
    verification.add_argument("--targeted", action="store_true", help="普通 PR 定向验证，说明中写明命令、结果和缺口")


def local_body(args):
    import runner_evidence as evidence
    from run_tests import selected_files

    base, head = args.base_sha, args.head_sha
    require(sha(base) and sha(head) and base != head, "需要不同的完整基线与任务 SHA")
    require(all(0 < n < 10**16 for n in args.issue) and len(set(args.issue)) == len(args.issue),
            "工单编号无效或重复")
    require(evidence.git("branch", "--show-current") == f"task/{args.issue[0]}"
            and evidence.resolve("HEAD") == head and evidence.git("merge-base", base, head) == base,
            "当前任务分支、提交或包含的主线基线不符")
    report = None
    if args.report:
        try:
            report = json.loads(args.report.read_text(encoding="utf-8"), object_pairs_hook=evidence.unique_fields)
            evidence.verify(report, selected_files)
        except (evidence.Rejected, *evidence.INVALID):
            raise Blocked("正式报告无法核实，请先运行 verify-report") from None
        require((report["mode"], report["base"], report["commit"]) == ("affected", base, head),
                "正式报告与指定版本或模式不符")
        require(not report["coordination"].get("previous_cleanup_unverified"), "此前任务清理未确认")
    expected = prefix(args.issue, base, head, report)
    if args.body_file:
        body = args.body_file.read_text(encoding="utf-8")
    else:
        body = expected + args.notes.read_text(encoding="utf-8").strip() + "\n"
    validate_body(body, expected, args.issue)
    scan(body)
    return body


def main():
    from runner_evidence import SafeParser
    parser = SafeParser(description=__doc__, allow_abbrev=False)
    add_inputs(parser)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--notes", type=Path, help="手写的变更、验证范围、缺口和风险，不含 Refs 行")
    mode.add_argument("--body-file", type=Path, help="复查已生成的完整正文")
    parser.add_argument("--output", type=Path, help="生成时指定新文件，拒绝覆盖")
    args = parser.parse_args()
    if bool(args.notes) != bool(args.output):
        parser.error("--notes 和 --output 必须一同指定")
    body = local_body(args)
    if args.output:
        with os.fdopen(os.open(args.output, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600),
                       "w", encoding="utf-8") as stream:
            stream.write(body)
    mode = "正式报告已核验" if args.report else "定向验证结果需人工核实"
    print(f"正文、工单范围和敏感信息检查通过，{mode}，请复核说明及风险")


if __name__ == "__main__":
    try:
        main()
    except Blocked as error:
        sys.exit(str(error))
    except (OSError, UnicodeError, RuntimeError, subprocess.SubprocessError, VerificationError, RecursionError):
        sys.exit("无法核实 Git、文件或扫描工具，请检查输入和输出路径")
