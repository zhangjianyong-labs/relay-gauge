"""任务、集成与 reg 推送工作流的同轮证据；不访问网络。"""

from dataclasses import asdict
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
from test_manifest import CI_ROLES, CI_SHARD_COUNT, DELIVERY_SHARD_COUNT, ci_plan, race_scope, traffic_scope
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
        actual_job = env.get("GITHUB_JOB") == (job if job in ("delivery", "delivery-shard") else "regression-shard")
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
    if (env.get("GITHUB_ACTIONS") != "true" or (not task and env.get("GITHUB_JOB") != job)
            or (task and not actual_job)
            or not valid_source or env.get("GITHUB_REF") != ref
            or not re.fullmatch(r"[\w.-]+/[\w.-]+", repository)
            or env.get("GITHUB_WORKFLOW_REF") != workflow_ref
            or not all(re.fullmatch("[1-9][0-9]*", value) for value in (run, attempt))
            or not re.fullmatch("[a-f0-9]{40}", sha) or evidence.resolve("HEAD") != sha
            or evidence.revision()["worktree"] != "clean"):
        raise RuntimeError("无法核实 CI 任务、版本或轮次")
    ctx = dict(repository=repository, workflow=workflow, ref=ref, sha=sha,
               actions_run_id=run, attempt=attempt)
    if task and job in ("delivery", "delivery-shard"):
        ctx["task_identity"] = asdict(identity)
    return ctx


def begin(args):
    role = args.ci_role
    job, mode, parallel = CI_ROLES[role]
    executor = os.environ.get("CI_EXECUTOR") or None
    if executor is not None:
        count = DELIVERY_SHARD_COUNT if role == "delivery" else CI_SHARD_COUNT
        if role not in ("full", "race", "delivery") or executor not in {str(index) for index in range(count)}:
            raise RuntimeError("CI 执行分片不符")
        executor = int(executor)
    if (args.mode != mode or args.parallel != parallel or not args.report or args.formal or args.preflight
            or args.dry_run or args.parallel_verification or args.shuffle or args.scenario or args.checkpoint
            or args.resume or args.views or args.mixed_only or args.reads or args.pools
            or (job == "mysql" and os.environ.get("CI_MATRIX_SUITE") != role)
            or (role == "traffic" and not (args.smoke and args.baseline == "HEAD"))):
        raise RuntimeError("CI 分工与执行参数不符")
    if role == "delivery" and executor is not None:
        import ci_delivery
        return dict(**context("delivery-shard"), **ci_delivery.plan(executor))
    return dict(**context(job), **ci_plan(role, executor=executor))


def stamp(ctx, task):
    return (f"{ctx['repository']}/{ctx['workflow']}@{ctx['ref']}:{ctx['sha']}:"
            f"{ctx['actions_run_id']}:{ctx['attempt']}:{task}")


def scope(ctx, base):
    require(re.fullmatch("[0-9a-f]{40}", base), "Security 比较提交无效")
    if ctx["workflow"] == ".github/workflows/integration-ci.yml":
        return dict(base=base, traffic="true", race="required", stamp=stamp(ctx, "security"))
    return dict(base=base, traffic=traffic_scope(base), race=race_scope(base), stamp=stamp(ctx, "security"))


def expected_artifacts(ctx, needs):
    """先检查实际任务和步骤，再下载；不以制品缺失替代失败原因。"""
    failures = []
    for job in ("security", "delivery", "quick", "browser_accept", "mysql"):
        state = needs.get(job, {}).get("result")
        if state != "success":
            reason = state if state in ("cancelled", "skipped", "failure") else "缺失或未知"
            failures.append(f"{job}: {reason}")
    mysql = needs.get("mysql", {}).get("outputs", {})
    for step in ("full", "faults", "traffic", "explain", "race", "verify"):
        if mysql.get(step) in ("failure", "cancelled"):
            failures.append(f"MySQL / {step}: {mysql[step]}")
    require(not failures, "；".join(failures))
    security = needs["security"]["outputs"]
    frozen = scope(ctx, security.get("base", ""))
    require(all(security.get(key) == value for key, value in frozen.items()), "Security 范围、来源或轮次不符")
    exempt = {"traffic": frozen["traffic"] == "false", "race": frozen["race"] == "exempt"}
    for job, steps in (("security", ("scope", "scan")), ("quick", ("deploy", "tests")),
                       ("browser_accept", ("tests",)), ("delivery", ("tests",)), ("mysql", ("faults", "verify"))):
        for step in steps:
            require(needs[job]["outputs"].get(step) == "success", f"{job} / {step} 步骤未通过")
    artifacts = {}
    for role, (job, _, _) in CI_ROLES.items():
        if job == "mysql":
            require(mysql.get(role + "_stamp") == stamp(ctx, "mysql:" + role), f"{role} 矩阵来源或轮次不符")
            skipped = exempt.get(role, False)
            require(mysql.get(role) == ("skipped" if skipped else "success"), f"{role} 执行与累计范围不符")
            if role == "traffic":
                require(mysql.get("explain") == ("success" if skipped else "skipped"), "traffic 免测说明不符")
            artifact = mysql.get(role + "_artifact", "")
            if skipped:
                require(not artifact, f"{role} 免测与上传结果冲突")
                continue
        else:
            artifact = needs[job]["outputs"].get("artifact", "")
        require(re.fullmatch("[1-9][0-9]*", artifact) and artifact not in artifacts.values(),
                f"{role} 制品标识缺失或重复")
        artifacts[role] = artifact
    return artifacts


