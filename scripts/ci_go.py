"""CI 普通 Go 回归：从干净签出独立确定编译和实跑归属。"""

import os
import re
import subprocess
from pathlib import Path

from runner_evidence import Snapshot, go_declarations, require
from test_manifest import CI_SHARD_COUNT, TRAFFIC_GO_PACKAGE, TRAFFIC_PACKAGE, go_command, go_packages, test_owner


# 根据同一轮各片的顶层耗时粗分档。普通用例按 1 计，full-0 额外承担三次故障注入。
# 估值只决定调度，执行与核验都从当前候选的完整清单重新分配。
MYSQL_COST = {
    "TestSharedWorkspaceLoginProcessesMySQL": 18,
    "TestGenerationFingerprintRelayParityMySQL": 16,
    "TestGroupGenerationConcurrencyMySQL": 15,
    "TestGenerationFingerprintManualBatchHTTPMySQL": 12,
    "TestNexoTokenRestrictedSyncMySQL": 10,
    "TestPersonalImportMySQL": 10,
    "TestAutoPelicanGeneratesHistoryAndNotificationMySQL": 9,
    "TestNodeConfigMySQL": 9,
    "TestFingerprintReviewAdmissionMySQL": 8,
    "TestGenerationFingerprintEndToEndMySQL": 8,
    "TestPersonalEndpointReviewMySQL": 8,
    "TestSharedDatabaseProcessesMySQL": 7,
    "TestNexoTokenImportMySQL": 6,
    "TestAutomaticDetectionPendingMySQL": 6,
    "TestFingerprintReleaseFrozenQueueAndMidSampleMySQL": 6,
    "TestBackgroundProbeCacheMySQL": 5,
}


def shard_owners(role, names):
    loads = [0] * CI_SHARD_COUNT
    if role == "full":
        loads[0] = 7
    owners = {}
    weighted = [(MYSQL_COST.get(name.rsplit("/", 1)[-1], 1), name) for name in names]
    for index, (cost, name) in enumerate(sorted(weighted, key=lambda item: (-item[0], item[1]))):
        # 小型候选也要先填满每片，避免产生空的执行命令。
        if index < CI_SHARD_COUNT:
            owner = (index + 1) % CI_SHARD_COUNT
        else:
            owner = loads.index(min(loads))
        owners[name] = owner
        loads[owner] += cost
    return owners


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


def partition(plan, executor):
    """从本轮一个角色的完整清单派生分片，不重复枚举工作树。"""
    if (plan["role"] not in ("full", "race") or plan["executor"] is not None
            or type(executor) is not int or executor not in range(CI_SHARD_COUNT)):
        raise ValueError("Go 分片或来源计划无效")
    owners = shard_owners(plan["role"], (
        "relaygauge/" + package.removeprefix("./") + "/" + name
        for package, names in plan["test_filters"].items() for name in names
    ))
    owned = {}
    for package, names in plan["test_filters"].items():
        prefix = "relaygauge/" + package.removeprefix("./") + "/"
        selected = [name for name in names if owners[prefix + name] == executor]
        if selected:
            owned[package] = selected
    shard = dict(plan, executor=executor, test_filters=owned)
    # Quick 在同一轮编译并核对 ./...。单包数据库分片只需编译自己执行的包。
    if instance_groups(shard):
        shard["go_packages"] = {TRAFFIC_GO_PACKAGE: plan["go_packages"][TRAFFIC_GO_PACKAGE]}
    return shard


def assign(plan):
    plan["go_packages"] = compile_scope(go_packages(plan["mode"], None))
    if plan["role"] in ("quick", "full", "race"):
        source = Snapshot("HEAD")
        owned = {}
        selected_packages = set(go_packages(plan["mode"], None))
        for path, name in go_declarations(go_packages(plan["mode"], None), source, historical=False):
            page_overlay = plan["role"] == "race" and path == "testdata/db_traffic_views_test.go"
            if name == "TestMain" or ("testdata" in Path(path).parts and not page_overlay):
                continue
            package = TRAFFIC_PACKAGE if page_overlay else "./" + str(Path(path).parent)
            if "./..." not in selected_packages and package not in selected_packages:
                continue
            if test_owner(name) == plan["role"]:
                owned.setdefault(package, []).append(name)
        plan["test_filters"] = {package: sorted(names) for package, names in sorted(owned.items())}
        if plan.get("executor") is not None:
            plan.update(partition(dict(plan, executor=None), plan["executor"]))


def commands(ci):
    base = go_command(ci["mode"], ci["parallel"], fresh=True)
    filters = ci.get("test_filters")
    if filters is not None:
        names = sorted({name for values in filters.values() for name in values})
        if not names:
            raise RuntimeError("CI 测试归属没有选中任何 Go 用例")
        pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
        packages = [TRAFFIC_PACKAGE] if instance_groups(ci) else go_packages(ci["mode"], None)
        return [base + ["-run", pattern] + packages]
    return [base + go_packages(ci["mode"], None)]


