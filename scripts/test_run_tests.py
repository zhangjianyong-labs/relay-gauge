#!/usr/bin/env python3
"""Regression tests for the test runner's affected-file and safety decisions."""

from contextlib import contextmanager, nullcontext, redirect_stdout
from copy import deepcopy
import errno
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import venv
from unittest.mock import Mock, patch
from types import SimpleNamespace

from check_mysql_faults import LEGACY_SELF_TESTS, REQUIRED_SELF_TESTS
import check_db_traffic
from test_runner_coordination import CoordinationTests
from test_db_traffic_views import TrafficViewTests
from test_db_traffic_reads import ReadTrafficTests
from test_db_traffic_pools import PoolTrafficTests
import run_tests
import ci_go
import ci_evidence
import test_manifest
import db_traffic
import test_mysql_lifecycle as faults
from test_mysql_repeat import RepeatScenarios, synthetic_storage


# 预期来自各用例的启用条件，不能由 OPTIONAL_TESTS 或报告反推。
SKIP_EXAMPLES = {
    "TestFetchOfficialPricesLive": "external_service",
    "TestAstraCLI": "external_cli",
    "TestStreamingUpgradeAndRollbackMySQL": "historical_binary",
    "TestGroupRankingsScaleMySQL": "benchmark",
}


class TrafficTests(unittest.TestCase):
    def test_formal_freeze_rejects_dirty_inputs_but_smoke_marks_them(self):
        with patch('subprocess.check_output', side_effect=['1' * 40, ' M internal/example.go']):
            with self.assertRaisesRegex(RuntimeError, '未提交'):
                db_traffic.freeze(None, False)
        with patch('subprocess.check_output', side_effect=['1' * 40, '?? scripts/example.py']):
            frozen = db_traffic.freeze(None, True)
        self.assertTrue(frozen['dirty'])
        self.assertEqual(frozen['commits'], dict(A='1' * 40, B='1' * 40))

    def test_checkpoint_rejects_mixed_versions_and_broken_sequences(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'traffic'
            manifest = dict(builds={'A': 'original'})
            checkpoint = db_traffic.Checkpoint(root, manifest, False)
            checkpoint.save(dict(window=1))
            checkpoint.save(dict(window=2))
            saved = db_traffic.Checkpoint(root, manifest, True)
            self.assertEqual(list(saved.records()), [dict(window=1), dict(window=2)])
            with self.assertRaisesRegex(RuntimeError, '不匹配'):
                db_traffic.Checkpoint(root, dict(builds={'A': 'changed'}), True)
            other = db_traffic.Checkpoint(Path(directory) / 'other', dict(builds={'A': 'changed'}), False)
            other.save(dict(window=1))
            (root / '001.json').write_bytes((other.root / '001.json').read_bytes())
            with self.assertRaisesRegex(RuntimeError, '损坏'):
                list(db_traffic.Checkpoint(root, manifest, True).records())
            (root / '001.json').unlink()
            with self.assertRaisesRegex(RuntimeError, '不连续'):
                list(db_traffic.Checkpoint(root, manifest, True).records())

    def test_checkpoint_options_are_exclusive(self):
        for args in [['full', '--resume', 'old'], ['db-traffic', '--resume', 'old', '--checkpoint', 'new']]:
            with self.assertRaises(SystemExit):
                run_tests.parse_args(args)

    def test_report_must_stay_outside_checkpoint_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'traffic'
            root.mkdir()
            (root / 'manifest.json').write_text('{}')
            nested = root / 'nested'
            nested.mkdir()
            alias = Path(directory) / 'alias'
            alias.symlink_to(root, target_is_directory=True)
            fresh = Path(directory) / 'fresh'
            for option, checkpoint, report in [('--checkpoint', fresh, fresh),
                                               ('--resume', root, root / 'resume.json'),
                                               ('--resume', root, alias / 'nested' / 'report.json'),
                                               ('--resume', alias, nested / '..' / 'report.json')]:
                with self.subTest(option=option, report=report):
                    with self.assertRaises(SystemExit) as failure:
                        run_tests.parse_args(['db-traffic', option, str(checkpoint), '--report', str(report)])
                    self.assertEqual(failure.exception.code, 2)
            sibling = root.with_suffix('.json')
            args = run_tests.parse_args(['db-traffic', '--resume', str(alias), '--report', str(sibling)])
            self.assertEqual(args.report, sibling)
            with self.assertRaises(SystemExit):
                run_tests.parse_args(['db-traffic', '--formal', '--resume', str(root), '--report', str(sibling)])

    @staticmethod
    def phase(scenario, seconds, history):
        relay, reads, subscriptions, due, watch = db_traffic.expected(scenario, seconds)
        work = dict(History=history, Terminal=relay, TerminalErrors=0, Queued=relay, Matched=relay,
                    Due=due, Generated=due, GenerationErrors=0, WatchMS=watch, Drained=True,
                    BacklogBefore=0, BacklogAtStop=0, BacklogAfter=0, DrainMS=0)
        for name in db_traffic.OPERATIONS:
            count = {'Workspace': reads, 'Subscriptions': subscriptions}.get(name, relay)
            work[name] = dict(Started=count, Completed=count, Errors=0, P95MS=1 if count else 0)
        return work

    def sample_report(self, smoke=True, *, no_billing=''):
        stages = [dict(name=name, status='pass') for name in ('orchestrator', 'orchestrator_tests', 'db_traffic',
                                                              'mysql_lifecycle', 'mysql_startup', 'mysql_cleanup')]
        traffic = dict(smoke=smoke, dirty=False, paired_versions=not smoke, parameters=db_traffic.parameters(smoke, 8),
                       batches=[dict(status='pass', attempts=10 if smoke else 50, cleanup='pass')],
                       storage='tmpfs', interpolate=False, restored_attempts=0, errors=[], discarded=[], windows=[],
                       runner='a' * 64, builds=dict.fromkeys('AB', 'c' * 64), fixtures=dict.fromkeys('AB', 'd' * 64),
                       commits=dict.fromkeys('AB', 'b' * 40))
        traffic['contracts'] = dict.fromkeys('AB', 'p0')
        for arm in 'AB':
            if arm in no_billing:
                traffic['contracts'][arm] = 'no-billing'
                traffic['fixtures'][arm] = db_traffic.P1_FIXTURE
            else:
                traffic['fixtures'][arm] = '8aef127fc2e4f88c414c35d093556b4f17e7ad176c89b4493e0e581200fa6bec'
        before = dict(Questions=0, Sent=0, Received=0, Connections=0, Flush=0, Uptime=0)
        counts = dict(SQL=1, Sent=1, Received=1, Connect=1, Quit=0, Failed=0, Affected=0, BatchRows=0,
                      Prepare=0, Close=0, Ping=0, Turns=1)
        if not smoke:
            traffic['commits']['A'] = '1' * 40
            traffic['builds']['A'] = '2' * 64
        warmup_seconds, duration = db_traffic.durations(smoke)
        for scenario, pair, arm in db_traffic.schedule(smoke):
            warmup = self.phase(scenario, warmup_seconds, 16000)
            factor = 100 if not smoke and arm == 'A' else 1
            counts.update(SQL=factor, Received=factor, Sent=factor, Connect=factor)
            nodes = [dict(Total=counts.copy(), Rows=[dict(counts, Pool='main', Business='lease', Kind='read')])
                     for index in range(2)]
            if scenario in ('workspace', 'mixed'):
                for node in nodes[:1] if smoke else nodes:
                    node['Rows'].append(dict(counts, Pool='ranking', Business='ranking', Kind='read'))
                    node['Total'] = {key: value * 2 for key, value in counts.items()}
            size = sum(len(node['Rows']) for node in nodes) * factor
            raw = dict(Seconds=duration, Before=before.copy(), After=dict(before, Questions=size, Sent=size,
                       Received=size, Connections=size), Nodes=nodes, Checks=dict.fromkeys(counts, 0),
                       Warmup=warmup, Work=self.phase(scenario, duration, 16000 + warmup['Terminal']))
            if arm in no_billing:
                for phase in ('Warmup', 'Work'):
                    raw[phase].update(Contract='no-billing', BillingCalls=0, Queued=0, Matched=0)
            traffic['windows'].append(db_traffic.measure(raw, scenario, pair, arm, smoke))
        traffic['verdict'] = db_traffic.evaluate(traffic)
        tests = [(arm, name) for arm in ('B' if smoke else 'AB') for name in test_manifest.TRAFFIC_CALIBRATIONS]
        tests.extend(('B' if smoke else window['arm'], test_manifest.TRAFFIC_WINDOW) for window in traffic['windows'])
        runs = [dict(build=arm, test=name, phases=dict(create_database=1, drop_database=1, drop_user=1),
                     stages=[dict(name='go_tests', status='pass')],
                     tests={test_manifest.TRAFFIC_GO_PACKAGE + '/' + name: dict(status='pass')}) for arm, name in tests]
        for run, window in zip(runs[-len(traffic['windows']):], traffic['windows']):
            run['window'] = db_traffic.evidence(window, 1)
        passed = sorted(REQUIRED_SELF_TESTS) + unittest.TestLoader().getTestCaseNames(TrafficTests)
        return dict(mode='db-traffic', status='pass', cleanup='pass', mysql_storage='tmpfs', parallel=8,
                    orchestrator_passed=passed, orchestrator_count=len(passed),
                    stages=stages, traffic=traffic, go_runs=runs)

    def test_report_binds_billing_contract_to_each_build(self):
        report = self.sample_report(False, no_billing='B')
        traffic = report['traffic']
        check_db_traffic.verify_report(report)
        for contracts in (None, [], dict(A='p0'), dict(A='no-billing', B='p0'), dict(A='p0', B='unknown')):
            with self.subTest(contracts=contracts), patch.dict(traffic, contracts=contracts), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        for key in ('builds', 'fixtures', 'commits'):
            verdict = traffic['verdict'] if key == 'fixtures' else '同版基线'
            with (self.subTest(key=key), patch.dict(traffic[key], A=traffic[key]['B']),
                  patch.dict(traffic, verdict=verdict), self.assertRaises(ValueError)):
                check_db_traffic.verify_report(report)

    def test_replay_separates_removed_billing_from_retained_work(self):
        windows = self.sample_report(False, no_billing='B')['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, windows, smoke=False, no_billing='B')
        check_db_traffic.verify_report(report)
        summary = '\n'.join(check_db_traffic.markdown(report['traffic']))
        self.assertIn('A=p0，B=no-billing', summary)
        self.assertIn('非同范围调度收益', summary)
        self.assertIn('SQL/s 降幅 99.00%，双向字节降幅 99.00%', summary)

    def test_legacy_reports_still_require_p0_billing(self):
        report = self.sample_report()
        traffic = report['traffic']
        traffic['parameters']['protocol'] = 2
        del traffic['contracts']
        passed = report['orchestrator_passed']
        passed.remove('test_report_binds_billing_contract_to_each_build')
        report['orchestrator_count'] = len(passed)
        check_db_traffic.verify_report(report, True)
        window = traffic['windows'][-1]
        for changes in [dict(Queued=0, Matched=0), dict(Contract='no-billing', BillingCalls=0)]:
            with patch.dict(window['Work'], changes), self.assertRaises(ValueError):
                with patch.dict(report['go_runs'][-1], window=db_traffic.evidence(window, 1)):
                    check_db_traffic.verify_report(report)
        with patch.dict(traffic, contracts=dict.fromkeys('AB', 'no-billing')), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        traffic['parameters']['protocol'] = 3
        traffic['contracts'] = dict.fromkeys('AB', 'p0')
        with self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)

    def test_ci_traffic_requires_the_declaring_class_for_each_protocol(self):
        from check_mysql_faults import require_ci_cases
        names = set(test_manifest.self_test_cases())
        for protocol, case in (
                (2, "test_run_tests.TrafficTests.test_report_requires_consistent_stages_and_self_tests"),
                (3, "test_run_tests.TrafficTests.test_report_binds_billing_contract_to_each_build"),
                (4, "test_run_tests.TrafficTests.test_traffic_modes_are_exclusive_at_collection_and_verification"),
                (4, "test_db_traffic_views.TrafficViewTests.test_page_window_must_use_the_shared_fixture")):
            with self.subTest(protocol=protocol, case=case):
                traffic = dict(parameters=dict(protocol=protocol), contracts=dict(A="workbench", B="workbench"))
                required = check_db_traffic.required_ci_tests(traffic)
                alias = "test_run_tests.OtherTests." + case.rsplit(".", 1)[1]
                require_ci_cases(names | {alias}, required)
                with self.assertRaisesRegex(RuntimeError, case):
                    require_ci_cases((names - {case}) | {alias}, required)

    def test_report_requires_consistent_stages_and_self_tests(self):
        report = self.sample_report()
        passed = report['orchestrator_passed']
        stages = report['stages']
        for changes in [dict(orchestrator_passed=[], orchestrator_count=0), dict(orchestrator_count=1),
                        dict(orchestrator_passed=passed[:-1] + [passed[0]]),
                        dict(orchestrator_passed=sorted(REQUIRED_SELF_TESTS), orchestrator_count=len(REQUIRED_SELF_TESTS)),
                        dict(stages=stages + [dict(name='other', status='fail')]), dict(stages=stages + stages[:1]),
                        dict(stages=stages[1:])]:
            with self.subTest(keys=list(changes)), patch.dict(report, changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_smoke_evidence_requires_actual_runs_cleanup_and_recomputed_totals(self):
        report = self.sample_report()
        traffic = report['traffic']
        check_db_traffic.verify_report(report, True)
        self.assertIn('短窗诊断：不可判定', '\n'.join(check_db_traffic.markdown(traffic)))
        for target, changes in [(report, dict(cleanup='fail')), (report, dict(go_runs=report['go_runs'][1:])),
                                (report['go_runs'][0], dict(stages=[])), (traffic, dict(discarded=[None])),
                                (report['go_runs'][0], dict(phases=dict(create_database=1, drop_database=None))),
                                (traffic, dict(restored_attempts=1)), (traffic, dict(verdict='达标')),
                                (traffic, dict(windows=traffic['windows'][:-1])),
                                (traffic['windows'][0]['After'], dict(Sent=10)),
                                (traffic['comparisons']['overall']['B'], dict(bytes=0))]:
            with self.subTest(keys=list(changes)), patch.dict(target, changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report, True)

    def replay(self, directory, samples, resume=False, cleanup_error=False, smoke=True, interrupted_exit=None,
               mixed_only=False, no_billing='', views=False):
        source = TrafficViewTests().report(smoke) if views else self.sample_report(smoke, no_billing=no_billing)
        mode = ['--smoke'] if smoke else ['--baseline', 'HEAD']
        options = ['--mixed-only'] if mixed_only else ['--resume' if resume else '--checkpoint',
                                                       str(Path(directory) / 'traffic')]
        if views:
            options.append('--views')
        args = run_tests.parse_args(['db-traffic', *mode, *options])
        report = dict(mode=args.mode, parallel=args.parallel, status='pass', baseline=args.baseline)
        samples = iter(samples)

        @contextmanager
        def mysql(env, disk):
            env['RELAYGAUGE_TEST_MYSQL_STORAGE'] = 'tmpfs'
            yield None, None
            if cleanup_error:
                raise RuntimeError('清理失败')

        def events(test, process):
            def event(action, output=''):
                return json.dumps(dict(Package=test_manifest.TRAFFIC_GO_PACKAGE, Test=test, Action=action, Output=output))

            yield event('output', 'test_phase create_database 1000\n')
            if test == (test_manifest.TRAFFIC_VIEWS if views else test_manifest.TRAFFIC_WINDOW):
                window = next(samples)
                if isinstance(window, KeyboardInterrupt):
                    process.poll = lambda: interrupted_exit
                if isinstance(window, BaseException):
                    raise window
                yield event('output', 'DB_TRAFFIC ' + json.dumps(window) + '\n')
            yield event('output', 'test_phase drop_database 1000\n')
            yield event('output', 'test_phase drop_user 480\n')
            yield event('pass')

        def launch(command, **options):
            test = command[command.index('-test.run') + 1].strip('^$')
            process = SimpleNamespace(pid=12345, returncode=0, wait=lambda: 0, poll=lambda: 0,
                                      communicate=lambda timeout: ('', None))
            process.stdout = events(test, process)
            return process

        frozen = {key: source['traffic'][key] for key in ('dirty', 'commits', 'runner', 'builds', 'fixtures')}
        if views:
            frozen.update({key: source['traffic'][key] for key in ('page_fixture', 'page_clients')})
        binaries = {'A': Path('B' if smoke else 'A'), 'B': Path('B')}
        with (redirect_stdout(None), patch.object(run_tests, 'temporary_mysql', mysql),
              patch.object(run_tests, 'snapshot', return_value=()), patch.object(run_tests, 'create_table_seconds', return_value=0),
              patch.object(subprocess, 'Popen', launch), patch.object(os, 'killpg'),
              patch.object(run_tests.resource_go, 'use', return_value=nullcontext(())),
              patch.object(run_tests.evidence, 'checkpoint'),
              patch.object(run_tests, 'run_framework_tests', return_value=source['orchestrator_passed']),
              patch.object(db_traffic, 'freeze', return_value=frozen),
              patch.object(db_traffic, 'build', return_value=binaries)):
            with run_tests.measured_stage(report, 'orchestrator'):
                run_tests.execute(args, None, {}, report)
        return report

    def test_submillisecond_cleanup_survives_traffic_verification(self):
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, self.sample_report()['traffic']['windows'])
        self.assertTrue(report['go_runs'])
        for entry in report['go_runs']:
            self.assertEqual(entry['phases']['drop_user'], 0.00048)
            run_tests.evidence.verify_database_phases(entry)

    def test_no_billing_resume_preserves_contract_for_discarded_and_retained_attempts(self):
        windows = self.sample_report(no_billing='AB')['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, windows[0], KeyboardInterrupt()], no_billing='AB')
            with self.assertRaisesRegex(RuntimeError, '不匹配'):
                self.replay(directory, windows[1:], resume=True)
            report = self.replay(directory, windows[1:], resume=True, no_billing='AB')
        traffic = report['traffic']
        self.assertEqual(traffic['contracts'], dict(A='no-billing', B='no-billing'))
        self.assertEqual(traffic['restored_attempts'], 2)
        check_db_traffic.verify_report(report)
        for window, run in [(traffic['discarded'][0], report['go_runs'][-11]),
                            (traffic['windows'][-1], report['go_runs'][-1])]:
            for phase in ('Warmup', 'Work'):
                for field, value in [('BillingCalls', 1), ('BillingCalls', False), ('BillingCalls', 0.0),
                                     ('BillingCalls', None), ('Queued', 1), ('Matched', 1), ('Contract', 'p0'),
                                     ('Contract', None), ('Terminal', 1)]:
                    with self.subTest(phase=phase, field=field, value=value), patch.dict(window[phase]):
                        if value is None:
                            del window[phase][field]
                        else:
                            window[phase][field] = value
                        with patch.dict(run, window=db_traffic.evidence(window, 1)), self.assertRaises(ValueError):
                            check_db_traffic.verify_report(report)

    def test_no_billing_failure_cannot_be_resampled_or_erased_on_resume(self):
        windows = self.sample_report(no_billing='AB')['traffic']['windows']
        failed = deepcopy(windows[0])
        failed['After']['Sent'] += 1
        failed['Warmup']['BillingCalls'] = 1
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, '业务失败'):
                self.replay(directory, [failed, *windows], no_billing='AB')
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows, resume=True, no_billing='AB')

    def test_no_billing_diagnosis_reports_calls_separately(self):
        report = self.sample_report(no_billing='AB')
        report['status'] = 'fail'
        report['traffic']['windows'][-1]['Work']['BillingCalls'] = 3
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            result = subprocess.run([sys.executable, '-I', check_db_traffic.__file__, path, '--diagnose'],
                                    capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn('Work.billing', result.stdout)
        self.assertIn('主动调用(预热/采样) 0/3', result.stdout)

    def test_mixed_only_uses_original_windows_without_certifying_a_smoke_run(self):
        windows = self.sample_report()['traffic']['windows'][-4:]
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=122))
        with tempfile.TemporaryDirectory() as directory, patch.object(os, 'sched_getaffinity', return_value={1}, create=True):
            report = self.replay(directory, [retry, *windows], mixed_only=True)
            traffic = report['traffic']
            self.assertIs(traffic['mixed_only'], True)
            self.assertEqual(traffic['available_cpus'], 1)
            self.assertEqual(traffic['parameters']['plan'], [['mixed', 1, 'A'], ['mixed', 1, 'B'],
                                                            ['mixed', 2, 'B'], ['mixed', 2, 'A']])
            self.assertEqual(traffic['windows'], windows)
            self.assertEqual(len(traffic['discarded']), 1)
            self.assertEqual(traffic['verdict'], '不可判定')
            self.assertNotIn('comparisons', traffic)
            self.assertEqual([run['test'] for run in report['go_runs']],
                             [*test_manifest.TRAFFIC_CALIBRATIONS, *[test_manifest.TRAFFIC_WINDOW] * 5])
            for smoke in (False, True):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report, smoke)
            with self.assertRaisesRegex(RuntimeError, '业务失败'):
                self.replay(directory, [dict(retry, Seconds=6.000001)], mixed_only=True)
            with self.assertRaisesRegex(RuntimeError, '计量缺口'):
                self.replay(directory, [retry] * 3, mixed_only=True)

    def test_mixed_only_requires_standalone_smoke(self):
        for options in (['full'], ['db-traffic'], ['db-traffic', '--smoke', '--baseline', 'HEAD'],
                        ['db-traffic', '--smoke', '--checkpoint', 'new'], ['db-traffic', '--smoke', '--resume', 'old']):
            with self.subTest(options=options), self.assertRaises(SystemExit):
                run_tests.parse_args([*options, '--mixed-only'])

    def test_resume_cannot_replace_interrupted_business_result(self):
        windows = self.sample_report(False)['traffic']['windows']
        failed = dict(windows[30], Work=dict(windows[30]['Work'], Drained=False))
        decode = json.loads

        def interrupt_result(payload, *args, **kwargs):
            result = decode(payload, *args, **kwargs)
            if result == failed:
                raise KeyboardInterrupt
            return result

        with tempfile.TemporaryDirectory() as directory:
            with patch.object(json, 'loads', interrupt_result), self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:30], failed], smoke=False)
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows[30:], resume=True, smoke=False)

    def test_resume_cannot_erase_failed_go_window(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, 'Go'):
                self.replay(directory, [*windows[:7], RuntimeError('Go 失败')])
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows[7:], resume=True)

    def test_resume_rejects_interruption_after_go_exit(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [KeyboardInterrupt()], interrupted_exit=1)
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows, resume=True)

    def test_failed_work_stops_even_when_measurement_is_incomplete(self):
        window = self.sample_report()['traffic']['windows'][0]
        window['Work']['Drained'] = False
        for gap in (False, True):
            if gap:
                window['After']['Sent'] += 1
            with self.subTest(gap=gap), tempfile.TemporaryDirectory() as directory:
                with self.assertRaisesRegex(RuntimeError, '业务失败'):
                    self.replay(directory, [window])
                with self.assertRaisesRegex(RuntimeError, '批次'):
                    self.replay(directory, [], resume=True)

    def test_incomplete_metering_requires_new_sample(self):
        windows = self.sample_report()['traffic']['windows']
        for field in ('Total', 'Rows', 'Checks', 'Before', 'After'):
            for value in (None, -1, False):
                invalid = deepcopy(windows[0])
                node = invalid['Nodes'][0]
                counter = {'Total': node['Total'], 'Rows': node['Rows'][0]}.get(field, invalid.get(field))
                key = 'Flush' if field in ('Before', 'After') else 'Failed'
                if value is None:
                    del counter[key]
                else:
                    counter[key] = value
                with self.subTest(field=field, value=value), tempfile.TemporaryDirectory() as directory:
                    report = self.replay(directory, [invalid, *windows])
                    self.assertEqual(len(report['traffic']['discarded']), 1)
                    check_db_traffic.verify_report(report)
        invalid = deepcopy(windows[0])
        del invalid['Nodes'][0]['Total']['SQL']
        invalid['After']['Questions'] = 1
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, [invalid, *windows])
            self.assertEqual(report['traffic']['discarded'][0]['total']['SQL'], 2)
            check_db_traffic.verify_report(report)

    def test_batch_counts_require_integers_in_checkpoints_and_reports(self):
        report = self.sample_report()
        traffic = report['traffic']
        traffic['restored_attempts'] = 1
        for count in (True, 1.0):
            batch = dict(status='interrupted', attempts=count, cleanup='pass')
            with self.subTest(source='report', count=count), patch.dict(traffic, batches=[batch, *traffic['batches']]):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
            with self.subTest(source='checkpoint', count=count), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / 'traffic'
                checkpoint = db_traffic.Checkpoint(root, {}, False)
                checkpoint.begin([])
                checkpoint.save(dict(window=traffic['windows'][0], run=report['go_runs'][-10]))
                checkpoint.save(dict(end=batch))
                with self.assertRaisesRegex(RuntimeError, '批次'):
                    db_traffic.Checkpoint(root, {}, True).begin([])

    def test_resume_requires_confirmed_cleanup_for_every_batch(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, '清理失败'):
                self.replay(directory, [*windows[:2], KeyboardInterrupt()], cleanup_error=True)
            original = list(Path(directory, 'traffic').iterdir())
            with self.assertRaisesRegex(RuntimeError, '清理'):
                self.replay(directory, windows[2:], resume=True)
            self.assertCountEqual(original, Path(directory, 'traffic').iterdir())
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:2], KeyboardInterrupt()])
            report = self.replay(directory, windows[2:], resume=True)
            batches = report['traffic']['batches']
            for changes in [dict(cleanup='unverified'), dict(cleanup='fail'), dict(status='fail'), dict(attempts=1)]:
                with patch.dict(batches[0], changes), self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
            batches.pop(0)
            with self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_resume_replays_saved_attempts_and_only_collects_missing_windows(self):
        windows = self.sample_report()['traffic']['windows']
        retry = db_traffic.measure(dict(windows[0], After=dict(windows[0]['After'], Sent=3)), 'idle', 1, 'A', True)

        with tempfile.TemporaryDirectory() as directory, redirect_stdout(None):
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, *windows[:2], KeyboardInterrupt()])
            report = self.replay(directory, windows[2:], resume=True)
            check_db_traffic.verify_report(report)
            self.assertEqual(report['traffic']['restored_attempts'], 3)
            self.assertEqual(report['traffic']['discarded'], [retry])

    def test_resumed_summary_counts_attempts_not_just_valid_windows(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[3], After=dict(windows[3]['After'], Sent=122))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:3], retry, *windows[3:5], KeyboardInterrupt()])
            report = self.replay(directory, windows[5:], resume=True)
            path = Path(directory) / 'report.json'
            path.write_text(json.dumps(report))
            summary = path.with_suffix('.md')
            output = subprocess.check_output([sys.executable, '-I', check_db_traffic.__file__, path,
                                              '--markdown', summary], text=True)
            for text in (output, summary.read_text()):
                self.assertIn('有效窗 10，废弃尝试 1，累计尝试 11，恢复尝试 6，本批新增 5', text)

    def test_diagnosis_explains_failed_attempt_without_certifying_it(self):
        report = self.sample_report()
        traffic = report['traffic']
        failed = traffic['windows'][-1]
        retry = deepcopy(failed)
        retry['Checks']['Received'] = 4
        retry['After']['Sent'] += 123
        retry['gaps'] = ['Sent']
        failed['Seconds'] = 7.985128
        failed['Work'].update(DrainMS=6950, BacklogAtStop=3)
        failed['Work']['RouteWrite']['P95MS'] = 24.5
        traffic.update(discarded=[retry], errors=['private-detail'], verdict='private-verdict')
        report['status'] = 'fail'
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            command = [sys.executable, '-I', check_db_traffic.__file__, path]
            result = subprocess.run([*command, '--diagnose'], capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            for value in ('仅诊断', '废弃 mixed.2.A #1', 'Sent=+119', '记录 mixed.2.A #2', 'duration',
                          '7.985128s', '排空 6950ms', '积压 3→0', '中转/终态/入队/匹配 2/2/2/2',
                          '写入P95(ms) 1/24.5/1'):
                self.assertIn(value, result.stdout)
            self.assertNotIn('private-', result.stdout + result.stderr)
            self.assertNotIn('回放证据完整', result.stdout)
            summary = path.with_suffix('.md')
            for options in (['--markdown', summary], ['--diagnose', '--markdown', summary], ['--diagnose', '--smoke']):
                rejected = subprocess.run([*command, *options], capture_output=True)
                self.assertEqual(rejected.returncode, 2 if '--diagnose' in options else 1)
                self.assertFalse(summary.exists())

    def test_diagnosis_keeps_calibration_failure_distinct_from_sampling(self):
        report = self.sample_report()
        report.update(status='fail', go_runs=report['go_runs'][:1])
        report['traffic'].update(windows=[], errors=['private-detail'])
        del report['traffic']['restored_attempts']
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            result = subprocess.run([sys.executable, '-I', check_db_traffic.__file__, path, '--diagnose'],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            self.assertIn('最后执行：校准', result.stdout)
            self.assertIn('无窗口记录', result.stdout)
            self.assertNotIn('排空', result.stdout)
            self.assertNotIn('private-', result.stdout + result.stderr)

    def test_business_failure_cannot_be_discarded_as_gap(self):
        report = self.sample_report()
        traffic = report['traffic']
        first = traffic['windows'][0]
        retry = db_traffic.measure(dict(first, After=dict(first['After'], Sent=3)), 'idle', 1, 'A', True)
        traffic['discarded'].append(retry)
        traffic['batches'][0]['attempts'] += 1
        runs = report['go_runs']
        runs[-10]['window'] = db_traffic.evidence(first, 2)
        runs.insert(-10, dict(runs[-10], window=db_traffic.evidence(retry, 1)))
        check_db_traffic.verify_report(report, True)
        retry['Work'] = dict(retry['Work'], Drained=False)
        with self.assertRaisesRegex(ValueError, '补采'):
            check_db_traffic.verify_report(report, True)

    def test_invalid_work_types_rejected_even_in_discarded_attempts(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, [retry, *windows])
        for window, run in [(report['traffic']['discarded'][0], report['go_runs'][-11]),
                            (report['traffic']['windows'][-1], report['go_runs'][-1])]:
            for key, value in [('Drained', 'false'), ('TerminalErrors', False), ('GenerationErrors', 0.0),
                               ('Due', bool(window['Work']['Due'])), ('DrainMS', -1), ('Errors', None), ('P95MS', True)]:
                work = window['Work']
                target = work['Relay'] if key in work['Relay'] else work
                with self.subTest(key=key), patch.dict(target, {key: value}):
                    with patch.dict(run, window=db_traffic.evidence(window, 1)), self.assertRaises(ValueError):
                        check_db_traffic.verify_report(report)

    def test_same_commit_or_build_is_only_a_baseline(self):
        report = self.sample_report(False)
        traffic = report['traffic']
        check_db_traffic.verify_report(report)
        for key in ('commits', 'builds'):
            with patch.dict(traffic[key], A=traffic[key]['B']):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
                self.assertEqual(db_traffic.evaluate(traffic), '同版基线')
                with patch.dict(traffic, verdict='同版基线'):
                    check_db_traffic.verify_report(report)

    def test_go_evidence_belongs_to_the_exact_attempt(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, windows[0], KeyboardInterrupt()])
            report = self.replay(directory, windows[1:], resume=True)
        check_db_traffic.verify_report(report)
        runs = report['go_runs']
        for destination, source in [(-4, -10), (-11, -10), (-10, -11), (-2, -3)]:
            with self.subTest(slot=destination), patch.dict(runs[destination], runs[source]), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        for changes in [dict(pair=True), dict(attempt=True)]:
            with patch.dict(runs[-11]['window'], changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        with patch.dict(report['traffic']['windows'][0]['Work'], DrainMS=5), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)

    def test_views_overlay_is_not_an_ordinary_go_test_package(self):
        files = ((db_traffic.VIEW_SOURCE, test_manifest.TRAFFIC_VIEWS),
                 (db_traffic.VIEW_SOURCE, 'TestTrafficPageSlowRankingMySQL'),
                 ('internal/relaygauge/db_traffic_reads_test.go', test_manifest.TRAFFIC_READS),
                 ('internal/relaygauge/db_traffic_workload_test.go', test_manifest.TRAFFIC_WINDOW))
        definitions = ''.join(f'HEAD:{path}\0func {name}(t *testing.T) {{}}\n' for path, name in files)
        with patch.object(run_tests.evidence, 'git', return_value=definitions):
            actual = run_tests.evidence.expected_go('full', None, SimpleNamespace(commit='HEAD'))
            race = run_tests.evidence.expected_go('race', None, SimpleNamespace(commit='HEAD'))
        prefix = test_manifest.TRAFFIC_GO_PACKAGE + '/'
        self.assertEqual(actual, {prefix + name for _, name in files[2:]})
        self.assertEqual(race, {prefix + name for _, name in files})
        self.assertIsNone(run_tests.evidence.expected_skip(prefix + 'TestTrafficPageSlowRankingMySQL', 'race', ()))
        self.assertEqual(run_tests.evidence.expected_skip(prefix + test_manifest.TRAFFIC_VIEWS, 'race', ()), 'benchmark')
        self.assertIsNone(run_tests.evidence.expected_skip(prefix + test_manifest.TRAFFIC_VIEWS, 'db-traffic', ()))

    def test_race_mounts_page_regressions_without_filtering_the_package(self):
        with tempfile.TemporaryDirectory() as directory, redirect_stdout(None), patch.object(run_tests, 'execute_go') as go:
            run_tests.run_go(run_tests.parse_args(['race']), {'TMPDIR': directory}, None, {})
            command = go.call_args.args[0]
            self.assertIn('-race', command)
            self.assertFalse(any(arg.startswith(('-run', '-skip')) for arg in command))
            overlay, = [Path(arg.split('=', 1)[1]) for arg in command if arg.startswith('-overlay=')]
            files = json.loads(overlay.read_text())['Replace']
            target = Path(test_manifest.TRAFFIC_PACKAGE).resolve() / 'db_traffic_views_test.go'
            self.assertEqual(Path(files[str(target)]).read_bytes(), Path(db_traffic.VIEW_SOURCE).read_bytes())

    def test_race_shard_uses_overlay_execution_package(self):
        fixture = 'TestTrafficPageEvidence'
        name = f'{test_manifest.TRAFFIC_GO_PACKAGE}/{fixture}'
        plan = dict(mode='race', role='race', executor=ci_go.shard_owners("race", [name])[name])
        with (patch.object(ci_go, 'compile_scope', return_value={test_manifest.TRAFFIC_GO_PACKAGE: 'pass'}),
              patch.object(ci_go, 'Snapshot'),
              patch.object(ci_go, 'go_declarations', return_value=[(db_traffic.VIEW_SOURCE, fixture)])):
            ci_go.assign(plan)
        self.assertEqual(plan['test_filters'], {test_manifest.TRAFFIC_PACKAGE: [fixture]})

    def test_pool_experiments_are_not_ordinary_or_formal_runs(self):
        self.assertTrue(run_tests.parse_args(['db-traffic', '--pools', '--preflight']).pools)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'pools.json'
            for extra in (['full'], ['db-traffic', '--formal'], ['db-traffic', '--views'],
                          ['db-traffic', '--reads'], ['db-traffic', '--baseline', 'HEAD'],
                          ['db-traffic', '--smoke', '--mixed-only']):
                with self.subTest(extra=extra), self.assertRaises(SystemExit):
                    run_tests.parse_args([*extra, '--pools', '--report', str(path)])
            with self.assertRaises(run_tests.evidence.Rejected):
                run_tests.evidence.verify_traffic(dict(traffic=dict(parameters=dict(protocol='pools-1'))))
            path.write_text(json.dumps(TrafficViewTests().report(True)))
            for flags, code in [([], 1), (['--reads'], 2), (['--views'], 2), (['--diagnose'], 2)]:
                result = subprocess.run([sys.executable, '-I', '-B', check_db_traffic.__file__,
                                         '--pools', str(path), *flags], capture_output=True, text=True)
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertNotIn('Traceback', result.stderr)

    def test_traffic_modes_are_exclusive_at_collection_and_verification(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'views.json'
            for args in (['--preflight'], ['--smoke', '--report', str(path)]):
                with self.assertRaises(SystemExit):
                    run_tests.parse_args(['db-traffic', '--views', '--reads', *args])
            views = TrafficViewTests().report(True)
            for protocol in (4, 'reads-2'):
                with self.assertRaises(run_tests.evidence.Rejected):
                    run_tests.evidence.verify_traffic(dict(baseline=None, traffic=dict(parameters=dict(protocol=protocol))))
            path.write_text(json.dumps(views))
            command = [sys.executable, '-I', '-B', check_db_traffic.__file__, '--smoke', str(path)]
            for flags, code in [([], 1), (['--views'], 0), (['--reads'], 1), (['--views', '--reads'], 2)]:
                result = subprocess.run([*command, *flags], capture_output=True, text=True)
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertNotIn('Traceback', result.stderr)

    def test_weighted_report_binds_workbench_trajectory_only_to_new_fixture(self):
        report = self.sample_report(False, no_billing='AB')
        traffic = report['traffic']
        traffic.update(fixtures={'A': db_traffic.P3_FIXTURE, 'B': 'b' * 64},
                       contracts={'A': 'current', 'B': 'workbench'}, parameters=db_traffic.parameters(False, 8, workbench=True))
        for window, run in zip(traffic['windows'], report['go_runs'][-50:]):
            contract = traffic['contracts'][window['arm']]
            for phase, count in [('Warmup', 192), ('Work', 480)]:
                window[phase]['Contract'] = contract
                if contract == 'workbench' and window['scenario'] in ('workspace', 'mixed'):
                    window[phase]['Workspace'].update(Started=count, Completed=count)
            run['window'] = db_traffic.evidence(window, 1)
        check_db_traffic.verify_report(report)
        self.assertIn('同一实时节点范围', db_traffic.contract_summary(traffic))
        # 7d0ddc7 removed priceWake initialization without changing the reading schedule.
        fixtures = {'A': '1694fe22acc9de3a6a910b1f668e885269c76d398d1da37b852cd542cecb4878',
                    'B': '6a4f79e0bf007f327a27fa793586dad47b555ffadacae621bb881e8647e3fb25'}
        with patch.dict(traffic, fixtures=fixtures):
            check_db_traffic.verify_report(report)
            with patch.dict(traffic['contracts'], A='workbench'), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        with patch.dict(traffic, parameters=db_traffic.parameters(False, 8)), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        with patch.dict(traffic, page_clients={}), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        with self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)

    def test_workbench_trajectory_preserves_viewing_and_both_scope_guards(self):
        report = self.sample_report(True, no_billing='AB')['traffic']
        window = next(row for row in report['windows'] if row['scenario'] == 'mixed')
        for phase in ('Warmup', 'Work'):
            window[phase]['Contract'] = 'workbench'
        self.assertIn('Work.workload', db_traffic.validate_work(window, True, 'workbench'))
        for phase in ('Warmup', 'Work'):
            window[phase]['Workspace'].update(Started=10, Completed=10)
        self.assertEqual(db_traffic.validate_work(window, True, 'workbench'), [])
        self.assertEqual(db_traffic.expected('mixed', 300, 'workbench'), (592, 480, 2, 1, 300000))
        self.assertEqual(db_traffic.build_contracts({'A': db_traffic.P3_FIXTURE, 'B': 'b' * 64}),
                         {'A': 'current', 'B': 'workbench'})
        window['Nodes'][1]['Rows'][0]['Business'] = 'progress'
        window['Work']['BillingCalls'] = 1
        window['Warmup']['WatchMS'] -= 1
        errors = db_traffic.validate_work(window, True, 'workbench')
        self.assertEqual(set(errors), {'node.1.progress', 'Work.billing', 'Warmup.workload'})

    def test_current_scope_requires_no_progress_queries_and_proven_quiet_nodes(self):
        window = self.sample_report(True, no_billing='AB')['traffic']['windows'][0]
        for phase in ('Warmup', 'Work'):
            window[phase]['Contract'] = 'current'
        self.assertEqual(db_traffic.validate_work(window, True, 'current'), [])
        node = window['Nodes'][1]
        node['Rows'][0]['Business'] = 'progress'
        self.assertIn('node.1.progress', db_traffic.validate_work(window, True, 'current'))
        node.update(Total=dict.fromkeys(db_traffic.COUNTS, 0), Rows=[])
        window['After'].update(Questions=1, Sent=1, Received=1, Connections=1)
        def gaps():
            return db_traffic.measure(window, 'idle', 1, 'B', True)['gaps']
        self.assertIn('node.1.main', gaps())
        window['MainReady'] = [True, True]
        self.assertEqual(gaps(), [])
        window['Work']['Contract'] = 'no-billing'
        self.assertIn('node.1.main', gaps())

    def test_pool_coverage_matches_work_assigned_to_each_node(self):
        for smoke, scenario, index, pool in [(True, 'idle', 1, 'main'), (True, 'workspace', 0, 'ranking'),
                                            (False, 'mixed', 1, 'ranking'), (False, 'relay', 0, 'main')]:
            report = self.sample_report(smoke)
            traffic = report['traffic']
            check_db_traffic.verify_report(report)
            windows = traffic['windows']
            position = next(offset for offset, item in enumerate(windows) if item['scenario'] == scenario)
            window = windows[position]
            rows = window['Nodes'][index]['Rows']
            row = next(item for item in rows if item['Pool'] == pool)
            row['Pool'] = 'ranking' if pool == 'main' else 'main'
            report['go_runs'][position - len(windows)]['window'] = db_traffic.evidence(window, 1)
            traffic['verdict'] = db_traffic.evaluate(traffic)
            with self.subTest(scenario=scenario), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_paired_verdict_rejects_incomplete_measurement_and_lost_work(self):
        traffic = self.sample_report(False)['traffic']
        windows = traffic['windows']

        def verdict():
            return db_traffic.evaluate(dict(traffic, errors=[]))

        self.assertEqual(verdict(), '整体及空闲流量达标')
        candidate = next(window for window in windows if window['arm'] == 'B' and window['scenario'] == 'mixed')
        with patch.dict(candidate, gaps=['Questions']):
            self.assertEqual(verdict(), '不可判定')
        with patch.dict(candidate, Nodes=[candidate['Nodes'][0], dict(Total={}, Rows=[])]):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate, Seconds=302, gaps=['duration']):
            self.assertIn('duration', db_traffic.validate_work(candidate, False, 'p0'))
            self.assertEqual(verdict(), '业务失败')
        unrelated = next(window for window in windows if window['arm'] == 'A' and
                         window['scenario'] == 'mixed' and window['pair'] != candidate['pair'])
        unrelated['Work']['StartWrite']['P95MS'] = 5
        with patch.dict(candidate['Work']['StartWrite'], P95MS=1.2):
            self.assertEqual(verdict(), 'P95 回归')
        with patch.dict(candidate['Work'], Queued=0, Matched=0):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate['Warmup']['Relay'], Errors=1):
            self.assertEqual(verdict(), '业务失败')

    def test_incomplete_pairs_and_missing_work_never_pass(self):
        traffic = dict(windows=[], smoke=False, paired_versions=True, errors=[])
        self.assertEqual(db_traffic.evaluate(traffic), '不可判定')
        self.assertEqual(db_traffic.expected('mixed', 300), (592, 540, 2, 1, 300000))
        self.assertEqual(db_traffic.expected('idle', 300), (0, 0, 0, 0, 0))

    def test_business_failure_cannot_hide_behind_traffic_reduction(self):
        operations = dict(Started=1, Completed=1, Errors=0, P95MS=1)
        work = {key: operations for key in db_traffic.OPERATIONS}
        work.update(Terminal=1, TerminalErrors=0, GenerationErrors=0, Generated=1, Due=1,
                    Drained=True, BacklogBefore=0, BacklogAfter=0, BacklogAtStop=0, DrainMS=0)
        self.assertFalse(db_traffic.failures(work))
        for key, value in [('Terminal', 0), ('BacklogAfter', 1), ('Drained', False), ('Generated', 0),
                           ('Workspace', dict(operations, Errors=1))]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.failures(dict(work, **{key: value})))

    def test_aggregate_first_instead_of_averaging_reductions(self):
        def window(arm, count):
            return dict(Seconds=300, total=dict(SQL=count, Sent=count, Received=0), Nodes=[], arm=arm)
        result = db_traffic.compare([window('A', 900), window('A', 100), window('B', 300), window('B', 100)])
        self.assertAlmostEqual(result['sql']['reduction'], .6)
        self.assertAlmostEqual(result['bytes']['reduction'], .6)

    def test_traffic_schedule_and_totals(self):
        plan = list(db_traffic.schedule(False))
        self.assertEqual(len(plan), 50)
        self.assertEqual([arm for scenario, pair, arm in plan if scenario == 'idle'][:4], ['A', 'B', 'B', 'A'])
        self.assertEqual(sum(scenario == 'mixed' for scenario, _, _ in plan), 20)
        self.assertEqual(db_traffic.change(0, 20), {'added': 20})
        self.assertAlmostEqual(db_traffic.change(1000, 400)['reduction'], .6)

    def test_server_disagreement_and_reset_are_not_passes(self):
        before = dict(Questions=10, Received=100, Sent=50, Connections=5, Flush=2, Uptime=1)
        after = dict(Questions=15, Received=150, Sent=90, Connections=6, Flush=2, Uptime=301)
        measured = dict(SQL=4, Quit=1, Sent=50, Received=40, Connect=1)
        self.assertFalse(db_traffic.gaps(before, after, measured))
        for key, value in [('Flush', 3), ('Uptime', 0), ('Questions', 14), ('Received', 90), ('Sent', 91)]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.gaps(before, {**after, key: value}, measured))


