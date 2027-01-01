"""本地版本检查点和正式验收证据。"""

import argparse
from datetime import datetime
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
from types import SimpleNamespace

import check_db_traffic
import db_traffic
import runner_docs
import runner_frontend
import runner_node
import runner_preflight
from check_mysql_faults import verify_ci_self_tests, verify_faults, verify_injections, verify_self_tests
from test_manifest import (BROWSER_SCENARIOS, DATABASE_TESTS_WITHOUT_SUFFIX, OPTIONAL_TESTS, PYTHON_SUITES, TEST_DOMAINS,
                           TRAFFIC_PACKAGE, TRAFFIC_POOLS, TRAFFIC_READS, TRAFFIC_VIEWS, TRAFFIC_WINDOW,
                           browser_scenarios, go_packages, heavy_run, self_test_cases, single_browser, test_owner)


MODES = ("quick", "affected", "delivery", "full", "disk", "race", "accept", "db-traffic",
         *(domain["name"] for domain in TEST_DOMAINS if domain.get("regex")))
FORMAT_VERSION = 2
POLICY_VERSION = "affected-2"
GO_PREFIX = "relaygauge/internal/relaygauge/"
WORKSPACE = "TestLocalWorkspaceMySQL"


def git(*args, strip=True, env=None):
    offline = dict(os.environ if env is None else env, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="", GIT_OPTIONAL_LOCKS="0",
                   GIT_NO_REPLACE_OBJECTS="1")
    try:
        text = subprocess.check_output(["git", "-c", "core.fsmonitor=false", *args], env=offline,
                                       stderr=subprocess.DEVNULL, timeout=10).decode()
        return text.rstrip("\n") if strip else text
    except (OSError, ValueError, subprocess.SubprocessError):
        raise RuntimeError("无法核实本地 Git 版本或基线") from None


def resolve(ref, kind="commit"):
    value = git("rev-parse", "--verify", "--end-of-options", ref + "^{" + kind + "}")
    if not re.fullmatch(r"[a-f0-9]{40}(?:[a-f0-9]{24})?", value):
        raise RuntimeError("无法核实 Git 对象")
    return value


