"""按完整 unittest ID 分配 delivery，汇总时逐片复算并核验原始报告。"""

from collections import Counter
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import runner_evidence as evidence
from check_mysql_faults import verify_ci_self_tests
from run_python_suite import load_cases
from runner_evidence import require
from test_manifest import (DELIVERY_SHARD_COUNT, GITLEAKS_SUITES, PYTHON_SUITES, ci_plan,
                           self_test_cases, verify_python_suites)


# 安全专项主要耗时在反复启动 Gitleaks。按临时仓库实测调用次数给慢项估权，
# 只影响分配与启动顺序，重命名或新增用例自动使用默认权重，绝不据此筛掉用例。
SCAN_COST = {
    "test_detector_review_is_private_and_exact": 17,
    "test_index_not_working_copy_and_hooks": 19,
    "test_body_blocker_must_be_verifiable_in_the_same_repository": 18,
    "test_divergence_uses_only_upstream_side_and_counts_distinct_paths": 10,
    "test_missing_inconsistent_or_unreadable_dependencies_are_unknown": 24,
    "test_ordered_and_task_list_blockers_use_actual_issue_state": 12,
    "test_stale_or_unreadable_remote_never_passes_with_cached_counts": 11,
    "test_custom_settings_and_ambiguous_installer_records_are_preserved": 16,
    "test_linked_migration_preserves_primary_and_global_config": 18,
    "test_lost_mode_and_untrusted_references_never_default_to_public": 16,
    "test_migrate_only_local_reference_with_private_backup_and_no_repeat_writes": 14,
    "test_no_backup_inside_any_repository_or_untrusted_home": 12,
    "test_other_tree_can_acquire_a_legacy_reference_during_backup": 10,
    "test_other_worktree_including_old_or_future_settings_blocks_repair": 12,
    "test_postcheck_keeps_new_file_if_another_tree_now_needs_it": 10,
    "test_postcheck_restores_legacy_reference_needed_by_other_worktree": 12,
    "test_private_migration_preserves_rules_and_both_hooks_enforce_real_commits": 30,
    "test_private_migration_requires_both_safe_identical_rule_files": 18,
    "test_rechecks_preview_inside_locks_and_before_switch": 12,
    "test_unlock_failure_after_commit_reports_retained_migration_without_success": 10,
    "test_valid_rule_edits_and_config_replacement_expire_preview": 12,
    "test_actual_installation_is_worktree_specific": 18,
    "test_custom_default_hooks_and_effective_override_are_preserved": 11,
    "test_each_effective_hook_must_run_the_correct_scan": 13,
    "test_missing_registration_and_dangling_reference_are_not_fresh_checkouts": 10,
    "test_preflight_rechecks_hooks_without_running_them": 11,
    "test_private_installation_fails_closed_and_is_read_only": 19,
    "test_public_rules_must_detect_a_synthetic_violation": 14,
}

# 反复构造隔离 CLI、逐次篡改并核验报告的场景较慢。按子进程调用量粗分，
# 新增或改名用例仍参与分配，汇总时仍以本轮完整枚举为准。
CLI_COST = {
    "test_ci_round_binds_each_artifact_and_each_reference_to_this_attempt": 30,
    "test_ci_round_full_needs_direct_quick_node_results": 30,
    "test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence": 28,
    "test_ci_go_rejects_incomplete_or_conflicting_evidence": 20,
    "test_traffic_rebuilds_raw_windows_and_contributions": 18,
    "test_browser_requires_both_executed_scenarios_and_versions": 18,
    "test_formal_requires_actual_go_and_node_results": 18,
    "test_ci_scope_is_frozen_and_exemption_requires_same_round_steps": 16,
    "test_ci_go_round_rejects_missing_owned_case_and_wrong_command": 15,
    "test_mysql_repeat_preflight_limits_scope_and_arguments": 15,
    "test_ci_exempt_round_needs_fresh_evidence_after_rerun": 14,
    "test_runner_changes_execute_real_selector_smoke_and_require_every_case": 35,
    "test_mysql_repeat_deadlines_stop_and_reap": 19,
    "test_affected_and_ci_reject_skipped_cases": 12,
    "test_affected_and_ci_reject_clean_exit_during_suite_loading": 12,
    "test_ci_go_assigns_each_case_to_one_ci_role": 12,
    "test_verify_requires_mysql_identity_inventory_faults_and_cleanup": 11,
    "test_reuse_checks_frozen_inputs_and_never_reexecutes": 10,
    "test_verification_binds_original_commit_base_and_conditions": 10,
    "test_effective_options_and_cli_are_bound_to_actual_execution": 10,
}


def framework_cost(name):
    owner, _, method = name.rpartition(".")
    cls = owner.rpartition(".")[-1]
    return CLI_COST.get(method, 5) if cls == "DeliverySelectionTests" else 1


def assigned_cases(executor, ordered):
    loads = [0] * DELIVERY_SHARD_COUNT
    for cost, case in ordered:
        owner = loads.index(min(loads))
        loads[owner] += cost
        if owner == executor:
            yield case


def ordered_cases(suites):
    def cost(path, name):
        return SCAN_COST.get(name.rsplit(".", 1)[-1], 4) if path in GITLEAKS_SUITES else 1

    items = [(cost(path, name), path, name) for path, names in suites.items() for name in names]
    return sorted(items, key=lambda item: (-item[0], item[1], item[2]))


