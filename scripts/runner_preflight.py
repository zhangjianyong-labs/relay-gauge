"""按本次测试范围探测依赖；显式指定 CLI 时包含离线窄测。"""

from functools import partial
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile
import time

from exec_test_mysql import child_scope, defer_interrupts, pidfd_call, storage_root, wait_for_children
from test_manifest import GITLEAKS_SUITES, TRAFFIC_CALIBRATIONS, TRAFFIC_PACKAGE, TRAFFIC_WINDOW

WORKBENCHES = ("A", "B", "C", "LEGACY", "PRE_STREAMING", "PRE_RETIREMENT")


def scope(mode, selection):
    if mode == "affected":
        return {name: selection[name] for name in ("node", "go", "needs_mysql", "accept")}
    return dict(node=mode in ("quick", "full", "disk"), go=mode != "delivery",
                needs_mysql=mode not in ("quick", "delivery"), accept=mode == "accept")


def output(*command, env=None):
    return subprocess.check_output(command, env=env, text=True).strip()


def worker(probe, channel, env):
    try:
        with open(os.devnull, "r+b") as sink:
            for descriptor in (0, 1, 2):
                os.dup2(sink.fileno(), descriptor)
        os.environ.clear()
        os.environ.update(env)
        try:
            details = probe()
        except FileNotFoundError:
            details = dict(reason="缺少程序或文件")
        except (TimeoutError, subprocess.TimeoutExpired):
            details = dict(reason="探测超时")
        except Exception:
            details = dict(reason="无法执行或验证")
        channel.sendall(json.dumps(details).encode())
    except BaseException:
        os._exit(1)
    os._exit(0)


def isolated(probe, timeout, env):
    reader, writer = socket.socketpair()
    with reader, writer:
        try:
            pid = os.fork()
            if not pid:
                worker(probe, writer, env)
            writer.close()
            exits = wait_for_children(time.monotonic() + timeout)
            if exits.get(pid) != 0:
                return dict(reason="探测进程异常退出")
            return json.loads(reader.recv(4096))
        except TimeoutError:
            return dict(reason="探测超时")
        finally:
            with defer_interrupts():
                wait_for_children(time.monotonic() + 5, force=True)


def python_version():
    version = output(sys.executable, "-I", "-B", "-c",
                     "import ctypes, json, platform, socket, tarfile, unittest; print(platform.python_version())")
    if not re.fullmatch(r"3\.\d+\.\d+", version) or int(version.split(".")[1]) < 9:
        return dict(reason="Python 版本不符")
    return dict(version=version)


def git_version():
    version = re.match(r"git version (\d+\.\d+\.\d+)\b", output("git", "--version"))
    return dict(version=version[1]) if version else dict(reason="无法核实 Git 版本")


def node_version():
    output("node", "--test", "--test-reporter=tap", "--help")
    version = output("node", "-p", 'typeof require("node:test") === "function" && process.version')
    if not re.fullmatch(r"v\d+\.\d+\.\d+", version):
        return dict(reason="node:test 不可用")
    return dict(version=version)


def go_version(env, check_workspace):
    version = re.match(r"go version go(\d+\.\d+\.\d+)\s", output("go", "version", env=env))
    required = re.search(r"^go\s+(\d+\.\d+(?:\.\d+)?)\b", Path("go.mod").read_text(), re.MULTILINE)
    if not version or not required:
        return dict(reason="无法核实 Go 工具链版本")
    if tuple(map(int, version[1].split("."))) < tuple(map(int, required[1].split("."))):
        return dict(reason=f"需要 Go ≥ {required[1]}", version=version[1])
    details = dict(version=version[1])
    if check_workspace:
        # 由 Go 解析父目录、GOENV 和显式 GOWORK。外部模块不在候选树内。
        details["workspace"] = output("go", "env", "GOWORK", env=env) not in ("", "off")
    return details


def cgo(env):
    if output("go", "env", "CGO_ENABLED", env=env) != "1":
        return dict(reason="cgo 未启用")
    return {}


def file_identity(path):
    info = path.stat()
    return str(path.resolve()), info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns


