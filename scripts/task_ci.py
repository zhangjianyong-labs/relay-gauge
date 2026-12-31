"""任务 CI：冻结平台身份，按合并候选选测；不使用 reg 的分片证据。"""

import base64
import json
import os
from dataclasses import asdict
from pathlib import Path
import re
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_check import attempt_path, pages, positive
from issue_check import read_api
from task_evidence import Identity, READ_ERRORS


WORKFLOW = ".github/workflows/task-ci.yml"
REQUIRED_JOBS = ("Task identity", "Task security", "Task delivery", "Task regression")


def marker(identity):
    return (f"task-v1 {identity.pr} {identity.head_ref} {identity.head_sha} {identity.base_sha} "
            f"{identity.candidate_sha} {identity.run_id} {identity.run_attempt}")


def binding_from_jobs(jobs):
    """只解码 Actions 步骤元数据；必须再由 task_evidence 校验目标、run 和整轮 jobs。"""
    try:
        job, = [row for row in jobs if row["name"] == REQUIRED_JOBS[0]]
        step, = [item for item in job["steps"] if item["name"].startswith("task-v1 ")]
        if any(item["status"] != "completed" or item["conclusion"] != "success" for item in (job, step)):
            return None
        _, pr, ref, head, base, candidate, run, attempt = step["name"].split(" ")
        repository = re.fullmatch(r"https://api.github.com/repos/([^/]+/[^/]+)/actions/jobs/([0-9]+)", job["url"])
        if not repository:
            return None
        branch = job["head_branch"]
        if branch == ref and job["head_sha"] in (head, candidate):
            event = "pull_request"
        elif re.fullmatch(rf"gh-readonly-queue/main/pr-{re.escape(pr)}(?:-[\w-]+)?", branch) and job["head_sha"] == candidate:
            event = "merge_group"
        elif branch == "main" and job["head_sha"] == candidate:
            event = "push"
        else:
            return None
        identity = Identity(repository[1], int(pr), ref, "main", head, base, candidate,
                            "main" if event == "push" else "task", event, WORKFLOW, int(run), int(attempt))
        if (identity.valid() and re.fullmatch(r"task/[1-9][0-9]*", ref) and marker(identity) == step["name"]
                and all(positive(job[key]) for key in ("id", "run_id", "run_attempt"))
                and (str(job["id"]), str(job["run_id"]), str(job["run_attempt"])) == (repository[2], run, attempt)):
            return asdict(identity)
    except (ValueError, KeyError, TypeError, AttributeError):
        return None


