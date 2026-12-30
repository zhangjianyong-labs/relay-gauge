"""只在 reg 推送工作流内使用的同轮证据；不访问网络。"""

import json
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import runner_evidence as evidence
import runner_node
import check_db_traffic
from check_mysql_faults import require_ci_cases
from test_manifest import CI_ROLES, CI_SHARD_COUNT, ci_plan, race_scope, traffic_scope
from runner_evidence import require


def context(job):
    env = os.environ
    repository = env.get("GITHUB_REPOSITORY", "")
    event = env.get("GITHUB_EVENT_NAME")
    task = bool(env.get("TASK_BINDING"))
    if task:
        # Task-role reports use the same #612 CI plan, but their source is
        # independently frozen by task_ci's platform identity binding.
        from task_ci import current_identity
        identity = current_identity()
        ref = env.get("GITHUB_REF", "")
        workflow = ".github/workflows/task-ci.yml"
        workflow_ref = f"{repository}/{workflow}@{ref}"
        valid_source = (identity.repository == repository and identity.workflow == workflow
                        and identity.event == event and identity.candidate_sha == env.get("GITHUB_SHA"))
        actual_job = env.get("GITHUB_JOB") in ("regression-shard", "delivery")
    elif event == "push":
        ref = "refs/heads/reg"
        workflow = ".github/workflows/ci.yml"
        workflow_ref = f"{repository}/{workflow}@{ref}"
        valid_source = True
    elif event == "pull_request":
        ref = env.get("GITHUB_REF", "")
        workflow = ".github/workflows/integration-ci.yml"
        workflow_ref = f"{repository}/{workflow}@{ref}"
        number = re.fullmatch(r"refs/pull/([1-9][0-9]*)/merge", ref)
        valid_source = (bool(number) and env.get("GITHUB_BASE_REF") == "reg"
                        and re.fullmatch(r"integration/[A-Za-z0-9_-][A-Za-z0-9_.-]*",
                                         env.get("GITHUB_HEAD_REF", "")) is not None)
    else:
        raise RuntimeError("CI 事件来源不符")
    sha = env.get("GITHUB_SHA", "")
    run = env.get("GITHUB_RUN_ID", "")
    attempt = env.get("GITHUB_RUN_ATTEMPT", "")
    integration_mysql_job = (job == "mysql" and event == "pull_request"
                             and env.get("CI_MATRIX_SUITE") in ("full", "traffic", "race")
                             and env.get("GITHUB_JOB") == "mysql_" + env.get("CI_MATRIX_SUITE", ""))
    if (env.get("GITHUB_ACTIONS") != "true" or (not task and env.get("GITHUB_JOB") != job
                                                   and not integration_mysql_job)
            or (task and not actual_job)
            or not valid_source or env.get("GITHUB_REF") != ref
            or not re.fullmatch(r"[\w.-]+/[\w.-]+", repository)
            or env.get("GITHUB_WORKFLOW_REF") != workflow_ref
            or not all(re.fullmatch("[1-9][0-9]*", value) for value in (run, attempt))
            or not re.fullmatch("[a-f0-9]{40}", sha) or evidence.resolve("HEAD") != sha
            or evidence.revision()["worktree"] != "clean"):
        raise RuntimeError("无法核实 CI 任务、版本或轮次")
    return dict(repository=repository, workflow=workflow, ref=ref, sha=sha,
                actions_run_id=run, attempt=attempt)


def begin(args):
    role = args.ci_role
    job, mode, parallel = CI_ROLES[role]
    executor = os.environ.get("CI_EXECUTOR") or None
    if executor is not None:
        if role not in ("full", "race") or executor not in ("0", "1", "2"):
            raise RuntimeError("CI 执行分片不符")
        executor = int(executor)
    if (args.mode != mode or args.parallel != parallel or not args.report or args.formal or args.preflight
            or args.dry_run or args.parallel_verification or args.shuffle or args.scenario or args.checkpoint
            or args.resume or args.views or args.mixed_only or args.reads or args.pools
            or (job == "mysql" and os.environ.get("CI_MATRIX_SUITE") != role)
            or (role == "traffic" and not (args.smoke and args.baseline == "HEAD"))):
        raise RuntimeError("CI 分工与执行参数不符")
    return dict(**context(job), **ci_plan(role, executor=executor))


def stamp(ctx, task):
    return (f"{ctx['repository']}/{ctx['workflow']}@{ctx['ref']}:{ctx['sha']}:"
            f"{ctx['actions_run_id']}:{ctx['attempt']}:{task}")