def compiler(env):
    command = shlex.split(output("go", "env", "CC", env=env))
    subprocess.run([*command, "-x", "c", "-c", "-o", os.devnull, "-"], env=env, check=True,
                   input=b"int main(void) { return 0; }\n")
    binary = Path(shutil.which(command[0], path=env["PATH"]))
    return dict(identity=hashlib.sha256(json.dumps(file_identity(binary)).encode()).hexdigest())


def traffic_baseline(ref, env):
    if not hasattr(tarfile, "data_filter"):
        return dict(reason="Python 缺少 tarfile.data_filter")
    offline = dict(env, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="")
    commit = output("git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}", env=offline)
    if not re.fullmatch(r"[0-9a-f]{40}(?:[0-9a-f]{24})?", commit):
        return dict(reason="无法确认提交")
    for test in (*TRAFFIC_CALIBRATIONS, TRAFFIC_WINDOW):
        output("git", "grep", "-qE", rf"^func {test}\(", commit, "--", ":(glob)internal/relaygauge/*_test.go", env=offline)
    return dict(commit=commit)


def codex_version(binary):
    if not os.path.isabs(binary):
        return dict(reason="CLI 将在不同工作目录运行，请指定绝对路径")
    text = output(binary, "--version").removeprefix("codex-cli ")
    version = re.fullmatch(r"(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
                           r"(?:-([\w-]+(?:\.[\w-]+)*))?(?:\+[\w-]+(?:\.[\w-]+)*)?", text, re.ASCII)
    if not version or "_" in text:
        return dict(reason="无法核实 CLI 版本")
    release = tuple(map(int, version.groups()[:3]))
    prerelease = version[4]
    if prerelease and any(part.isdigit() and len(part) > 1 and part.startswith("0") for part in prerelease.split(".")):
        return dict(reason="无效的 CLI 预发布版本")
    if release < (0, 179, 0) or (release == (0, 179, 0) and prerelease):
        return dict(reason="CLI 版本过低")
    return dict(version=".".join(version.groups()[:3]), prerelease=bool(prerelease))


def workbench(binary, digest_required):
    if not binary:
        return dict(reason="A/B 需成对提供，LEGACY 也需要 A/B")
    if os.sep in binary:
        path = Path("internal/relaygauge") / binary
    elif digest_required:
        return dict(reason="升级校验需要可直接读取的程序路径")
    else:
        path = Path(shutil.which(binary) or ".")
    if not path.is_file() or not os.access(path, os.R_OK | os.X_OK):
        return dict(reason="程序不存在、不可读或不可执行")
    return {}


def backup_directory(directory):
    if not directory:
        return dict(storage="test_temp")
    parent = (Path("internal/relaygauge") / directory).resolve(strict=True)
    if parent.is_relative_to(Path.cwd()) or parent.stat().st_mode & 0o077:
        return dict(reason="需要仓库外的私有备份目录")
    with tempfile.TemporaryDirectory(dir=parent) as root:
        sample = Path(root) / "probe"
        sample.write_bytes(b"probe")
        if sample.read_bytes() != b"probe":
            return dict(reason="备份目录无法读写")
    return dict(storage="private")


def upgrade_probes(env):
    binaries = {name: env.get("PELICAN_TEST_WORKBENCH_" + name) for name in WORKBENCHES}
    legacy = bool(binaries["LEGACY"])
    paired = legacy or binaries["A"] or binaries["B"]
    for name, binary in binaries.items():
        if binary or (paired and name in ("A", "B")):
            digest = legacy and name in ("A", "B", "LEGACY")
            hint = f"请核对 PELICAN_TEST_WORKBENCH_{name}，使用可读可执行的本地程序路径"
            yield "workbench_" + name.lower(), partial(workbench, binary, digest), hint
    if legacy:
        hint = "请为 PELICAN_TEST_BACKUP_DIR 准备仓库外的私有可写目录，或省略以使用临时目录"
        yield "backup", partial(backup_directory, env.get("PELICAN_TEST_BACKUP_DIR")), hint
        yield "mysqldump", partial(mysql_version, "mysqldump"), "升级恢复演练需准备 MySQL 8+ 的 mysqldump"


