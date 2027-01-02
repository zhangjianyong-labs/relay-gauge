"""只从受信任的主克隆运行。当前目录决定要初始化的关联工作树。"""
from contextlib import contextmanager, redirect_stderr
import fcntl
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

PRIMARY = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(PRIMARY / "scripts"))
import resource_tasks as tasks
import resource_worktrees as trees
import security_hooks as hooks


class Blocked(Exception):
    """只携带可公开的失败类别。"""


@contextmanager
def exclusive(directory):
    # 和任务树回收使用同一个目录锁，不给工作树留下额外标记。
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        until = time.monotonic() + 60
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= until:
                    raise Blocked("等待其他初始化超时")
                time.sleep(0.1)
        yield
    finally:
        os.close(fd)


def verify_components(root):
    # 使用主克隆已跟踪的主线版本，不能让工作树自己提供安装器、规则或预检。
    tasks._check_main_ref(PRIMARY)
    expected = {}
    for entry in trees._git(PRIMARY, "ls-tree", "-rz", trees.MAIN, "--", *tasks.HOOK_FILES).split(b"\0"):
        if entry:
            metadata, name = entry.split(b"\t", 1)
            expected[os.fsdecode(name)] = metadata.split()
    if any(not tasks._matches_component(tree, name, expected)
           for tree in (PRIMARY, root) for name in tasks.HOOK_FILES):
        raise Blocked("安全组件与本地主线快照不一致")


def ensure_tool():
    env = dict(os.environ, PATH=os.environ["PATH"] + os.pathsep + str(Path.home() / ".local/bin"))
    status = hooks.tool_status(env)
    if status == "missing":
        # 不同克隆也可能同时开工。锁内重查，绝不替换已有版本。
        with exclusive(Path.home()):
            if hooks.tool_status(env) == "missing":
                try:
                    subprocess.run(["./scripts/install-security-hooks.sh", "--tool-only"], cwd=PRIMARY,
                                   capture_output=True, check=True, timeout=100)
                except (OSError, subprocess.SubprocessError):
                    raise Blocked("Gitleaks 安装或校验失败") from None
            status = hooks.tool_status(env)
    if status != "ok":
        raise Blocked("已有 Gitleaks 不可用或版本不符")


def desired_mode(root):
    source = hooks.inspect_config(PRIMARY)
    if source.owner == "managed" and source.state == "active":
        return source.mode
    if source.state != "not-installed":
        raise Blocked("主克隆安全配置异常或自定义")
    base = Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config")
    private = base / "relaygauge/sensitive-patterns.json"
    try:
        private.lstat()
    except FileNotFoundError:
        if (os.path.lexists(base / "modelcheck/sensitive-patterns.json")
                or os.path.lexists(private.with_name("reviewed-detector-match.json"))):
            raise Blocked("私有规则不完整或尚未迁移")
        return "public"
    if private.resolve().is_relative_to(root):
        raise Blocked("私有规则必须放在仓库外")
    try:
        hooks.load_scanner()["read_private_settings"](private)
    except (OSError, ValueError):
        raise Blocked("本机私有规则不可用") from None
    return "private"


def scan_before_install(root, mode):
    # 给扫描进程临时指定目标私有规则。扫描不通过时尚未写入 Git 配置。
    env = os.environ.copy()
    if mode == "private":
        base = Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config")
        env.update(GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="relaygauge.sensitivePatterns",
                   GIT_CONFIG_VALUE_0=str(base / "relaygauge/sensitive-patterns.json"))
    try:
        with tempfile.TemporaryDirectory() as folder:
            env["TMPDIR"] = str(Path(folder).resolve())
            subprocess.run(["./scripts/check-sensitive.sh", "working"], cwd=root,
                           capture_output=True, check=True, timeout=200, env=env)
    except (OSError, subprocess.SubprocessError):
        raise Blocked("工作区扫描未通过") from None


def setup():
    if any(key in os.environ for key in ("GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_CONFIG",
                                         "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_INDEX_FILE")):
        raise Blocked("Git 环境有临时覆盖")
    root = Path(hooks.git("rev-parse", "--show-toplevel"))
    common = trees._common(root)
    if common != PRIMARY / ".git" or trees._common(PRIMARY) != common:
        raise Blocked("无法确认主克隆")
    if root == PRIMARY or root.is_relative_to(Path.home() / ".relay-gauge-tasks"):
        return "skipped"
    admin = trees._admin(common, root)
    if os.path.lexists(admin / trees.TASK_MARKER):
        return "skipped"
    identity = admin.stat()

    def guard():
        if (trees._admin(common, root) != admin or not os.path.samestat(identity, admin.stat())
                or os.path.lexists(admin / trees.TASK_MARKER)):
            raise Blocked("工作树登记变化")

    with exclusive(common):
        guard()
        current = hooks.inspect_config(root)
        if current.state not in ("active", "not-installed"):
            raise Blocked(f"当前树配置异常或自定义（{current.state}）")
        verify_components(root)
        mode = desired_mode(root)
        if current.state == "active" and current.mode != mode:
            raise Blocked("已有钩子模式与预期不一致，请核实原模式")
        ensure_tool()
        if current.state == "active":
            preflight(root, mode)
            return "ready"
        if hooks.inspect_config(PRIMARY).state == "active":
            preflight(PRIMARY, mode)
        verify_components(root)
        scan_before_install(root, mode)
        verify_components(root)
        guard()
        if desired_mode(root) != mode:
            raise Blocked("初始化期间安全模式发生变化")
        try:
            tasks._attach_hooks(PRIMARY, root, mode, guard=guard)
        except tasks.LOCAL_ERRORS:
            state = hooks.inspect_config(root).state
            raise Blocked(f"写入未确认（{state}），请核对配置锁和条件引用") from None
        preflight(root, mode)
        return "initialized"


def preflight(root, mode):
    result = subprocess.run([sys.executable, "-I", "-B", "scripts/commit_preflight.py"],
                            cwd=root, capture_output=True, timeout=45)
    if result.returncode or hooks.inspect_config(root) != hooks.Configuration("managed", "active", mode):
        raise Blocked("独立预检未通过")


def main():
    session = sys.argv[1:] == ["--session"]
    try:
        if not session and sys.argv[1:]:
            raise Blocked("参数无效")
        with redirect_stderr(io.StringIO()):
            status = setup()
    except (Exception, SystemExit) as error:
        reason = str(error) if isinstance(error, Blocked) else "无法确认组件、规则、权限或配置锁"
        message = f"blocked：{reason}。暂停提交和推送，可继续开发。请核对 docs/deployment.md。"
        if session:
            print(json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart",
                                                     "additionalContext": message}}, ensure_ascii=False))
            return 0
        print(message)
        return 1
    if not session:
        print(status)
    return 0


if __name__ == "__main__":
    sys.exit(main())
