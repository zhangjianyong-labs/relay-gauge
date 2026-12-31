"""覆盖 CI 交付分片的独立枚举、逐项执行和跨任务核验。"""

from collections import Counter
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import ci_delivery
import runner_evidence as evidence
import test_manifest


class DeliveryShardTests(unittest.TestCase):
    def test_batches_keep_slow_scans_independent_and_group_light_cases(self):
        scan = "scripts/test_security_hooks.py"
        light = "scripts/test_delivery_check.py"
        other = "scripts/test_task_ci.py"
        cases = {light: ["c", "a", "b"], scan: ["slow", "test_actual_installation_is_worktree_specific"],
                 other: ["d"]}
        self.assertEqual(list(ci_delivery.execution_batches(cases)), [
            (scan, ["test_actual_installation_is_worktree_specific"]), (light, ["a", "b", "c"]),
            (scan, ["slow"]), (other, ["d"])])

    def test_complete_unique_ownership(self):
        framework, suites = Counter(), Counter()
        loads = []
        paths = set()
        # 每个场景都要启动多轮完整 CLI 或隔离子进程。避免两组长链落在同一片。
        heavy = {
            "test_runner_changes_execute_real_selector_smoke_and_require_every_case",
            "test_mysql_repeat_deadlines_stop_and_reap",
            "test_ci_go_rejects_incomplete_or_conflicting_evidence",
            "test_ci_round_binds_each_artifact_and_each_reference_to_this_attempt",
            "test_ci_round_full_needs_direct_quick_node_results",
            "test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence",
        }
        for index in range(test_manifest.DELIVERY_SHARD_COUNT):
            plan = ci_delivery.selection(index)
            self.assertTrue(plan["framework_tests"])
            self.assertEqual(plan["python_tests"], sorted(plan["python_cases"]))
            loads.append(sum(cost for cost, _, _ in ci_delivery.ordered_cases(plan["python_cases"])))
            framework.update(plan["framework_tests"])
            self.assertLessEqual(sum(case.rsplit(".", 1)[-1] in heavy for case in plan["framework_tests"]), 1)
            for path, names in plan["python_cases"].items():
                paths.add(path)
                self.assertTrue(all(name.startswith(Path(path).stem + ".") for name in names))
                self.assertEqual(Path(sys.modules[Path(path).stem].__file__).resolve(), Path(path).resolve())
                suites.update(names)
        self.assertEqual(framework, Counter(test_manifest.self_test_cases()))
        self.assertLessEqual(max(loads) - min(loads), 1)
        self.assertEqual(set(suites.values()), {1})
        self.assertEqual(paths, set(test_manifest.PYTHON_SUITES))
        self.assertEqual(sum(suites.values()), sum(
            unittest.TestLoader().loadTestsFromName(Path(path).stem).countTestCases()
            for path in test_manifest.PYTHON_SUITES))
        for invalid in (None, True, -1, test_manifest.DELIVERY_SHARD_COUNT):
            with self.assertRaises(ValueError):
                ci_delivery.selection(invalid)

    def test_specialty_runs_only_assigned_cases_and_requires_success(self):
        with TemporaryDirectory() as temp:
            suite = Path(temp) / "test_sample.py"
            suite.write_text("""import unittest
class Sample(unittest.TestCase):
    def test_selected(self): pass
    def test_second(self): pass
    def test_unselected(self): self.fail()
    def test_skip(self): self.skipTest('skipped')
""")
            def run(*names):
                return subprocess.run([sys.executable, "-I", "-B", "scripts/run_python_suite.py", str(suite), *names],
                                      capture_output=True, text=True)

            name = "test_sample.Sample.test_selected"
            result = run(name)
            self.assertEqual(result.returncode, 0, result.stderr)
            row, = [line for line in result.stdout.splitlines() if line.startswith("suite_cases=")]
            self.assertEqual(json.loads(row.split("=", 1)[1]), dict(started=[name], passed=[name]))
            self.assertTrue(result.stdout.endswith("suite_passed=1\n"))
            receipt = ci_delivery.read_result(result.stdout, [name], framework=False)
            self.assertEqual(receipt, ci_delivery.read_result(json.dumps(receipt), [name], framework=True))
            batch = sorted([name, "test_sample.Sample.test_second"])
            combined = run(*batch)
            self.assertEqual(combined.returncode, 0, combined.stderr)
            self.assertEqual(ci_delivery.read_result(combined.stdout, batch, framework=False),
                             dict(started=batch, passed=batch))
            self.assertNotEqual(run(name, "test_sample.Sample.test_skip").returncode, 0)
            for wrong in [result.stdout * 2, result.stdout.replace("suite_passed=1", "suite_passed=2")]:
                with self.assertRaises((RuntimeError, ValueError)):
                    ci_delivery.read_result(wrong, [name], framework=False)
            for invalid in [(name, name), ("other.Sample.test_selected",), ("test_sample.Sample.test_skip",),
                            ("test_sample.Sample.test_unselected",), ("test_sample.Sample.test_missing",)]:
                result = run(*invalid)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("suite_passed=", result.stdout)

    def test_individual_receipts_require_exact_started_passed_and_count(self):
        selection = ci_delivery.selection(0)
        cases = selection["python_cases"]
        results = {path: dict(started=names, passed=names) for path, names in cases.items()}
        counts = {path: len(names) for path, names in cases.items()}
        report = dict(python_counts=counts, python_results=results)
        ci_delivery.check_python(report, selection)
        path, names = max(cases.items(), key=lambda item: len(item[1]))
        for field in ("started", "passed"):
            for wrong in (names[1:], names + names[:1], names[1:] + names[-1:], ["unexpected"] + names[1:]):
                with patch.dict(results[path], {field: wrong}), self.assertRaises(RuntimeError):
                    ci_delivery.check_python(report, selection)
        with patch.dict(counts, {path: 0}), self.assertRaises(RuntimeError):
            ci_delivery.check_python(report, selection)

    def test_collect_preserves_raw_reports_and_blocks_ambiguous_artifacts(self):
        ctx = dict(actions_run_id="81", attempt="2")
        with TemporaryDirectory() as temp, patch.object(ci_delivery, "verify") as verify:
            root = Path(temp) / "artifacts"
            output = Path(temp) / "bundle.json"
            reports = []
            for index in range(test_manifest.DELIVERY_SHARD_COUNT):
                folder = root / f"relaygauge-python-{index}-81-2"
                folder.mkdir(parents=True)
                path = folder / f"delivery-{index}.json"
                reports.append(dict(index=index))
                path.write_text(json.dumps(reports[-1]))
            ci_delivery.collect(root, output, ctx)
            self.assertEqual(json.loads(output.read_text()), dict(shards=reports))
            verify.assert_called_once_with(dict(shards=reports), ctx)
            with self.assertRaises(FileExistsError):
                ci_delivery.collect(root, output, ctx)
            output.unlink()
            with self.assertRaises(evidence.Rejected):
                ci_delivery.collect(root, output, dict(ctx, attempt="1"))
            path.write_text('{"duplicate":0,"duplicate":1}')
            with self.assertRaises(ValueError):
                ci_delivery.collect(root, output, ctx)
            target = path.rename(Path(temp) / "raw.json")
            path.symlink_to(target)
            with self.assertRaises(evidence.Rejected):
                ci_delivery.collect(root, output, ctx)
            path.unlink()
            with self.assertRaises(evidence.Rejected):
                ci_delivery.collect(root, output, ctx)
            self.assertFalse(output.exists())

    def test_aggregation_binds_executor_and_round_and_rejects_duplicate_runs(self):
        ctx = dict(actions_run_id="81", attempt="2", sha="a" * 40)
        reports = []
        for index in range(test_manifest.DELIVERY_SHARD_COUNT):
            selection = ci_delivery.selection(index)
            names = selection["framework_tests"]
            reports.append(dict(ci=dict(ctx, **ci_delivery.plan(index)), run_id=f"{index:032x}",
                                orchestrator_started=names, orchestrator_passed=names,
                                python_results={path: dict(started=cases, passed=cases)
                                                for path, cases in selection["python_cases"].items()},
                                python_counts={path: len(names) for path, names in selection["python_cases"].items()}))

        def check(report, select, *, ci):
            evidence.require(report["ci"] == ci, "分片上下文不符")

        bundle = dict(shards=reports)
        with patch.object(evidence, "verify", side_effect=check) as verify:
            result = ci_delivery.verify(bundle, ctx)
            self.assertEqual(verify.call_count, len(reports))
            self.assertEqual(result["orchestrator_passed"], test_manifest.self_test_cases())
            self.assertEqual(result["shard_run_ids"], [report["run_id"] for report in reports])
            for bad in (dict(shards=reports[:-1]), dict(shards=reports[::-1])):
                with self.assertRaises(evidence.Rejected):
                    ci_delivery.verify(bad, ctx)
            with patch.dict(reports[1], run_id=reports[0]["run_id"]), self.assertRaises(evidence.Rejected):
                ci_delivery.verify(bundle, ctx)
            with patch.dict(reports[1]["ci"], attempt="1"), self.assertRaises(evidence.Rejected):
                ci_delivery.verify(bundle, ctx)
            with patch.dict(reports[1], orchestrator_passed=[]), self.assertRaises(RuntimeError):
                ci_delivery.verify(bundle, ctx)
            record = next(iter(reports[1]["python_results"].values()))
            wrong = next(iter(reports[0]["python_results"].values()))["passed"][0]
            with patch.dict(record, passed=[wrong, *record["passed"][1:]]), self.assertRaises(evidence.Rejected):
                ci_delivery.verify(bundle, ctx)
