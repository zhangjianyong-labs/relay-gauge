"""集中维护测试归属、专项过滤器和允许的条件跳过项。"""

from pathlib import Path
import re
import subprocess
import sys


TEST_DOMAINS = (
    {
        "name": "dbtraffic",
        "kind": "go_package",
        "prefixes": ("internal/dbtraffic/",),
        "packages": ("./internal/dbtraffic", "./internal/relaygauge"),
        "mysql": True,
    },
    {
        "name": "openai",
        "kind": "go_package",
        "prefixes": ("internal/openai/",),
        "packages": ("./internal/openai",),
    },
    {
        "name": "responses",
        "kind": "go_package",
        "prefixes": ("internal/responses/",),
        "packages": ("./internal/responses",),
    },
    {
        "name": "route",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"codex_(?:parallel_acceptance|chat_completions|failover_acceptance|routes_store|responses_store)",),
        "regex": r"Codex(?:Route|ParallelAcceptance|ChatCompletions|Failover|ModelRoute|KeyReveal)",
        "mysql": True,
    },
    {
        "name": "billing",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"(?:billing|cost|price|estimate|quote|ranking|cache|request[_-]?detail)",),
        "regex": r"Bill|Cost|Estimate|Quote|Price|GroupRankings|RequestDetails|Cache",
        "mysql": True,
    },
    {
        "name": "relay",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"(?:relay_|browser|station|sub2api|nexo|shuai|newapi|personal|route|proxy|group|auto[_-]?pelican|detection|generation)",),
        "regex": r"Relay|Browser|StationSync|Sub2API|NexoToken|Shuai|NewAPI|Personal|NekoSync|Route|GroupRankings|AutoPelican|Detection|Generation",
        "mysql": True,
    },
    {
        "name": "relaygauge_core",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "basenames": (
            "store.go", "http.go", "groups.go", "responses_store.go",
            "generation_metrics.go", "app_startup.go",
        ),
        "mysql": True,
    },
)

TRAFFIC_PACKAGE = "./internal/relaygauge"
TRAFFIC_GO_PACKAGE = "relaygauge/" + TRAFFIC_PACKAGE.removeprefix("./")
TRAFFIC_CALIBRATIONS = ("TestDBTrafficMySQL", "TestDBTrafficLogMySQL", "TestDBTrafficRankingFallbackMySQL")
TRAFFIC_VIEWS = "TestDBTrafficViewsMySQL"
TRAFFIC_WINDOW = "TestDBTrafficWindowMySQL"
TRAFFIC_POOLS = "TestDBTrafficPoolsMySQL"
TRAFFIC_READS = "TestDBTrafficReadsMySQL"


# 入口本身没有测试，编译后还要核对对应业务包的实际冒烟用例。
COMMAND_SMOKE = {
    "./cmd/relaygauge": (TRAFFIC_PACKAGE, "^TestWebSession$"),
    "./cmd/dubias-package": ("./internal/dubiaspackage", "^TestBuiltinPackage$"),
    "./cmd/test-upstream": ("./internal/testupstream", "^TestListenLoopback$"),
}
GO_CONSUMERS = {
    "./internal/sse": ("./internal/openai", "./internal/responses"),
    "./internal/validation": ("./internal/responses",),
    "./internal/fingerprinttest": ("./internal/fingerprint",),
    "./internal/responses/catalogtest": ("./internal/responses",),
}
STORE_CASES = {
    "store_named_lock.go": "ConnectionLockReserveMySQL|RelayStationChecksDuringTransactionMySQL|"
                           "SharedDatabaseStartupMySQL|SharedRelayStationWriteDisconnectMySQL",
    "app_startup.go": "DatabasePreflightProcessMySQL|SharedDatabaseStartupMySQL",
    "groups.go": "GroupKeyEncryption|GroupMultiplierValidationAndJSONDefaults|RelayStoreMySQL|StoreMySQL|"
                 "GroupGenerationConcurrencyMySQL",
    "db_identity.go": "DatabasePreflightProcessMySQL|ConnectionIdentityStopsMySQL",
    "http.go": "WorkbenchMySQL",
    "official_price_sql.go": "CacheEstimateHistoryMySQL|OfficialPriceBackfillPreservesSnapshotsMySQL",
}
COMMAND_PREFLIGHT = "^TestDatabasePreflightProcessMySQL$"
TRAFFIC_FILTER = "^TestDBTraffic"
ENDPOINT_FILTER = "^Test(Chat|Models)Endpoint$"
CATALOG_FILTER = "Catalog|Capability|Astra|DisplayPartialReview"


def go_command(mode, parallel, *, fresh):
    timeout = "0" if mode == "serve" else "40m"
    base = ["go", "test", "-json", "-trimpath", f"-timeout={timeout}", f"-parallel={parallel}"]
    return base + (["-count=1"] if fresh else [])


def go_packages(mode, selection):
    if mode == "affected":
        return selection["go_packages"]
    return [TRAFFIC_PACKAGE] if mode in ("race", "route", "serve", "accept") else ["./..."]