class MySQLLifecycleTests(unittest.TestCase):
    def setUp(self):
        parent = next(path for path in (tempfile.gettempdir(), "/tmp", "/var/tmp", "/dev/shm")
                      if os.access(path, os.W_OK | os.X_OK) and not os.statvfs(path).f_flag & os.ST_NOEXEC)
        directory = tempfile.TemporaryDirectory(dir=parent)
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        binary = self.root / "mysqld"
        binary.write_text(f"#!{sys.executable}\n" + '''
import signal, socket, sys, time
from pathlib import Path

options = dict(arg.split("=", 1) for arg in sys.argv if "=" in arg)
if "--log-error" in options:
    Path(options["--log-error"]).write_bytes(b"x" * 262144)
else:
    sys.stderr.buffer.write(b"x" * 262144)
if "--initialize-insecure" in sys.argv:
    if Path(__file__).with_name("stall").exists():
        time.sleep(5)
    sys.exit(0)

def stop(signum, frame):
    time.sleep(0.1)
    if Path(options["--datadir"]).is_dir():
        Path(__file__).with_name("stopped").touch()
    sys.exit(0)

signal.signal(signal.SIGTERM, signal.SIG_IGN if Path(__file__).with_name("ignore").exists() else stop)
server = socket.socket(socket.AF_UNIX)
# 入口以 socket 文件出现为就绪事件，监听成功后再原子发布。
path = Path(options["--socket"])
pending = path.with_name("pending")
server.bind(str(pending))
server.listen()
pending.rename(path)
time.sleep(5)
''')
        binary.chmod(0o700)
        self.env = {"PATH": str(self.root)}
        storage = patch.object(run_tests, "storage_root", return_value=(self.root, "磁盘"))
        storage.start()
        self.addCleanup(storage.stop)
        client = patch.object(run_tests, "mysql")
        client.start()
        self.addCleanup(client.stop)
        output = patch("builtins.print")
        output.start()
        self.addCleanup(output.stop)

    def test_repeated_interrupt_waits_before_removing_directory(self):
        previous = signal.signal(signal.SIGTERM, run_tests.interrupt)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        terminate = run_tests.MySQLProcess.terminate

        def interrupt_shutdown(process):
            terminate(process)
            os.kill(os.getpid(), signal.SIGTERM)

        with patch.object(run_tests.MySQLProcess, "terminate", interrupt_shutdown), self.assertRaises(KeyboardInterrupt):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                os.kill(os.getpid(), signal.SIGTERM)
        self.assertTrue((self.root / "stopped").exists())
        self.assertFalse(Path(f"/proc/{pid}").exists())
        self.assertFalse(data.parent.exists())

    def test_error_flood_does_not_create_disk_log(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                run_tests.temporary_mysql(self.env, True) as (data, pid):
            self.assertFalse((data.parent / "mysqld.log").exists())
        self.assertEqual(instance.tail, b"x" * 2000)

    def test_diagnostics_only_emit_error_codes(self):
        def fail(instance, *args):
            instance.tail = b"[MY-010119] synthetic private detail"
            raise RuntimeError("fixture")

        with patch.object(run_tests, "initialize_mysql", fail), patch("builtins.print") as output, \
                self.assertRaisesRegex(RuntimeError, "fixture"), run_tests.temporary_mysql(self.env, True):
            self.fail("初始化失败后不应继续")
        output.assert_called_once_with("临时 MySQL 错误码:", "MY-010119", file=sys.stderr)

    def test_interrupts_deferred_through_pid_handoff(self):
        receive_pid = run_tests.MySQLProcess.receive_pid
        masks = []

        def receive(process):
            receive_pid(process)
            masks.append(signal.pthread_sigmask(signal.SIG_BLOCK, set()))

        with patch.object(run_tests.MySQLProcess, "receive_pid", receive), run_tests.temporary_mysql(self.env, True):
            self.assertEqual(len(masks), 2)
            self.assertTrue(all({signal.SIGINT, signal.SIGTERM, signal.SIGHUP} <= mask for mask in masks))

    def test_shutdown_timeout_kills_and_reaps_before_cleanup(self):
        (self.root / "ignore").touch()
        instance = run_tests.MySQLProcess()
        wait = subprocess.Popen.wait
        killed = []

        def timeout_shutdown(process, timeout=None):
            if timeout == 20:
                killed.append(process)
                raise subprocess.TimeoutExpired(process.args, timeout)
            return wait(process, timeout)

        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                patch.object(subprocess.Popen, "wait", timeout_shutdown), self.assertRaises(subprocess.TimeoutExpired):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                started = time.monotonic()
        self.assertLess(time.monotonic() - started, 3)
        self.assertEqual(instance.tail, b"x" * 2000)
        self.assertEqual(killed[0].returncode, 0)
        self.assertFalse(Path(f"/proc/{pid}").exists())
        self.assertFalse(data.parent.exists())

    def test_unconfirmed_exit_preserves_directory(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                patch.object(instance, "shutdown_confirmed", return_value=False), \
                self.assertRaisesRegex(RuntimeError, "保留本轮目录"):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                pass
        self.assertTrue(data.is_dir())

    def test_stalled_guard_is_reaped_without_disk_retry(self):
        (self.root / "stall").touch()
        wait = subprocess.Popen.wait
        stalled = []

        def shorten_timeout(process, timeout=None):
            if timeout == 60 and not stalled:
                process.send_signal(signal.SIGSTOP)
                os.waitpid(process.pid, os.WUNTRACED)
                stalled.append(process)
            if stalled and process is stalled[0] and timeout in (60, 10):
                timeout = 0.2
            return wait(process, timeout)

        try:
            with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                    patch.object(subprocess.Popen, "wait", shorten_timeout), self.assertRaises(RuntimeError):
                with run_tests.temporary_mysql(self.env, False):
                    self.fail("清理超时不能回退到磁盘")
            self.assertIsNotNone(stalled[0].poll())
            self.assertFalse(list(self.root.glob("relaygauge-test-*")))
        finally:
            for guard in stalled:
                guard.kill()
                guard.wait(timeout=3)

    def test_stopped_guard_before_pid_handoff_processes_disconnect(self):
        launch = subprocess.Popen
        wait = launch.wait
        guards = []

        def pause_before_handoff(*args, **kwargs):
            guard = launch(*args, **kwargs)
            guards.append(guard)
            guard.send_signal(signal.SIGSTOP)
            os.waitpid(guard.pid, os.WUNTRACED)
            return guard

        try:
            with patch.object(launch, "wait", lambda proc, timeout=None: wait(proc, 0.1 if timeout == 10 else timeout)), \
                    patch.object(subprocess, "Popen", pause_before_handoff), patch("select.select", return_value=([], [], [])), \
                    self.assertRaises(RuntimeError), run_tests.temporary_mysql(self.env, True):
                self.fail("PID 未交接不能启动测试")
            self.assertEqual(guards[0].poll(), 0)
            self.assertFalse(list(self.root.glob("relaygauge-test-*")))
        finally:
            for guard in guards:
                guard.send_signal(signal.SIGCONT)
                guard.wait(timeout=3)

    def test_unexpected_clean_exit_fails(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                self.assertRaisesRegex(RuntimeError, "异常退出"):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                os.kill(pid, signal.SIGTERM)
                instance.guard.wait(timeout=3)
        self.assertFalse(data.parent.exists())

    def test_guard_interruption_reaps_server(self):
        for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            instance = run_tests.MySQLProcess()
            with self.subTest(signal=signum), patch.object(run_tests, "MySQLProcess", return_value=instance), \
                    self.assertRaisesRegex(RuntimeError, "异常退出"):
                with run_tests.temporary_mysql(self.env, True) as (data, pid):
                    instance.guard.send_signal(signum)
                    instance.guard.wait(timeout=3)
                    self.assertFalse(Path(f"/proc/{pid}").exists())

    def test_tmpfs_directory_full_retries_on_disk(self):
        create = tempfile.mkdtemp
        with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                patch.object(tempfile, "mkdtemp", side_effect=[OSError(errno.ENOSPC, "full"), create(dir=self.root)]), \
                run_tests.temporary_mysql(self.env, False):
            self.assertEqual(self.env["RELAYGAUGE_TEST_MYSQL_STORAGE"], "磁盘")

    def test_interrupted_go_cleanup_removes_readonly_fixture_without_following_links(self):
        work = self.root / "work"
        package = work / "fixture"
        package.mkdir(parents=True)
        (package / "file").touch()
        outside = self.root / "external"
        outside.mkdir()
        (outside / "keep").touch()
        (package / "link").symlink_to(outside)
        outside.chmod(0o500)
        package.chmod(0o500)
        try:
            run_tests.remove_mysql_directory(work)
            self.assertFalse(work.exists())
            self.assertTrue((outside / "keep").is_file())
            self.assertEqual(outside.stat().st_mode & 0o777, 0o500)
        finally:
            outside.chmod(0o700)
            if package.exists():
                package.chmod(0o700)

    def test_tmpfs_failed_cleanup_prevents_disk_start(self):
        with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                patch.object(run_tests, "initialize_mysql", side_effect=[False, True]), \
                patch("shutil.rmtree", side_effect=OSError(errno.EIO, "fixture")), self.assertRaises(OSError):
            with run_tests.temporary_mysql(self.env, False):
                self.fail("原目录尚未清理就启动了磁盘实例")
        self.assertEqual(self.env["RELAYGAUGE_TEST_MYSQL_STORAGE"], "tmpfs")

    def run_checker(self, setup, phase="guard", disk=True):
        client = self.root / "mysql"
        client.write_text(f"#!{sys.executable}\n" + '''
import os, socket, sys
sql = sys.stdin.read()
if "@@hostname" in sql:
    print(socket.gethostname(), sys.argv[sys.argv.index("-S")+1], "fixture",
          sys.argv[-1]+"@localhost", os.environ["TMPDIR"]+"/data", "1", sep="\\t")
elif "@@log_error" in sql:
    print("stderr")
''')
        client.chmod(0o700)
        script = '''
import os, sys, signal, time, run_tests, test_mysql_lifecycle as faults
from pathlib import Path
root = Path(sys.argv[1])
run_tests.storage_root = lambda disk: (root, "磁盘")
''' + setup + f"\nfaults.check({phase!r}, {disk!r})"
        return subprocess.run([sys.executable, "-c", script, str(self.root)], env=self.env,
                              cwd=Path(__file__).parent, capture_output=True, text=True, timeout=15)

    def test_fault_diagnostics_are_classified_and_redacted(self):
        for fault, code in [('RuntimeError("private-marker")', 'UNEXPECTED'),
                            ('ProcessLookupError()', 'PROCESS_EXITED_EARLY'),
                            ('faults.Fault(faults.Code.STOP_TIMEOUT)', 'STOP_TIMEOUT')]:
            result = self.run_checker(f'''
def fail(*args):
    raise {fault}
faults.run_victim = fail
''', phase="initialize")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(code, result.stderr)
            self.assertNotIn('private-marker', result.stderr)
        self.assertEqual(faults.fault_code(TimeoutError()), faults.Code.RECOVERY_TIMEOUT)

    def test_guard_recovery_deadline_starts_at_injection(self):
        result = self.run_checker('''
parent = os.getpid()
clock = time.monotonic
time.monotonic = lambda: clock() - (6 if os.getpid() != parent else 0)
''')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("回收超时", result.stderr)
        self.assertIn("RECOVERY_TIMEOUT", result.stderr)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_faults_cannot_silently_change_storage(self):
        result = self.run_checker("", disk=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("介质", result.stderr)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_checker_rejects_silently_skipped_directory_cleanup(self):
        result = self.run_checker("import shutil; shutil.rmtree = lambda path: None", phase="running")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("目录残留", result.stderr)

    def test_interrupted_final_cleanup_cannot_issue_success(self):
        result = self.run_checker('''
import shutil
signal.pthread_sigmask(signal.SIG_BLOCK, run_tests.INTERRUPTS)
remove = shutil.rmtree
def interrupt_cleanup(path):
    remove(path)
    if Path(path).name.startswith("rg-fault-"):
        os.kill(os.getpid(), signal.SIGHUP)
shutil.rmtree = interrupt_cleanup
''')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("故障注入通过", result.stdout)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_interrupted_checker_removes_private_directory(self):
        for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            with self.subTest(signum=signum):
                result = self.run_checker(f'''
fork = os.fork
def interrupt_at_fork():
    os.kill(os.getpid(), {int(signum)})
    return fork()
os.fork = interrupt_at_fork
''')
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_killed_runner_does_not_leave_running_server(self):
        runner = '''
import os, signal, sys, run_tests
from pathlib import Path
root = Path(sys.argv[1])
run_tests.storage_root = lambda disk: (root, "磁盘")
run_tests.mysql = lambda *args, **kwargs: None
with run_tests.temporary_mysql({"PATH": str(root)}, True) as (data, pid):
    (root / "server.pid").write_text(str(pid))
    os.kill(os.getpid(), signal.SIGKILL)
'''
        result = subprocess.run([sys.executable, "-c", runner, str(self.root)], cwd=Path(__file__).parent,
                                env=self.env, stdout=subprocess.DEVNULL, timeout=10)
        self.assertEqual(result.returncode, -signal.SIGKILL)
        pid = int((self.root / "server.pid").read_text())
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            if not Path(f"/proc/{pid}").exists():
                return
            time.sleep(0.02)
        self.fail("编排器被强杀后临时实例仍在运行")


class FaultInjectionTests(unittest.TestCase):
    def test_completed_initialization_is_not_a_successful_injection(self):
        with tempfile.TemporaryDirectory() as work, subprocess.Popen(
                [sys.executable, "-c", "pass", "--initialize-insecure"]) as server:
            root = Path(work)
            data = root / "data"
            data.mkdir()
            (data / "started").touch()
            descriptor = run_tests.pidfd_call("pidfd_open", server.pid, 0)
            self.addCleanup(os.close, descriptor)
            os.waitid(os.P_PID, server.pid, os.WEXITED | os.WNOWAIT)
            instance = SimpleNamespace(pid=server.pid, pidfd=descriptor)
            with patch.object(Path, "read_bytes", return_value=b"--initialize-insecure\0"), \
                    patch("os.kill") as kill, self.assertRaises(RuntimeError):
                faults.inject(root, "initialize", instance, data)
            kill.assert_not_called()
            self.assertFalse((root / "injection.json").exists())


class ArgumentTests(unittest.TestCase):
    def test_default_and_explicit_parallelism(self):
        self.assertEqual(run_tests.parse_args(["full"]).parallel, 8)
        for count in (1, 2, 4, 8):
            with self.subTest(count=count):
                args = run_tests.parse_args(["full", "--parallel", str(count)])
                self.assertEqual(args.parallel, count)


class TestOwnershipTests(unittest.TestCase):
    def test_race_manifest_entries_exist_in_go_sources(self):
        from runner_evidence import Snapshot, go_declarations
        names = {name for _, name in go_declarations(["./..."], Snapshot("HEAD"), historical=False)}
        self.assertFalse(test_manifest.RACE_TESTS - names)

    def test_representative_scenarios_have_one_owner(self):
        owners = {
            "TestRelaySyncManagementConcurrencyMySQL": "race",
            "TestNodeConfigConcurrentFieldsMySQL": "race",
            "TestLocalWorkspaceMySQL": "accept",
            "TestDBTrafficWindowMySQL": "traffic",
            "TestDBTrafficViewsMySQL": "traffic",
            "TestAstraCLI": "full",
            "TestGroupMultiplierValidationAndJSONDefaults": "quick",
            "TestRelaySyncManagedCheckpointMySQL": "full",
        }
        for name, expected in owners.items():
            with self.subTest(name=name):
                self.assertEqual(test_manifest.test_owner(name), expected)
        self.assertEqual(test_manifest.test_owner("TestRelaySyncManagementConcurrencyMySQL"),
                         test_manifest.test_owner("TestNodeConfigConcurrentFieldsMySQL"))

    def test_mysql_shards_balance_slow_cases_and_rebuild_the_same_inventory(self):
        package = test_manifest.TRAFFIC_PACKAGE
        heavy = ["TestGenerationFingerprintRelayParityMySQL", "TestNodeConfigMySQL",
                 "TestFingerprintReviewAdmissionMySQL"]
        names = heavy + [f"TestFixture{i}MySQL" for i in range(80)]
        def groups(items):
            plan = dict(role="full", executor=None, test_filters={package: items},
                        go_packages={test_manifest.TRAFFIC_GO_PACKAGE: "pass", "relaygauge/cmd/example": "skip"})
            return [set(ci_go.partition(plan, i)["test_filters"][package])
                    for i in range(test_manifest.CI_SHARD_COUNT)]

        shards = groups(names)
        self.assertEqual(groups(names[::-1]), shards)
        self.assertCountEqual([name for shard in shards for name in shard], names)
        self.assertTrue(all(len(shard.intersection(heavy)) <= 1 for shard in shards))
        self.assertLess(len(shards[0]), max(map(len, shards[1:])))
        with patch.object(run_tests.evidence, "go_declarations",
                          return_value=[("internal/relaygauge/sample_test.go", name) for name in names]):
            for index, shard in enumerate(shards):
                expected = run_tests.evidence.expected_go("full", None, None, ci=True, executor=index)
                self.assertEqual(expected, {test_manifest.TRAFFIC_GO_PACKAGE + "/" + name for name in shard})

    def test_full_instance_groups_require_exact_commands_tests_and_cleanup(self):
        names = ["TestSharedWorkspaceLoginProcessesMySQL", "TestNodeConfigMySQL",
                 "TestNexoTokenRestrictedSyncMySQL"] + [f"TestFixture{i}MySQL" for i in range(60)]
        package = test_manifest.TRAFFIC_GO_PACKAGE
        ci = dict(role="full", mode="full", parallel=4, executor=1, go_packages={package: "pass"},
                  test_filters={test_manifest.TRAFFIC_PACKAGE: names})
        groups = ci_go.instance_groups(ci)
        self.assertEqual(len(groups), 3)
        self.assertCountEqual(sum(groups, []), names)
        self.assertTrue(all(len(set(names[:3]).intersection(group)) == 1 for group in groups))
        self.assertFalse(ci_go.instance_groups(dict(ci, executor=None)))
        self.assertFalse(ci_go.instance_groups(dict(ci, role="quick")))
        self.assertFalse(ci_go.instance_groups(dict(ci, test_filters={test_manifest.TRAFFIC_PACKAGE: names[:2]})))
        def stage(name, start, finish):
            return dict(name=name, started_at=f"2026-01-01T00:00:{start:02d}.000Z",
                        finished_at=f"2026-01-01T00:00:{finish:02d}.000Z", duration_seconds=finish - start,
                        status="pass")

        parts = []
        for index, group in enumerate(groups):
            started = [package + "/" + name for name in group]
            phases = dict(create_database=1, drop_database=1, drop_user=1)
            tests = {key: dict(status="pass", seconds=3, phases=phases) for key in started}
            part = dict(go_commands=[ci_go.instance_command(ci, group)], go_packages=ci["go_packages"],
                        go_cached=[], go_parallel=4, go_exit=0, go_seconds=3, shuffle_seeds={},
                        go_started=started, tests=tests, phases=dict.fromkeys(phases, len(group)),
                        create_table_seconds=1)
            if index:
                part.update(mysql_storage="tmpfs", mysql_identity="pass", mysql_inventory="pass", cleanup="pass",
                            stages=[stage("mysql_lifecycle", 1, 8), stage("mysql_startup", 1, 3),
                                    stage("mysql_cleanup", 6, 8)])
            parts.append(part)
        report = dict(mode="full", parallel=4, optional_inputs=[], shuffle=False, mysql_storage="tmpfs",
                      preflight={"mysql_storage": {"storage": "tmpfs"}}, mysql_partitions=parts,
                      go_build=["go", "test", "-trimpath", "-c", "-o", "<shard.test>", test_manifest.TRAFFIC_PACKAGE],
                      stages=[stage("go_tests", 0, 9)])
        report.update(ci_go.merge_instances(parts))
        expected = set(report["go_started"])
        ci_go.verify_execution(report, ci, expected)
        for target, key, wrong in ((report, "go_build", []), (parts[1], "mysql_inventory", "fail"), (parts[1], "cleanup", "unverified"),
                                   (parts[1], "mysql_identity", "unverified"), (parts[2], "go_cached", [package]),
                                   (parts[0], "cleanup", "pass"), (parts[1], "stages", []),
                                   (parts[1]["stages"][2], "status", "fail"),
                                   (parts[2]["stages"][0], "finished_at", "2026-01-01T00:00:10.000Z"),
                                   (parts[1], "go_commands", parts[0]["go_commands"]),
                                   (parts[0], "go_exit", 1), (parts[2], "go_started", parts[1]["go_started"]),
                                   (report, "tests", parts[0]["tests"]), (report, "mysql_partitions", parts[1:])):
            with self.subTest(key=key), patch.dict(target, {key: wrong}), self.assertRaises(run_tests.evidence.Rejected):
                ci_go.verify_execution(report, ci, expected)

    def test_full_shard_build_failure_cannot_fall_back_or_launch_other_instances(self):
        package = test_manifest.TRAFFIC_GO_PACKAGE
        names = [f"TestFixture{i}MySQL" for i in range(90)]
        plan = dict(role="full", mode="full", parallel=4, executor=None,
                    test_filters={test_manifest.TRAFFIC_PACKAGE: names},
                    go_packages={package: "pass", "relaygauge/cmd/example": "skip"})
        ci = ci_go.partition(plan, 1)
        self.assertEqual(ci["go_packages"], {package: "pass"})
        self.assertEqual(ci_go.commands(dict(plan, role="quick", mode="quick"))[0][-1], "./...")
        args = run_tests.parse_args(["full"])
        env = dict(TMPDIR="fixture")
        failure = subprocess.CalledProcessError(1, ci_go.build_command("private"))
        with patch.object(run_tests, "can_split_mysql", return_value=True) as resources, \
                patch.object(subprocess, "run", side_effect=failure) as build, \
                patch.object(run_tests, "database") as database, patch.object(run_tests, "execute_go") as run:
            with self.assertRaisesRegex(RuntimeError, "^分片 Go 测试编译失败$"):
                run_tests.run_go(args, env, None, dict(ci=ci))
            build.assert_called_once()
            database.assert_not_called()
            run.assert_not_called()
            resources.return_value = False
            run_tests.run_go(args, env, None, dict(ci=ci))
            build.assert_called_once()
            run.assert_called_once()
            self.assertEqual(run.call_args.args[0][-1], test_manifest.TRAFFIC_PACKAGE)
            self.assertEqual(run.call_args.args[0], ci_go.commands(ci)[0])

    def test_full_instance_failure_waits_for_cleanup_and_cancels_active_commands(self):
        groups = [["TestAMySQL"], ["TestBMySQL"], ["TestCMySQL"]]
        ci = dict(mode="full", role="full", parallel=4)
        ready = threading.Barrier(len(groups), timeout=5)
        cleaned = set()
        killed = threading.Event()

        @contextmanager
        def database(mode, env, part):
            self.assertNotIn("PELICAN_TEST_MYSQL_SOCKET", env)
            self.assertNotIn("TMPDIR", env)
            self.assertEqual(env["RELAYGAUGE_TEST_TIMINGS"], "1")
            env["name"] = id(part)
            try:
                yield
            finally:
                cleaned.add(env["name"])

        def execute(command, args, env, selection, part, *, processes):
            if part is not report["mysql_partitions"][2]:
                process = processes.start(command)
            ready.wait()
            if part is report["mysql_partitions"][2]:
                raise RuntimeError("last group failed")
            self.assertTrue(killed.wait(5))
            processes.unregister(process)
            with self.assertRaises(RuntimeError):
                processes.start(["go"])

        env = dict(PELICAN_TEST_MYSQL_SOCKET="fixture", TMPDIR="fixture")
        report = dict(ci=ci)
        with patch.object(subprocess, "Popen", side_effect=lambda *_, **kwargs: unittest.mock.Mock(pid=100, poll=lambda: None)) as start, \
                patch.object(subprocess, "run") as compile_test, \
                patch.object(run_tests, "mysql") as mysql, patch.object(run_tests, "database", database), \
                patch.object(run_tests, "execute_go", execute), \
                patch.object(os, "killpg", side_effect=lambda *_: killed.set()) as kill:
            with self.assertRaisesRegex(RuntimeError, "last group failed"):
                run_tests.run_full_instances(None, env, report, groups)
        binary = Path("fixture").resolve() / "shard.test"
        compile_test.assert_called_once_with(ci_go.build_command(binary), env=env, check=True)
        for call in start.call_args_list:
            self.assertEqual(call.kwargs["cwd"], test_manifest.TRAFFIC_PACKAGE)
            self.assertIn(binary, call.args[0])
            self.assertNotIn(ci_go.SHARD_BINARY, call.args[0])
        self.assertEqual(kill.call_count, 2)
        self.assertEqual(start.call_count, 2)
        self.assertEqual([call.args[1] for call in mysql.call_args_list], ["SET GLOBAL innodb_log_writer_threads=OFF"] * 3)
        self.assertEqual(env, dict(PELICAN_TEST_MYSQL_SOCKET="fixture", TMPDIR="fixture"))
        self.assertEqual(cleaned, {id(part) for part in report["mysql_partitions"][1:]})
        self.assertNotIn("go_exit", report)
        # 主实例回收成功也不能覆盖被中断的附加实例缺失的清理凭证。
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline"), \
                self.assertRaisesRegex(RuntimeError, "failed group"), run_tests.database("full", {}, report):
            raise RuntimeError("failed group")
        self.assertEqual(report["cleanup"], "unverified")

    def test_full_instances_resource_fallback(self):
        gib = 1024**3
        for cpus, memory, free, want in ((4, 4, 3, True), (2, 4, 3, False), (4, 3, 3, False), (4, 4, 2, False)):
            with patch.object(os, "sched_getaffinity", return_value=set(range(cpus))), \
                    patch.object(run_tests.runner_preflight, "available_memory", return_value=memory * gib), \
                    patch.object(shutil, "disk_usage", return_value=SimpleNamespace(free=free * gib)):
                self.assertEqual(run_tests.can_split_mysql("/tmp"), want)

    def test_ci_go_command_runs_only_its_owned_cases(self):
        base = ["go", "test", "-json", "-trimpath", "-timeout=40m", "-parallel=4", "-count=1"]
        for role, expected in (("full", ["TestPersistedMySQL"]), ("race", ["TestConcurrentMySQL"])):
            ci = dict(role=role, mode=role, parallel=4, test_filters={"./internal/relaygauge": expected})
            command, = ci_go.commands(ci)
            self.assertEqual(command[:len(base)], base)
            self.assertEqual(command[len(base):len(base) + 2], ["-run", "^(" + "|".join(expected) + ")$"])
            self.assertIn("./..." if role == "full" else "./internal/relaygauge", command)

    def test_ci_evidence_rejects_a_case_repeated_across_roles(self):
        name = "relaygauge/internal/relaygauge/TestConcurrentMySQL"
        ci_evidence.verify_unique_go_runs({"quick": {"go_started": ["relaygauge/internal/relaygauge/TestQuick"]},
                                           "full": {"go_started": [name]},
                                           "race": {"go_started": ["relaygauge/internal/relaygauge/TestRace"]}})
        with self.assertRaisesRegex(run_tests.evidence.Rejected, "Go 用例重复执行"):
            ci_evidence.verify_unique_go_runs({"full": {"go_started": [name]},
                                                "race": {"go_started": [name]}})

    def test_unsupported_parallelism_is_rejected(self):
        with patch("sys.stderr"), self.assertRaises(SystemExit) as error:
            run_tests.parse_args(["full", "--parallel", "16"])
        self.assertEqual(error.exception.code, 2)


class StageTimingTests(unittest.TestCase):
    def test_stage_records_utc_boundaries_duration_and_status(self):
        report = {}
        with run_tests.measured_stage(report, "node_tests"):
            pass
        stage = report["stages"][0]
        self.assertEqual(stage["name"], "node_tests")
        self.assertEqual(stage["status"], "pass")
        self.assertRegex(stage["started_at"], r"Z$")
        self.assertRegex(stage["finished_at"], r"Z$")
        self.assertGreaterEqual(stage["duration_seconds"], 0)

    def test_failed_stage_is_recorded_before_error_propagates(self):
        report = {}
        with self.assertRaisesRegex(RuntimeError, "stage failure"):
            with run_tests.measured_stage(report, "go_tests"):
                raise RuntimeError("stage failure")
        self.assertEqual(report["stages"][0]["status"], "fail")
        self.assertIn("finished_at", report["stages"][0])

    def test_local_python_batches_obey_limits_and_duration(self):
        selection = dict(python_tests=["a", "b", "c"], paths=[], framework_tests=[],
                         node=False, go=False, needs_mysql=False, accept=False)
        names = run_tests.evidence.stages("affected", selection)
        points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
        def stage(name, start, finish):
            return dict(name=name, started_at=f"2026-01-01T00:00:{start:02d}.000Z",
                        finished_at=f"2026-01-01T00:00:{finish:02d}.000Z", duration_seconds=finish-start,
                        status="pass")
        report = dict(mode="affected", planned_stages=names, not_run=[], seconds=30,
                      started_at="2026-01-01T00:00:00.000Z", finished_at="2026-01-01T00:00:30.000Z",
                      python_counts=dict.fromkeys(selection["python_tests"], 1), checked_scripts=[],
                      commit="a" * 40, tree="b" * 40,
                      checkpoints=[dict(point=p, policy="enforce", commit="a" * 40, tree="b" * 40,
                                        worktree="clean") for p in points],
                      stages=[stage("orchestrator", 0, 30), stage("preflight", 1, 2),
                              stage("a", 2, 5), stage("b", 5, 8), stage("c", 8, 10)])
        verify = run_tests.evidence.verify_stages
        verify(report, selection, None)
        report["stages"][3] = stage("b", 3, 8)
        for options in ({}, dict(local_workers=1), dict(local_workers=5), dict(local_workers=2, local_worker_limit=1)):
            with self.assertRaises(run_tests.evidence.Rejected):
                verify(dict(report, **options), selection, None)
        report["local_workers"] = 2
        verify(report, selection, None)
        for invalid in (stage("c", 7, 10), dict(stage("c", 8, 10), duration_seconds=9900)):
            report["stages"][-1] = invalid
            with self.assertRaises(run_tests.evidence.Rejected):
                verify(report, selection, None)

    def test_delivery_accepts_only_overlapping_python_suite_stages(self):
        names = ["orchestrator", "preflight", "orchestrator_tests", "suite_a", "suite_b", "suite_c"]
        selection = {"python_tests": names[3:], "paths": []}
        points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
        checkpoints = [dict(point=point, policy="enforce", commit="a" * 40, tree="b" * 40, worktree="clean")
                       for point in points]
        def stage(name, start, finish):
            return dict(name=name, started_at=f"2026-01-01T00:00:{start:02d}.000Z",
                        finished_at=f"2026-01-01T00:00:{finish:02d}.000Z", duration_seconds=finish - start,
                        status="pass")
        report = dict(mode="delivery", planned_stages=names, not_run=[], seconds=30,
                      started_at="2026-01-01T00:00:00.000Z", finished_at="2026-01-01T00:00:30.000Z",
                      orchestrator_passed=sorted(REQUIRED_SELF_TESTS),
                      python_counts=dict.fromkeys(names[3:], 1),
                      checked_scripts=[],
                      commit="a" * 40, tree="b" * 40, checkpoints=checkpoints,
                      stages=[stage("orchestrator", 0, 30), stage("preflight", 1, 2),
                              stage("orchestrator_tests", 2, 10), stage("suite_a", 10, 20),
                              stage("suite_b", 12, 21), stage("suite_c", 11, 22)])
        run_tests.evidence.verify_stages(report, selection, None)
        report["stages"][3] = stage("suite_a", 1, 20)
        with self.assertRaises(run_tests.evidence.Rejected):
            run_tests.evidence.verify_stages(report, selection, None)
        report["stages"][3] = stage("suite_a", 10, 20)
        report["stages"][2] = stage("orchestrator_tests", 2, 15)
        with self.assertRaises(run_tests.evidence.Rejected):
            run_tests.evidence.verify_stages(report, selection, None)
        report["stages"][2] = stage("orchestrator_tests", 2, 10)
        report["stages"][-1]["name"] = "preflight"
        with self.assertRaises(run_tests.evidence.Rejected):
            run_tests.evidence.verify_stages(report, selection, None)


class ExecutionPolicyTests(unittest.TestCase):
    def test_checkpoint_reads_git_identity_together_and_rejects_ambiguous_fields(self):
        evidence = run_tests.evidence
        commit, tree = "a" * 40, "b" * 40
        with tempfile.TemporaryDirectory() as directory:
            header = f"{Path.cwd()}\n{directory}\n{commit}"
            with patch.object(evidence, "git", side_effect=[header, tree, "", "H file\0"]) as git:
                self.assertEqual(evidence.revision(), dict(commit=commit, tree=tree, worktree="clean"))
                self.assertIn("--verify", git.call_args_list[0].args)
                self.assertIn(commit + "^{tree}", git.call_args_list[1].args)
            for invalid in [header + "\nextra", header[:-1], header.replace(directory, "relative"),
                            header.replace(str(Path.cwd()), "other")]:
                with patch.object(evidence, "git", return_value=invalid) as git:
                    self.assertEqual(evidence.revision()["worktree"], "unknown")
                    self.assertEqual(git.call_count, 1)

    def test_ci_quick_waits_for_both_suites_and_propagates_failure(self):
        for failure in ("node", "go", None):
            with self.subTest(failure=failure):
                barrier = threading.Barrier(2, timeout=5)
                report = dict(ci={"pending": {"orchestrator_tests": {}}})

                def check(name):
                    barrier.wait()
                    if failure == name:
                        raise RuntimeError(name)

                with patch.object(run_tests, "run_node", side_effect=lambda *args: check("node")), \
                     patch.object(run_tests, "run_go", side_effect=lambda *args: check("go")), \
                     self.assertRaisesRegex(RuntimeError, failure) if failure else nullcontext():
                    run_tests.execute(SimpleNamespace(mode="quick"), None, {}, report)
                self.assertEqual([(stage["name"], stage["status"]) for stage in report["stages"]],
                                 [(name + "_tests", "fail" if name == failure else "pass") for name in ("node", "go")])
                self.assertEqual(report["process_cleanup"], "pass")

    def test_ci_quick_cancels_blocked_node_when_go_fails(self):
        report = dict(ci={}, commit="a" * 40)
        ready = threading.Event()
        original = subprocess.Popen

        def launch(*args, **kwargs):
            proc = original([sys.executable, "-c", "import time; time.sleep(15)"], **kwargs)
            ready.set()
            return proc

        def fail_go(*args):
            self.assertTrue(ready.wait(3))
            raise RuntimeError("go failed")

        with (patch.object(run_tests.evidence, "Snapshot"), patch.object(run_tests.runner_node, "declarations"),
              patch.object(run_tests.subprocess, "Popen", side_effect=launch),
              patch.object(run_tests, "run_go", side_effect=fail_go), self.assertRaisesRegex(RuntimeError, "go failed")):
            start = time.monotonic()
            run_tests.run_ci_quick(SimpleNamespace(mode="quick"), ["fixture.cjs"], {}, report)
        self.assertLess(time.monotonic() - start, 5)
        self.assertEqual(report["process_cleanup"], "pass")
        self.assertEqual(report["node"], "fail")

    def test_scale_benchmark_metrics_are_emitted_only_by_the_opt_in_case(self):
        line = "    ranking_bench_test.go:199: ranking_perf fixed_snapshot_live_details_before=100_after=10\n"
        self.assertTrue(run_tests.ranking_scale_log("TestGroupRankingsScaleMySQL", line))
        self.assertFalse(run_tests.ranking_scale_log("TestGroupRankingsMySQL", line))
        self.assertFalse(run_tests.ranking_scale_log("TestGroupRankingsScaleMySQL", "other output\n"))

    def test_local_python_budget(self):
        with patch.object(run_tests.os, "sched_getaffinity", return_value=set(range(16)), create=True):
            self.assertEqual(run_tests.local_workers(4, 8 * 1024**3), 4)
            self.assertEqual(run_tests.local_workers(4, 1024**3), 1)
            self.assertEqual(run_tests.local_workers(1, 8 * 1024**3), 1)

    def test_delivery_python_suites_run_in_parallel_and_keep_ordered_evidence(self):
        lock = threading.Lock()
        active = 0
        maximum = 0

        class FakeProcess:
            pid = 123

            def __init__(self, output):
                self.output = output

            def wait(self):
                nonlocal active, maximum
                with lock:
                    active += 1
                    maximum = max(maximum, active)
                time.sleep(0.03)
                self.output.write("suite_passed=1\n")
                with lock:
                    active -= 1
                return 0

        def fake_popen(command, env, stdout, start_new_session):
            self.assertTrue(start_new_session)
            return FakeProcess(stdout)

        suites = [f"scripts/test_fixture_{index}.py" for index in range(8)]
        for mode, limit in (("delivery", run_tests.DELIVERY_PYTHON_WORKERS), ("affected", 3)):
            maximum = 0
            report = {"mode": mode, "checkpoints": []}
            with self.subTest(mode=mode), patch.object(run_tests.evidence, "checkpoint") as checkpoint, \
                    patch.object(os, "sched_getaffinity", return_value=set(range(4))), \
                    patch.object(run_tests.subprocess, "Popen", side_effect=fake_popen):
                run_tests.run_delivery_python_suites(suites, {}, report)
                self.assertGreater(maximum, 1)
                self.assertLessEqual(maximum, limit)
                self.assertEqual([call.args[1] for call in checkpoint.call_args_list], suites)
                self.assertEqual([stage["name"] for stage in report["stages"]], suites)
                self.assertEqual(report["python_counts"], dict.fromkeys(suites, 1))
                self.assertEqual(report["process_cleanup"], "pass")

    def test_affected_splits_slow_suites_and_checks_actual_cases(self):
        slow = "scripts/test_delivery_batch.py"
        other = "scripts/test_fixture.py"
        names = [f"test_delivery_batch.Fixture.test_{i:02}" for i in range(13)]
        for fault in ("", "missing", "duplicate", "failed"):
            batches = []
            report = {"mode": "affected", "formal": False, "checkpoints": []}

            def launch(command, *, stdout, **kwargs):
                suite, *cases = command[command.index("scripts/run_python_suite.py") + 1:]
                if cases == ["--list-cases"]:
                    self.assertEqual(suite, slow)
                    stdout.write(json.dumps(names))
                elif suite == other:
                    self.assertEqual(cases, [])
                    stdout.write("suite_passed=1\n")
                else:
                    batches.append(cases)
                    passed = cases.copy()
                    if names[0] in cases:
                        if fault == "missing":
                            passed.pop()
                        elif fault == "duplicate":
                            passed.append(passed[0])
                        elif fault == "failed":
                            return unittest.mock.Mock(wait=lambda: 1)
                    stdout.write("suite_cases=" + json.dumps(dict(started=cases, passed=passed)))
                    stdout.write(f"\nsuite_passed={len(cases)}\n")
                return unittest.mock.Mock(wait=lambda: 0)

            with self.subTest(fault=fault), patch.object(run_tests.evidence, "checkpoint") as checkpoint, \
                    patch.object(os, "sched_getaffinity", return_value={0, 1, 2, 3}), \
                    patch.object(run_tests.subprocess, "Popen", side_effect=launch), patch("builtins.print"):
                with self.assertRaisesRegex(RuntimeError, "Python 专项失败") if fault else nullcontext():
                    run_tests.run_delivery_python_suites([slow, other], {}, report)
                self.assertGreater(len(batches), 1)
                self.assertEqual(sorted(name for batch in batches for name in batch), names)
                self.assertEqual([call.args[1] for call in checkpoint.call_args_list], [slow, other])
                self.assertEqual([stage["name"] for stage in report["stages"]], [slow, other])
                self.assertEqual(report["python_counts"], {other: 1} if fault else {slow: len(names), other: 1})
                self.assertEqual(report["process_cleanup"], "pass")

    def test_local_python_drift_preserves_started_suites(self):
        done = threading.Event()
        report = {}
        def checkpoint(_, suite):
            if suite == "b":
                self.assertTrue(done.wait(3))
                raise RuntimeError("drift")
        def start(*args, stdout, **kwargs):
            stdout.write("suite_passed=1\n")
            return Mock(pid=123, **{"wait.side_effect": lambda: done.set() or 0, "poll.return_value": 0})
        with patch.object(run_tests.evidence, "checkpoint", checkpoint), patch.object(
                run_tests.subprocess, "Popen", start), patch.object(os, "killpg"), self.assertRaisesRegex(RuntimeError, "drift"):
            run_tests.run_delivery_python_suites(["a", "b"], {}, report, local_limit=2)
        self.assertEqual(report["python_counts"], {"a": 1})
        self.assertEqual([(s["name"], s["status"]) for s in report["stages"]], [("a", "pass")])

    def test_local_python_priority_and_failure(self):
        suites = [f"scripts/test_{name}.py" for name in ("security_hooks_repair", "security_hooks",
                  "delivery_batch", "delivery_check", "preflight_check", "check_sensitive")]
        selection = dict(python_tests=sorted([*suites, "other"]), paths=[], framework_tests=[], tooling=False,
                         node=False, go=False, needs_mysql=False, accept=False)
        self.assertEqual(run_tests.evidence.stages("affected", selection)[2:], selection["python_tests"])
        self.assertEqual(run_tests.evidence.stages("affected", selection, local_workers=4)[2:], [*suites, "other"])
        barrier = threading.Barrier(4, timeout=3)
        def start(command, *, stdout, **kwargs):
            def wait():
                barrier.wait()
                stdout.write("suite_passed=1\n")
                return 7 if command[-1] == suites[0] else 0
            return Mock(**{"wait.side_effect": wait})
        report = dict(local_workers=4)
        with patch.object(run_tests.evidence, "checkpoint"), patch.object(
                run_tests.subprocess, "Popen", start), self.assertRaisesRegex(RuntimeError, "专项失败"):
            run_tests.execute(SimpleNamespace(mode="affected"), selection, {}, report)
        self.assertEqual(report["python_counts"], dict.fromkeys(suites[1:4], 1))
        self.assertEqual([stage["name"] for stage in report["stages"]], suites[:4])
        self.assertEqual(report["stages"][0]["diagnostics"], [dict(error="exit", exit_code=7)])

    def test_delivery_interrupt_terminates_active_process_groups(self):
        real_popen = subprocess.Popen
        children = []

        def sleeping_popen(command, *, env, stdout, start_new_session):
            self.assertTrue(start_new_session)
            process = real_popen([sys.executable, "-c", "import time; time.sleep(15)"],
                                 env=env, stdout=stdout, start_new_session=True)
            children.append(process)
            return process

        previous = signal.signal(signal.SIGTERM, run_tests.interrupt)
        timer = threading.Timer(0.2, os.kill, args=(os.getpid(), signal.SIGTERM))
        timer.start()
        try:
            with patch.object(run_tests.evidence, "checkpoint"), patch.object(
                    run_tests.subprocess, "Popen", side_effect=sleeping_popen):
                with self.assertRaises(KeyboardInterrupt):
                    report = {"checkpoints": []}
                    run_tests.run_delivery_python_suites(["slow-a", "slow-b"], {}, report)
        finally:
            timer.cancel()
            signal.signal(signal.SIGTERM, previous)
        self.assertEqual(len(children), 2)
        self.assertEqual([stage["status"] for stage in report["stages"]], ["interrupted"] * 2)
        self.assertTrue(all(process.poll() is not None for process in children))

    def test_trimmed_builds_keep_execution_policy(self):
        for mode, formal in (("quick", False), ("quick", True), ("full", True), ("affected", False), ("accept", True)):
            with self.subTest(mode=mode, formal=formal), redirect_stdout(None), patch.object(run_tests, "execute_go") as go:
                env = run_tests.test_environment({"GOFLAGS": "-count=0"}, mode)
                selection = {"go_packages": ["./internal/gptmodel"]} if mode == "affected" else None
                run_tests.run_go(run_tests.parse_args([mode]), env, selection, {"formal": formal})
                command = go.call_args.args[0]
                self.assertEqual(env["GOFLAGS"], "")
                self.assertEqual(command.count("-trimpath"), 1)
                self.assertEqual(command.count("-count=1"), int(formal or mode != "quick"))
                if selection:
                    self.assertEqual(command[-1:], selection["go_packages"])

    @staticmethod
    def receipt(phase):
        guard = phase == "guard"
        return dict(phase=phase, storage="磁盘", state="T", cleanup="pass", recovery_ms=75,
                    runner_exit=0 if guard else -9, guard_exit=-9 if guard else 0, server_exit=-9 if guard else None)

    def test_ci_requires_verified_faults_not_just_phase_names(self):
        phases = ["initialize", "running", "guard"]
        receipts = [self.receipt(phase) for phase in phases]
        report = dict(mode="full", status="pass", cleanup="pass", mysql_storage="磁盘", mysql_faults=phases,
                      mysql_fault_evidence=receipts, mysql_fault_cleanup="pass",
                      orchestrator_passed=sorted(REQUIRED_SELF_TESTS),
                      stages=[dict(name="orchestrator_tests", status="pass"), dict(name="mysql_fault_tests", status="pass")])
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "report.json"
            command = [sys.executable, "-I", str(Path(__file__).with_name("check_mysql_faults.py")), str(path)]

            def gate(**changes):
                path.write_text(json.dumps({**report, **changes}))
                return subprocess.run(command, capture_output=True, timeout=5).returncode

            self.assertEqual(gate(), 0)
            for mode in ("affected", "disk"):
                self.assertNotEqual(gate(mode=mode), 0)
            self.assertNotEqual(gate(stages=report["stages"][1:]), 0)
            self.assertNotEqual(gate(orchestrator_passed=[]), 0)
            self.assertNotEqual(gate(orchestrator_passed=sorted(REQUIRED_SELF_TESTS - {"test_error_flood_does_not_create_disk_log"})), 0)
            for index, key, value in ((0, "server_exit", 7), (1, "server_exit", 7),
                                      (1, "guard_exit", False), (2, "runner_exit", False), (2, "server_exit", -9.0)):
                with self.subTest(index=index, key=key):
                    invalid = [item.copy() for item in receipts]
                    del invalid[index][key]
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)
                    invalid[index][key] = value
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)
            for key, value in (("mysql_faults", phases[:2]), ("mysql_fault_evidence", []),
                               ("mysql_fault_evidence", receipts[::-1]), ("stages", []),
                               ("cleanup", "unverified"), ("mysql_fault_cleanup", "unverified")):
                with self.subTest(key=key, value=value):
                    self.assertNotEqual(gate(**{key: value}), 0)
            for key, value in (("recovery_ms", 5001), ("state", "Z"), ("storage", "tmpfs"),
                               ("server_exit", 0), ("guard_exit", 0), ("cleanup", "unverified")):
                with self.subTest(key=key):
                    invalid = [*receipts[:2], {**receipts[2], key: value}]
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)

    def test_empty_successful_checker_is_not_coverage(self):
        run = subprocess.run
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline"), \
                patch.object(subprocess, "run", side_effect=lambda args, **opts: run([sys.executable, "-c", "pass"], **opts)), \
                self.assertRaisesRegex(RuntimeError, "凭证"), \
                run_tests.database("full", {"RELAYGAUGE_TEST_MYSQL_STORAGE": "磁盘"}, report, fault_tests=True):
            self.fail("零退出码不能证明执行了故障注入")
        self.assertEqual(report["mysql_faults"], [])
        self.assertEqual(report["cleanup"], "unverified")

    def test_failed_checker_cannot_claim_clean_database(self):
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline"), \
                patch.object(subprocess, "run", side_effect=subprocess.CalledProcessError(1, ["checker", "private-fixture"])), \
                self.assertRaises(subprocess.CalledProcessError) as failure, run_tests.database("full", {}, report, fault_tests=True):
            self.fail("故障实例清理失败后不应继续")
        self.assertEqual(report["cleanup"], "unverified")
        self.assertNotIn("private-fixture", str(failure.exception))
        self.assertIn("initialize", str(failure.exception))
        self.assertEqual(report['mysql_fault_failure']['code'], 'RUNNER_EXIT')
        self.assertEqual(report['mysql_fault_failure']['phase'], 'initialize')
        self.assertGreaterEqual(report['mysql_fault_failure']['elapsed_ms'], 0)

    def test_interrupted_orchestrator_waits_for_checker_cleanup(self):
        previous = signal.signal(signal.SIGTERM, run_tests.interrupt)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        run = subprocess.run
        checker = '''
import os, signal, sys, time
from pathlib import Path
assert os.getppid() == int(sys.argv[1])
os.kill(os.getppid(), signal.SIGTERM)
time.sleep(0.35)
Path(sys.argv[2]).touch()
'''
        with tempfile.TemporaryDirectory() as work:
            cleaned = Path(work) / "cleaned"
            command = [sys.executable, "-c", checker, str(os.getpid()), str(cleaned)]
            with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                    patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                    patch.object(run_tests, "snapshot", return_value="baseline"), \
                    patch.object(subprocess, "run", side_effect=lambda args, **opts: run(command, **opts)), \
                    self.assertRaises(KeyboardInterrupt), run_tests.database("full", {}, {}, fault_tests=True):
                self.fail("中断后不能继续执行测试")
            self.assertTrue(cleaned.exists())

    def test_mysql_writer_threads_only_on_verified_tmpfs_regressions(self):
        for mode, storage, change in (("affected", "tmpfs", True), ("race", "tmpfs", True),
                                      ("affected", "磁盘", False), ("race", "磁盘", False),
                                      ("disk", "磁盘", False), ("full", "tmpfs", False),
                                      ("mysql-repeat", "tmpfs", False), ("db-traffic", "tmpfs", False),
                                      ("accept", "tmpfs", False), ("serve", "tmpfs", False)):
            env = {"RELAYGAUGE_TEST_MYSQL_STORAGE": storage}
            report = {}
            with self.subTest(mode=mode, storage=storage), patch("os.getuid", return_value=1000), \
                    patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                    patch.object(run_tests, "snapshot", return_value=("server", [], [])) as snapshot, \
                    patch.object(run_tests, "mysql") as mysql, patch("builtins.print"):
                with run_tests.database(mode, env, report):
                    if change:
                        mysql.assert_called_once_with(env, "SET GLOBAL innodb_log_writer_threads=OFF")
                    else:
                        mysql.assert_not_called()
                self.assertEqual(snapshot.call_count, 2)
                self.assertEqual(report["cleanup"], "pass")

        env = {"RELAYGAUGE_TEST_MYSQL_STORAGE": "tmpfs"}
        for reject_identity in (True, False):
            report = {}
            with self.subTest(reject_identity=reject_identity), patch("os.getuid", return_value=1000), \
                    patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                    patch.object(run_tests, "snapshot", return_value=("server", [], [])) as snapshot, \
                    patch.object(run_tests, "mysql", side_effect=RuntimeError("write failed")) as mysql, \
                    patch("builtins.print"), self.assertRaisesRegex(RuntimeError, "identity" if reject_identity else "write failed"):
                if reject_identity:
                    snapshot.side_effect = RuntimeError("identity")
                with run_tests.database("affected", env, report):
                    self.fail("实例验证或设置失败后仍启动了测试")
            if reject_identity:
                mysql.assert_not_called()
            else:
                self.assertEqual(report["mysql_inventory"], "pass")
                self.assertEqual(report["cleanup"], "pass")

    def test_real_mysql_faults_run_on_full_suites_only(self):
        tap = 'TAP version 13\n# Subtest: fixture\nok 1 - fixture\n1..1\n# tests 1\n# pass 1\n# fail 0\n# skipped 0\n# cancelled 0\n# todo 0\n'
        for mode, path, expected in (("quick", None, False), ("full", None, True), ("disk", None, True),
                                     ("affected", "go.mod", False),
                                     ("affected", "internal/relaygauge/group_rankings.go", False)):
            selection = run_tests.affected_selection([path]) if path else None
            with self.subTest(mode=mode, path=path), patch.object(run_tests, "run_framework_tests"), \
                    patch.object(run_tests, "database") as database, patch.object(run_tests, "local_upstream"), \
                    patch.object(run_tests, "run_go"), patch.object(run_tests, "check_changed_scripts"), \
                    patch.object(run_tests, "captured", return_value=SimpleNamespace(returncode=0, stdout=tap)) as node, \
                    patch.object(subprocess, "Popen", side_effect=AssertionError("故障调度自测不能启动真实子进程")):
                run_tests.execute(SimpleNamespace(mode=mode), selection, {}, {})
                self.assertEqual(node.called, "node_tests" in run_tests.evidence.stages(mode, selection))
                self.assertEqual("mysql_fault_tests" in run_tests.evidence.stages(mode, selection), expected)
                self.assertEqual(database.call_args.kwargs["fault_tests"], expected)

    def test_fault_injection_checks_control_instance_after_each_phase(self):
        report = {}
        env = {"RELAYGAUGE_TEST_MYSQL_STORAGE": "磁盘"}

        def produce_receipt(command, **opts):
            Path(command[command.index("--receipt") + 1]).write_text(json.dumps(self.receipt(command[2])))

        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", side_effect=["baseline"] * 3 + ["changed", "baseline"]), \
                patch.object(subprocess, "run", side_effect=produce_receipt) as run, self.assertRaisesRegex(RuntimeError, "并行实例"), \
                run_tests.database("full", env, report, fault_tests=True):
            self.fail("故障注入失败后不应执行项目测试")
        self.assertEqual([call.args[0][2] for call in run.call_args_list], ["initialize", "running", "guard"])
        self.assertTrue(all(call.kwargs["check"] for call in run.call_args_list))
        self.assertEqual(report["mysql_faults"], ["initialize", "running"])
        self.assertIn(("mysql_fault_tests", "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def test_ci_faults_overlap_and_join_before_go_even_on_failure(self):
        phases = ["initialize", "running", "guard"]
        for fail in (False, True):
            report = {"ci": {"role": "full", "executor": 0}}
            gate = threading.Barrier(len(phases), timeout=3)
            finished = set()

            def checker(phase, storage):
                gate.wait()
                if fail and phase == "initialize":
                    raise subprocess.CalledProcessError(25, ["checker"])
                finished.add(phase)
                return self.receipt(phase)

            with self.subTest(fail=fail), patch("os.getuid", return_value=1000), patch("builtins.print"), \
                    patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                    patch.object(run_tests.runner_preflight, "available_memory", return_value=4 * 1024**3), \
                    patch.object(run_tests.shutil, "disk_usage", return_value=SimpleNamespace(free=3 * 1024**3)), \
                    patch.object(run_tests, "snapshot", return_value="baseline") as inventory, \
                    patch.object(run_tests, "run_mysql_fault", side_effect=checker):
                with self.assertRaises(subprocess.CalledProcessError) if fail else nullcontext():
                    with run_tests.database("full", {"RELAYGAUGE_TEST_MYSQL_STORAGE": "磁盘"}, report, fault_tests=True):
                        self.assertFalse(fail)
                        self.assertEqual(finished, set(phases))
                self.assertEqual(finished, set(phases[1:] if fail else phases))
                self.assertEqual(inventory.call_count, 4 if fail else 5)
                if fail:
                    self.assertEqual(report["cleanup"], "unverified")
                    self.assertEqual(report["mysql_fault_failure"]["code"], "RECOVERY_TIMEOUT")
                else:
                    self.assertEqual(report["mysql_faults"], phases)
                    self.assertEqual(report["cleanup"], "pass")

    def test_ci_faults_run_serially_with_limited_memory_or_storage(self):
        for memory, free in [(3, 5), (5, 2)]:
            report = {"ci": {"role": "full", "executor": 0}, "mysql_storage": "磁盘"}
            with self.subTest(memory=memory, free=free), \
                    patch.object(run_tests.runner_preflight, "available_memory", return_value=memory * 1024**3), \
                    patch.object(run_tests.shutil, "disk_usage", return_value=SimpleNamespace(free=free * 1024**3)), \
                    patch.object(run_tests, "ThreadPoolExecutor", side_effect=AssertionError("资源不足时不能并行")), \
                    patch.object(run_tests, "snapshot", return_value="baseline") as inventory, \
                    patch.object(run_tests, "run_mysql_fault", side_effect=lambda phase, storage: self.receipt(phase)):
                run_tests.run_mysql_faults(report, {}, "data", 123, "baseline")
                self.assertEqual(report["mysql_faults"], ["initialize", "running", "guard"])
                self.assertEqual(inventory.call_count, 3)

    def test_successful_empty_framework_suite_is_rejected(self):
        run = subprocess.run
        with patch.object(subprocess, "run", side_effect=lambda args, **opts: run([sys.executable, "-c", "pass"], **opts)), \
                self.assertRaisesRegex(RuntimeError, "自测"):
            run_tests.run_framework_tests()

    def test_ci_self_test_results_distinguish_imported_and_inherited_tests(self):
        expected = ["test_run_tests.ArgumentTests.test_default_and_explicit_parallelism",
                    "test_runner_coordination.CoordinationTests.test_wait_deadline_includes_lock_registration",
                    "test_run_tests.DeliverySelectionTests.test_mysql_repeat_preflight_limits_scope_and_arguments"]
        script = """
import runpy, sys, unittest
class First(unittest.TestCase):
    def test_same(self): pass
class Second(First): pass
sys.argv = ["test_run_tests.py", "--ci-results", "First", "Second"]
runpy.run_path(sys.argv[0], init_globals=dict(First=First, Second=Second), run_name="__main__")
"""
        result = subprocess.run([sys.executable, "-B", "-c", script], cwd=Path(__file__).parent,
                                text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        names = ["test_run_tests.First.test_same", "test_run_tests.Second.test_same"]
        self.assertEqual(json.loads(result.stdout), dict(started=names, passed=names))
        failed = subprocess.run([sys.executable, "-B", "-c", script.replace("test_same(self): pass",
                                "test_same(self): self.skipTest('fixture')")], cwd=Path(__file__).parent,
                                text=True, capture_output=True)
        self.assertNotEqual(failed.returncode, 0)
        self.assertEqual(json.loads(failed.stdout), dict(started=names, passed=[]))
        duplicate = subprocess.run([sys.executable, "-B", __file__, "--ci-results", "First", "First"],
                                   text=True, capture_output=True)
        self.assertNotEqual(duplicate.returncode, 0)
        self.assertIn("重复用例", duplicate.stderr)
        plan = test_manifest.ci_plan("accept")
        self.assertTrue(set(expected) <= set(plan["pending"]["orchestrator_tests"]["cases"]))

    def test_ci_required_method_belongs_to_its_module_and_class(self):
        from check_mysql_faults import verify_ci_self_tests
        required = "test_run_tests.MySQLLifecycleTests.test_error_flood_does_not_create_disk_log"
        names = test_manifest.self_test_cases()
        for other in ("test_run_tests.OtherTests", "other.MySQLLifecycleTests"):
            alias = other + ".test_error_flood_does_not_create_disk_log"
            for replaced in (False, True):
                with self.subTest(other=other, replaced=replaced):
                    cases = [*names, alias]
                    if replaced:
                        cases.remove(required)
                    report = dict(orchestrator_started=cases, orchestrator_passed=cases)
                    with self.assertRaisesRegex(RuntimeError, required) if replaced else nullcontext():
                        verify_ci_self_tests(report, cases)

    def test_framework_parallel_preserves_selected_order_and_rejects_skips_and_failures(self):
        script = """
import os, runpy, sys, unittest
class Small(unittest.TestCase):
    def test_fast(self): pass
import ci_delivery
ci_delivery.framework_cost = lambda case: int(case.startswith("ArgumentTests."))
os.sched_getaffinity = lambda _: {0, 1}
sys.argv = ["test_run_tests.py", "Small.test_fast", "ArgumentTests.test_default_and_explicit_parallelism"]
runpy.run_path(sys.argv[0], init_globals=dict(Small=Small), run_name="__main__")
"""
        for body, success in (("pass", True), ("self.skipTest('fixture')", False), ("self.fail('fixture')", False)):
            with self.subTest(body=body):
                result = subprocess.run([sys.executable, "-B", "-c", script.replace("test_fast(self): pass",
                                        "test_fast(self): " + body)], cwd=Path(__file__).parent,
                                        text=True, capture_output=True, timeout=15)
                self.assertEqual(result.returncode == 0, success, result.stderr)
                if success:
                    self.assertEqual(json.loads(result.stdout), ["test_fast", "test_default_and_explicit_parallelism"])
                else:
                    self.assertEqual(result.stdout, "")

    def test_framework_rejects_unexpected_skips(self):
        script = '''
import runpy, sys, unittest
def skip_fixture(self):
    self.skipTest("fixture")
unittest.TestCase.setUp = skip_fixture
sys.argv = ["test_run_tests.py", "ArgumentTests.test_default_and_explicit_parallelism"]
runpy.run_path(sys.argv[0], run_name="__main__")
'''
        result = subprocess.run([sys.executable, "-c", script], cwd=Path(__file__).parent,
                                capture_output=True, text=True, timeout=5)
        self.assertIn("skipped=1", result.stderr)
        self.assertNotEqual(result.returncode, 0)


class DeliverySelectionTests(RepeatScenarios, unittest.TestCase):
    preflight = "scripts/test_preflight_check.py"
    transport = "scripts/test_delivery_transport.py"
    batch = "scripts/test_delivery_batch.py"
    agent_suites = {".agents/skills/code-review/scripts/test_scope.py",
                    ".codex/hooks/test_session_start.py", "scripts/test_agent_skills.py"}
    overlap = "scripts/test_pr_overlap.py"
    task_suites = {
        "scripts/test_ci_delivery.py", "scripts/test_ci_timing.py",
        "scripts/test_task_evidence.py",
        "scripts/test_task_ci.py",
        "scripts/test_integration_ci.py",
        "scripts/test_main_release_gate.py",
        "scripts/test_task_pr.py",
        "scripts/test_release_source.py",
    }
    release_source = {"scripts/test_release_source.py"}
    github = {"scripts/test_issue_check.py", "scripts/test_delivery_check.py", transport, batch, preflight, overlap} | task_suites
    security = {"scripts/test_setup_worktree.py", "scripts/test_check_sensitive.py", "scripts/test_security_hooks.py",
                "scripts/test_security_hooks_repair.py", preflight}

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.repo = Path(temporary.name)
        self.env = {key: value for key, value in os.environ.items()
                    if key not in ("TASK_BINDING", "CI_EXECUTOR")
                    and not key.startswith(("GIT_", "RELAYGAUGE_", "PELICAN_", "MYSQL_"))}
        self.env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, PYTHONDONTWRITEBYTECODE="1")
        self.git("init", "-q")
        self.tools = self.repo / ".git/bin"
        self.tools.mkdir()
        for tool in ("bash", "dirname", "git", "python3"):
            (self.tools / tool).symlink_to(sys.executable if tool == 'python3' else shutil.which(tool))
        self.env["PATH"] = str(self.tools)
        scripts = self.repo / "scripts"
        scripts.mkdir()
        for name in ("test.sh", "run_tests.py", "ci_go.py", "ci_evidence.py", "ci_delivery.py", "test_manifest.py", "check_mysql_faults.py",
                     "exec_test_mysql.py", "db_traffic_pools.py", "test_db_traffic_pools.py",
                     "db_traffic_reads.py", "test_db_traffic_reads.py",
                     "db_traffic.py", "check_db_traffic.py", "test_db_traffic_views.py",
                     "security_hooks.py", "test_mysql_lifecycle.py", "run_python_suite.py",
                     "runner_frontend.py", "runner_preflight.py", "runner_evidence.py", "runner_legacy.py",
                     "runner_docs.py", "runner_node.py", "mysql_repeat.py", "test_mysql_repeat.py",
                     "runner_coordination.py", "test_runner_coordination.py"):
            shutil.copy2(Path("scripts") / name, scripts / name)
        for module in Path("scripts").glob("resource_*.py"):
            shutil.copy2(module, scripts)
        synthetic_storage(scripts)
        (self.repo / "scripts/test_run_tests.py").write_text(f'print({json.dumps(sorted(REQUIRED_SELF_TESTS))!r})\n')
        for name in ("gh_fixture.py", "issue_check.py", "delivery_check.py", "codex-catalog.py"):
            (scripts / name).touch()
        for path in test_manifest.discover_python_suites():
            target = self.repo / path
            if not target.exists():
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(f'''import unittest
class Example(unittest.TestCase):
    def test_selected(self):
        print("executed {path}")
''')
        self.git("add", ".")
        self.base = self.git("write-tree")
        # 普通编译和并行测试也参与实验隔离，必须有可复核的 HEAD。保留树对象基线覆盖非法正式参数。
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "base")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True).strip()

    def command(self, *args, timeout=20):
        return subprocess.run(["./scripts/test.sh", *args], cwd=self.repo, env=self.env, text=True,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)

    def ci_environment(self, job, commit):
        self.env.update(GITHUB_ACTIONS="true", GITHUB_JOB=job, GITHUB_EVENT_NAME="push",
                        GITHUB_REF="refs/heads/reg", GITHUB_REPOSITORY="example/project",
                        GITHUB_WORKFLOW_REF="example/project/.github/workflows/ci.yml@refs/heads/reg",
                        GITHUB_SHA=commit, GITHUB_RUN_ID="81", GITHUB_RUN_ATTEMPT="2")

    def ci_gate(self, *args, needs=None):
        return subprocess.run([sys.executable, "-I", "-B", "scripts/ci_evidence.py", *args],
                              cwd=self.repo, env=dict(self.env, CI_NEEDS=json.dumps(needs)), text=True,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=15)

    def test_ci_scope_is_frozen_and_exemption_requires_same_round_steps(self):
        base = self.commit()
        self.git("update-ref", "refs/remotes/origin/main", base)
        (self.repo / "README.md").write_text("fixture")
        commit = self.commit()
        self.ci_environment("security", commit)
        result = self.ci_gate("scope")
        self.assertEqual(result.returncode, 0, result.stdout)
        scope = dict(line.split("=", 1) for line in result.stdout.splitlines())
        self.assertEqual((scope["base"], scope["traffic"], scope["race"]), (base, "false", "exempt"))
        self.git("update-ref", "refs/remotes/origin/main", commit)
        self.ci_environment("full", commit)
        needs = self.ci_needs(scope)
        self.assertEqual(self.ci_gate("require", needs=needs).returncode, 0)
        for job, field, value in (("security", "stamp", "old"), ("security", "base", commit),
                                  ("mysql", "traffic_stamp", "old"), ("mysql", "race_stamp", "old"),
                                  ("mysql", "explain", "failure"), ("mysql", "verify", ""),
                                  ("mysql", "race", "success"), ("mysql", "traffic", "success"),
                                  ("quick", "deploy", "skipped"), ("browser_accept", "tests", ""),
                                  ("mysql", "full_artifact", "11")):
            with self.subTest(field=field), patch.dict(needs[job]["outputs"], {field: value}):
                self.assertNotEqual(self.ci_gate("require", needs=needs).returncode, 0)
        for state in ("cancelled", "failure", "skipped"):
            with patch.dict(needs["delivery"], result=state):
                result = self.ci_gate("require", needs=needs)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("delivery", result.stdout)
                self.assertIn(state, result.stdout)

    def test_ci_scope_accepts_integration_pull_request_round(self):
        base = self.commit()
        self.git("update-ref", "refs/remotes/origin/main", base)
        (self.repo / "README.md").write_text("integration fixture")
        commit = self.commit()
        self.env.update(
            GITHUB_ACTIONS="true", GITHUB_JOB="security", GITHUB_EVENT_NAME="pull_request",
            GITHUB_REF="refs/pull/99/merge", GITHUB_BASE_REF="reg",
            GITHUB_HEAD_REF="integration/590-ci-under-10", GITHUB_REPOSITORY="example/project",
            GITHUB_WORKFLOW_REF="example/project/.github/workflows/integration-ci.yml@refs/pull/99/merge",
            GITHUB_SHA=commit, GITHUB_RUN_ID="82", GITHUB_RUN_ATTEMPT="1")
        result = self.ci_gate("scope", base)
        self.assertEqual(result.returncode, 0, result.stdout)
        scope = dict(line.split("=", 1) for line in result.stdout.splitlines())
        self.assertEqual(scope["base"], base)
        self.assertTrue(scope["stamp"].startswith(
            "example/project/.github/workflows/integration-ci.yml@refs/pull/99/merge:"))
        for changes in ({"GITHUB_BASE_REF": "main"}, {"GITHUB_HEAD_REF": "task/590"},
                        {"GITHUB_WORKFLOW_REF": "example/project/.github/workflows/ci.yml@refs/pull/99/merge"},
                        {"GITHUB_JOB": "quick"}):
            with self.subTest(changes=changes):
                original = {key: self.env[key] for key in changes}
                self.env.update(changes)
                result = self.ci_gate("scope", base)
                self.assertNotEqual(result.returncode, 0)
                self.env.update(original)

    def ci_needs(self, scope):
        def job(**outputs):
            return dict(result="success", outputs=outputs)

        stamp = scope["stamp"].removesuffix(":security")
        return dict(security=job(**scope, scope="success", scan="success"),
                    delivery=job(tests="success", artifact="11"),
                    quick=job(tests="success", deploy="success", artifact="12"),
                    browser_accept=job(tests="success", artifact="13"),
                    mysql=job(full="success", faults="success", full_artifact="14",
                              full_stamp=stamp + ":mysql:full", race_stamp=stamp + ":mysql:race",
                              traffic_stamp=stamp + ":mysql:traffic", race="skipped", verify="success",
                              traffic="skipped", explain="success"))

    def ci_tests(self):
        self.gitleaks("8.30.1")
        from check_mysql_faults import REQUIRED_CI_SELF_TESTS
        traffic = dict(parameters=dict(protocol=3), contracts=dict(A="workbench", B="workbench"))
        cases = sorted(REQUIRED_CI_SELF_TESTS | check_db_traffic.required_ci_tests(traffic))
        (self.repo / "scripts/test_run_tests.py").write_text("""
import json, unittest
class Base:
    def test_inherited(self): pass
class First(Base, unittest.TestCase):
    def test_report_binds_billing_contract_to_each_build(self): pass
class Second(Base, unittest.TestCase): pass
""" + f"names = {cases!r}\n" + """
for name in names:
    module, owner, method = name.split(".")
    if owner not in globals():
        globals()[owner] = type(owner, (unittest.TestCase,), {"__module__": module})
    setattr(globals()[owner], method, lambda self: None)
if __name__ == "__main__":
    names.extend("test_run_tests.First." + name for name in unittest.TestLoader().getTestCaseNames(First))
    names.append("test_run_tests.Second.test_inherited")
    print(json.dumps(dict(started=names, passed=names)))
""")

    def ci_go_tools(self):
        self.tool("mysql", "echo 0")
        (self.tools / "go").write_text(f"#!{sys.executable}\n" + """
import json, os, re, sys
args = sys.argv[1:]
if args == ["version"]:
    print("go version go1.25.7 linux/amd64")
elif args[0] == "list":
    print("relaygauge/internal/relaygauge pass")
    if args[-1] == "./...":
        print("relaygauge/internal/gptmodel pass")
        print("relaygauge/cmd/example skip")
elif args[0] == "env":
    print(json.dumps(dict(GOVERSION="go1.25.7", GOOS="linux", GOARCH="amd64", GOAMD64="v1",
                          GOFLAGS="", CGO_ENABLED="1", GOEXPERIMENT="", GOFIPS140="off", GOWORK="")))
else:
    quick = os.getenv("RELAYGAUGE_TEST_TIMINGS") != "1"
    for package, names in (("internal/gptmodel", []),
                           ("internal/relaygauge", ["TestFirst", "TestFixtureMySQL", "TestNodeConfigConcurrentFieldsMySQL",
                                                     "TestLocalWorkspaceMySQL", "TestIsText"]),
                           ("cmd/example", [])):
        if "./..." not in args and "relaygauge/" + package not in args:
            continue
        def event(action, **data):
            print(json.dumps(dict(Action=action, Package="relaygauge/" + package, **data)))
        for name in names:
            if "-run" in args and not re.search(args[args.index("-run") + 1], name):
                continue
            if "-skip" in args and re.search(args[args.index("-skip") + 1], name):
                continue
            event("run", Test=name)
            if name.endswith("MySQL") and quick:
                event("output", Test=name, Output="run ./scripts/test.sh full for a disposable MySQL instance")
                event("skip", Test=name)
            else:
                if name.endswith("MySQL"):
                    for phase in ("create_database", "drop_database", "drop_user"):
                        event("output", Test=name, Output="test_phase " + phase + " 10000")
                event("pass", Test=name)
        event("skip" if package == "cmd/example" else "pass")
""")

    def ci_go_full(self, report):
        # 只运行合成 Go 阶段，数据库和工具全部为本地替身。
        script = """
import json, os, sys
from types import SimpleNamespace
sys.path.insert(0, "scripts")
import run_tests, test_manifest
report = dict(ci=test_manifest.ci_plan("full"))
env = run_tests.test_environment(os.environ, "full")
env.update(PELICAN_TEST_MYSQL_USER="fixture", PELICAN_TEST_MYSQL_PASSWORD="", PELICAN_TEST_MYSQL_SOCKET="")
run_tests.run_go(SimpleNamespace(mode="full", parallel=4, shuffle=False), env, None, report)
print(json.dumps(report))
"""
        result = subprocess.run([sys.executable, "-I", "-B", "-c", script], cwd=self.repo, env=self.env,
                                capture_output=True, text=True, timeout=15)
        self.assertEqual(result.returncode, 0, result.stderr)
        actual = json.loads(result.stdout.splitlines()[-1])
        report["ci"].update(actual.pop("ci"))
        report.update(actual)

    def ci_reports(self, *, exempt=False, go=False):
        base = self.commit()
        self.git("update-ref", "refs/remotes/origin/main", base)
        self.ci_tests()
        entry = self.repo / "scripts/test_run_tests.py"
        entry.write_text(entry.read_text().replace('if __name__ == "__main__":', """
import sys
if __name__ == "__main__" and "--ci-results" not in sys.argv:
    from check_mysql_faults import REQUIRED_SELF_TESTS
    print(json.dumps(sorted(REQUIRED_SELF_TESTS)))
elif __name__ == "__main__":"""))
        full = self.mysql_report(docs_only=exempt, go=True)
        commit = full["commit"]
        self.ci_environment("security", commit)
        result = self.ci_gate("scope")
        self.assertEqual(result.returncode, 0, result.stdout)
        scope = dict(line.split("=", 1) for line in result.stdout.splitlines())
        self.assertEqual((scope["traffic"], scope["race"]), ("false", "exempt") if exempt else ("true", "required"))
        needs = self.ci_needs(scope)
        if not exempt:
            needs["mysql"]["outputs"].update(traffic="success", race="success", explain="skipped",
                                             race_artifact="15", traffic_artifact="16")
        reports = {}
        for role in ("quick", "delivery"):
            self.ci_environment(role, commit)
            self.ci_go_tools()
            result, reports[role] = self.reported(role, "--ci-role", role)
            self.assertEqual(result.returncode, 0, result.stdout + "\nCI Go evidence " + json.dumps(
                {key: reports[role].get(key) for key in ("ci", "go_started", "go_packages", "go_commands", "evidence")},
                sort_keys=True))
        self.ci_environment("full", commit)
        full.update(formal=False, evidence=dict(valid=False, reasons=["pending_round"]))
        del full["orchestrator_passed"]
        for index, (role, mode, job, parallel) in enumerate((
                ("full", "full", "mysql", 4), ("accept", "accept", "browser_accept", 8),
                ("race", "race", "mysql", 4), ("traffic", "db-traffic", "mysql", 8)), 1):
            if exempt and role in ("race", "traffic"):
                continue
            record = reports[role] = deepcopy(full)
            record.update(mode=mode, parallel=parallel, go_parallel=parallel, run_id=str(index) * 32,
                          ci=dict(deepcopy(reports["quick"]["ci"]), role=role, mode=mode, job=job, parallel=parallel,
                                  suite=role if job == "mysql" else None))
            if role == "race":
                race_script = ("import json,sys; sys.path.insert(0,'scripts'); "
                               "import test_manifest; print(json.dumps(test_manifest.ci_plan('race'))) ")
                race_plan = json.loads(subprocess.check_output([sys.executable, "-I", "-B", "-c", race_script],
                                                               cwd=self.repo, env=self.env, text=True))
                record["ci"].update(go_packages=race_plan["go_packages"], test_filters=race_plan["test_filters"])
                names = [run_tests.evidence.GO_PREFIX + name
                         for package, tests in race_plan["test_filters"].items() for name in tests]
                record.update(go_started=names, race_started=names,
                              tests={name: dict(status="pass", seconds=1, phases=record["phases"]) for name in names},
                              go_packages=race_plan["go_packages"])
            if role not in ("quick", "full", "race"):
                record["ci"].pop("test_filters", None)
            for key in ("node", "node_files", "node_counts", "node_results"):
                del record[key]
            if role == "full":
                record["ci"]["pending"]["node_tests"] = dict(
                    source="quick", files={"web/fixture.test.cjs": [["first"], ["second"]]})
                record.update(go_cached=[], go_commands=[["go", "test", "-json", "-trimpath", "-timeout=40m",
                                                         "-parallel=4", "-count=1", "./..."]])
            else:
                if role != "race":
                    del record["ci"]["go_packages"]
                for key in ("mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"):
                    del record[key]
                del record["preflight"]["node"]
            if role == "accept":
                self.add_browser_evidence(record)
                name = run_tests.evidence.GO_PREFIX + "TestLocalWorkspaceMySQL"
                record["go_started"] = [name]
                record["tests"] = {key: item for key, item in record["tests"].items() if key.startswith(name)}
                record["go_packages"] = {"relaygauge/internal/relaygauge": "pass"}
            if role == "race":
                record.update(race_started=record["go_started"])
                record["preflight"].update(cgo=record["preflight"]["git"], cc=record["preflight"]["git"])
            phases = ["mysql_lifecycle", "mysql_startup", "db_traffic" if role == "traffic" else "go_tests",
                      "mysql_cleanup"]
            if role == "full":
                phases = [*phases[:2], "mysql_fault_tests", *phases[2:]]
            self.record_stages(record, phases)
            record["planned_stages"].remove("orchestrator_tests")
            for key, field in (("stages", "name"), ("checkpoints", "point")):
                record[key] = [item for item in record[key] if item[field] != "orchestrator_tests"]
        self.ci_go_full(reports["full"])
        if not exempt:
            self.ci_traffic(reports["traffic"])
        return needs, reports

    def ci_traffic(self, report):
        traffic = TrafficTests().sample_report()["traffic"]
        commit = report["commit"]
        traffic.update(paired_versions=True, commits=dict.fromkeys("AB", commit), storage=report["mysql_storage"])
        traffic['extra_instances'] = [dict(scenario=name, pair=pair, mysql_storage=report["mysql_storage"],
                                           mysql_identity="pass", mysql_inventory="pass", cleanup="pass")
                                      for name, pair, _ in list(db_traffic.schedule(True))[2::2]]
        report.update(baseline=commit, traffic=traffic, go_runs=[])
        report["preflight"]["baseline"] = dict(report["preflight"]["git"], commit=commit)
        common = {key: report.pop(key) for key in ("go_packages", "go_parallel", "go_seconds", "go_exit",
                                                   "shuffle_seeds", "phases", "create_table_seconds")}
        for key in ("tests", "go_started"):
            del report[key]
        def run(build, test):
            name = run_tests.evidence.GO_PREFIX + test
            entry = dict(common, test=test, build=build, stages=[dict(report["stages"][0], name="go_tests")],
                         go_started=[name], tests={name: dict(status="pass", seconds=1, phases=common["phases"])})
            report["go_runs"].append(entry)
            report["checkpoints"].insert(-3, dict(report["checkpoints"][0], point="traffic_run"))
            return entry
        for arm in "AB":
            for test in test_manifest.TRAFFIC_CALIBRATIONS:
                run(arm, test)
        for window in traffic["windows"]:
            window["Start"] = "2026-01-01T00:00:00Z"
            run(window["arm"], test_manifest.TRAFFIC_WINDOW)["window"] = db_traffic.evidence(window, 1)
        traffic["verdict"] = db_traffic.evaluate(traffic)

    def write_artifacts(self, reports, artifacts):
        root = self.tools / "evidence"
        for role, index in artifacts.items():
            folder = root / str(index)
            folder.mkdir(parents=True, exist_ok=True)
            (folder / f"relaygauge-{role}.json").write_text(json.dumps(reports[role]))
        return root

    QUICK_ARTIFACTS = dict(delivery=11, quick=12, accept=13, full=14)

    def test_ci_exempt_round_needs_fresh_evidence_after_rerun(self):
        needs, reports = self.ci_reports(exempt=True)
        root = self.tools / "evidence"
        for attempt in ("2", "3"):
            if attempt == "3":
                self.env["GITHUB_RUN_ATTEMPT"] = attempt
                self.assertNotEqual(self.ci_gate("round", root, needs=needs).returncode, 0)
                for job in ("security", "mysql"):
                    for key, value in needs[job]["outputs"].items():
                        if key.endswith("stamp"):
                            needs[job]["outputs"][key] = value.replace(":81:2:", ":81:3:")
                self.assertNotEqual(self.ci_gate("round", root, needs=needs).returncode, 0)
            for role in self.QUICK_ARTIFACTS:
                reports[role]["ci"]["attempt"] = attempt
            self.write_artifacts(reports, self.QUICK_ARTIFACTS)
            result = self.ci_gate("round", root, needs=needs)
            self.assertEqual(result.returncode, 0, result.stdout)
            for role in ("race", "traffic"):
                self.assertIn(role + " 免测", result.stdout)
            self.assertIn(needs["security"]["outputs"]["base"], result.stdout)

    def ci_quick_round(self, needs, reports):
        root = self.write_artifacts(reports, self.QUICK_ARTIFACTS)
        return self.ci_gate("round", root, needs=needs)

    def test_ci_round_full_needs_direct_quick_node_results(self):
        needs, reports = self.ci_reports(exempt=True)

        def verify(ok, reason):
            result = self.ci_quick_round(needs, reports)
            self.assertEqual(result.returncode == 0, ok, result.stdout)
            self.assertIn(reason, result.stdout)
            return result.stdout

        self.assertNotIn("go_cases", reports["full"]["ci"]["pending"])
        self.assertIn("web/fixture.test.cjs", verify(True, "full → quick"))
        quick = reports["quick"]
        item, = quick["node_results"]
        for state in ("failure", "cancelled", "skipped"):
            with patch.dict(needs["quick"], result=state):
                verify(False, "quick: " + state)
        for change in (dict(path=["second"]), dict(path=["renamed"]), dict(status="running"),
                       dict(status="skip"), dict(status="cancelled"), dict(status="todo"), dict(status="fail")):
            with self.subTest(change=change), patch.dict(item["outcomes"][0], change):
                verify(False, "first")
        with patch.dict(item, outcomes=item["outcomes"][:1]):
            verify(False, "second")
        with patch.dict(quick, node_results=[]):
            verify(False, "web/fixture.test.cjs")
        with patch.dict(item["outcomes"][0], skipped=True):
            verify(False, "web/fixture.test.cjs")
        with patch.dict(item, reason="aborted"):
            verify(False, "web/fixture.test.cjs")
        full = reports["full"]
        ref = full["ci"]["pending"]["node_tests"]
        for change in (dict(source="accept"), dict(files={}), dict(files={"web/fixture.test.cjs": [["first"]]})):
            with patch.dict(ref, change):
                verify(False, "full")
        with patch.dict(full, node_results=[item]):
            verify(False, "full")
        with patch.dict(full["preflight"], node={}):
            verify(False, "full")

    def test_ci_round_binds_each_artifact_and_each_reference_to_this_attempt(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        timeouts = [int(line.split("timeout-minutes:", 1)[1].strip())
                    for line in workflow.splitlines() if "timeout-minutes:" in line]
        self.assertTrue(timeouts and all(1 <= value <= 10 for value in timeouts), timeouts)
        mysql_job = workflow.split("  mysql:\n", 1)[1].split("\n  full:\n", 1)[0]
        self.assertNotIn("apt-get", mysql_job)
        for role in ("full", "race"):
            for executor in range(test_manifest.CI_SHARD_COUNT):
                self.assertIn(f"slot: {role}-{executor}", mysql_job)

        needs, reports = self.ci_reports()
        artifacts = dict(self.QUICK_ARTIFACTS, race=15, traffic=16)

        def verify(ok, reason=""):
            root = self.write_artifacts(reports, artifacts)
            result = self.ci_gate("round", root, needs=needs)
            self.assertEqual(result.returncode == 0, ok, result.stdout)
            self.assertIn(reason, result.stdout)
            return result.stdout

        summary = verify(True, "已核验")
        self.exercise_matrix_evidence(needs, reports)
        for role in ("quick", "accept", "full", "traffic", "race"):
            self.assertIn(role + " → delivery", summary)
        self.assertIn("test_run_tests.Second.test_inherited", summary)
        with patch.dict(needs["mysql"]["outputs"], full_artifact="15", race_artifact="14"):
            verify(False, "full")
        for role, field, value in (("quick", "attempt", "1"), ("full", "repository", "example/other"),
                                   ("race", "actions_run_id", "80"), ("accept", "pending", {}),
                                   ("delivery", "workflow", "other"), ("traffic", "suite", "full")):
            with self.subTest(field=field), patch.dict(reports[role]["ci"], {field: value}):
                verify(False, role)
        with patch.dict(reports["delivery"], orchestrator_passed=reports["delivery"]["orchestrator_passed"][:-1]):
            verify(False, "Second.test_inherited")
        with patch.dict(reports["quick"]["ci"]["pending"]["orchestrator_tests"], source="full"):
            verify(False, "quick")
        ref = reports["accept"]["ci"]["pending"]["orchestrator_tests"]
        wrong = ref["cases"].copy()
        wrong[wrong.index("test_run_tests.Second.test_inherited")] = "test_run_tests.First.test_inherited"
        with patch.dict(ref, cases=wrong):
            verify(False, "Second.test_inherited")
        for role, change in (("delivery", dict(orchestrator_count=0)), ("full", dict(race_started=["extra"])),
                             ("full", dict(mysql_fault_evidence=[])), ("accept", dict(accept="fail")),
                             ("race", dict(race_started=[])), ("traffic", dict(go_runs=[])),
                             ("race", dict(mysql_inventory="fail")), ("quick", dict(orchestrator_passed=[])),
                             ("full", dict(process_cleanup="unverified")), ("accept", dict(mysql_identity="fail"))):
            with self.subTest(role=role), patch.dict(reports[role], change):
                verify(False, role)

    def exercise_matrix_evidence(self, needs, reports):
        """Exercise the legacy matrix aggregator without adding another slow suite case."""
        ctx = dict(repository="example/project", workflow=".github/workflows/ci.yml", ref="refs/heads/reg",
                   sha=reports["full"]["commit"], actions_run_id="81", attempt="2")
        delivery = dict(reports["delivery"], shard_run_ids=[reports["delivery"]["run_id"]])
        verifier = patch("ci_delivery.verify", return_value=delivery)
        verifier.start()
        self.addCleanup(verifier.stop)
        root = self.tools / "legacy-evidence"
        root.mkdir(exist_ok=True)
        artifacts = {"delivery": "31", "quick": "32", "accept": "33"}
        for role, artifact in artifacts.items():
            folder = root / str(artifact)
            folder.mkdir()
            (folder / f"relaygauge-{role}.json").write_text(json.dumps(reports[role]))
        matrix = root / "mysql"
        matrix.mkdir()
        keys = {f"full-{i}" for i in range(test_manifest.CI_SHARD_COUNT)}
        keys |= {f"race-{i}" for i in range(test_manifest.CI_SHARD_COUNT)}
        keys.add("traffic")
        base_plan = ci_evidence.ci_plan

        def plan(role, executor=None):
            if role not in ("full", "race"):
                return base_plan(role, executor=executor)
            names = [f"Test{role.title()}{index}" for index in range(10)]
            selected = names if executor is None else [name for index, name in enumerate(names)
                                                       if index % test_manifest.CI_SHARD_COUNT == executor]
            return {"test_filters": {"relaygauge/internal/relaygauge": selected}}

        for offset, key in enumerate(sorted(keys), 40):
            if key == "traffic":
                role, executor, suffix = "traffic", None, ""
            else:
                role, raw = key.rsplit("-", 1)
                executor, suffix = int(raw), f"-{raw}"
            report = deepcopy(reports[role])
            report["run_id"] = f"{offset:032x}"
            report["ci"]["executor"] = executor
            if role in ("full", "race"):
                names = plan(role, executor)["test_filters"]["relaygauge/internal/relaygauge"]
                report["ci"]["test_filters"] = {"relaygauge/internal/relaygauge": names}
                started = [run_tests.evidence.GO_PREFIX + name for name in names]
                report["go_started"] = started
                report["tests"] = {name: dict(status="pass", seconds=1, phases=report["phases"])
                                   for name in started}
                if role == "race":
                    report["race_started"] = started
            artifact = matrix / f"relaygauge-mysql-{key}-81-2"
            artifact.mkdir()
            (artifact / f"relaygauge-{role}{suffix}.json").write_text(json.dumps(report))

        with patch.object(ci_evidence, "single_artifacts", return_value=(artifacts, needs["security"]["outputs"])), \
                patch.object(ci_evidence, "ci_plan", side_effect=plan), \
                patch.object(ci_evidence, "verify_shard") as checked:
            summary = ci_evidence.verify_matrix_round(ctx, needs, root)
        self.assertIn("full-0 实跑", summary)
        self.assertIn("race-4 实跑", summary)
        executors = {call.args[3] for call in checked.call_args_list
                     if len(call.args) > 3 and call.args[1] in ("full", "race")}
        self.assertEqual(executors, set(range(test_manifest.CI_SHARD_COUNT)))

        # Matrix job outputs are intentionally absent from the trust path.
        with patch.dict(needs["mysql"]["outputs"], full_artifact="random", race_artifact="random"):
            with patch.object(ci_evidence, "single_artifacts", return_value=(artifacts, needs["security"]["outputs"])), \
                    patch.object(ci_evidence, "ci_plan", side_effect=plan), \
                    patch.object(ci_evidence, "verify_shard"):
                ci_evidence.verify_matrix_round(ctx, needs, root)
        with patch.object(ci_evidence, "single_artifacts", return_value=(artifacts, dict(
                needs["security"]["outputs"], traffic="false", race="exempt"))), \
                patch.object(ci_evidence, "ci_plan", side_effect=plan), patch.object(ci_evidence, "verify_shard"):
            for key in sorted(keys):
                if key.startswith("full-"):
                    continue
                path = matrix / f"relaygauge-mysql-{key}-81-2" / f"relaygauge-{key}.json"
                role, _, raw = key.partition("-")
                receipt = ci_evidence.stamp(ctx, f"mysql:{role}:{raw}") + ":skipped:success"
                path.write_text(json.dumps(receipt))
            ci_evidence.verify_matrix_round(ctx, needs, root)
            for invalid in (receipt.replace(":81:2:", ":81:1:"), receipt.replace("skipped", "success"),
                            receipt.replace("success", "failure")):
                path.write_text(json.dumps(invalid))
                with self.assertRaisesRegex(run_tests.evidence.Rejected, "免测步骤"):
                    ci_evidence.verify_matrix_round(ctx, needs, root)
        shutil.rmtree(matrix / "relaygauge-mysql-full-4-81-2")
        with patch.object(ci_evidence, "single_artifacts", return_value=(artifacts, needs["security"]["outputs"])), \
                patch.object(ci_evidence, "ci_plan", side_effect=plan), \
                patch.object(ci_evidence, "verify_shard"):
            with self.assertRaisesRegex(run_tests.evidence.Rejected, "缺失|不符"):
                ci_evidence.verify_matrix_round(ctx, needs, root)

    def test_ci_delivery_checks_each_start_and_pass_not_just_required_subset(self):
        self.ci_tests()
        self.ci_environment("delivery", self.commit())
        cmd = ("delivery", "--ci-role", "delivery")
        result, report = self.reported(*cmd)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertFalse(report["ci"]["pending"])
        missing = "test_run_tests.Second.test_inherited"
        self.assertIn(missing, report["orchestrator_passed"])
        self.assertEqual(report["orchestrator_started"], report["orchestrator_passed"])
        self.assertEqual(set(report["python_counts"]),
                         self.github | self.security | self.agent_suites | set(test_manifest.RESOURCE_SUITES) | {"scripts/test_feature_map.py"})
        entry = self.repo / "scripts/test_run_tests.py"
        source = entry.read_text()
        entry.write_text(source.replace("passed=names", "passed=names[:-1]") + "\nif __name__ == '__main__': raise SystemExit(1)\n")
        self.ci_environment("delivery", self.commit())
        result, failed = self.reported(*cmd)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(missing, result.stdout)
        self.assertIn(missing, failed["orchestrator_started"])
        self.assertNotIn(missing, failed["orchestrator_passed"])
        for replacement in ("started=names[:-1]", "passed=names[:-1] + names[:1]", "passed=names * 2"):
            entry.write_text(source.replace(replacement.split("=")[0] + "=names", replacement))
            self.ci_environment("delivery", self.commit())
            result, report = self.reported(*cmd)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("编排器自测", result.stdout)
            self.assertFalse(report["python_counts"])

    def node_quick(self, source, output):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        self.ci_tests()
        (self.repo / "web/fixture.test.cjs").write_text('const test = require("node:test");\n' + source)
        self.tool("node", f"""case "$1:$3" in
--test:--help) ;;
--test:*) {output} ;;
*) echo v24.0.0;; esac""")
        self.ci_environment("quick", self.commit())
        return self.reported("quick", "--ci-role", "quick")

    def test_ci_node_reports_complete_paths_for_shared_test_bodies(self):
        result, report = self.node_quick("""
const check = value => async () => {};
test("first", async (t) => {
  await t.test("child", check(1));
});
test("second", async t => {
  await t.test("child", check(2));
});
""", """echo 'TAP version 13
# Subtest: first
    # Subtest: child
    ok 1 - child
    1..1
ok 1 - first
# Subtest: second
    # Subtest: child
    ok 1 - child
    1..1
ok 2 - second
1..2
# tests 4
# pass 4
# fail 0
# skipped 0
# cancelled 0
# todo 0'""")
        self.assertEqual(result.returncode, 0, result.stdout)
        item, = report["node_results"]
        self.assertEqual(item["outcomes"], [
            dict(path=["first", "child"], status="pass"), dict(path=["first"], status="pass"),
            dict(path=["second", "child"], status="pass"), dict(path=["second"], status="pass")])

    def test_ci_node_checks_current_names_without_running_declarations(self):
        result, report = self.node_quick("""
throw new Error("must not load this file");
test("first", async t => {
  await t.test("renamed", () => {});
});
""", """echo 'TAP version 13
# Subtest: first
    # Subtest: old
    ok 1 - old
    1..1
ok 1 - first
1..1
# tests 2
# pass 2
# fail 0
# skipped 0
# cancelled 0
# todo 0'""")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("web/fixture.test.cjs", result.stdout)
        self.assertIn("renamed", result.stdout)
        self.assertEqual(report["node"], "fail")
        self.assertEqual(report["status"], "fail")

    def test_ci_node_registration_must_be_unambiguous(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        self.ci_tests()
        file = self.repo / "web/fixture.test.cjs"
        known = file.read_text()
        for extra in ('test(name, check);', 'test("first", check);', 'await t.test("orphan", check);',
                      't["test"](name, check);', 'ctx["test"](String(row), check);',
                      'ctx?.test(String(row), check);', 'value/g.test(String(row), check);',
                      'const alias = test;', 'test.skip("skip", check);', r'test("a\\nb", check);',
                      'test("parent", async context => {\n  await context.test(name, check);\n});'):
            with self.subTest(extra=extra):
                file.write_text(known + extra)
                self.ci_environment("quick", self.commit())
                result, _ = self.reported("quick", "--ci-role", "quick")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("web/fixture.test.cjs:4", result.stdout)

    def test_ci_node_empty_rows_cannot_hide_context_registration(self):
        result, _ = self.node_quick("""const rows = [];
async function register(ctx) {
  for (const row of rows) await ctx.test(String(row), () => {});
}
test("parent", register);
""", """echo 'TAP version 13
# Subtest: parent
ok 1 - parent
1..1
# tests 1
# pass 1
# fail 0
# skipped 0
# cancelled 0
# todo 0'""")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("web/fixture.test.cjs:4", result.stdout)

    def test_ci_node_rejects_incomplete_or_inconsistent_tap(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        self.ci_tests()
        self.ci_environment("quick", self.commit())
        tool = self.tools / "node"
        original = tool.read_text()
        for old, new in (("1..2", "1..3"), ("1..2", "# Subtest: extra\n1..2"),
                         ("ok 1 - first", "ok 1 - other"), ("ok 1 - first", "ok 1 - first # SKIP"),
                         ("ok 2", "ok 1"), ("ok 2", "    ok 2"), ("# Subtest: first", "")):
            with self.subTest(new=new):
                tool.write_text(original.replace(old, new))
                result, report = self.reported("quick", "--ci-role", "quick")
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(report["node"], "fail")
                self.assertIn("web/fixture.test.cjs", result.stdout)

    def test_ci_node_failure_reaps_concurrent_file(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        self.ci_tests()
        fixture = self.repo / "web/fixture.test.cjs"
        shutil.copyfile(fixture, fixture.with_name("second.test.cjs"))
        self.tool("node", """case "$1:$3" in
--test:--help) ;;
--test:web/fixture.test.cjs) exec python3 -c '
import pathlib, time
peer = pathlib.Path(".git/second.pid")
for _ in range(300):
    if peer.exists() and peer.read_text().strip().isdigit():
        raise SystemExit(7)
    time.sleep(0.01)
raise SystemExit(8)' ;;
--test:web/second.test.cjs) echo "$$" > .git/second.pid; exec python3 -c 'import time; time.sleep(30)' ;;
*) echo v24.0.0;; esac""")
        self.ci_environment("quick", self.commit())
        result, report = self.reported("quick", "--ci-role", "quick")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["node"], "fail")
        self.assertEqual(report["node_results"][0]["exit"], 7)
        self.assertEqual(report["process_cleanup"], "pass")
        with self.assertRaises(ProcessLookupError):
            os.kill(int((self.repo / ".git/second.pid").read_text()), 0)

    def test_ci_node_early_exit_preserves_only_safe_diagnostics(self):
        result, report = self.node_quick('test("first", () => {});', """echo 'SyntaxError: private-marker' >&2; exit 7""")
        self.assertNotEqual(result.returncode, 0)
        item, = report["node_results"]
        self.assertEqual((item["file"], item["exit"], item["outcomes"]), ("web/fixture.test.cjs", 7, []))
        self.assertIn("SyntaxError", item["reason"])
        self.assertIn("7", result.stdout)
        self.assertNotIn("private-marker", result.stdout + json.dumps(report))

        self.tool("node", """case "$1:$3" in
--test:--help) ;;
--test:*) echo 'TAP version 13
# Subtest: web/fixture.test.cjs
not ok 1 - web/fixture.test.cjs
  ---
  exitCode: ~
  signal: "SIGTERM"
  error: private-marker
  ...'
exit 1;;
*) echo v24.0.0;; esac""")
        result, report = self.reported("quick", "--ci-role", "quick")
        self.assertNotEqual(result.returncode, 0)
        item, = report["node_results"]
        self.assertEqual(item["outcomes"], [])
        self.assertIn("SIGTERM", item["reason"])
        self.assertIn("SIGTERM", result.stdout)
        self.assertNotIn("private-marker", result.stdout + json.dumps(report))

    def test_ci_node_cancelled_child_and_unfinished_parent_are_not_passes(self):
        result, report = self.node_quick("""
test('parent', async t => {
  await t.test('child', () => {});
});
""", """echo "TAP version 13
# Subtest: parent
    # Subtest: child
    not ok 1 - child
      ---
      failureType: 'cancelledByParent'
      error: 'private-marker'
      ..."; exit 1""")
        self.assertNotEqual(result.returncode, 0)
        item, = report["node_results"]
        self.assertEqual(item["outcomes"], [dict(path=["parent", "child"], status="cancelled"),
                                             dict(path=["parent"], status="incomplete")])
        self.assertIn("parent → child", result.stdout)
        self.assertNotIn("private-marker", result.stdout + json.dumps(report))

    def test_ci_go_assigns_each_case_to_one_ci_role(self):
        needs, reports = self.ci_reports(exempt=True, go=True)
        full, quick = reports["full"], reports["quick"]
        quick_names = set(quick["go_started"])
        full_names = set(full["go_started"])
        self.assertTrue(quick_names)
        self.assertTrue(full_names)
        self.assertFalse(quick_names & full_names)
        self.assertIn("relaygauge/internal/relaygauge/TestFirst", quick_names)
        self.assertNotIn("relaygauge/internal/relaygauge/TestFirst", full_names)
        self.assertIn("relaygauge/internal/relaygauge/TestFixtureMySQL", full_names)
        self.assertEqual(full["go_packages"]["relaygauge/cmd/example"], "skip")
        result = self.ci_quick_round(needs, reports)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(full["ci"]["pending"]), {"orchestrator_tests", "node_tests"})
        self.assertIn("full → delivery", result.stdout)
        self.assertIn('web/fixture.test.cjs ["first"]', result.stdout)
        self.assertIn("full → quick：已核验 Node", result.stdout)

    def test_ci_go_rejects_incomplete_or_conflicting_evidence(self):
        needs, reports = self.ci_reports(exempt=True, go=True)
        quick, full = reports["quick"], reports["full"]
        parent = "relaygauge/internal/relaygauge/TestFirst"

        def reject(reason):
            result = self.ci_quick_round(needs, reports)
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertIn(reason, result.stdout)

        with patch.dict(quick, node_results=[]):
            reject("web/fixture.test.cjs")
        with patch.dict(quick["tests"]):
            del quick["tests"][parent]
            reject(parent)
        with patch.dict(full["tests"], {parent: quick["tests"][parent]}):
            reject("用例与选测不符")
        with patch.dict(quick["tests"][parent], status="skip"):
            reject("quick:")
        with patch.dict(quick, go_started=quick["go_started"] + [parent]):
            reject("Go 顶层用例")
        with patch.dict(quick, go_cached=["relaygauge/internal/relaygauge"]):
            reject("缓存")
        with patch.dict(quick, go_commands=[["go", "test", "./..."]]):
            reject("参数")
        with patch.dict(full["go_packages"]):
            del full["go_packages"]["relaygauge/internal/relaygauge"]
            reject("relaygauge/internal/relaygauge")
        with patch.dict(full["go_packages"], {"relaygauge/cmd/example": "fail"}):
            reject("cmd/example")

    def test_ci_go_round_rejects_missing_owned_case_and_wrong_command(self):
        needs, reports = self.ci_reports(exempt=True, go=True)

        def verify(ok, reason):
            result = self.ci_quick_round(needs, reports)
            self.assertEqual(result.returncode == 0, ok, result.stdout)
            self.assertIn(reason, result.stdout)

        verify(True, "full 实跑")
        full = reports["full"]
        self.assertNotIn("go_cases", full["ci"]["pending"])
        parent = "relaygauge/internal/relaygauge/TestFixtureMySQL"
        with patch.dict(full["tests"]):
            del full["tests"][parent]
            verify(False, "full:")
        with patch.dict(full, go_commands=[["go", "test"]]):
            verify(False, "参数")
        with patch.dict(full["tests"][parent], status="skip"):
            verify(False, "full:")
        with patch.dict(full, go_cached=["relaygauge/internal/relaygauge"]):
            verify(False, "缓存")

    def test_ci_go_requires_every_compiled_package(self):
        self.ci_tests()
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        entry = self.repo / "cmd/example/main.go"
        entry.parent.mkdir(parents=True)
        entry.write_text("package main\nfunc main() {}\n")
        self.ci_environment("quick", self.commit())
        go = self.tools / "go"
        go.write_text(go.read_text().replace("relaygauge/internal/relaygauge pass",
                                             "relaygauge/internal/relaygauge pass\nrelaygauge/cmd/example skip"))
        args = ("quick", "--ci-role", "quick")
        result, report = self.reported(*args)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])
        go.write_text(go.read_text() + """echo '{"Action":"skip","Package":"relaygauge/cmd/example"}'\n""")
        result, report = self.reported(*args)
        self.assertEqual(result.returncode, 0, result.stdout + "\nCI Go evidence " + json.dumps(
            {key: report.get(key) for key in ("ci", "go_started", "go_packages", "go_commands", "evidence")},
            sort_keys=True))
        go.write_text(go.read_text() + """echo '{"Action":"build-fail","ImportPath":"relaygauge/cmd/example"}'\n""")
        failed, _ = self.reported(*args)
        self.assertNotEqual(failed.returncode, 0)
        for status in ("fail", "pass"):
            with patch.dict(report["go_packages"], {"relaygauge/cmd/example": status}):
                path = self.tools / "report.json"
                path.write_text(json.dumps(report))
                result = self.ci_gate("quick", path)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("relaygauge/cmd/example", result.stdout)

    def test_ci_quick_is_pending_not_formal_and_still_checks_tools(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="pass")])
        (self.repo / "scripts/test_run_tests.py").write_text("""
import unittest
class Fixture(unittest.TestCase):
    def test_never_executed(self): raise AssertionError
if __name__ == "__main__": raise SystemExit(1)
""")
        commit = self.commit()
        args = ("quick", "--ci-role", "quick")
        self.assertNotEqual(self.command(*args, "--report", self.tools / "invalid").returncode, 0)
        self.ci_environment("quick", commit)
        result, report = self.reported(*args)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["ci"]["pending"], {"orchestrator_tests": dict(
            source="delivery", cases=["test_run_tests.Fixture.test_never_executed"])})
        self.assertIn("-count=1", result.stdout)
        self.assertEqual(report["go_cached"], [])
        go = self.tools / "go"
        clean = go.read_text()
        cached_event = dict(Action="output", Package="relaygauge/internal/relaygauge",
                            Output="ok    relaygauge/internal/relaygauge    (cached)")
        go.write_text(clean + f"echo '{json.dumps(cached_event)}'\n")
        cached, _ = self.reported(*args)
        self.assertNotEqual(cached.returncode, 0)
        go.write_text(clean)
        self.assertNotIn("orchestrator_tests", report["planned_stages"])
        self.assertNotIn("orchestrator_passed", report)
        self.assertFalse(report["evidence"]["valid"])
        self.assertEqual(report["node"], "pass")
        self.assertEqual(report["tests"][run_tests.evidence.GO_PREFIX + "TestFirst"]["status"], "pass")
        self.verify(report, commit, code=1)
        self.verify(dict(report, formal=True, evidence=dict(valid=True, reasons=[])), commit, code=1)
        self.assertNotEqual(self.command("quick").returncode, 0)
        (self.tools / "node").unlink()
        result, report = self.reported(*args)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["preflight"]["node"]["status"], "fail")

    def test_invalid_arguments_do_not_echo_values(self):
        for args in (("mysql-repeat", "TestFixture", "--count"), ("quick", "--parallel"),
                     ("verify-report", "--report", "file", "--commit", "HEAD"), ("cli-smoke",), ("private-marker",)):
            with self.subTest(mode=args[0]):
                result = self.command(*args, "private-marker")
                self.assertEqual(result.returncode, 2)
                self.assertNotIn("private-marker", result.stdout)

    def commit(self):
        (self.repo / ".gitignore").write_text("__pycache__/\n.venv/\n")
        self.git("add", "-A")
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "fixture", "--allow-empty")
        return self.git("rev-parse", "HEAD")

    def test_formal_requires_explicit_clean_revision_and_new_report(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        self.git("checkout", "-q", "--detach")
        command = ("affected", "--base", base)
        result, report = self.reported(*command)
        self.assertEqual(result.returncode, 0)
        self.assertFalse(report["formal"])
        self.assertFalse(report["evidence"]["valid"])
        self.verify(dict(report, formal=True, evidence={"valid": True, "reasons": []}), commit, code=1)
        result, report = self.reported(*command, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["commit"], commit)
        self.assertEqual(report["tree"], self.git("rev-parse", "HEAD^{tree}"))
        self.assertEqual(report["base"], base)
        self.assertTrue(report["evidence"]["valid"])
        path = self.tools / "report.json"
        for flags in ((), ("--report", path)):
            self.assertNotEqual(self.command(*command, "--formal", *flags).returncode, 0)
        self.assertEqual(json.loads(path.read_text()), report)
        for flags in ((), ("--base", "HEAD"), ("--base", self.base), ("--base", "missing")):
            target = self.tools / "new.json"
            target.unlink(missing_ok=True)
            self.assertNotEqual(self.command("affected", "--formal", *flags, "--report", target).returncode, 0)

    def test_affected_report_records_dependencies_and_timing(self):
        base = self.commit()
        with (self.repo / "scripts/test_issue_check.py").open("a") as stream:
            stream.write("# changed\n")
        commit = self.commit()
        for flags, target in [((), 10), (("--formal",), 30)]:
            result, report = self.reported("affected", "--base", base, *flags)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(report["format_version"], 2)
            self.assertTrue(report["policy_version"])
            self.assertEqual(report["actual_dependencies"], {"mysql": False, "browser": False})
            self.assertTrue(report["selection"]["reasons"])
            self.assertEqual(report["timing"], dict(wait_seconds=0, execution_seconds=report["seconds"],
                                                   target_seconds=target, delta_seconds=round(report["seconds"] - target, 3)))
        self.verify(report, commit)
        for change in (dict(policy_version="invalid"), dict(timing={}), dict(actual_dependencies={}),
                       dict(environment_digest=""), dict(actual_dependencies=dict(mysql=0, browser=False)),
                       dict(coordination=dict(report["coordination"], wait_seconds=-5),
                            timing=dict(report["timing"], wait_seconds=-5, execution_seconds=round(report["seconds"] + 5, 3),
                                        delta_seconds=round(report["seconds"] - 25, 3)))):
            self.verify(dict(report, **change), commit, code=1)

    def test_slow_verification_is_a_warning_and_does_not_hide_failures(self):
        # 仅给合成仓库的总计时加偏移，避免真实休眠。
        runner = self.repo / "scripts/run_tests.py"
        runner.write_text(runner.read_text().replace('report["seconds"] = round(time.monotonic() - started, 3)',
                                                     'report["seconds"] = round(time.monotonic() - started + 35, 3)'))
        base = self.commit()
        for fail in (False, True):
            with (self.repo / "scripts/test_issue_check.py").open("a") as stream:
                stream.write("        self.assertTrue(" + str(not fail) + ")\n")
            commit = self.commit()
            result, report = self.reported("affected", "--formal", "--base", base)
            self.assertIn("超出耗时目标", result.stdout)
            self.assertGreater(report["timing"]["delta_seconds"], 0)
            self.assertEqual(result.returncode != 0, fail)
            self.verify(report, commit, code=int(fail))

    def test_reuse_checks_frozen_inputs_and_never_reexecutes(self):
        first = self.commit()
        base = self.commit()
        with (self.repo / "scripts/test_issue_check.py").open("a") as stream:
            stream.write('        from pathlib import Path\n        with Path(".git/runs").open("a") as log: log.write("run")\n')
        commit = self.commit()
        flags = ("affected", "--formal", "--base", base)
        result, report = self.reported(*flags)
        self.assertEqual(result.returncode, 0, result.stdout)
        path = self.tools / "report.json"
        original = path.read_bytes()
        reuse = ("--reuse-report", path, "--no-new-risk")
        result = self.command(*flags, *reuse)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertIn(report["run_id"], result.stdout)
        self.assertEqual(path.read_bytes(), original)
        for args in (flags + reuse[:-1], ("affected", *reuse), (*flags, *reuse, "--report", self.tools / "new"),
                     (*flags[:-1], first, *reuse), (*flags, *reuse, "--parallel", "4"), (*flags, *reuse, "--shuffle")):
            self.assertNotEqual(self.command(*args).returncode, 0)
        with patch.dict(self.env, PYTHONPATH="private-marker"):
            result = self.command(*flags, *reuse)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn("private-marker", result.stdout)
        path.write_bytes(b"{")
        self.assertNotEqual(self.command(*flags, *reuse).returncode, 0)
        for change in (dict(format_version=1), dict(formal=False), dict(policy_version="outdated"),
                       dict(stages=[]), dict(selection={}), dict(process_cleanup="unverified"),
                       dict(host_os="different"), dict(python_counts={}), dict(preflight={})):
            path.write_text(json.dumps(dict(report, **change)))
            self.assertNotEqual(self.command(*flags, *reuse).returncode, 0, change)
        path.write_bytes(original)
        (self.repo / "dirty").touch()
        self.assertNotEqual(self.command(*flags, *reuse).returncode, 0)
        (self.repo / "dirty").unlink()
        git = self.tools / "git"
        executable = git.resolve()
        git.unlink()
        self.tool("git", f'if [ "$1" = "--version" ]; then echo git version 99.0.0; else exec "{executable}" "$@"; fi')
        self.assertNotEqual(self.command(*flags, *reuse).returncode, 0)
        git.unlink()
        git.symlink_to(executable)
        self.assertNotEqual(self.commit(), commit)
        self.assertNotEqual(self.command(*flags, *reuse).returncode, 0)
        self.assertEqual((self.repo / ".git/runs").read_text(), "run")

    def test_reuse_binds_go_settings_and_rejects_active_workspaces(self):
        self.go_fixture([dict(Action="run", Test="TestCompute"), dict(Action="pass", Test="TestCompute"),
                         dict(Action="pass")])
        base = self.commit()
        (self.repo / "internal/relaygauge/fixture.go").touch()
        self.commit()
        flags = ("affected", "--formal", "--base", base)
        path = self.tools / "report.json"
        reuse = (*flags, "--reuse-report", path, "--no-new-risk")
        self.env["GOWORK"] = "off"
        result, _ = self.reported(*flags)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(self.command(*reuse).returncode, 0)
        for key, value in (("GOMAXPROCS", "7"), ("GODEBUG", "asyncpreemptoff=1"), ("CGO_CFLAGS", "-DPRIVATE_TEST")):
            with self.subTest(key=key), patch.dict(self.env, {key: value}):
                self.assertNotEqual(self.command(*reuse).returncode, 0)
        work = self.tools / "go.work"
        self.env["GOWORK"] = str(work)
        work.write_text("go 1.25.7\n")
        result, _ = self.reported(*flags)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn(str(work), path.read_text())
        work.write_text("go 1.25.7\nreplace example.org/pkg => ./other\n")
        self.assertNotEqual(self.command(*reuse).returncode, 0)

    def test_historical_go_declarations_keep_v1_spacing_rule(self):
        self.go_fixture([dict(Action="run", Test="TestFirst")])
        with (self.repo / "internal/relaygauge/fixture_test.go").open("a") as stream:
            stream.write("func TestSpaced (t *testing.T) {}\n")
        source = SimpleNamespace(commit=self.commit())
        prefix = run_tests.evidence.GO_PREFIX
        with patch.object(run_tests.evidence, "git", side_effect=self.git):
            self.assertEqual(run_tests.evidence.expected_go("full", None, source), {prefix + "TestFirst", prefix + "TestSpaced"})
            self.assertEqual(run_tests.evidence.expected_go("full", None, source, historical=True), {prefix + "TestFirst"})

    def test_historical_verification_preserves_legacy_scope_and_original_report(self):
        base = self.commit()
        report = self.mysql_report()
        self.add_browser_evidence(report)
        report["browser"]["scenarios"] = [dict(report["browser"]["scenarios"][0], scenario=name)
                                          for name in ("workspace", "route")]
        for key in ("policy_version", "actual_dependencies", "timing", "environment_digest"):
            del report[key]
        for key in ("heavy", "experiments"):
            del report["coordination"][key]
        report["orchestrator_passed"] = sorted(LEGACY_SELF_TESTS)
        report.update(mode="affected", base=base, format_version=1, selection=dict(
            paths=self.git("diff", "--name-only", base, "HEAD").splitlines(),
            accept=True, full=True, go=True, go_packages=["./..."], go_regex=[], go_test_files=[],
            needs_mysql=True, node=True, node_all=True, node_files=[], python_tests=[], tooling=False,
            reasons=["Go 入口或依赖改动 → 全部 Go 回归",
                     "internal/relaygauge/fixture_test.go → 同名 Go 测试 internal/relaygauge/fixture_test.go（2 个顶层用例）",
                     "requirements.txt → 浏览器验收依赖", "web/fixture.test.cjs → 同名 Node 测试 web/fixture.test.cjs",
                     "完整回归范围 → 全部 Go 与 Node 测试", "涉及工作台或验收流程 → 本地浏览器、扩展及路线验收",
                     "包含独立 Go 包改动 → 该包运行全部测试"]))
        flags = ("--base", base, "--require-mysql", "--require-browser")
        self.assertIn("历史", self.verify(report, "HEAD", *flags, "--historical"))
        self.verify(report, "HEAD", *flags, code=1)
        result = self.command("affected", "--formal", "--base", base, "--no-new-risk",
                              "--reuse-report", self.tools / "review.json")
        self.assertNotEqual(result.returncode, 0)
        for change in (dict(mysql_fault_evidence=[]), dict(orchestrator_passed=[]),
                       dict(selection=dict(report["selection"], reasons=[])), dict(actual_dependencies={})):
            self.verify(dict(report, **change), "HEAD", *flags, "--historical", code=1)

    def test_local_parallel_suites_coordinate_and_replay(self):
        # 固定合成容量，使单核机器也能检查同一批次的调度和互斥。
        runner = self.repo / "scripts/run_tests.py"
        runner.write_text(runner.read_text().replace("return max(1, min(limit, cpus, (available or 0) // 1024**3))",
                                                     "return limit"))
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        flags = ("affected", "--base", base, "--formal")
        serial, one = self.reported(*flags, "--local-workers", "1")
        self.assertEqual(serial.returncode, 0, serial.stdout)
        self.assertEqual(one["coordination"]["status"], "not_required")
        self.verify(one, commit)
        import fcntl
        with (self.repo / ".git/relaygauge-heavy.slot").open("w") as lock:
            os.fchmod(lock.fileno(), 0o600)
            fcntl.lockf(lock, fcntl.LOCK_EX, 1, 1)
            blocked, busy = self.reported(*flags, "--local-workers", "2", "--wait-seconds", "1")
            self.assertNotEqual(blocked.returncode, 0, blocked.stdout)
            self.assertEqual(busy["coordination"]["status"], "timeout")
            self.assertFalse(busy["stages"])
        result, two = self.reported(*flags, "--local-workers", "2")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(two["coordination"]["experiments"], [])
        self.assertEqual(two["python_counts"], one["python_counts"])
        self.assertEqual(two["selection"], one["selection"])
        self.assertEqual(two["local_workers"], 2)
        self.verify(two, commit)
        reuse = (*flags, "--reuse-report", self.tools / "report.json", "--no-new-risk")
        self.assertNotEqual(self.command(*reuse, "--local-workers", "1").returncode, 0)
        result = self.command(*reuse, "--local-workers", "2")
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_git_checks_stop_formal_execution_between_suites(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        suite = self.repo / "scripts/test_delivery_check.py"
        with suite.open("a") as stream:
            stream.write('        import subprocess\n        subprocess.run(["git", "checkout", "-q", "--detach", "HEAD^"], check=True)\n')
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        self.commit()
        result, report = self.reported("affected", "--base", base, "--formal", "--local-workers", "1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("executed scripts/test_delivery_check.py", result.stdout)
        self.assertNotIn("executed scripts/test_issue_check.py", result.stdout)
        self.assertIn("revision_changed", report["evidence"]["reasons"])
        self.assertEqual(report["checkpoints"][-1]["commit"], base)

    def test_final_stage_drift_invalidates_successful_stages(self):
        base = self.commit()
        with (self.repo / "scripts/test_issue_check.py").open("a") as stream:
            stream.write('        from pathlib import Path\n        Path("late-change.md").touch()\n')
        self.commit()
        result, report = self.reported("affected", "--base", base, "--formal")
        self.assertEqual(result.returncode, 1)
        self.assertTrue(all(stage["status"] == "pass" for stage in report["stages"]))
        self.assertIn("dirty", report["evidence"]["reasons"])
        self.verify(dict(report, status="pass", evidence={"valid": True, "reasons": []}), "HEAD", code=1)

    def verify(self, report, commit, *flags, code=0):
        path = self.tools / "review.json"
        data = json.dumps(report) if not isinstance(report, str) else report
        path.write_text(data)
        result = self.command("verify-report", "--report", path, "--commit", commit, *flags)
        self.assertEqual(result.returncode, code, result.stdout)
        self.assertNotIn("executed ", result.stdout)
        self.assertEqual(path.read_text(), data)
        return result.stdout

    def test_verification_binds_original_commit_base_and_conditions(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        result, report = self.reported("affected", "--base", base, "--formal", "--parallel", "2")
        self.assertEqual(result.returncode, 0, result.stdout)
        other = self.commit()
        output = self.verify(report, commit, "--mode", "affected", "--base", base, "--parallel", "2")
        self.assertIn("MySQL 故障凭证：未选中", output)
        self.assertIn("同树", self.verify(report, other, code=1))
        self.assertIn("树不同", self.verify(report, base, code=1))
        for flags in (("--mode", "full"), ("--base", other), ("--parallel", "4"), ("--require-browser",)):
            self.verify(report, commit, *flags, code=1)
        self.verify(report, "missing", code=2)
        self.verify("{", commit, code=2)
        self.verify({}, commit, code=2)
        self.verify(dict(report, formal=False), commit, code=1)

    def docs_base(self):
        for path in ("scripts/check_sensitive.py", "scripts/reviewed-lines.json", ".gitleaks.toml"):
            shutil.copy2(path, self.repo / path)
        self.tool("gitleaks", 'case "$1" in version) echo 8.30.1;; dir) echo "[]";; *) exit 1;; esac')
        (self.repo / "scripts/test_run_tests.py").write_text("raise SystemExit(1)\n")
        self.base = self.commit()

    def test_documentation_deletion_checks_references_from_skills(self):
        self.docs_base()
        doc = self.repo / "CODING_STANDARDS.md"
        doc.write_text("# Rules\n")
        (self.repo / ".agents/skills/code-review/SKILL.md").write_text("[rules](../../../CODING_STANDARDS.md)\n")
        self.base = self.commit()
        doc.unlink()
        self.commit()
        self.assertTrue(self.preview().get("documentation_only"))
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("SKILL.md 的本地链接目标不存在", result.stdout)
        self.assertFalse(report["evidence"]["valid"])
        local = self.command("affected", "--base", self.base)
        self.assertNotEqual(local.returncode, 0)
        self.assertIn("SKILL.md 的本地链接目标不存在", local.stdout)

    def test_documentation_only_formal(self):
        self.docs_base()
        for path in ("README.md", "CODING_STANDARDS.md", "docs/agents/domain.md",
                     ".trellis/spec/guides/logging.md", ".trellis/research/db-traffic-baseline.md"):
            target = self.repo / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("# Example\n")
        self.assertTrue(self.preview().get("documentation_only"))
        commit = self.commit()
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertTrue(report["evidence"]["valid"])
        self.assertNotIn("orchestrator_passed", report)
        self.assertEqual(report["planned_stages"], ["orchestrator", "preflight", "documentation_only"])
        self.assertIn("documentation_only", self.verify(report, commit, "--mode", "affected", "--base", self.base))

    def test_task_pr_body_uses_verified_report_without_evaluating_notes(self):
        self.git("branch", "-m", "task/42")
        for name in ("check_pr_body.py", "check-sensitive.sh", "delivery_check.py", "issue_check.py", "delivery_stats.py"):
            shutil.copy2(Path("scripts") / name, self.repo / "scripts" / name)
        self.docs_base()
        (self.repo / "README.md").write_text("# Example\n")
        commit = self.commit()
        result, _ = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        notes, output = self.tools / "notes", self.tools / "body"
        notes.write_text("验证 `echo example` 和 $(echo example) 的保留情况。\n")
        command = [sys.executable, "-I", "-B", "scripts/check_pr_body.py", "--issue", "42",
                   "--head-sha", commit, "--base-sha", self.base, "--report", self.tools / "report.json"]

        def check(code, *args):
            result = subprocess.run([*command, *args], cwd=self.repo, env=self.env, capture_output=True,
                                    text=True, timeout=15)
            self.assertEqual(result.returncode, code, result.stderr)

        check(0, "--notes", notes, "--output", output)
        original = output.read_text()
        self.assertTrue(original.endswith(notes.read_text()))
        self.assertIn("仅文档", original)
        check(1, "--notes", notes, "--output", output)
        check(0, "--body-file", output)
        output.write_text(original.replace(commit, ""))
        check(1, "--body-file", output)
        command[-2:] = ["--targeted"]
        check(1, "--body-file", output)
        check(0, "--notes", notes, "--output", self.tools / "targeted")
        check(0, "--body-file", self.tools / "targeted")

    def test_map_links_guard_plain_document_changes(self):
        self.docs_base()
        path = self.repo / "docs/agents/feature-map.md"
        path.parent.mkdir(parents=True)
        path.write_text("[指南](../../README.md#example)\n")
        (self.repo / "README.md").write_text("# Example\n")
        self.base = self.commit()
        (self.repo / "README.md").write_text("# Renamed\n")
        self.assertTrue(self.preview().get("documentation_only"))
        result = self.command("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("feature-map.md 的本地标题锚点不存在", result.stdout)
        doc = self.repo / "docs/relay-stations.md"
        doc.write_text("# Example\n")
        self.base = self.commit()
        doc.rename(doc.with_name("renamed.md"))
        self.commit()
        renamed = self.preview()
        self.assertCountEqual(renamed["python_tests"], ["scripts/test_feature_map.py", "scripts/test_agent_skills.py"])
        self.assertTrue(renamed["gaps"])
        self.assertNotIn("没有可执行的检查", " ".join(renamed["gaps"]))
        for path in ("web/login.css", "docs/test-framework.md", "web/index.html", ".trellis/index.md"):
            mixed = run_tests.selected_files(["docs/relay-stations.md", path])
            self.assertEqual(mixed["python_tests"].count("scripts/test_feature_map.py"), 1)

    def test_documentation_reuse_requires_valid_unchanged_scanner_rules(self):
        self.docs_base()
        (self.repo / "README.md").write_text("# Example\n")
        self.commit()
        with tempfile.TemporaryDirectory() as root:
            rules = Path(root) / "rules.json"
            review = rules.with_name("reviewed-detector-match.json")
            self.git("config", "relaygauge.sensitivePatterns", str(rules))
            rules.write_text('["private-marker"]')
            rules.chmod(0o600)
            flags = ("affected", "--formal", "--base", self.base)
            result, report = self.reported(*flags)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            self.assertNotIn(str(rules), result.stdout + json.dumps(report))
            reuse = (*flags, "--reuse-report", self.tools / "report.json", "--no-new-risk")
            self.assertEqual(self.command(*reuse).returncode, 0)
            review.write_text(json.dumps(["a" * 64]))
            review.chmod(0o600)
            self.assertNotEqual(self.command(*reuse).returncode, 0)
            review.unlink()
            rules.write_text('["other"]')
            self.assertNotEqual(self.command(*reuse).returncode, 0)
            rules.write_text('["private-marker"]')
            rules.chmod(0o644)
            self.assertNotEqual(self.command(*reuse).returncode, 0)
            rules.unlink()
            self.assertNotEqual(self.command(*reuse).returncode, 0)

    def test_documentation_only_resolves_duplicate_heading_links(self):
        self.docs_base()
        (self.repo / "README.md").write_text(
            "# Here\n# Here\n[second](\n  #here-1\n)\n[also second](#here-1)\n"
            "`[example](\n missing.md\n)`\n```md\n[example](\n missing.md\n)\n```\n")
        commit = self.commit()
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertIn("documentation_only", self.verify(report, commit, "--mode", "affected", "--base", self.base))

    def test_documentation_only_cannot_replace_business_evidence(self):
        self.docs_base()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        base = self.commit()
        (self.repo / "README.md").write_text("# Example\n")
        commit = self.commit()
        result, report = self.reported("affected", "--base", base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        other = self.commit()
        flags = ("--base", base)
        self.verify(report, commit, *flags)
        self.verify(report, other, *flags, code=1)
        self.verify(report, commit, "--base", self.base, code=1)
        self.verify(dict(report, base=self.base), commit, "--base", self.base, code=1)
        for extra in ((), ("--base", base, "--mode", "full"), ("--base", base, "--require-mysql"),
                      ("--base", base, "--require-browser"), ("--base", base, "--parallel", "8")):
            with self.subTest(extra=extra):
                self.verify(report, commit, *extra, code=1)
        for change in (dict(documentation_only={}), dict(python_counts={"extra": 1}), dict(node="pass"),
                       dict(tests={}), dict(orchestrator_passed=[]), dict(stages=report["stages"][:-1])):
            with self.subTest(field=list(change)):
                self.verify(dict(report, **change), commit, *flags, code=1)

    def test_documentation_only_requires_complete_plain_file_diff(self):
        self.base = self.commit()
        doc = self.repo / "README.md"
        for name in ("docs/unknown.md", "AGENTS.md", ".trellis/index.md", ".agents/skills/demo/SKILL.md",
                     "web/embedded.md", "scripts/generator.md", "internal/example/input.md"):
            with self.subTest(name=name):
                other = self.repo / name
                other.parent.mkdir(parents=True, exist_ok=True)
                other.write_text("example\n")
                self.assertFalse(self.preview().get("documentation_only"))
                other.unlink()
        doc.symlink_to("scripts/test.sh")
        self.assertFalse(self.preview().get("documentation_only"))
        doc.unlink()
        doc.write_text("example\n")
        doc.chmod(0o755)
        self.assertFalse(self.preview().get("documentation_only"))
        doc.chmod(0o644)
        source = self.repo / "scripts/issue_check.py"
        source.write_text("pass\n")
        self.git("add", "scripts")
        source.write_text("")  # 工作区与基线相同，但暂存区有代码改动。
        self.assertTrue(self.github <= set(self.preview()["python_tests"]))
        doc.unlink()
        source.rename(doc)
        self.assertTrue(self.github <= set(self.preview()["python_tests"]))

    def test_documentation_only_never_overrides_registered_inputs_or_hidden_head_changes(self):
        with (self.repo / "scripts/test_manifest.py").open("a") as manifest:
            manifest.write('\nPYTHON_SUITES["scripts/test_issue_check.py"] = {"GLOSSARY.md"}\n')
        self.base = self.commit()
        doc = self.repo / "GLOSSARY.md"
        doc.write_text("# Example\n")
        plan = self.preview()
        self.assertIn("scripts/test_issue_check.py", plan["python_tests"])
        self.assertFalse(plan.get("documentation_only"))
        doc.unlink()
        source = self.repo / "scripts/issue_check.py"
        source.write_text("pass\n")
        self.commit()
        source.write_text("")
        self.git("add", "scripts")
        (self.repo / "README.md").write_text("# Example\n")
        self.assertFalse(self.preview().get("documentation_only"))

    def test_documentation_only_rejects_incomplete_checks(self):
        self.docs_base()
        doc = self.repo / "README.md"
        for case, data in (("empty", b""), ("binary", b"# Title\x00\n"), ("encoding", b"\xff\n"),
                           ("whitespace", b"# Title  \n"), ("fence", b"~~~text\n"),
                           ("link", b"[private-marker](missing.md)\n"),
                           ("multiline", b"[broken](\n  missing.md\n)\n"),
                           ("escape", b"[bad](../README.md)\n"),
                           ("html", b'<img src="missing.png">\n'),
                           ("anchor", b"# Here\n[bad](#absent)\n"),
                           ("reference", b"[bad]: <missing.md>\n"),
                           ("scan", b"# Valid\n")):
            with self.subTest(case=case):
                doc.write_bytes(data)
                self.commit()
                if case == "scan":
                    self.tool("gitleaks", 'if test "$1" = version; then echo 8.30.1; else echo private-marker; exit 1; fi')
                result, report = self.reported("affected", "--base", self.base, "--formal")
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertFalse(report["evidence"]["valid"])
                self.assertNotIn("private-marker", result.stdout + json.dumps(report))

    def test_documentation_only_checks_worktree_links_and_scan_scope(self):
        self.docs_base()
        doc = self.repo / "README.md"
        doc.write_text("# Guide\n[link](GLOSSARY.md#terms)\n`[sample](missing)`\n")
        glossary = self.repo / "GLOSSARY.md"
        glossary.write_text("# Terms  \n")
        self.assertNotEqual(self.command("affected").returncode, 0)
        glossary.write_text("# Terms\n")
        result, report = self.reported("affected")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertFalse(report["evidence"]["valid"])
        commit = self.commit()
        glossary.unlink()
        later = self.commit()
        result, report = self.reported("affected", "--base", commit, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])
        self.git("checkout", "-q", "--detach", commit)
        # 反向区间无待扫提交，不能把空扫描视为通过。
        result, report = self.reported("affected", "--base", later, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])

    def test_unknown_inputs_explain_gaps_and_never_pass_an_empty_run(self):
        self.base = self.commit()
        result, report = self.reported("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertTrue(report["selection"]["gaps"])
        script = self.repo / "scripts/new_helper.py"
        script.write_text("value = 1\n")
        plan = self.preview()
        self.assertEqual(plan["python_tests"], [])
        self.assertTrue(any("new_helper.py" in gap for gap in plan["gaps"]))
        result, report = self.reported("affected", "--base", self.base)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertIn("覆盖缺口", result.stdout)
        self.assertEqual(report["checked_scripts"], ["scripts/new_helper.py"])
        self.assertEqual(report["selection"]["gaps"], plan["gaps"])
        self.base = self.commit()
        script.unlink()
        result, report = self.reported("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertNotIn("script_checks", report["planned_stages"])
        (self.repo / "scripts/delivery_check_extra.py").touch()
        plan = self.preview()
        self.assertEqual(plan["python_tests"], ["scripts/test_delivery_check.py"])
        self.assertTrue(any("delivery_check_extra" in gap for gap in plan["gaps"]))

    def test_formal_replays_selection_and_requires_completed_stages(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "unknown.md").touch()
        self.commit()
        command = ("affected", "--base", base, "--formal")
        result, report = self.reported(*command)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        result, report = self.reported(*command)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertIn("覆盖缺口", self.verify(report, commit))
        self.assertTrue(any("unknown.md" in gap for gap in report["selection"]["gaps"]))
        for change in (dict(selection=dict(report["selection"], paths=[])),
                       dict(selection=dict(report["selection"], gaps=[])),
                       dict(selection=dict(report["selection"], python_tests=[], reasons=[])),
                       dict(stages=report["stages"][:-1]), dict(stages=report["stages"] * 2),
                       dict(stages=[*report["stages"][:-1], dict(report["stages"][-1], status="skip")]),
                       dict(orchestrator_passed=[]), dict(preflight={}), dict(python_counts={}),
                       dict(checkpoints=report["checkpoints"][:-1]), dict(checked_scripts=[])):
            self.verify(dict(report, **change), commit, code=1)
        (self.repo / "scripts/run_python_suite.py").write_text("pass\n")
        rollback = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("# change\n")
        self.commit()
        result, report = self.reported("affected", "--base", rollback, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])

    def test_deploy_local_runs_once_and_requires_completion_evidence(self):
        self.base = self.commit()
        script = "deploy/test-deploy-local.sh"
        fixture = self.repo / script
        fixture.parent.mkdir()
        (fixture.parent / "deploy-local.sh").touch()
        fixture.write_text('''test -z "$RELAYGAUGE_DEPLOY_CONFIG" || exit 1
echo run >> .git/invocations
echo 本机部署回归通过
echo 本机升级回归通过
''')
        self.env["RELAYGAUGE_DEPLOY_CONFIG"] = "private-marker"
        commit = self.commit()
        plan = self.preview()
        self.assertEqual(plan["deploy_local"], script)
        self.assertEqual(plan["python_tests"], ["scripts/test_release_source.py"])
        self.assertFalse(any(plan[key] for key in ("node", "go", "needs_mysql", "accept")))
        command = ("affected", "--base", self.base)
        result, report = self.reported(*command, "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["preflight"]["deploy_tools"]["status"], "fail")
        for name in run_tests.runner_preflight.DEPLOY_TOOLS:
            if not (self.tools / name).exists():
                (self.tools / name).symlink_to(shutil.which(name))
        result, report = self.reported(*command, "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn("deploy_local", report["planned_stages"])
        result, report = self.reported(*command, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["planned_stages"].count("deploy_local"), 1)
        self.assertEqual(report["deploy_local"], script)
        self.assertNotIn("未发现需要执行", result.stdout)
        self.verify(report, commit)
        self.verify(dict(report, stages=report["stages"][:-1]), commit, code=1)
        del report["deploy_local"]
        self.verify(report, commit, code=1)
        self.assertEqual((self.repo / ".git/invocations").read_text(), "run\n")
        for body in ("exit 0", "echo 本机部署回归通过; exit 1"):
            fixture.write_text(body)
            result, report = self.reported(*command)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["stages"][-1]["status"], "fail")

    def go_fixture(self, events):
        self.quick_tools()
        (self.repo / "go.mod").write_text("module relaygauge\n\ngo 1.25.7\n")
        package = self.repo / "internal/relaygauge"
        package.mkdir(parents=True)
        tests = {item["Test"] for item in events if "Test" in item and "/" not in item["Test"]}
        (package / "fixture_test.go").write_text("".join(f"func {test}(t *testing.T) {{}}\n" for test in sorted(tests)))
        self.go_events(events)
        (self.repo / "web").mkdir()
        (self.repo / "web/fixture.test.cjs").write_text(
            'const test = require("node:test");\ntest("first", () => {});\ntest("second", () => {});\n')
        self.tool("node", '''case "$1" in
--test) test "$3" = --help || echo 'TAP version 13
# Subtest: first
ok 1 - first
# Subtest: second
ok 2 - second
1..2
# tests 2
# pass 2
# fail 0
# skipped 0
# cancelled 0
# todo 0';;
*) echo v24.0.0;; esac''')

    def go_events(self, events, checks=""):
        data = "\n".join(json.dumps(dict(Package="relaygauge/internal/relaygauge", **item)) for item in events)
        self.tool("go", f'''if test "$1" = version; then echo 'go version go1.25.7 linux/amd64'; exit; fi
if test "$*" = 'env GOWORK'; then echo "$GOWORK"; exit; fi
if test "$1" = list; then echo 'relaygauge/internal/relaygauge pass'; exit; fi
{checks}
printf '%s\\n' '{data}' ''')

    def cli_smoke_tool(self):
        names = ("TestAstraCLI", "TestAstraCLI/offline_features", "TestAstraCLI/high")
        checks = '''test "$GOPROXY:$GOSUMDB:$GOVCS" = 'off:off:*:off' || exit 1
test -x "$RELAYGAUGE_TEST_CODEX" && test -z "$RELAYGAUGE_TEST_INTERPOLATE$RELAYGAUGE_LIVE_PRICE_TEST" || exit 1
test "$*" = 'test -json -count=1 -timeout=2m -run ^TestAstraCLI$/^(offline_features|high)$ ./internal/relaygauge' || exit 1'''
        self.go_events([*[dict(Action="run", Test=name) for name in names],
                        *[dict(Action="pass", Test=name) for name in reversed(names)], dict(Action="pass")], checks)

    def test_cli_smoke_requires_actual_cases_and_clean_exit(self):
        self.cli_smoke_tool()
        self.assertNotEqual(self.command("cli-smoke").returncode, 0)
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("private-marker", "echo codex-cli 0.179.0")
        self.assertEqual(self.command("cli-smoke", "--formal").returncode, 2)
        tool = self.tools / "go"
        original = tool.read_text()
        result = self.command("cli-smoke")
        self.assertEqual(result.returncode, 0, result.stdout)
        start = '"Action": "run"'
        for invalid in (original.replace("/high", "/missing"), original.replace('"pass"', '"skip"'),
                        original.replace(start, '"Action": "output"'), original.replace('"pass"', '"run"', 1),
                        original + "\nexit 1\n"):
            tool.write_text(invalid)
            result = self.command("cli-smoke")
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertNotIn("private-marker", result.stdout)
        for redirect in (" >/dev/null 2>&1", ""):
            tool.write_text(original + f"\npython3 -c 'import time; time.sleep(5)'{redirect} &\n")
            result = self.command("cli-smoke")
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertIn("残留子进程", result.stdout)
            self.assertNotIn("private-marker", result.stdout)

    def test_cli_smoke_cleans_private_build_directory_after_timeout_and_interrupt(self):
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("client", "exit 1")
        marker = self.tools / "temp-root"
        for action in ('kill -TERM "$PPID"', '''exec python3 -c 'import time; time.sleep(5)' '''):
            self.tool("go", f'''test -n "$TMPDIR" && test "$TMPDIR" = "$GOTMPDIR" || exit 1
echo "$TMPDIR" > "{marker}"
echo fixture > "$TMPDIR/artifact"
{action}''')
            if action.startswith("kill"):
                self.assertEqual(self.command("cli-smoke").returncode, 130)
            else:
                with patch.dict(os.environ, self.env, clear=True), patch.object(run_tests, "CLI_SMOKE_TIMEOUT", 1):
                    with self.assertRaisesRegex(RuntimeError, "超时"):
                        run_tests.run_cli_smoke(self.env["RELAYGAUGE_TEST_CODEX"], {})
            self.assertFalse(Path(marker.read_text().strip()).exists())
            marker.unlink()

    def test_login_style_and_copy_are_checked_without_node_mysql_or_browser(self):
        web = self.repo / "web"
        web.mkdir()
        (web / "login.test.cjs").write_text('require("./login.js")')
        self.base = self.commit()
        css = web / "login.css"
        html = web / "login.html"
        css.write_text('body { color: green; content: "}"; } /* { */')
        html.write_text('<html><body><h1>登录</h1></body></html>')
        plan = self.preview()
        self.assertFalse(any(plan[name] for name in ("go", "node", "needs_mysql", "accept", "full")))
        self.assertEqual(plan["frontend_static"], ["web/login.css", "web/login.html"])
        commit = self.commit()
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["frontend_static"], plan["frontend_static"])
        self.verify(report, commit)
        self.verify(dict(report, frontend_static=["web/login.html"]), commit, code=1)
        self.verify(dict(report, node="pass"), commit, code=1)
        for path, broken in ((css, "body { color: green;"), (html, "<main><p>登录</section>")):
            with self.subTest(path=path):
                path.write_text(broken)
                result, report = self.reported("affected", "--base", self.base)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertEqual(report["stages"][-1]["status"], "fail")
                self.git("restore", str(path))

    def test_renamed_style_rejects_dangling_page_reference(self):
        web = self.repo / "web"
        web.mkdir()
        html = web / "login.html"
        html.write_text('<link rel="stylesheet" href="/login.css">')
        css = web / "login.css"
        css.write_text("body {color: green}")
        self.base = self.commit()
        css.rename(web / "entry.css")
        result, report = self.reported("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("页面静态检查失败：web/login.css", result.stdout)
        html.write_text('<link rel="stylesheet" href="/entry.css">')
        commit = self.commit()
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["frontend_static"], ["web/entry.css", "web/login.css", "web/login.html"])
        self.verify(report, commit)

    def test_scripts_select_only_relevant_node_cases(self):
        self.go_fixture([dict(Action="run", Test="TestEndpoint"), dict(Action="pass", Test="TestEndpoint"),
                         dict(Action="pass")])
        package = self.repo / "internal/openai"
        package.mkdir()
        (package / "endpoint_test.go").write_text("func TestEndpoint(t *testing.T) {}")
        go = self.tools / "go"
        go.write_text(go.read_text().replace("relaygauge/internal/relaygauge", "relaygauge/internal/openai"))
        (self.repo / "browser-extension").mkdir()
        (self.repo / "browser-extension/site.test.cjs").touch()
        (self.repo / "web/endpoint_ui.test.cjs").write_text('require("./endpoint.js")')
        self.base = self.commit()
        expected = ["browser-extension/site.test.cjs", "web/endpoint_ui.test.cjs"]
        for script in ("web/endpoint.js", "browser-extension/site.js", "internal/openai/endpoint.go"):
            (self.repo / script).touch()
        plan = self.preview()
        self.assertEqual(plan["node_files"], expected)
        self.assertEqual(plan["go_packages"], ["./internal/openai"])
        self.assertFalse(plan["accept"] or plan["needs_mysql"])
        commit = self.commit()
        command = ("affected", "--base", self.base, "--formal")
        result, report = self.reported(*command)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["node_files"], expected)
        self.assertIn("relaygauge/internal/openai/TestEndpoint", report["tests"])
        self.assertEqual(plan, {key: value for key, value in report["selection"].items() if key != "paths"})
        self.verify(report, commit)
        self.verify(dict(report, node_results=report["node_results"][:1]), commit, code=1)
        self.verify(dict(report, tests={}), commit, code=1)
        node = self.tools / "node"
        original = node.read_text()
        for file in expected:
            with self.subTest(file=file):
                node.write_text(original + f'\ntest "$3" != "{file}" || exit 1\n')
                result, report = self.reported(*command)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(report["node_results"][-1]["file"], file)
                self.assertEqual(report["node"], "fail")

    def test_node_each_file_needs_a_real_test(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"), dict(Action="pass")])
        for name in ("second", "third"):
            (self.repo / f"web/{name}.test.cjs").touch()
        self.commit()
        self.tool("node", '''case "$*" in
*--help) exit 0;;
--test*) name="$3"; test "$3" != web/fixture.test.cjs || name=example
echo "TAP version 13
# Subtest: $name
ok 1 - $name
1..1
# tests 1
# pass 1
# fail 0
# skipped 0
# cancelled 0
# todo 0";;
*) echo v24.0.0;; esac''')
        for flags in ((), ("--formal",)):
            result, report = self.reported("quick", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["node"], "fail")
            self.assertNotIn("go_started", report)

    def test_affected_limits_race_to_concurrent_changes(self):
        self.go_fixture([dict(Action="run", Test="TestWrite"), dict(Action="pass", Test="TestWrite"),
                         dict(Action="pass")])
        self.base = self.commit()
        (self.repo / "internal/relaygauge/fixture.go").write_text("func write() { go save() }\n")
        commit = self.commit()
        plan = self.preview()
        self.assertEqual(plan["race_filters"], {"./internal/relaygauge": "^(TestWrite)$"})
        self.assertFalse(plan["needs_mysql"])
        self.assertTrue(any("fixture.go" in line and "-race" in line for line in plan["reasons"]))
        self.tool("cc", "read source; test -n \"$source\"")
        self.env["GORACE"] = "exitcode=0"
        self.go_events([dict(Action="run", Test="TestWrite"), dict(Action="pass", Test="TestWrite"),
                        dict(Action="pass")], """case "$*" in
'env CGO_ENABLED') echo 1; exit;;
'env CC') echo cc; exit;;
*' -race -run ^(TestWrite)$ ./internal/relaygauge') test -z "$GORACE" || exit 1;;
*) exit 1;;
esac""")
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git", "go", "cgo", "cc"})
        self.assertEqual(report["race_started"], ["relaygauge/internal/relaygauge/TestWrite"])
        self.verify(report, commit)
        self.verify(dict(report, race_started=[]), commit, code=1)
        self.verify(dict(report, race_started=report["race_started"] * 2), commit, code=1)
        self.verify(dict(report, race_started=["relaygauge/internal/relaygauge/TestOther"]), commit, code=1)
        del report["race_started"]
        self.verify(report, commit, code=1)

    def test_affected_mixed_race_keeps_ordinary_tests_separate(self):
        self.go_fixture([dict(Action="run", Test="TestConcurrentWrite"), dict(Action="pass", Test="TestConcurrentWrite"),
                         dict(Action="pass")])
        folder = self.repo / "internal/relaygauge"
        (folder / "plain_test.go").write_text("func TestCompute(t *testing.T) {}\n")
        self.base = self.commit()
        (folder / "fixture.go").touch()
        (folder / "plain.go").touch()
        commit = self.commit()
        selection = self.preview()
        self.assertEqual(selection["race_filters"], {"./internal/relaygauge": "^(TestConcurrentWrite)$"})
        self.tool("cc", 'read source; test -n "$source"')
        self.go_events([dict(Action="run", Test="TestConcurrentWrite"), dict(Action="pass", Test="TestConcurrentWrite"),
                        dict(Action="pass")], """for arg; do
    case "$arg" in
        -shuffle=*) seed=${arg#-shuffle=}
            echo "$seed" >> .git/seeds
            echo '{"Package":"relaygauge/internal/relaygauge","Action":"output","Output":"-test.shuffle '"$seed"'"}';;
    esac
done
case "$*" in
'env CGO_ENABLED') echo 1; exit;;
'env CC') echo cc; exit;;
*' -race -run ^(TestConcurrentWrite)$ ./internal/relaygauge') ;;
*' -race '*) exit 1;;
*' -skip ^(TestConcurrentWrite)$ ./internal/relaygauge')
    echo '{"Package":"relaygauge/internal/relaygauge","Action":"run","Test":"TestCompute"}'
    echo '{"Package":"relaygauge/internal/relaygauge","Action":"pass","Test":"TestCompute"}'
    echo '{"Package":"relaygauge/internal/relaygauge","Action":"pass"}'
    exit;;
*) exit 1;;
esac""")
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["race_started"], ["relaygauge/internal/relaygauge/TestConcurrentWrite"])
        self.assertEqual(len(report["go_started"]), 2)
        self.verify(report, commit)
        self.verify(dict(report, race_started=report["go_started"]), commit, code=1)
        result, report = self.reported("affected", "--base", self.base, "--formal", "--shuffle")
        self.assertEqual(result.returncode, 0, result.stdout)
        seed = report["shuffle_seeds"]["relaygauge/internal/relaygauge"]
        self.assertEqual((self.repo / ".git/seeds").read_text().splitlines(), [str(seed)] * 2)
        self.verify(report, commit, "--shuffle")
        go = self.tools / "go"
        go.write_text(go.read_text().replace('echo "$seed"', 'seed=invalid; echo "$seed"'))
        result, _ = self.reported("affected", "--base", self.base, "--shuffle")
        self.assertNotEqual(result.returncode, 0)

    def test_affected_pure_go_does_not_require_mysql(self):
        self.go_fixture([dict(Action="run", Test="TestCompute"), dict(Action="pass", Test="TestCompute"),
                         dict(Action="pass")])
        self.base = self.commit()
        (self.repo / "internal/relaygauge/fixture.go").touch()
        commit = self.commit()
        plan = self.preview()
        self.assertFalse(plan["needs_mysql"])
        self.assertEqual(plan["go_filters"], {"./internal/relaygauge": "^(TestCompute)$"})
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git", "go"})
        self.assertEqual(report["cleanup"], "not_required")
        self.assertEqual(report["go_started"], ["relaygauge/internal/relaygauge/TestCompute"])
        self.verify(report, commit)

    def test_affected_mixed_go_preserves_filters_in_execution_and_verification(self):
        self.go_fixture([dict(Action="run", Test="TestCompute"), dict(Action="pass", Test="TestCompute"),
                         dict(Action="pass")])
        package = self.repo / "internal/responses"
        (package / "catalog").mkdir(parents=True)
        (package / "catalog_test.go").write_text("func TestCatalog(t *testing.T) {}\n")
        (package / "proxy_test.go").write_text("func TestProxyUpstreamTimeouts(t *testing.T) {}\n")
        other = self.repo / "internal/relaygauge/unrelated_test.go"
        other.write_text("func TestReadMySQL(t *testing.T) {}\n")
        self.base = self.commit()
        (self.repo / "internal/relaygauge/fixture.go").touch()
        (package / "catalog/models.json").touch()
        (self.repo / "web/login.css").write_text("body { color: black }")
        commit = self.commit()
        plan = self.preview()
        self.assertEqual(plan["go_filters"]["./internal/relaygauge"], "^(TestCompute)$")
        self.assertRegex("TestCatalog", plan["go_filters"]["./internal/responses"])
        self.assertNotRegex("TestProxyUpstreamTimeouts", plan["go_filters"]["./internal/responses"])
        self.assertEqual(plan["frontend_static"], ["web/login.css"])
        self.assertFalse(plan["node"] or plan["accept"] or plan["full"])
        self.assertFalse(plan["needs_mysql"])
        go = self.tools / "go"
        go.write_text(go.read_text().replace("printf", """case "$*" in
*'-run ^(TestCompute)$ ./internal/relaygauge') ;;
*'-run '*' ./internal/responses')
    echo '{"Package":"relaygauge/internal/responses","Action":"run","Test":"TestCatalog"}'
    echo '{"Package":"relaygauge/internal/responses","Action":"pass","Test":"TestCatalog"}'
    echo '{"Package":"relaygauge/internal/responses","Action":"pass"}'
    exit;;
*) exit 1;;
esac
printf"""))
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertCountEqual(report["go_started"], ["relaygauge/internal/relaygauge/TestCompute",
                                                     "relaygauge/internal/responses/TestCatalog"])
        self.assertEqual(report["frontend_static"], ["web/login.css"])
        self.verify(report, commit)
        self.verify(dict(report, frontend_static=[]), commit, code=1)
        self.verify(dict(report, process_cleanup="unverified"), commit, code=1)
        self.verify(dict(report, actual_dependencies={"mysql": True, "browser": False}), commit, code=1)
        self.verify(json.dumps(report)[:-1], commit, code=2)
        self.verify(dict(report, go_started=report["go_started"][:-1]), commit, code=1)
        go.write_text(go.read_text().replace("TestCatalog", "TestUnrelated"))
        result, report = self.reported("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["status"], "fail")

    def test_affected_cannot_hide_empty_go_package_behind_passed_package(self):
        self.go_fixture([dict(Action="run", Test="TestCompute"), dict(Action="pass", Test="TestCompute"),
                         dict(Action="pass")])
        self.base = self.commit()
        (self.repo / "internal/relaygauge/fixture.go").touch()
        package = self.repo / "internal/extra"
        package.mkdir()
        (package / "feature.go").touch()
        go = self.tools / "go"
        go.write_text(go.read_text().replace("printf", """case "$*" in
*' ./internal/extra') echo '{"Package":"relaygauge/internal/extra","Action":"skip"}'; exit;;
esac
printf"""))
        result, report = self.reported("affected", "--base", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["status"], "fail")

    def test_formal_requires_actual_go_and_node_results(self):
        self.go_fixture([dict(Action="output", Output="-test.shuffle 1234\n"),
                         dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="run", Test="TestSecond"), dict(Action="pass", Test="TestSecond"),
                         dict(Action="pass")])
        (self.repo / "web/second.test.cjs").touch()
        commit = self.commit()
        result, report = self.reported("quick", "--formal", "--shuffle")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.verify(report, commit, "--shuffle")
        self.verify(dict(report, node_results=report["node_results"][:1]), commit, code=1)
        self.verify(dict(report, node_counts=dict(report["node_counts"], tests=1, **{"pass": 1})), commit, code=1)
        self.assertEqual(report["shuffle_seeds"], {"relaygauge/internal/relaygauge": 1234})
        invalid_go = dict(report["preflight"]["go"], version="1.0.0")
        self.verify(dict(report, preflight=dict(report["preflight"], go=invalid_go)), commit, code=1)
        for change in (dict(parallel=1), dict(node="fail"), dict(node_files=[]), dict(node_counts={}), dict(go_exit=1),
                       dict(shuffle_seeds={}), dict(tests={}), dict(tests=dict(list(report["tests"].items())[:1]))):
            self.verify(dict(report, **change), commit, code=1)
        for state in ("fail", "skip", "not_run"):
            report["tests"]["relaygauge/internal/relaygauge/TestFirst"]["status"] = state
            self.verify(report, commit, code=1)
        self.tool("node", 'test "$1" = --test || echo v24.0.0')
        result, report = self.reported("quick", "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("tests", report)

    def test_conditional_skip_cannot_be_promoted_or_hide_missing_cli(self):
        name = "TestAstraCLI"
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="run", Test=name), dict(Action="output", Test=name, Output="    private-marker"),
                         dict(Action="skip", Test=name), dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("private-marker", json.dumps(report))
        self.verify(report, "HEAD")
        item = report["tests"]["relaygauge/internal/relaygauge/" + name]
        item["status"] = "pass"
        self.verify(report, "HEAD", code=1)
        item.clear()
        item.update(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)

    def test_quick_rejects_unexpected_skips_and_impossible_passes(self):
        parser, live = "TestParseOfficialPrices", "TestFetchOfficialPricesLive"
        events = [dict(Action=action, Test=name) for name in SKIP_EXAMPLES for action in ("run", "skip")]
        self.go_fixture([dict(Action="run", Test=parser), dict(Action="pass", Test=parser), *events, dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0)
        self.verify(report, "HEAD")
        tests = report["tests"]
        for name, category in SKIP_EXAMPLES.items():
            item = tests[run_tests.evidence.GO_PREFIX + name]
            with self.subTest(name=name):
                self.assertEqual((item["status"], item["skip_category"], item["reason"]), ("skip", category, category))
        with patch.dict(tests[run_tests.evidence.GO_PREFIX + live],
                        reason="historical_binary", skip_category="historical_binary"):
            self.verify(report, "HEAD", code=1)
        tests[run_tests.evidence.GO_PREFIX + live] = dict(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)
        tests[run_tests.evidence.GO_PREFIX + parser] = dict(status="skip", seconds=0, reason="quick_mysql",
                                                           skip_category="quick_mysql")
        self.verify(report, "HEAD", code=1)
        tool = self.tools / "go"
        tool.write_text(tool.read_text().replace('"Action": "pass", "Test"', '"Action": "skip", "Test"'))
        result, report = self.reported("quick")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["tests"][run_tests.evidence.GO_PREFIX + parser]["reason"], "unexpected_skip")

    def test_effective_options_and_cli_are_bound_to_actual_execution(self):
        self.mysql_tools()
        self.cli_smoke_tool()
        self.env['TZ'] = 'private-marker'
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE="0", RELAYGAUGE_RANKING_WRITES="0", RELAYGAUGE_RANKING_ROWS="1000")
        result, small = self.reported("full", "--preflight")
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("codex", small["preflight"])
        self.assertEqual(small["optional_inputs"], ["RELAYGAUGE_RANKING_ROWS"])
        self.assertEqual(small["ranking_rows"], 1000)
        self.assertEqual(small['mysql_environment'], dict(timezone='UTC', default_binding='prepared'))
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE="1", RELAYGAUGE_RANKING_ROWS="100000")
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("private-marker", "echo codex-cli 0.179.0")
        result, large = self.reported("full", "--preflight")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(large["ranking_rows"], 100000)
        self.assertIn("RELAYGAUGE_TEST_INTERPOLATE", large["optional_inputs"])
        self.assertEqual(large['mysql_environment'], dict(timezone='UTC', default_binding='interpolated'))
        self.assertNotIn("private-marker", json.dumps(large))
        report = self.mysql_report(extra=("TestAstraCLI", "TestGroupRankingsWriteGateMySQL"))
        report.update(optional_inputs=large["optional_inputs"], ranking_rows=large["ranking_rows"])
        report["coordination"].update(experiments=["ranking-scale"], cpu_pressure_us=None)
        report['mysql_environment'] = large['mysql_environment']
        report["preflight"]["codex"] = large["preflight"]["codex"]
        self.verify(report, "HEAD", code=1)
        item = report["tests"][run_tests.evidence.GO_PREFIX + "TestAstraCLI"]
        item.clear()
        item.update(status="pass", seconds=1)
        self.verify(report, "HEAD")
        version_only = deepcopy(report)
        self.assertEqual(version_only["preflight"]["codex"].pop("smoke"), "pass")
        self.verify(version_only, "HEAD", code=1)
        self.verify(dict(report, ranking_rows=None), "HEAD", code=1)
        self.verify(dict(report, mysql_environment=small['mysql_environment']), 'HEAD', code=1)
        self.verify(dict(report, optional_inputs=[*report["optional_inputs"], "RELAYGAUGE_RANKING_WRITES"]), "HEAD", code=1)

    def test_database_options_are_absent_without_selected_mysql(self):
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE='1', RELAYGAUGE_RANKING_ROWS='1000', RELAYGAUGE_RANKING_WRITES='1')
        self.go_fixture([dict(Action='run', Test='TestFirst'), dict(Action='pass', Test='TestFirst'), dict(Action='pass')])
        self.commit()
        tool = self.tools / 'go'
        tool.write_text(tool.read_text().replace('printf', '''test -z "$RELAYGAUGE_RANKING_ROWS$RELAYGAUGE_RANKING_WRITES$RELAYGAUGE_TEST_INTERPOLATE" || exit 1
printf'''))
        result, report = self.reported('quick', '--formal')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(report['optional_inputs'], [])
        self.assertIsNone(report['ranking_rows'])
        self.verify(report, 'HEAD')
        self.verify(dict(report, optional_inputs=['RELAYGAUGE_TEST_INTERPOLATE']), 'HEAD', code=1)
        self.docs_base()
        (self.repo / 'README.md').touch()
        result, report = self.reported('affected', '--base', 'HEAD', '--preflight')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(report['optional_inputs'], [])
        self.assertIsNone(report['ranking_rows'])

    def test_quick_mysql_needs_fixture_evidence_including_subtests(self):
        sql = "TestCodexModelRouteMigrationMySQL"
        other = "TestDiscoverSavedStationUsesDirect"
        events = [dict(Action="run", Test=sql)]
        for name in (sql + "/database", other):
            events.extend([dict(Action="run", Test=name), dict(Action="output", Test=name,
                           Output="    fixture.go:1: run ./scripts/test.sh full for a disposable MySQL instance\n"),
                           dict(Action="skip", Test=name)])
        self.go_fixture([*events, dict(Action="pass", Test=sql), dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0, result.stdout + "\nGo evidence " + json.dumps(
            {key: report.get(key) for key in ("go_started", "tests", "go_packages", "evidence")}, sort_keys=True))
        self.verify(report, "HEAD")
        report["tests"][run_tests.evidence.GO_PREFIX + other] = dict(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)

    def mysql_report(self, extra=(), *, docs_only=False, go=False):
        name = "TestLocalWorkspaceMySQL"
        events = [dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                  dict(Action="run", Test=name), dict(Action="output", Test=name,
                       Output="run ./scripts/test.sh full for a disposable MySQL instance"), dict(Action="skip", Test=name)]
        if go:
            for test in ("TestFixtureMySQL", "TestNodeConfigConcurrentFieldsMySQL"):
                events.extend([dict(Action="run", Test=test), dict(Action="output", Test=test,
                               Output="run ./scripts/test.sh full for a disposable MySQL instance"),
                               dict(Action="skip", Test=test)])
            events.extend([dict(Action="run", Test="TestIsText"), dict(Action="pass", Test="TestIsText")])
        for test in extra:
            events.extend([dict(Action="run", Test=test), dict(Action="skip", Test=test)])
        self.go_fixture([*events, dict(Action="pass")])
        if go:
            self.ci_go_tools()
        (self.repo / "requirements.txt").write_text("playwright==1.66.1\n")
        if docs_only:
            self.git("update-ref", "refs/remotes/origin/main", self.commit())
            (self.repo / "README.md").write_text("fixture")
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0, result.stdout + "\nGo evidence " + json.dumps(
            {key: report.get(key) for key in ("go_started", "tests", "go_packages", "evidence")}, sort_keys=True))
        phases = dict(create_database=0.01, drop_database=0.02, drop_user=0.01)
        report.update(mode="full", cleanup="pass", mysql_storage="磁盘", mysql_identity="pass", mysql_inventory="pass",
                      mysql_environment=dict(timezone='UTC', default_binding='prepared'),
                      coordination=dict(status="acquired", heavy=True, experiments=[], parallel_verification=False, wait_seconds=0,
                                        previous_cleanup_unverified=False),
                      phases=phases, create_table_seconds=0.0, mysql_faults=["initialize", "running", "guard"],
                      mysql_fault_cleanup="pass")
        report["tests"]["relaygauge/internal/relaygauge/" + name] = dict(status="pass", seconds=1, phases=phases)
        report["mysql_fault_evidence"] = [ExecutionPolicyTests.receipt(phase) for phase in report["mysql_faults"]]
        probe = dict(status="pass", reason="可用", hint="fixture", duration_seconds=0.01)
        report["preflight"].update(mysql=dict(probe, version="8.4.0"), mysqld=dict(probe, version="8.4.0"),
                                    mysql_storage=dict(probe, storage="磁盘"), mysql_identity=probe)
        self.record_stages(report, ["node_tests", "mysql_lifecycle", "mysql_startup", "mysql_fault_tests",
                                    "go_tests", "mysql_cleanup"])
        return report

    def record_stages(self, report, stages):
        names = ["orchestrator", "preflight", "orchestrator_tests", *stages]
        report["planned_stages"] = names
        report["stages"] = [dict(report["stages"][0], name=name) for name in names]
        points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
        report["checkpoints"] = [dict(report["checkpoints"][0], point=point) for point in points]
        report["actual_dependencies"]["mysql"] = "mysql_startup" in names
        report["timing"] = run_tests.evidence.timing(report)

    def test_verify_requires_mysql_identity_inventory_faults_and_cleanup(self):
        report = self.mysql_report()
        self.assertIn("MySQL 故障凭证：已核验", self.verify(report, "HEAD", "--require-mysql"))
        for change in (dict(process_cleanup="unverified"), dict(cleanup="unverified"),
                       dict(mysql_identity="fail"), dict(mysql_inventory="fail"),
                       dict(mysql_fault_evidence=[]), dict(mysql_fault_cleanup="unverified"), dict(mysql_storage="unknown"),
                       dict(phases={}), dict(phases=dict(report["phases"], create_database=0))):
            self.verify(dict(report, **change), "HEAD", code=1)

    def test_formal_requires_normal_heavy_coordination(self):
        report = self.mysql_report()
        self.verify(report, "HEAD")
        self.verify(dict(report, orchestrator_passed=sorted(LEGACY_SELF_TESTS)), "HEAD", code=1)
        for change in (dict(status="not_required"), dict(parallel_verification=True), dict(wait_seconds=-1),
                       dict(experiments=["ranking-scale"]), dict(heavy=False)):
            self.verify(dict(report, coordination=dict(report["coordination"], **change)), "HEAD", code=1)
        del report["coordination"]
        self.verify(report, "HEAD", code=2)

    def add_browser_evidence(self, report):
        versions = dict(version="142.0.0.0", playwright_version="1.66.1")
        report["preflight"]["chromium"] = dict(status="pass", reason="可用", hint="fixture", duration_seconds=0.01,
                                               cleanup="pass", channel="chromium", **versions)
        names = ("workspace", "review", "desktop", "route", "fingerprint", "quality-override", "service-nodes")
        scenarios = [dict(scenario=name, **versions) for name in names]
        for child in ("QualityOverride", "ServiceNodes"):
            report["tests"][run_tests.evidence.GO_PREFIX + "TestLocalWorkspaceMySQL/Workbenches/Routing/" + child] = dict(status="pass", seconds=1)
        report["actual_dependencies"]["browser"] = True
        report.update(accept="pass", browser=dict(selected=True, status="pass", scenarios=scenarios))
        return scenarios

    def test_full_fault_evidence_cannot_replace_affected_selection(self):
        self.base = self.commit()
        report = self.mysql_report()
        flags = ("--mode", "full", "--require-mysql")
        self.assertIn("MySQL 故障凭证：已核验", self.verify(report, "HEAD", *flags))
        for change in (dict(mysql_fault_evidence=[]), dict(mysql_fault_cleanup="unverified")):
            self.verify(dict(report, **change), "HEAD", *flags, code=1)
        paths = self.git("diff", "--name-only", self.base, "HEAD").splitlines()
        selection = dict(self.preview(), paths=paths, full=True)
        report.update(mode="affected", base=self.base, selection=selection)
        self.verify(report, "HEAD", "--mode", "affected", "--base", self.base, code=1)

    def test_browser_requires_both_executed_scenarios_and_versions(self):
        report = self.mysql_report()
        for key in ("node", "node_counts", "node_files", "mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"):
            del report[key]
        del report["preflight"]["node"]
        scenarios = self.add_browser_evidence(report)
        report["mode"] = "accept"
        report["go_started"].remove(run_tests.evidence.GO_PREFIX + "TestFirst")
        del report["tests"][run_tests.evidence.GO_PREFIX + "TestFirst"]
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "go_tests", "mysql_cleanup"])
        self.verify(report, "HEAD", "--require-browser")
        for change in (dict(accept="not_run"), dict(browser=dict(report["browser"], scenarios=scenarios[:1])),
                       dict(browser=dict(report["browser"], selected=False))):
            self.verify(dict(report, **change), "HEAD", code=1)
        for invalid in (scenarios[:-1], [*scenarios, scenarios[-1]], list(reversed(scenarios))):
            self.verify(dict(report, browser=dict(report["browser"], scenarios=invalid)), "HEAD", code=1)
        child = run_tests.evidence.GO_PREFIX + "TestLocalWorkspaceMySQL/Workbenches/Routing/ServiceNodes"
        tests = report["tests"].copy()
        del tests[child]
        self.verify(dict(report, tests=tests), "HEAD", code=1)
        for status in ("skip", "fail"):
            tests[child] = dict(status=status, seconds=0)
            self.verify(dict(report, tests=tests), "HEAD", code=1)
        scenarios[1]["version"] = "120.0.0.0"
        self.verify(report, "HEAD", code=1)
        report.update(selection=dict(browser_scenarios=["workspace"], python_tests=[]),
                      coordination=dict(report["coordination"], heavy=False))
        report["browser"]["scenarios"] = scenarios[:1]
        del report["orchestrator_passed"]
        report["planned_stages"].remove("orchestrator_tests")
        for key, field in (("stages", "name"), ("checkpoints", "point")):
            report[key] = [item for item in report[key] if item[field] != "orchestrator_tests"]
        for child in ("QualityOverride", "ServiceNodes"):
            del report["tests"][run_tests.evidence.GO_PREFIX + "TestLocalWorkspaceMySQL/Workbenches/Routing/" + child]
        self.assertIn("workspace", self.verify(report, "HEAD", "--mode", "accept", "--scenario", "workspace"))
        for flags in (("--mode", "accept"), ("--require-browser",), ("--scenario", "route")):
            self.verify(report, "HEAD", *flags, code=1)
        report["browser"]["scenarios"] = []
        self.verify(report, "HEAD", code=1)

    def test_traffic_cannot_claim_calibration_and_windows_by_stage_alone(self):
        report = self.mysql_report()
        for key in ("node", "node_counts", "node_files", "mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence",
                    "go_started", "go_packages", "go_seconds", "go_exit", "shuffle_seeds", "tests", "phases", "go_parallel"):
            del report[key]
        del report["preflight"]["node"]
        report.update(mode="db-traffic", go_runs=[], traffic=dict(smoke=False, windows=[], errors=[], discarded=[],
                                                              paired_versions=False, verdict="同版基线"))
        report["coordination"].update(experiments=["db-traffic"], cpu_pressure_us=0)
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "db_traffic", "mysql_cleanup"])
        self.verify(report, "HEAD", code=1)

    def test_traffic_rebuilds_raw_windows_and_contributions(self):
        report = self.mysql_report()
        del report["preflight"]["node"]
        sample = TrafficTests().sample_report(False)
        traffic = sample["traffic"]
        traffic.update(paired_versions=False, builds=dict.fromkeys("AB", "a" * 64),
                       commits=dict.fromkeys("AB", report["commit"]), parameters=db_traffic.parameters(False, report["parallel"]),
                       storage=report["mysql_storage"])
        report.update(mode="db-traffic", go_runs=[], traffic=traffic, orchestrator_passed=sample["orchestrator_passed"],
                      orchestrator_count=sample["orchestrator_count"])
        report["coordination"].update(experiments=["db-traffic"], cpu_pressure_us=0)
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "db_traffic", "mysql_cleanup"])

        def run(name):
            key = run_tests.evidence.GO_PREFIX + name
            report["go_runs"].append(dict(test=name, build="B", stages=[dict(report["stages"][0], name="go_tests")],
                                          go_started=[key], tests={key: dict(status="pass", seconds=1, phases=report["phases"])},
                                          **{field: report[field] for field in ("phases", "create_table_seconds", "go_packages",
                                             "go_parallel", "go_seconds", "go_exit", "shuffle_seeds")}))
            report["checkpoints"].insert(-3, dict(report["checkpoints"][0], point="traffic_run"))

        for name in test_manifest.TRAFFIC_CALIBRATIONS:
            run(name)
        for window in traffic["windows"]:
            run(test_manifest.TRAFFIC_WINDOW)
            window["Start"] = "2026-01-01T00:00:00Z"
            report["go_runs"][-1]["window"] = db_traffic.evidence(window, 1)
        traffic["verdict"] = db_traffic.evaluate(traffic)
        self.assertEqual(traffic["verdict"], "同版基线")
        self.verify(report, "HEAD")
        with patch.dict(traffic, commits=dict.fromkeys("AB", "0" * 40)):
            self.verify(report, "HEAD", code=1)
        with patch.dict(traffic, batches=[dict(attempts=0, cleanup="pass", status="interrupted"), *traffic["batches"]]):
            self.verify(report, "HEAD", code=1)
        with patch.dict(report["go_runs"][-1]["window"], attempt=2):
            self.verify(report, "HEAD", code=1)
        window = traffic["windows"][0]
        for key, value in (("Seconds", 1), ("Nodes", []), ("After", dict(window["After"], Questions=11)),
                           ("Checks", dict(window["Checks"], SQL=1)), ("total", dict(window["total"], Sent=30))):
            with self.subTest(key=key), patch.dict(window, {key: value}):
                self.verify(report, "HEAD", code=1)
        with patch.dict(window["Nodes"][0]["Rows"][0], Received=2):
            self.verify(report, "HEAD", code=1)
        with patch.dict(traffic, comparisons={}):
            self.verify(report, "HEAD", code=1)
        for key in ("Before", "After", "Checks"):
            with patch.dict(window):
                del window[key]
                self.verify(report, "HEAD", code=2)
        run(test_manifest.TRAFFIC_WINDOW)
        runs = report["go_runs"]
        index = len(test_manifest.TRAFFIC_CALIBRATIONS)
        runs.insert(index, runs.pop())
        runs[index + 1]["window"] = db_traffic.evidence(window, 2)
        traffic["batches"][0]["attempts"] += 1
        traffic["discarded"] = [dict(window, gaps=["Questions"])]
        runs[index]["window"] = db_traffic.evidence(traffic["discarded"][0], 1)
        self.verify(report, "HEAD", code=1)
        traffic["discarded"][0]["After"] = dict(window["After"], Questions=11)
        runs[index]["window"] = db_traffic.evidence(traffic["discarded"][0], 1)
        self.verify(report, "HEAD")

    def test_formal_git_states_and_development_warning(self):
        self.gitleaks("8.30.1")
        commit = self.commit()
        (self.repo / ".venv").mkdir()
        (self.repo / ".venv/cache").touch()

        def rejected(state):
            result, report = self.reported("delivery", "--formal")
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["worktree"], state)
            self.assertNotIn("orchestrator_passed", report)

        untracked = self.repo / "notes.md"
        untracked.touch()
        rejected("dirty")
        untracked.unlink()
        script = self.repo / "scripts/issue_check.py"
        script.write_text("pass\n")
        rejected("dirty")
        self.git("add", "scripts")
        rejected("dirty")
        self.git("restore", "--source=HEAD", "--staged", "--worktree", "scripts")
        for marker in ("MERGE_HEAD", "rebase-merge"):
            pending = self.repo / ".git" / marker
            pending.write_text(commit) if marker == "MERGE_HEAD" else pending.mkdir()
            rejected("operation")
            result, report = self.reported("delivery")
            self.assertEqual(result.returncode, 0)
            self.assertIn("operation", result.stdout)
            self.assertFalse(report["evidence"]["valid"])
            pending.unlink() if pending.is_file() else pending.rmdir()
        self.env["GIT_INDEX_FILE"] = str(self.tools / "other-index")
        self.git("read-tree", "HEAD")
        rejected("unknown")
        del self.env["GIT_INDEX_FILE"]
        self.git("checkout", "-qb", "other")
        script.write_text("# other\n")
        other = self.commit()
        self.git("checkout", "-q", "--detach", commit)
        script.write_text("# ours\n")
        self.commit()
        with self.assertRaises(subprocess.CalledProcessError):
            self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org", "merge", other)
        rejected("conflict")

    def preview(self):
        result = self.command("affected", "--base", self.base, "--dry-run")
        self.assertEqual(result.returncode, 0, result.stdout)
        return json.loads(result.stdout.splitlines()[-1])

    def assert_sample_selection(self, plan, expected):
        sample = self.github | self.security
        self.assertCountEqual([suite for suite in plan["python_tests"] if suite in sample], expected)

    def test_preflight_requires_its_own_source_and_hook_fixture(self):
        for source in ("scripts/preflight_check.py", self.preflight, "scripts/test_security_hooks.py",
                       "scripts/commit_preflight.py", "scripts/security_hooks.py"):
            with self.subTest(source=source):
                path = self.repo / source
                original = path.read_bytes() if path.exists() else None
                path.write_text("pass\n")
                expected = {self.preflight} if source in (self.preflight, "scripts/preflight_check.py") else (
                    self.security - {"scripts/test_check_sensitive.py"})
                if source == "scripts/security_hooks.py":
                    expected.add("scripts/test_check_sensitive.py")
                if source in ("scripts/preflight_check.py", "scripts/security_hooks.py"):
                    expected.add(self.overlap)
                plan = self.preview()
                self.assert_sample_selection(plan, expected)
                self.assertTrue(any(source in reason and self.preflight in reason for reason in plan["reasons"]))
                if original is None:
                    path.unlink()
                else:
                    path.write_bytes(original)

    def test_shared_github_changes_explain_all_suites_once(self):
        for source in ("scripts/gh_fixture.py", "scripts/issue_check.py"):
            (self.repo / source).unlink()
        plan = self.preview()
        self.assert_sample_selection(plan, self.github)
        for source in ("scripts/gh_fixture.py", "scripts/issue_check.py"):
            for suite in self.github:
                self.assertTrue(any(source in reason and suite in reason for reason in plan["reasons"]))

    def test_rename_keeps_old_dependency_and_test_shared_by_repair(self):
        self.git("mv", "scripts/issue_check.py", "moved.py")
        (self.repo / "scripts/test_security_hooks.py").write_text("pass\n")
        self.assert_sample_selection(self.preview(), self.github | {
            "scripts/test_security_hooks.py", "scripts/test_security_hooks_repair.py", "scripts/test_setup_worktree.py"})

    def test_mixed_selector_keeps_required_go_and_node_checks(self):
        go = self.repo / "internal/relaygauge"
        go.mkdir(parents=True)
        (go / "official_price_store_test.go").write_text(
            "package relaygauge\nfunc TestOfficialPriceDecisions(t *testing.T) {}\n"
            "func TestOfficialPriceScheduling(t *testing.T) {}\n")
        web = self.repo / "web"
        web.mkdir()
        (web / "login.test.cjs").write_text("require('./login.js')\n")
        self.base = self.commit()
        (go / "official_price_store.go").touch()
        self.git("add", "internal")
        (web / "login.js").touch()
        plan = self.preview()
        self.assertIn("web/login.test.cjs", plan["node_files"])
        for name in ("TestOfficialPriceDecisions", "TestOfficialPriceScheduling"):
            self.assertIn(name, plan["go_regex"][0])
        self.assertEqual(plan["framework_tests"], [])

    def test_ordinary_affected_runs_selected_check_without_framework(self):
        (self.repo / "scripts/test_run_tests.py").write_text("raise SystemExit(1)\n")
        self.base = self.commit()
        (self.repo / "scripts/test_issue_check.py").write_text(
            "import unittest\nfrom pathlib import Path\nclass Smoke(unittest.TestCase):\n"
            "    def test_result(self): self.assertEqual(Path('scripts/issue_check.py').read_bytes(), b'')\n")
        commit = self.commit()
        plan = self.preview()
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(plan, {key: value for key, value in report["selection"].items() if key != "paths"})
        self.assertEqual(set(report["preflight"]), {"git", "python"})
        self.assertEqual(report["python_counts"], {"scripts/test_issue_check.py": 1})
        self.assertNotIn("orchestrator_tests", report["planned_stages"])
        self.assertNotIn("orchestrator_passed", report)
        self.verify(report, commit)
        self.verify(dict(report, orchestrator_passed=[]), commit, code=1)

    def test_agent_suites_execute_once_and_require_report_evidence(self):
        self.base = self.commit()
        for name in (".agents/skills/code-review/scripts/scope.py", ".codex/hooks/session-start.py",
                     ".agents/skills/code-review/SKILL.md", ".codex/hooks.json"):
            (self.repo / name).touch()
        commit = self.commit()
        plan = self.preview()
        expected = self.agent_suites | {"scripts/test_setup_worktree.py"}
        self.assertCountEqual(plan["python_tests"], expected)
        self.gitleaks("8.30.1")
        result, report = self.reported("affected", "--base", self.base, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["python_counts"], dict.fromkeys(expected, 1))
        self.verify(report, commit)
        del report["python_counts"][".codex/hooks/test_session_start.py"]
        self.verify(report, commit, code=1)

    def test_affected_executes_preview_and_reports_failure(self):
        suite = "scripts/test_delivery_check.py"
        (self.repo / suite).write_text(f'print("executed {suite}")\nraise SystemExit(1)\n')
        (self.repo / "scripts/delivery_check.py").unlink()
        plan = self.preview()
        self.assert_sample_selection(plan, [suite, self.transport, self.batch, self.overlap, *(self.task_suites - self.release_source)])
        result = self.command("affected", "--base", self.base, "--report", "result.json")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertEqual(result.stdout.splitlines().count(f"executed {suite}"), 1)
        report = json.loads((self.repo / "result.json").read_text())
        self.assertEqual(report["status"], "fail")
        self.assertEqual(report["selection"]["python_tests"], plan["python_tests"])
        stages = [stage for stage in report["stages"] if stage["name"] == suite]
        self.assertEqual([stage["status"] for stage in stages], ["fail"])
        self.assertGreaterEqual(stages[0]["duration_seconds"], 0)

    def test_affected_and_ci_reject_skipped_cases(self):
        suite = "scripts/test_delivery_check.py"
        (self.repo / suite).write_text('''import unittest
class Example(unittest.TestCase):
    def test_unavailable(self):
        self.skipTest("fixture")
if __name__ == "__main__":
    unittest.main()
''')
        self.gitleaks("8.30.1")
        for args in (("affected", "--base", self.base), ("delivery",)):
            with self.subTest(args=args):
                output = self.repo / f"{args[0]}.json"
                result = self.command(*args, "--report", str(output))
                self.assertIn("skipped=1", result.stdout)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                report = json.loads(output.read_text())
                self.assertIn((suite, "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def test_affected_and_ci_reject_clean_exit_during_suite_loading(self):
        suite = "scripts/test_delivery_check.py"
        self.gitleaks("8.30.1")
        for phase, source in (("import", "import sys\nsys.exit(0)\n"),
                              ("load_tests", "def load_tests(loader, tests, pattern):\n    raise SystemExit(0)\n")):
            (self.repo / suite).write_text(source)
            for args in (("affected", "--base", self.base), ("delivery",)):
                with self.subTest(phase=phase, mode=args[0]):
                    output = self.repo / f"{phase}-{args[0]}.json"
                    result = self.command(*args, "--report", str(output))
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    report = json.loads(output.read_text())
                    self.assertEqual(report["status"], "fail")
                    self.assertIn((suite, "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def unused_suite_path(self, name):
        path = Path("scripts") / name
        while (self.repo / path).exists():
            path = path.with_stem(path.stem + "_")
        return path.as_posix()

    def test_affected_and_ci_reject_unregistered_and_stale_suites(self):
        stale = "scripts/test_delivery_check.py"
        renamed = self.unused_suite_path("test_new_delivery.py")
        extra = self.unused_suite_path("test_new_guard.py")
        (self.repo / stale).rename(self.repo / renamed)
        (self.repo / extra).write_text("pass\n")
        hook = ".codex/hooks/test_session_start.py"
        moved = ".agents/skills/code-review/scripts/test_unknown.py"
        (self.repo / hook).rename(self.repo / moved)
        for args in (("affected", "--base", self.base, "--dry-run"), ("delivery",)):
            with self.subTest(args=args):
                result = self.command(*args)
                self.assertNotEqual(result.returncode, 0)
                for item in (stale, renamed, extra, hook, moved, "归属", "依赖"):
                    self.assertIn(item, result.stdout)

    def test_registering_another_shared_suite_unblocks_selection_and_execution(self):
        extra = self.unused_suite_path("test_extra_guard.py")
        (self.repo / extra).write_text(f'''import unittest
class Extra(unittest.TestCase):
    def test_extra(self):
        print("executed {extra}")
''')
        for args in (("affected", "--base", self.base), ("delivery",)):
            result = self.command(*args)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(extra, result.stdout)
        with (self.repo / "scripts/test_manifest.py").open("a") as manifest:
            manifest.write(f'\nPYTHON_SUITES["{extra}"] = {{"scripts/gh_fixture.py"}}\n')
        self.base = self.commit()
        (self.repo / "scripts/gh_fixture.py").write_text("pass\n")
        plan = self.preview()
        self.assertTrue(self.github | {extra} <= set(plan["python_tests"]))
        for args in (("affected", "--base", self.base), ("delivery",)):
            self.gitleaks("8.30.1")
            result = self.command(*args)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(result.stdout.splitlines().count(f"executed {extra}"), 1)
        shutil.copy2("scripts/test_run_tests.py", self.repo / "scripts/test_run_tests.py")
        check = subprocess.run([sys.executable, "scripts/test_run_tests.py",
                                "DeliverySelectionTests.test_shared_github_changes_explain_all_suites_once"],
                               cwd=self.repo, env=self.env, text=True, capture_output=True, timeout=20)
        self.assertEqual(check.returncode, 0, check.stderr)

    def gitleaks(self, version):
        tool = self.tools / "gitleaks"
        tool.write_text(f"#!/bin/sh\necho {version}\n")
        tool.chmod(0o700)

    def reported(self, *args, timeout=20):
        report = self.tools / "report.json"
        report.unlink(missing_ok=True)
        result = self.command(*args, "--report", report, timeout=timeout)
        self.assertTrue(report.is_file(), result.stdout)
        return result, json.loads(report.read_text())

    def tool(self, name, body):
        tool = self.tools / name
        tool.write_text("#!/bin/sh\n" + body + "\n")
        tool.chmod(0o700)
        return str(tool)

    def quick_tools(self):
        (self.repo / "go.mod").write_text("module example\n\ngo 1.25.7\n")
        self.tool("go", '''test "$GOPROXY" = off && test "$1" = version || exit 1
echo 'go version go1.25.7 linux/amd64' ''')
        self.tool("node", '''case "$1" in
--test) test "$*" = '--test --test-reporter=tap --help' || exit 1;;
*) echo v24.0.0;; esac''')

    def test_quick_probes_tools_before_tests_but_not_for_docs(self):
        self.docs_base()
        (self.repo / "README.md").touch()
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git", "gitleaks"})
        self.assertRegex(report["preflight"]["gitleaks"]["rules_digest"], r"^[a-f0-9]{64}$")
        for flags in ((), ("--preflight",)):
            result, report = self.reported("quick", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn("orchestrator_passed", report)
            for name in ("go", "node"):
                probe = report["preflight"][name]
                self.assertEqual(probe["status"], "fail")
                self.assertTrue(probe["reason"] and probe["hint"])
                self.assertGreaterEqual(probe["duration_seconds"], 0)
        self.quick_tools()
        result, report = self.reported("quick", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git", "node", "go"})
        self.tool("node", 'test "$1" != --test || exit 1; echo v24.0.0')
        self.tool("go", "echo 'go version go1.25.6 linux/amd64'; echo private-marker >&2")
        result, report = self.reported("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("private-marker", result.stdout + json.dumps(report))
        self.assertEqual(report["preflight"]["node"]["status"], "fail")
        self.assertEqual(report["preflight"]["go"]["status"], "fail")

    def test_preflight_only_is_not_a_test_or_reusable_pass(self):
        self.gitleaks("8.30.1")
        result, report = self.reported("delivery", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn("executed ", result.stdout)
        self.assertNotIn("orchestrator_passed", report)
        self.assertEqual(report["status"], "preflight_only")
        self.assertEqual(report["cleanup"], "not_started")
        self.assertEqual(report["preflight"]["gitleaks"]["status"], "pass")
        self.gitleaks("8.30.0")
        for flags in ((), ("--preflight",)):
            result, report = self.reported("delivery", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["status"], "fail")
            self.assertNotIn("orchestrator_passed", report)
            self.assertEqual(report["preflight"]["gitleaks"]["status"], "fail")
            self.assertIn("8.30.1", report["preflight"]["gitleaks"]["hint"])
            self.assertNotIn("executed ", result.stdout)

    def test_probe_timeout_reaps_detached_child_and_reports_other_failures(self):
        self.tool("node", '''exec python3 -c '
import subprocess, sys
from pathlib import Path
child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(9)"], start_new_session=True)
Path(".git/child").write_text(str(child.pid))
child.wait()' ''')
        result, report = self.reported("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        child = int((self.repo / ".git/child").read_text())
        self.assertFalse(Path(f"/proc/{child}").exists())
        self.assertIn("超时", report["preflight"]["node"]["reason"])
        self.assertEqual(report["preflight"]["go"]["status"], "fail")

    def mysql_tools(self):
        self.quick_tools()
        for tool in ("mysqld", "mysql"):
            self.tool(tool, f'''test "$*" = "--no-defaults --version" || {{ echo unsafe >.git/started; exit 1; }}
echo "{tool}  Ver 8.4.0"''')
        self.tool("stat", "echo ext4")

    def test_mysql_preflight_is_static_and_honors_disk_policy(self):
        self.mysql_tools()
        with (self.repo / "scripts/exec_test_mysql.py").open("a") as stream:
            stream.write("\nfrom types import SimpleNamespace\nshutil = SimpleNamespace(disk_usage=lambda path: SimpleNamespace(free=0))\n")
        result, report = self.reported("disk", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["preflight"]["mysql_storage"]["storage"], "磁盘")
        self.tool("stat", "echo tmpfs")
        result, report = self.reported("disk", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        probes = report["preflight"]
        self.assertEqual(probes["mysql_storage"]["status"], "fail")
        for name in ("mysql", "mysqld", "mysql_identity"):
            self.assertEqual(probes[name]["status"], "pass", result.stdout)
        self.assertNotIn("chromium", probes)
        self.assertFalse((self.repo / ".git/started").exists())
        (self.tools / "mysql").unlink()
        (self.tools / "mysqld").unlink()
        result, report = self.reported("serve", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("mysql", "mysqld"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.assertNotIn("chromium", report["preflight"])
        self.assertNotIn("node", report["preflight"])

    def test_race_requires_both_cgo_and_c_compilation(self):
        self.mysql_tools()
        self.tool("go", '''case "$*" in
version) echo 'go version go1.25.7 linux/amd64';;
'env CGO_ENABLED') echo "$CGO_ENABLED";;
'env CC') echo cc;; esac''')
        self.env["CGO_ENABLED"] = "0"
        result, report = self.reported("race", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("cgo", "cc"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.env["CGO_ENABLED"] = "1"
        self.tool("cc", "read source; test -n \"$source\"")
        result, report = self.reported("race", "--preflight")
        for name in ("cgo", "cc"):
            self.assertEqual(report["preflight"][name]["status"], "pass", result.stdout)

    def test_traffic_rejects_non_commit_before_mysql(self):
        self.mysql_tools()
        self.commit()
        result, report = self.reported("db-traffic", "--baseline", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("orchestrator_passed", report)
        self.assertEqual(report["preflight"]["baseline"]["status"], "fail")
        self.assertFalse((self.repo / ".git/started").exists())
        result, report = self.reported("db-traffic", "--preflight")
        self.assertNotIn("baseline", report["preflight"])

    def test_preflight_requires_tap_and_all_baseline_calibrations(self):
        self.mysql_tools()
        self.tool("node", 'case "$*" in *--test-reporter=tap*) exit 1;; *) echo v24.0.0;; esac')
        package = self.repo / "internal/relaygauge"
        package.mkdir(parents=True)
        fixture = package / "traffic_test.go"
        fixture.write_text("func TestDBTrafficWindowMySQL(t *testing.T) {}\n")
        baseline = self.commit()
        for mode, probe, flags in (("quick", "node", ()), ("db-traffic", "baseline", ("--baseline", baseline))):
            with self.subTest(probe=probe):
                result, report = self.reported(mode, "--preflight", *flags)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(report["preflight"][probe]["status"], "fail")
        with fixture.open("a") as stream:
            for test in ("TestDBTrafficMySQL", "TestDBTrafficLogMySQL", "TestDBTrafficRankingFallbackMySQL"):
                stream.write(f"func {test}(t *testing.T) {{}}\n")
        result, report = self.reported("db-traffic", "--preflight", "--baseline", self.commit())
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_only_full_validates_explicit_cli_and_version(self):
        self.mysql_tools()
        self.cli_smoke_tool()
        self.env["RELAYGAUGE_TEST_CODEX"] = str(self.tools / "private-marker")
        for version in (None, "0.178.9", "0.179.0-rc.1", "invalid", "0.179.0"):
            if version:
                self.tool("private-marker", f'test "$*" = --version || exit 1; echo "codex-cli {version}"')
            result, report = self.reported("full", "--preflight")
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            expected = "pass" if version == "0.179.0" else "fail"
            self.assertEqual(report["preflight"]["codex"]["status"], expected)
            self.assertNotIn("chromium", report["preflight"])
            self.assertNotIn("mysqldump", report["preflight"])
        self.env["RELAYGAUGE_TEST_CODEX"] = "absent"
        result, report = self.reported("disk", "--preflight")
        self.assertNotIn("codex", report["preflight"])

    def test_full_rejects_cli_residue_before_tests_and_database(self):
        self.mysql_tools()
        self.cli_smoke_tool()
        self.commit()
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("private-marker", "echo codex-cli 0.179.0")
        with (self.tools / "go").open("a") as stream:
            stream.write('''python3 -c 'import time; time.sleep(9)' >/dev/null 2>&1 &
echo $! >>.git/children
''')
        for count, flags in enumerate((("--preflight",), ()), 1):
            result, report = self.reported("full", *flags)
            self.assertNotEqual(result.returncode, 0)
            probe = report["preflight"]["codex"]
            self.assertEqual((probe["status"], probe["smoke"]), ("fail", "fail"))
            self.assertIn("残留子进程", probe["reason"])
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            self.assertNotIn("orchestrator_passed", report)
            self.assertEqual(report["cleanup"], "not_started")
            self.assertFalse((self.repo / ".git/started").exists())
            children = (self.repo / ".git/children").read_text().splitlines()
            self.assertEqual(len(children), count)
            self.assertFalse(Path(f"/proc/{children[-1]}").exists())

    def test_upgrade_inputs_are_checked_only_when_enabled(self):
        self.mysql_tools()
        candidate = self.tool("candidate", "echo unsafe >.git/started")
        self.env.update(PELICAN_TEST_WORKBENCH_A=candidate, PELICAN_TEST_WORKBENCH_C="absent",
                        PELICAN_TEST_WORKBENCH_PRE_STREAMING="absent", PELICAN_TEST_BACKUP_DIR="absent")
        result, report = self.reported("full", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("workbench_b", "workbench_c", "workbench_pre_streaming"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.assertNotIn("backup", report["preflight"])
        self.assertNotIn("mysqldump", report["preflight"])
        self.env.update(PELICAN_TEST_WORKBENCH_LEGACY=candidate, PELICAN_TEST_WORKBENCH_PRE_RETIREMENT="absent")
        result, report = self.reported("full", "--preflight")
        for name in ("backup", "mysqldump", "workbench_b", "workbench_pre_retirement"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        with tempfile.TemporaryDirectory() as backup:
            self.env.update(PELICAN_TEST_BACKUP_DIR=backup, PELICAN_TEST_WORKBENCH_B=candidate,
                            PELICAN_TEST_WORKBENCH_PRE_RETIREMENT=candidate, PELICAN_TEST_WORKBENCH_C=candidate,
                            PELICAN_TEST_WORKBENCH_PRE_STREAMING=candidate)
            self.tool("mysqldump", 'test "$*" = "--no-defaults --version" || exit 1; echo "mysqldump  Ver 8.4.0"')
            result, report = self.reported("full", "--preflight")
            for name in ("backup", "mysqldump", "workbench_a", "workbench_b", "workbench_legacy"):
                self.assertEqual(report["preflight"][name]["status"], "pass", result.stdout)
            self.assertEqual(list(Path(backup).iterdir()), [])
            self.assertNotIn(backup, result.stdout + json.dumps(report))
            self.assertFalse((self.repo / ".git/started").exists())
        self.base = self.commit()
        (self.repo / "scripts/test_issue_check.py").write_text("# changed\n")
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertFalse(report["selection"]["full"])
        self.assertNotIn("backup", report["preflight"])
        self.assertNotIn("workbench_legacy", report["preflight"])

    def browser_fixture(self):
        self.mysql_tools()
        self.env["PYTHONPATH"] = str(self.tools)
        (self.repo / "requirements.txt").write_text("playwright==1.66.1\n")
        metadata = self.tools / "playwright-1.66.1.dist-info"
        metadata.mkdir()
        (metadata / "METADATA").write_text("Name: playwright\nVersion: 1.66.1\n")
        package = self.tools / "playwright"
        package.mkdir()
        (package / "__init__.py").touch()
        (package / "sync_api.py").write_text('''
from pathlib import Path
from types import SimpleNamespace
class sync_playwright:
    def __enter__(self):
        self.chromium = self
        return self
    def __exit__(self, *args): pass
    def launch_persistent_context(self, user_data_dir, *, channel, headless, args):
        assert channel == "chromium" and headless and any("~NOTFOUND" in arg for arg in args)
        Path(user_data_dir).mkdir(exist_ok=True)
        Path(".git/profile").write_text(str(user_data_dir))
        if Path(".git/block").exists():
            import os, time
            Path(".git/browser").write_text(str(os.getpid()))
            time.sleep(20)
        if Path(".git/unavailable").exists(): raise RuntimeError("private-marker")
        self.browser = SimpleNamespace(version="142.0.0.0")
        return self
    def new_page(self):
        Path(".git/opened").touch()
        return SimpleNamespace(url="about:blank", close=lambda: None)
    def close(self): Path(".git/closed").touch()
''')

    def test_accept_one_browser_scenario(self):
        self.browser_fixture()
        self.commit()
        result, report = self.reported("accept", "--scenario", "route", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["selection"]["browser_scenarios"], ["route"])
        self.assertEqual(report["preflight"]["chromium"]["status"], "pass")
        for mode, scenario in (("accept", "unknown"), ("quick", "route"), ("affected", "route")):
            self.assertEqual(self.command(mode, "--scenario", scenario, "--preflight").returncode, 2)

    def test_browser_preflight_uses_worktree_venv_after_filtering_foreign_venv(self):
        self.assertIn("DeliverySelectionTests." + self._testMethodName,
                      run_tests.framework_cases("scripts/resource_dependencies.py"))
        self.browser_fixture()
        self.env.pop("GITHUB_ACTIONS", None)
        with tempfile.TemporaryDirectory() as home:
            foreign = Path(home) / "private-marker"
            venv.EnvBuilder(with_pip=False, symlinks=True).create(foreign)
            self.env.update(HOME=home, PATH=str(foreign / "bin") + os.pathsep + self.env["PATH"],
                            VIRTUAL_ENV=str(foreign), PLAYWRIGHT_BROWSERS_PATH=str(foreign))
            api = self.tools / "playwright/sync_api.py"
            valid = api.read_text()
            api.write_text('raise ImportError("private-marker")')
            command = ("accept", "--scenario", "review", "--preflight")
            for kind in ("system", "worktree"):
                if kind == "worktree":
                    venv.EnvBuilder(with_pip=False, symlinks=True).create(self.repo / ".venv")
                result, report = self.reported(*command)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(report["preflight"]["python"]["environment"], kind)
                failure = report["preflight"]["chromium"]
                self.assertIn("无法加载 Playwright", failure["reason"])
                self.assertIn("工作树外", failure["reason"])
                self.assertIn("uv venv --offline", failure["hint"])
                self.assertIn("docs/test-environment.md", failure["hint"])
                for marker in (home, str(self.repo), "private-marker"):
                    self.assertNotIn(marker, result.stdout + json.dumps(report))
            api.write_text("""import os, sys
from pathlib import Path
assert Path(sys.prefix) == Path.cwd() / '.venv'
assert sys.prefix == os.environ['VIRTUAL_ENV']
assert 'PLAYWRIGHT_BROWSERS_PATH' not in os.environ
assert 'private-marker' not in os.environ['PATH']
""" + valid)
            result, report = self.reported(*command)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(report["preflight"]["chromium"]["status"], "pass")

    def test_browser_low_memory_delays_only_browser_tasks(self):
        self.browser_fixture()
        with (self.repo / "scripts/runner_preflight.py").open("a") as stream:
            stream.write("\ndef available_memory(): return 1\n")
        result, report = self.reported("accept", "--scenario", "review")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("内存", report["preflight"]["chromium"]["reason"])
        self.assertEqual(report["cleanup"], "not_started")
        self.assertFalse((self.repo / ".git/opened").exists())
        result, report = self.reported("quick", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_browser_launch_fails_before_business_tests_or_mysql(self):
        self.browser_fixture()
        self.commit()
        (self.repo / ".git/unavailable").touch()
        self.assertTrue(self.preview()["accept"])
        profile = self.repo / ".git/profile"
        self.assertFalse(profile.exists())
        for flags in ((), ("--preflight",)):
            result, report = self.reported("affected", "--base", self.base, *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            self.assertNotIn("orchestrator_passed", report)
            self.assertEqual(report["preflight"]["chromium"]["status"], "fail")
            self.assertIn("启动", report["preflight"]["chromium"]["reason"])
            self.assertIn("配套 Chromium", report["preflight"]["chromium"]["hint"])
            self.assertIn("docs/test-environment.md", report["preflight"]["chromium"]["hint"])
            self.assertEqual(report["preflight_only"], bool(flags))
            self.assertFalse(Path(profile.read_text()).exists())
            self.assertFalse((self.repo / ".git/started").exists())
        (self.repo / ".git/unavailable").unlink()
        result, report = self.reported("accept", "--preflight")
        self.assertEqual(report["preflight"]["chromium"]["status"], "pass", result.stdout)
        self.assertTrue((self.repo / ".git/opened").exists())
        self.assertTrue((self.repo / ".git/closed").exists())
        self.assertFalse(Path(profile.read_text()).exists())
        (self.repo / "requirements.txt").write_text("playwright==1.66.2\n")
        result, report = self.reported("accept", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["preflight"]["chromium"]["status"], "fail")

    def test_interrupt_during_browser_preflight_cleans_profile_and_process(self):
        self.browser_fixture()
        (self.repo / ".git/block").touch()
        marker = self.repo / ".git/browser"
        report = self.tools / "report.json"
        with subprocess.Popen(["./scripts/test.sh", "accept", "--preflight", "--report", report], cwd=self.repo,
                              env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as runner:
            try:
                deadline = time.monotonic() + 8
                while not marker.exists() and runner.poll() is None and time.monotonic() < deadline:
                    time.sleep(0.02)
                self.assertTrue(marker.exists())
            finally:
                runner.terminate()
            self.assertEqual(runner.wait(timeout=6), 130)
        self.assertFalse(Path(f"/proc/{int(marker.read_text())}").exists())
        self.assertFalse(Path((self.repo / ".git/profile").read_text()).exists())
        self.assertEqual(json.loads(report.read_text())["status"], "interrupted")

    def test_affected_preflight_follows_runner_and_playwright_inputs(self):
        (self.repo / "requirements.txt").write_text("playwright==0.0.0\n")
        self.assertTrue(self.preview()["accept"])
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("chromium", report["preflight"])
        self.assertNotIn("node", report["preflight"])
        with (self.repo / "scripts/runner_preflight.py").open("a") as stream:
            stream.write("\n")
        plan = self.preview()
        self.assertFalse(plan["full"])
        self.assertTrue(plan["framework_tests"])
        self.assertEqual(plan["python_tests"], [
            "scripts/test_resource_dependencies.py",
            "scripts/test_resource_lifecycle.py",
            "scripts/test_resource_manager.py",
        ])

    def test_preflight_bootstrap_does_not_disclose_failed_git_input(self):
        result = self.command("affected", "--preflight", "--base", "private-marker")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("private-marker", result.stdout)
        self.assertIn("--base", result.stdout)
        (self.tools / "git").unlink()
        self.tool("git", "exit 0")
        result, report = self.reported("quick", "--preflight")
        self.assertEqual(report["preflight"]["git"]["status"], "fail")
        self.assertEqual(report["preflight"]["go"]["status"], "fail")
        (self.tools / "python3").unlink()
        result = self.command("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Python 3.9", result.stdout)

    def test_ci_executes_all_delivery_suites_once(self):
        self.gitleaks("8.30.1")
        result = self.command("delivery")
        self.assertEqual(result.returncode, 0, result.stdout)
        executed = [line.removeprefix("executed ") for line in result.stdout.splitlines() if line.startswith("executed ")]
        self.assertTrue(self.github | self.security | self.agent_suites <= set(executed))
        self.assertEqual(len(executed), len(set(executed)))

    def test_version_probe_uses_filtered_test_environment(self):
        self.env.update(MYSQL_HOST="fixture", HTTPS_PROXY="fixture", RELAYGAUGE_LIVE_PRICE_TEST="fixture")
        self.gitleaks("8.30.1")
        with (self.tools / "gitleaks").open("a") as tool:
            tool.write('test -z "$MYSQL_HOST$HTTPS_PROXY$RELAYGAUGE_LIVE_PRICE_TEST"\n')
        result, report = self.reported("delivery", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["preflight"]["gitleaks"]["status"], "pass")
        self.assertNotIn("executed ", result.stdout)

    def test_scanner_dependencies_require_pinned_tool_only_at_execution(self):
        for source in ("scripts/check_sensitive.py", ".gitleaks.toml", "scripts/reviewed-lines.json"):
            (self.repo / source).write_text("\n")
        plan = self.preview()
        self.assert_sample_selection(plan, self.security | {"scripts/test_task_pr.py"})
        for version in (None, "8.30.0"):
            if version:
                self.gitleaks(version)
            with self.subTest(version=version):
                result = self.command("affected", "--base", self.base)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("Gitleaks 8.30.1", result.stdout)
                self.assertIn("docs/deployment.md", result.stdout)
                self.assertNotIn("executed ", result.stdout)
                self.assertEqual((self.tools / "gitleaks").exists(), bool(version))

    def test_runner_changes_execute_real_selector_smoke_and_require_every_case(self):
        shutil.copy2("scripts/test_run_tests.py", self.repo / "scripts/test_run_tests.py")
        self.base = self.commit()
        manifest = self.repo / "scripts/test_manifest.py"
        with manifest.open("a") as stream:
            stream.write("\n")
        commit = self.commit()
        plan = self.preview()
        self.assertFalse(plan["full"] or plan["accept"])
        self.assertEqual(plan["python_tests"], ["scripts/test_ci_delivery.py", "scripts/test_ci_timing.py",
                                                "scripts/test_feature_map.py", "scripts/test_main_release_gate.py",
                                                "scripts/test_task_ci.py", "scripts/test_task_pr.py"])
        self.assertIn("DeliverySelectionTests.test_ordinary_affected_runs_selected_check_without_framework",
                      plan["framework_tests"])
        # 这两次入口还会在多层临时仓库内启动真实选测，单独留出嵌套自测的开销。
        result, report = self.reported("affected", "--base", self.base, "--formal", timeout=60)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["orchestrator_passed"], [case.split(".")[-1] for case in plan["framework_tests"]])
        self.verify(report, commit)
        self.verify(dict(report, orchestrator_passed=report["orchestrator_passed"][1:]), commit, code=1)
        with manifest.open("a") as stream:
            stream.write('PYTHON_SUITES["scripts/test_issue_check.py"] = set()\n')
        result, report = self.reported("affected", "--base", self.base, timeout=60)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("test_shared_github_changes_explain_all_suites_once", result.stdout)
        self.assertEqual(report["status"], "fail")


class AffectedSelectionTests(unittest.TestCase):
    def select(self, *paths):
        return run_tests.affected_selection(list(paths))

    def test_agent_tools_select_only_their_registered_suites(self):
        inputs = {
            ".agents/skills/code-review/scripts/test_scope.py": (".agents/skills/code-review/scripts/scope.py",),
            ".codex/hooks/test_session_start.py": (
                ".codex/hooks/session-start.py", ".trellis/scripts/common/context.py",
            ),
            "scripts/test_setup_worktree.py": ("scripts/setup-worktree.py", ".codex/environments/environment.toml"),
            "scripts/test_agent_skills.py": (
                "docs/agents/check-skills.py", "docs/agents/skills.md", ".agents/skills/removed/SKILL.md",
                ".agents/skills/added/agents/openai.yaml",
            ),
        }
        for suite, sources in inputs.items():
            for source in (suite, *sources):
                with self.subTest(source=source):
                    plan = run_tests.affected_selection([source], source={source})
                    self.assertEqual(plan["python_tests"], [suite])
                    self.assertFalse(plan["gaps"] or plan["framework_tests"])
        self.assertCountEqual(self.select(*(s for paths in inputs.values() for s in paths))["python_tests"], inputs)
        for path in (".agents/skills/code-review/replay.md", "AGENTS.md", "docs/agents/setup.md"):
            self.assertTrue(run_tests.affected_selection([path], source={path})["gaps"])
            deleted = run_tests.affected_selection([path], source=set())
            self.assertEqual(deleted["python_tests"], ["scripts/test_agent_skills.py"])
        mixed = ["CODING_STANDARDS.md", ".codex/hooks.json"]
        for present in (True, False):
            files = set(mixed if present else mixed[1:])
            expected = [".codex/hooks/test_session_start.py", "scripts/test_setup_worktree.py"]
            if not present:
                expected.append("scripts/test_agent_skills.py")
            plan = run_tests.selected_files(mixed, source=files)
            self.assertCountEqual(plan["python_tests"], expected)
            self.assertTrue(plan["gaps"])  # 检查引用不代表文档内容经过行为验证。
        for path in (".trellis/index.md", "docs/agents/check-setup.py"):
            self.assertTrue(self.select(path)["gaps"])

    def test_ci_evidence_suites_have_explicit_source_and_shared_dependencies(self):
        inputs = {
            "feature_map": ("scripts/check_feature_map.py", "web/index.html", "docs/agents/feature-map.md",
                            "scripts/test_manifest.py", "scripts/accept-browser.py", "scripts/accept-review.py",
                            "internal/relaygauge/local_workspace_test.go"),
            "release_source": ("scripts/release_source.py", "scripts/reg_push.py", "scripts/issue_check.py",
                               "scripts/gh_fixture.py", "scripts/delivery_stats.py"),
            "task_pr": ("scripts/retry_source_gate.py", "scripts/reg_push.py",
                        "scripts/check_pr_body.py", "scripts/check_task_pr.py", "scripts/main_release_gate.py",
                        ".github/workflows/main-source-branch.yml", "scripts/task_ci.py"),
            "pr_overlap": (
                "scripts/pr_overlap.py", "scripts/preflight_check.py", "scripts/security_hooks.py",
                "scripts/delivery_check.py", "scripts/gh_fixture.py", "scripts/issue_check.py", "scripts/delivery_stats.py",
            ),
            "delivery_check": ("scripts/task_ci.py", "scripts/task_evidence.py", ".github/workflows/task-ci.yml"),
            "delivery_transport": ("scripts/delivery_session.py", "scripts/delivery_retry.py",
                                   "scripts/resource_worktrees.py", "scripts/reg_push.py"),
            "delivery_batch": ("scripts/delivery_history.py", "scripts/delivery_decisions.py", "scripts/delivery_review.py",
                               "scripts/delivery_session.py", "scripts/delivery_retry.py",
                               "scripts/task_ci.py", "scripts/task_evidence.py", ".github/workflows/task-ci.yml"),
            "task_evidence": (
                "scripts/task_evidence.py", "scripts/delivery_check.py", "scripts/issue_check.py",
                "scripts/gh_fixture.py", "scripts/delivery_stats.py",
            ),
            "task_ci": (
                "scripts/task_ci.py", "scripts/task_evidence.py", "scripts/delivery_check.py",
                "scripts/issue_check.py", "scripts/gh_fixture.py", "scripts/delivery_stats.py",
                ".github/workflows/task-ci.yml",
            ),
            "integration_ci": (
                "scripts/integration_ci.py", "scripts/task_ci.py", "scripts/task_evidence.py",
                "scripts/reg_push.py",
                "scripts/delivery_check.py", "scripts/issue_check.py", "scripts/gh_fixture.py",
                "scripts/delivery_stats.py",
                ".github/workflows/task-ci.yml", ".github/workflows/integration-ci.yml",
            ),
        }
        for name, extra in inputs.items():
            suite = f"scripts/test_{name}.py"
            for source in (suite, *extra):
                with self.subTest(source=source, suite=suite):
                    plan = self.select(source)
                    self.assertEqual(plan["python_tests"].count(suite), 1)
                    self.assertFalse(plan["gaps"])

    def test_affected_race_covers_background_and_mysql_lock_behavior(self):
        package = "./internal/relaygauge"
        background = self.select("internal/relaygauge/background.go")
        self.assertFalse(background["needs_mysql"])
        self.assertRegex("TestBackgroundDispatch", background["race_filters"][package])
        locks = self.select("internal/relaygauge/ranking_worker.go", "internal/relaygauge/store_named_lock.go")
        self.assertTrue(locks["needs_mysql"])
        for name in ("TestGroupRankingsBackfillLockOrderMySQL", "TestGroupRankingsConcurrentBackfillMySQL",
                     "TestSharedRelayStationWriteDisconnectMySQL"):
            self.assertRegex(name, locks["race_filters"][package])
        groups = self.select("internal/relaygauge/groups.go")
        self.assertRegex("TestGroupGenerationConcurrencyMySQL", groups["race_filters"][package])
        price = self.select("internal/relaygauge/official_price_store.go")
        self.assertFalse(price["needs_mysql"] or price["race_filters"])
        for file, name in (("official_price_sql.go", "TestCacheEstimateHistoryMySQL"),
                           ("db_identity.go", "TestDatabasePreflightProcessMySQL"),
                           ("http.go", "TestWorkbenchMySQL")):
            with self.subTest(file=file):
                plan = self.select("internal/relaygauge/" + file)
                self.assertTrue(plan["needs_mysql"])
                self.assertRegex(name, plan["go_filters"][package])
                self.assertNotRegex("TestGroupRankingsMySQL", plan["go_filters"][package])
        mixed = self.select("internal/relaygauge/store_named_lock.go", "scripts/accept-review.py")
        self.assertEqual(set(mixed["browser_scenarios"]), {"review"})
        self.assertTrue(mixed["needs_mysql"])
        self.assertFalse(mixed["full"])
        self.assertRegex("TestConnectionLockReserveMySQL", mixed["race_filters"][package])
        self.assertNotRegex("TestLocalWorkspaceMySQL", mixed["race_filters"][package])
        self.assertRegex("TestLocalWorkspaceMySQL", mixed["go_filters"][package])
        self.assertNotRegex("TestGroupRankingsMySQL", mixed["go_filters"][package])

    def test_deploy_local_preserves_billing_selection(self):
        for path in ("deploy/ranking-install.sql", "deploy/ranking.sh"):
            selected = self.select(path)
            self.assertEqual(selected["deploy_local"], "deploy/test-deploy-local.sh")
            self.assertTrue(selected["needs_mysql"])
            self.assertEqual(selected["go_regex"], [run_tests.FILTERS["billing"]])
        self.assertNotIn("deploy_local", self.select("docs/deployment.md"))

    def test_web_changes_run_node_tests(self):
        for path, tests in (
                ("web/login.js", {"web/login.test.cjs"}),
                ("web/official-prices.js", {"web/official_prices_ui.test.cjs"}),
                ("web/codex_routes_ui.js", {"web/codex_routes_ui.test.cjs"}),
                ("browser-extension/site.js", {"browser-extension/sub2api.test.cjs"}),
                ("browser-extension/newapi.js", {"browser-extension/newapi.test.cjs"}),
                ("web/generation_ui.test.cjs", {"web/generation_ui.test.cjs"})):
            with self.subTest(path=path):
                selected = self.select(path)
                self.assertEqual(selected["node_files"], tests)
                self.assertTrue(selected["node"])
                self.assertFalse(any(selected[key] for key in ("node_all", "go", "accept", "needs_mysql")))

    def test_unknown_extension_script_exposes_gap_and_limits_fallback_to_extension(self):
        selected = self.select("browser-extension/unknown.js")
        self.assertFalse(selected["node_all"] or selected["accept"])
        self.assertTrue(any("unknown.js" in gap for gap in selected["gaps"]))
        self.assertEqual(selected["node_files"], {str(path) for path in Path("browser-extension").glob("*.test.cjs")})

    def test_web_assets_keep_contributors_without_unrelated_suites(self):
        selected = self.select("web/index.html", "web/login.css", "browser-extension/newapi.js",
                               "internal/relaygauge/official_price_store.go")
        self.assertEqual(selected["frontend_static"], {"web/index.html", "web/login.css"})
        self.assertEqual(selected["node_files"], {"web/generation_ui.test.cjs", "web/proxy_management_ui.test.cjs",
                                                 "web/browser_relay_ui.test.cjs", "browser-extension/newapi.test.cjs"})
        self.assertIn("internal/relaygauge/official_price_store_test.go", selected["go_test_files"])
        self.assertFalse(selected["node_all"])
        self.assertFalse(selected["accept"])

    def test_go_change_with_same_stem_test_runs_only_companion_test_names(self):
        selected = self.select("internal/relaygauge/official_price_parser.go")
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/official_price_parser_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestFetchOfficialPricesLive|TestParseOfficialPrices|TestParseOfficialPricesRejectInvalid|"
            "TestSeedPricesRetainLegacySnapshots)$"
        ])

    def test_go_change_with_companion_runs_only_its_tests(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])
        self.assertTrue(selected["needs_mysql"])

    def test_go_change_without_companion_uses_existing_test_domain(self):
        selected = self.select("internal/relaygauge/official_price_sync.go")
        self.assertEqual(selected["go_test_files"], set())
        self.assertEqual(selected["go_regex"], [run_tests.FILTERS["billing"]])
        self.assertTrue(selected["needs_mysql"])

    def test_embedded_catalog_selects_responses_with_or_without_generator(self):
        for snapshot in ("models.json", "astra.json"):
            for scripts in ([], ["scripts/codex-catalog.py"]):
                with self.subTest(snapshot=snapshot, scripts=scripts):
                    selected = self.select(f"internal/responses/catalog/{snapshot}", *scripts)
                    self.assertTrue(selected["go"])
                    self.assertEqual(selected["go_packages"], {"./internal/responses"})
                    self.assertFalse(selected["needs_mysql"])
                    pattern = selected["go_filters"]["./internal/responses"]
                    for test in ("TestCodexCatalogSnapshot", "TestAstraCapabilityProfiles", "TestDisplayPartialReviewHTTP"):
                        self.assertRegex(test, pattern)
                    self.assertNotRegex("TestProxyUpstreamTimeouts", pattern)

    def test_standalone_go_package_change_runs_that_package(self):
        selected = self.select("internal/responses/proxy.go")
        self.assertEqual(selected["go_packages"], {"./internal/responses"})
        self.assertFalse(selected["needs_mysql"])

    def test_known_relaygauge_area_selects_mysql_specialty(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])

    def test_unknown_relaygauge_change_fails_safe_to_full_mysql_package(self):
        selected = self.select("internal/relaygauge/unclassified_feature.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_regex"], [])

        mixed = self.select("internal/relaygauge/unclassified_feature.go", "internal/responses/display_preferences.go")
        self.assertEqual(mixed["go_filters"]["./internal/relaygauge"], "")
        self.assertEqual(mixed["go_filters"]["./internal/responses"], "^(TestDisplayPartialReviewHTTP)$")

    def test_shared_go_dependency_change_compiles_commands_and_runs_smoke_cases(self):
        for path in ("go.mod", "go.sum"):
            selected = self.select(path)
            self.assertFalse(any(selected[key] for key in ("full", "node", "needs_mysql", "accept")))
            self.assertIn("./cmd/relaygauge", selected["go_packages"])
            self.assertRegex("TestWebSession", selected["go_filters"]["./internal/relaygauge"])
            self.assertTrue(selected["gaps"])
            self.assertTrue(run_tests.evidence.expected_go("affected", selected, None))

    def test_database_boundaries_survive_mixed_changes_in_either_order(self):
        for path, required in (
            ("cache_estimate", ("TestCacheEstimateHistoryMySQL",)),
            ("endpoint_migration", ("TestEndpointMigrationMySQL", "TestEndpointMigrationExceptionsMySQL")),
            ("relay_station_lock", ("TestRelayStationChecksDuringTransactionMySQL", "TestRelayStationStopsOnShutdownMySQL")),
            ("store_named_lock", ("TestConnectionLockReserveMySQL", "TestSharedDatabaseStartupMySQL", "TestSharedRelayStationWriteDisconnectMySQL")),
            ("responses_store", ("TestCodexModelRouteMigrationMySQL", "TestCodexModelRouteWritesAndAvailabilityMySQL")),
        ):
            with self.subTest(path=path):
                paths = [f"internal/relaygauge/{path}.go", "internal/relaygauge/official_price_store.go",
                         "internal/responses/display_preferences.go"]
                for selected in (self.select(*paths), self.select(*reversed(paths))):
                    self.assertTrue(selected["needs_mysql"])
                    regex = selected["go_filters"]["./internal/relaygauge"]
                    for test in (*required, "TestOfficialPriceDecisions"):
                        self.assertRegex(test, regex)
                    self.assertNotRegex("TestUnrelated", regex)
                    self.assertEqual(selected["go_filters"]["./internal/responses"], "^(TestDisplayPartialReviewHTTP)$")

    def test_meter_changes_run_mysql_calibration(self):
        selected = self.select('internal/dbtraffic/mysql.go')
        self.assertTrue(selected['needs_mysql'])
        self.assertIn('./internal/relaygauge', selected['go_packages'])
        self.assertIn('DBTraffic', selected['go_filters']['./internal/relaygauge'])

    def test_traffic_runner_requires_traffic_self_tests_and_opt_in_windows(self):
        for path in ('scripts/db_traffic.py', 'scripts/db_traffic_reads.py', 'scripts/db_traffic_pools.py', db_traffic.VIEW_SOURCE):
            self.assertTrue(any('Traffic' in case for case in self.select(path)['framework_tests']))
        for path in ('scripts/db_traffic_routes.py', 'scripts/db_traffic_527.py', 'testdata/db_traffic_527_check.py'):
            self.assertIn('CoordinationTests.test_standalone_sampling_wait_and_read_only_verification',
                          self.select(path)['framework_tests'])
        for name in (test_manifest.TRAFFIC_WINDOW, test_manifest.TRAFFIC_READS, test_manifest.TRAFFIC_POOLS):
            self.assertEqual(test_manifest.OPTIONAL_TESTS[name], 'benchmark')
        self.assertTrue(set(test_manifest.TRAFFIC_CALIBRATIONS).isdisjoint(test_manifest.OPTIONAL_TESTS))

    def test_traffic_scope_covers_cumulative_changes_and_comparison_errors(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = dict(PATH=os.environ['PATH'], HOME=directory, GIT_CONFIG_NOSYSTEM='1')

            def command(*args):
                return subprocess.check_output(args, cwd=root, env=env, text=True, stderr=subprocess.PIPE).strip()

            def git(*args):
                return command('git', '-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', *args)

            def change(path, content):
                target = root / path
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(content)
                git('add', '.')
                git('commit', '-qm', 'change')

            # 每种输出都经真实 CLI 核对一次。后续同类变更仍逐次对临时库做 Git 比较。
            checked = set()

            def check(kind, expected, compare):
                if (kind, expected) not in checked:
                    result = command(sys.executable, '-I', test_manifest.__file__, f'--{kind}-scope')
                    self.assertEqual(result, f'{kind}={expected}')
                    checked.add((kind, expected))
                    return
                isolated = dict(env, GIT_DIR=str(root / '.git'), GIT_WORK_TREE=str(root))
                with patch.dict(os.environ, isolated, clear=True), patch.object(sys, 'path', sys.path.copy()):
                    self.assertEqual(compare(), expected)

            def scope(expected):
                check('traffic', expected, test_manifest.traffic_scope)

            def race(expected):
                check('race', expected, test_manifest.race_scope)

            git('init', '-q')
            git('commit', '-qm', 'base', '--allow-empty')
            scope('true')
            race('unknown')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            change('README.md', 'docs')
            scope('false')
            race('exempt')
            change('web/login.css', 'body {}')
            race('exempt')
            change('docs/unknown.md', 'unknown')
            race('unknown')
            change('scripts/check_db_traffic.py', '')
            scope('true')
            change('README.md', 'later docs')
            scope('true')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            change('internal/dbtraffic/meter.go', '')
            scope('true')
            for name in ('store.go', 'http.go', 'codex_billing.go'):
                with self.subTest(path=name):
                    git('update-ref', 'refs/remotes/origin/main', 'HEAD')
                    change('internal/relaygauge/' + name, '')
                    scope('true')
            for name, source in (('spawn.go', 'go execute()'), ('state.go', 'shared++'),
                                 ('worker.go', 'ticker.Reset(timeout)'), ('lock.go', 'mu.Lock()'),
                                 ('query.go', 'db.BeginTx(ctx, nil)'), ('migration.sql', 'BEGIN')):
                with self.subTest(name=name):
                    git('update-ref', 'refs/remotes/origin/main', 'HEAD')
                    change('internal/relaygauge/' + name, source)
                    race('required')
                    change('README.md', name)
                    race('required')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            git('mv', 'internal/relaygauge/spawn.go', 'GLOSSARY.md')
            git('commit', '-qm', 'rename')
            race('required')

    def test_docs_only_change_does_not_select_code_suites(self):
        selected = self.select("docs/mysql-test-environment.md")
        self.assertFalse(selected["node"])
        self.assertFalse(selected["go"])
        self.assertFalse(selected["needs_mysql"])

    def test_route_code_does_not_fall_into_general_relay_filter(self):
        selected = self.select("internal/relaygauge/codex_routes_store.go")
        self.assertTrue(selected["accept"])
        self.assertEqual(selected["go_regex"], [
            "^(TestCodexOrderedChannelsSkipFrozenPrimary|TestCodexRouteCredentials|"
            "TestCodexRouteReviewAndAvailabilityMySQL|TestResponsesLegacyGroupAfterRouteRemoval)$"
            "|^TestLocalWorkspaceMySQL$"
        ])

    def test_browser_coverage_and_full_package_are_not_lost(self):
        map_inputs = {
            "web/model-fingerprint.js", "scripts/accept-desktop.py",
            "scripts/accept-route.py", "scripts/accept-service-nodes.py",
        }
        for path, scenario in (
                ("browser-extension/worker.js", "workspace"),
                ("browser-extension/embed.go", "workspace"),
                ("browser-extension/request-control.js", "workspace"),
                ("browser-extension/desktop.html", "desktop"),
                ("scripts/accept-desktop.py", "desktop"),
                ("scripts/accept-route.py", "route"),
                ("internal/relaygauge/site_egress.go", "route"),
                ("web/review-reminders.js", "review"),
                ("scripts/review_checks.py", "review"),
                ("scripts/review_controls.py", "review"),
                ("scripts/review_probe.py", "review"),
                ("web/desktop-notifications.js", "desktop"),
                ("web/model-fingerprint.js", "fingerprint"),
                ("internal/relaygauge/quality_closure.go", "quality-override"),
                ("internal/relaygauge/codex_routes_quality.go", "quality-override"),
                ("scripts/accept-service-nodes.py", "service-nodes")):
            with self.subTest(path=path):
                selected = self.select(path)
                self.assertTrue(selected["accept"])
                self.assertEqual(selected["browser_scenarios"], [scenario])
                self.assertEqual(selected["python_tests"],
                                 ["scripts/test_feature_map.py"] if path in map_inputs else [])
                self.assertTrue(any(path in reason and scenario in reason for reason in selected["reasons"]))
                self.assertEqual(self.select("internal/relaygauge/unknown.go", path)["go_regex"], [])
        for auth in ("browser-extension/authorize.html", "browser-extension/authorize.js"):
            selected = self.select(auth)
            self.assertEqual(selected["browser_scenarios"], ["workspace"])
            self.assertTrue(any(auth in gap for gap in selected["gaps"]))
        seed = "scripts/seed-codex-overview-fixture.py"
        grant = "scripts/accept-desktop-fixture.py"
        self.assertEqual(self.select(seed)["browser_scenarios"], ["desktop", "review", "workspace"])
        self.assertEqual(self.select(grant)["browser_scenarios"], ["desktop", "quality-override"])
        self.assertEqual(self.select(seed, grant)["browser_scenarios"], ["desktop", "quality-override", "review", "workspace"])
        shared = self.select("internal/relaygauge/local_workspace_test.go")
        self.assertEqual(shared["browser_scenarios"], sorted(test_manifest.BROWSER_SCENARIOS))
        self.assertEqual(shared["go_filters"], shared["race_filters"])
        selected = self.select("web/probe-budget.js", "browser-extension/worker.js", "scripts/accept-route.py")
        self.assertEqual(selected["browser_scenarios"], ["route", "workspace"])
        self.assertEqual(selected["node_files"], {"browser-extension/worker.test.cjs", "browser-extension/desktop.test.cjs"})
        self.assertEqual(self.select("requirements.txt")["browser_scenarios"], sorted(test_manifest.BROWSER_SCENARIOS))
        for path in ("web/index.html", "web/login.css", "docs/example.md", "internal/relaygauge/group_rankings.go",
                     "internal/relaygauge/official_price_http.go", "internal/relaygauge/http.go"):
            self.assertFalse(self.select(path)["accept"])

    def test_inherited_database_and_external_settings_are_not_used(self):
        source = dict(PELICAN_TEST_MYSQL_SOCKET="unexpected", RELAYGAUGE_LIVE_PRICE_TEST="1",
                      MYSQL_PWD="unexpected", RELAYGAUGE_TEST_MYSQL_PID="unexpected", RELAYGAUGE_DATABASE="unexpected",
                      RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS="unexpected", RELAYGAUGE_TEST_SESSION="serve",
                      HTTPS_PROXY="unexpected", http_proxy="unexpected", RELAYGAUGE_REMOTE_HOST="unexpected")
        optional = dict(RELAYGAUGE_TEST_CODEX="fixture-cli", PELICAN_TEST_WORKBENCH_A="fixture-a",
                        PELICAN_TEST_WORKBENCH_LEGACY="fixture-legacy", PELICAN_TEST_BACKUP_DIR="fixture-dir")
        source.update(optional)
        for mode in ("quick", "affected", "accept", "serve", "disk", "race", *run_tests.FILTERS):
            with self.subTest(mode=mode):
                self.assertEqual(run_tests.test_environment(source, mode), {"GOFLAGS": "", "TZ": "UTC"})
        self.assertEqual(run_tests.test_environment(source, "full"), {**optional, "GOFLAGS": "", "TZ": "UTC"})

    def test_socket_must_belong_to_this_run(self):
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind("")  # Linux assigns a unique abstract socket.
            listener.listen()
            address = listener.getsockname()
            run_tests.check_socket(address, os.getpid())
            with self.assertRaisesRegex(RuntimeError, "mysqld"):
                run_tests.check_socket(address, os.getpid() + 1)

    def test_failed_suite_still_verifies_and_reports_cleanup(self):
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline") as snapshot:
            with self.assertRaisesRegex(RuntimeError, "test failure"):
                with run_tests.database("full", {}, report):
                    raise RuntimeError("test failure")
            self.assertEqual(snapshot.call_count, 2)
            self.assertEqual(report["cleanup"], "pass")

    def test_database_mismatch_never_counts_as_success(self):
        report = {}
        with patch("os.getuid", return_value=1000), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))) as factory, \
                patch.object(run_tests, "snapshot", side_effect=["baseline", "unexpected"]):
            with self.assertRaisesRegex(RuntimeError, "清单不一致"):
                with run_tests.database("disk", {}, report):
                    pass
            factory.assert_called_once_with({}, True)
            self.assertNotEqual(report["cleanup"], "pass")

    def test_tmpfs_initialization_failures_allow_private_disk_fallback(self):
        instance = run_tests.MySQLProcess()
        with patch.object(instance, "run", side_effect=subprocess.TimeoutExpired(["mysqld"], 60)):
            self.assertFalse(run_tests.initialize_mysql(instance, [], {}, "tmpfs"))
        with patch.object(instance, "run", side_effect=OSError("fixture")):
            self.assertFalse(run_tests.initialize_mysql(instance, [], {}, "tmpfs"))
            with self.assertRaises(OSError):
                run_tests.initialize_mysql(instance, [], {}, "磁盘")

    def test_storage_prefers_executable_tmpfs_unless_disk_requested(self):
        with patch("os.access", return_value=True), patch("os.statvfs", return_value=SimpleNamespace(f_flag=0)), \
                patch("shutil.disk_usage", return_value=SimpleNamespace(free=2**31)), \
                patch("subprocess.check_output", side_effect=lambda cmd, **kwargs: "tmpfs" if cmd[-1]=="/dev/shm" else "ext4"):
            self.assertEqual(run_tests.storage_root(False), ("/dev/shm", "tmpfs"))
            self.assertEqual(run_tests.storage_root(True), ("/tmp", "磁盘"))

    def test_manifest_owns_route_billing_relay_and_shared_packages(self):
        cases = {
            "internal/relaygauge/codex_routes_store.go": "route",
            "internal/relaygauge/official_price_store.go": "billing",
            "internal/relaygauge/relay_sync_test.go": "relay",
            "internal/relaygauge/http.go": "relaygauge_core",
            "internal/openai/client.go": "openai",
            "internal/responses/proxy.go": "responses",
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                domain = test_manifest.classify_go_path(path)
                self.assertIsNotNone(domain)
                self.assertEqual(domain["name"], expected)

    def test_every_specialty_domain_has_one_name_and_a_regex(self):
        names = [domain["name"] for domain in test_manifest.TEST_DOMAINS]
        self.assertEqual(len(names), len(set(names)))
        for domain in test_manifest.TEST_DOMAINS:
            if domain["kind"] == "relaygauge" and domain["name"] != "relaygauge_core":
                self.assertTrue(domain["regex"])

    def test_unexpected_skips_fail_closed_but_declared_optional_skips_are_allowed(self):
        tests = {
            "relaygauge/internal/relaygauge/TestFetchOfficialPricesLive": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestUnexpectedSkip": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestPass": {"status": "pass"},
        }
        self.assertEqual(run_tests.unexpected_skips(tests),
                         ["relaygauge/internal/relaygauge/TestUnexpectedSkip"])

    def test_optional_skips_have_a_report_category(self):
        self.assertTrue(test_manifest.OPTIONAL_TESTS)
        self.assertTrue(set(test_manifest.OPTIONAL_TESTS.values()) <= set(SKIP_EXAMPLES.values()))
        for name, category in SKIP_EXAMPLES.items():
            with self.subTest(name=name):
                self.assertEqual(test_manifest.OPTIONAL_TESTS.get(name), category)

    def test_framework_paths_select_only_targeted_self_tests(self):
        for path in test_manifest.FULL_RUNNER_PATHS:
            with self.subTest(path=path):
                selected = self.select(path)
                self.assertTrue(selected["framework_tests"])
                self.assertFalse(selected["full"] or selected["go"] or selected["node"] or selected["accept"])
                self.assertFalse(selected["needs_mysql"])
                expected = {name for name, deps in test_manifest.RESOURCE_SUITES.items() if path in deps}
                if path in {"scripts/runner_docs.py", "scripts/test_manifest.py"}:
                    expected.add("scripts/test_feature_map.py")
                if path in {"scripts/runner_evidence.py", "scripts/run_tests.py", "scripts/test_manifest.py"}:
                    expected.add("scripts/test_task_pr.py")
                if path in {"scripts/runner_docs.py", "scripts/runner_evidence.py", "scripts/run_tests.py",
                            "scripts/test_manifest.py"}:
                    expected.add("scripts/test_task_ci.py")
                expected.update(suite for suite in ("scripts/test_ci_delivery.py", "scripts/test_ci_timing.py",
                                                     "scripts/test_main_release_gate.py")
                                if path in test_manifest.PYTHON_SUITES[suite])
                self.assertEqual(set(selected["python_tests"]), expected)


class CoverageResult(unittest.TextTestResult):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.started = []
        self.passed = []

    def startTest(self, test):
        self.started.append(test_manifest.self_test_id(test))
        super().startTest(test)

    def addSuccess(self, test):
        self.passed.append(test_manifest.self_test_id(test))
        super().addSuccess(test)


def run_batch(cases):
    runner = unittest.TextTestRunner(verbosity=2, resultclass=CoverageResult)
    with redirect_stdout(sys.stderr):
        result = unittest.main(argv=[__file__, *cases], testRunner=runner, exit=False).result
    if result.skipped:
        print("编排器自测不允许跳过", file=sys.stderr)
    return dict(started=result.started, passed=result.passed), result.wasSuccessful() and not result.skipped


def parallel_results(cases, workers):
    """入口尚未启动线程，fork 复用已加载的模块，同时隔离全局 mock 和信号。"""
    from concurrent.futures import ProcessPoolExecutor
    from multiprocessing import get_context
    from ci_delivery import framework_cost

    merged = dict(started=[], passed=[])
    passed = True
    with ProcessPoolExecutor(max_workers=workers, mp_context=get_context("fork")) as pool:
        # 优先安排反复启动命令行的用例。逐项领取，避免慢用例集中在同一批。
        ordered = sorted(cases, key=framework_cost, reverse=True)
        futures = {case: pool.submit(run_batch, [case]) for case in ordered}
        # 定向报告必须与选测顺序一致。只合并实际回传的记录。
        for case in cases:
            result, success = futures[case].result()
            passed &= success
            for key in merged:
                merged[key].extend(result[key])
    return merged, passed


def run_selected(cases, *, ci):
    limit = 2 if ci else 4
    if not ci and cases[:1] == ["--local-workers"]:
        limit = int(cases[1])
        if not 1 <= limit <= 4:
            sys.exit("本机并发上限无效")
        cases = cases[2:]
    # 直接传类名、unittest 选项或重复筛选时，保留原有命令行语义。
    if not ci and cases and (len(set(cases)) != len(cases) or
                            any(len(case.split(".")) != 2 or case.startswith("-") for case in cases)):
        return run_batch(cases)
    expected = None
    if not cases:
        expected = test_manifest.self_test_cases()
        cases = [name.split(".", 1)[1] for name in expected]
    if len(set(cases)) != len(cases):
        sys.exit("编排器自测收到重复用例")
    # CI 与其他专项同机执行。本机自测独占这一阶段，按可用 CPU 限流。
    workers = min(limit, len(os.sched_getaffinity(0)), len(cases))
    result, passed = parallel_results(cases, workers) if workers > 1 else run_batch(cases)
    if passed and expected is not None and (result["started"] != expected or result["passed"] != expected):
        sys.exit("编排器自测实际结果与完整清单不符")
    return result, passed


if __name__ == "__main__":
    ci = sys.argv[1:2] == ["--ci-results"]
    result, passed = run_selected(sys.argv[2:] if ci else sys.argv[1:], ci=ci)
    if ci:
        json.dump(result, sys.stdout)
    elif passed:
        json.dump([name.rsplit(".", 1)[-1] for name in result["passed"]], sys.stdout)
    sys.exit(0 if passed else 1)