def gitleaks(documentation_only):
    from security_hooks import load_scanner, tool_status
    status = tool_status(os.environ)
    reasons = {"missing": "找不到 Gitleaks", "wrong-version": "Gitleaks 版本不符", "unavailable": "无法运行 Gitleaks"}
    if status != "ok":
        return dict(reason=reasons[status])
    details = dict(version="8.30.1")
    if documentation_only:
        scanner = load_scanner()
        if not scanner:
            return dict(reason="无法核实扫描器")
        rules, review = scanner["private_rules"]()
        data = json.dumps(([rule.decode() for rule in rules], review)).encode()
        details["rules_digest"] = hashlib.sha256(data).hexdigest()
    return details


def mysql_version(tool):
    offline = dict(os.environ, MYSQL_TEST_LOGIN_FILE="/dev/null/.mylogin.cnf")
    text = output(tool, "--no-defaults", "--version", env=offline)
    version = re.search(rf"\b{tool}\s+Ver\s+(\d+\.\d+\.\d+)", text)
    if not version or "MariaDB" in text or int(version[1].split(".")[0]) < 8:
        return dict(reason="未识别到兼容的 MySQL 程序")
    return dict(version=version[1])


UPGRADE_TEST = "TestDeployLocalUpgradeMySQL"
UPGRADE_FIXTURE = "internal/relaygauge/deploy_local_upgrade_mysql_test.go"
UPGRADE_CASES = {UPGRADE_TEST: UPGRADE_FIXTURE,
                 "TestDeployLocalUpgradeGrantsMySQL": "internal/relaygauge/deploy_local_grants_mysql_test.go"}


def upgrade_tests(args, selection, ci, source):
    if args.mode == "mysql-repeat":
        return UPGRADE_CASES.keys() & {args.test}
    if ci:
        return UPGRADE_CASES.keys() & set(ci.get("test_filters", {}).get(TRAFFIC_PACKAGE, ()))
    if args.mode == "affected":
        pattern = selection.get("go_filters", {}).get(TRAFFIC_PACKAGE)
        if pattern is None:
            return set()
    elif args.mode in ("full", "disk", "race"):
        pattern = ""
    else:
        return set()
    return {name for name, path in UPGRADE_CASES.items()
            if re.search(pattern, name) and (path in source if source is not None else Path(path).is_file())}


def upgrade_path(version, source=None):
    # 与被测版本一起判定。旧测试只在 8.0 转接，生产入口迁移后两版直接执行。
    def read(path):
        return source.read(path) if source is not None else Path(path).read_text()
    deploy = read("deploy/deploy-local.sh")
    isolated = "MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf" in deploy
    if version.startswith("8.0.") and "FIXTURE_MYSQL=" in read(UPGRADE_FIXTURE):
        return "test_adapter", False, False
    return "direct", not (isolated and version.startswith("8.0.")), isolated


def mysql_upgrade():
    # 空配置和隔离环境。--version 在解析选项后退出，不读取本机登录文件或建立连接。
    offline = dict(HOME="/dev/null", MYSQL_TEST_LOGIN_FILE="/dev/null/.mylogin.cnf")
    client = shutil.which("mysql")
    if not client:
        return dict(reason="client_missing")

    def check(*flags):
        return subprocess.run([client, *flags, "--version"], env=offline, capture_output=True)

    probe = check("--no-defaults")
    version = re.search(rb"(?:^|/)mysql\s+Ver\s+([0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3})\b", probe.stdout)
    if probe.returncode or not version or b"MariaDB" in probe.stdout:
        return dict(reason="client_unverified", exit_code=probe.returncode)
    version = version[1].decode()
    path, login_flag, isolated = upgrade_path(version)
    details = dict(version=version, path=path)
    if isolated and not version.startswith(("8.0.", "8.4.")):
        return dict(details, reason="client_incompatible")
    flags = ["--no-login-paths"] if login_flag else []
    if isolated and flags:
        probe = check("--no-defaults", *flags)
        if probe.returncode:
            return dict(details, reason="client_incompatible", exit_code=probe.returncode)
    probe = check("--defaults-file=/dev/null", *flags, "--batch", "--skip-column-names", "--silent")
    details["exit_code"] = probe.returncode
    if probe.returncode or version.encode() not in probe.stdout:
        details["reason"] = "client_incompatible"
    return details