DATABASE_TESTS_WITHOUT_SUFFIX = frozenset({
    "TestBoundMissingProxyNodeFailsClosed", "TestBrowserRelaySyncUsesProductionProtocolWithoutFactory",
    "TestCodexOrderedChannelsSkipFrozenPrimary", "TestCreateProxySubscriptionKeepsSavedViewAfterInitialRefreshFailure",
    "TestDiscoverSavedStationUsesDirect", "TestResponsesLegacyGroupAfterRouteRemoval", "TestSaveRelayQuoteRefreshesTimeAndKeepsZero",
    "TestBrowserQuotaMySQLSerializesSensitiveReservations", "TestNekoSyncWithMySQLLatency",
    "TestProxyManagementReadsRefreshTimeWithRuntimeMySQLConfig",
})

# CI 中每个顶层 Go 测试只允许一个执行归属。此清单是竞态检查的唯一用例范围。
RACE_TESTS = frozenset({
    "TestAutoPelicanSettingsSharedMySQL",
    "TestBackgroundIdleMySQL", "TestBackgroundProbeCacheMySQL", "TestBackgroundRankingMySQL",
    "TestBackgroundRecoveryMySQL", "TestBackgroundPriceDeadlineMySQL", "TestBackgroundSubscriptionMySQL",
    "TestBackgroundUnroutedRecoveryMySQL", "TestBackgroundDispatch", "TestBackgroundRetryAndRecovery",
    "TestBackgroundBusinessDeadlineSurvivesFailures",
    "TestBillingUpgradeControlVerifiesDatabaseAndReportsSharedStateMySQL",
    "TestSharedRelayStationWriteDisconnectMySQL", "TestConcurrentCrossNodeReviewReminderKeepsDetectionOriginMySQL",
    "TestBrowserNotificationsSharedClaimMySQL", "TestCodexActiveRequestsSharedMySQL",
    "TestCodexRequestAttemptAuditConcurrentMySQL", "TestCodexRequestProcessingLockMySQL",
    "TestCodexRouteQualitySharedPauseMySQL", "TestConnectionLockReserveMySQL",
    "TestFeishuSharedDeliveryMySQL", "TestGroupGenerationConcurrencyMySQL", "TestHistoryDetailConcurrentMySQL",
    "TestGenerationModelFingerprintSchedulingSharedMySQL", "TestGenerationModelFingerprintCancellationSharedMySQL",
    "TestNodeConfigConcurrentFieldsMySQL", "TestProxySpeedConcurrencyLimit",
    "TestGroupRankingsDailyUnownedCatchupConcurrentMySQL",
    "TestGroupRankingsBackfillLockOrderMySQL",
    "TestGroupRankingsConcurrentBackfillMySQL", "TestRelayConnectionLockIsPerConnection",
    "TestRelayStationChecksDuringTransactionMySQL", "TestSharedRelayManagementStationWaitsAndReusesKeyMySQL",
    "TestSharedRelayBrowserLeaseHandoffMySQL", "TestSharedRelayBrowserLeaseResumeAndKeyRecoveryMySQL",
    "TestSharedRelayResumeOneAfterRestartMySQL", "TestRelaySyncManagementConcurrencyMySQL",
    "TestSharedWorkspaceLoginProcessesMySQL", "TestSharedCodexRelayMySQL",
    "TestSharedDatabaseProcessesMySQL", "TestThreeSharedWorkbenchesMySQL",
    "TestSiteEgressJointLockMySQL", "TestSiteEgressSharedDefaultMySQL", "TestSharedDatabaseStartupMySQL",
    "TestWorkspaceReadSharedDespiteFirstCancellation",
})
BROWSER_TESTS = frozenset({"TestLocalWorkspaceMySQL"})


def test_owner(name):
    if name in BROWSER_TESTS:
        return "accept"
    if name.startswith("TestTrafficPage"):
        return "race"
    # 只转交流量入口实际调度的校准和采样用例；其余 MySQL 回归仍由 full 实跑。
    if name in TRAFFIC_CALIBRATIONS or name in (TRAFFIC_WINDOW, TRAFFIC_VIEWS, TRAFFIC_POOLS, TRAFFIC_READS):
        return "traffic"
    if name in RACE_TESTS:
        return "race"
    if name.endswith("MySQL") or name in DATABASE_TESTS_WITHOUT_SUFFIX or OPTIONAL_TESTS.get(name) in (
            "external_cli", "external_service", "historical_binary"):
        return "full"
    return "quick"

OPTIONAL_TESTS = {
    TRAFFIC_WINDOW: "benchmark",
    TRAFFIC_POOLS: "benchmark",
    TRAFFIC_VIEWS: "benchmark",
    TRAFFIC_READS: "benchmark",
    "TestGroupRankingsWriteGateMySQL": "benchmark",
    "TestGroupRankingsScaleMySQL": "benchmark",
    "TestGroupRankingsIncrementalMySQL": "benchmark",
    "TestFetchOfficialPricesLive": "external_service",
    "TestStreamingUpgradeAndRollbackMySQL": "historical_binary",
    "TestNewAPIChannelRetirementUpgradeAndRollbackMySQL": "historical_binary",
    "TestResponsesCodexCLI": "external_cli",
    "TestAstraCLI": "external_cli",
    "TestAstraRetriesDisabled": "external_cli",
    "TestAstraToolStreamRecoveryDoesNotRepeatSideEffect": "external_cli",
    "TestResponsesCodexHTTPSCatalogAndRouting": "external_cli",
    "TestSharedDatabaseUpgradeAndRollbackMySQL": "historical_binary",
}

BROWSER_SCENARIOS = ("workspace", "review", "desktop", "route", "fingerprint", "quality-override", "service-nodes")


def single_browser(scenario):
    return {"browser_scenarios": [scenario], "python_tests": []}


