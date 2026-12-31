"""核验收割器在清理后生成的真实 MySQL 故障凭证。"""

from collections import Counter
from enum import IntEnum
import json
import signal
import sys


class FaultCode(IntEnum):
    UNEXPECTED = 20
    IDENTITY_UNVERIFIED = 21
    INITIALIZE_NOT_REACHED = 22
    PROCESS_EXITED_EARLY = 23
    STOP_TIMEOUT = 24
    RECOVERY_TIMEOUT = 25
    STARTUP_TIMEOUT = 26
    RUNNER_EXIT = 27
    RECOVERY_UNVERIFIED = 28
    STORAGE_MISMATCH = 29
    CLEANUP_FAILED = 30

    @classmethod
    def from_exit(cls, status):
        try:
            return cls(status)
        except ValueError:
            return cls.RUNNER_EXIT


_BASE_CASES = frozenset({
    "test_run_tests.DeliverySelectionTests.test_browser_launch_fails_before_business_tests_or_mysql",
    "test_run_tests.DeliverySelectionTests.test_browser_requires_both_executed_scenarios_and_versions",
    "test_run_tests.DeliverySelectionTests.test_conditional_skip_cannot_be_promoted_or_hide_missing_cli",
    "test_run_tests.DeliverySelectionTests.test_database_options_are_absent_without_selected_mysql",
    "test_run_tests.DeliverySelectionTests.test_effective_options_and_cli_are_bound_to_actual_execution",
    "test_run_tests.DeliverySelectionTests.test_formal_replays_selection_and_requires_completed_stages",
    "test_run_tests.DeliverySelectionTests.test_formal_requires_actual_go_and_node_results",
    "test_run_tests.DeliverySelectionTests.test_formal_requires_normal_heavy_coordination",
    "test_run_tests.DeliverySelectionTests.test_git_checks_stop_formal_execution_between_suites",
    "test_run_tests.DeliverySelectionTests.test_interrupt_during_browser_preflight_cleans_profile_and_process",
    "test_run_tests.DeliverySelectionTests.test_invalid_arguments_do_not_echo_values",
    "test_run_tests.DeliverySelectionTests.test_mysql_preflight_is_static_and_honors_disk_policy",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_batch_deadline_during_guard_handoff",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_build_timeout_reaps_compiler_before_startup",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_deadlines_stop_and_reap",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_detached_descendant_stops_statistics",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_early_stop_excludes_unattempted_rounds",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_failure_with_skip_counts_failure_and_stops",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_interrupt_keeps_completed_samples",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_keeps_separate_process_and_cleanup_evidence",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_late_cleanup_failure_invalidates_last_pass",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_preflight_limits_scope_and_arguments",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_redacts_traffic_checks",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_rejects_missing_test_before_database",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_reports_only_verified_failure_sites",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_startup_counts_against_batch_budget",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_statistics_never_overwrites_failure",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_stops_on_lost_identity_without_raw_output",
    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_timeout_keeps_observed_terminal_and_timings",
    "test_run_tests.DeliverySelectionTests.test_node_each_file_needs_a_real_test",
    "test_run_tests.DeliverySelectionTests.test_preflight_only_is_not_a_test_or_reusable_pass",
    "test_run_tests.DeliverySelectionTests.test_preflight_requires_tap_and_all_baseline_calibrations",
    "test_run_tests.DeliverySelectionTests.test_probe_timeout_reaps_detached_child_and_reports_other_failures",
    "test_run_tests.DeliverySelectionTests.test_quick_mysql_needs_fixture_evidence_including_subtests",
    "test_run_tests.DeliverySelectionTests.test_quick_rejects_unexpected_skips_and_impossible_passes",
    "test_run_tests.DeliverySelectionTests.test_traffic_rebuilds_raw_windows_and_contributions",
    "test_run_tests.DeliverySelectionTests.test_verify_requires_mysql_identity_inventory_faults_and_cleanup",
    "test_run_tests.ExecutionPolicyTests.test_ci_requires_verified_faults_not_just_phase_names",
    "test_run_tests.ExecutionPolicyTests.test_empty_successful_checker_is_not_coverage",
    "test_run_tests.ExecutionPolicyTests.test_failed_checker_cannot_claim_clean_database",
    "test_run_tests.ExecutionPolicyTests.test_fault_injection_checks_control_instance_after_each_phase",
    "test_run_tests.ExecutionPolicyTests.test_framework_rejects_unexpected_skips",
    "test_run_tests.ExecutionPolicyTests.test_interrupted_orchestrator_waits_for_checker_cleanup",
    "test_run_tests.ExecutionPolicyTests.test_real_mysql_faults_run_on_full_suites_only",
    "test_run_tests.ExecutionPolicyTests.test_successful_empty_framework_suite_is_rejected",
    "test_run_tests.FaultInjectionTests.test_completed_initialization_is_not_a_successful_injection",
    "test_run_tests.MySQLLifecycleTests.test_checker_rejects_silently_skipped_directory_cleanup",
    "test_run_tests.MySQLLifecycleTests.test_diagnostics_only_emit_error_codes",
    "test_run_tests.MySQLLifecycleTests.test_error_flood_does_not_create_disk_log",
    "test_run_tests.MySQLLifecycleTests.test_fault_diagnostics_are_classified_and_redacted",
    "test_run_tests.MySQLLifecycleTests.test_faults_cannot_silently_change_storage",
    "test_run_tests.MySQLLifecycleTests.test_guard_interruption_reaps_server",
    "test_run_tests.MySQLLifecycleTests.test_guard_recovery_deadline_starts_at_injection",
    "test_run_tests.MySQLLifecycleTests.test_interrupted_checker_removes_private_directory",
    "test_run_tests.MySQLLifecycleTests.test_interrupted_final_cleanup_cannot_issue_success",
    "test_run_tests.MySQLLifecycleTests.test_interrupts_deferred_through_pid_handoff",
    "test_run_tests.MySQLLifecycleTests.test_killed_runner_does_not_leave_running_server",
    "test_run_tests.MySQLLifecycleTests.test_repeated_interrupt_waits_before_removing_directory",
    "test_run_tests.MySQLLifecycleTests.test_shutdown_timeout_kills_and_reaps_before_cleanup",
    "test_run_tests.MySQLLifecycleTests.test_stalled_guard_is_reaped_without_disk_retry",
    "test_run_tests.MySQLLifecycleTests.test_stopped_guard_before_pid_handoff_processes_disconnect",
    "test_run_tests.MySQLLifecycleTests.test_tmpfs_directory_full_retries_on_disk",
    "test_run_tests.MySQLLifecycleTests.test_tmpfs_failed_cleanup_prevents_disk_start",
    "test_run_tests.MySQLLifecycleTests.test_unconfirmed_exit_preserves_directory",
    "test_run_tests.MySQLLifecycleTests.test_unexpected_clean_exit_fails",
    "test_runner_coordination.CoordinationTests.test_actual_heavy_selection_and_repository_boundary",
    "test_runner_coordination.CoordinationTests.test_completed_self_test_with_live_descendant_stops_before_node",
    "test_runner_coordination.CoordinationTests.test_detached_nested_cleanup_precedes_unlock",
    "test_runner_coordination.CoordinationTests.test_five_linked_worktrees_admit_one_heavy_run",
    "test_runner_coordination.CoordinationTests.test_interrupted_holder_retains_lock_until_cleanup_then_reruns",
    "test_runner_coordination.CoordinationTests.test_interrupted_wait_and_unknown_revision_do_not_affect_holder",
    "test_runner_coordination.CoordinationTests.test_kill_releases_lock_but_never_claims_child_cleanup",
    "test_runner_coordination.CoordinationTests.test_lost_description_cannot_unlock_live_holder",
    "test_runner_coordination.CoordinationTests.test_parallel_verification_is_separate_from_normal_runs",
    "test_runner_coordination.CoordinationTests.test_unsafe_lock_fails_closed_and_stale_description_does_not_block",
    "test_runner_coordination.CoordinationTests.test_unverified_process_cleanup_leaves_warning_without_database",
    "test_runner_coordination.CoordinationTests.test_wait_deadline_includes_lock_registration",
    "test_runner_coordination.CoordinationTests.test_wait_detects_same_tree_commit_and_rechecks_plan_and_tools",
    "test_runner_coordination.CoordinationTests.test_wait_reports_progress_and_holder_changes",
    "test_runner_coordination.CoordinationTests.test_wait_reports_unknown_holder_without_entering",
    "test_runner_coordination.CoordinationTests.test_wait_timeout_then_new_attempt_runs_again",
})
# v1 历史原件生成时没有实验互斥用例，仅按当时短名核对。
LEGACY_SELF_TESTS = frozenset(case.rsplit(".", 1)[1] for case in _BASE_CASES)
REQUIRED_CI_SELF_TESTS = _BASE_CASES | frozenset({
    "test_runner_coordination.CoordinationTests.test_default_queue_resumes_after_release",
    "test_runner_coordination.CoordinationTests.test_experiment_blocks_diagnostic_builds_but_not_preflight",
    "test_runner_coordination.CoordinationTests.test_measurements_and_compile_never_overlap_in_either_order",
    "test_runner_coordination.CoordinationTests.test_selected_experiments_and_ordinary_go",
    "test_runner_coordination.CoordinationTests.test_standalone_sampling_wait_and_read_only_verification",
})
REQUIRED_SELF_TESTS = frozenset(case.rsplit(".", 1)[1] for case in REQUIRED_CI_SELF_TESTS)