def execution_batches(assigned):
    """安全用例独立执行，其他专项合并加载。多次调用 Git 的交付检查与慢扫描并排调度。"""
    scans = {path: names for path, names in assigned.items() if path in GITLEAKS_SUITES}
    batches = [(cost, path, [name]) for cost, path, name in ordered_cases(scans)]
    for path in assigned.keys() - scans.keys():
        weight = 12 if path in ("scripts/test_delivery_batch.py", "scripts/test_delivery_check.py") else 1
        batches.append((weight, path, sorted(assigned[path])))
    for _, path, cases in sorted(batches, key=lambda item: (-item[0], -len(item[2]), item[1], item[2])):
        yield path, cases


def plan(executor):
    if type(executor) is not int or executor not in range(DELIVERY_SHARD_COUNT):
        raise ValueError("delivery 分片编号无效")
    return dict(ci_plan("delivery", executor=executor), job="delivery-shard")


def selection(executor):
    plan(executor)
    cases = sorted(self_test_cases(), key=framework_cost, reverse=True)
    framework = sorted(assigned_cases(executor, ((framework_cost(name), name) for name in cases)))
    python = {}
    suites = {path: load_cases(path) for path in sorted(PYTHON_SUITES)}
    work = ((cost, (path, name)) for cost, path, name in ordered_cases(suites))
    for path, name in assigned_cases(executor, work):
        python.setdefault(path, []).append(name)
    for names in python.values():
        names.sort()
    if not framework or not python:
        raise RuntimeError("delivery 分片不能为空")
    return dict(framework_tests=framework, python_tests=sorted(python), python_cases=python)


def check_cases(started, passed, expected):
    for names in (started, passed):
        if not isinstance(names, list) or not all(isinstance(name, str) for name in names) or sorted(names) != expected:
            raise RuntimeError("delivery 分片逐项开始或通过记录缺失、重复或越界")


def read_result(stdout, expected, *, framework):
    if framework:
        row = stdout
    else:
        row, = re.findall(r"^suite_cases=(.+)$", stdout, re.MULTILINE)
        if not stdout.endswith(f"\nsuite_passed={len(expected)}\n"):
            raise RuntimeError("delivery 专项通过数量不符")
    result = json.loads(row, object_pairs_hook=evidence.unique_fields)
    if not isinstance(result, dict) or set(result) != {"started", "passed"}:
        raise RuntimeError("delivery 分片逐项记录格式不符")
    check_cases(result["started"], result["passed"], expected)
    return result


def check_python(report, selected):
    results = report.get("python_results")
    if not isinstance(results, dict) or sorted(results) != selected["python_tests"]:
        raise RuntimeError("delivery 专项执行清单不符")
    for path, expected in selected["python_cases"].items():
        record = results[path]
        check_cases(record["started"], record["passed"], expected)
        if report["python_counts"][path] != len(expected):
            raise RuntimeError("delivery 专项通过数量不符")


def verify(bundle, ctx):
    require(isinstance(bundle, dict) and set(bundle) == {"shards"} and isinstance(bundle["shards"], list)
            and len(bundle["shards"]) == DELIVERY_SHARD_COUNT, "delivery 分片报告数量或结构不符")
    verify_python_suites()
    runs = set()
    started, passed, counts = [], [], Counter()
    python_cases = Counter()
    for index, report in enumerate(bundle["shards"]):
        try:
            evidence.verify(report, None, ci=dict(**ctx, **plan(index)))
            require(report["run_id"] not in runs, "执行标识重复")
            runs.add(report["run_id"])
            started.extend(report["orchestrator_started"])
            passed.extend(report["orchestrator_passed"])
            counts.update(report["python_counts"])
            for record in report["python_results"].values():
                python_cases.update(record["passed"])
        except evidence.Rejected as error:
            raise evidence.Rejected(f"delivery-{index}：{error}") from None
        except evidence.INVALID:
            raise evidence.Rejected(f"delivery-{index}：分片字段缺失或无法核实") from None
    summary = dict(orchestrator_started=sorted(started), orchestrator_passed=sorted(passed),
                   python_counts=dict(counts), shard_run_ids=sorted(runs))
    verify_ci_self_tests(summary, self_test_cases())
    expected = Counter(name for path in PYTHON_SUITES for name in load_cases(path))
    require(python_cases == expected and set(expected.values()) == {1}, "delivery 专项并集缺失、重复或越界")
    return summary


def collect(root, output, ctx):
    expected = [f"relaygauge-python-{index}-{ctx['actions_run_id']}-{ctx['attempt']}"
                for index in range(DELIVERY_SHARD_COUNT)]
    require(not root.is_symlink() and {item.name for item in root.iterdir()} == set(expected),
            "delivery 分片制品缺失、额外或轮次不符")
    shards = []
    for index, name in enumerate(expected):
        folder = root / name
        path = folder / f"delivery-{index}.json"
        require(folder.is_dir() and not folder.is_symlink() and list(folder.iterdir()) == [path]
                and path.is_file() and not path.is_symlink(), f"delivery-{index} 制品结构不符")
        shards.append(json.loads(path.read_bytes(), object_pairs_hook=evidence.unique_fields))
    bundle = dict(shards=shards)
    verify(bundle, ctx)
    with output.open("x", encoding="utf-8") as handle:
        json.dump(bundle, handle, sort_keys=True)


if __name__ == "__main__":
    from ci_evidence import context
    if len(sys.argv) != 4 or sys.argv[1] != "collect":
        sys.exit("用法：ci_delivery.py collect 分片目录 输出文件")
    try:
        collect(Path(sys.argv[2]), Path(sys.argv[3]), context("delivery"))
    except (evidence.Rejected, *evidence.INVALID) as error:
        sys.exit(f"delivery 汇总失败：{error}")
