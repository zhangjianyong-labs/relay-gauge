"""用合成 Git 对象和只读 GitHub 响应验证集成 PR，不请求实际仓库。"""

import json
import os
import re
import shutil
import sys
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import integration_ci as ci
import test_manifest


def body(manifest):
    return "组合回归\n```integration\n" + json.dumps(manifest) + "\n```"


class ManifestTests(unittest.TestCase):
    def test_unique_manifest_pins_purpose_baseline_and_independent_rounds(self):
        task = dict(pr=11, head="b" * 40, run_id=101, run_attempt=1)
        batch = dict(main="a" * 40, purpose="兼容性", tasks=[task])
        self.assertEqual(ci.parse_manifest(body(batch)), batch)
        for value in (body(batch) * 2, "无清单", body(dict(batch, purpose=" ")),
                      body(dict(batch, main="abc")), body(dict(batch, tasks=[])),
                      body(dict(batch, tasks=[task, task])),
                      body(dict(batch, bootstrap="yes")),
                      body(batch).replace('"pr":', '"pr": 12, "pr":'),
                      body(dict(batch, tasks=[dict(task, run_attempt=True)]))):
            with self.subTest(value=value), self.assertRaises(ValueError):
                ci.parse_manifest(value)


class GitFixture(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        env = dict(HOME=folder.name, PATH=os.defpath, GIT_CONFIG_NOSYSTEM="1",
                   GIT_AUTHOR_NAME="Test", GIT_AUTHOR_EMAIL="test@example.com",
                   GIT_COMMITTER_NAME="Test", GIT_COMMITTER_EMAIL="test@example.com")
        isolated = patch.dict(os.environ, env, clear=True)
        isolated.start()
        self.addCleanup(isolated.stop)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(folder.name)
        self.git("init", "-q")
        self.base = self.make("base", [])
        self.a = self.make("a", [self.base])
        self.b = self.make("b", [self.base])
        self.head = self.make("ab", [self.a, self.b])
        self.candidate = self.make("ab", [self.base, self.head])
        self.tasks = [dict(pr=11, head=self.a, run_id=101, run_attempt=1),
                      dict(pr=12, head=self.b, run_id=102, run_attempt=1)]

    def git(self, *args, data=""):
        return subprocess.check_output(["git", *args], text=True, input=data).strip()

    def make(self, files, parents):
        self.git("read-tree", "--empty")
        for path in (".github/workflows/task-ci.yml", "scripts/task_ci.py", "a", "b", "extra"):
            if "/" in path or (path in files and files != "base"):
                blob = self.git("hash-object", "-w", "--stdin", data=path)
                self.git("update-index", "--add", "--cacheinfo", f"100644,{blob},{path}")
        tree = self.git("write-tree")
        return self.git("commit-tree", tree, "-m", files, *(x for p in parents for x in ("-p", p)))


class CombinationTests(GitFixture):
    def test_only_exact_merge_chain_and_recomputed_combination_tree_are_accepted(self):
        ci.verify_history(self.base, self.base, self.head, self.candidate, self.tasks)
        wrong_tree = self.make("a", [self.a, self.b])
        undeclared = self.make("base", [self.a])
        extra_history = self.make("ab", [undeclared, self.b])
        for head, candidate, tasks in (
            (wrong_tree, self.make("a", [self.base, wrong_tree]), self.tasks),
            (extra_history, self.make("ab", [self.base, extra_history]), self.tasks),
            (self.head, self.make("abextra", [self.base, self.head]), self.tasks),
            (self.head, self.make("ab", [self.b, self.head]), self.tasks),
            (self.head, self.candidate, self.tasks[:1]),
            (self.head, self.candidate, self.tasks[::-1]),
        ):
            with self.subTest(head=head, candidate=candidate), self.assertRaises(ValueError):
                ci.verify_history(self.base, self.base, head, candidate, tasks)

    def test_reg_can_keep_legacy_history_when_candidate_is_its_exact_merge(self):
        reg = self.make("reg-only extra", [self.base])
        tree = self.git("merge-tree", "--write-tree", reg, self.head)
        candidate = self.git("commit-tree", tree, "-m", "merge", "-p", reg, "-p", self.head)

        ci.verify_history(self.base, reg, self.head, candidate, self.tasks)

    def test_candidate_cannot_drop_legacy_reg_history(self):
        reg = self.make("reg-only extra", [self.base])
        candidate = self.git("commit-tree", self.git("rev-parse", self.head + "^{tree}"),
                            "-m", "merge", "-p", reg, "-p", self.head)

        with self.assertRaises(ValueError):
            ci.verify_history(self.base, reg, self.head, candidate, self.tasks)

    def make_tree(self, files):
        self.git("read-tree", "--empty")
        for path, content in files.items():
            blob = self.git("hash-object", "-w", "--stdin", data=content)
            self.git("update-index", "--add", "--cacheinfo", f"100644,{blob},{path}")
        return self.git("write-tree")

    def make_commit(self, message, files, *parents):
        tree = self.make_tree(files)
        return self.git("commit-tree", tree, "-m", message,
                        *(arg for parent in parents for arg in ("-p", parent)))

    def conflicting_history(self):
        base = self.make_commit("conflict base", {
            "conflict.txt": "base line\n", "modify-delete.txt": "base line\n",
            "clean.txt": "base line\n",
        })
        left = self.make_commit("left changes", {
            "conflict.txt": "left line\n", "modify-delete.txt": "left retained\n",
            "clean.txt": "base line\n", "left-only.txt": "left\n",
        }, base)
        right = self.make_commit("right changes", {
            "conflict.txt": "right line\n", "clean.txt": "right line\n",
        }, base)
        merge = subprocess.run(["git", "merge-tree", "--write-tree", "--name-only", "-z", left, right],
                               check=False, capture_output=True, text=True)
        self.assertEqual(merge.returncode, 1, merge.stderr)
        fields = merge.stdout.split("\0")
        provisional_tree = fields[0]
        conflict_paths = set(fields[1:fields.index("")])
        self.assertEqual(conflict_paths, {"conflict.txt", "modify-delete.txt"})
        return base, left, right, provisional_tree

    def test_conflicted_merge_accepts_explicit_content_and_modify_delete_resolution(self):
        base, left, right, _ = self.conflicting_history()
        head = self.make_commit("resolve merge conflicts", {
            "conflict.txt": "reviewed combined result\n",
            "clean.txt": "right line\n", "left-only.txt": "left\n",
        }, left, right)
        candidate_tree = self.git("merge-tree", "--write-tree", base, head)
        candidate = self.git("commit-tree", candidate_tree, "-m", "integration candidate",
                             "-p", base, "-p", head)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        ci.verify_history(base, base, head, candidate, tasks)

    def test_conflicted_merge_can_resolve_modify_delete_by_retaining_modified_file(self):
        base, left, right, _ = self.conflicting_history()
        head = self.make_commit("resolve by retaining modified file", {
            "conflict.txt": "reviewed combined result\n",
            "modify-delete.txt": "left retained\n", "clean.txt": "right line\n",
            "left-only.txt": "left\n",
        }, left, right)
        candidate_tree = self.git("merge-tree", "--write-tree", base, head)
        candidate = self.git("commit-tree", candidate_tree, "-m", "integration candidate",
                             "-p", base, "-p", head)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        ci.verify_history(base, base, head, candidate, tasks)

    def test_candidate_must_not_rely_on_resolving_reg_conflict_itself(self):
        base, left, right, _ = self.conflicting_history()
        head = self.make_commit("resolve task conflicts", {
            "conflict.txt": "task resolution\n", "clean.txt": "right line\n",
            "left-only.txt": "left\n",
        }, left, right)
        reg = self.make_commit("keep reg-only difference", {
            "conflict.txt": "reg version\n", "clean.txt": "base line\n",
            "modify-delete.txt": "base line\n", "reg-only.txt": "kept from reg\n",
        }, base)
        candidate = self.make_commit("resolve reg integration conflict", {
            "conflict.txt": "reviewed reg and task result\n",
            "clean.txt": "right line\n", "left-only.txt": "left\n",
            "reg-only.txt": "kept from reg\n",
        }, reg, head)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        with self.assertRaises(ValueError):
            ci.verify_history(base, reg, head, candidate, tasks)

    def test_integration_head_can_merge_reg_before_conflict_free_pr_candidate(self):
        base, left, right, _ = self.conflicting_history()
        chain = self.make_commit("resolve task conflicts", {
            "conflict.txt": "task resolution\n", "clean.txt": "right line\n",
            "left-only.txt": "left\n",
        }, left, right)
        reg = self.make_commit("reg keeps its separate history", {
            "conflict.txt": "reg version\n", "clean.txt": "base line\n",
            "modify-delete.txt": "base line\n", "reg-only.txt": "kept from reg\n",
        }, base)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        for parents in ((chain, reg), (reg, chain)):
            with self.subTest(parents=parents):
                head = self.make_commit("resolve reg conflict on integration head", {
                    "conflict.txt": "reviewed reg and task result\n",
                    "clean.txt": "right line\n", "left-only.txt": "left\n",
                    "reg-only.txt": "kept from reg\n",
                }, *parents)
                candidate_tree = self.git("merge-tree", "--write-tree", reg, head)
                candidate = self.git("commit-tree", candidate_tree, "-m", "integration candidate",
                                     "-p", reg, "-p", head)

                ci.verify_history(base, reg, head, candidate, tasks)

    def test_bootstrap_head_requires_the_exact_declared_task_and_current_reg_parents(self):
        base = self.make_commit("bootstrap base", {"file": "base"})
        task = self.make_commit("bootstrap task", {"file": "task"}, base)
        reg = self.make_commit("bootstrap reg", {"file": "reg"}, base)
        merged = self.make_commit("bootstrap resolved integration", {"file": "resolved"}, task, reg)
        unrelated = self.make_commit("unrelated integration", {"file": "resolved"}, task, base)

        self.assertTrue(ci.bootstrap_head_matches(task, reg, task))
        self.assertTrue(ci.bootstrap_head_matches(merged, reg, task))
        self.assertFalse(ci.bootstrap_head_matches(merged, reg, unrelated))
        self.assertFalse(ci.bootstrap_head_matches(unrelated, reg, task))

    def test_partially_resolved_conflict_tree_is_rejected(self):
        base, left, right, provisional_tree = self.conflicting_history()
        unresolved = self.git("show", f"{provisional_tree}:conflict.txt")
        head = self.make_commit("only one conflict resolved", {
            "conflict.txt": unresolved,
            "modify-delete.txt": "resolved by deletion\n",
            "clean.txt": "right line\n", "left-only.txt": "left\n",
        }, left, right)
        candidate_tree = self.git("merge-tree", "--write-tree", base, head)
        candidate = self.git("commit-tree", candidate_tree, "-m", "integration candidate",
                             "-p", base, "-p", head)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        with self.assertRaises(ValueError):
            ci.verify_history(base, base, head, candidate, tasks)

    def test_conflict_resolution_cannot_change_unconflicted_paths(self):
        base, left, right, _ = self.conflicting_history()
        head = self.make_commit("resolution changes unrelated path", {
            "conflict.txt": "reviewed combined result\n",
            "clean.txt": "unauthorized changed result\n", "left-only.txt": "left\n",
        }, left, right)
        candidate_tree = self.git("merge-tree", "--write-tree", base, head)
        candidate = self.git("commit-tree", candidate_tree, "-m", "integration candidate",
                             "-p", base, "-p", head)
        tasks = [dict(pr=11, head=left, run_id=101, run_attempt=1),
                 dict(pr=12, head=right, run_id=102, run_attempt=1)]

        with self.assertRaises(ValueError):
            ci.verify_history(base, base, head, candidate, tasks)

    def prepare(self):
        repo = dict(full_name="example/project")
        self.api = {}
        self.bindings = {}
        self.policy = SimpleNamespace(WORKFLOW=".github/workflows/task-ci.yml",
                                      REQUIRED_JOBS=("Identity", "Tests"),
                                      binding_from_jobs=lambda jobs: self.bindings[jobs[0]["run_id"]])

        def pull(number, branch, head, base, merge):
            return dict(number=number, state="open", merged=False, mergeable=True, draft=False,
                        head=dict(ref=branch, sha=head, repo=repo), base=dict(ref=base, sha=self.base, repo=repo),
                        merge_commit_sha=merge)

        for branch in ("main", "reg"):
            self.api["branches/" + branch] = dict(name=branch, commit=dict(sha=self.base))
        pr = pull(99, "integration/combined", self.head, "reg", self.candidate)
        pr["body"] = body(dict(main=self.base, purpose="联调", tasks=self.tasks))
        self.event = dict(repository=repo, number=99, pull_request=deepcopy(pr))
        self.api["pulls/99"] = pr
        for task in self.tasks:
            number, head, run = task["pr"], task["head"], task["run_id"]
            branch, merge = f"task/{number}", str(number)[-1] * 40
            self.api[f"pulls/{number}"] = item = pull(number, branch, head, "main", merge)
            self.bindings[run] = dict(repository=repo["full_name"], pr=number, head_ref=branch, base_ref="main",
                                      head_sha=head, base_sha=self.base, candidate_sha=merge, kind="task",
                                      event="pull_request", workflow=self.policy.WORKFLOW, run_id=run, run_attempt=1)
            path = f"actions/runs/{run}"
            common = dict(head_branch=branch, head_sha=head, status="completed", conclusion="success", run_attempt=1)
            self.api[path] = dict(common, id=run, event="pull_request", path=self.policy.WORKFLOW,
                                  repository=repo, head_repository=repo, pull_requests=[deepcopy(item)])
            jobs = [dict(common, id=run * 10 + i, run_id=run, name=name)
                    for i, name in enumerate(("Identity", "Tests"))]
            self.api[path + "/attempts/1/jobs?per_page=100"] = [dict(total_count=2, jobs=jobs)]
        self.git("update-ref", "HEAD", self.candidate)

    def check(self):
        def get(path, *options):
            self.assertTrue(path.startswith("repos/example/project/"))
            return self.api[path.removeprefix("repos/example/project/")]

        return ci.verify(self.event, self.candidate, repository="example/project", get=get, policy=self.policy)

    def test_sync_requires_premerge_when_main_does_not_contain_reg(self):
        # 即使候选是 reg 和 main 的精确合并，也不能让分支头缺少 reg。
        with self.assertRaises(ValueError):
            ci.verify_history(self.b, self.a, self.b, self.head, [], sync=True)

    def test_sync_head_can_premerge_main_into_current_reg(self):
        candidate = self.make("ab", [self.a, self.head])
        ci.verify_history(self.b, self.a, self.head, candidate, [], sync=True)

    def prepare_sync(self):
        os.environ["RELAYGAUGE_POLICY_SOURCE"] = "main"
        self.head = self.b
        self.candidate = self.make("b", [self.base, self.b])
        self.tasks = []
        self.prepare()
        self.api["branches/main"]["commit"]["sha"] = self.b
        self.sync = dict(sync=True, main=self.b, purpose="同步主线")
        self.api["pulls/99"]["body"] = self.event["pull_request"]["body"] = body(self.sync)

    def test_sync_pr_returns_current_main_without_task_evidence(self):
        self.prepare_sync()
        self.assertEqual(self.check(), self.b)

    def test_sync_requires_explicit_policy_source(self):
        self.prepare_sync()
        del os.environ["RELAYGAUGE_POLICY_SOURCE"]
        with self.assertRaises(ValueError):
            self.check()

    def test_sync_cannot_use_candidate_bootstrap_policy(self):
        self.prepare_sync()
        with patch.dict(os.environ, RELAYGAUGE_POLICY_SOURCE="candidate-bootstrap"), self.assertRaises(ValueError):
            self.check()

    def test_sync_rechecks_branch_tips_pr_and_candidate(self):
        self.prepare_sync()
        pr = self.api["pulls/99"]
        for target, changes in (
            (self.api["branches/main"]["commit"], dict(sha=self.candidate)),
            (self.api["branches/reg"]["commit"], dict(sha=self.a)),
            (pr, dict(state="closed")),
            (pr, dict(body=body(dict(self.sync, purpose="已更改")))),
            (pr["head"], dict(sha=self.a)),
            (pr["base"], dict(sha=self.a)),
            (pr, dict(merge_commit_sha=self.a)),
            (self.event["pull_request"], dict(merge_commit_sha=self.a)),
        ):
            with self.subTest(changes=changes), patch.dict(target, changes), self.assertRaises(ValueError):
                self.check()
        self.git("update-ref", "HEAD", self.a)
        with self.assertRaises(ValueError):
            self.check()

    def test_sync_rejects_modified_trees_and_undeclared_history(self):
        reg, main = self.a, self.b
        extra = self.make("ab", [reg, main, self.base])
        for head, files in (
            (self.make("ab", [main, reg]), "ab"),
            (extra, "ab"),
            (self.make("ab", [self.head]), "ab"),
            (self.make("ab", [self.base, main]), "ab"),
            (self.make("b", [reg, main]), "b"),
            (self.make("abextra", [reg, main]), "abextra"),
        ):
            with self.subTest(head=head), self.assertRaises(ValueError):
                ci.verify_history(main, reg, head, self.make(files, [reg, head]), [], sync=True)
        head = self.head
        for candidate in (self.make("b", [reg, head]), self.make("ab", [head, reg]),
                          self.make("ab", [reg, head, self.base])):
            with self.subTest(candidate=candidate), self.assertRaises(ValueError):
                ci.verify_history(main, reg, head, candidate, [], sync=True)

    def test_sync_rejects_manual_resolution_even_with_a_clean_pr_candidate(self):
        _, reg, main, _ = self.conflicting_history()
        files = {"conflict.txt": "resolved\n", "clean.txt": "right line\n", "left-only.txt": "left\n"}
        head = self.make_commit("resolved", files, reg, main)
        candidate = self.make_commit("candidate", files, reg, head)
        with self.assertRaises(ValueError):
            ci.verify_history(main, reg, head, candidate, [], sync=True)

    def test_sync_requires_missing_main_and_no_tasks(self):
        with self.assertRaises(ValueError):
            ci.verify_history(self.b, self.base, self.b, self.make("b", [self.base, self.b]), self.tasks, sync=True)
        with self.assertRaises(ValueError):
            head = self.make("a", [self.a, self.base])
            ci.verify_history(self.base, self.a, head, self.make("a", [self.a, head]), [], sync=True)
        with self.assertRaises(ValueError):
            ci.verify_history(self.b, self.a, self.b, self.head, [])

    def test_sync_rejects_duplicate_manifest_with_alternate_fences(self):
        self.prepare_sync()
        for fence in ("~~~", "  ~~~", "   ```", "````", "  ````` ", " ~~~~\t"):
            duplicate = f"{fence}integration\n{json.dumps(self.sync)}\n{fence}"
            with self.subTest(fence=fence), self.assertRaises(ValueError):
                text = body(self.sync) + "\n" + duplicate
                self.api["pulls/99"]["body"] = self.event["pull_request"]["body"] = text
                self.check()

    def test_sync_pr_requires_exclusive_manifest_and_integration_branch(self):
        self.prepare_sync()
        pr = self.api["pulls/99"]
        event = self.event["pull_request"]
        for changes in (dict(sync=1), dict(sync=False), dict(sync="true"), dict(purpose=" "),
                        dict(main=self.b[:8]), dict(tasks=[]), dict(bootstrap=False), dict(bootstrap=True)):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                pr["body"] = event["body"] = body(dict(self.sync, **changes))
                self.check()
        pr["body"] = event["body"] = body(self.sync)
        pr["head"]["ref"] = event["head"]["ref"] = "task/11"
        with self.assertRaises(ValueError):
            self.check()

    def test_reg_behind_main_is_rejected(self):
        with self.assertRaises(ValueError):
            ci.verify_history(self.a, self.base, self.head, self.candidate, [dict(head=self.head)])

    def test_task_workflow_and_identity_producer_must_match_main(self):
        for path in (".github/workflows/task-ci.yml", "scripts/task_ci.py"):
            with self.subTest(path=path):
                self.git("read-tree", self.tasks[1]["head"])
                blob = self.git("hash-object", "-w", "--stdin", data="changed policy")
                self.git("update-index", "--cacheinfo", f"100644,{blob},{path}")
                changed = self.git("commit-tree", self.git("write-tree"), "-m", "changed", "-p", self.base)
                self.tasks[1]["head"] = changed
                tree = self.git("merge-tree", "--write-tree", self.a, changed)
                self.head = self.git("commit-tree", tree, "-m", "combine", "-p", self.a, "-p", changed)
                self.candidate = self.git("commit-tree", tree, "-m", "merge", "-p", self.base, "-p", self.head)
                self.prepare()
                with self.assertRaises(ValueError):
                    self.check()
                self.tasks[1]["head"] = self.b

    def test_combination_requires_current_task_pr_and_complete_success_for_every_member(self):
        self.prepare()
        self.assertEqual(self.check(), self.base)
        for target, changes in (
            (self.api["branches/main"]["commit"], dict(sha=self.a)),
            (self.api["branches/reg"]["commit"], dict(sha=self.b)),
            (self.api["pulls/99"], dict(body="改动后")),
            (self.api["pulls/11"]["head"], dict(sha=self.b)),
            (self.api["pulls/12"]["head"], dict(ref="task/0")),
            (self.api["pulls/12"]["base"], dict(sha=self.b)),
            (self.api["pulls/12"], dict(merge_commit_sha="d" * 40)),
            (self.api["pulls/12"], dict(state="closed")),
            (self.api["actions/runs/102"], dict(run_attempt=2)),
            (self.api["actions/runs/102"], dict(event="push", path=".github/workflows/ci.yml")),
            (self.bindings[101], dict(kind="integration")),
            (self.bindings[102], dict(candidate_sha="c" * 40)),
            (self.api["actions/runs/102/attempts/1/jobs?per_page=100"][0]["jobs"][1], dict(conclusion="cancelled")),
        ):
            with self.subTest(changes=changes), patch.dict(target, changes), self.assertRaises(ValueError):
                self.check()


class WorkflowTests(unittest.TestCase):
    def test_documented_integration_ci_contract_matches_implementation(self):
        root = Path(__file__).resolve().parents[1]
        doc = (root / "docs/test-framework.md").read_text()
        section = doc.split("### 持续集成", 1)[1].split("\n### ", 1)[0]
        workflow = (root / ".github/workflows/integration-ci.yml").read_text()

        self.assertIn("docs/test-framework.md", test_manifest.PYTHON_SUITES["scripts/test_integration_ci.py"])
        shard = (root / ".github/actions/python-delivery/action.yml").read_text()
        self.assertIn('delivery --ci-role delivery --report "$RUNNER_TEMP/delivery-${CI_EXECUTOR}.json"', shard)
        self.assertIn("name: relaygauge-python-${{ env.CI_EXECUTOR }}-${{ github.run_id }}-${{ github.run_attempt }}", shard)
        self.assertIn("./scripts/install-security-hooks.sh --tool-only", shard)
        self.assertIn("if-no-files-found: error", shard)
        browser = (root / ".github/actions/browser/action.yml").read_text()
        self.assertIn("hashFiles('requirements.txt')", browser)
        self.assertIn('channel="chromium"', browser)
        self.assertIn("install --with-deps --no-shell chromium", browser)
        self.assertIn("组合 Python 交付按用例分片并行运行", section)
        self.assertIn("与 Quick、浏览器、数据库、流量及竞态专项分离", section)
        self.assertIn(f"{test_manifest.DELIVERY_SHARD_COUNT} 个 Python 分片", section)
        self.assertIn("各 job 限时 10 分钟", section)
        self.assertIn("fail-fast: false", workflow)
        for job in ("delivery", "quick", "mysql", "browser_accept"):
            self.assertRegex(workflow, rf"(?m)^  {job}:\n")
        legacy = (root / ".github/workflows/ci.yml").read_text()
        def matrix(text):
            return text.split("      matrix:\n", 1)[1].split("    runs-on:", 1)[0]
        self.assertEqual(matrix(workflow), matrix(legacy))
        for role in ("full", "race"):
            for index in range(test_manifest.CI_SHARD_COUNT):
                self.assertIn(f"slot: {role}-{index}\n", matrix(workflow))
        for text in (workflow, legacy, (root / ".github/workflows/task-ci.yml").read_text()):
            self.assertIn("name: Python delivery shard (${{ matrix.executor }})", text)
            self.assertIn("executor: " + str(list(range(test_manifest.DELIVERY_SHARD_COUNT))), text)
            self.assertIn("uses: ./.github/actions/python-delivery", text)
            self.assertIn('scripts/ci_delivery.py collect "$RUNNER_TEMP/parts"', text)
            self.assertIn("pattern: relaygauge-python-*-${{ github.run_id }}-${{ github.run_attempt }}", text)
            self.assertIn("uses: ./.github/actions/browser", text)
        for text in (workflow, legacy):
            self.assertIn("if: env.RUN_SUITE == 'true' && matrix.suite == 'full'\n        uses: actions/setup-node@", text)
            self.assertNotIn("actions/setup-node@", text.split("  browser_accept:\n", 1)[1].split("  evidence:\n", 1)[0])
            self.assertIn("      CI_EXECUTOR: ${{ matrix.executor }}", text)
            self.assertIn("      CI_SLOT: ${{ matrix.slot }}", text)
            self.assertIn("scripts/ci_evidence.py matrix-require", text)
            self.assertIn("scripts/ci_evidence.py matrix-round", text)
            self.assertIn("pattern: relaygauge-mysql-*-${{ github.run_id }}-${{ github.run_attempt }}\n", text)
            self.assertIn("merge-multiple: false", text)
            self.assertNotIn("matrix.executor ||", text)
        for name in ("task-ci.yml", "main-source-branch.yml"):
            other = (root / ".github/workflows" / name).read_text()
            self.assertTrue(all(int(v) <= 10 for v in re.findall(r"timeout-minutes: (\d+)", other)))
        self.assertIn("command -v mysql", workflow)
        self.assertIn("command -v mysqld", workflow)
        self.assertNotIn("apt-get", workflow)
        self.assertNotIn("systemctl", workflow)
        self.assertTrue(all(int(value) <= 10 for value in re.findall(
            r"(?m)^    timeout-minutes: (\d+)$", workflow)))

    def test_phase_and_round_rules_for_reg_pr(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/integration-ci.yml").read_text()
        gate = workflow.split("  gate:\n", 1)[1].split("run: |\n", 1)[1].split("\n      - ", 1)[0]
        self.assertIn("    if: ${{ always() }}\n", workflow.split("  gate:\n", 1)[1])
        for phase, ref, failed, allowed in (
                ("shadow", "feature/a", "", False),
                ("dual", "task/1", "", False),
                ("task", "legacy", "", False),
                ("task-only", "integration/one", "", True),
                ("dual", "integration/one", "MYSQL", False),
                ("shadow", "integration/one", "EVIDENCE", False),
                ("other", "integration/one", "", False)):
            env = dict(PHASE=phase, HEAD_REF=ref, FIRST="1", GITHUB_RUN_ATTEMPT="1",
                       MANIFEST="success" if ref.startswith("integration/") else "skipped",
                       SECURITY="success", DELIVERY="success", QUICK="success", MYSQL="success",
                       BROWSER="success", EVIDENCE="success")
            if failed:
                env[failed] = "failure"
            with self.subTest(phase=phase, ref=ref, failed=failed):
                self.assertEqual(subprocess.run(["bash", "-e", "-c", gate], env=env).returncode == 0, allowed)

    def test_reg_pr_uses_unique_parallel_ci_ownership_for_combination_regression(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/integration-ci.yml").read_text()
        for value in ("pull_request:", "branches: [reg]", "edited", "integration-ci/${{ github.event.number }}",
                      "vars.RELAYGAUGE_RELEASE_PHASE", "actions: read", "pull-requests: read",
                      "RELAYGAUGE_POLICY_ROOT: ${{ github.workspace }}/policy",
                      "if: ${{ always() && startsWith(github.head_ref, 'integration/') }}",
                      'git archive --format=tar "$BASE_SHA"',
                      '"$trusted_root/scripts/check_sensitive.py" range "$BASE_SHA" "$GITHUB_SHA"',
                      '"$trusted_root/scripts/check_sensitive.py" snapshot "$snapshot"',
                      "$GITHUB_WORKSPACE/policy/scripts/integration_ci.py",
                      "Select the trusted integration verifier", "candidate-bootstrap",
                      "uses: ./.github/actions/python-delivery",
                      "./scripts/test.sh quick --ci-role quick",
                      "./scripts/test.sh full --parallel 4 --ci-role full",
                      "./scripts/test.sh db-traffic --smoke --baseline HEAD --ci-role traffic",
                      "./scripts/test.sh race --parallel 4 --ci-role race",
                      "./scripts/test.sh accept --ci-role accept", "Integration gate", "always()"):
            self.assertIn(value, workflow)
        for value in ("pull_request_target", "secrets.", "persist-credentials: true", "permissions: write-all"):
            self.assertNotIn(value, workflow)
        self.assertEqual(workflow.count('${{ steps.policy.outputs.script }}'), 2)


class PushTests(GitFixture):
    def test_reg_push_requires_recorded_emergency_in_every_phase(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        scripts.joinpath("reg_push.py").symlink_to(Path(__file__).resolve().with_name("reg_push.py"))
        scanner = scripts / "check-sensitive.sh"
        scanner.write_text('#!/bin/sh\necho "$@" > scanned\n')
        scanner.chmod(0o700)
        repo = "https://github.com/example/project"
        git = self.root / "git"
        git.write_text(f'#!/bin/sh\nif [ "$*" = "remote get-url --push origin" ]; then echo {repo}; '
                       f'else exec {shutil.which("git")} "$@"; fi\n')
        git.chmod(0o700)
        env = dict(os.environ, PATH=str(self.root) + os.pathsep + os.defpath)

        def push(phase, source="HEAD", authorization=""):
            result = subprocess.run([sys.executable, "-I", "-B", "scripts/reg_push.py", repo],
                                    env=dict(env, RELAYGAUGE_RELEASE_PHASE=phase,
                                             RELAYGAUGE_REG_EMERGENCY_COMMENT=authorization),
                                    input=f"{source} {self.a} refs/heads/reg {self.base}\n",
                                    capture_output=True, text=True)
            return result.returncode

        for phase in ("shadow", "dual", "task", "task-only", "unknown"):
            self.assertNotEqual(push(phase), 0)
        self.assertNotEqual(push("shadow", authorization="123"), 0)
        self.assertNotEqual(push("dual", "refs/heads/task/11"), 0)
        self.assertFalse(Path("scanned").exists())
        self.assertNotEqual(push("dual", "refs/heads/legacy"), 0)
        self.assertNotEqual(push("dual"), 0)
        gh = self.root / "gh"
        gh.write_text('#!/bin/sh\ntest "$*" = "api repos/example/project/issues/comments/123" || exit 1\ncat approval\n')
        gh.chmod(0o700)
        approval = dict(id=123, author_association="OWNER",
                        body=f"reg-emergency example/project {self.base} {self.a}\n紧急修复")
        for record in (dict(approval, author_association="NONE"), dict(approval, body="同意"),
                       dict(approval, body=approval["body"].replace(self.a, self.b))):
            Path("approval").write_text(json.dumps(record))
            self.assertNotEqual(push("shadow", authorization="123"), 0)
        Path("approval").write_text(json.dumps(approval))
        Path("scanned").unlink(missing_ok=True)
        self.assertEqual(push("shadow", authorization="123"), 0)
        self.assertEqual(Path("scanned").read_text().strip(), f"range {self.base} {self.a}")
