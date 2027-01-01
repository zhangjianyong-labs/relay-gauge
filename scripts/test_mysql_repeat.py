"""从统一入口验证隔离诊断，不启动真实数据库。"""

import json
from pathlib import Path
import subprocess
import sys
import time

from test_manifest import OPTIONAL_TESTS


def synthetic_storage(scripts):
    with (scripts / 'exec_test_mysql.py').open('a') as stream:
        stream.write('\nimport tempfile\ndef storage_candidates():\n    yield tempfile.gettempdir()\n')


class RepeatScenarios:
    def repeat_tools(self, *scenarios):
        self.mysql_tools()
        (self.repo / 'internal/relaygauge').mkdir(parents=True)
        self.python_tool('go', '''
args = sys.argv[1:]
if args == ['version']:
    print('go version go1.25.7 linux/amd64')
elif args[:3] == ['test', '-c', '-o'] and args[4:] == ['./internal/relaygauge']:
    from pathlib import Path
    Path(__file__).with_name('compiled').touch(exist_ok=False)
    if Path(__file__).with_name('slow_build').exists():
        import subprocess
        child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(4)'])
        Path(__file__).with_name('compiler').write_text(str(child.pid))
        child.wait()
    Path(args[3]).symlink_to(Path(__file__).with_name('binary'))
elif args[:2] == ['tool', 'test2json']:
    os.execv(args[5], args[5:])
else:
    sys.exit(1)
''')
        self.env['FIXTURE'] = str(self.tools)
        (self.tools / 'scenarios').write_text(json.dumps(scenarios))
        self.python_tool('mysqld', '''
if '--version' in sys.argv:
    print('mysqld  Ver 8.4.0')
    sys.exit()
if '--initialize-insecure' in sys.argv:
    sys.exit()
from pathlib import Path
root = Path(os.environ['FIXTURE'])
root.joinpath('instance').write_text(os.environ['TMPDIR'])
if (root/'slow_start').exists():
    import time
    time.sleep(6)
import socket
server = socket.socket(socket.AF_UNIX)
# 启动器看到套接字路径就会核对对端。先监听，避免在 bind 和 listen 之间连接。
path = Path(os.environ['PELICAN_TEST_MYSQL_SOCKET'])
staging = path.with_name('tmp')
server.bind(str(staging))
server.listen()
staging.rename(path)
while True:
    server.accept()[0].close()
''')
        self.python_tool('mysql', '''
if '--version' in sys.argv:
    print('mysql  Ver 8.4.0')
    sys.exit()
import socket
from pathlib import Path
root = Path(os.environ['FIXTURE'])
query = sys.stdin.read()
if '@@hostname' in query:
    if (root/'offline').exists():
        print('private-marker', file=sys.stderr)
        sys.exit(1)
    print(socket.gethostname(), os.environ['PELICAN_TEST_MYSQL_SOCKET'], 'fixture',
          'relaygauge_test_admin@localhost', os.environ['TMPDIR']+'/data', 1, sep='\\t')
elif 'SHOW DATABASES' in query:
    print('mysql')
    if (root/'database').exists():
        print('pelican_test_0000000000000000')
elif 'mysql.user' in query:
    print('admin')
    if (root/'late').exists():
        (root/'account').touch()
        (root/'late').unlink()
        sys.exit()
    if (root/'account').exists():
        print('fixture')
''')
        self.python_tool('binary', '''
name = 'TestFixtureMySQL'
pattern = '^' + name + '$'
if sys.argv[1] == '-test.list':
    if sys.argv[2] == pattern:
        print(name)
    sys.exit()
import json
from pathlib import Path
root = Path(os.environ['FIXTURE'])
assert sys.argv[sys.argv.index('-test.run') + 1] == pattern
assert os.environ['RELAYGAUGE_TEST_TIMINGS'] == '1'
assert os.environ['TMPDIR'] == root.joinpath('instance').read_text()
events = root / 'runs'
with events.open('a') as stream:
    print(os.getpid(), file=stream)
scenario = json.loads((root/'scenarios').read_text())[len(events.read_text().splitlines()) - 1]
def emit(action, test=name, output=''):
    print(json.dumps(dict(Package='relaygauge/internal/relaygauge', Action=action, Test=test, Output=output)), flush=True)
if scenario == 'empty':
    emit('pass', '')
    sys.exit()
emit('run')
emit('output', output='private-marker')
if scenario == 'stall':
    import time
    (root/'stalled').touch()
    time.sleep(4)
if scenario == 'skip':
    emit('skip')
    emit('pass', '')
    sys.exit()
emit('run', name+'/child')
if scenario in ('assertions', 'child_failure'):
    emit('output', name+'/child', '    fixture_test.go:3: private-marker')
child_status = 'skip' if scenario in ('child_skip', 'mixed') else 'pass'
emit('fail' if scenario == 'child_failure' else child_status, name+'/child')
if scenario in ('mixed', 'child_failure'):
    scenario = 'fail'
for phase in ('create_database', 'drop_database', 'drop_user'):
    if scenario != phase:
        emit('output', output='test_phase '+phase+' 2500')
if scenario in ('database', 'account', 'offline'):
    (root/scenario).touch()
    scenario = 'fail'
if scenario == 'late':
    (root/'late').touch()
if scenario in ('assertions', 'unknown'):
    emit('output', output='    private_marker_test.go:2: private-marker')
    emit('output', output='    /private-marker/fixture_test.go:3: private-marker')
    emit('output', output='    fixture_test.go:1: private-marker')
    emit('output', output='fixture_test.go:3')
    emit('output', output='        fixture_test.go:3: private-marker')
    if scenario == 'assertions':
        emit('output', output='    fixture_test.go:2: private-marker')
        emit('output', output='    fixture_test.go:3: private-marker')
    scenario = 'fail'
if scenario == 'helper':
    emit('output', output='    fixture_test.go:4: private-marker')
    scenario = 'fail'
if scenario == 'mismatch':
    emit('output', output='fixture_test.go:99: server mismatch: private-marker')
    scenario = 'fail'
if scenario == 'waiting':
    emit('output', output='fixture_test.go:40: waiting for traffic connections to close: context deadline exceeded')
    scenario = 'fail'
if scenario == 'crash':
    emit('fail')
    emit('fail', '')
    sys.exit(1)
if scenario == 'late_stall':
    import time
    emit('pass')
    time.sleep(4)
if scenario == 'detached':
    import subprocess
    orphan = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(6)'], start_new_session=True,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    (root/'detached').write_text(str(orphan.pid))
if scenario not in ('pass', 'fail'):
    scenario = 'pass'
emit(scenario)
emit('output', '', scenario.upper())
emit(scenario, '')
sys.exit(int(scenario == 'fail'))
''')
        self.commit()

    def python_tool(self, name, body):
        # 探测版本、列举用例和模拟初始化都在短时限内，按需加载标准库。
        path = self.tools / name
        path.write_text(f'#!{sys.executable} -IS\nimport os, sys\n' + body)
        path.chmod(0o700)

    def test_mysql_repeat_keeps_separate_process_and_cleanup_evidence(self):
        self.repeat_tools('pass', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2')
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['worktree'], 'clean')
        self.assertEqual(report['cleanup'], 'pass')
        self.assertEqual(report['coordination']['status'], 'acquired')
        self.assertFalse(report['coordination']['heavy'])
        self.assertEqual(report['coordination']['experiments'], [])
        self.assertFalse(report['formal'])
        self.assertFalse(report['evidence']['valid'])
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertEqual(len(set((self.tools / 'runs').read_text().splitlines())), 2)
        batch = report['diagnostic']
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'skipped', 'not_run')],
                         [2, 2, 2, 0, 0, 0])
        self.assertEqual([entry['number'] for entry in batch['rounds']], [1, 2])
        for entry in batch['rounds']:
            self.assertEqual(entry['status'], 'pass')
            self.assertEqual(entry['inventory'], {'identity': True, 'databases': True, 'accounts': True})
            self.assertEqual(entry['phase_counts'], {'create_database': 1, 'drop_database': 1, 'drop_user': 1})
            self.assertGreaterEqual(entry['seconds'], 0)
            self.assertLessEqual(entry['started_at'], entry['finished_at'])
        self.verify(report, 'HEAD', code=1)
        promoted = dict(report, formal=True, evidence={'valid': True, 'reasons': []})
        self.assertIn('不是正式验收', self.verify(promoted, 'HEAD', code=1))

    def test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence(self):
        self.repeat_tools()
        for scenario, reason in [('empty', 'not_executed'), ('skip', 'skipped'), ('child_skip', 'skipped'),
                                 ('create_database', 'database_evidence'), ('drop_user', 'database_evidence'),
                                 ('drop_database', 'database_evidence'), ('crash', 'process_error'),
                                 ('database', 'inventory_mismatch'), ('account', 'inventory_mismatch')]:
            with self.subTest(scenario=scenario):
                for marker in ('compiled', 'database', 'account', 'runs'):
                    (self.tools / marker).unlink(missing_ok=True)
                (self.tools / 'scenarios').write_text(json.dumps([scenario, 'pass']))
                result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
                self.assertEqual(result.returncode, 1)
                batch = report['diagnostic']
                self.assertEqual(batch['stop_reason'], reason)
                self.assertEqual(len(batch['rounds']), 1)
                self.assertEqual(batch['rounds'][0]['failure'], reason)
                self.assertEqual(batch['passed'], 0)
                self.assertEqual(batch['skipped'], int(reason == 'skipped'))
                self.assertEqual(batch['not_run'], 2 if scenario == 'empty' else 1)
                if scenario == 'empty':
                    self.assertIsNone(batch['failure_rate'])
                if scenario in ('database', 'account'):
                    self.assertFalse(batch['rounds'][0]['inventory'][scenario+'s'])
                    self.assertNotEqual(report['mysql_inventory'], 'pass')
                self.assertFalse(Path((self.tools / 'instance').read_text()).exists())

    def test_mysql_repeat_failure_with_skip_counts_failure_and_stops(self):
        self.repeat_tools('mixed', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'failure_with_skip')
        self.assertEqual([batch[key] for key in ('failed', 'skipped', 'first_failure', 'failure_rate', 'not_run')],
                         [1, 0, 1, 1, 1])
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_early_stop_excludes_unattempted_rounds(self):
        self.repeat_tools('pass', 'fail', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '3')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'test_failure')
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'not_run')],
                         [2, 2, 1, 1, 1])
        self.assertEqual(batch['failure_rate'], 0.5)
        self.assertEqual(batch['first_failure'], 2)
        self.assertEqual(batch['longest_failure_streak'], 1)
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_detached_descendant_stops_statistics(self):
        self.repeat_tools('detached', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2', '--statistics')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'process_error')
        self.assertEqual((batch['completed'], batch['failed'], batch['not_run']), (1, 1, 1))
        self.assertEqual(batch['rounds'][0]['process_cleanup'], 'pass')
        self.assertFalse(Path('/proc', (self.tools / 'detached').read_text()).exists())
        self.assertEqual(report['cleanup'], 'pass')
        self.assertTrue(batch['instance_removed'])

    def test_mysql_repeat_timeout_keeps_observed_terminal_and_timings(self):
        self.repeat_tools('late_stall', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2', '--timeout', '1')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'round_timeout')
        self.assertEqual((batch['completed'], batch['failed'], batch['not_run']), (1, 1, 1))
        entry, = batch['rounds']
        self.assertEqual((entry['test_status'], entry['status']), ('pass', 'fail'))
        self.assertLess(entry['go_exit'], 0)
        self.assertEqual(entry['phase_counts'], {'create_database': 1, 'drop_database': 1, 'drop_user': 1})
        self.assertEqual(entry['phases'], {'create_database': 0.0025, 'drop_database': 0.0025, 'drop_user': 0.0025})
        self.assertEqual((entry['process_cleanup'], report['cleanup'], batch['instance_removed']), ('pass', 'pass', True))

    def test_mysql_repeat_deadlines_stop_and_reap(self):
        self.repeat_tools('pass', 'stall', 'pass')
        for option, seconds, reason in [('--timeout', '1', 'round_timeout'), ('--batch-timeout', '3', 'batch_timeout')]:
            with self.subTest(reason=reason):
                for marker in ('compiled', 'runs'):
                    (self.tools / marker).unlink(missing_ok=True)
                result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '3',
                                               option, seconds)
                self.assertEqual(result.returncode, 1)
                self.check_stopped(report, reason)

    def check_stopped(self, report, reason):
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], reason)
        self.assertEqual([entry['status'] for entry in batch['rounds']], ['pass', 'fail'])
        self.assertEqual(batch['rounds'][-1]['failure'], reason)
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'not_run')],
                         [2, 1, 1, 1, 1])
        self.assertEqual(report['cleanup'], 'pass')
        self.assertTrue(batch['instance_removed'])
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        for pid in (self.tools / 'runs').read_text().splitlines():
            self.assertFalse(Path('/proc', pid).exists())

    def test_mysql_repeat_interrupt_keeps_completed_samples(self):
        self.repeat_tools('pass', 'stall', 'pass')
        # stalled 只证明替身发出了事件。在临时副本里等编排器也记录了第二轮启动。
        with (self.repo / 'scripts/mysql_repeat.py').open('a') as stream:
            stream.write('''
_observe = observe
def observe(events, event):
    _observe(events, event)
    if event['Action'] == 'output' and events['go_started'] == [evidence.GO_PREFIX + 'TestFixtureMySQL']:
        root = Path(os.environ['FIXTURE'])
        if len((root / 'runs').read_text().splitlines()) == 2:
            (root / 'observed').touch()
''')
        stalled = self.tools / 'stalled'
        observed = self.tools / 'observed'
        path = self.tools / 'report.json'
        command = ['./scripts/test.sh', 'mysql-repeat', 'TestFixtureMySQL', '--count', '3', '--report', path]
        with subprocess.Popen(command, cwd=self.repo, env=dict(self.env, TMPDIR=str(self.tools)),
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as runner:
            deadline = time.monotonic() + 10
            try:
                while not (stalled.exists() and observed.exists()):
                    if runner.poll() is not None:
                        self.fail(f'第二轮就绪前编排器退出，退出码 {runner.returncode}')
                    if time.monotonic() >= deadline:
                        missing = '替身未进入等待' if not stalled.exists() else '编排器未记录启动'
                        self.fail(f'等待第二轮就绪超时，{missing}')
                    time.sleep(0.02)
                self.assertIsNone(runner.poll(), '第二轮就绪后编排器已提前退出')
                runs = (self.tools / 'runs').read_text().splitlines()
                self.assertEqual(len(runs), 2, '已错过第二轮的中断时机')
                self.assertTrue(Path('/proc', runs[-1]).exists(), '第二轮替身已提前退出')
            finally:
                if runner.poll() is None:
                    runner.terminate()
                try:
                    code = runner.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    runner.kill()
                    runner.wait()
                    raise self.failureException('中断后等待编排器退出超时') from None
            self.assertEqual(code, 130, '第二轮中断后退出码异常')
        report = json.loads(path.read_text())
        self.assertEqual(report['status'], 'interrupted')
        self.check_stopped(report, 'interrupted')

    def test_mysql_repeat_startup_counts_against_batch_budget(self):
        self.repeat_tools('pass')
        (self.tools / 'slow_start').touch()
        # 编译、列名与初始化都占用整批时限。并发 CI 下须确实到达模拟启动阻塞点。
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '2')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertEqual(report['diagnostic']['not_run'], 1)
        self.assertFalse((self.tools / 'runs').exists())
        self.assertTrue((self.tools / 'instance').is_file())
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertTrue(report['diagnostic']['instance_removed'])
        self.assertEqual(report['cleanup'], 'pass')
        startup, = [stage for stage in report['stages'] if stage['name'] == 'mysql_startup']
        self.assertLess(startup['duration_seconds'], 4)

    def test_mysql_repeat_batch_deadline_during_guard_handoff(self):
        self.repeat_tools('pass')
        guard = self.repo / 'scripts/exec_test_mysql.py'
        guard.write_text(guard.read_text().replace('            os.write(1, f"{server.pid}', '''
            if '--initialize-insecure' not in sys.argv:
                Path(os.environ['FIXTURE'], 'handoff').write_text(str(server.pid))
                time.sleep(2.3)
            os.write(1, f"{server.pid}'''))
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '2')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertFalse(Path('/proc', (self.tools / 'handoff').read_text()).exists())
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertTrue(report['diagnostic']['instance_removed'])
        self.assertEqual(report['cleanup'], 'pass')
        self.assertFalse((self.tools / 'runs').exists())

    def test_mysql_repeat_build_timeout_reaps_compiler_before_startup(self):
        self.repeat_tools('pass')
        (self.tools / 'slow_build').touch()
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '1')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertEqual(report['cleanup'], 'not_started')
        pid = (self.tools / 'compiler').read_text()
        self.assertFalse(Path('/proc', pid).exists())

    def test_mysql_repeat_stops_on_lost_identity_without_raw_output(self):
        self.repeat_tools('offline', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['diagnostic']['stop_reason'], 'inventory_error')
        self.assertEqual(report['diagnostic']['not_run'], 1)
        self.assertNotEqual(report['cleanup'], 'pass')
        self.assertTrue(report['diagnostic']['instance_removed'])

    def test_mysql_repeat_redacts_traffic_checks(self):
        self.repeat_tools('waiting', 'mismatch')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual([entry['summary'] for entry in report['diagnostic']['rounds']],
                         ['等待流量连接退出超时', '服务端流量精确对账不符'])

    def test_mysql_repeat_late_cleanup_failure_invalidates_last_pass(self):
        self.repeat_tools('late')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['status'], 'fail')
        self.assertNotEqual(report['cleanup'], 'pass')
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'cleanup_error')
        self.assertEqual(batch['passed'], 1)
        self.assertEqual(batch['timeout'], 300)
        self.assertEqual(batch['batch_timeout'], 3600)
        self.assertTrue(batch['instance_removed'])

    def test_mysql_repeat_reports_only_verified_failure_sites(self):
        self.repeat_tools('assertions', 'unknown', 'child_failure', 'helper', 'pass')
        (self.repo / 'internal/relaygauge/fixture_test.go').write_text(
            't.Log("private-marker")\nt.Errorf("private-marker")\nt.Fatal("private-marker")\ncheckFixture(t)\n')
        self.commit()
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '5', '--statistics')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['first_failure'], 1)
        self.assertEqual([entry.get('assertion_site') for entry in batch['rounds']],
                         ['fixture_test.go:2', None, 'fixture_test.go:3', 'fixture_test.go:4', None])
        self.assertEqual(result.stdout.count('fixture_test.go:2'), 1)
        self.assertEqual(result.stdout.count('fixture_test.go:3'), 1)
        for forbidden in ('private-marker', 'private_marker', 'fixture_test.go:1'):
            self.assertNotIn(forbidden, result.stdout + json.dumps(report))

    def test_mysql_repeat_statistics_never_overwrites_failure(self):
        self.repeat_tools('fail', 'fail', 'pass', 'fail', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '5', '--statistics')
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['status'], 'fail')
        batch = report['diagnostic']
        self.assertEqual([entry['status'] for entry in batch['rounds']], ['fail', 'fail', 'pass', 'fail', 'pass'])
        self.assertEqual(batch['stop_reason'], 'completed')
        self.assertEqual(batch['failure_rate'], 0.6)
        self.assertEqual(batch['first_failure'], 1)
        self.assertEqual(batch['longest_failure_streak'], 2)
        self.assertEqual(batch['passed'], 2)
        self.assertEqual(batch['failed'], 3)
        self.assertLessEqual(batch['median_seconds'], batch['max_seconds'])
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_rejects_missing_test_before_database(self):
        self.repeat_tools()
        result, report = self.reported('mysql-repeat', 'TestMissing', '--count', '3')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report['diagnostic']['stop_reason'], 'test_not_found')
        self.assertEqual(report['diagnostic']['not_run'], 3)
        self.assertEqual(report['cleanup'], 'not_started')
        self.assertFalse((self.repo / '.git/started').exists())

    def test_local_upgrade_client_checked_before_database_only_when_selected(self):
        self.mysql_tools()
        package = self.repo / 'internal/relaygauge'
        package.mkdir(parents=True)
        case = package / 'deploy_local_upgrade_mysql_test.go'
        (self.repo / 'deploy').mkdir()
        (self.repo / 'deploy/deploy-local.sh').write_text(
            'mysql --defaults-file="$migration_cnf" --no-login-paths --batch\n')
        self.commit()
        case.write_text('package relaygauge\nfunc TestDeployLocalUpgradeMySQL(t *testing.T) {}\n')
        self.tool('mysql', """test "$MYSQL_TEST_LOGIN_FILE" = /dev/null/.mylogin.cnf || exit 9
case "$*" in
  '--no-defaults --version') echo 'mysql  Ver 8.4.0 private-marker';;
  '--defaults-file=/dev/null --no-login-paths --batch --skip-column-names --silent --version')
    echo "private-marker $*" >&2; exit 2;;
  *) echo unsafe >.git/started; exit 1;;
esac""")
        for command in (('mysql-repeat', 'TestDeployLocalUpgradeMySQL'), ('affected',)):
            for flags in (('--preflight',), ()):
                with self.subTest(command=command, flags=flags):
                    result, report = self.reported(*command, *flags)
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    self.assertEqual(report['cleanup'], 'not_started')
                    probe = report['preflight']['mysql_upgrade']
                    self.assertEqual(probe['status'], 'fail')
                    self.assertEqual((probe['version'], probe['path'], probe['exit_code']),
                                     ('8.4.0', 'direct', 2))
                    self.assertIn('client_incompatible', result.stdout)
                    self.assertNotIn('private-marker', result.stdout + json.dumps(report))
                    self.assertNotIn('--defaults-file=', result.stdout + json.dumps(report))
        case.write_text('package relaygauge\nfunc TestAnotherMySQL(t *testing.T) {}\n')
        for command in (('mysql-repeat', 'TestAnotherMySQL'), ('affected',), ('billing',)):
            result, report = self.reported(*command, '--preflight')
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertNotIn('mysql_upgrade', report['preflight'])
        self.assertFalse((self.repo / '.git/started').exists())

    def test_local_upgrade_distinguishes_fixture_and_direct_client(self):
        self.mysql_tools()
        case = self.repo / 'internal/relaygauge/deploy_local_upgrade_mysql_test.go'
        case.parent.mkdir(parents=True)
        script = self.repo / 'deploy/deploy-local.sh'
        script.parent.mkdir()
        script.write_text('mysql --defaults-file="$migration_cnf" --no-login-paths --batch\n')
        self.tool('mysql', """test "$MYSQL_TEST_LOGIN_FILE" = /dev/null/.mylogin.cnf || exit 9
case "$*" in
  '--no-defaults --version'|'--defaults-file=/dev/null --batch --skip-column-names --silent --version')
    echo 'mysql  Ver 8.0.46';;
  *) exit 2;;
esac""")
        for adapter, direct, expected in ((True, False, 'test_adapter'), (False, False, 'fail'), (False, True, 'direct')):
            with self.subTest(expected=expected):
                case.write_text('func TestDeployLocalUpgradeMySQL(t *testing.T) {}\n' +
                                ('env = append(env, "FIXTURE_MYSQL="+client.Path)\n' if adapter else ''))
                if direct:
                    script.write_text('mysql_cmd=(env -i HOME=/dev/null MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf "$client")\n')
                result, report = self.reported('mysql-repeat', 'TestDeployLocalUpgradeMySQL', '--preflight')
                probe = report['preflight']['mysql_upgrade']
                self.assertEqual(result.returncode == 0, expected != 'fail', result.stdout)
                self.assertEqual(probe['version'], '8.0.46')
                if expected != 'fail':
                    self.assertEqual(probe['path'], expected)
                    self.assertIn(expected, result.stdout)
        self.tool('mysql', 'echo private-marker; exit 17')
        result, report = self.reported('mysql-repeat', 'TestDeployLocalUpgradeMySQL', '--preflight')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        probe = report['preflight']['mysql_upgrade']
        self.assertEqual((probe['version'], probe['exit_code']), ('unknown', 17))

    def test_mysql_repeat_keeps_only_safe_upgrade_fields(self):
        self.repeat_tools('fail')
        deploy = self.repo / 'deploy'
        deploy.mkdir()
        (deploy / 'deploy-local.sh').write_text('mysql --defaults-file="$migration_cnf" --no-login-paths --batch\n')
        (self.repo / 'internal/relaygauge/deploy_local_upgrade_mysql_test.go').write_text(
            'func TestDeployLocalUpgradeMySQL(t *testing.T) {}\n')
        binary = self.tools / 'binary'
        binary.write_text(binary.read_text().replace('TestFixtureMySQL', 'TestDeployLocalUpgradeMySQL').replace(
            "emit('run', name+'/child')", """emit('run', name+'/child')
emit('output', name+'/child', '    deploy_local_upgrade_mysql_test.go:59: mysql_upgrade phase=private-marker version=8.4.0 reason=unknown exit_code=1')
emit('output', name+'/child', '    deploy_local_upgrade_mysql_test.go:60: mysql_upgrade phase=ddl version=8.4.0 reason=ddl_failed exit_code=1 private-marker')
emit('output', name+'/child', '    deploy_local_upgrade_mysql_test.go:61: mysql_upgrade phase=grants version=8.4.0 reason=insufficient_grants exit_code=1')"""))
        result, report = self.reported('mysql-repeat', 'TestDeployLocalUpgradeMySQL')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertIn('phase=grants version=8.4.0 reason=insufficient_grants exit_code=1', result.stdout)
        entry = report['diagnostic']['rounds'][0]
        self.assertEqual(entry['mysql_upgrade_failure'], dict(phase='grants', version='8.4.0',
                                                                reason='insufficient_grants', exit_code=1))

    def test_upgrade_direct_client_limits_editor_to_login_fixture(self):
        self.mysql_tools()
        package = self.repo / 'internal/relaygauge'
        package.mkdir(parents=True)
        (package / 'deploy_local_upgrade_mysql_test.go').write_text(
            'func TestDeployLocalUpgradeMySQL(t *testing.T) { exec.Command("mysql_config_editor", "set") }\n')
        (package / 'deploy_local_grants_mysql_test.go').write_text(
            'func TestDeployLocalUpgradeGrantsMySQL(t *testing.T) {}\n')
        (self.repo / 'deploy').mkdir()
        (self.repo / 'deploy/deploy-local.sh').write_text(
            'mysql_cmd=(env -i HOME=/dev/null MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf "$client")\n')
        self.tool('mysql', """case "$*" in
  '--no-defaults --version'|'--no-defaults --no-login-paths --version'|'--defaults-file=/dev/null --no-login-paths --batch --skip-column-names --silent --version')
    echo 'mysql  Ver 8.4.0';;
  *) echo unsafe >.git/started; exit 1;;
esac""")
        grants = ('mysql-repeat', 'TestDeployLocalUpgradeGrantsMySQL', '--preflight')
        login = ('mysql-repeat', 'TestDeployLocalUpgradeMySQL', '--preflight')
        result, report = self.reported(*grants)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report['preflight']['mysql_upgrade']['path'], 'direct')
        result, report = self.reported(*login)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('mysql_config_editor', result.stdout)
        for body, code in (('test "$*" = --version || exit 17', 17), ('exit 0', 0)):
            with self.subTest(code=code):
                self.tool('mysql_config_editor', 'echo "private-marker $* $HOME" >&2; ' + body)
                result, report = self.reported(*login)
                self.assertNotEqual(result.returncode, 0)
                probe = report['preflight']['mysql_config_editor']
                self.assertEqual(probe['exit_code'], code)
                self.assertEqual(probe['cleanup'], 'pass')
                self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.python_tool('mysql_config_editor', """
from pathlib import Path
home = Path(os.environ['HOME'])
target = Path(os.environ['MYSQL_TEST_LOGIN_FILE'])
assert home.is_dir() and target == home / '.mylogin.cnf' and not target.exists()
assert sys.argv[1:3] == ['set', '--login-path=client'] and sys.argv[3].startswith('--user=')
Path(__file__).with_name('editor-home').write_text(str(home))
target.write_text('private-marker')
print('private-marker', file=sys.stderr)
""")
        result, report = self.reported(*login)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertFalse(Path((self.tools / 'editor-home').read_text()).exists())
        self.tool('mysql', 'echo "mysql  Ver 8.2.0"')
        result, report = self.reported(*grants)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report['preflight']['mysql_upgrade']['reason'], 'client_incompatible')
        self.assertFalse((self.repo / '.git/started').exists())

    def test_mysql_repeat_preflight_limits_scope_and_arguments(self):
        self.mysql_tools()
        command = ('mysql-repeat', 'TestFixtureMySQL')
        for flags in ((), ('--count', '1000', '--timeout', '3600', '--batch-timeout', '21600', '--statistics')):
            result, report = self.reported(*command, '--preflight', *flags)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(report['status'], 'preflight_only')
            self.assertEqual(set(report['preflight']), {'python', 'git', 'go', 'mysql', 'mysqld',
                                                        'mysql_storage', 'mysql_identity'})
            self.assertEqual(report['diagnostic']['test'], command[1])
            self.assertFalse(report['evidence']['valid'])
        for name in ('Test.*', 'TestFoo/sub', 'other/TestFoo', 'BenchmarkFoo', 'TestLocalWorkspaceMySQL',
                     *OPTIONAL_TESTS):
            self.assertEqual(self.command('mysql-repeat', name, '--preflight').returncode, 2)
        for flags in (('--count', '0'), ('--count', '1001'), ('--timeout', '0'), ('--timeout', '3601'),
                      ('--batch-timeout', '21601'), ('--batch-timeout', '-1'), ('--formal',),
                      ('--wait-seconds', '86401'), ('--parallel-verification',),
                      ('--parallel', '2'), ('-test.run=TestOther',), ('TestOther',)):
            self.assertEqual(self.command(*command, *flags).returncode, 2)
        self.assertFalse((self.repo / '.git/started').exists())