def instance_groups(ci):
    """仅拆分同一数据库包的大分片。各实例至少分到一项独立建库的常规测试。"""
    filters = ci.get("test_filters", {})
    if ci["role"] != "full" or ci.get("executor") is None or set(filters) != {TRAFFIC_PACKAGE}:
        return []
    from test_manifest import OPTIONAL_TESTS

    names = filters[TRAFFIC_PACKAGE]
    if len(names) < 15:
        return []
    # 主实例此时已经就绪，另两组启动和回收实例还需要几秒。
    groups, loads = [[], [], []], [0, 4, 4]
    for name in sorted(names, key=lambda name: (-MYSQL_COST.get(name, 1), name)):
        index = loads.index(min(loads))
        groups[index].append(name)
        loads[index] += MYSQL_COST.get(name, 1)
    if not all(any(name.endswith("MySQL") and name not in OPTIONAL_TESTS for name in group) for group in groups):
        return []
    return [sorted(group) for group in groups]


# 只在实际启动时展开，报告和控制台中不保留临时路径。
SHARD_BINARY = "<shard.test>"


def build_command(binary=SHARD_BINARY):
    return ["go", "test", "-trimpath", "-c", "-o", binary, TRAFFIC_PACKAGE]


def instance_command(ci, names):
    pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
    return ["go", "tool", "test2json", "-t", "-p", TRAFFIC_GO_PACKAGE, SHARD_BINARY,
            "-test.v=test2json", "-test.timeout=40m", f"-test.parallel={ci['parallel']}",
            "-test.count=1", "-test.run", pattern]


def merge_instances(parts):
    from collections import Counter

    tests, phases = {}, Counter()
    for part in parts:
        require(part["go_exit"] == 0, "数据库实例 Go 命令失败")
        require(not tests.keys() & part["tests"].keys(), "数据库实例之间有重复用例")
        tests.update(part["tests"])
        phases.update(part["phases"])
    return dict(go_started=[name for part in parts for name in part["go_started"]],
                go_commands=[cmd for part in parts for cmd in part["go_commands"]],
                go_cached=[name for part in parts for name in part["go_cached"]],
                go_packages=parts[0]["go_packages"], go_parallel=parts[0]["go_parallel"],
                go_exit=parts[0]["go_exit"], shuffle_seeds={}, tests=tests,
                create_table_seconds=round(sum(p["create_table_seconds"] for p in parts), 3),
                phases={key: round(value, 6) for key, value in phases.items()})


def verify_instances(report, ci, expected):
    import runner_evidence as evidence

    groups, parts = instance_groups(ci), report["mysql_partitions"]
    require(groups and isinstance(parts, list) and len(parts) == len(groups), "数据库实例分组不符")
    require(report.get("go_build") == build_command()
            and ci["go_packages"] == {TRAFFIC_GO_PACKAGE: "pass"}, "分片测试编译命令或包不符")
    go_stage, = [stage for stage in report["stages"] if stage["name"] == "go_tests"]
    start, end = evidence.span(go_stage, "duration_seconds")
    for index, (part, names) in enumerate(zip(parts, groups)):
        require(part["go_commands"] == [instance_command(ci, names)] and part["go_cached"] == [],
                "数据库实例命令或缓存状态不符")
        require(part["go_packages"] == ci["go_packages"], "数据库实例编译包不符")
        require(not {"mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"}.intersection(part),
                "额外的故障注入凭证")
        if index:
            require(part["mysql_storage"] in (report["preflight"]["mysql_storage"]["storage"], "磁盘")
                    and part["mysql_identity"] == part["mysql_inventory"] == part["cleanup"] == "pass",
                    "附加实例身份、清单或清理未通过")
            stages = part["stages"]
            require([s["name"] for s in stages] == ["mysql_lifecycle", "mysql_startup", "mysql_cleanup"]
                    and all(s["status"] == "pass" for s in stages), "附加实例阶段缺失或未通过")
            lifecycle, startup, cleanup = [evidence.span(s, "duration_seconds") for s in stages]
            require(start <= lifecycle[0] <= startup[0] <= startup[1] <= cleanup[0] <= cleanup[1] <= lifecycle[1] <= end,
                    "附加实例时间范围不符")
        else:
            require(not {"mysql_storage", "mysql_identity", "mysql_inventory", "cleanup", "stages"}.intersection(part),
                    "主实例应使用外层生命周期凭证")
        evidence.verify_database_phases(part)
        evidence.verify_go(part, {evidence.GO_PREFIX + name for name in names}, report)
    for key, value in merge_instances(parts).items():
        require(evidence.same(report[key], value), f"数据库实例汇总不符：{key}")
    require(set(report["go_started"]) == expected, "数据库分片用例与源清单不符")


def verify_execution(report, ci, expected):
    if "mysql_partitions" in report:
        verify_instances(report, ci, expected)
        return expected
    require("go_build" not in report, "普通 Go 命令包含额外编译凭证")
    require(report.get("go_cached") == [], "普通 Go 缓存结果不能作为本轮实跑")
    require(report.get("go_commands") == commands(ci), "普通 Go 执行参数不符")
    for package, status in ci["go_packages"].items():
        require(report["go_packages"].get(package) == status, f"Go 编译包缺失或结果不符：{package}")
    require(report["go_packages"] == ci["go_packages"], "Go 编译范围包含额外包")
    return expected
