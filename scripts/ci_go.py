"""CI 普通 Go 回归：从干净签出独立确定编译和实跑归属。"""

import json
import os
import re
import subprocess

from runner_evidence import git, require
from test_manifest import CI_ROLES, go_command, go_packages


def inspect_go(*args, env=None):
    # 与 test_environment 一样清空 GOFLAGS；汇总只发现包，不构建或下载依赖。
    env = dict(os.environ if env is None else env, GOFLAGS="", GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
    try:
        return subprocess.check_output(["go", *args], text=True, env=env, stderr=subprocess.DEVNULL, timeout=30)
    except (OSError, subprocess.SubprocessError):
        raise RuntimeError("无法核实 CI Go 工具链或原范围编译包") from None


def compile_scope(patterns):
    template = "{{.ImportPath}} {{if or .TestGoFiles .XTestGoFiles}}pass{{else}}skip{{end}}"
    packages = {}
    for line in inspect_go("list", "-find", "-trimpath", "-f", template, *patterns).splitlines():
        package, _, status = line.partition(" ")
        if not package.startswith("relaygauge/") or package in packages or status not in ("pass", "skip"):
            raise RuntimeError("CI Go 编译包清单无效")
        packages[package] = status
    if not packages:
        raise RuntimeError("CI Go 编译包清单为空")
    return packages


# 只转交完整顶层子树。Git tree 绑定整个包（含 TestMain、测试、构建约束和夹具）；
# 当前仅直接或间接使用标准库，版本由工具链固定。任何变化须人工重审，不能自动更新。
PACKAGE = "relaygauge/internal/gptmodel"
REVIEW_INPUTS = {
    "internal/gptmodel": "68e6aa6026c2642bf6b8502845512d20e57b5dc3",
    "go.mod": "b2795dfc013accf27f024707e2490042d79fe669",
    "go.sum": "86a63336392b7043e210e1c3762e7b3786bc448d",
}
BUILD = dict(GOVERSION="go1.25.7", GOOS="linux", GOARCH="amd64", GOAMD64="v1", GOFLAGS="",
             CGO_ENABLED="1", GOEXPERIMENT="", GOFIPS140="off", GOWORK="")
CASES = {
    PACKAGE + "/TestIsText": dict(children=[], reason="固定正反例逐项比较 IsText，检出文本模型误判"),
    PACKAGE + "/TestFilterTextPreservesInput": dict(
        children=[], reason="固定列表比较 FilterText 的结果与输入副本，检出漏筛、乱序、改名或原地修改"),
}


def reviewed_build(env):
    try:
        return json.loads(inspect_go("env", "-json", *BUILD, env=env)) == BUILD
    except (RuntimeError, ValueError):
        # 枚举编译包是硬要求，但无法证明两边构建等价只应取消转交。
        return False


def verify_local_build(ci, env):
    if ci.get("go_review", {}).get("build") is not None and not reviewed_build(env):
        raise RuntimeError("普通 Go 构建条件在计划确定后发生变化")


def assign(plan, executor=None):
    packages = plan["go_packages"] = compile_scope(go_packages(plan["mode"], None))
    if packages.get(PACKAGE) != "pass":
        return
    objects = git("ls-tree", "HEAD", "--", *REVIEW_INPUTS)
    inputs = {path: header.split()[-1] for header, path in (line.split("\t", 1) for line in objects.splitlines())}
    if inputs != REVIEW_INPUTS or git("ls-files", "--others", "--", "internal/gptmodel"):
        return
    # 两项均不并发、不读时钟、环境或数据库，不受并行度、Full 计时和 MySQL 会话影响。
    for role, parallel in (("quick", 8), ("full", 4)):
        if (CI_ROLES[role][1:] != (role, parallel) or go_packages(role, None) != ["./..."]
                or go_command(role, parallel, fresh=True) != [
                    "go", "test", "-json", "-trimpath", "-timeout=40m", f"-parallel={parallel}", "-count=1"]):
            return
    # 汇总只接受两种预定计划：执行机满足固定构建条件，或不转交、完整实跑。
    # 构建值和引用清单均由当前提交给出，整份计划随后逐字段比对。
    eligible = reviewed_build(os.environ) if executor is None else executor["go_review"]["build"] is not None
    plan["go_review"] = dict(inputs=inputs, build=BUILD if eligible else None)
    if eligible and plan["role"] == "full":
        plan["pending"]["go_cases"] = dict(source="quick", cases=CASES)


def commands(ci):
    base = go_command(ci["mode"], ci["parallel"], fresh=True)
    ref = ci["pending"].get("go_cases")
    if not ref:
        return [base + go_packages(ci["mode"], None)]
    # 只对目标包加 -skip；即便全部用例转交也要执行 go test，保留编译和包级结果。
    names = sorted(re.escape(name.removeprefix(PACKAGE + "/")) for name in ref["cases"])
    others = sorted(set(ci["go_packages"]) - {PACKAGE})
    return ([base + others] if others else []) + [base + ["-skip", "^(" + "|".join(names) + ")$", PACKAGE]]


def verify_execution(report, ci, expected):
    require(report.get("go_cached") == [], "普通 Go 缓存结果不能作为本轮实跑")
    require(report.get("go_commands") == commands(ci), "普通 Go 执行参数不符")
    for package, status in ci["go_packages"].items():
        require(report["go_packages"].get(package) == status, f"Go 编译包缺失或结果不符：{package}")
    require(report["go_packages"] == ci["go_packages"], "Go 编译范围包含额外包")
    ref = ci["pending"].get("go_cases")
    if "go_review" in ci:
        if ci["go_review"]["build"] is not None:
            require("go" + report["preflight"]["go"]["version"] == BUILD["GOVERSION"], "Go 等价依据与工具链不符")
        require(CASES.keys() <= expected, "Go 等价清单与当前提交不符")
        require(isinstance(report.get("go_subtests_started"), list), "缺少 Go 子树开始记录")
        for root, case in CASES.items():
            verify_tree(report, root, case, not ref)
    return expected - ref["cases"].keys() if ref else expected


def verify_tree(report, root, case, executed):
    prefix = root + "/"
    expected = {root, *(prefix + child for child in case["children"])} if executed else set()
    starts = [name for name in report["go_started"] if name == root]
    starts += [name for name in report["go_subtests_started"] if name.startswith(prefix)]
    require(sorted(starts) == sorted(expected), f"Go 子树开始记录缺失、重复或冲突：{root}")
    actual = {name for name in report["tests"] if name == root or name.startswith(prefix)}
    require(actual == expected, f"Go 子树终态缺失或冲突：{root}")
    for name in sorted(expected):
        require(report["tests"][name]["status"] == "pass", f"Go 等价用例未通过：{name}")


def references(role, ref, quick):
    require(role == "full" and ref["source"] == "quick" and quick["ci"].get("go_review", {}).get("build") == BUILD,
            "普通 Go 必须直接引用 quick 的等价实跑结果")
    for root, case in ref["cases"].items():
        verify_tree(quick, root, case, True)
        yield f"full → quick：{root} 实跑通过，{case['reason']}"
        for child in case["children"]:
            yield f"full → quick：{root}/{child} 实跑通过"