def verify_self_tests(passed, cases=None, *, historical=False):
    if not isinstance(passed, list) or not all(isinstance(name, str) for name in passed):
        raise RuntimeError("缺少编排器自测结果")
    if cases is not None:
        if not cases or passed != [case.rsplit(".", 1)[-1] for case in cases]:
            raise RuntimeError("编排器定向自测空跑、漏选或结果不符")
        return
    missing = (LEGACY_SELF_TESTS if historical else REQUIRED_SELF_TESTS).difference(passed)
    if missing:
        raise RuntimeError("必要的 MySQL 自测未通过: " + ", ".join(sorted(missing)))


def verify_ci_self_tests(report, expected):
    """先核对独立枚举的完整清单，再核对不可缺少的模块、类和方法。"""
    for field in ("orchestrator_started", "orchestrator_passed"):
        actual = report.get(field)
        if not isinstance(actual, list) or not all(isinstance(name, str) for name in actual):
            raise RuntimeError(f"缺少编排器自测结果：{field}")
        counts = Counter(actual)
        for name in expected:
            if counts[name] != 1:
                raise RuntimeError(f"编排器自测 {field} 缺失或重复：{name}")
        if len(actual) != len(expected):
            raise RuntimeError(f"编排器自测 {field} 存在额外用例")
    require_ci_cases(expected, REQUIRED_CI_SELF_TESTS)