def mysql_editor(root):
    editor = shutil.which("mysql_config_editor")
    if not editor:
        return dict(reason="editor_missing")
    login = Path(root) / ".mylogin.cnf"
    probe = subprocess.run([editor, "set", "--login-path=client", "--user=upgrade_fixture"],
                           env=dict(HOME=root, MYSQL_TEST_LOGIN_FILE=str(login)), capture_output=True)
    if probe.returncode:
        return dict(reason="editor_set_failed", exit_code=probe.returncode)
    if login.is_symlink() or not login.is_file() or not login.stat().st_size:
        return dict(reason="editor_file_unverified", exit_code=0)
    return dict(exit_code=0)


def mysql_storage(disk):
    parent, storage = storage_root(disk)
    with tempfile.TemporaryDirectory(dir=parent) as directory:
        sample = Path(directory) / "probe"
        sample.touch(mode=0o700)
        if not os.access(sample, os.W_OK | os.X_OK):
            return dict(reason="临时目录不可写或不可执行")
    return dict(storage=storage)


def mysql_identity():
    if os.getuid() == 0:
        return dict(reason="数据库测试不能以 root 运行")
    descriptor = pidfd_call("pidfd_open", os.getpid(), 0)
    try:
        pidfd_call("pidfd_send_signal", descriptor, 0, None, 0)
    finally:
        os.close(descriptor)
    status = Path("/proc/self/status").read_text().splitlines()
    if f"PPid:\t{os.getppid()}" not in status or not Path("/proc/self/cmdline").read_bytes():
        return dict(reason="无法核实本轮进程身份")
    first, second = socket.socketpair()
    with first, second:
        if first.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED) != os.getpid():
            return dict(reason="无法核实 socket 对端")
    return {}


def available_memory():
    # Linux 可回收缓存计入 MemAvailable。若在受限容器中运行，还要考虑本组限额。
    info = Path("/proc/meminfo").read_text()
    available = int(re.search(r"^MemAvailable:\s+(\d+) kB", info, re.MULTILINE)[1]) * 1024
    group = Path("/sys/fs/cgroup")
    if (group / "memory.max").is_file():
        maximum = (group / "memory.max").read_text().strip()
        if maximum != "max":
            available = min(available, int(maximum) - int((group / "memory.current").read_text()))
    return available


PLAYWRIGHT_HINT = ("请激活本树兼容环境。仅当 .venv 不存在且已有 uv 缓存时可离线创建："
                   "test ! -e .venv && test ! -L .venv && uv venv --offline .venv && "
                   "uv pip install --offline --python .venv/bin/python -r requirements.txt。"
                   "重跑原预检，见 docs/test-environment.md#当前-python-无法加载-playwright")
CHROMIUM_HINT = ("请核对配套 Chromium 缓存和系统库。仅在允许联网且缺少浏览器时，"
                 "在已激活的本树环境运行 python3 -m playwright install --no-shell chromium。"
                 "重跑原预检，见 docs/test-environment.md#浏览器自动验收")
MANAGED_HINT = ("请维护者运行 python3 -I -B scripts/resource_dependencies.py path，"
                "再将 path 改为 browser-path，按 docs/resource-management.md#共享工具 "
                "核对受控版本和配套 Chromium 后重跑原预检")


def chromium(root):
    from importlib.metadata import version
    from resource_dependencies import DependencyError, validate_browser

    try:
        validate_browser()
    except DependencyError as error:
        return dict(reason=str(error), hint=MANAGED_HINT)

    if available_memory() < 1024**3:
        return dict(reason="浏览器和临时数据库可用内存不足 1 GiB，请延后本任务或减少并发")
    pin = re.search(r"^playwright==(\d+\.\d+\.\d+)$", Path("requirements.txt").read_text(), re.MULTILINE)
    try:
        if not pin or version("playwright") != pin[1]:
            return dict(reason="Playwright 版本与 requirements.txt 不符", hint=PLAYWRIGHT_HINT)
        from playwright.sync_api import sync_playwright
    except Exception:
        return dict(reason="当前 Python 无法加载 Playwright", hint=PLAYWRIGHT_HINT)
    os.environ["TMPDIR"] = tempfile.tempdir = root
    try:
        return launch_chromium(sync_playwright, root, pin[1])
    except Exception:
        return dict(reason="Chromium 不可用，启动、空白页检查或关闭失败", playwright_version=pin[1])


