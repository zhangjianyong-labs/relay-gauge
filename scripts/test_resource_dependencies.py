"""依赖入口：只在临时目录内准备合成的开发环境。"""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import venv


ENTRY = [sys.executable, "-I", "-B", str(Path(__file__).with_name("resource_dependencies.py").resolve())]


class SharedDependencies(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.repo = self.root / "first"
        self.repo.mkdir()
        self.env = dict(HOME=str(self.root), PATH=os.defpath, TMPDIR=str(self.root), GIT_CONFIG_NOSYSTEM="1")
        subprocess.run(["git", "init", "-q"], cwd=self.repo, env=self.env, check=True)
        (self.repo / "requirements.txt").write_text("PyMySQL[rsa]>=1.1.2,<2\nplaywright==1.66.1\n")

    def command(self, *args, cwd=None):
        return subprocess.run([*ENTRY, *args], cwd=cwd or self.repo, env=self.env,
                              stdin=subprocess.DEVNULL, text=True, capture_output=True, timeout=10)

    def test_auto_without_managed_install_keeps_go_defaults_and_command_status(self):
        probe = """import os, sys
for name in ('GOCACHE', 'GOMODCACHE', 'GOTOOLCHAIN'):
    print(os.environ.get(name, 'unset'))
sys.exit(int(sys.argv[1]))
"""
        result = self.command("auto", "--", sys.executable, "-c", probe, "17")
        self.assertEqual(result.returncode, 17)
        self.assertEqual(result.stdout.splitlines(), ["unset"] * 3)
        self.env.update(GOCACHE="build", GOMODCACHE="modules", GOTOOLCHAIN="auto")
        result = self.command("auto", "--", sys.executable, "-c", probe, "0")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stdout.splitlines(), ["build", "modules", "auto"])

    def location(self, option="path", cwd=None):
        result = self.command(option, cwd=cwd)
        self.assertEqual(result.returncode, 0, result.stderr)
        return Path(result.stdout.strip())

    def test_read_only_paths_separate_dependency_changes_from_browser_versions(self):
        original, browsers = self.location(), self.location("browser-path")
        self.assertTrue(original.is_absolute() and browsers.is_absolute())
        self.assertFalse(original.exists() or browsers.exists())
        pins = self.repo / "requirements.txt"
        pins.write_text("PyMySQL[rsa]>=1.1.3,<2\nplaywright==1.66.1\n")
        self.assertNotEqual(original, self.location())
        self.assertEqual(browsers, self.location("browser-path"))
        pins.write_text("PyMySQL[rsa]>=1.1.3,<2\nplaywright==1.66.2\n")
        self.assertNotEqual(browsers, self.location("browser-path"))
        result = self.command("exec", "--", "python3", "-c", "print('unexpected')")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("受控", result.stderr)
        self.assertNotIn(str(self.root), result.stderr)

    def prepare(self):
        self.venv = self.location()
        self.browsers = self.location("browser-path")
        self.venv.mkdir(mode=0o700, parents=True)
        self.browsers.mkdir(mode=0o700)
        venv.EnvBuilder(with_pip=False, symlinks=True).create(self.venv)
        self.venv.parent.chmod(0o700)
        (self.venv / "bin").chmod(0o700)
        python = self.venv / "bin/python3"
        site = subprocess.check_output([python, "-I", "-B", "-c",
                                        "import site; print(site.getsitepackages()[0])"],
                                       env=self.env, text=True)
        self.site = Path(site.strip())
        for name, version in (("playwright", "1.66.1"), ("PyMySQL", "1.1.2"), ("cryptography", "45.0.0")):
            metadata = self.site / f"{name}-{version}.dist-info"
            metadata.mkdir()
            (metadata / "METADATA").write_text(f"Name: {name}\nVersion: {version}\n")
        driver = self.site / "playwright/driver/package"
        driver.mkdir(parents=True)
        (driver / "browsers.json").write_text('{"browsers":[{"name":"chromium","revision":"1234"}]}')
        chrome = self.browsers / "chromium-1234/chrome-linux64/chrome"
        chrome.parent.mkdir(parents=True)
        chrome.write_text("paired")
        chrome.chmod(0o700)
        private = str(self.root / "unrelated")
        self.env.update(PYTHONPATH=private, VIRTUAL_ENV=private, PLAYWRIGHT_BROWSERS_PATH=private)

    def test_parallel_commands_share_only_tools_and_keep_running_after_peer_exits(self):
        self.prepare()
        second = self.root / "second"
        subprocess.run(["git", "worktree", "add", "--orphan", "-b", "second", str(second)],
                       cwd=self.repo, env=self.env, capture_output=True, check=True)
        (second / "requirements.txt").write_bytes((self.repo / "requirements.txt").read_bytes())
        probe = """import os, sys, tempfile
from pathlib import Path
assert sys.prefix == os.environ['VIRTUAL_ENV']
assert 'PYTHONPATH' not in os.environ
with tempfile.TemporaryDirectory() as run:
    for item in ('mysql', 'profile', 'report'):
        (Path(run) / item).touch()
    print(Path.cwd().name, run, flush=True)
    sys.stdin.readline()
    assert all((Path(run) / item).is_file() for item in ('mysql', 'profile', 'report'))
    print(sys.prefix, (Path(os.environ['PLAYWRIGHT_BROWSERS_PATH']) / 'chromium-1234/chrome-linux64/chrome').read_text())
"""
        with subprocess.Popen([*ENTRY, "auto", "--", "python3", "-B", "-c", probe],
                              cwd=self.repo, env=self.env, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as first:
            try:
                ready = first.stdout.readline().strip()
                self.assertTrue(ready.startswith("first "))
                other = self.command("exec", "--", "python3", "-B", "-c", probe, cwd=second)
                self.assertEqual(other.returncode, 0, other.stderr)
                run, tools = other.stdout.splitlines()
                self.assertTrue(run.startswith("second "))
                self.assertNotEqual(run.split(" ", 1)[1], ready.split(" ", 1)[1])
                self.assertEqual(tools, f"{self.venv} paired")
                out, err = first.communicate("\n", timeout=10)
                self.assertEqual(first.returncode, 0, err)
                self.assertEqual(out.strip(), tools)
            finally:
                if first.poll() is None:
                    first.kill()

    def assert_rejected(self):
        result = self.command("exec", "--", "python3", "-c", "print('unexpected')")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")
        self.assertIn("受控", result.stderr)
        self.assertNotIn(str(self.root), result.stderr)

    def test_incompatible_installed_packages_or_browser_are_not_repaired_in_place(self):
        self.prepare()
        for package, version in (("playwright", "1.65.0"), ("PyMySQL", "1.1.1")):
            metadata = next(self.site.glob(f"{package}-*.dist-info/METADATA"))
            original = metadata.read_text()
            metadata.write_text(f"Name: {package}\nVersion: {version}\n")
            self.assert_rejected()
            metadata.write_text(original)
        wrong = self.browsers / "chromium-9999"
        (self.browsers / "chromium-1234").rename(wrong)
        self.assert_rejected()
        self.assertTrue(wrong.is_dir())

    def test_link_to_private_environment_is_not_used(self):
        self.prepare()
        private = self.root / "private"
        self.venv.rename(private)
        self.venv.symlink_to(private)
        self.assert_rejected()

    def test_auto_without_browser_pin_does_not_block_lightweight_commands(self):
        (self.repo / "requirements.txt").write_text("playwright\n")
        result = self.command("auto", "--", sys.executable, "-c", "print('preview')")
        self.assertEqual(result.stdout.strip(), "preview")
        self.assert_rejected()