def require_ci_cases(cases, required):
    missing = required.difference(cases)
    if missing:
        raise RuntimeError("编排器自测关键项缺失：" + ", ".join(sorted(missing)))


def verify_receipt(receipt, phase, storage):
    guard = phase == "guard"
    if not isinstance(receipt, dict):
        raise RuntimeError("缺少 MySQL 故障凭证")
    killed = -signal.SIGKILL
    expected = dict(runner_exit=0 if guard else killed, guard_exit=killed if guard else 0,
                    server_exit=killed if guard else None)
    for key, value in expected.items():
        if key not in receipt or type(receipt[key]) is not type(value) or receipt[key] != value:
            raise RuntimeError(f"MySQL 故障凭证退出状态不符: {phase}/{key}")
    elapsed = receipt.get("recovery_ms")
    if (receipt.get("phase") != phase or storage not in ("tmpfs", "磁盘") or receipt.get("storage") != storage
            or receipt.get("state") != "T" or receipt.get("cleanup") != "pass"
            or type(elapsed) is not int or not 0 <= elapsed <= 5000):
        raise RuntimeError(f"MySQL 故障凭证不符: {phase}")


def verify_report(report):
    if report.get("mode") != "full":
        raise RuntimeError("需要完整 full 报告；本机正式报告请用 ./scripts/test.sh verify-report 按选测阶段核验")
    verify_faults(report)


def verify_faults(report, *, historical=False):
    verify_self_tests(report.get("orchestrator_passed"), historical=historical)
    require_stage(report, "orchestrator_tests")
    verify_injections(report)


def require_stage(report, name):
    statuses = [stage.get("status") for stage in report.get("stages", []) if stage.get("name") == name]
    if statuses != ["pass"]:
        raise RuntimeError(f"缺少唯一成功阶段: {name}")


def verify_injections(report):
    require_stage(report, "mysql_fault_tests")
    required = ["initialize", "running", "guard"]
    evidence = report.get("mysql_fault_evidence")
    if (report.get("status") != "pass" or report.get("cleanup") != "pass"
            or report.get("mysql_fault_cleanup") != "pass"
            or report.get("mysql_faults") != required or not isinstance(evidence, list) or len(evidence) != len(required)):
        raise RuntimeError("缺少完整的真实 MySQL 故障回归或清理结果")
    for phase, receipt in zip(required, evidence):
        verify_receipt(receipt, phase, report.get("mysql_storage"))


if __name__ == "__main__":
    try:
        with open(sys.argv[1]) as stream:
            verify_report(json.load(stream))
    except RuntimeError as error:
        sys.exit(str(error))