def revision():
    try:
        if any(name in os.environ for name in ("GIT_INDEX_FILE", "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE")):
            raise RuntimeError("Git 工作区已重定向")
        # 每个检查点都重新读取，合并同一次 rev-parse 支持的三项查询。
        identity = git("rev-parse", "--show-toplevel", "--absolute-git-dir",
                       "--verify", "--end-of-options", "HEAD^{commit}").split("\n")
        if (len(identity) != 3 or Path(identity[0]) != Path.cwd() or not Path(identity[1]).is_absolute()
                or not re.fullmatch(r"[a-f0-9]{40}(?:[a-f0-9]{24})?", identity[2])):
            raise RuntimeError("无法核实当前工作树身份")
        directory, commit = Path(identity[1]), identity[2]
        tree = resolve(commit, "tree")
        changes = git("status", "--porcelain=v2", "-z", "--untracked-files=all", "--ignore-submodules=none")
        if any(entry.startswith("u ") for entry in changes.split("\0")):
            state = "conflict"
        elif any((directory / name).exists() for name in ("MERGE_HEAD", "REBASE_HEAD", "rebase-apply", "rebase-merge",
                                                        "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "BISECT_START")):
            state = "operation"
        elif changes:
            state = "dirty"
        elif any(entry and entry[0] != "H" for entry in git("ls-files", "-v", "-z").split("\0")):
            state = "unknown"
        else:
            state = "clean"
        return dict(commit=commit, tree=tree, worktree=state)
    except RuntimeError:
        return dict(commit=None, tree=None, worktree="unknown")


def checkpoint(report, point, *, stop=True):
    current = revision()
    if not report["checkpoints"]:
        report.update(current)
    policy = "enforce" if report["formal"] or "ci" in report else "observe"
    report["checkpoints"].append(dict(point=point, policy=policy, **current))
    reason = current["worktree"]
    if any(current[key] != report[key] for key in ("commit", "tree")):
        reason = "revision_changed"
    if reason == "clean":
        return
    reasons = report["evidence"]["reasons"]
    if reason not in reasons:
        reasons.append(reason)
        print(f"Git 版本或工作树状态：{reason}，不能用作正式证据", file=sys.stderr)
    if stop and policy == "enforce":
        raise RuntimeError("正式验收要求版本固定、工作树干净且无进行中的 Git 操作")


class SafeParser(argparse.ArgumentParser):
    def error(self, message):
        option = re.match(r"argument (--[a-z-]+):", message)
        label = option[1] if option and option[1] in self._option_string_actions else "命令行"
        super().error(f"{label} 参数无效，请核对 --help")


class Rejected(Exception):
    pass


def require(condition, message):
    if not condition:
        raise Rejected(message)


def duration(value):
    return type(value) in (float, int) and math.isfinite(value) and value >= 0


def span(entry, field):
    start, end = (datetime.strptime(entry[key], "%Y-%m-%dT%H:%M:%S.%fZ") for key in ("started_at", "finished_at"))
    if end < start or not duration(entry[field]):
        raise ValueError
    return start, end


class Snapshot:
    def __init__(self, commit):
        self.commit = commit
        self.files = set(git("ls-tree", "-r", "--name-only", "-z", commit).split("\0")) - {""}

    def __contains__(self, path):
        return path in self.files

    def read(self, path):
        return git("cat-file", "blob", f"{self.commit}:{path}")

    def changes(self, base):
        paths = git("diff", "--no-ext-diff", "--no-textconv", "--name-only", "--ignore-submodules=none",
                    "--no-renames", "-z", base, self.commit, "--")
        return sorted(set(paths.split("\0")) - {""})


def optional_inputs(env):
    names = ["RELAYGAUGE_TEST_CODEX", "RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_ROWS", "RELAYGAUGE_RANKING_WRITES",
             "RELAYGAUGE_TEST_SSE_TIMINGS", *("PELICAN_TEST_WORKBENCH_" + name for name in runner_preflight.WORKBENCHES)]
    flags = {"RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_WRITES", "RELAYGAUGE_TEST_SSE_TIMINGS"}
    return [name for name in names if env.get(name) and (name not in flags or env[name] == "1")]


def mysql_environment(env):
    binding = 'interpolated' if env.get('RELAYGAUGE_TEST_INTERPOLATE') == '1' else 'prepared'
    return dict(timezone=env['TZ'], default_binding=binding)


def ranking_rows(env):
    value = env.get("RELAYGAUGE_RANKING_ROWS", "")
    digits = value.lstrip("+").lstrip("0")
    if re.fullmatch(r"\+?[0-9]+", value) and len(digits) <= 7 and 1000 <= int(digits or 0) <= 1000000:
        return int(digits)
    return None


def experiments(report):
    """None 不参与测量互斥，空列表为可并行负载，非空列表为独占测量。"""
    mode, selection = report["mode"], report["selection"]
    if "ci" in report:
        return None
    if mode == "affected" and not selection["go"]:
        if report.get("local_workers", 1) > 1 and len(selection.get("python_tests", ())) > 1:
            return []
        return [] if any(selection.get(key) for key in ("framework_tests", "node_all", "deploy_local")) else None
    if mode == "db-traffic":
        return ["db-traffic"]
    inputs = report.get("optional_inputs", ())
    if mode == "accept":
        if "RELAYGAUGE_TEST_SSE_TIMINGS" in inputs and "service-nodes" in browser_scenarios(selection):
            return ["sse"]
        return []
    if mode in ("quick", "delivery", "serve", "mysql-repeat", "cli-smoke"):
        return []
    if mode == "affected" and TRAFFIC_PACKAGE not in selection["go_packages"]:
        return []
    pattern = go_filter(mode, selection, TRAFFIC_PACKAGE)
    selected = []
    if report["ranking_rows"] is not None and re.search(pattern, "TestGroupRankingsScaleMySQL"):
        selected.append("ranking-scale")
    if "RELAYGAUGE_RANKING_WRITES" in inputs and re.search(pattern, "TestGroupRankingsWriteGateMySQL"):
        selected.append("ranking-writes")
    return selected


def pressure_recorded(state):
    value = state.get("cpu_pressure_us", -1)
    return value is None or type(value) is int and value >= 0


def go_filter(mode, selection, package):
    if selection:
        fallback = selection["go_regex"]
        return selection.get("go_filters", {}).get(package, fallback[0] if fallback else "")
    return next((domain["regex"] for domain in TEST_DOMAINS if domain["name"] == mode), "")


# 按已知慢专项优先安排批次，其余保持选测顺序。选测集合和 CI 分片不变。
LOCAL_PRIORITY = {
    f"scripts/test_{name}.py": index for index, name in enumerate((
        "security_hooks_repair", "security_hooks", "delivery_batch",
        "delivery_check", "preflight_check", "check_sensitive",
    ))
}


def scheduled_suites(suites, workers):
    if workers == 1:
        return suites
    return sorted(suites, key=lambda name: LOCAL_PRIORITY.get(name, len(LOCAL_PRIORITY)))


def stages(mode, selection, preflight_only=False, *, ci=None, local_workers=1):
    names = ["orchestrator", "preflight"]
    if preflight_only:
        return names
    if mode == "affected" and selection.get("documentation_only"):
        return [*names, "documentation_only"]
    if mode == "mysql-repeat":
        names.append("go_build")
    elif (mode != "affected" or selection.get("framework_tests") != []) and (mode != "accept" or selection is None):
        names.append("orchestrator_tests")
    if selection:
        if selection.get("deploy_local"):
            names.append("deploy_local")
        if selection.get("tooling"):
            names.append("script_checks")
        names.extend(scheduled_suites(selection["python_tests"], local_workers))
        if selection.get("frontend_static"):
            names.append("frontend_static")
    plan = runner_preflight.scope(mode, selection)
    if plan["node"]:
        names.append("node_tests")
    if plan["needs_mysql"]:
        names.extend(["mysql_lifecycle", "mysql_startup"])
        if (mode in ("full", "disk") and (not ci or ci.get("executor") in (None, 0))) or (
                selection and selection.get("full")):
            names.append("mysql_fault_tests")
    if plan["go"]:
        names.append("db_traffic" if mode == "db-traffic" else "go_tests")
    if plan["needs_mysql"]:
        names.append("mysql_cleanup")
    return [name for name in names if not ci or name not in ci["pending"]]


def verify_stages(report, selection, source, ci=None, *, historical=False):
    mode = report["mode"]
    local = report.get("local_workers", 1)
    limit = report.get("local_worker_limit", local)
    require(type(local) is int and type(limit) is int and 1 <= local <= limit <= 4
            and ("local_worker_limit" not in report or "local_workers" in report)
            and (mode == "affected" and not ci and not historical or "local_workers" not in report),
            "本机专项并发上限无效")
    names = stages(mode, selection, ci=ci, local_workers=local)
    require(report["planned_stages"] == names == [stage["name"] for stage in report["stages"]]
            and report["not_run"] == [], "阶段缺失、重复或顺序错误")
    report_start, end = span(report, "seconds")
    start = report_start
    delivery_previous_end = report_start
    parallel_delivery_group = False
    parallel_delivery_end = None
    concurrent = mode == "delivery" or mode == "affected" and not ci and not historical
    parallel_delivery_python = set(selection.get("python_tests", [])) if concurrent and selection else set()
    batch_size = 0
    if mode == "delivery" and ci and ci.get("executor") is not None:
        parallel_delivery_python.add("orchestrator_tests")
    for stage in report["stages"]:
        first, last = span(stage, "duration_seconds")
        parallel_python = stage["name"] in parallel_delivery_python
        if parallel_python:
            if mode == "affected":
                require(abs((last - first).total_seconds() - stage["duration_seconds"]) <= 0.1,
                        "Python 专项耗时与起止时间不符")
            if mode == "affected" and batch_size == local:
                delivery_previous_end = parallel_delivery_end
                batch_size = 0
            batch_size += 1
            ordered_start = start <= first and delivery_previous_end <= first
            parallel_delivery_end = max(parallel_delivery_end or last, last)
        elif parallel_delivery_group:
            ordered_start = start <= first and parallel_delivery_end <= first
            parallel_delivery_end = None
        else:
            ordered_start = start <= first
        require(stage["status"] == "pass" and report_start <= first <= last <= end and ordered_start,
                "阶段未通过或时间异常")
        if not parallel_python:
            start = first
            if concurrent and stage["name"] != "orchestrator":
                delivery_previous_end = last
        parallel_delivery_group = parallel_python
    points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
    if mode == "db-traffic":
        index = points.index("mysql_cleanup")
        points[index:index] = ["traffic_run"] * len(report["go_runs"])
    require(report["checkpoints"] == [dict(point=point, policy="enforce", commit=report["commit"], tree=report["tree"], worktree="clean")
                                      for point in points], "版本检查点缺失或发生漂移")
    if "documentation_only" in names:
        require(report.get("documentation_only") == runner_docs.receipt(report), "文档检查凭证不符")
        require(report["python_counts"] == {} and report["checked_scripts"] == [] and set(report) <= {
            "format_version", "policy_version", "actual_dependencies", "timing", "environment_digest",
            "run_id", "started_at", "finished_at", "seconds", "end_to_end_seconds",
            "formal", "evidence", "checkpoints", "mode", "parallel", "shuffle", "base", "baseline",
            "python_counts", "checked_scripts", "stages", "planned_stages", "preflight", "optional_inputs",
            "ranking_rows", "selection", "status", "cleanup", "preflight_only", "host_os", "python_version",
            "commit", "tree", "worktree", "browser", "coordination", "process_cleanup", "not_run", "documentation_only",
        }, "文档验收不能附带其他测试结果")
        return
    require("documentation_only" not in report, "非文档选测不接受文档凭证")
    if "orchestrator_tests" in names:
        try:
            if ci:
                require("orchestrator_count" not in report, "CI 编排器自测只接受逐项结果")
                if mode == "delivery" and ci.get("executor") is not None:
                    import ci_delivery
                    ci_delivery.check_cases(report["orchestrator_started"], report["orchestrator_passed"],
                                            selection["framework_tests"])
                    ci_delivery.check_python(report, selection)
                else:
                    verify_ci_self_tests(report, self_test_cases())
            else:
                verify_self_tests(report["orchestrator_passed"], (selection or {}).get("framework_tests"),
                                  historical=historical)
        except RuntimeError as error:
            raise Rejected(str(error)) from None
    else:
        require(not {"orchestrator_passed", "orchestrator_started", "orchestrator_count"}.intersection(report),
                "未选择编排器自测却声称已执行")
    counts = report["python_counts"]
    suites = selection["python_tests"] if selection else []
    require(sorted(counts) == suites and all(type(value) is int and value > 0 for value in counts.values()),
            "专项空跑或缺少执行凭证")
    scripts = [path for path in (selection or {}).get("paths", []) if path in source
               and path.startswith("scripts/") and path.endswith((".py", ".sh"))]
    require(scripts == report["checked_scripts"], "缺少改动脚本检查")
    deploy = (selection or {}).get("deploy_local")
    require(report.get("deploy_local") == deploy and (not deploy or deploy in source), "模拟部署执行凭证不符")
    require((selection or {}).get("framework_tests") or deploy or scripts or suites
            or any(name in names for name in ("go_tests", "node_tests", "db_traffic", "frontend_static")),
            "没有实际选测")


def verify_preflight(report, selection, source):
    inputs = report["optional_inputs"]
    require(not inputs or runner_preflight.scope(report['mode'], selection)['needs_mysql'], '未选中数据库却声明可选配置')
    env = dict.fromkeys(inputs, "1")
    require(optional_inputs(env) == inputs, "可选配置摘要无效")
    require("RELAYGAUGE_TEST_SSE_TIMINGS" not in inputs or report["mode"] == "accept",
            "SSE 计时选项不适用于该模式")
    rows = report["ranking_rows"]
    require((type(rows) is int and 1000 <= rows <= 1000000) if "RELAYGAUGE_RANKING_ROWS" in inputs else rows is None,
            "排名规模配置摘要无效")
    if "PELICAN_TEST_WORKBENCH_LEGACY" in inputs or {"PELICAN_TEST_WORKBENCH_A", "PELICAN_TEST_WORKBENCH_B"} & env.keys():
        require({"PELICAN_TEST_WORKBENCH_A", "PELICAN_TEST_WORKBENCH_B"} <= env.keys(), "历史程序组合不完整")
    require(report["mode"] == "full" or not any(key.startswith("PELICAN_") or key == "RELAYGAUGE_TEST_CODEX"
                                                for key in inputs), "可选程序不适用于该模式")
    args = SimpleNamespace(mode=report["mode"], baseline=report["baseline"])
    checks = report["preflight"]
    probes = runner_preflight.probes(args, selection, env, ci=report.get("ci"), source=source)
    required = {name for name, *_ in probes}
    if report["format_version"] == 1:
        required.discard("mysql_upgrade")
    require(set(checks) == required, "预检项目不符")
    for name, item in checks.items():
        require(item["status"] == "pass" and duration(item["duration_seconds"]) and item["reason"] == "可用"
                and item["hint"], "预检未通过")
        if name in ("python", "git", "go", "mysqld", "mysql", "mysqldump", "codex", "gitleaks"):
            require(re.fullmatch(r"\d+\.\d+\.\d+", item["version"]), "缺少工具版本")
            release = tuple(map(int, item["version"].split(".")))
            if name in ("mysqld", "mysql", "mysqldump"):
                require(release[0] >= 8, "MySQL 版本不符")
            if name == "go":
                required = re.search(r"^go\s+(\d+\.\d+(?:\.\d+)?)\b", source.read("go.mod"), re.MULTILINE)
                require(required and release >= tuple(map(int, required[1].split("."))), "Go 版本不符")
            if name == "python":
                require((3, 9) <= release < (4,), "Python 版本不符")
            if name == "codex":
                require(item.get("smoke") == "pass", "缺少 CLI 窄测通过凭证")
                require(type(item["prerelease"]) is bool and (release > (0, 179, 0) or
                        (release == (0, 179, 0) and not item["prerelease"])), "CLI 版本不符")
        if name == "mysql_config_editor":
            require(type(item.get("exit_code")) is int and item["exit_code"] == 0 and item.get("cleanup") == "pass",
                    "本机升级登录文件预检凭证不符")
        if name == "mysql_upgrade":
            version = checks["mysql"]["version"]
            path, _, isolated = runner_preflight.upgrade_path(version, source)
            require(not isolated or version.startswith(("8.0.", "8.4.")), "本机升级客户端版本不符")
            require(item["phase"] == "client_preflight" and item["version"] == version and item["path"] == path
                    and type(item["exit_code"]) is int and item["exit_code"] == 0, "本机升级客户端预检凭证不符")
        if name == "node":
            require(re.fullmatch(r"v\d+\.\d+\.\d+", item["version"]), "Node 版本不符")
    require(checks["python"]["version"] == report["python_version"], "Python 版本不一致")
    if "gitleaks" in checks:
        require(checks["gitleaks"]["version"] == "8.30.1", "Gitleaks 版本不符")


def node_passed(result):
    counts = result["counts"]
    total = counts.get("tests")
    return (type(result["exit"]) is int and result["exit"] == 0 and type(result["cases"]) is int
            and type(total) is int and result["cases"] >= total > 0 and all(type(value) is int for value in counts.values())
            and counts == {"tests": total, "pass": total, "fail": 0, "skipped": 0, "cancelled": 0, "todo": 0})


GO_TEST = re.compile(r"^func (Test[A-Z0-9_][a-zA-Z0-9_]*)\s*\(", re.MULTILINE)


def go_declarations(packages, source, historical):
    if source is None:
        for package in packages:
            paths = Path(".").rglob("*_test.go") if package == "./..." else Path(package).glob("*_test.go")
            for path in paths:
                for name in GO_TEST.findall(path.read_text(encoding="utf-8")):
                    yield path, name
        return
    # v1 只统计函数名与左括号紧邻的声明，不能用新规则扩大历史必测范围。
    spacing = "" if historical else "[[:space:]]*"
    pattern = rf"^func Test[A-Z0-9_][a-zA-Z0-9_]*{spacing}\("
    definitions = git("grep", "-z", "-E", pattern, source.commit, "--", "*_test.go")
    for line in definitions.splitlines():
        file, declaration = line.split("\0", 1)
        yield file.split(":", 1)[1], declaration[5:].split("(", 1)[0].strip()


def expected_go(mode, selection, source, *, historical=False, ci=False, executor=None):
    if mode == "accept":
        return {GO_PREFIX + WORKSPACE}
    packages = go_packages(mode, selection)
    names = set()
    for path, test in go_declarations(packages, source, historical):
        directory = Path(path).parent
        if ci and mode in ("quick", "full", "race") and test_owner(test) != mode:
            continue
        # Only race mounts the page fixture in the regular package suite.
        if mode == "race" and path == db_traffic.VIEW_SOURCE:
            directory = Path(TRAFFIC_PACKAGE)
        elif "testdata" in directory.parts:
            continue
        if test == "TestMain" or ("./..." not in packages and "./" + str(directory) not in packages):
            continue
        pattern = go_filter(mode, selection, "./" + str(directory))
        if not pattern or re.search(pattern, test):
            names.add(f"relaygauge/{directory}/{test}")
    if mode in ("full", "race") and executor is not None:
        import ci_go
        owners = ci_go.shard_owners(mode, names)
        return {name for name, owner in owners.items() if owner == executor}
    return names


def expected_skip(name, mode, inputs):
    if not name.startswith(GO_PREFIX):
        return None
    test, child, _ = name.removeprefix(GO_PREFIX).partition("/")
    category = OPTIONAL_TESTS.get(test)
    if not category:
        if mode == "quick" and (test.endswith("MySQL") or test in DATABASE_TESTS_WITHOUT_SUFFIX):
            return "quick_mysql"
        return None
    if child:
        return None
    conditions = {"TestStreamingUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_PRE_STREAMING",
                  "TestSharedDatabaseUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_LEGACY",
                  "TestNewAPIChannelRetirementUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_PRE_RETIREMENT",
                  "TestGroupRankingsScaleMySQL": "RELAYGAUGE_RANKING_ROWS",
                  "TestGroupRankingsWriteGateMySQL": "RELAYGAUGE_RANKING_WRITES"}
    if test == TRAFFIC_VIEWS:
        enabled = mode != "race"
    elif test in (TRAFFIC_WINDOW, TRAFFIC_READS, TRAFFIC_POOLS):
        enabled = mode == "db-traffic"
    elif test == "TestGroupRankingsIncrementalMySQL":
        enabled = mode != "quick"
    elif category == "external_cli":
        enabled = mode == "full" and "RELAYGAUGE_TEST_CODEX" in inputs
    else:
        enabled = mode != "quick" and conditions.get(test) in inputs
    return None if enabled else category


def consistent_condition(name, tests, mode, inputs):
    result = tests[name]
    category = expected_skip(name, mode, inputs)
    if result["status"] == "skip":
        return category and result.get("reason") == result.get("skip_category") == category
    if category == "quick_mysql" and "/" not in name.removeprefix(GO_PREFIX):
        if not any(key.startswith(name + "/") and item["status"] == "skip" for key, item in tests.items()):
            return False
    return (category in (None, "quick_mysql") and "skip_category" not in result and "reason" not in result)


def verify_go(entry, expected, report):
    mode, shuffle, inputs = report["mode"], report["shuffle"], report["optional_inputs"]
    require(type(entry["go_parallel"]) is int and entry["go_parallel"] == report["parallel"], "Go 并行度不符")
    tests = entry["tests"]
    require(type(entry["go_exit"]) is int and entry["go_exit"] == 0 and duration(entry["go_seconds"]), "Go 进程未成功")
    started = entry["go_started"]
    if not expected or len(started) != len(set(started)) or set(started) != expected or not expected <= tests.keys():
        missing = sorted(expected - set(started))
        extra = sorted(set(started) - expected)
        terminal = sorted(expected - tests.keys())
        raise Rejected("Go 顶层用例未执行、重复或缺项" +
                       (f"，缺开始 {missing[0]}" if missing else "") +
                       (f"，多开始 {extra[0]}" if extra else "") +
                       (f"，缺终态 {terminal[0]}" if terminal else ""))
    packages = {name.rsplit("/", 1)[0] for name in expected}
    require(all(entry["go_packages"].get(package) == "pass" for package in packages)
            and set(entry["go_packages"].values()) <= {"pass", "skip"}, "Go 包未通过")
    filters = (report.get("selection") or {}).get("go_filters", {})
    if mode == "affected":
        raced = set()
        for package, pattern in (report.get("selection") or {}).get("race_filters", {}).items():
            prefix = "relaygauge/" + package.removeprefix("./") + "/"
            matches = {name for name in expected if name.startswith(prefix) and re.search(pattern, name[len(prefix):])}
            require(any(tests[name]["status"] == "pass" for name in matches), "定向 -race 未命中通过的用例")
            raced.update(matches)
        require(sorted(entry.get("race_started", [])) == sorted(raced), "定向 -race 顶层用例未执行、重复或缺项")
    if mode == "affected" and filters and "./..." not in filters:
        selected = {"relaygauge/" + package.removeprefix("./") for package in filters}
        require(set(entry["go_packages"]) == selected, "Go 执行包与选测不符")
        # 只有入口包允许只编译，且关联包仍须执行实际测试。
        require(all(package.startswith("relaygauge/cmd/") and entry["go_packages"][package] == "skip"
                    for package in selected - packages), "Go 包筛选未命中用例")
    seeds = entry["shuffle_seeds"]
    require((packages <= seeds.keys() and all(type(seed) is int for seed in seeds.values())) if shuffle else not seeds,
            "随机顺序与种子不符")
    passed = False
    for name, result in tests.items():
        root = name
        while root and root not in expected:
            root = root.rpartition("/")[0]
        require(root and duration(result["seconds"]), "用例与选测不符")
        require(result["status"] in ("pass", "skip") and consistent_condition(name, tests, mode, inputs),
                "用例失败或执行条件不符")
        require(name == root or tests[root]["status"] == "pass", "跳过的顶层用例包含执行记录")
        passed |= name == root and result["status"] == "pass"
    require(passed, "没有通过的 Go 顶层用例")


def verify_database_phases(entry, disk=False):
    ddl = entry["create_table_seconds"]
    require(ddl is None if disk else duration(ddl), "建表统计不符")
    for phase in ("create_database", "drop_database", "drop_user"):
        elapsed = entry["phases"].get(phase)
        records = [result["phases"][phase] for result in entry["tests"].values() if phase in result.get("phases", {})]
        require(duration(elapsed) and elapsed > 0 and records and all(duration(value) for value in records)
                and abs(elapsed - sum(records)) <= 0.000501, "缺少建库、删库或账号清理计时")


def verify_mysql(report, *, ci=None, historical=False):
    expected = mysql_environment(dict.fromkeys(report['optional_inputs'], '1') | {'TZ': 'UTC'})
    require(report.get('mysql_environment') == expected and 'mysql_fault_failure' not in report,
            'MySQL 环境配置不符或存在故障注入失败')
    planned = report["preflight"]["mysql_storage"]["storage"]
    storage = report["mysql_storage"]
    require(planned in ("tmpfs", "磁盘") and storage in (planned, "磁盘")
            and (report["mode"] != "disk" or planned == storage == "磁盘"), "MySQL 介质不符")
    require(report["mysql_identity"] == report["mysql_inventory"] == report["cleanup"] == "pass",
            "MySQL 身份、清单或清理未确认")
    if "mysql_fault_tests" in report["planned_stages"]:
        try:
            if ci:
                verify_injections(report)
            else:
                verify_faults(report, historical=historical)
        except RuntimeError:
            raise Rejected("故障注入或清理凭证异常") from None
    if report["mode"] != "db-traffic":
        verify_database_phases(report, report["mode"] == "disk")


def verify_window(window):
    counters = {"SQL", "Failed", "Affected", "BatchRows", "Connect", "Prepare", "Close", "Quit", "Ping", "Turns",
                "Sent", "Received"}
    server = {"Questions", "Received", "Sent", "Connections", "Flush", "Uptime"}

    def check(values, keys):
        require(set(values) == keys and all(type(values[key]) is int and values[key] >= 0 for key in keys),
                "流量计数器缺失或无效")

    require(window["Start"] and duration(window["Seconds"]) and len(window["Nodes"]) == 2, "采样窗口或节点无效")
    for field in ("Before", "After"):
        check(window[field], server)
    for field in ("Checks", "total"):
        check(window[field], counters)
    for node in window["Nodes"]:
        check(node["Total"], counters)
        for row in node["Rows"] or []:
            check({key: row[key] for key in counters}, counters)
            require(all(isinstance(row[key], str) for key in ("Pool", "Business", "Kind")), "流量贡献维度无效")


def verify_traffic(report, *, smoke=False, historical=False):
    traffic = report["traffic"]
    parameters = traffic.get("parameters")
    require(isinstance(parameters, dict) and parameters.get("protocol") in (2, 3), "正式验收只接受加权回放")
    baseline = report["baseline"]
    if baseline is not None:
        require(resolve(baseline) == baseline == report["preflight"]["baseline"]["commit"], "流量基线不符")
    if smoke:
        require(baseline == report["commit"] and traffic["dirty"] is False, "CI 流量短窗必须从当前提交双构建")
    require(traffic["smoke"] is smoke and not report["shuffle"] and traffic["paired_versions"] is bool(baseline)
            and traffic["errors"] == [] and traffic["windows"], "流量计划不完整")
    require(traffic["commits"] == {"A": baseline or report["commit"], "B": report["commit"]}
            and len(traffic["batches"]) == 1, "正式回放需要当前版本的一次完整执行")
    for field in ("windows", "discarded"):
        for window in traffic[field]:
            verify_window(window)
    try:
        if smoke:
            check_db_traffic.verify_replay(report, True)
        else:
            check_db_traffic.verify_report(report, historical=historical)
    except ValueError as error:
        raise Rejected(str(error)) from None
    if not smoke:
        require(traffic["verdict"] in ("同版基线", "整体及空闲流量达标"), "流量未达标或不可判定")
    for entry in report["go_runs"]:
        stage, = entry["stages"]
        span(stage, "duration_seconds")
        verify_go(entry, {GO_PREFIX + entry["test"]}, report)
        verify_database_phases(entry)


def browser_passed(report, selection, *, historical=False):
    names = ("workspace", "route") if historical else browser_scenarios(selection)
    probe = report["preflight"]["chromium"]
    expected = [dict(scenario=name, version=probe["version"], playwright_version=probe["playwright_version"])
                for name in names]
    if report["browser"]["scenarios"] != expected:
        return False
    if historical:
        return True
    for name, child in (("quality-override", "QualityOverride"), ("service-nodes", "ServiceNodes")):
        result = report["tests"].get(GO_PREFIX + WORKSPACE + "/Workbenches/Routing/" + child)
        if name in names:
            if not result or result["status"] != "pass":
                return False
        elif result is not None:
            return False
    return True


def verify_execution(report, selection, source, *, historical=False, ci=None):
    mode = report["mode"]
    require("mysql_partitions" not in report or (ci and mode == "full"), "额外的数据库实例分组")
    scope = runner_preflight.scope(mode, selection)
    if mode == "db-traffic":
        verify_traffic(report, smoke=ci is not None, historical=historical)
    else:
        require(report["baseline"] is None, "流量基线不适用")
    if selection and selection.get("frontend_static"):
        require(report.get("frontend_static") == runner_frontend.check_static(selection["frontend_static"], source),
                "页面静态检查凭证不符")
    else:
        require("frontend_static" not in report, "未选择页面静态检查却声称已执行")
    if "node_tests" in stages(mode, selection, ci=ci):
        files = runner_node.files(source) if not selection or selection["node_all"] else selection["node_files"]
        results = report["node_results"]
        if ci:
            missing = set(files) - {item["file"] for item in results}
            if missing:
                raise Rejected("Node 缺少实跑文件：" + min(missing))
        require(files and sorted(report["node_files"]) == files == sorted(item["file"] for item in results)
                and report["node"] == "pass" and all(node_passed(item) for item in results), "Node 未执行或覆盖不全")
        totals = {key: sum(item["counts"][key] for item in results) for key in results[0]["counts"]}
        require(report["node_counts"] == totals and all(type(value) is int for value in report["node_counts"].values()),
                "Node 逐文件结果与汇总不一致")
        if ci:
            try:
                for item in results:
                    runner_node.verify_cases(item, runner_node.declarations(item["file"], source))
            except RuntimeError as error:
                raise Rejected(str(error)) from None
    elif ci or mode == "affected" and "frontend_static" in selection:
        require(not {"node", "node_files", "node_results", "node_counts"}.intersection(report),
                "未选择 Node 测试却声称已执行")
    if scope["go"] and mode != "db-traffic":
        expected = expected_go(mode, selection, source, historical=historical, ci=ci is not None,
                               executor=ci.get("executor") if ci else None)
        if ci and mode in ("quick", "full"):
            import ci_go
            expected = ci_go.verify_execution(report, ci, expected)
        verify_go(report, expected, report)
        if ci and mode == "race":
            require(sorted(report.get("race_started", [])) == sorted(expected), "完整竞态用例未执行")
    elif ci:
        require(not {"go_started", "go_packages", "tests", "go_exit"}.intersection(report),
                "未选择普通 Go 套件却声称已执行")
    if ci:
        require(mode == "race" or "race_started" not in report, "额外竞态执行记录")
        require(mode == "db-traffic" or not {"traffic", "go_runs"}.intersection(report), "额外流量执行记录")
        require(mode == "full" or not {"mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"}.intersection(report),
                "额外真实故障执行记录")
    if scope["needs_mysql"]:
        verify_mysql(report, ci=ci, historical=historical)
    else:
        require(report["cleanup"] == ("not_required" if scope["go"] else "not_started"), "清理状态不符")
    browser = report["browser"]
    require(browser["selected"] is scope["accept"], "浏览器选测不符")
    if scope["accept"]:
        probe = report["preflight"]["chromium"]
        pin = re.search(r"^playwright==(\d+\.\d+\.\d+)$", source.read("requirements.txt"), re.MULTILINE)
        require(pin and pin[1] == probe["playwright_version"] and probe["channel"] == "chromium"
                and probe["cleanup"] == "pass" and re.fullmatch(r"\d+(?:\.\d+){3}", probe["version"]), "浏览器预检不符")
        require(report["accept"] == browser["status"] == report["tests"][GO_PREFIX + WORKSPACE]["status"] == "pass"
                and browser_passed(report, selection, historical=historical), "浏览器实际执行不完整或版本不一致")
    else:
        require(browser["status"] == "not_selected" and browser["scenarios"] == [] and "accept" not in report,
                "未选择浏览器却声称已执行")


def same(a, b):
    return json.dumps(a, sort_keys=True) == json.dumps(b, sort_keys=True)


def environment_digest(report, env):
    # 只保存摘要。预检负责工具版本，此处补充同版本下的工具替换及运行环境变化。
    checks = report["preflight"]
    keys = "PATH HOME LANG LC_ALL TZ TMPDIR PYTHONPATH PYTHONHOME VIRTUAL_ENV LD_LIBRARY_PATH".split()
    if "go" in checks:
        keys += ("GOENV GOROOT GOPATH GOARCH GOOS GOWORK GOEXPERIMENT GOTOOLCHAIN GOMAXPROCS "
                 "GODEBUG GOMEMLIMIT GOGC GOAMD64 GOARM GOARM64 GO386 GOPPC64 GORISCV64 "
                 "GOCACHE GOCACHEPROG GOMODCACHE GOTMPDIR GO111MODULE").split()
        keys.extend(key for key in env if key.startswith("CGO_"))
        keys += "CC CXX FC PKG_CONFIG CPATH C_INCLUDE_PATH CPLUS_INCLUDE_PATH LIBRARY_PATH".split()
    if "node" in checks or "chromium" in checks:
        keys += ["NODE_OPTIONS", "NODE_PATH", "PLAYWRIGHT_BROWSERS_PATH"]
    tools = {"git", "go", "node", "gitleaks", "mysql", "mysqld", "mysqldump", "mysql_config_editor"} & checks.keys()
    if "deploy_tools" in checks:
        tools.update(runner_preflight.DEPLOY_TOOLS)
    files = [Path(sys.executable)]
    for name in sorted(tools):
        binary = shutil.which(name, path=env.get("PATH"))
        if binary is None:
            raise RuntimeError("无法核实预检工具")
        files.append(Path(binary))
    if "go" in checks and env.get("GOENV") != "off":
        config = Path(env.get("XDG_CONFIG_HOME") or Path.home() / ".config")
        goenv = Path(env.get("GOENV") or config / "go/env")
        if goenv.is_file():
            files.append(goenv)
    identities = [runner_preflight.file_identity(path) for path in files]
    values = [platform.machine(), platform.release(), identities, {key: env.get(key) for key in keys}]
    return hashlib.sha256(json.dumps(values, sort_keys=True).encode()).hexdigest()


def actual_dependencies(report):
    # 预检会真实拉起 Chromium，但 MySQL 只做静态预检。启动失败不等于确定未启动。
    chromium = report["preflight"].get("chromium")
    mysql = "mysql_storage" in report
    if not mysql and any(stage["name"] == "mysql_startup" for stage in report["stages"]):
        mysql = None
    browser = chromium is not None
    if chromium and chromium["status"] != "pass":
        browser = None
    return dict(mysql=mysql, browser=browser)


def timing(report):
    wait = report.get("coordination", {}).get("wait_seconds", 0)
    execution = round(report["seconds"] - wait, 3)
    selection = report.get("selection") or {}
    target = None
    if report["mode"] == "affected" and not report["preflight_only"]:
        if not report["formal"]:
            target = 10
        elif (len(selection.get("go_packages", [])) > 1
              or selection.get("go") and (selection.get("node") or selection.get("accept")
                                          or selection.get("python_tests") or selection.get("frontend_static"))):
            target = 120
        else:
            target = 60 if selection.get("needs_mysql") else 30
    return dict(wait_seconds=wait, execution_seconds=execution, target_seconds=target,
                delta_seconds=round(execution - target, 3) if target is not None else None)


def verify(report, select, *, historical=False, ci=None):
    if ci is None:
        require("ci" not in report, "CI 分片只能由同轮汇总核验")
    else:
        if "orchestrator_tests" in ci["pending"]:
            expected = ci["pending"]["orchestrator_tests"]
            declared = report["ci"]["pending"].get("orchestrator_tests", {})
            require(declared.get("source") == "delivery", "缺少对 delivery 编排器自测的直接引用")
            if not same(declared, expected):
                missing = set(expected["cases"]).difference(declared.get("cases", []))
                if missing:
                    raise Rejected("引用 delivery 编排器自测缺项：" + min(missing))
                raise Rejected("引用 delivery 编排器自测清单重复或不符")
        require(not historical, "CI 不能核验历史报告")
        if not same(report.get("ci"), ci):
            actual_ci = report.get("ci") if isinstance(report.get("ci"), dict) else {}
            expected_ci = ci if isinstance(ci, dict) else {}
            changed = sorted(key for key in set(actual_ci) | set(expected_ci)
                             if not same(actual_ci.get(key), expected_ci.get(key)))
            raise Rejected("CI 计划不符" + (f"，字段 {changed[0]}" if changed else ""))
        require(report["mode"] == ci["mode"] and report["parallel"] == ci["parallel"], "CI 模式或并行度不符")
        require(report["commit"] == ci["sha"], "CI 提交不符")
        require(report["shuffle"] is False and not report["optional_inputs"], "CI 执行选项不符")
        require(report["mode"] == "delivery" or report["selection"] is None, "CI 非预期选测存在")
    if type(report["format_version"]) is not int:
        raise ValueError
    if historical:
        require(report["format_version"] == 1 and not {"policy_version", "environment_digest", "actual_dependencies",
                                                      "timing"}.intersection(report), "仅可核验原始 v1 历史报告")
        from runner_legacy import selected_files as select
    else:
        require(report["format_version"] == FORMAT_VERSION, "版本不符，v1 报告仅支持 --historical 历史核验")
    require(report["formal"] is (ci is None) and report["preflight_only"] is False and report["mode"] in MODES,
            "验收类型不符" if ci else "不是正式验收")
    require(report["status"] == "pass" and report["evidence"]["valid"] is (ci is None)
            and report["evidence"]["reasons"] == (["pending_round"] if ci else []), "验收失败或证据无效")
    span(report, "seconds")
    if not (re.fullmatch("[a-f0-9]{32}", report["run_id"]) and report["host_os"] and report["python_version"]
            and type(report["parallel"]) is int and report["parallel"] in (1, 2, 4, 8)
            and type(report["shuffle"]) is bool and report["end_to_end_seconds"] == report["seconds"]):
        raise ValueError
    commit = resolve(report["commit"])
    require(commit == report["commit"] and resolve(commit, "tree") == report["tree"] and report["worktree"] == "clean",
            "提交或工作树不符")
    base = report["base"]
    if report["mode"] == "affected":
        require(base != commit and resolve(base) == base, "比较基线无效")
    else:
        require(base is None, "比较基线不适用")
    source = Snapshot(commit)
    selection = None
    if report["mode"] == "affected":
        selection = select(source.changes(base), source, base)
    elif not historical and report["mode"] == "accept" and report["selection"] is not None:
        names = report["selection"]["browser_scenarios"]
        require(isinstance(names, list) and len(names) == 1 and names[0] in BROWSER_SCENARIOS, "单场景选测不符")
        selection = single_browser(names[0])
    elif report["mode"] == "delivery":
        if ci and ci.get("executor") is not None:
            import ci_delivery
            selection = ci_delivery.selection(ci["executor"])
        else:
            selection = dict(python_tests=sorted(PYTHON_SUITES))
    require(same(report["selection"], selection), "选测与提交差异不符")
    coordination = report["coordination"]
    require(report["process_cleanup"] == "pass", "子进程清理未确认")
    require(coordination["parallel_verification"] is False, "并行验证不能代替正式验收")
    heavy = heavy_run(report["mode"], selection)
    measurements = None if historical else experiments(report)
    if heavy or measurements is not None:
        if not (historical or ci):
            require(coordination.get("heavy") is heavy and same(coordination.get("experiments"), measurements),
                    "实验与选测不符")
            require(not measurements or pressure_recorded(coordination), "实验 CPU 等待记录不符")
        require(coordination["status"] == "acquired" and duration(coordination["wait_seconds"])
                and coordination["wait_seconds"] <= report["seconds"]
                and type(coordination["previous_cleanup_unverified"]) is bool, "重型回归协调证据不符")
    else:
        require(coordination["status"] == "not_required" and "wait_seconds" not in coordination, "轻量任务协调状态不符")
    verify_stages(report, selection, source, ci, historical=historical)
    verify_preflight(report, selection, source)
    verify_execution(report, selection, source, historical=historical, ci=ci)
    if historical:
        return
    require(report["policy_version"] == POLICY_VERSION, "验收策略版本不符")
    require(re.fullmatch("[0-9a-f]{64}", report["environment_digest"]), "环境摘要无效")
    scope = runner_preflight.scope(report["mode"], selection)
    require(same(report["actual_dependencies"], actual_dependencies(report))
            and report["actual_dependencies"]["mysql"] is scope["needs_mysql"]
            and report["actual_dependencies"]["browser"] is scope["accept"], "实际启动的依赖不符")
    require(same(report["timing"], timing(report)), "验收耗时摘要不符")


INVALID = (OSError, RuntimeError, LookupError, TypeError, ValueError, AttributeError, ArithmeticError)


def finalize(report, select, *, ci=None):
    report.update(actual_dependencies=actual_dependencies(report), timing=timing(report))
    ran = {stage["name"] for stage in report.get("stages", [])}
    report["not_run"] = [dict(name=name, reason="earlier_failure") for name in report["planned_stages"] if name not in ran]
    evidence = report["evidence"]
    if report["status"] != "pass":
        evidence["reasons"].append(report["status"])
    elif report["formal"] or ci:
        evidence["valid"] = ci is None
        try:
            verify(report, select, ci=ci)
        except Rejected as error:
            evidence["reasons"].append(str(error))
        except INVALID:
            evidence["reasons"].append("缺少必要证据或无法核实")
        if evidence["reasons"] != (["pending_round"] if ci else []):
            report["status"] = "fail"
            evidence["valid"] = False


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError
    return fields


def reuse(args, current, env, select):
    def probes(report):
        return {name: {k: v for k, v in item.items() if k != "duration_seconds"}
                for name, item in report["preflight"].items()}

    try:
        require(args.reuse_report.is_file(), "未找到已有报告")
        data = args.reuse_report.read_bytes()
        saved = json.loads(data, object_pairs_hook=unique_fields)
        verify(saved, select)
        if "local_worker_limit" in saved or args.local_workers is not None:
            require(current.get("local_worker_limit") == saved.get("local_worker_limit", saved.get("local_workers", 1))
                    or "local_worker_limit" not in current, "复用条件不符：local_worker_limit")
        for field in ("mode", "commit", "tree", "base", "selection", "parallel", "shuffle", "host_os",
                      "python_version", "optional_inputs", "ranking_rows", "mysql_environment"):
            require(same(current.get(field), saved.get(field)), f"复用条件不符：{field}")
        require(not current["selection"].get("gaps") and not saved["coordination"].get("previous_cleanup_unverified"),
                "存在未核实的覆盖或清理风险")
        runner_preflight.check(args, current["selection"], env, current, None)
        require(not current["preflight"].get("go", {}).get("workspace"), "Go 工作区可能引用候选树外的模块")
        require(current["process_cleanup"] == "pass" and same(probes(current), probes(saved))
                and environment_digest(current, env) == saved["environment_digest"], "依赖或运行环境变化")
        checkpoint(current, "final")
        require(resolve(args.base) == saved["base"] and args.reuse_report.read_bytes() == data,
                "基线或报告发生变化")
    except Rejected as error:
        raise RuntimeError(f"拒绝复用：{error}") from None
    except INVALID:
        raise RuntimeError("拒绝复用：无法核实报告、版本或环境") from None
    print(f"已复用正式报告 {saved['run_id']}，本次只核验条件，未重跑测试")


def review(argv, select):
    parser = SafeParser(prog="./scripts/test.sh verify-report", allow_abbrev=False,
                        description="按正式报告的实际选测阶段核验，包含选中的 MySQL 故障与清理凭证。")
    parser.add_argument("--report", required=True, type=Path)
    parser.add_argument("--historical", action="store_true", help="只读核验原始 v1 报告，不用于本版验收")
    parser.add_argument("--commit", required=True)
    parser.add_argument("--base")
    parser.add_argument("--baseline")
    parser.add_argument("--mode", choices=MODES)
    parser.add_argument("--parallel", choices=[1, 2, 4, 8], type=int)
    parser.add_argument("--shuffle", action=argparse.BooleanOptionalAction)
    parser.add_argument("--scenario", choices=BROWSER_SCENARIOS, help="核验指定单场景")
    parser.add_argument("--require-browser", action="store_true", help="要求完整浏览器验收")
    parser.add_argument("--require-mysql", action="store_true")
    args = parser.parse_args(argv)
    try:
        report = json.loads(args.report.read_text(encoding="utf-8"), object_pairs_hook=unique_fields)
        verify(report, select, historical=args.historical)
        if "documentation_only" in report:
            require(args.base is not None, "核验纯文档报告必须指定 --base")
            require(args.parallel is None and args.shuffle is None, "纯文档未覆盖 Go 执行条件")
        target = resolve(args.commit)
        if target != report["commit"]:
            if resolve(target, "tree") == report["tree"]:
                raise Rejected("不同提交同树，仅可在核对历史与基线后作补充依据，不改变归属")
            raise Rejected("提交与文件树不同，不能证明目标版本通过")
        for field in ("mode", "parallel", "shuffle", "base", "baseline"):
            expected = getattr(args, field)
            if expected is not None:
                if field in ("base", "baseline"):
                    expected = resolve(expected)
                require(report[field] == expected, f"指定条件不符：{field}")
        scope = runner_preflight.scope(report["mode"], report["selection"])
        covered = browser_scenarios(report["selection"]) if scope["accept"] else ()
        if args.scenario:
            require(covered == (args.scenario,), "未运行指定单场景")
        if args.require_browser or (args.mode == "accept" and not args.scenario):
            require(covered == BROWSER_SCENARIOS, "未覆盖完整浏览器验收")
        require(not args.require_mysql or scope["needs_mysql"], "未覆盖 MySQL")
    except Rejected as error:
        print(error, file=sys.stderr)
        return 1
    except INVALID:
        print("报告格式、必要字段或本地 Git 对象无法核实", file=sys.stderr)
        return 2
    if report["coordination"].get("previous_cleanup_unverified"):
        print("警告：此前任务清理未确认，请另行复核。", file=sys.stderr)
    if args.historical:
        print(f"v1 历史证据核验通过，归属 {target}，不适用于当前策略")
        return 0
    if "documentation_only" in report:
        print(f"正式文档证据核验通过：affected documentation_only {target}；未执行业务回归")
        return 0
    if covered:
        print("浏览器场景：" + "、".join(covered))
    for gap in (report["selection"] or {}).get("gaps", []):
        print(f"覆盖缺口：{gap}", file=sys.stderr)
    faults = "已核验" if "mysql_fault_tests" in report["planned_stages"] else "未选中"
    print(f"正式证据核验通过：{report['mode']} {target}；MySQL 故障凭证：{faults}")
    return 0