def scope(ctx, base):
    require(re.fullmatch("[0-9a-f]{40}", base), "Security 比较提交无效")
    return dict(base=base, traffic=traffic_scope(base), race=race_scope(base), stamp=stamp(ctx, "security"))


def expected_artifacts(ctx, needs):
    """先检查实际任务和步骤，再下载；不以制品缺失替代失败原因。"""
    failures = []
    for job in ("security", "delivery", "quick", "browser_accept", "mysql_full"):
        state = needs.get(job, {}).get("result")
        if state != "success":
            reason = state if state in ("cancelled", "skipped", "failure") else "缺失或未知"
            failures.append(f"{job}: {reason}")
    for role in ("traffic", "race"):
        state = needs.get("mysql_" + role, {}).get("result")
        if state != "success":
            failures.append(f"mysql_{role}: {state or '缺失或未知'}")
    require(not failures, "；".join(failures))
    security = needs["security"]["outputs"]
    frozen = scope(ctx, security.get("base", ""))
    require(all(security.get(key) == value for key, value in frozen.items()), "Security 范围、来源或轮次不符")
    exempt = {"traffic": frozen["traffic"] == "false", "race": frozen["race"] == "exempt"}
    for job, steps in (("security", ("scope", "scan")), ("quick", ("deploy", "tests")),
                       ("browser_accept", ("tests",)), ("delivery", ("tests",))):
        for step in steps:
            require(needs[job]["outputs"].get(step) == "success", f"{job} / {step} 步骤未通过")
    artifacts = {}
    for role, (job, _, _) in CI_ROLES.items():
        if role in ("full", "race"):
            if role == "race":
                skipped = exempt[role]
                require(needs["mysql_race"]["result"] == "success", "race matrix 未成功")
                if skipped:
                    continue
            else:
                require(needs["mysql_full"]["result"] == "success", "full matrix 未成功")
            # Full/race reports are collected by exact run/attempt matrix artifact names.
            continue
        if job == "mysql":
            mysql_job = needs["mysql_" + role]
            outputs = mysql_job.get("outputs", {})
            require(outputs.get("stamp") == stamp(ctx, "mysql:" + role), f"{role} 来源或轮次不符")
            skipped = exempt.get(role, False)
            require(outputs.get("tests") == ("skipped" if skipped else "success"), f"{role} 执行与累计范围不符")
            if role == "traffic":
                require(outputs.get("explain") == ("success" if skipped else "skipped"), "traffic 免测说明不符")
            artifact = outputs.get("artifact", "")
            if skipped:
                require(not artifact, f"{role} 免测与上传结果冲突")
                continue
        else:
            artifact = needs[job]["outputs"].get("artifact", "")
        require(re.fullmatch("[1-9][0-9]*", artifact) and artifact not in artifacts.values(),
                f"{role} 制品标识缺失或重复")
        artifacts[role] = artifact
    return artifacts


def verify_shard(ctx, role, report, *, executor=None):
    try:
        expected = dict(**ctx, **ci_plan(role, executor=executor))
        evidence.verify(report, None, ci=expected)
    except evidence.Rejected as error:
        raise evidence.Rejected(f"{role}: {error}") from None
    except evidence.INVALID:
        raise evidence.Rejected(f"{role}: 分片字段缺失或无法核实") from None


def verify_unique_go_runs(actual):
    owners = {}
    for role, report in actual.items():
        if role == "traffic":
            names = [evidence.GO_PREFIX + entry["test"] for entry in report.get("go_runs", [])]
        else:
            names = report.get("go_started", [])
        for name in names:
            require(name not in owners or owners[name] == role,
                    f"Go 用例重复执行：{name}（{owners.get(name)} 与 {role}）")
            owners.setdefault(name, role)


def verify_full_shards(ctx, reports):
    """Require all deterministic full executors and exactly one fault-injection owner."""
    require(set(reports) == set(range(CI_SHARD_COUNT)),
            f"full executor 缺失、重复或超出 0–{CI_SHARD_COUNT - 1}")
    owners = {}
    for executor in range(CI_SHARD_COUNT):
        report = reports[executor]
        verify_shard(ctx, "full", report, executor=executor)
        stages = report.get("planned_stages", [])
        fault_fields = {"mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"}
        has_fault_stage = "mysql_fault_tests" in stages
        has_fault_evidence = fault_fields.issubset(report)
        has_partial_fault_evidence = bool(fault_fields.intersection(report)) and not has_fault_evidence
        require(has_fault_stage == (executor == 0),
                f"full executor {executor} 的 MySQL fault 分工不符")
        require(has_fault_evidence == (executor == 0),
                f"full executor {executor} 的 MySQL fault 证据不符")
        require(not has_partial_fault_evidence, f"full executor {executor} 的 MySQL fault 证据不完整")
        for name in report.get("go_started", []):
            require(name not in owners, f"full Go 用例重复执行：{name}")
            owners[name] = executor
    require(bool(owners), "full Go 分片覆盖为空")
    expected = evidence.expected_go("full", None, evidence.Snapshot("HEAD"), ci=True)
    require(set(owners) == expected, "full Go 分片覆盖缺失或包含额外用例")
    return reports


