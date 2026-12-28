"""CI 的 Node 文件、完整用例路径和 TAP 实跑证据。"""

import os
import re
import signal


def files(source):
    return sorted(path for path in source.files if re.fullmatch(r"(?:web|browser-extension)/[^/]*\.test\.cjs", path))


def diagnosis(item, output):
    # Node --test 自身常以 1 退出；保留 TAP 文件包装项中实际子进程的退出原因。
    reasons = [f"exit={item['exit']}"]
    if item["exit"] < 0:
        reasons.append(signal.Signals(-item["exit"]).name)
    code = re.search(r"^  exitCode: (\d+)$", output, re.M)
    if code:
        reasons.append(f"child exit={code[1]}")
    sig = re.search(r"""^  signal: ['"]?(SIG[A-Z0-9]+)['"]?$""", output, re.M)
    if sig and sig[1] in signal.Signals.__members__:
        reasons.append(sig[1])
    kind = re.search(r"\b(SyntaxError|TypeError|ReferenceError|RangeError|ERR_ASSERTION|"
                     r"MODULE_NOT_FOUND|ERR_MODULE_NOT_FOUND|ERR_TEST_FAILURE|testTimeoutFailure)\b", output)
    if kind:
        reasons.append(kind[1])
    failed = next((case for case in item["outcomes"] if case["status"] != "pass"), None)
    if failed:
        reasons.append(" → ".join(failed["path"]) + ": " + failed["status"])
    else:
        reasons.append("用例未输出" if not item["outcomes"] else "TAP 层级或计划不符")
    return "，".join(reasons)


def collect(item, tap, stderr, expected):
    """每层独立计数并闭合计划。父项的终态在所有子项之后。"""
    stack = []
    counts = [0]
    planned = [False]
    results = item["outcomes"] = []
    valid = tap.startswith("TAP version 13\n")
    for line in tap.splitlines():
        if results and re.fullmatch(r""" +failureType: ['"](?:cancelledByParent|testAborted|cancelled)['"]""", line):
            results[-1]["status"] = "cancelled"
            continue
        start = re.fullmatch(r"( *)# Subtest: (.+)", line)
        if start:
            valid &= not planned[-1] and len(start[1]) == 4 * len(stack)
            stack.append(start[2])
            counts.append(0)
            planned.append(False)
            continue
        plan = re.fullmatch(r"( *)1\.\.(\d+)", line)
        if plan:
            valid &= not planned[-1] and len(plan[1]) == 4 * len(stack) and plan[2] == str(counts[-1])
            planned[-1] = True
            continue
        end = re.fullmatch(r"( *)(not )?ok (\d+) - (.+?)(?: # (SKIP|TODO).*)?", line)
        if end:
            if not stack:
                valid = False
                break
            valid &= len(end[1]) == 4 * (len(stack) - 1) and end[4] == stack[-1]
            valid &= planned.pop() == bool(counts.pop())
            counts[-1] += 1
            valid &= end[3] == str(counts[-1])
            status = end[5].lower() if end[5] else "fail" if end[2] else "pass"
            if len(stack) == 1 and stack[0] in (item["file"], "./" + item["file"], os.path.abspath(item["file"])):
                valid = False
            else:
                results.append(dict(path=[name.replace(r"\#", "#") for name in stack], status=status))
            stack.pop()
    while stack:
        results.append(dict(path=stack.copy(), status="incomplete"))
        stack.pop()
    # 只有提交中声明的路径可以进入报告，避免带出运行时数据或文件绝对路径。
    declared = set(map(tuple, expected))
    for case in results:
        if tuple(case["path"]) not in declared:
            case["path"] = []
    if (not valid or not planned[0] or item["exit"] or not results
            or any(case["status"] != "pass" for case in results)):
        item["reason"] = diagnosis(item, tap + "\n" + stderr)
        raise RuntimeError(f"Node {item['file']}：{item['reason']}")
    verify_cases(item, expected)


# 只接受项目约定的声明行，不解释 JS 表达式。块式回调按同缩进的 }); 闭合。
IMPORT = re.compile(r"""const (?:test|\{\s*test\s*\})\s*=\s*require\((["'])node:test\1\);?""")
DECLARATION = re.compile(r"""( *)(await t\.)?test\(\s*(?:"([^"\\]+)"|'([^'\\]+)')\s*,\s*(.+)""")
BLOCK = re.compile(r"(?:async\s*)?(\(\)|\(t\)|t)\s*=>\s*\{")
# 除字符串、注释和正则匹配外，不允许别名、动态注册、跳过或同行追加注册。
# 只豁免正则字面量上的 .test；变量的方法调用不能按参数形状推断为正则。
TOKENS = re.compile(
    r"""(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|//.*|/(?:\\.|[^/\\])+/[dgimsuvy]*\.test\b)"""
    r"""|(?P<registration>(?<![\w$])test\b(?!-)|\bt\s*(?:\?\.)?\[|[\w$)\].]\s*\[\s*["']test["']\s*\])"""
)


def has_registration(line):
    return any(token["registration"] for token in TOKENS.finditer(line))


def declarations(file, source):
    stack = []
    paths = set()
    for number, line in enumerate(source.read(file).splitlines(), 1):
        line = line.rstrip()
        location = f"Node {file}:{number}"
        if stack and line == "  " * (len(stack) - 1) + "});":
            stack.pop()
            continue
        if IMPORT.fullmatch(line):
            continue
        match = DECLARATION.fullmatch(line)
        if not match:
            if "node:test" in line or has_registration(line):
                raise RuntimeError(f"{location} 无法枚举注册声明，请使用显式名称")
            continue
        name, body = match[3] or match[4], match[5]
        block = BLOCK.fullmatch(body)
        if (match[1] != "  " * len(stack) or bool(match[2]) != bool(stack)
                or stack and not stack[-1][1] or name.strip() != name
                or not block and (not body.endswith(");") or has_registration(body))):
            raise RuntimeError(f"{location} 无法确定 Node 名称、回调或父项")
        path = tuple(entry[0] for entry in stack) + (name,)
        if path in paths:
            raise RuntimeError(f"{location} 完整路径重复")
        paths.add(path)
        if block:
            stack.append((name, block[1] != "()", location))
    if stack:
        raise RuntimeError(f"{stack[-1][2]} 回调未闭合")
    if not paths:
        raise RuntimeError(f"Node {file}:1 未发现显式注册")
    return sorted(map(list, paths))


def verify_cases(item, expected):
    file = item["file"]
    results = item["outcomes"]
    passed = {tuple(case["path"]) for case in results
              if set(case) == {"path", "status"} and isinstance(case["path"], list) and case["status"] == "pass"}
    for path in expected:
        if tuple(path) not in passed:
            raise RuntimeError(f"Node {file} 未通过或缺项：{' → '.join(path)}")
    if (set(item) != {"file", "exit", "cases", "counts", "outcomes"}
            or not (len(results) == len(expected) == item["cases"] == item["counts"].get("tests"))):
        raise RuntimeError(f"Node {file} 逐项结果重复、冲突或数量不符")


def passed_files(results):
    return {item["file"]: sorted(case["path"] for case in item["outcomes"] if case["status"] == "pass")
            for item in results}