def load_binding(repository, run_id, run_attempt, *, get=read_api):
    """从指定轮次读取身份；只接受与调用方受信副本一致的工作流。"""
    if not (isinstance(repository, str) and positive(run_id) and positive(run_attempt) and re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", repository)):
        return None
    root = f"repos/{repository}"
    try:
        endpoint = f"{root}/{attempt_path(run_id, run_attempt)}/jobs?per_page=100"
        binding = binding_from_jobs(pages(endpoint, "jobs", get))
        if not binding or any(binding[k] != v for k, v in (
                ("repository", repository), ("run_id", run_id), ("run_attempt", run_attempt))):
            return None
        file = get(f"{root}/contents/{WORKFLOW}?ref={binding['candidate_sha']}")
        if (file["path"] == WORKFLOW and file["type"] == "file" and file["encoding"] == "base64"
                and base64.b64decode("".join(file["content"].splitlines()), validate=True)
                == (Path(__file__).resolve().parents[1] / WORKFLOW).read_bytes()):
            return binding
    except READ_ERRORS + (AttributeError,):
        return None


def current_identity():
    from runner_evidence import git, revision

    env = os.environ
    _, pr, ref, head, base, candidate, run, attempt = env["TASK_BINDING"].split(" ")
    event = env["GITHUB_EVENT_NAME"]
    kind = "main" if event == "push" else "task"
    result = Identity(env["GITHUB_REPOSITORY"], int(pr), ref, "main", head, base, candidate,
                      kind, event, WORKFLOW, int(run), int(attempt))
    actual = revision()
    github_ref = env["GITHUB_REF"]
    parents = git("show", "-s", "--format=%P", "HEAD").split()
    expected_sha = env.get("TASK_CANDIDATE_SHA", env["GITHUB_SHA"])
    if result.event == "pull_request":
        parents_match = parents == [base, head]
    else:
        # A merge-group candidate can contain earlier queued PRs; only its
        # first parent is the frozen main base. The platform event binds which
        # task PR this candidate is being checked.
        parents_match = len(parents) >= 1 and parents[0] == base
    if (not result.valid() or not re.fullmatch(r"task/[1-9][0-9]*", ref) or marker(result) != env["TASK_BINDING"]
            or (run, attempt) != (env["GITHUB_RUN_ID"], env["GITHUB_RUN_ATTEMPT"])
            or candidate != expected_sha or actual["commit"] != candidate or actual["worktree"] != "clean"
            or env["GITHUB_WORKFLOW_REF"] != f"{result.repository}/{WORKFLOW}@{github_ref}"
            or (result.event == "pull_request" and github_ref != f"refs/pull/{pr}/merge")
            or (result.event == "merge_group"
                and not re.fullmatch(rf"refs/heads/gh-readonly-queue/main/pr-{result.pr}(?:-[\w-]+)?", github_ref))
            or not parents_match):
        raise ValueError("任务身份不符")
    return result


def plan(identity):
    from run_tests import selected_files
    from runner_evidence import Snapshot
    from test_manifest import FULL_RUNNER_PATHS, race_scope, traffic_scope

    source = Snapshot(identity.candidate_sha)
    paths = source.changes(identity.base_sha)
    selection = selected_files(paths, source, identity.base_sha)
    # Always retain the quick regression lane, but only expand to the full
    # database suite when the cumulative changed scope or framework paths need
    # it. This preserves task-level risk selection instead of making every
    # documentation-only candidate pay for three isolated MySQL jobs.
    roles = ["quick"]
    broad = (selection["gaps"] or selection["full"] or selection["accept"]
             or FULL_RUNNER_PATHS.intersection(paths) or WORKFLOW in paths)
    if broad or selection["needs_mysql"]:
        roles.append("full")
    if broad:
        roles.append("accept")
    if traffic_scope(identity.base_sha) != "false" or WORKFLOW in paths:
        roles.append("traffic")
    if race_scope(identity.base_sha) != "exempt":
        roles.append("race")
    from test_manifest import CI_ROLES, ci_plan
    from test_manifest import CI_SHARD_COUNT
    ctx = dict(repository=identity.repository, workflow=identity.workflow,
               ref=os.environ["GITHUB_REF"], sha=identity.candidate_sha,
               actions_run_id=str(identity.run_id), attempt=str(identity.run_attempt))
    units = []
    for role in roles:
        executors = range(CI_SHARD_COUNT) if role in ("full", "race") else (None,)
        for executor in executors:
            job, mode, _ = CI_ROLES[role]
            key = f"{role}-{executor}" if executor is not None else role
            units.append(dict(key=key, role=role, executor=executor, job=job, mode=mode,
                              suite=job == "mysql", ci=dict(**ctx, **ci_plan(role, executor=executor))))
    return dict(identity=asdict(identity), selection=selection,
                roles=[unit["key"] for unit in units], units=units)


def deployment_script(expected, key):
    # 模拟部署归 quick 唯一执行，不为纯部署变更启动浏览器和数据库全量回归。
    return expected["selection"].get("deploy_local") if key == "quick" else None


def verify_bundle(bundle, expected, delivery_report):
    import check_db_traffic
    import runner_evidence as evidence

    reports = bundle["reports"]
    if not evidence.same(bundle, dict(expected, reports=reports)) or set(reports) != set(expected["roles"]):
        raise ValueError("任务报告来源或执行范围不符")
    for key, entry in reports.items():
        report = entry.copy()
        if not evidence.same(report.pop("task_identity"), expected["identity"]):
            raise ValueError("分项报告与本轮任务身份不符")
        if report.pop("task_deploy_local", None) != deployment_script(expected, key):
            raise ValueError("任务模拟部署执行凭证缺失或归属不符")
        unit = next(item for item in expected["units"] if item["key"] == key)
        if (report["mode"] != unit["mode"] or report["commit"] != expected["identity"]["candidate_sha"]
                or report["status"] != "pass" or report["worktree"] != "clean" or report["optional_inputs"]
                or not evidence.same(report.get("ci"), unit["ci"])):
            raise ValueError("报告与任务计划不符")
        evidence.verify(report, None, ci=unit["ci"])
        if unit["role"] == "traffic":
            evidence.verify_mysql(report)
            verify_traffic_source_tests(report, delivery_report)
            evidence.verify_traffic(report, smoke=True)
    verify_unique_role_tests(reports, expected["units"])
    verify_pending_references(dict(reports, delivery=delivery_report), expected["units"])


def verify_traffic_source_tests(report, delivery_report):
    """Check traffic's delegated source tests against this run's delivery evidence."""
    import check_db_traffic
    from runner_evidence import require

    passed = delivery_report.get("orchestrator_passed")
    require(isinstance(passed, list) and passed and len(passed) == len(set(passed)),
            "delivery 编排器自测结果缺失或重复")
    required = {case.rsplit(".", 1)[-1]
                for case in check_db_traffic.required_ci_tests(report["traffic"])}
    require(required.issubset(passed), "delivery 编排器自测未覆盖流量来源检查")


def verify_unique_role_tests(reports, units):
    """Reject cross-role duplicate Go/Node tests while allowing traffic A/B pairs."""
    go_owners = {}
    node_owners = {}
    for key, report in reports.items():
        role = next(item["role"] for item in units if item["key"] == key)
        names = (["relaygauge/internal/relaygauge/" + item["test"] for item in report.get("go_runs", [])]
                 if role == "traffic" else report.get("go_started", []))
        for name in (set(names) if role == "traffic" else names):
            if name in go_owners:
                raise ValueError(f"Go 用例跨分片重复执行：{name}")
            go_owners[name] = role
        if report.get("node_results"):
            from runner_node import passed_files
            for file, cases in passed_files(report["node_results"]).items():
                for case in cases:
                    name = f"{file}:{case}"
                    if name in node_owners:
                        raise ValueError(f"Node 用例跨分片重复执行：{name}")
                    node_owners[name] = role


def verify_pending_references(reports, units):
    """Bind delegated Python and Node coverage to the actual owner reports."""
    from test_manifest import self_test_cases
    from runner_node import passed_files
    from runner_evidence import require

    delivery = reports.get("delivery")
    require(isinstance(delivery, dict), "缺少 delivery 的编排器自测来源")
    cases = sorted(delivery.get("orchestrator_passed", []))
    require(cases and len(cases) == len(set(cases)), "delivery 编排器自测清单为空或重复")
    source_cases = sorted(self_test_cases())
    require(cases == sorted(case.rsplit(".", 1)[-1] for case in source_cases),
            "delivery 编排器自测未覆盖当前完整清单")
    quick = reports.get("quick")
    require(isinstance(quick, dict), "缺少 quick Node 测试来源")
    files = passed_files(quick.get("node_results", []))
    for unit in units:
        if unit["role"] == "delivery":
            continue
        pending = unit["ci"].get("pending", {})
        require(pending.get("orchestrator_tests") == dict(source="delivery", cases=source_cases),
                f"{unit['key']} 未准确引用本轮 delivery 编排器自测")
        if unit["role"] == "full":
            require(pending.get("node_tests") == dict(source="quick", files=files),
                    f"{unit['key']} 未准确引用本轮 quick Node 实跑")


def verify_shards(expected, root, delivery_path):
    """Load exactly the current matrix units, then verify one same-round bundle."""
    require = __import__("runner_evidence").require
    units = expected["units"]
    require(isinstance(units, list) and units and
            all(isinstance(unit, dict) and set(unit) == {"key", "role", "executor", "job", "mode", "suite", "ci"}
                for unit in units),
            "任务回归分片计划无效")
    keys = [unit["key"] for unit in units]
    require(len(keys) == len(set(keys)) and set(keys) == set(expected["roles"]), "任务回归分片计划重复或缺项")
    actual = {}
    expected_files = set()
    for key in keys:
        filename = f"{key}.json"
        expected_files.add(filename)
        path = root / filename
        require(path.is_file() and not path.is_symlink(), f"缺少当前轮次的 {key} 分片")
        try:
            raw = json.loads(path.read_bytes(), object_pairs_hook=__import__("runner_evidence").unique_fields)
        except (OSError, ValueError):
            raise ValueError(f"{key} 分片无法读取或字段重复") from None
        actual[key] = raw
    require({p.name for p in root.iterdir()} == expected_files, "任务回归分片存在额外或重复报告")
    try:
        delivery = json.loads(delivery_path.read_bytes(), object_pairs_hook=__import__("runner_evidence").unique_fields)
    except (OSError, ValueError):
        raise ValueError("本轮 Task delivery 报告无法读取或字段重复") from None
    delivery_report = verify_delivery(delivery, Identity(**expected["identity"]))
    bundle = dict(expected, reports=actual)
    verify_bundle(bundle, expected, delivery_report)
    return bundle


def execute(expected, path, key=None):
    from runner_evidence import unique_fields

    if key not in expected["roles"]:
        raise ValueError("任务回归分片不在冻结计划中")
    unit = next(item for item in expected["units"] if item["key"] == key)
    role, mode, parallel, job = unit["role"], unit["mode"], unit["ci"]["parallel"], unit["job"]
    args = ["--smoke", "--baseline", "HEAD"] if role == "traffic" else []
    command = [sys.executable, "-B", str(Path(__file__).with_name("run_tests.py")), mode,
               "--parallel", str(parallel), "--ci-role", role, "--report", str(path), *args]
    env = dict(os.environ, TASK_BINDING=marker(Identity(**expected["identity"])))
    if job == "mysql":
        env["CI_MATRIX_SUITE"] = role
    if unit["executor"] is not None:
        env["CI_EXECUTOR"] = str(unit["executor"])
    script = deployment_script(expected, key)
    if script:
        result = subprocess.run(["bash", script], env=env, capture_output=True, text=True)
        if result.returncode or "本机部署回归通过" not in result.stdout.splitlines():
            raise ValueError("任务模拟部署失败或缺少完成凭证")
    subprocess.run(command, env=env, check=True)
    raw = json.loads(path.read_bytes(), object_pairs_hook=unique_fields)
    if not isinstance(raw, dict) or {"task_identity", "task_deploy_local"}.intersection(raw):
        raise ValueError("任务分片报告结构不符")
    if script:
        raw["task_deploy_local"] = script
    path.write_text(json.dumps(dict(task_identity=expected["identity"], **raw), sort_keys=True))


def execute_delivery(identity, path):
    from runner_evidence import unique_fields
    subprocess.run([sys.executable, "-B", str(Path(__file__).with_name("run_tests.py")), "delivery",
                    "--report", str(path), "--formal"], check=True)
    raw = json.loads(path.read_bytes(), object_pairs_hook=unique_fields)
    if not isinstance(raw, dict) or "task_identity" in raw:
        raise ValueError("任务交付报告结构不符")
    path.write_text(json.dumps(dict(task_identity=asdict(identity), **raw), sort_keys=True))


def verify_delivery(bundle, identity):
    import runner_evidence as evidence
    from run_tests import selected_files
    report = bundle.copy()
    if not evidence.same(report.pop("task_identity"), asdict(identity)):
        raise ValueError("任务交付报告身份不符")
    if (report.get("mode") != "delivery" or report.get("commit") != identity.candidate_sha
            or report.get("status") != "pass" or report.get("worktree") != "clean"
            or report.get("optional_inputs")):
        raise ValueError("任务交付报告范围不符")
    evidence.verify(report, selected_files)
    return report


def main():
    from runner_evidence import unique_fields

    identity = current_identity()
    if os.environ["GITHUB_JOB"] == "delivery":
        expected = dict(identity=asdict(identity), modes=["delivery"])
    elif os.environ["GITHUB_JOB"] in ("regression-plan", "regression-shard", "regression-summary"):
        expected = plan(identity)
    else:
        raise ValueError
    action, *args = sys.argv[1:]
    if action == "plan":
        print(json.dumps(expected))
        return
    if action == "run":
        path = Path(args[0])
        if os.environ["GITHUB_JOB"] == "delivery":
            execute_delivery(identity, path)
        else:
            role, = args[1:]
            execute(expected, path, role)
    elif action == "verify":
        if os.environ["GITHUB_JOB"] == "regression-summary":
            verify_shards(expected, Path(args[0]), Path(args[1]))
        elif os.environ["GITHUB_JOB"] == "delivery":
            verify_delivery(json.loads(Path(args[0]).read_bytes(), object_pairs_hook=unique_fields), identity)
        else:
            verify_bundle(json.loads(Path(args[0]).read_bytes(), object_pairs_hook=unique_fields), expected)
    else:
        raise ValueError


if __name__ == "__main__":
    from runner_evidence import Rejected
    try:
        main()
    except READ_ERRORS + (AttributeError, ArithmeticError, Rejected):
        sys.exit("无法核实任务候选、选测范围或报告")