def browser_scenarios(selection):
    names = (selection or {}).get("browser_scenarios", BROWSER_SCENARIOS)
    ordered = tuple(name for name in BROWSER_SCENARIOS if name in names)
    if not ordered or len(ordered) != len(names):
        raise ValueError("浏览器选测为空、重复或存在未知场景")
    return ordered


HEAVY_MODES = frozenset({"full", "disk", "race", "accept", "db-traffic"})


def heavy_run(mode, selection):
    if mode == "affected" and selection["full"]:
        return True
    if mode == "accept" or mode == "affected" and selection["accept"]:
        return browser_scenarios(selection) == BROWSER_SCENARIOS
    return mode in HEAVY_MODES


FULL_RUNNER_PATHS = frozenset({
    "scripts/mysql_repeat.py", "scripts/test_mysql_repeat.py",
    "scripts/runner_coordination.py", "scripts/test_runner_coordination.py",
    "scripts/ci_go.py", "scripts/ci_delivery.py", "scripts/ci_evidence.py", "scripts/runner_evidence.py", "scripts/runner_docs.py",
    "scripts/runner_preflight.py", "scripts/runner_node.py",
    "scripts/run_python_suite.py",
    "testdata/db_traffic_views_test.go",
    "scripts/db_traffic.py", "scripts/check_db_traffic.py", "scripts/test_db_traffic_views.py",
    "scripts/db_traffic_pools.py", "scripts/test_db_traffic_pools.py",
    "scripts/db_traffic_reads.py", "scripts/test_db_traffic_reads.py",
    "scripts/run_tests.py", "scripts/test.sh", "scripts/test_manifest.py", "scripts/test_run_tests.py",
    "scripts/exec_test_mysql.py", "scripts/test_mysql_lifecycle.py", "scripts/check_mysql_faults.py",
})

