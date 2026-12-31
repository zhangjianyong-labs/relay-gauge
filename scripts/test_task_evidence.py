"""任务、组合与合入后证据；只用合成的 GitHub 响应和独立轮次记录。"""

from dataclasses import asdict, replace
import subprocess
from unittest.mock import patch

from gh_fixture import GitHubFixture
from task_evidence import Identity, read_attempt, verify_attempt


HEAD, BASE, MERGE = "a" * 40, "b" * 40, "c" * 40
PR = Identity(repository="example/project", pr=42, head_ref="task/42", base_ref="main",
              head_sha=HEAD, base_sha=BASE, candidate_sha=MERGE, kind="task", event="pull_request",
              workflow=".github/workflows/task.yml", run_id=101, run_attempt=2)
REQUIRED = ("Security", "Delivery")


class EvidenceTests(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.binding = asdict(PR)
        repo = dict(full_name="example/project", id=7)
        self.run = dict(repository=repo, head_repository=repo, event="pull_request",
                        path=".github/workflows/task.yml", id=101, run_attempt=2,
                        head_branch="task/42", head_sha=HEAD, status="completed", conclusion="success",
                        pull_requests=[dict(number=42, head=dict(ref="task/42", sha=HEAD, repo=dict(id=7)),
                                            base=dict(ref="main", sha=BASE, repo=dict(id=7)))])
        self.jobs = [dict(name=name, id=index, head_sha=HEAD, head_branch="task/42", run_id=101,
                          run_attempt=2, status="completed", conclusion="success")
                     for index, name in enumerate(("Security", "Delivery"), 1)]

    def check(self, expected=PR, required=REQUIRED):
        return verify_attempt(expected, required, binding=self.binding, run=self.run, jobs=self.jobs)

    def test_pr_run_on_head_requires_independent_merge_binding(self):
        evidence = self.check()
        self.assertEqual((evidence.state, evidence.identity), ("passed", PR))
        self.binding["candidate_sha"] = "d" * 40
        self.assertEqual(self.check().state, "unverified")
        del self.binding["candidate_sha"]
        self.assertEqual(self.check().state, "unverified")

    def test_neither_rest_sha_can_supply_a_missing_binding_field(self):
        for commit in (HEAD, MERGE):
            self.run["head_sha"] = commit
            for job in self.jobs:
                job["head_sha"] = commit
            for field in asdict(PR):
                with self.subTest(commit=commit, field=field):
                    self.binding = asdict(PR)
                    del self.binding[field]
                    self.assertEqual(self.check().state, "unverified")
        for commit in (HEAD, BASE):
            self.run["head_sha"] = HEAD
            for job in self.jobs:
                job["head_sha"] = HEAD
            invalid = replace(PR, candidate_sha=commit)
            self.binding = asdict(invalid)
            self.assertEqual(self.check(invalid).state, "unverified")

    def test_conflicting_repository_details_cannot_corroborate_a_pr(self):
        pr = self.run["pull_requests"][0]
        for side in ("head", "base"):
            for repo in (None, dict(id=8), dict(id=True), dict(full_name="fork/project")):
                with self.subTest(side=side, repo=repo):
                    with patch.dict(pr[side], repo=repo):
                        self.assertEqual(self.check().state, "unverified")
        self.run["head_repository"] = dict(full_name=PR.repository, id=8)
        self.assertEqual(self.check().state, "unverified")

    def test_identity_is_exact_and_well_formed_on_both_sides(self):
        for field, value in dict(repository="other/project", pr=43, head_ref="task/43", base_ref="reg",
                                 head_sha=BASE, base_sha=HEAD, candidate_sha=HEAD, kind="integration",
                                 event="merge_group", workflow=".github/workflows/other.yml",
                                 run_id=102, run_attempt=3).items():
            with self.subTest(field=field):
                self.assertEqual(self.check(replace(PR, **{field: value})).state, "unverified")
        for field, value in dict(repository="../project", pr=True, head_sha="abc", base_sha=None,
                                 candidate_sha="0" * 40, workflow="task.yml", run_id=0, run_attempt=2.0).items():
            with self.subTest(field=field):
                invalid = replace(PR, **{field: value})
                self.binding = asdict(invalid)
                self.assertEqual(self.check(invalid).state, "unverified")

    def test_complete_success_requires_unique_names_ids_and_one_round(self):
        first, second = self.jobs
        for required in ((), ("Security", "Security"), (" ",), "Security", None):
            with self.subTest(required=required):
                self.assertEqual(self.check(required=required).state, "unverified")
        for jobs in ([], [first], [first, second, dict(first, id=3)], [first, dict(second, id=1)],
                     [first, dict(second, url="https://api.github.com/repos/other/project/actions/jobs/2")],
                     [first, dict(second, url="https://api.github.com/repos/example/project/actions/jobs/3")],
                     [first, dict(second, run_id=102)], [first, dict(second, run_attempt=1)],
                     [first, dict(second, run_attempt=2.0)], [first, dict(second, head_sha=MERGE)],
                     [first, dict(second, head_branch="main")], [first, None], None):
            with self.subTest(jobs=jobs):
                self.jobs = jobs
                self.assertEqual(self.check().state, "unverified")

    def test_later_success_never_relabels_prior_run_or_required_job(self):
        history = []
        failures = ("failure", "cancelled", "timed_out", "skipped")
        for item in (self.run, self.jobs[1]):
            for result in failures:
                item["conclusion"] = result
                history.append(self.check())
            item["conclusion"] = "success"
        self.run["run_attempt"] = self.binding["run_attempt"] = 3
        for job in self.jobs:
            job["run_attempt"] = 3
        self.assertEqual(self.check(replace(PR, run_attempt=3)).state, "passed")
        self.assertEqual([e.state for e in history], ["blocked"] * 8)
        self.assertEqual([e.run_state for e in history[:4]], list(failures))
        self.assertEqual([dict(e.job_states)["Delivery"] for e in history[4:]], list(failures))
        self.assertTrue(all(e.identity == PR for e in history))

    def test_known_optional_skip_is_not_an_unknown_job(self):
        notice = dict(self.jobs[0], id=3, name="Notify", conclusion="skipped")
        self.jobs.append(notice)
        self.assertEqual(self.check().state, "passed")
        for change in (dict(conclusion="unknown"), dict(status=None), dict(name=" Security ")):
            with self.subTest(change=change), patch.dict(notice, change):
                self.assertEqual(self.check().state, "unverified")

    def test_unverifiable_or_unfinished_outcomes_are_not_success(self):
        for item in (self.run, self.jobs[0]):
            for status, conclusion, state in (("completed", None, "unverified"),
                                              ("completed", "novel", "unverified"),
                                              ("queued", "success", "unverified"),
                                              ("in_progress", None, "blocked"),
                                              ("waiting", None, "blocked")):
                with self.subTest(status=status, conclusion=conclusion):
                    item.update(status=status, conclusion=conclusion)
                    self.assertEqual(self.check().state, state)
            item.update(status="completed", conclusion="success")
        self.run["conclusion"] = "cancelled"
        self.jobs = []
        self.assertEqual(self.check().run_state, "cancelled")

    def test_attempt_and_pr_metadata_must_corroborate_the_binding(self):
        original = self.run
        pr = original["pull_requests"][0]
        for field, value in (("id", 102), ("run_attempt", 1), ("run_attempt", 2.0),
                             ("event", "pull_request_target"), ("path", "other.yml"),
                             ("repository", None), ("head_repository", dict(full_name="fork/project")),
                             ("pull_requests", []), ("pull_requests", [pr, pr]),
                             ("pull_requests", [dict(pr, number=43)]),
                             ("pull_requests", [dict(pr, base=dict(ref="reg", sha=BASE))]),
                             ("pull_requests", [dict(pr, base=dict(ref="main", sha=MERGE))]),
                             ("pull_requests", [dict(pr, head=dict(ref="task/42", sha=MERGE))])):
            with self.subTest(field=field):
                self.run = dict(original, **{field: value})
                self.assertEqual(self.check().state, "unverified")
        self.run = None
        self.assertEqual(self.check().state, "unverified")

    def test_domain_event_and_branch_are_not_interchangeable(self):
        def check(identity, branch, commit):
            self.binding = asdict(identity)
            self.run.update(head_branch=branch, head_sha=commit, event=identity.event)
            if identity.event == "pull_request":
                self.run["pull_requests"] = [dict(number=42, head=dict(ref=identity.head_ref, sha=HEAD),
                                                   base=dict(ref=identity.base_ref, sha=BASE))]
            else:
                self.run["pull_requests"] = []
            for job in self.jobs:
                job.update(head_branch=branch, head_sha=commit)
            return self.check(identity).state

        integration = replace(PR, kind="integration", head_ref="integration/demo", base_ref="reg")
        queue = replace(PR, event="merge_group")
        main = replace(PR, kind="main", event="push")
        queue_ref = "gh-readonly-queue/main/pr-42-demo"
        for identity, branch, commit in ((PR, PR.head_ref, MERGE), (integration, integration.head_ref, HEAD),
                                         (queue, queue_ref, MERGE), (main, "main", MERGE),
                                         (replace(integration, event="push"), "reg", MERGE)):
            with self.subTest(identity=identity):
                self.assertEqual(check(identity, branch, commit), "passed")
                if identity != PR:
                    self.assertEqual(self.check(PR).state, "unverified")
        for identity, branch, commit in ((replace(PR, kind="integration"), PR.head_ref, HEAD),
                                         (replace(PR, event="pull_request_target"), PR.head_ref, HEAD),
                                         (replace(PR, base_ref="reg"), PR.head_ref, HEAD),
                                         (replace(PR, head_ref="reg"), "reg", HEAD),
                                         (replace(integration, kind="task"), integration.head_ref, HEAD),
                                         (replace(main, kind="task"), "main", MERGE),
                                         (main, "reg", MERGE), (main, "main", HEAD),
                                         (queue, queue_ref, HEAD), (queue, "task/42", MERGE),
                                         (queue, "gh-readonly-queue/main/", MERGE),
                                         (queue, "gh-readonly-queue/main/pr-9-demo", MERGE),
                                         (queue, "gh-readonly-queue/reg/pr-42-demo", MERGE),
                                         (PR, PR.head_ref, "d" * 40)):
            with self.subTest(identity=identity):
                self.assertEqual(check(identity, branch, commit), "unverified")

    def test_reader_uses_attempt_specific_pages_and_an_independent_record(self):
        root = "repos/example/project/actions/runs/101/attempts/2"
        data = {(root,): self.run, (root + "/jobs?per_page=100", "--paginate", "--slurp"):
                [dict(total_count=2, jobs=[job]) for job in self.jobs]}
        records = {("example/project", 101, 2): self.binding}

        def read(expected=PR):
            return read_attempt(expected, REQUIRED, get=lambda *args: data[args],
                                load_binding=lambda *args: records.get(args))

        self.assertEqual(read().state, "passed")
        self.assertEqual(read(replace(PR, candidate_sha="d" * 40)).state, "unverified")
        self.binding["run_attempt"] = 1
        self.assertEqual(read().state, "unverified")
        self.binding["run_attempt"] = 2
        data[root + "/jobs?per_page=100", "--paginate", "--slurp"].pop()
        self.assertEqual(read().state, "unverified")
        records.clear()
        self.assertEqual(read().state, "unverified")

    def test_default_gh_reader_checks_attempt_pages_before_passing(self):
        endpoint = "repos/example/project/actions/runs/101/attempts/2"
        jobs = endpoint + "/jobs?per_page=100"
        first, second = self.jobs
        for page, state in ((dict(total_count=2, jobs=[second]), "passed"),
                            (dict(total_count=2, jobs=[first]), "unverified"),
                            (dict(total_count=2, jobs=[dict(second, run_attempt=1)]), "unverified"),
                            (dict(total_count=3, jobs=[second]), "unverified"),
                            ("truncated", "unverified")):
            data = {endpoint: self.run, jobs: [dict(total_count=2, jobs=[first]), page]}
            with self.subTest(page=page), patch.dict("os.environ", self.prepare_gh(data), clear=True):
                evidence = read_attempt(PR, REQUIRED, load_binding=lambda *args: self.binding)
                self.assertEqual(evidence.state, state)
                self.assertEqual(self.requests(), ["GET " + endpoint, "GET " + jobs, "GET " + jobs + "&page=2"])

    def test_cli_failure_loading_binding_is_unverified(self):
        def load(*args):
            raise subprocess.CalledProcessError(1, "gh", stderr=b"private diagnostic")

        result = read_attempt(PR, REQUIRED, load_binding=load, get=lambda path: self.run)
        self.assertEqual((result.state, result.identity), ("unverified", None))

    def test_reader_keeps_known_failure_when_job_lookup_fails_without_leaking_errors(self):
        self.run.update(conclusion="failure")

        def fail(*args):
            raise RuntimeError("private diagnostic")

        def fetch(path, *options):
            return fail() if options else self.run

        for get, source in ((fetch, lambda *args: self.binding), (fail, lambda *args: self.binding),
                            (fetch, fail)):
            with self.subTest():
                result = read_attempt(PR, REQUIRED, get=get, load_binding=source)
                self.assertEqual(result.state, "unverified")
                self.assertNotIn("private diagnostic", repr(result))
                if get is fetch and source is not fail:
                    self.assertEqual(result.run_state, "failure")

    def test_partial_attempt_keeps_failed_job_and_missing_binding_cannot_claim_candidate(self):
        self.jobs = [dict(self.jobs[0], conclusion="timed_out")]
        self.run.update(conclusion="failure")
        partial = self.check()
        self.assertEqual(partial.state, "unverified")
        self.assertEqual(dict(partial.job_states), {"Security": "timed_out", "Delivery": "missing"})
        self.binding = None
        unbound = self.check()
        self.assertEqual((unbound.state, unbound.identity, unbound.run_state),
                         ("unverified", None, "failure"))
