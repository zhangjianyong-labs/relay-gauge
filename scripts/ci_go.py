"""CI 普通 Go 回归：从干净签出独立确定编译和实跑归属。"""

import os
import re
import subprocess
from pathlib import Path
import hashlib

from runner_evidence import Snapshot, go_declarations, require
from test_manifest import CI_SHARD_COUNT, TRAFFIC_PACKAGE, go_command, go_packages, test_owner


def full_shard(name):
    return int.from_bytes(hashlib.sha256(name.encode()).digest(), "big") % CI_SHARD_COUNT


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


def assign(plan):
    packages = plan["go_packages"] = compile_scope(go_packages(plan["mode"], None))
    if plan["role"] in ("quick", "full", "race"):
        source = Snapshot("HEAD")
        owned = {}
        selected_packages = set(go_packages(plan["mode"], None))
        for path, name in go_declarations(go_packages(plan["mode"], None), source, historical=False):
            page_overlay = plan["role"] == "race" and path == "testdata/db_traffic_views_test.go"
            package = TRAFFIC_PACKAGE if page_overlay else "./" + str(Path(path).parent)
            if "./..." not in selected_packages and package not in selected_packages:
                continue
            if test_owner(name) == plan["role"]:
                if plan["role"] in ("full", "race") and plan.get("executor") is not None:
                    execution_package = package.removeprefix("./")
                    if full_shard(f"relaygauge/{execution_package}/{name}") != plan["executor"]:
                        continue
                owned.setdefault(package, []).append(name)
        plan["test_filters"] = {package: sorted(names) for package, names in sorted(owned.items())}


def commands(ci):
    base = go_command(ci["mode"], ci["parallel"], fresh=True)
    filters = ci.get("test_filters")
    if filters is not None:
        names = sorted({name for values in filters.values() for name in values})
        if not names:
            raise RuntimeError("CI 测试归属没有选中任何 Go 用例")
        pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
        return [base + ["-run", pattern] + go_packages(ci["mode"], None)]
    return [base + go_packages(ci["mode"], None)]


def verify_execution(report, ci, expected):
    require(report.get("go_cached") == [], "普通 Go 缓存结果不能作为本轮实跑")
    require(report.get("go_commands") == commands(ci), "普通 Go 执行参数不符")
    for package, status in ci["go_packages"].items():
        require(report["go_packages"].get(package) == status, f"Go 编译包缺失或结果不符：{package}")
    require(report["go_packages"] == ci["go_packages"], "Go 编译范围包含额外包")
    return expected