def verify_shard(ctx, role, report, executor=None, *, inventory=None):
    try:
        if inventory is None:
            plan = ci_plan(role, executor=executor)
        else:
            from ci_go import partition
            plan = partition(inventory, executor)
        expected = dict(**ctx, **plan)
        evidence.verify(report, None, ci=expected)
        if role == "full" and executor not in (None, 0):
            require(not {"mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"}.intersection(report),
                    "非首片重复声明故障注入证据")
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
        for name in set(names) if role == "traffic" else names:
            require(name not in owners,
                    f"Go 用例重复执行：{name}（{owners.get(name)} 与 {role}）")
            owners.setdefault(name, role)


def single_artifacts(ctx, needs):
    """只取单一 job 的 artifact id；不读取任何 matrix job output。"""
    for job in ("security", "delivery", "quick", "browser_accept", "mysql"):
        require(needs.get(job, {}).get("result") == "success", f"{job} 本轮未成功")
    security = needs["security"]["outputs"]
    frozen = scope(ctx, security.get("base", ""))
    require(all(security.get(key) == value for key, value in frozen.items()),
            "Security 范围、来源或轮次不符")
    for job, steps in (("security", ("scope", "scan")), ("delivery", ("tests",)),
                       ("quick", ("deploy", "tests")), ("browser_accept", ("tests",))):
        for step in steps:
            require(needs[job]["outputs"].get(step) == "success", f"{job} / {step} 未通过")
    artifacts = {}
    for role, job in (("delivery", "delivery"), ("quick", "quick"), ("accept", "browser_accept")):
        artifact = needs[job]["outputs"].get("artifact", "")
        require(re.fullmatch("[1-9][0-9]*", artifact) and artifact not in artifacts.values(),
                f"{role} 制品标识缺失或重复")
        artifacts[role] = artifact
    return artifacts, frozen


