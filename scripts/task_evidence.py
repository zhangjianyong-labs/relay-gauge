"""只核验一个指定轮次。候选身份记录须来自独立可信来源，不能由查询条件补全。"""

from dataclasses import dataclass
import re
from subprocess import SubprocessError
from typing import Optional

from delivery_check import attempt_path, pages, positive, sha, verified_outcome
from issue_check import VerificationError, read_api

READ_ERRORS = (VerificationError, OSError, SubprocessError, ValueError, RuntimeError, LookupError, TypeError)


@dataclass(frozen=True)
class Identity:
    repository: str
    pr: int
    head_ref: str
    base_ref: str
    head_sha: str
    base_sha: str
    candidate_sha: str
    kind: str
    event: str
    workflow: str
    run_id: int
    run_attempt: int

    def _source_valid(self):
        if not isinstance(self.head_ref, str) or not re.fullmatch(r"[\w.-]+/[\w.-]+", self.head_ref):
            return False
        if ".." in self.head_ref or self.head_ref.endswith((".", ".lock")) or "/." in self.head_ref:
            return False
        if self.kind == "integration":
            return (self.head_ref.startswith("integration/") and self.base_ref == "reg"
                    and self.event in ("pull_request", "push"))
        if not self.head_ref.startswith("task/") or self.base_ref != "main":
            return False
        return ((self.kind == "task" and self.event in ("pull_request", "merge_group"))
                or (self.kind == "main" and self.event == "push"))

    def valid(self):
        return (self._source_valid() and all(positive(n) for n in (self.pr, self.run_id, self.run_attempt))
                and all(sha(value) and value != "0" * 40
                        for value in (self.head_sha, self.base_sha, self.candidate_sha))
                and (self.event == "push" or self.candidate_sha not in (self.head_sha, self.base_sha))
                and isinstance(self.repository, str)
                and re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", self.repository) is not None
                and isinstance(self.workflow, str)
                and re.fullmatch(r"\.github/workflows/[\w.-]+\.ya?ml", self.workflow) is not None)


@dataclass(frozen=True)
class Evidence:
    state: str
    identity: Optional[Identity]
    run_state: str = "unknown"
    job_states: tuple[tuple[str, str], ...] = ()


def matches_side(side, ref, commit, repository):
    if not isinstance(side, dict) or side.get("ref") != ref or side.get("sha") != commit:
        return False
    # Actions 的简版 PR 仓库对象通常只有 id、url 和 name，没有 full_name。
    if "repo" not in side:
        return True
    repo = side["repo"]
    return (isinstance(repo, dict) and ("id" in repo or "full_name" in repo)
            and ("id" not in repo or (positive(repo["id"]) and repo["id"] == repository.get("id")))
            and ("full_name" not in repo or repo["full_name"] == repository["full_name"]))


def matches_repositories(run, repository):
    for key in ("repository", "head_repository"):
        repo = run.get(key)
        if not isinstance(repo, dict) or repo.get("full_name") != repository:
            return False
        if "id" in repo and (not positive(repo["id"]) or repo["id"] != run["repository"].get("id")):
            return False
    return True


def _matches_run(identity, run):
    if (not isinstance(run, dict) or not positive(run.get("id")) or run["id"] != identity.run_id
            or not positive(run.get("run_attempt")) or run["run_attempt"] != identity.run_attempt
            or run.get("path") != identity.workflow or run.get("event") != identity.event):
        return False
    if not matches_repositories(run, identity.repository):
        return False
    branch = run.get("head_branch")
    if identity.event == "push":
        return branch == identity.base_ref and run.get("head_sha") == identity.candidate_sha
    if identity.event == "merge_group":
        return (isinstance(branch, str)
                and re.fullmatch(rf"gh-readonly-queue/main/pr-{identity.pr}(?:-[\w-]+)?", branch) is not None
                and run.get("head_sha") == identity.candidate_sha)
    pulls = run.get("pull_requests")
    if not isinstance(pulls, list) or len(pulls) != 1:
        return False
    pr = pulls[0]
    if not isinstance(pr, dict) or not positive(pr.get("number")) or pr["number"] != identity.pr:
        return False
    # REST 可以报告任务 head，而 GITHUB_SHA 是合成提交；两者均不能代替独立绑定。
    return (matches_side(pr.get("head"), identity.head_ref, identity.head_sha, run["head_repository"])
            and matches_side(pr.get("base"), identity.base_ref, identity.base_sha, run["repository"])
            and branch == identity.head_ref
            and run.get("head_sha") in (identity.head_sha, identity.candidate_sha))