# 定向自测走现有 unittest 入口；名称同时用于执行和核验，完整矩阵由 CI 保留。
SELECTOR_SMOKE = {
    "DeliverySelectionTests.test_ordinary_affected_runs_selected_check_without_framework",
    "DeliverySelectionTests.test_mixed_selector_keeps_required_go_and_node_checks",
    "DeliverySelectionTests.test_shared_github_changes_explain_all_suites_once",
    "AffectedSelectionTests.test_framework_paths_select_only_targeted_self_tests",
}
FRAMEWORK_CASES = {
    "check_pr_body": ("DeliverySelectionTests.test_task_pr_body_uses_verified_report_without_evaluating_notes",),
    "ci_go": ("TestOwnershipTests.test_full_instance_groups_require_exact_commands_tests_and_cleanup",
              "TestOwnershipTests.test_full_shard_build_failure_cannot_fall_back_or_launch_other_instances",
              "TestOwnershipTests.test_full_instance_failure_waits_for_cleanup_and_cancels_active_commands",
              "DeliverySelectionTests.test_ci_go_requires_every_compiled_package",
              "DeliverySelectionTests.test_ci_go_assigns_each_case_to_one_ci_role",
              "DeliverySelectionTests.test_ci_go_rejects_incomplete_or_conflicting_evidence",
              "DeliverySelectionTests.test_ci_go_round_rejects_missing_owned_case_and_wrong_command",
              "DeliverySelectionTests.test_ci_quick_is_pending_not_formal_and_still_checks_tools"),
    "ci_evidence": ("DeliverySelectionTests.test_ci_round_binds_each_artifact_and_each_reference_to_this_attempt",
                    "TestOwnershipTests.test_ci_evidence_rejects_a_case_repeated_across_roles",
                    "DeliverySelectionTests.test_ci_exempt_round_needs_fresh_evidence_after_rerun",
                    "DeliverySelectionTests.test_ci_scope_is_frozen_and_exemption_requires_same_round_steps",
                    "DeliverySelectionTests.test_ci_quick_is_pending_not_formal_and_still_checks_tools",
                    "DeliverySelectionTests.test_ci_delivery_checks_each_start_and_pass_not_just_required_subset",
                    "ExecutionPolicyTests.test_ci_required_method_belongs_to_its_module_and_class",
                    "ExecutionPolicyTests.test_ci_self_test_results_distinguish_imported_and_inherited_tests"),
    "runner_node": ("ExecutionPolicyTests.test_ci_quick_waits_for_both_suites_and_propagates_failure",
                  "ExecutionPolicyTests.test_ci_quick_cancels_blocked_node_when_go_fails",
                    "DeliverySelectionTests.test_ci_node_reports_complete_paths_for_shared_test_bodies",
                    "DeliverySelectionTests.test_ci_node_checks_current_names_without_running_declarations",
                    "DeliverySelectionTests.test_ci_node_empty_rows_cannot_hide_context_registration",
                    "DeliverySelectionTests.test_ci_node_registration_must_be_unambiguous",
                    "DeliverySelectionTests.test_ci_node_rejects_incomplete_or_inconsistent_tap",
                    "DeliverySelectionTests.test_ci_node_failure_reaps_concurrent_file",
                    "DeliverySelectionTests.test_ci_node_early_exit_preserves_only_safe_diagnostics",
                    "DeliverySelectionTests.test_ci_node_cancelled_child_and_unfinished_parent_are_not_passes",
                    "DeliverySelectionTests.test_ci_round_full_needs_direct_quick_node_results"),
    "runner_frontend": ("DeliverySelectionTests.test_login_style_and_copy_are_checked_without_node_mysql_or_browser",
                        "AffectedSelectionTests.test_browser_coverage_and_full_package_are_not_lost"),
    "runner_legacy": ("DeliverySelectionTests.test_historical_verification_preserves_legacy_scope_and_original_report",),
    "runner_docs": ("DeliverySelectionTests.test_documentation_only_formal",
                    "DeliverySelectionTests.test_map_links_guard_plain_document_changes",
                    "DeliverySelectionTests.test_documentation_deletion_checks_references_from_skills",
                    "DeliverySelectionTests.test_documentation_only_requires_complete_plain_file_diff"),
    "runner_preflight": ("DeliverySelectionTests.test_local_upgrade_client_checked_before_database_only_when_selected",
                         "DeliverySelectionTests.test_local_upgrade_distinguishes_fixture_and_direct_client",
                         "DeliverySelectionTests.test_upgrade_direct_client_limits_editor_to_login_fixture",
                         "DeliverySelectionTests.test_documentation_reuse_requires_valid_unchanged_scanner_rules",
                         "DeliverySelectionTests.test_reuse_binds_go_settings_and_rejects_active_workspaces",
                         "DeliverySelectionTests.test_affected_limits_race_to_concurrent_changes",
                         "DeliverySelectionTests.test_accept_one_browser_scenario",
                         "DeliverySelectionTests.test_browser_preflight_uses_worktree_venv_after_filtering_foreign_venv",
                         "DeliverySelectionTests.test_browser_low_memory_delays_only_browser_tasks",
                         "DeliverySelectionTests.test_browser_launch_fails_before_business_tests_or_mysql",
                         "DeliverySelectionTests.test_interrupt_during_browser_preflight_cleans_profile_and_process",
                         "DeliverySelectionTests.test_affected_preflight_follows_runner_and_playwright_inputs",
                         "DeliverySelectionTests.test_quick_probes_tools_before_tests_but_not_for_docs",
                         "DeliverySelectionTests.test_preflight_only_is_not_a_test_or_reusable_pass"),
    "runner_evidence": ("StageTimingTests.test_local_python_batches_obey_limits_and_duration",
                        "DeliverySelectionTests.test_local_parallel_suites_coordinate_and_replay",
                        "ExecutionPolicyTests.test_local_python_priority_and_failure",
                        "DeliverySelectionTests.test_affected_mixed_race_keeps_ordinary_tests_separate",
                        "DeliverySelectionTests.test_browser_requires_both_executed_scenarios_and_versions",
                        "DeliverySelectionTests.test_formal_replays_selection_and_requires_completed_stages",
                        "DeliverySelectionTests.test_affected_report_records_dependencies_and_timing"),
    "runner_coordination": ("CoordinationTests.test_browser_scenario_can_start_while_heavy_slot_is_held",
                            "CoordinationTests.test_actual_heavy_selection_and_repository_boundary",
                            "CoordinationTests.test_default_queue_resumes_after_release",
                            "CoordinationTests.test_experiment_blocks_diagnostic_builds_but_not_preflight",
                            "CoordinationTests.test_measurements_and_compile_never_overlap_in_either_order",
                            "CoordinationTests.test_selected_experiments_and_ordinary_go",
                            "CoordinationTests.test_standalone_sampling_wait_and_read_only_verification",
                            "CoordinationTests.test_traffic_measurement_blocks_heavy_work_but_allows_style_checks",
                            "CoordinationTests.test_wait_detects_same_tree_commit_and_rechecks_plan_and_tools"),
    "run_python_suite": ("DeliverySelectionTests.test_affected_and_ci_reject_skipped_cases",
                         "DeliverySelectionTests.test_affected_and_ci_reject_clean_exit_during_suite_loading"),
    "mysql_repeat": ("DeliverySelectionTests.test_mysql_repeat_keeps_only_safe_upgrade_fields",
                     "DeliverySelectionTests.test_mysql_repeat_keeps_separate_process_and_cleanup_evidence",
                     "DeliverySelectionTests.test_mysql_repeat_interrupt_keeps_completed_samples"),
    "mysql_lifecycle": ("ExecutionPolicyTests.test_ci_required_method_belongs_to_its_module_and_class",
                        "MySQLLifecycleTests.test_guard_interruption_reaps_server",
                        "MySQLLifecycleTests.test_unconfirmed_exit_preserves_directory"),
    "db_traffic": ("TrafficTests.test_ci_traffic_requires_the_declaring_class_for_each_protocol",
                   "TrafficTests.test_report_binds_billing_contract_to_each_build",
                   "TrafficTests.test_report_requires_consistent_stages_and_self_tests",
                   "TrafficViewTests.test_ci_smoke_isolates_each_pair_and_verifies_every_cleanup",
                   "TrafficViewTests.test_page_window_must_use_the_shared_fixture"),
    "db_traffic_reads": ("ReadTrafficTests.test_reads_verify_complete_raw_evidence",),
    "db_traffic_pools": ("PoolTrafficTests.test_pools_recompute_report_and_bind_each_execution",),
    "test_manifest": ("AffectedSelectionTests.test_optional_skips_have_a_report_category",
                      "AffectedSelectionTests.test_agent_tools_select_only_their_registered_suites",
                      "DeliverySelectionTests.test_agent_suites_execute_once_and_require_report_evidence",
                      "DeliverySelectionTests.test_affected_and_ci_reject_unregistered_and_stale_suites",
                      "AffectedSelectionTests.test_ci_evidence_suites_have_explicit_source_and_shared_dependencies",
                      "DeliverySelectionTests.test_quick_rejects_unexpected_skips_and_impossible_passes",
                      "AffectedSelectionTests.test_manifest_owns_route_billing_relay_and_shared_packages",
                      "AffectedSelectionTests.test_traffic_scope_covers_cumulative_changes_and_comparison_errors"),
    "run_tests": ("DeliverySelectionTests.test_git_checks_stop_formal_execution_between_suites",
                  "ExecutionPolicyTests.test_real_mysql_faults_run_on_full_suites_only",
                  "ExecutionPolicyTests.test_mysql_writer_threads_only_on_verified_tmpfs_regressions",
                  "ExecutionPolicyTests.test_affected_splits_slow_suites_and_checks_actual_cases",
                  "StageTimingTests.test_local_python_batches_obey_limits_and_duration",
                  "DeliverySelectionTests.test_local_parallel_suites_coordinate_and_replay",
                  "ExecutionPolicyTests.test_local_python_priority_and_failure",
                  "ExecutionPolicyTests.test_local_python_drift_preserves_started_suites",
                  "ExecutionPolicyTests.test_local_python_budget",
                  "ExecutionPolicyTests.test_delivery_python_suites_run_in_parallel_and_keep_ordered_evidence",
                  "ExecutionPolicyTests.test_delivery_interrupt_terminates_active_process_groups",
                  "StageTimingTests.test_delivery_accepts_only_overlapping_python_suite_stages",
                  "ExecutionPolicyTests.test_ci_quick_waits_for_both_suites_and_propagates_failure",
                  "ExecutionPolicyTests.test_ci_quick_cancels_blocked_node_when_go_fails",
                  "TrafficTests.test_submillisecond_cleanup_survives_traffic_verification",
                  "AffectedSelectionTests.test_affected_race_covers_background_and_mysql_lock_behavior",
                  "AffectedSelectionTests.test_agent_tools_select_only_their_registered_suites",
                  "AffectedSelectionTests.test_embedded_catalog_selects_responses_with_or_without_generator",
                  "DeliverySelectionTests.test_affected_mixed_go_preserves_filters_in_execution_and_verification",
                  "ExecutionPolicyTests.test_framework_rejects_unexpected_skips",
                  "ExecutionPolicyTests.test_framework_parallel_preserves_selected_order_and_rejects_skips_and_failures",
                  "DeliverySelectionTests.test_unknown_inputs_explain_gaps_and_never_pass_an_empty_run",
                  "DeliverySelectionTests.test_rename_keeps_old_dependency_and_test_shared_by_repair",
                  "DeliverySelectionTests.test_documentation_only_never_overrides_registered_inputs_or_hidden_head_changes"),
}