def verify_matrix_round(ctx, needs, root):
    """核验集成 PR 和 reg push 的 full/race 确定性分片及单轮制品。"""
    artifacts, frozen = single_artifacts(ctx, needs)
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
        if role == "delivery":
            import ci_delivery
            report = ci_delivery.verify(report, ctx)
        else:
            verify_shard(ctx, role, report)
        actual[role] = report

    expected_matrix = {f"{role}-{index}" for role in ("full", "race") for index in range(CI_SHARD_COUNT)}
    expected_matrix.add("traffic")
    exempt = {"traffic": frozen["traffic"] == "false", "race": frozen["race"] == "exempt"}
    matrix_root = root / "mysql"
    require(matrix_root.is_dir() and not matrix_root.is_symlink(), "缺少 MySQL 分片制品目录")
    expected_folders = {f"relaygauge-mysql-{item}-{ctx['actions_run_id']}-{ctx['attempt']}"
                        for item in expected_matrix}
    require({path.name for path in matrix_root.iterdir()} == expected_folders,
            "MySQL 分片制品缺失、额外或 run/attempt 不符")
    inventories = {}
    for key in sorted(expected_matrix):
        if key == "traffic":
            role, raw_executor, executor = "traffic", "", None
        else:
            role, raw_executor = key.rsplit("-", 1)
            executor = int(raw_executor)
        folder = matrix_root / f"relaygauge-mysql-{key}-{ctx['actions_run_id']}-{ctx['attempt']}"
        path = folder / (f"relaygauge-{role}.json" if role == "traffic"
                         else f"relaygauge-{role}-{raw_executor}.json")
        require(folder.is_dir() and not folder.is_symlink() and list(folder.iterdir()) == [path]
                and path.is_file() and not path.is_symlink(), f"{key} 分片文件缺失、重复或错配")
        try:
            report = json.loads(path.read_bytes(), object_pairs_hook=evidence.unique_fields)
        except (OSError, ValueError):
            raise evidence.Rejected(f"{key} 分片无法读取或字段重复") from None
        if exempt.get(role):
            expected_stamp = stamp(ctx, f"mysql:{role}:{raw_executor}")
            require(report == expected_stamp + ":skipped:success", f"{key} 免测步骤、来源或轮次不符")
            continue
        if executor is not None and role not in inventories:
            inventories[role] = ci_plan(role)
        verify_shard(ctx, role, report, executor, inventory=inventories.get(role))
        actual[key] = report

    require({item.name for item in root.iterdir()} == {*artifacts.values(), "mysql"},
            "存在额外或缺失的同轮制品")
    runs = [r["run_id"] for key, r in actual.items() if key != "delivery"] + actual["delivery"]["shard_run_ids"]
    require(len(set(runs)) == len(runs), "分片执行标识重复")
    verify_unique_go_runs(actual)
    for role in ("full", "race"):
        shard_reports = [actual[key] for key in sorted(actual) if key.startswith(role + "-")]
        if not shard_reports:
            continue
        expected = inventories[role]["test_filters"]
        observed = {}
        for report in shard_reports:
            for package, names in report["ci"]["test_filters"].items():
                observed.setdefault(package, []).extend(names)
        observed = {package: sorted(names) for package, names in observed.items()}
        require(observed == expected, f"{role} 分片并集不完整、重复或越界")

    delivery = actual["delivery"]
    cases = sorted(delivery["orchestrator_passed"])
    if "traffic" in actual:
        require_ci_cases(cases, check_db_traffic.required_ci_tests(actual["traffic"]["traffic"]))
    lines = []
    for key, report in actual.items():
        if key == "delivery":
            lines.append(f"delivery 已逐项核验 {len(report['shard_run_ids'])} 片，专项 {sum(report['python_counts'].values())} 项")
            continue
        lines.append(f"{key} 实跑（报告 {report['run_id']}）：" + "、".join(report["planned_stages"]))
        for group, ref in report["ci"]["pending"].items():
            if group == "node_tests":
                files = runner_node.passed_files(actual["quick"]["node_results"])
                require(key.startswith("full-") and ref == dict(source="quick", files=files),
                        "full 未直接引用 quick 的完整 Node 实跑结果")
                lines.append(f"{key} → quick：已核验 Node 逐项实跑结果")
                continue
            require(group == "orchestrator_tests" and ref == dict(source="delivery", cases=cases),
                    f"{key} 未直接引用 delivery 的完整实跑结果")
            lines.append(f"{key} → delivery：已核验 {group}")
    if frozen["traffic"] == "false":
        lines.append(f"traffic 免测：相对 main {frozen['base']}，Security 判定免测。")
    if frozen["race"] == "exempt":
        lines.append(f"race 免测：相对 main {frozen['base']}，Security 判定免测。")
    return "\n".join([*lines, "delivery 编排器逐项实跑通过：", *cases])


def verify_round(ctx, needs, root):
    artifacts = expected_artifacts(ctx, needs)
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
    require({item.name for item in root.iterdir()} == set(artifacts.values()), "存在额外制品")
    require(len({r["run_id"] for r in actual.values()}) == len(actual), "分片执行标识重复")
    verify_unique_go_runs(actual)
    source = actual["delivery"]
    cases = sorted(source["orchestrator_passed"])
    if "traffic" in actual:
        require_ci_cases(cases, check_db_traffic.required_ci_tests(actual["traffic"]["traffic"]))
    lines = []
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
        if role not in actual:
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
        report = json.loads(Path(args[0]).read_bytes(), object_pairs_hook=evidence.unique_fields)
        raw_executor = os.environ.get("CI_EXECUTOR", "")
        require(not raw_executor or (action in ("full", "race") and
                raw_executor in {str(index) for index in range(CI_SHARD_COUNT)}), "分片编号无效")
        executor = int(raw_executor) if raw_executor else None
        verify_shard(context(job), action, report, executor)
        if action == "traffic":
            print("\n".join(check_db_traffic.markdown(report["traffic"])))
        print(f"{action} 实跑已核验，引用待同轮汇总")
        return
    ctx = context("full")
    needs = json.loads(os.environ["CI_NEEDS"], object_pairs_hook=evidence.unique_fields)
    if action == "matrix-require":
        single_artifacts(ctx, needs)
        return
    if action == "matrix-round":
        print(verify_matrix_round(ctx, needs, Path(args[0])))
        return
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