def _required_jobs(identity, required, run, jobs):
    if (not isinstance(required, (list, tuple, set, frozenset)) or not required
            or any(not isinstance(name, str) or not name or name != name.strip() for name in required)
            or len(set(required)) != len(required) or not isinstance(jobs, list)):
        return None
    found = {}
    seen = set()
    for job in jobs:
        if (not isinstance(job, dict) or not positive(job.get("id")) or job["id"] in seen
                or ("url" in job and job["url"] != f"https://api.github.com/repos/{identity.repository}/actions/jobs/{job['id']}")
                or not positive(job.get("run_id")) or job["run_id"] != identity.run_id
                or not positive(job.get("run_attempt")) or job["run_attempt"] != identity.run_attempt
                or job.get("head_sha") != run.get("head_sha")
                or job.get("head_branch") != run.get("head_branch")):
            return None
        seen.add(job["id"])
        name = job.get("name")
        if not isinstance(name, str) or not name or name != name.strip():
            return None
        if name in required:
            if name in found:
                return None
            found[name] = job
        elif _state(job) == "unknown":
            return None
    return {name: found.get(name) for name in sorted(required)}


def _state(item):
    if item is None:
        return "missing"
    try:
        return verified_outcome(item, "CI")
    except VerificationError:
        return "unknown"


def verify_attempt(expected, required, *, binding, run, jobs):
    """核验可信身份记录、Actions 轮次及完整 jobs。required 由调用者的可信策略指定。"""
    if not isinstance(expected, Identity) or not expected.valid() or not _matches_run(expected, run):
        return Evidence("unverified", None)
    run_state = _state(run)
    try:
        actual = Identity(**binding)
    except TypeError:
        actual = None
    if not actual or not actual.valid() or actual != expected:
        # 保留已观测的运行状态，但不能把它归属到未经证实的候选。
        return Evidence("unverified", None, run_state)
    selected = _required_jobs(actual, required, run, jobs)
    if not selected:
        return Evidence("unverified", actual, run_state)
    job_states = tuple((name, _state(job)) for name, job in selected.items())
    outcomes = {run_state, *dict(job_states).values()}
    if outcomes & {"unknown", "missing"}:
        state = "unverified"
    elif outcomes == {"success"}:
        state = "passed"
    else:
        state = "blocked"
    return Evidence(state, actual, run_state, job_states)


def read_attempt(expected, required, *, load_binding, get=read_api):
    """读取指定历史轮次，不推断最新轮次。

    load_binding(repository, run_id, run_attempt) 只返回已验证来源的独立身份记录。
    不接受从 PR 当前值拼出的身份，也不把未信任代码自报的 JSON 当作可信记录。
    """
    if not isinstance(expected, Identity) or not expected.valid():
        return Evidence("unverified", None)
    path = attempt_path(expected.run_id, expected.run_attempt)
    endpoint = f"repos/{expected.repository}/{path}"
    try:
        run = get(endpoint)
    except READ_ERRORS:
        return Evidence("unverified", None)
    if not _matches_run(expected, run):
        return Evidence("unverified", None)
    binding = None
    try:
        binding = load_binding(expected.repository, expected.run_id, expected.run_attempt)
        jobs = pages(f"{endpoint}/jobs?per_page=100", "jobs", get)
    except READ_ERRORS:
        jobs = None  # 轮次结论仍可保留；缺少完整任务列表绝不放行。
    return verify_attempt(expected, required, binding=binding, run=run, jobs=jobs)