def framework_cases(path):
    if path == "scripts/resource_dependencies.py":
        return {"DeliverySelectionTests.test_browser_preflight_uses_worktree_venv_after_filtering_foreign_venv"}
    if path in {"scripts/db_traffic_routes.py", "scripts/db_traffic_527.py", "testdata/db_traffic_527_check.py"}:
        return {"CoordinationTests.test_standalone_sampling_wait_and_read_only_verification"}
    if path not in FULL_RUNNER_PATHS and not (path.startswith("scripts/runner_") and path.endswith(".py")):
        return set(FRAMEWORK_CASES["check_pr_body"]) if path == "scripts/check_pr_body.py" else set()
    stem = Path(path).stem
    if stem not in FRAMEWORK_CASES:
        stem = stem.removeprefix("test_")
    group = {"check_db_traffic": "db_traffic", "db_traffic_views": "db_traffic", "db_traffic_views_test": "db_traffic",
             "exec_test_mysql": "mysql_lifecycle", "check_mysql_faults": "mysql_lifecycle",
             "test": "run_tests"}.get(stem, stem)
    return SELECTOR_SMOKE.union(FRAMEWORK_CASES.get(group, ()))


TRAFFIC_PATHS = (
    '.github/workflows/ci.yml', 'go.mod', 'go.sum', 'internal/dbtraffic', 'internal/relaygauge/db_traffic*',
    'internal/relaygauge/app_startup.go', 'internal/relaygauge/group_rankings.go',
    'internal/relaygauge/store.go', 'internal/relaygauge/http.go', 'internal/relaygauge/codex_billing.go',
    'internal/relaygauge/codex_active_sync.go', 'internal/relaygauge/codex_*_store.go',
    'scripts/*db_traffic*.py', *sorted(FULL_RUNNER_PATHS),
)

GITHUB_INPUTS = {"scripts/issue_check.py", "scripts/gh_fixture.py", "scripts/delivery_stats.py"}
DELIVERY_INPUTS = GITHUB_INPUTS | {"scripts/delivery_check.py", "scripts/delivery_batch.py", "scripts/delivery_graph.py",
                                  "scripts/delivery_decisions.py", "scripts/delivery_history.py", "scripts/delivery_review.py"}