def load_full_shards(ctx, root):
    """Read exactly this run/attempt's three separately uploaded full reports."""
    require(root.is_dir() and not root.is_symlink(), "full 分片制品目录缺失或无效")
    prefix = f"relaygauge-full-{ctx['actions_run_id']}-{ctx['attempt']}-"
    expected = {prefix + str(executor) for executor in range(CI_SHARD_COUNT)}
    entries = list(root.iterdir())
    require({entry.name for entry in entries} == expected,
            "full 分片制品集合缺失、重复或混入其他轮次")
    reports = {}
    for executor in range(CI_SHARD_COUNT):
        folder = root / (prefix + str(executor))
        path = folder / f"relaygauge-full-{executor}.json"
        require(folder.is_dir() and not folder.is_symlink()
                and list(folder.iterdir()) == [path] and path.is_file() and not path.is_symlink(),
                f"full executor {executor} 制品文件缺失、重复或错配")
        try:
            report = json.loads(path.read_bytes(), object_pairs_hook=evidence.unique_fields)
        except (OSError, ValueError):
            raise evidence.Rejected(f"full executor {executor} 制品无法读取或字段重复") from None
        reports[executor] = report
    return verify_full_shards(ctx, reports)


def verify_race_shards(ctx, reports):
    require(set(reports) == set(range(CI_SHARD_COUNT)),
            f"race executor 缺失、重复或超出 0–{CI_SHARD_COUNT - 1}")
    owners = {}
    for executor in range(CI_SHARD_COUNT):
        report = reports[executor]
        verify_shard(ctx, "race", report, executor=executor)
        require(not {"mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"}.intersection(report),
                f"race executor {executor} 出现非 race 的故障注入证据")
        for name in report.get("race_started", []):
            require(name not in owners, f"race Go 用例重复执行：{name}")
            owners[name] = executor
    expected = evidence.expected_go("race", None, evidence.Snapshot("HEAD"), ci=True)
    require(set(owners) == expected, "race Go 分片覆盖缺失或包含额外用例")
    return reports


def load_race_shards(ctx, root, *, exempt):
    require(root.is_dir() and not root.is_symlink(), "race 分片制品目录缺失或无效")
    prefix = f"relaygauge-race-{ctx['actions_run_id']}-{ctx['attempt']}-"
    expected = set() if exempt else {prefix + str(executor) for executor in range(CI_SHARD_COUNT)}
    entries = list(root.iterdir())
    require({entry.name for entry in entries} == expected,
            "race 分片制品集合缺失、重复或混入其他轮次")
    reports = {}
    for executor in range(CI_SHARD_COUNT) if not exempt else ():
        folder = root / (prefix + str(executor))
        path = folder / f"relaygauge-race-{executor}.json"
        require(folder.is_dir() and not folder.is_symlink()
                and list(folder.iterdir()) == [path] and path.is_file() and not path.is_symlink(),
                f"race executor {executor} 制品文件缺失、重复或错配")
        try:
            reports[executor] = json.loads(path.read_bytes(), object_pairs_hook=evidence.unique_fields)
        except (OSError, ValueError):
            raise evidence.Rejected(f"race executor {executor} 制品无法读取或字段重复") from None
    return verify_race_shards(ctx, reports) if reports else reports


