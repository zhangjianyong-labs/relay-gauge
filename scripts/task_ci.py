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
    targeted = any(selection.get(key) for key in (
        "go", "node", "tooling", "python_tests", "deploy_local", "framework_tests", "frontend_static", "documentation_only"))
    modes = ["affected"] if targeted else []
    if selection["gaps"] or selection["full"] or FULL_RUNNER_PATHS.intersection(paths) or WORKFLOW in paths:
        modes.extend(("full", "accept"))
    if traffic_scope(identity.base_sha) != "false" or WORKFLOW in paths:
        modes.append("db-traffic")
    if race_scope(identity.base_sha) != "exempt":
        modes.append("race")
    return dict(identity=asdict(identity), selection=selection, modes=modes)


def verify_bundle(bundle, expected):
    import check_db_traffic
    import runner_evidence as evidence
    from run_tests import selected_files

    reports = bundle["reports"]
    if not evidence.same(bundle, dict(expected, reports=reports)) or set(reports) != set(expected["modes"]):
        raise ValueError("任务报告来源或执行范围不符")
    for mode, entry in reports.items():
        report = entry.copy()
        if not evidence.same(report.pop("task_identity"), expected["identity"]):
            raise ValueError("分项报告与本轮任务身份不符")
        if (report["parallel"] != 4 or report["mode"] != mode or report["commit"] != expected["identity"]["candidate_sha"]
                or report["status"] != "pass" or report["worktree"] != "clean" or report["optional_inputs"]
                or (mode == "affected" and report["base"] != expected["identity"]["base_sha"])
                or (mode == "accept" and report["selection"] is not None)):
            raise ValueError("报告与任务计划不符")
        if mode == "db-traffic":
            evidence.verify_mysql(report)
            check_db_traffic.verify_source_tests(report)
            evidence.verify_traffic(report, smoke=True)
        else:
            evidence.verify(report, selected_files)


def execute(expected, path):
    from runner_evidence import unique_fields

    reports = {}
    with tempfile.TemporaryDirectory() as folder:
        for mode in expected["modes"]:
            report = Path(folder) / f"{mode}.json"
            args = ["--smoke", "--baseline", "HEAD"] if mode == "db-traffic" else ["--formal"]
            if mode == "affected":
                args.extend(["--base", expected["identity"]["base_sha"]])
            subprocess.run([sys.executable, "-B", str(Path(__file__).with_name("run_tests.py")), mode,
                            "--parallel", "4", "--report", str(report), *args], check=True)
            raw = json.loads(report.read_bytes(), object_pairs_hook=unique_fields)
            reports[mode] = dict(task_identity=expected["identity"], **raw)
    bundle = dict(expected, reports=reports)
    verify_bundle(bundle, expected)
    with path.open("x") as out:
        json.dump(bundle, out)


def main():
    from runner_evidence import unique_fields

    identity = current_identity()
    if os.environ["GITHUB_JOB"] == "delivery":
        expected = dict(identity=asdict(identity), modes=["delivery"])
    elif os.environ["GITHUB_JOB"] == "regression":
        expected = plan(identity)
    else:
        raise ValueError
    action, *args = sys.argv[1:]
    if action == "plan":
        print(json.dumps(expected))
        return
    path, = map(Path, args)
    if action == "run":
        execute(expected, path)
    elif action == "verify":
        verify_bundle(json.loads(path.read_bytes(), object_pairs_hook=unique_fields), expected)
    else:
        raise ValueError


if __name__ == "__main__":
    from runner_evidence import Rejected
    try:
        main()
    except READ_ERRORS + (AttributeError, ArithmeticError, Rejected):
        sys.exit("无法核实任务候选、选测范围或报告")