NON_DELIVERY_SCRIPTS = {
    "scripts/codex-catalog.py", "scripts/seed-codex-overview-fixture.py",
    "scripts/accept-browser.py", "scripts/accept-route.py",
}
SCANNER_INPUTS = {
    "scripts/check_sensitive.py", "scripts/check-sensitive.sh", "scripts/install-security-hooks.sh",
    "scripts/reviewed-lines.json", ".gitleaks.toml", ".githooks/pre-commit", ".githooks/commit-msg",
    ".githooks/pre-push",
}
HOOK_INPUTS = SCANNER_INPUTS | {"scripts/security_hooks.py", "scripts/commit_preflight.py"}
TASK_HOOK_INPUTS = {
    "scripts/resource_tasks.py", "scripts/resource_worktrees.py", "scripts/resource_inventory.py",
    "scripts/resource_cleanup.py", "scripts/reg_push.py", "scripts/repair_security_hooks.py",
}
GITLEAKS_SUITES = {
    "scripts/test_setup_worktree.py": HOOK_INPUTS | TASK_HOOK_INPUTS | {
        "scripts/setup-worktree.py", ".codex/environments/environment.toml", ".codex/hooks.json",
        "scripts/test_security_hooks.py", "scripts/resource_capacity.py"},
    "scripts/test_check_sensitive.py": SCANNER_INPUTS | {".gitignore", "scripts/reg_push.py", "scripts/security_hooks.py"},
    "scripts/test_security_hooks.py": HOOK_INPUTS | TASK_HOOK_INPUTS,
    "scripts/test_security_hooks_repair.py": HOOK_INPUTS | {
        "scripts/repair_security_hooks.py", "scripts/test_security_hooks.py"},
    "scripts/test_preflight_check.py": GITHUB_INPUTS | HOOK_INPUTS | {
        "scripts/preflight_check.py", "scripts/test_security_hooks.py"},
}
EVIDENCE_INPUTS = GITHUB_INPUTS | {"scripts/task_evidence.py", "scripts/delivery_check.py"}
TASK_CI_INPUTS = EVIDENCE_INPUTS | {
    "scripts/task_ci.py", ".github/workflows/task-ci.yml", ".github/actions/python-delivery/action.yml",
}
INTEGRATION_CI_INPUTS = TASK_CI_INPUTS | {
    "scripts/integration_ci.py", "scripts/reg_push.py", ".github/workflows/integration-ci.yml",
}
MAIN_RELEASE_INPUTS = TASK_CI_INPUTS | {
    ".github/task-ci-upgrade.json",
    "scripts/main_release_gate.py", "scripts/check_pr_body.py", ".github/workflows/main-source-branch.yml",
    "scripts/test_manifest.py",
}
RELEASE_SOURCE_INPUTS = GITHUB_INPUTS | {
    "scripts/release_source.py", "scripts/reg_push.py", "deploy/deploy-local.sh", "deploy/test-deploy-local.sh",
}
RESOURCE_ENTRY = {
    "scripts/test.sh", "scripts/run_tests.py", "scripts/resource_manager.py", "scripts/runner_preflight.py", "scripts/resource_inventory.py",
    "scripts/resource_cleanup.py", "scripts/resource_capacity.py", "scripts/resource_admission.py",
    "scripts/resource_legacy.py", "scripts/resource_worktrees.py", "scripts/resource_dependencies.py",
}
RESOURCE_TASK_INPUTS = TASK_HOOK_INPUTS | HOOK_INPUTS | {
    "scripts/resource_capacity.py", "scripts/delivery_check.py",
}
RESOURCE_SUITES = {
    "scripts/test_resource_go.py": {
        "scripts/resource_go.py", "scripts/resource_go_baseline.py", "scripts/resource_inventory.py",
        "scripts/resource_manager.py", "scripts/resource_legacy.py", "scripts/run_tests.py", "scripts/dev.py",
        "scripts/test.sh", "scripts/db_traffic.py",
    },
    "scripts/test_resource_lifecycle.py": RESOURCE_ENTRY | RESOURCE_TASK_INPUTS,
    "scripts/test_resource_manager.py": RESOURCE_ENTRY,
    "scripts/test_resource_worktrees.py": RESOURCE_TASK_INPUTS,
    "scripts/test_resource_legacy.py": {"scripts/resource_legacy.py"},
    "scripts/test_resource_admission.py": {"scripts/resource_admission.py", "scripts/resource_capacity.py"},
    "scripts/test_resource_cleanup.py": {"scripts/resource_cleanup.py", "scripts/resource_inventory.py"},
    "scripts/test_resource_capacity.py": {"scripts/resource_capacity.py"},
    "scripts/test_resource_inventory.py": {"scripts/resource_inventory.py"},
    "scripts/test_resource_dependencies.py": {"scripts/resource_dependencies.py", "scripts/runner_preflight.py"},
}
# 普通文档单独变更时由 runner_docs 检查地图入链，混合变更时追加地图专项。
FEATURE_MAP_DOCUMENTS = {
    "docs/browser-extension-import-acceptance.md", "docs/codex-cli.md", "docs/relay-stations.md",
    "docs/test-environment.md", "docs/test-upstream.md",
    "docs/deployment.md", "docs/history-pages.md", "docs/request-billing.md",
}
SESSION_SUITE = ".codex/hooks/test_session_start.py"
SKILL_SUITE = "scripts/test_agent_skills.py"
PYTHON_SUITES = {
    **RESOURCE_SUITES,
    ".agents/skills/code-review/scripts/test_scope.py": {".agents/skills/code-review/scripts/scope.py"},
    SESSION_SUITE: {".codex/hooks/session-start.py", ".codex/hooks.json"},
    SKILL_SUITE: {"docs/agents/check-skills.py", "docs/agents/skills.md"},
    "scripts/test_pr_overlap.py": GITHUB_INPUTS | {
        "scripts/pr_overlap.py", "scripts/preflight_check.py", "scripts/security_hooks.py", "scripts/delivery_check.py",
    },
    "scripts/test_ci_delivery.py": INTEGRATION_CI_INPUTS | {
        ".github/workflows/ci.yml", "scripts/ci_delivery.py", "scripts/run_python_suite.py",
        "scripts/test_manifest.py", "scripts/ci_evidence.py", "scripts/runner_evidence.py", "scripts/run_tests.py"},
    "scripts/test_ci_timing.py": INTEGRATION_CI_INPUTS | MAIN_RELEASE_INPUTS | {
        "scripts/ci_timing.py", "scripts/check_task_pr.py", "scripts/test_manifest.py", ".github/workflows/ci.yml"},
    "scripts/test_task_evidence.py": EVIDENCE_INPUTS,
    "scripts/test_task_ci.py": TASK_CI_INPUTS | {
        "scripts/test_manifest.py", "scripts/run_tests.py", "scripts/runner_evidence.py",
        "scripts/runner_docs.py", "scripts/runner_frontend.py",
        "scripts/ci_quick.py", ".github/workflows/ci.yml", ".github/workflows/integration-ci.yml"},
    "scripts/test_integration_ci.py": INTEGRATION_CI_INPUTS | {"docs/test-framework.md", ".github/actions/browser/action.yml"},
    "scripts/test_main_release_gate.py": MAIN_RELEASE_INPUTS,
    "scripts/test_task_pr.py": MAIN_RELEASE_INPUTS | {
        "scripts/delivery_session.py", "scripts/delivery_queue.py",
        "scripts/retry_source_gate.py", "scripts/reg_push.py", "scripts/check_task_pr.py",
        "scripts/test_main_release_gate.py", "scripts/runner_evidence.py",
        "scripts/run_tests.py", "scripts/test_manifest.py", "scripts/check-sensitive.sh", "scripts/check_sensitive.py"},
    "scripts/test_feature_map.py": {
        "scripts/check_feature_map.py", "scripts/runner_docs.py", "scripts/runner_frontend.py",
        "scripts/test_manifest.py", "docs/agents/feature-map.md", "docs/web-verification.md", "web/index.html",
        "scripts/accept-browser.py", "scripts/accept-fingerprint.py", "scripts/accept-quality-override.py",
        "scripts/accept-review.py", "internal/relaygauge/local_workspace_test.go",
        "internal/relaygauge/quality_closure_test.go", "internal/relaygauge/workbench_test.go",
        "web/app.js", "web/detection.js", "web/model-fingerprint.js", "web/browser_relay_ui.test.cjs",
        "web/codex_routes_ui.test.cjs", "web/generation_ui.test.cjs",
        "scripts/accept-desktop.py", "scripts/accept-route.py", "scripts/accept-service-nodes.py",
        "web/relay-overview.js", "web/relay-quotes.js", "web/workspace-settings.js",
        "web/official_prices_ui.test.cjs", "web/proxy_management_ui.test.cjs",
        "web/relay_overview_ui.test.cjs", "web/station_endpoints_ui.test.cjs"},
    "scripts/test_release_source.py": RELEASE_SOURCE_INPUTS,
    "scripts/test_issue_check.py": GITHUB_INPUTS,
    "scripts/test_delivery_check.py": DELIVERY_INPUTS | TASK_CI_INPUTS | {
        "scripts/reg_push.py", ".githooks/pre-push", ".github/workflows/ci.yml",
        ".github/actions/python-delivery/action.yml",
    },
    "scripts/test_delivery_transport.py": DELIVERY_INPUTS | TASK_CI_INPUTS | {
        "scripts/test_delivery_check.py", "scripts/delivery_session.py", "scripts/delivery_retry.py",
        "scripts/resource_worktrees.py", "scripts/reg_push.py",
    },
    "scripts/test_delivery_batch.py": DELIVERY_INPUTS | TASK_CI_INPUTS | {
        "scripts/test_delivery_check.py", "scripts/test_delivery_transport.py", "scripts/delivery_session.py",
        "scripts/delivery_retry.py", "scripts/resource_worktrees.py", "scripts/reg_push.py",
    },
    **GITLEAKS_SUITES,
}