def launch_chromium(sync_playwright, root, version):
    with sync_playwright() as playwright:
        context = playwright.chromium.launch_persistent_context(
            Path(root) / "profile", channel="chromium", headless=True,
            args=["--no-proxy-server", "--disable-background-networking", "--host-resolver-rules=MAP * ~NOTFOUND"],
        )
        try:
            page = context.new_page()
            if page.url != "about:blank":
                return dict(reason="未打开空白页")
            page.close()
            browser = context.browser.version
            if not re.fullmatch(r"\d+(?:\.\d+){3}", browser):
                return dict(reason="无法确认 Chromium 版本")
            return dict(playwright_version=version, version=browser, channel="chromium")
        finally:
            context.close()


# systemctl, mysql, mysqldump, curl, ss, pgrep and go are synthetic fixtures.
DEPLOY_TOOLS = ("bash", "flock", "timeout", "awk", "sha256sum", "date", "install", "mktemp", "mkfifo", "cmp",
                "chmod", "cp", "mkdir", "mv", "rm", "cat", "touch", "find", "grep", "tail", "wc", "paste", "sleep")


def deploy_tools():
    missing = [tool for tool in DEPLOY_TOOLS if not shutil.which(tool)]
    if missing:
        return dict(reason="缺少模拟部署工具：" + "、".join(missing))
    if not output("timeout", "-k", "1s", "2s", "date", "+%s%3N").isdigit():
        return dict(reason="模拟部署需要支持毫秒计时的 date 和支持 -k 的 timeout")
    return {}


