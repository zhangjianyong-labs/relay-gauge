"""只在临时克隆中执行仓库分发的初始化入口。禁止测试联网下载。"""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile

from test_security_hooks import HookFixture, ROOT

ENVIRONMENT = ".codex/environments/environment.toml"
SETUP = "scripts/setup-worktree.py"


class SetupTests(HookFixture):
    def setUp(self):
        super().setUp()
        for name in (SETUP, ENVIRONMENT, ".codex/hooks.json", "scripts/reg_push.py",
                     "scripts/resource_tasks.py", "scripts/resource_inventory.py", "scripts/resource_worktrees.py",
                     "scripts/resource_capacity.py", "scripts/resource_cleanup.py", "scripts/repair_security_hooks.py"):
            (self.repo / name).parent.mkdir(exist_ok=True, parents=True)
            shutil.copy2(ROOT / name, self.repo / name)
        self.git("add", ".")
        self.git("commit", "-qm", "initial")
        origin = self.repo
        self.repo = self.home / "primary clone"
        subprocess.run(["git", "clone", "-q", "--no-local", origin, self.repo], env=self.env, check=True)
        self.git("config", "user.name", "Fixture")
        self.git("config", "user.email", "fixture@example.com")
        self.tree = self.home / "linked checkout"
        self.git("worktree", "add", "-q", "--detach", self.tree)
        self.admin = Path(subprocess.check_output(["git", "rev-parse", "--absolute-git-dir"],
                                                 cwd=self.tree, env=self.env, text=True).strip())
        self.config = self.repo / ".git/config"
        self.private = self.home / ".config/relaygauge/sensitive-patterns.json"
        self.tools = self.home / "tools"
        self.tools.mkdir()
        self.env["PATH"] = str(self.tools) + os.pathsep + self.env["PATH"]
        self.tool("curl", 'touch "$HOME/network-attempt"\nexit 1')
        self.assertIsNotNone(shutil.which("gitleaks", path=self.env["PATH"]))
        self.command = [sys.executable, "-I", "-B", str(self.repo / SETUP)]

    def tool(self, name, body):
        path = self.tools / name
        path.write_text("#!/bin/sh\n" + body + "\n")
        path.chmod(0o700)

    def invoke(self, *args, cwd=None, code=0):
        proc = subprocess.run(args or self.command, cwd=cwd or self.tree, env=self.env,
                              text=True, capture_output=True, timeout=45)
        output = (proc.stdout + proc.stderr).strip()
        if (args[:1] != ("git",) and str(self.home) in output) or "marker.invalid" in output or "Traceback" in output:
            self.fail("初始化输出泄漏了原始信息")
        self.assertEqual(proc.returncode, code, output.replace(str(self.home), "<fixture>"))
        return output

    def private_file(self):
        self.private.parent.mkdir(parents=True, exist_ok=True)
        self.private.write_text('["marker.invalid"]')
        self.private.chmod(0o600)

    def session(self, cwd=None):
        config = json.loads((self.repo / ".codex/hooks.json").read_text())
        entry, = [e for e in config["hooks"]["SessionStart"] if "setup-worktree" in str(e)]
        self.assertEqual(entry["matcher"], "^(startup|resume)$")
        return self.invoke("sh", "-c", entry["hooks"][0]["command"], cwd=cwd)

    def desktop(self, code=0):
        config = (self.repo / ENVIRONMENT).read_text()
        self.assertIn("[setup]\nscript = '''", config)
        script = config.split("'''")[1]
        return self.invoke("sh", "-c", script, code=code)

    def fault(self, snippet):
        script = """import runpy, sys, os, subprocess
from pathlib import Path
sys.argv = sys.argv[1:]
entry = runpy.run_path(sys.argv[0])
admin = Path(entry['hooks'].git('rev-parse', '--absolute-git-dir'))
import repair_security_hooks as repair
""" + snippet + "\nsys.exit(entry['main']())"
        return self.invoke(*self.command[:-1], "-c", script, self.command[-1], code=1)

    def test_clone_desktop_setup_and_cli_resume_are_idempotent(self):
        self.assertEqual(self.desktop(), "initialized")
        before = self.config.read_bytes(), self.config.stat().st_mtime_ns
        self.assertEqual(self.session(self.tree / "scripts"), "")
        self.assertEqual(self.invoke(), "ready")
        self.assertEqual(before, (self.config.read_bytes(), self.config.stat().st_mtime_ns))
        self.assertIn("mode=public", self.invoke(sys.executable, "-I", "-B", "scripts/security_hooks.py"))
        self.invoke("git", "config", "--get", "core.hooksPath", cwd=self.repo, code=1)
        self.assertFalse((self.home / "network-attempt").exists())

    def test_cli_private_first_use_real_commit_and_push(self):
        self.private_file()
        self.assertEqual(self.session(), "")
        self.assertIn("mode=private", self.invoke(sys.executable, "-I", "-B", "scripts/security_hooks.py"))
        self.invoke("git", "commit", "--allow-empty", "-qm", "marker.invalid", code=1)
        file = self.tree / "sample"
        file.write_text("marker.invalid")
        self.invoke("git", "add", "sample")
        self.invoke("git", "commit", "-qm", "sample", code=1)
        file.write_text("clean")
        self.invoke("git", "add", "sample")
        self.invoke("git", "commit", "-qm", "sample")
        self.invoke("git", "push", "-q", "origin", "HEAD:refs/heads/task/123")
        self.git("commit", "--allow-empty", "-qm", "marker.invalid")
        self.assertIn("private-1", self.invoke("git", "push", "-q", "origin", "main:refs/heads/task/456", code=1))

    def test_primary_and_managed_task_are_untouched(self):
        before = self.config.read_bytes()
        self.assertEqual(self.invoke(cwd=self.repo), "skipped")
        reserved = self.home / ".relay-gauge-tasks" / "creating"
        self.git("worktree", "add", "-q", "--detach", reserved)
        self.assertEqual(self.invoke(cwd=reserved), "skipped")
        (self.admin / "relay-gauge-task.json").touch()
        self.assertEqual(self.invoke(), "skipped")
        self.assertEqual(self.config.read_bytes(), before)

    def test_inherit_private_and_reject_missing_or_invalid_rules(self):
        self.private_file()
        self.install("--private")
        before = self.config.read_bytes()
        self.private.chmod(0o644)
        self.assertIn("blocked", self.invoke(code=1))
        self.private.unlink()
        self.assertIn("blocked", self.invoke(code=1))
        self.assertEqual(before, self.config.read_bytes())
        self.private_file()
        self.assertEqual(self.invoke(), "initialized")
        self.private.unlink()
        self.assertIn("blocked", self.invoke(code=1))

    def test_public_primary_takes_precedence_over_unused_private_file(self):
        self.install()
        self.private_file()
        self.assertEqual(self.invoke(), "initialized")
        self.assertIn("mode=public", self.invoke(sys.executable, "-I", "-B", "scripts/security_hooks.py"))

    def test_reject_custom_and_broken_config_with_safe_session_message(self):
        self.git("config", "core.hooksPath", "marker.invalid")
        before = self.config.read_bytes()
        result = json.loads(self.session())["hookSpecificOutput"]
        self.assertEqual(result["hookEventName"], "SessionStart")
        self.assertIn("blocked", result["additionalContext"])
        self.assertEqual(before, self.config.read_bytes())
        self.git("config", "--unset", "core.hooksPath")
        self.private_file()
        self.private.chmod(0o644)
        self.assertIn("blocked", self.invoke(code=1))
        self.assertFalse((self.home / "network-attempt").exists())

    def test_branch_scripts_are_not_executed_and_failed_scan_does_not_register(self):
        before = self.config.read_bytes()
        (self.tree / SETUP).write_text("raise SystemExit('marker.invalid')")
        runner = self.tree / "scripts/check-sensitive.sh"
        runner.write_text("#!/bin/sh\ntouch ran\n")
        self.assertIn("blocked", self.session())
        self.assertFalse((self.tree / "ran").exists())
        self.invoke("git", "restore", SETUP, "scripts/check-sensitive.sh")
        self.private_file()
        (self.tree / "sample").write_text("marker.invalid")
        self.assertIn("工作区扫描", self.invoke(code=1))
        self.assertEqual(before, self.config.read_bytes())
        (self.tree / "sample").unlink()
        self.assertEqual(self.invoke(), "initialized")

    def test_concurrent_trees_and_same_name_recreation(self):
        other = self.home / "other"
        self.git("worktree", "add", "-q", "--detach", other)
        with ThreadPoolExecutor(max_workers=3) as pool:
            outcomes = list(pool.map(lambda tree: self.invoke(cwd=tree), [self.tree, self.tree, other]))
        self.assertCountEqual(outcomes, ["initialized", "initialized", "ready"])
        self.git("worktree", "remove", self.tree)
        self.git("worktree", "add", "-q", "--detach", self.tree)
        before = self.config.read_bytes()
        self.assertIn("blocked", self.invoke(code=1))
        self.assertEqual(self.config.read_bytes(), before)
        self.assertEqual(self.invoke(cwd=other), "ready")

    def test_launchers_reject_environment_override_and_missing_entry(self):
        before = self.config.read_bytes()
        self.env["GIT_COMMON_DIR"] = str(self.repo / ".git")
        self.assertIn("blocked", self.desktop(code=1))
        self.assertIn("blocked", json.loads(self.session())["hookSpecificOutput"]["additionalContext"])
        del self.env["GIT_COMMON_DIR"]
        (self.repo / SETUP).unlink()
        self.assertIn("blocked", self.desktop(code=1))
        self.assertIn("blocked", json.loads(self.session())["hookSpecificOutput"]["additionalContext"])
        self.assertEqual(self.config.read_bytes(), before)

    def test_interrupted_publication_and_existing_lock(self):
        before = self.config.read_bytes()
        settings = self.admin / "relaygauge-security.config"
        lock = self.repo / ".git/config.lock"
        lock.write_text("busy")
        self.assertIn("配置锁", self.invoke(code=1))
        self.assertEqual(lock.read_text(), "busy")
        lock.unlink()
        failure = """
publish = repair.publish
def interrupt(path, *args, **kwargs):
    if path.name == "config":
        raise OSError
    return publish(path, *args, **kwargs)
repair.publish = interrupt
"""
        self.assertIn("not-installed", self.fault(failure))
        self.assertFalse(settings.exists())
        changed = failure.replace("raise OSError", '(admin / "relaygauge-security.config").write_text("keep")\n        raise OSError')
        self.assertIn("missing-reference", self.fault(changed))
        self.assertEqual(settings.read_text(), "keep")
        self.assertIn("missing-reference", self.invoke(code=1))
        self.assertEqual(self.config.read_bytes(), before)

    def test_registration_or_backlink_changes_during_setup(self):
        before = self.config.read_bytes()
        self.assertIn("登记变化", self.fault("""
scan = repair.worktree_state
def register(*args, **kwargs):
    result = scan(*args, **kwargs)
    (admin / "relay-gauge-task.json").touch()
    return result
repair.worktree_state = register
"""))
        (self.admin / "relay-gauge-task.json").unlink()
        self.assertIn("blocked", self.fault("""
original = entry["scan_before_install"]
def change(*args):
    original(*args)
    (admin / 'gitdir').write_text('unrelated')
entry['setup'].__globals__['scan_before_install'] = change
"""))
        self.assertFalse((self.admin / "relaygauge-security.config").exists())
        self.assertEqual(self.config.read_bytes(), before)

    def test_scan_timeout_removes_temporary_copies(self):
        folder = self.home / "tmp"
        folder.mkdir()
        self.env["TMPDIR"] = str(folder)
        self.assertIn("工作区扫描", self.fault("""
run = subprocess.run
def timeout(args, **kwargs):
    if args[0] == "./scripts/check-sensitive.sh":
        (Path(kwargs["env"]["TMPDIR"]) / "snapshot").touch()
        raise subprocess.TimeoutExpired(args, 1)
    return run(args, **kwargs)
subprocess.run = timeout
"""))
        self.assertEqual(list(folder.iterdir()), [])
        self.assertFalse((self.admin / "relaygauge-security.config").exists())

    def test_existing_public_tree_cannot_silently_ignore_private_primary(self):
        self.assertEqual(self.invoke(), "initialized")
        self.private_file()
        self.install("--private")
        before = self.config.read_bytes()
        self.assertIn("模式", self.invoke(code=1))
        self.assertEqual(self.config.read_bytes(), before)

    def restrict_tools(self):
        for name in ("python3", "git", "bash", "dirname", "uname", "mktemp", "touch", "rm",
                     "tar", "gzip", "mkdir", "cp"):
            (self.tools / name).symlink_to(shutil.which(name, path=self.env["PATH"]))
        self.env["PATH"] = str(self.tools)

    def test_offline_install_checks_archive_and_uses_pinned_version(self):
        archive = self.home / "release"
        with tarfile.open(archive, "w:gz", compresslevel=1, dereference=True) as stream:
            stream.add(shutil.which("gitleaks", path=self.env["PATH"]), arcname="gitleaks")
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        # 仅在临时克隆的主线快照中固定离线样本的摘要。
        name = "scripts/install-security-hooks.sh"
        installer = self.repo / name
        installer.write_text(re.sub(r"checksum=[a-f0-9]{64}", "checksum=" + digest, installer.read_text()))
        self.git("add", name)
        self.git("commit", "-qm", "offline archive")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        shutil.copy2(installer, self.tree / name)
        self.tool("curl", 'while [ "$1" != -o ]; do shift; done\ncp "$HOME/release" "$2"')
        self.restrict_tools()
        self.assertEqual(self.invoke(), "initialized")
        self.assertEqual(self.invoke(self.home / ".local/bin/gitleaks", "version"), "8.30.1")
        self.assertEqual(self.invoke(), "ready")

    def test_tool_conflict_download_error_and_bad_checksum(self):
        before = self.config.read_bytes()
        self.tool("gitleaks", "echo 1.0")
        self.assertIn("版本", self.invoke(code=1))
        self.assertFalse((self.home / "network-attempt").exists())
        (self.tools / "gitleaks").unlink()
        self.restrict_tools()
        self.assertIn("安装或校验失败", self.invoke(code=1))
        self.assertTrue((self.home / "network-attempt").exists())
        self.tool("curl", 'while [ "$1" != -o ]; do shift; done\necho invalid > "$2"')
        self.assertIn("安装或校验失败", self.invoke(code=1))
        self.assertFalse((self.home / ".local/bin/gitleaks").exists())
        self.assertEqual(before, self.config.read_bytes())