def python_suites_for(path, source=None):
    suites = {suite for suite, inputs in PYTHON_SUITES.items() if path == suite or path in inputs}
    # 按变更路径匹配，不依赖工作树仍有被删除或改名的输入。
    if re.fullmatch(r"\.agents/skills/[^/]+/(SKILL\.md|agents/openai\.yaml)", path):
        suites.add(SKILL_SUITE)
    elif path.startswith(".agents/skills/") or path in {"AGENTS.md", "docs/agents/setup.md"}:
        # 引用检查只验证目标存在。普通文档的删除另由 runner_docs 核对入链。
        if not (Path(path).is_file() if source is None else path in source):
            suites.add(SKILL_SUITE)
    if path.startswith(".trellis/scripts/common/") and path.endswith(".py"):
        suites.add(SESSION_SUITE)
    return suites


def discover_python_suites():
    roots = ("scripts", ".agents/skills", ".codex/hooks")
    return {path.as_posix() for root in roots for path in Path(root).rglob("test_*.py")
            if path.is_file()} - FULL_RUNNER_PATHS - NON_DELIVERY_SCRIPTS


def verify_python_suites():
    discovered = discover_python_suites()
    missing = discovered - PYTHON_SUITES.keys()
    stale = PYTHON_SUITES.keys() - discovered
    if missing or stale:
        errors = ["Python 专项清单不一致，请在 scripts/test_manifest.py 补齐归属与依赖映射。"]
        if missing:
            errors.append("未登记：" + ", ".join(sorted(missing)))
        if stale:
            errors.append("登记失效：" + ", ".join(sorted(stale)))
        raise RuntimeError("\n".join(errors))