def probes(args, selection, env, *, ci=None, source=None):
    plan = scope(args.mode, selection)
    yield "python", python_version, "请使用 Python 3.9+ 并补齐标准库"
    yield "git", git_version, "请在 PATH 中准备 Git（选测和编排器自测）"
    if selection and selection.get("deploy_local"):
        yield "deploy_tools", deploy_tools, "请在 PATH 中准备 coreutils、flock 等模拟部署依赖"
    if selection and (selection.get("documentation_only") or GITLEAKS_SUITES.keys() & set(selection["python_tests"])):
        yield "gitleaks", partial(gitleaks, selection.get("documentation_only")), "请按 docs/deployment.md 核对 Gitleaks 8.30.1 和扫描规则"
    if plan["node"]:
        yield "node", node_version, "请在 PATH 中准备支持 --test --test-reporter=tap 和 node:test 的 Node"
    if plan["go"]:
        offline = dict(env, GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
        check_workspace = args.mode == "affected" and getattr(args, "formal", False)
        yield "go", partial(go_version, offline, check_workspace), "请准备满足 go.mod 的本地 Go 工具链"
        if args.mode == "race" or (selection and selection.get("race_filters")):
            yield "cgo", partial(cgo, offline), "请核对 go env CGO_ENABLED，race 需要启用 cgo"
            yield "cc", partial(compiler, offline), "请为 go env CC 配置可用的 C 编译器"
    if plan["needs_mysql"]:
        for tool in ("mysqld", "mysql"):
            yield tool, partial(mysql_version, tool), f"请在 PATH 中准备 MySQL 8+ 的 {tool}"
        selected = upgrade_tests(args, selection, ci, source)
        if selected:
            yield "mysql_upgrade", mysql_upgrade, "请核对本机升级测试所需的 MySQL 客户端版本和登录隔离参数"
        if UPGRADE_TEST in selected:
            fixture = source.read(UPGRADE_FIXTURE) if source is not None else Path(UPGRADE_FIXTURE).read_text()
            if 'exec.Command("mysql_config_editor"' in fixture:
                yield "mysql_config_editor", mysql_editor, "请准备登录文件冲突测试所需的 mysql_config_editor"
        storage_hint = "请核对 stat、可写可执行且空闲 ≥ 1 GiB 的本地临时目录；disk 必须有磁盘"
        yield "mysql_storage", partial(mysql_storage, args.mode == "disk"), storage_hint
        yield "mysql_identity", mysql_identity, "请以普通用户运行，核对 Linux pidfd、/proc 和 SO_PEERCRED 支持"
    if args.mode == "db-traffic" and args.baseline is not None:
        yield "baseline", partial(traffic_baseline, args.baseline, env), "请指定含流量夹具的本地可信提交，并准备支持安全解包的 Python"
    if args.mode == "full" and env.get("RELAYGAUGE_TEST_CODEX"):
        hint = "请用 RELAYGAUGE_TEST_CODEX 指定已审核的 Codex CLI ≥ 0.179.0 原生二进制绝对路径，避开包装脚本；可用 cli-smoke 复查"
        yield "codex", partial(codex_version, env["RELAYGAUGE_TEST_CODEX"]), hint
    yield from upgrade_probes(env)
    if plan["accept"]:
        yield "chromium", chromium, CHROMIUM_HINT


def check(args, selection, env, report, cli_smoke):
    with child_scope(report, independent=True):
        run_probes(args, selection, env, report, cli_smoke)


def run_probes(args, selection, env, report, cli_smoke):
    from resource_dependencies import FILTERED, environment_kind

    kind = environment_kind()
    label = {"managed": "受控环境", "worktree": "工作树内虚拟环境", "system": "系统环境", "external": "外部虚拟环境"}[kind]
    results = report["preflight"] = {}
    for name, probe, hint in probes(args, selection, env, ci=report.get("ci")):
        started = time.monotonic()
        if name in ("chromium", "mysql_config_editor"):
            with tempfile.TemporaryDirectory(prefix="rg-preflight-") as root:
                details = isolated(lambda: probe(root), 15 if name == "chromium" else 5, env)
            if os.path.lexists(root):
                details = dict(reason="未确认临时预检配置清理")
            else:
                details["cleanup"] = "pass"
        else:
            details = isolated(probe, 5, env)
        # 窄测自带构建超时和后代回收，不套用普通版本探测的 5 秒上限。
        if name == "codex" and "reason" not in details:
            if results["go"]["status"] != "pass":
                details.update(smoke="not_run", reason="Go 预检未通过，无法运行 CLI 窄测")
            else:
                try:
                    cli_smoke(env["RELAYGAUGE_TEST_CODEX"], report)
                    details["smoke"] = "pass"
                except RuntimeError as error:
                    details.update(smoke="fail", reason=str(error))
        status = "fail" if "reason" in details else "pass"
        reason = details.pop("reason", "可用")
        hint = details.pop("hint", hint)
        if name == "python":
            details["environment"] = kind
        if name in ("python", "chromium") and status == "fail":
            if not (kind == "managed" and reason.startswith("受控")):
                reason = f"{label}，{reason}"
            if os.environ.get(FILTERED) == "1":
                reason += "，已按隔离规则过滤工作树外的虚拟环境"
            if name == "chromium" and kind == "managed":
                hint = MANAGED_HINT
        duration = round(time.monotonic() - started, 3)
        results[name] = dict(status=status, reason=reason, hint=hint, duration_seconds=duration, **details)
        message = f"预检 {name}: {status} ({duration:.3f}s) {reason}"
        if name == "python" and status == "pass":
            message += f"（{label}）"
        if name == "mysql_config_editor":
            message += f" exit_code={results[name].setdefault('exit_code', 'unknown')}"
        if name == "mysql_upgrade":
            entry = results[name]
            entry["phase"] = "client_preflight"
            for key in ("phase", "version", "path", "exit_code"):
                message += f" {key}={entry.setdefault(key, 'unknown')}"
        print(message + (f"；{hint}" if status == "fail" else ""), flush=True)
    if any(item["status"] != "pass" for item in results.values()):
        raise RuntimeError("环境预检失败，未进入正式测试阶段")