def verify_round(ctx, needs, root):
    artifacts = expected_artifacts(ctx, needs)
    full_reports = load_full_shards(ctx, root / "full-shards")
    race_exempt = needs["security"]["outputs"].get("race") == "exempt"
    race_reports = load_race_shards(ctx, root / "race-shards", exempt=race_exempt)
    actual = {}
    for role, artifact in artifacts.items():
        folder = root / artifact
        require(folder.is_dir() and not folder.is_symlink(), f"{role} 缺少指定制品 {artifact}")
        path = folder / f"relaygauge-{role}.json"
        require(list(folder.iterdir()) == [path] and path.is_file() and not path.is_symlink(),
                f"{role} 制品文件缺失、重复或错配")
        try:
            report = json.loads(path.read_bytes(), object_pairs_hook=evidence.unique_fields)
        except (OSError, ValueError):
            raise evidence.Rejected(f"{role} 制品无法读取或字段重复") from None
        verify_shard(ctx, role, report)
        actual[role] = report
    require({item.name for item in root.iterdir()} == set(artifacts.values()) | {"full-shards", "race-shards"}, "存在额外制品")
    require(len({r["run_id"] for r in actual.values()}) == len(actual), "分片执行标识重复")
    verify_unique_go_runs(actual)
    all_reports = dict(actual)
    all_reports.update({f"full-{executor}": report for executor, report in full_reports.items()})
    all_reports.update({f"race-{executor}": report for executor, report in race_reports.items()})
    require(len({r["run_id"] for r in all_reports.values()}) == len(all_reports), "分片执行标识重复")
    verify_unique_go_runs(all_reports)
    source = actual["delivery"]
    cases = sorted(source["orchestrator_passed"])
    if "traffic" in actual:
        require_ci_cases(cases, check_db_traffic.required_ci_tests(actual["traffic"]["traffic"]))
    lines = []
    if full_reports:
        lines.append(f"full 分片：已核验 {len(full_reports)} 片完整并集及唯一 fault owner")
        lines.append("full → delivery：所有分片均直接引用本轮 delivery 编排器自测")
        files = runner_node.passed_files(actual["quick"]["node_results"])
        lines.append("full → quick：所有分片均直接引用本轮 Node 实跑结果：")
        lines.extend(f"    {file} {json.dumps(path, ensure_ascii=False)}"
                     for file, paths in files.items() for path in paths)
    if race_reports:
        lines.append(f"race 分片：已核验 {len(race_reports)} 片完整并集和无重叠")
        lines.append("race → delivery：所有分片均直接引用本轮 delivery 编排器自测")
    for role, report in actual.items():
        lines.append(f"{role} 实跑（制品 {artifacts[role]}，报告 {report['run_id']}）："
                     + "、".join(report["planned_stages"]))
        for group, ref in report["ci"]["pending"].items():
            if group == "node_tests":
                files = runner_node.passed_files(actual["quick"]["node_results"])
                require(role == "full" and ref == dict(source="quick", files=files),
                        "full 未直接引用 quick 的完整 Node 实跑结果")
                lines.append("full → quick：已核验 Node 逐项实跑通过：")
                lines.extend(f"    {file} {json.dumps(path, ensure_ascii=False)}"
                             for file, paths in files.items() for path in paths)
                continue
            require(group == "orchestrator_tests" and ref == dict(source="delivery", cases=cases),
                    f"{role} 未直接引用 delivery 的完整实跑结果")
            lines.append(f"{role} → delivery：已核验 {group}，逐项见下方唯一实跑清单")
    for role in ("traffic", "race"):
        if role not in actual and (role == "traffic" or race_exempt):
            lines.append(f"{role} 免测：相对 main {needs['security']['outputs']['base']}，"
                         "Security 判定免测、执行步骤跳过、说明步骤成功")
    return "\n".join([*lines, "delivery 编排器逐项实跑通过：", *cases])


def main():
    action, *args = sys.argv[1:]
    if action == "scope":
        base = evidence.resolve(args[0] if args else "refs/remotes/origin/main")
        for name, value in scope(context("security"), base).items():
            print(f"{name}={value}")
        return
    if action in CI_ROLES:
        job = CI_ROLES[action][0]
        require(job != "mysql" or os.environ.get("CI_MATRIX_SUITE") == action, "矩阵行不符")
        executor = os.environ.get("CI_EXECUTOR") or None
        if executor is not None:
            require(action in ("full", "race") and executor in ("0", "1", "2"), "CI executor 不符")
            executor = int(executor)
        report = json.loads(Path(args[0]).read_bytes(), object_pairs_hook=evidence.unique_fields)
        verify_shard(context(job), action, report, executor=executor)
        if action == "traffic":
            print("\n".join(check_db_traffic.markdown(report["traffic"])))
        print(f"{action} 实跑已核验，引用待同轮汇总")
        return
    ctx = context("full")
    needs = json.loads(os.environ["CI_NEEDS"], object_pairs_hook=evidence.unique_fields)
    if action == "round":
        print(verify_round(ctx, needs, Path(args[0])))
        return
    if action == "require":
        expected_artifacts(ctx, needs)
        return
    raise ValueError


if __name__ == "__main__":
    try:
        main()
    except (evidence.Rejected, RuntimeError) as error:
        sys.exit(str(error))
    except evidence.INVALID:
        sys.exit("CI 证据缺失或无法核实")