def classify_go_path(path):
    """Return the one manifest entry that owns a Go source path, if any."""
    normalized = path.replace("\\", "/")
    name = Path(normalized).name
    for domain in TEST_DOMAINS:
        if not any(normalized.startswith(prefix) for prefix in domain.get("prefixes", ())):
            continue
        if domain["kind"] == "go_package":
            return domain
        if domain.get("basenames") and name in domain["basenames"]:
            return domain
        if domain.get("patterns") and any(re.search(pattern, normalized, re.I) for pattern in domain["patterns"]):
            return domain
    return None


def self_test_id(test):
    return test.id().replace("__main__.", "test_run_tests.", 1)


def self_test_cases():
    """在执行和汇总各自的干净签出中加载同一入口；只枚举，不运行。"""
    import unittest
    import test_run_tests

    def cases(suite):
        for item in suite:
            if isinstance(item, unittest.TestSuite):
                yield from cases(item)
            else:
                yield self_test_id(item)

    loader = unittest.TestLoader()
    names = sorted(cases(loader.loadTestsFromModule(test_run_tests)))
    if loader.errors or not names or len(names) != len(set(names)):
        raise RuntimeError("编排器自测清单无法加载、为空或重复")
    return names


# job、统一入口模式、Go 并行度。mysql 另核对实际矩阵行。
CI_SHARD_COUNT = 5
DELIVERY_SHARD_COUNT = 12


CI_ROLES = {
    "delivery": ("delivery", "delivery", 8),
    "quick": ("quick", "quick", 8),
    "accept": ("browser_accept", "accept", 8),
    "full": ("mysql", "full", 4),
    "traffic": ("mysql", "db-traffic", 8),
    "race": ("mysql", "race", 4),
}


def ci_plan(role, executor=None):
    if role in ("full", "race"):
        if executor is not None and (type(executor) is not int or executor not in range(CI_SHARD_COUNT)):
            raise ValueError(f"full/race executor must be shard 0–{CI_SHARD_COUNT - 1}")
    elif role == "delivery":
        if executor is not None and (type(executor) is not int or executor not in range(DELIVERY_SHARD_COUNT)):
            raise ValueError("delivery 分片编号无效")
    elif executor is not None:
        raise ValueError("该角色不支持分片")
    job, mode, parallel = CI_ROLES[role]
    pending = {}
    if role != "delivery":
        pending["orchestrator_tests"] = dict(source="delivery", cases=self_test_cases())
    if role == "full":
        from runner_evidence import Snapshot
        import runner_node

        source = Snapshot("HEAD")
        files = {file: runner_node.declarations(file, source) for file in runner_node.files(source)}
        pending["node_tests"] = dict(source="quick", files=files)
    plan = dict(version=1, role=role, executor=executor, job=job, mode=mode, parallel=parallel,
                suite=role if job == "mysql" else None, pending=pending)
    if role in ("quick", "full", "race"):
        import ci_go
        ci_go.assign(plan)
    return plan


def traffic_scope(base="refs/remotes/origin/main", candidate="HEAD"):
    try:
        comparison = subprocess.run(["git", "diff", "--quiet", base + "..." + candidate, "--", *TRAFFIC_PATHS],
                                    stderr=subprocess.DEVNULL)
        return "true" if comparison.returncode else "false"
    except OSError:
        return "true"


def race_scope(base="refs/remotes/origin/main", candidate="HEAD"):
    """仅普通文档和页面样式可以免测，未知范围也执行完整竞态专项。"""
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from runner_docs import DOCUMENTS

    try:
        # 使用共同祖先以来的净改动。拆开重命名，防止仅看到新文件名。
        diff = subprocess.check_output([
            'git', 'diff', '--raw', '-z', '--no-renames', '--no-ext-diff', '--no-textconv',
            '--ignore-submodules=none', '--merge-base', base, candidate, '--',
        ], stderr=subprocess.DEVNULL).decode()
    except (OSError, subprocess.CalledProcessError, UnicodeError):
        return 'unknown'
    fields = diff.split('\0')
    if not diff or fields[-1] or len(fields) % 2 != 1:
        return 'unknown'
    scope = 'exempt'
    for record, path in zip(fields[::2], fields[1::2]):
        # 按文件保守覆盖跨函数的共享状态、后台任务、锁与事务，不依赖关键词命中。
        if path.endswith(('.go', '.sql')) or path in ('go.mod', 'go.sum'):
            return 'required'
        if (not re.match(r'^:(100644|000000) (100644|000000) ', record)
                or (path not in DOCUMENTS and not re.fullmatch(r'web/[a-z0-9-]+\.css', path))):
            scope = 'unknown'
    return scope


if __name__ == '__main__':
    if sys.argv[1:] == ['--race-scope']:
        print('race=' + race_scope())
    elif sys.argv[1:] == ['--traffic-scope']:
        print('traffic=' + traffic_scope())
    else:
        sys.exit('usage: test_manifest.py --traffic-scope | --race-scope')
