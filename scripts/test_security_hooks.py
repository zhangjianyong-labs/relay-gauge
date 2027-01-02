"""Exercise the hook doctor only in disposable Git repositories."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
DOCTOR = 'scripts/security_hooks.py'
PREFLIGHT = 'scripts/commit_preflight.py'


class HookFixture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.home = Path(temporary.name).resolve()
        self.repo = self.home / 'test repo'
        self.repo.mkdir()
        self.env = dict(HOME=str(self.home), GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
                        PATH=os.environ['PATH'] + os.pathsep + str(Path.home() / '.local/bin'))
        for name in ('.gitleaks.toml', '.githooks/pre-commit', '.githooks/commit-msg', '.githooks/pre-push',
                     'scripts/install-security-hooks.sh', 'scripts/check-sensitive.sh',
                     'scripts/check_sensitive.py', 'scripts/reviewed-lines.json', DOCTOR, PREFLIGHT):
            (self.repo / name).parent.mkdir(exist_ok=True)
            shutil.copy2(ROOT / name, self.repo / name)
        self.git('init', '-q', '-b', 'main')
        # 临时仓库提交后，后台维护可能在两次只读快照之间移除自己的锁。
        self.git('config', '--local', 'maintenance.auto', 'false')
        self.git('config', 'user.name', 'Fixture')
        self.git('config', 'user.email', 'fixture@example.com')
        self.metadata = self.repo / '.git'
        self.key = f'includeIf.gitdir:{self.metadata}.path'
        self.settings = self.metadata / 'relaygauge-security.config'

    def snapshot(self):
        return {path: (path.stat().st_mtime_ns, path.stat().st_mode, path.read_bytes())
                for path in self.home.rglob('*') if path.is_file()}

    def install(self, *args):
        self.assertIsNotNone(shutil.which('gitleaks', path=self.env['PATH']))
        subprocess.run(['./scripts/install-security-hooks.sh', *args], cwd=self.repo, env=self.env,
                       check=True, capture_output=True, timeout=30)

    def git(self, *args):
        subprocess.run(['git', *args], cwd=self.repo, env=self.env, check=True, capture_output=True,
                       umask=0o077)

    def diagnose(self, *expected, status=1):
        self.check_command(DOCTOR, expected, status)

    def preflight(self, *expected, status=1, command=PREFLIGHT):
        before = self.snapshot()
        self.check_command(command, (*expected, '预检通过' if not status else '暂停提交'), status)
        self.assertTrue(before == self.snapshot(), 'preflight changed files')

    def check_command(self, command, expected, status):
        result = subprocess.run([sys.executable, '-I', command], cwd=self.repo, env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
        if str(self.home) in result.stdout or 'marker.invalid' in result.stdout:
            self.fail('diagnostic exposed a private value')
        self.assertEqual(result.returncode, status, result.stdout)
        for value in expected:
            self.assertIn(value, result.stdout)


class HookTests(HookFixture):
    def test_preflight_requires_the_original_hook_startup_environment(self):
        self.install()
        tools = self.home / 'tools'
        tools.mkdir()
        local = self.home / '.local/bin'
        local.mkdir(parents=True)
        for name in ('git', 'dirname', 'python3', 'gitleaks'):
            (tools / name).symlink_to(shutil.which(name, path=self.env['PATH']))
        (local / 'bash').symlink_to(shutil.which('bash'))
        self.env['PATH'] = str(tools)
        for missing in ('bash', 'python3', 'HOME'):
            with self.subTest(missing=missing):
                if missing == 'python3':
                    (tools / 'bash').symlink_to(shutil.which('bash'))
                    (tools / 'python3').rename(local / 'python3')
                    self.preflight('runtime=missing')
                    (local / 'python3').rename(tools / 'python3')
                    continue
                if missing == 'HOME':
                    del self.env['HOME']
                hook = subprocess.run(['.githooks/pre-commit'], cwd=self.repo, env=self.env,
                                      capture_output=True, timeout=30)
                self.assertNotEqual(hook.returncode, 0)
                self.preflight('runtime=missing')

    def test_preflight_rechecks_hooks_without_running_them(self):
        self.install()
        self.preflight('pre-commit=ok', 'commit-msg=ok', 'pre-push=ok', status=0)
        (self.repo / '.githooks/pre-push').chmod(0o644)
        self.preflight('pre-push=not-executable')
        (self.repo / '.githooks/pre-commit').chmod(0o644)
        message = self.repo / '.githooks/commit-msg'
        message.write_text('#!/bin/sh\ntouch ran\n')
        self.preflight('pre-commit=not-executable', 'commit-msg=unexpected', 'docs/deployment.md')
        message.unlink()
        self.preflight('commit-msg=missing')

    def test_checkout_without_installation(self):
        self.preflight('owner=none', 'config=not-installed', '安装', 'docs/deployment.md')

    def test_preflight_does_not_replace_checks_at_commit_time(self):
        self.install()
        sample = self.repo / 'example.txt'
        sample.write_text('safe')
        self.git('add', sample)
        self.preflight(status=0)
        self.git('commit', '-qm', 'baseline')

        def head():
            return subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=self.repo, env=self.env)

        baseline = head()
        marker = 'sk-' + 'x' * 24
        for content, message, location in [(marker, 'safe', 'example.txt'),
                                           ('updated', marker, 'commit-message')]:
            with self.subTest(location=location):
                self.preflight(status=0)
                sample.write_text(content)
                self.git('add', sample)
                result = subprocess.run(['git', 'commit', '-m', message], cwd=self.repo, env=self.env,
                                        text=True, capture_output=True, timeout=30)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f'"{location}":1 [literal-api-token]', result.stderr)
                self.assertEqual(head(), baseline)

        self.preflight(status=0)
        self.git('commit', '-qm', 'safe update')
        self.assertNotEqual(head(), baseline)

    def test_preflight_reports_incomplete_diagnosis_without_raw_errors(self):
        self.metadata.rename(self.home / 'marker.invalid')
        self.preflight('诊断未完成', 'docs/deployment.md', status=2)
        (self.repo / DOCTOR).unlink()
        self.preflight('诊断未完成', 'docs/deployment.md', status=2)

    def test_preflight_refuses_redirected_git_metadata(self):
        self.install()
        other = self.home / 'marker.invalid'
        other.mkdir()
        shutil.copytree(self.repo / 'scripts', other / 'scripts')
        shutil.copytree(self.repo / '.githooks', other / '.githooks')
        shutil.copy2(self.repo / '.gitleaks.toml', other)
        self.repo = other
        self.env.update(GIT_DIR=str(self.metadata), GIT_WORK_TREE=str(other))
        self.preflight('工作树', status=2)

    def test_no_healthy_result_without_hook_interpreters(self):
        self.install()
        tools = self.home / 'tools'
        tools.mkdir()
        for tool in ('git', 'gitleaks'):
            (tools / tool).symlink_to(shutil.which(tool, path=self.env['PATH']))
        self.env['PATH'] = str(tools)
        self.diagnose('runtime=missing')

    def test_shared_or_writable_settings_are_not_owned(self):
        self.install()
        self.settings.chmod(0o666)
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.chmod(0o600)
        os.link(self.settings, self.home / 'other')
        self.diagnose('owner=unknown', 'config=unverified')

    def test_matching_condition_does_not_make_a_foreign_target_managed(self):
        external = self.home / 'marker.invalid/modelcheck-security.config'
        self.git('config', self.key, str(external))
        self.diagnose('owner=unknown', 'config=legacy-broken-reference', 'mode=unknown')
        external.parent.mkdir()
        self.git('config', '--file', external, 'core.hooksPath', 'custom')
        self.diagnose('owner=custom', 'config=custom')
        self.git('config', '--file', external, 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=unverified')

    def test_private_installation_fails_closed_and_is_read_only(self):
        private = self.home / '.config/relaygauge/sensitive-patterns.json'
        private.parent.mkdir(parents=True)
        private.write_text('["marker.invalid"]')
        private.chmod(0o600)
        self.install('--private')

        before = self.snapshot()
        self.diagnose('mode=private', 'private=ok', status=0)
        self.assertTrue(before == self.snapshot(), 'doctor changed files')
        self.preflight('mode=private', 'private=ok', status=0)
        private.chmod(0o644)
        self.diagnose('private=invalid')
        self.preflight('mode=private', 'private=invalid', '禁止降级')
        private.chmod(0o600)
        private.write_text('marker.invalid')
        self.diagnose('private=invalid')
        self.preflight('mode=private', 'private=invalid', '禁止降级')
        private.unlink()
        before = self.snapshot()
        self.diagnose('private=missing', '禁止降级')
        self.assertTrue(before == self.snapshot(), 'doctor changed files')
        self.preflight('mode=private', 'private=missing', '禁止降级')

    def test_token_probe_alone_cannot_certify_partial_public_rules(self):
        self.install()
        rules = self.repo / '.gitleaks.toml'
        original = rules.read_text()
        for incomplete in (original.rsplit('[[rules]]', 1)[0], original.replace('useDefault = true', 'useDefault = false')):
            with self.subTest(defaults='useDefault = true' in incomplete):
                rules.write_text(incomplete)
                self.diagnose('public=invalid')

    def test_public_rules_must_detect_a_synthetic_violation(self):
        self.install()
        self.diagnose('gitleaks=ok', 'public=ok', status=0)
        rules = self.repo / '.gitleaks.toml'
        original = rules.read_bytes()
        rules.write_text('[extend]\nuseDefault = true\n')
        self.diagnose('public=invalid')
        rules.write_text('[marker.invalid')
        self.diagnose('public=invalid')
        self.preflight('public=invalid')
        rules.unlink()
        self.diagnose('public=missing')
        self.preflight('public=missing')
        rules.write_bytes(original)
        (self.repo / 'scripts/reviewed-lines.json').write_text('{"a": []}')
        self.diagnose('public=invalid')

    def test_missing_or_wrong_tool_is_not_installed_or_replaced(self):
        self.install()
        tools = self.home / 'bin'
        tools.mkdir()
        for tool in ('git', 'bash', 'python3', 'dirname'):
            (tools / tool).symlink_to(shutil.which(tool))
        self.env['PATH'] = str(tools)
        self.diagnose('gitleaks=missing', '8.30.1')
        self.preflight('gitleaks=missing', '8.30.1')
        tool = tools / 'gitleaks'
        stub = '#!/bin/sh\necho marker.invalid\n'
        tool.write_text(stub)
        tool.chmod(0o755)
        self.diagnose('gitleaks=wrong-version')
        self.preflight('gitleaks=wrong-version')
        self.assertEqual(tool.read_text(), stub)

    def test_broken_or_replaced_scanner_is_not_executed(self):
        self.install()
        wrapper = self.repo / 'scripts/check-sensitive.sh'
        wrapper.chmod(0o644)
        self.diagnose('runner=not-executable')
        wrapper.chmod(0o755)
        scanner = self.repo / 'scripts/check_sensitive.py'
        scanner.write_text('open("ran", "w").close()\n')
        self.diagnose('scanner=unexpected')
        self.assertFalse((self.repo / 'ran').exists())

    def test_each_effective_hook_must_run_the_correct_scan(self):
        self.install()
        pre = self.repo / '.githooks/pre-commit'
        message = self.repo / '.githooks/commit-msg'
        self.diagnose('pre-commit=ok', 'commit-msg=ok', status=0)
        pre.chmod(0o644)
        original = message.read_bytes()
        message.unlink()
        self.diagnose('pre-commit=not-executable', 'commit-msg=missing')
        pre.chmod(0o755)
        message.write_bytes(b'#!/bin/sh\ntouch ran\nexit 0\n' + original)
        message.chmod(0o755)
        self.diagnose('commit-msg=unexpected')
        self.assertFalse((self.repo / 'ran').exists())
        message.write_bytes(original)
        pre.write_bytes(original)
        self.diagnose('pre-commit=unexpected', 'commit-msg=ok')
        pre.unlink()
        pre.symlink_to(message)
        self.diagnose('pre-commit=unsafe')

    def test_old_private_key_is_not_a_public_installation(self):
        self.install()
        self.git('config', 'modelcheck.sensitivePatterns', str(self.home / 'marker.invalid'))
        self.diagnose('owner=unknown', 'config=legacy-key', 'mode=unknown')
        self.settings.write_text('[marker.invalid\n')
        self.diagnose('owner=unknown', 'config=unreadable', status=2)

    def test_reject_ambiguous_ownership_even_with_correct_effective_path(self):
        self.install()
        original = self.settings.read_bytes()
        self.git('config', '--file', self.settings, 'user.name', 'marker.invalid')
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.write_bytes(original)
        moved = self.home / 'marker.invalid'
        self.settings.rename(moved)
        self.settings.symlink_to(moved)
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.unlink()
        moved.rename(self.settings)
        self.git('config', '--unset', self.key)
        self.env['GIT_CONFIG_GLOBAL'] = str(self.home / 'global')
        self.git('config', '--global', self.key, str(self.settings))
        self.diagnose('owner=unknown', 'config=unverified')

    def test_custom_default_hooks_and_effective_override_are_preserved(self):
        custom = self.metadata / 'hooks/pre-commit'
        custom.write_text('#!/bin/sh\ntouch ran\n')
        custom.chmod(0o755)
        self.diagnose('owner=custom', 'config=custom', '不要覆盖')
        custom.unlink()
        self.git('config', 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=unverified')
        self.git('config', '--unset', 'core.hooksPath')
        self.install()
        self.env.update(GIT_CONFIG_COUNT='1', GIT_CONFIG_KEY_0='core.hooksPath',
                        GIT_CONFIG_VALUE_0=str(self.home / 'marker.invalid'))
        self.diagnose('owner=custom', 'config=overridden')
        self.preflight('config=overridden')
        self.assertFalse((self.repo / 'ran').exists())

    def test_pre_rename_installation_and_lost_legacy_mode(self):
        legacy = self.metadata / 'modelcheck-security.config'
        self.git('config', '--file', legacy, 'core.hooksPath', '.githooks')
        self.git('config', self.key, str(legacy))
        self.diagnose('owner=legacy', 'config=legacy', 'mode=public')
        self.git('config', '--file', legacy, 'modelcheck.sensitivePatterns',
                 str(self.home / '.config/modelcheck/sensitive-patterns.json'))
        self.diagnose('owner=legacy', 'mode=private', '旧')
        legacy.unlink()
        self.diagnose('owner=unknown', 'config=legacy-missing-file', 'mode=unknown')

    def test_missing_registration_and_dangling_reference_are_not_fresh_checkouts(self):
        self.git('config', '--file', self.settings, 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=missing-reference')
        self.git('config', self.key, str(self.settings))
        self.settings.write_text('')
        self.diagnose('owner=unknown', 'config=missing-hookspath')
        self.settings.unlink()
        self.diagnose('owner=unknown', 'config=missing-file', 'mode=unknown')
        self.preflight('config=missing-file')
        self.git('config', self.key, str(self.home / 'marker.invalid/relaygauge-security.config'))
        self.diagnose('owner=unknown', 'config=broken-reference')

    def coordinator_pair(self, *, bare_candidate=False, private=False):
        # 主线与候选副本共用 Git 仓库，测试只使用本地快照。
        for source in (ROOT / 'scripts').glob('*.py'):
            if not source.name.startswith('test_') or source.name == 'test_manifest.py':
                shutil.copy2(source, self.repo / 'scripts')
        shutil.copy2(ROOT / 'scripts/test.sh', self.repo / 'scripts')
        shutil.copytree(ROOT / '.github/workflows', self.repo / '.github/workflows')
        self.git('remote', 'add', 'origin', 'https://github.com/example/project.git')
        self.git('add', '.')
        self.git('commit', '-qm', 'trusted baseline')
        self.git('update-ref', 'refs/remotes/origin/main', 'HEAD')
        linked = self.home / 'candidate'
        self.git('worktree', 'add', '-q', '--detach', linked)
        if private:
            rules = self.home / '.config/relaygauge/sensitive-patterns.json'
            rules.parent.mkdir(parents=True)
            rules.write_text('["marker.invalid"]')
            rules.chmod(0o600)
            self.install('--private')
        else:
            self.install()
        if bare_candidate:
            self.git('config', 'url.' + self.repo.as_uri() + '.insteadOf', 'https://github.com/example/project.git')
            self.env['GIT_ALLOW_PROTOCOL'] = 'file'
            return linked
        primary, self.repo = self.repo, linked
        self.install()
        self.repo = primary
        return linked

    def task(self, cwd, *args, status=0):
        result = subprocess.run(['./scripts/test.sh', 'task', *args], cwd=cwd, env=self.env,
                                capture_output=True, text=True, timeout=45)
        self.assertNotIn(str(self.home), result.stdout + result.stderr)
        self.assertEqual(result.returncode, status, result.stdout + result.stderr)
        return json.loads(result.stdout)

    def test_task_inspect_is_local_and_read_only(self):
        linked = self.coordinator_pair(bare_candidate=True)
        sample = linked / 'example.md'
        sample.write_text('staged')
        self.git('-C', linked, 'add', 'example.md')
        sample.write_text('edited')
        (linked / 'another.md').write_text('new')
        before = self.snapshot()
        report = self.task(linked, 'inspect', '123')
        self.assertEqual(report['status'], 'review_changes')
        self.assertEqual(report['changes'], dict(staged=1, unstaged=1, untracked=1))
        self.assertRegex(report['digest'], '^[0-9a-f]{64}$')
        self.assertEqual(report['hooks'], 'not-installed')
        self.assertEqual(self.task(self.repo, 'inspect')['status'], 'primary')
        self.assertEqual(before, self.snapshot())
        self.git('switch', '-c', 'task/125')
        self.assertEqual(self.task(self.repo, 'inspect', '125')['status'], 'existing_task')
        sample.write_text('further edits')
        self.assertNotEqual(self.task(linked, 'inspect', '123')['digest'], report['digest'])

    def test_task_adopt_preserves_edits_and_allows_commit_in_place(self):
        linked = self.coordinator_pair(bare_candidate=True)
        sample = linked / 'example.md'
        sample.write_text('staged')
        self.git('-C', linked, 'add', 'example.md')
        sample.write_text('edited')
        (linked / 'another.md').write_text('new')
        digest = self.task(linked, 'inspect', '123')['digest']
        result = self.task(linked, 'adopt', '123', '--reviewed', digest)
        self.assertEqual(result['status'], 'adopted')
        self.assertEqual(result['ownership'], 'external')
        self.assertFalse((self.home / '.relay-gauge-tasks').exists())
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'resume')
        self.assertEqual(self.task(linked, 'adopt', '123')['status'], 'resume')
        self.repo = linked
        self.preflight('mode=public', status=0)
        self.git('commit', '-qm', '保留原暂存内容')
        self.assertEqual(subprocess.check_output(['git', 'show', 'HEAD:example.md'],
                                                cwd=linked, env=self.env), b'staged')
        self.assertEqual(sample.read_text(), 'edited')
        self.assertEqual((linked / 'another.md').read_text(), 'new')
        self.assertEqual(self.task(linked, 'inspect', '123')['ownership'], 'external')

    def test_adopt_rejects_primary_unsafe_index_stale_head_and_hook_conflicts(self):
        linked = self.coordinator_pair(bare_candidate=True)
        self.task(self.repo, 'adopt', '123', status=1)
        self.git('-C', linked, 'update-index', '--assume-unchanged', 'scripts/test.sh')
        self.assertEqual(self.task(linked, 'inspect', '123', status=2)['status'], 'unverified')
        self.task(linked, 'adopt', '123', status=1)
        self.git('-C', linked, 'update-index', '--no-assume-unchanged', 'scripts/test.sh')
        self.git('-C', linked, 'commit', '--allow-empty', '-qm', 'local work')
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'stale')
        self.task(linked, 'adopt', '123', status=1)
        self.git('-C', linked, 'switch', '--detach', 'main')
        custom = self.metadata / 'hooks' / 'custom'
        custom.write_text('keep')
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'hook_conflict')
        self.task(linked, 'adopt', '123', status=1)
        self.assertEqual(custom.read_text(), 'keep')
        custom.unlink()
        parent = self.home / '.relay-gauge-tasks'
        parent.mkdir(mode=0o700)
        self.git('worktree', 'move', linked, parent / 'partial')
        self.assertEqual(self.task(parent / 'partial', 'inspect', '123')['status'], 'reserved')

    def test_task_preserves_legacy_markers_and_refuses_adoption(self):
        linked = self.coordinator_pair(bare_candidate=True)
        admin = Path(subprocess.check_output(['git', 'rev-parse', '--absolute-git-dir'],
                                             cwd=linked, env=self.env, text=True).strip())
        for kind in ('task', 'release', 'return'):
            with self.subTest(kind=kind):
                marker = admin / f'relay-gauge-{kind}.json'
                marker.write_text('{}')
                before = self.snapshot()
                self.assertIn(self.task(linked, 'inspect', '123')['status'], ('reserved', 'busy'))
                self.task(linked, 'adopt', '123', status=1)
                self.assertTrue(before == self.snapshot(), '历史登记和工作树必须保留原状')
                marker.unlink()

    def test_adopt_rejects_unreviewed_or_changed_files_before_writing(self):
        linked = self.coordinator_pair(bare_candidate=True)
        sample = linked / 'sample'
        sample.write_text('before')
        digest = self.task(linked, 'inspect', '123')['digest']
        sample.write_text('after')
        before = self.snapshot()
        for args in ((), ('--reviewed', digest)):
            self.assertEqual(self.task(linked, 'adopt', '123', *args, status=1)['status'], 'blocked')
        self.assertTrue(before == self.snapshot())
        (linked / 'scripts/check_sensitive.py').write_text('changed')
        digest = self.task(linked, 'inspect', '123')['digest']
        self.task(linked, 'adopt', '123', '--reviewed', digest, status=1)
        self.assertEqual(self.task(linked, 'inspect', '123')['hooks'], 'not-installed')

    def test_adopt_rejects_existing_unregistered_task_and_busy_tree(self):
        linked = self.coordinator_pair(bare_candidate=True)
        self.git('worktree', 'lock', linked)
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'busy')
        self.task(linked, 'adopt', '123', status=1)
        self.git('worktree', 'unlock', linked)
        self.git('-C', linked, 'switch', '-c', 'task/123')
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'resume')
        self.task(linked, 'adopt', '123', status=1)
        self.assertEqual(self.task(self.repo, 'inspect', '123')['status'], 'existing_task')
        self.git('-C', linked, 'switch', '--detach')
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'existing_task')
        self.task(linked, 'adopt', '123', status=1)
        self.assertEqual(self.task(linked, 'inspect', '123')['hooks'], 'not-installed')

    def test_adopt_checks_remote_task_even_without_tracking_ref(self):
        linked = self.coordinator_pair(bare_candidate=True)
        bare = self.home / 'remote'
        self.git('clone', '-q', '--bare', self.repo, bare)
        self.git('config', '--unset', 'url.' + self.repo.as_uri() + '.insteadOf')
        self.git('config', 'url.' + bare.as_uri() + '.insteadOf', 'https://github.com/example/project.git')
        self.git('-C', bare, 'branch', 'task/123')
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'ready')
        self.task(linked, 'adopt', '123', status=1)
        self.assertEqual(self.task(linked, 'inspect', '123')['hooks'], 'not-installed')
        self.git('-C', bare, 'branch', '-D', 'task/123')
        self.git('-C', bare, 'update-ref', '-d', 'refs/heads/main')
        self.task(linked, 'adopt', '123', status=1)
        self.assertEqual(self.task(linked, 'inspect', '123')['status'], 'ready')

    def test_adopt_private_scan_failure_preserves_files_and_can_retry(self):
        linked = self.coordinator_pair(bare_candidate=True, private=True)
        sample = linked / 'sample'
        sample.write_text('marker.invalid')
        digest = self.task(linked, 'inspect', '123')['digest']
        self.task(linked, 'adopt', '123', '--reviewed', digest, status=1)
        report = self.task(linked, 'inspect', '123')
        self.assertEqual(report['status'], 'review_changes')
        self.assertEqual(report['mode'], 'private')
        self.assertEqual(sample.read_text(), 'marker.invalid')
        sample.write_text('fixed')
        digest = self.task(linked, 'inspect', '123')['digest']
        self.assertEqual(self.task(linked, 'adopt', '123', '--reviewed', digest)['mode'], 'private')
        self.repo = linked
        self.preflight('mode=private', status=0)
        self.install('--uninstall')
        self.task(linked, 'adopt', '123', status=1)

    def test_adopt_rejects_public_configuration_under_private_coordinator(self):
        linked = self.coordinator_pair(bare_candidate=True, private=True)
        primary, self.repo = self.repo, linked
        self.install()
        before = self.snapshot()
        self.task(primary, 'adopt', '123', '--worktree', linked, status=1)
        self.assertTrue(before == self.snapshot())
        self.preflight('mode=public', status=0)

    def test_task_reuses_existing_worktree_without_creation_or_removal_commands(self):
        linked = self.coordinator_pair(bare_candidate=True)

        def worktrees():
            return subprocess.check_output(['git', 'worktree', 'list', '--porcelain', '-z'],
                                           cwd=self.repo, env=self.env)

        registered = worktrees()
        self.assertEqual(self.task(self.repo, 'adopt', '123', '--worktree', linked)['status'], 'adopted')
        self.assertTrue(worktrees() == registered.replace(b'detached\0', b'branch refs/heads/task/123\0'),
                        '接入任务只应改变原工作树的分支')
        before = self.snapshot()
        for args in (('start', '124'), ('finish', '123', '456')):
            with self.subTest(command=args[0]):
                result = subprocess.run(['./scripts/test.sh', 'task', *args], cwd=self.repo,
                                        env=self.env, capture_output=True, timeout=30)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertTrue(before == self.snapshot(), '已移除的命令不应改写仓库或工作树')
        self.repo = linked
        self.preflight('mode=public', status=0)

    def test_adopt_scopes_hooks_to_worktree_and_allows_external_recreation(self):
        linked = self.coordinator_pair(bare_candidate=True, private=True)
        self.git('config', '--local', 'extensions.worktreeConfig', 'true')
        shared = self.metadata / 'config'
        original = shared.read_bytes()
        self.assertEqual(self.task(linked, 'adopt', '123')['mode'], 'private')
        self.assertTrue(shared.read_bytes() == original)

        # 模拟外部工具回收后在另一目录重建同名工作树，Git 会复用相同的管理目录。
        self.git('worktree', 'remove', linked)
        replacement = self.home / 'next' / linked.name
        self.git('worktree', 'add', '-q', '--detach', replacement)
        self.assertEqual(self.task(replacement, 'inspect', '124')['status'], 'ready')
        self.git('-C', replacement, 'config', '--worktree', 'fixture.keep', 'yes')
        self.assertEqual(self.task(replacement, 'adopt', '124')['mode'], 'private')
        self.repo = replacement
        self.preflight('mode=private', status=0)
        admin = Path(subprocess.check_output(['git', 'rev-parse', '--absolute-git-dir'],
                                             cwd=replacement, env=self.env, text=True).strip())
        config = admin / 'config.worktree'
        outside = self.home / 'external.config'
        config.rename(outside)
        config.symlink_to(outside)
        before = self.snapshot()
        with self.assertRaises(subprocess.CalledProcessError):
            self.install('--uninstall')
        self.assertTrue(config.is_symlink() and before == self.snapshot(), '配置重定向时不应改写外部文件或钩子')
        config.unlink()
        outside.rename(config)
        key = f'includeIf.gitdir:{admin}.path'
        self.git('config', '--local', '--add', key, admin / 'relaygauge-security.config')
        before = self.snapshot()
        with self.assertRaises(subprocess.CalledProcessError):
            self.install('--uninstall')
        self.assertTrue(before == self.snapshot(), '重复引用时不应卸载')
        self.git('config', '--local', '--unset', key)
        self.install('--uninstall')
        self.diagnose('owner=none', 'config=not-installed')
        self.assertTrue(shared.read_bytes() == original)
        self.assertEqual(subprocess.check_output(['git', 'config', '--worktree', '--get', 'fixture.keep'],
                                                 cwd=replacement, env=self.env), b'yes\n')

    def coordinator_check(self, linked, status):
        before = self.snapshot()
        result = subprocess.run(['./scripts/test.sh', 'task', 'check-coordinator', str(linked)],
                                cwd=self.repo, env=self.env, capture_output=True, text=True, timeout=30)
        self.assertTrue(before == self.snapshot(), '检查改写了仓库或工作树')
        self.assertNotIn(str(self.home), result.stdout + result.stderr)
        self.assertEqual(result.returncode, status, result.stderr)
        return json.loads(result.stdout)

    def test_coordinator_checks_capabilities_without_running_the_candidate(self):
        linked = self.coordinator_pair()
        (linked / 'notes').write_text('unsaved')
        self.assertEqual(self.coordinator_check(linked, 0)['status'], 'compatible')
        (linked / 'scripts/resource_tasks.py').write_text('open("executed", "w").close()')
        (linked / 'scripts/delivery_check.py').unlink()
        (linked / '.github/workflows/task-ci.yml').write_text('old')
        report = self.coordinator_check(linked, 1)
        self.assertIn('scripts/resource_tasks.py', report['issues']['任务分支与安全预检'])
        self.assertIn('scripts/delivery_check.py', report['issues']['交付复核'])
        self.assertIn('.github/workflows/task-ci.yml', report['issues']['任务 CI 与来源门禁'])
        self.assertIn('可信协调树', report['next_step'])

    def test_coordinator_requires_indirect_pr_dependencies(self):
        linked = self.coordinator_pair()
        for name in ('runner_preflight.py', 'check_mysql_faults.py', 'runner_frontend.py'):
            with self.subTest(name=name):
                relative = 'scripts/' + name
                (linked / relative).unlink()
                try:
                    report = self.coordinator_check(linked, 1)
                    self.assertEqual(report['status'], 'incompatible')
                    self.assertEqual(report['issues']['任务 PR 与队列跟踪'], [relative])
                    self.assertEqual(report['issues']['批量交付'], [relative])
                finally:
                    shutil.copy2(self.repo / relative, linked / relative)

    def test_coordinator_protects_hook_mode_and_workflow_trust(self):
        linked = self.coordinator_pair()
        admin = Path(subprocess.check_output(['git', 'rev-parse', '--absolute-git-dir'],
                                             cwd=linked, env=self.env, text=True).strip())
        settings = admin / 'relaygauge-security.config'
        private = self.home / '.config/relaygauge/sensitive-patterns.json'
        private.parent.mkdir(parents=True)
        private.write_text('["marker.invalid"]')
        private.chmod(0o600)
        self.git('config', '--file', settings, 'relaygauge.sensitivePatterns', private)
        report = self.coordinator_check(linked, 1)
        self.assertEqual(report['mode'], 'private')
        self.assertIn('安全模式', report['issues'])
        self.git('config', '--file', self.settings, 'relaygauge.sensitivePatterns', private)
        self.assertEqual(self.coordinator_check(linked, 0)['mode'], 'private')
        (linked / '.githooks/pre-commit').chmod(0o644)
        (linked / '.github/task-ci-upgrade.json').write_text('marker.invalid')
        report = self.coordinator_check(linked, 1)
        self.assertIn('.githooks/pre-commit', report['issues']['安全钩子与提交预检'])
        self.assertIn('.github/task-ci-upgrade.json', report['issues']['任务 CI 与来源门禁'])
        self.assertNotIn('marker.invalid', json.dumps(report))
        (linked / '.github/task-ci-upgrade.json').unlink()
        (linked / '.github/task-ci-upgrade.json').symlink_to('missing')
        report = self.coordinator_check(linked, 1)
        self.assertIn('.github/task-ci-upgrade.json', report['issues']['任务 CI 与来源门禁'])

    def test_coordinator_never_substitutes_a_redirected_or_stale_baseline(self):
        linked = self.coordinator_pair()
        self.git('branch', 'redirect', 'HEAD')
        self.git('symbolic-ref', 'refs/remotes/origin/main', 'refs/heads/redirect')
        self.assertEqual(self.coordinator_check(linked, 2)['status'], 'unverified')
        self.git('symbolic-ref', '--delete', 'refs/remotes/origin/main')
        self.assertEqual(self.coordinator_check(linked, 2)['status'], 'unverified')
        # 旧树和本地跟踪快照一致，但任务脚本与检查入口不匹配。
        self.git('-C', linked, 'checkout', '-qb', 'old')
        (linked / 'scripts/resource_tasks.py').write_text('# old')
        self.git('-C', linked, 'commit', '-qam', 'old release')
        self.git('update-ref', 'refs/remotes/origin/main', 'refs/heads/old')
        report = self.coordinator_check(linked, 1)
        self.assertIn('scripts/resource_tasks.py', report['issues']['检查入口 任务分支与安全预检'])

    def test_task_adopt_inherits_private_hooks_and_supports_a_real_commit(self):
        linked = self.coordinator_pair(bare_candidate=True, private=True)
        result = self.task(self.repo, 'adopt', '123', '--worktree', linked)
        self.assertEqual(result['status'], 'adopted')
        coordinator, self.repo = self.repo, linked
        url = 'https://github.com/example/project.git'
        self.preflight('mode=private', status=0)
        subprocess.run(['.githooks/pre-push', 'origin', url], cwd=self.repo, env=self.env,
                       input=b'', capture_output=True, timeout=10, check=True)
        (self.repo / 'sample').write_text('accepted')
        self.git('add', 'sample')
        self.git('commit', '-qm', '验证任务提交')
        rejected = subprocess.run(['git', 'commit', '--allow-empty', '-qm', 'marker.invalid'],
                                  cwd=self.repo, env=self.env, capture_output=True, timeout=20)
        self.assertNotEqual(rejected.returncode, 0)
        self.repo = coordinator
        self.preflight('mode=private', status=0)

    def test_actual_installation_is_worktree_specific(self):
        self.git('add', '.')
        self.git('commit', '-qm', 'fixture')
        self.git('worktree', 'add', '-q', '--detach', self.home / 'linked')
        primary = self.repo
        self.install()
        self.diagnose('owner=managed', 'config=active', 'mode=public', status=0)
        self.repo = self.home / 'linked'
        self.diagnose('owner=none', 'config=not-installed')
        self.preflight('config=not-installed')
        self.preflight('工作树', status=2, command=primary / PREFLIGHT)
        self.install()
        self.diagnose('owner=managed', 'config=active', status=0)
        self.preflight('mode=public', status=0)
        self.repo = Path(shutil.copytree(self.repo, self.home / 'copied'))
        self.preflight('工作树', status=2)
        self.repo = primary
        self.diagnose('owner=managed', 'config=active', status=0)


if __name__ == '__main__':
    unittest.main(verbosity=2)
