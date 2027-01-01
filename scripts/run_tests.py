"""RelayGauge 测试入口。数据库测试只使用本轮独占的私有临时 MySQL 实例。"""

from datetime import datetime, timezone
import http.client
from collections import Counter, defaultdict
from contextlib import ExitStack, contextmanager, nullcontext, suppress
from concurrent.futures import ThreadPoolExecutor, as_completed
import json
import os
from pathlib import Path
import platform
import re
import secrets
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time

import db_traffic
import mysql_repeat
import resource_go
import resource_manager
import runner_coordination
import runner_docs
import runner_evidence as evidence
import runner_frontend
import runner_node
import runner_preflight
from check_mysql_faults import FaultCode, verify_receipt, verify_self_tests, verify_ci_self_tests
from exec_test_mysql import INTERRUPTS, SHUTDOWN, child_scope, defer_interrupts, pidfd_call, storage_root
from test_manifest import (CI_ROLES, BROWSER_SCENARIOS, CATALOG_FILTER, COMMAND_PREFLIGHT, COMMAND_SMOKE, DATABASE_TESTS_WITHOUT_SUFFIX,
                           ENDPOINT_FILTER, FEATURE_MAP_DOCUMENTS, GO_CONSUMERS, STORE_CASES, TRAFFIC_FILTER,
                           PYTHON_SUITES, SKILL_SUITE, TEST_DOMAINS, TRAFFIC_GO_PACKAGE, TRAFFIC_PACKAGE, TRAFFIC_VIEWS, TRAFFIC_WINDOW,
                           browser_scenarios, self_test_cases, classify_go_path, framework_cases, go_command, go_packages, single_browser,
                           python_suites_for, verify_python_suites)

FILTERS = {domain["name"]: domain["regex"] for domain in TEST_DOMAINS if domain.get("regex")}
ADMIN = "relaygauge_test_admin"
WORKSPACE = evidence.WORKSPACE
CLI_SMOKE_TIMEOUT = 180


def timestamp():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


@contextmanager
def measured_stage(report, name):
    if "checkpoints" in report and name not in ("orchestrator", "mysql_cleanup"):
        evidence.checkpoint(report, name)
    stage = {"name": name, "started_at": timestamp(), "status": "running"}
    stage_started = time.monotonic()
    report.setdefault("stages", []).append(stage)
    try:
        yield
    except KeyboardInterrupt:
        stage["status"] = "interrupted"
        raise
    except BaseException:
        stage["status"] = "fail"
        raise
    else:
        stage["status"] = "pass"
    finally:
        stage["finished_at"] = timestamp()
        stage["duration_seconds"] = round(time.monotonic() - stage_started, 3)


def git_changed_files(base, head=None):
    # 不能只看工作区净差异：暂存后还原、改名两端也影响选测。
    env = test_environment(os.environ, "affected")

    def paths(*args):
        return evidence.git(*args, env=env).split("\0")

    diff = ("--name-only", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "-z",
            "--end-of-options", base)
    try:
        files = set(paths("diff", *diff, "--"))
        files.update(paths("diff", "--cached", *diff, "--"))
        if head and head != base:
            files.update(paths("diff", *diff, head, "--"))
        files.update(paths("ls-files", "--others", "--exclude-standard", "-z"))
    except RuntimeError:
        raise RuntimeError("无法取得选测范围，请核对 Git、本地仓库和 --base") from None
    return sorted(files - {""})


def join_test_regex(parts):
    unique = sorted({part for part in parts if part})
    return "|".join(unique) if unique else None


def ranking_scale_log(test, output):
    return test == "TestGroupRankingsScaleMySQL" and "ranking_perf " in output


def go_companion_test_names(path, snapshot=None):
    """Return tests from a same-stem Go test file, or None if no safe target exists."""
    source = Path(path)
    if source.name.endswith("_test.go"):
        test_file = source
    else:
        test_file = source.with_name(source.stem + "_test.go")
    if not (test_file.is_file() if snapshot is None else str(test_file) in snapshot):
        return None
    text = test_file.read_text(encoding="utf-8") if snapshot is None else snapshot.read(str(test_file))
    names = sorted(set(evidence.GO_TEST.findall(text)) - {"TestMain"})
    return (str(test_file), names) if names else None


def concurrency_risk(path, source):
    if re.search(r"(?:^|_)(?:concurrent|shared|worker|background|scheduler|queue|transaction|lock)(?:_|\.)", Path(path).name):
        return True
    if not (Path(path).is_file() if source is None else path in source):
        return False
    text = Path(path).read_text(encoding="utf-8") if source is None else source.read(path)
    return bool(re.search(r"\bgo\s+\w+|\b(?:sync|atomic)\.|\bchan\b|\.(?:R?Lock|BeginTx|Begin)\(|\bFOR UPDATE\b", text))


def affected_selection(paths, source=None):
    go_patterns = defaultdict(set)
    race_patterns = defaultdict(set)
    python_tests = set()
    framework = set()
    node_suites = {}
    browser_scenarios = set()
    selection = {
        "paths": paths, "node": False, "go": False, "needs_mysql": False,
        "go_packages": set(), "go_regex": [], "go_test_files": set(),
        "node_files": set(), "node_all": False, "reasons": [], "full": False,
        "tooling": False, "accept": False, "framework_tests": [], "gaps": [], "frontend_static": set(),
    }

    def reason(message):
        if message not in selection["reasons"]:
            selection["reasons"].append(message)

    def add_go(package, pattern="", *, mysql=False, race=False):
        # 空筛选只扩大当前包。不同来源的数据库需求只累加。
        go_patterns[package].add(pattern)
        if race:
            race_patterns[package].add(pattern)
            reason(f"{path} 涉及并发、共享状态或锁 → {package} 定向 -race")
        selection["go"] = True
        selection["needs_mysql"] |= mysql

    for raw_path in paths:
        path = raw_path.replace("\\", "/")
        scenarios = runner_frontend.browser_scenarios(path)
        if scenarios:
            browser_scenarios.update(scenarios)
            reason(f"{path} → 浏览器场景 " + "、".join(sorted(scenarios)))
        suites = python_suites_for(path, source)
        cases = framework_cases(path)
        if cases:
            framework.update(cases)
            reason(f"{path} → 编排器定向自测，含临时仓库选测和真实入口冒烟")
        if not (cases or suites or scenarios) and path.startswith("scripts/"):
            module = Path(path).stem.replace("-", "_")
            suites = {name for name in PYTHON_SUITES if module == Path(name).stem.removeprefix("test_")}
            if not suites:
                suites = {name for name in PYTHON_SUITES
                          if module.startswith(Path(name).stem.removeprefix("test_") + "_")}
            if suites:
                reason(f"{path} 未登记依赖 → 扩至同名或同模块 Python 专项")
                selection["gaps"].append(f"{path} 未登记专项依赖，需确认相关行为覆盖")
        if suites:
            for suite in sorted(suites):
                reason(f"{path} → Python 专项 {suite}")
            python_tests.update(suites)
        if path.startswith(("web/", "browser-extension/")):
            runner_frontend.select_asset(path, source, node_suites, selection, reason, scenarios)
            continue
        if (path.startswith("scripts/") and path.endswith((".py", ".sh"))
                and (path in source if source is not None else Path(path).is_file())):
            selection["tooling"] = True
            reason("辅助脚本改动 → 改动脚本语法检查")
        if path.startswith("deploy/"):
            selection["deploy_local"] = "deploy/test-deploy-local.sh"
            reason("部署文件改动 → 本机模拟部署与回滚回归")
            if "ranking" in path or path.endswith(".sql"):
                add_go(TRAFFIC_PACKAGE, FILTERS["billing"], mysql=True)
                reason("数据库/排名部署脚本改动 → billing 专项")
            continue
        if path in {"go.mod", "go.sum"}:
            for command, (package, pattern) in COMMAND_SMOKE.items():
                add_go(command)
                add_go(package, pattern)
            reason(f"{path} → 编译 Go 入口并运行各业务包冒烟用例")
            selection["gaps"].append(f"{path} 依赖影响可能跨包，完整回归由 CI 覆盖")
            continue
        if path.startswith("cmd/") and path.endswith(".go"):
            command = "./" + str(Path(path).parent)
            add_go(command)
            if command in COMMAND_SMOKE:
                package, _ = COMMAND_SMOKE[command]
                if command == "./cmd/relaygauge":
                    add_go(package, COMMAND_PREFLIGHT, mysql=True)
                else:
                    add_go(package)
                reason(f"{path} → 编译入口和 {package} 关联测试")
            else:
                reason(f"{path} → 入口包测试")
            continue
        embedded_catalog = path in {"internal/responses/catalog/models.json", "internal/responses/catalog/astra.json"}
        if not (path.startswith("internal/") and path.endswith(".go") or embedded_catalog):
            if not (cases or suites or scenarios):
                selection["gaps"].append(f"{path} 无对应的同名、模块或包测试，行为未验证")
            continue
        package = "./" + str(Path(path).parent)
        domain = classify_go_path(path)
        target = None if embedded_catalog else go_companion_test_names(path, source)
        race = not embedded_catalog and concurrency_risk(path, source)
        if package == "./internal/dbtraffic":
            add_go(TRAFFIC_PACKAGE, TRAFFIC_FILTER, mysql=True)
            reason(f"{path} → MySQL 流量校准")
        store_cases = STORE_CASES.get(Path(path).name) if package == TRAFFIC_PACKAGE else None
        if store_cases:
            add_go(package, "^Test(" + store_cases + ")$", mysql=True, race=race)
            reason(f"{path} → 存储关联 MySQL 测试")
        if target:
            test_file, names = target
            race |= any(re.search(r"Concurrent|Shared|Background|Transaction|Lock(?:[A-Z]|$)", name) for name in names)
            selection["go_test_files"].add(test_file)
            mysql = package == TRAFFIC_PACKAGE and any(
                name.endswith("MySQL") or name in DATABASE_TESTS_WITHOUT_SUFFIX for name in names)
            add_go(package, "^(" + "|".join(re.escape(name) for name in names) + ")$", mysql=mysql, race=race)
            reason(f"{path} → 同名 Go 测试 {test_file}（{len(names)} 个顶层用例）")
        elif store_cases:
            continue
        elif package == TRAFFIC_PACKAGE:
            if domain and domain.get("regex"):
                add_go(package, domain["regex"], mysql=bool(domain.get("mysql")), race=race)
                reason(f"{path} 无同名测试文件 → {domain['name']} 测试域专项")
            else:
                add_go(package, mysql=True, race=race)
                reason(f"{path} 无法细分 → 带临时 MySQL 的 relaygauge 全包测试")
        elif path == "internal/openai/endpoint.go":
            add_go(package, ENDPOINT_FILTER, race=race)
            reason(f"{path} → 对话和模型端点测试")
        elif package in GO_CONSUMERS:
            for consumer in GO_CONSUMERS[package]:
                add_go(consumer, race=race)
            reason(f"{path} 无同名测试 → 调用方包测试")
        elif embedded_catalog:
            add_go("./internal/responses", CATALOG_FILTER)
            reason(f"{path} → responses 模型目录、能力和展示测试")
        else:
            add_go(package, race=race)
            reason(f"{path} 无同名测试 → {package} 包测试")

    selection["browser_scenarios"] = sorted(browser_scenarios)
    selection["accept"] = bool(browser_scenarios)
    if selection["accept"] and not any(re.search(pattern, WORKSPACE) for pattern in go_patterns.get(TRAFFIC_PACKAGE, ())):
        add_go(TRAFFIC_PACKAGE, f"^{WORKSPACE}$", mysql=True)
    filters = {package: "" if "" in parts else join_test_regex(parts) for package, parts in sorted(go_patterns.items())}
    selection["go_filters"] = filters
    selection["race_filters"] = {package: "" if "" in parts else join_test_regex(parts)
                                 for package, parts in sorted(race_patterns.items())}
    selection["go_packages"] = set(filters)
    if len(filters) == 1:
        selection["go_regex"] = list(filter(None, filters.values()))
    selection["go_test_files"] = {file for file in selection["go_test_files"] if filters.get("./" + str(Path(file).parent))}
    selection["framework_tests"] = sorted(framework)
    selection["python_tests"] = sorted(python_tests)
    return selection


def mysql(env, sql, bootstrap=False):
    user = "root" if bootstrap else env["PELICAN_TEST_MYSQL_USER"]
    password = "" if bootstrap else env["PELICAN_TEST_MYSQL_PASSWORD"]
    return subprocess.run(
        ["mysql", "--no-defaults", "--protocol=socket", "-BN",
         "--connect-timeout=3", "-S", env["PELICAN_TEST_MYSQL_SOCKET"], "-u", user],
        input=sql, text=True, stdout=subprocess.PIPE, check=True, timeout=10,
        stderr=subprocess.DEVNULL if env.get("RELAYGAUGE_TEST_DIAGNOSTIC") else None,
        # MySQL 8.0 still reads .mylogin.cnf with --no-defaults and lacks
        # --no-login-paths. Use a path that cannot contain a login file.
        env={**env, "MYSQL_TEST_LOGIN_FILE": "/dev/null/.mylogin.cnf", "MYSQL_PWD": password},
    ).stdout.strip()


def check_socket(path, pid):
    # A forwarded socket can also be a local file. Verify the listening process.
    with socket.socket(socket.AF_UNIX) as conn:
        conn.connect(path)
        peer, _, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if pid <= 0 or peer != pid:
        raise RuntimeError("socket 未连接本次启动的 mysqld")


def snapshot(env, datadir, pid):
    path = env["PELICAN_TEST_MYSQL_SOCKET"]
    if env["PELICAN_TEST_MYSQL_USER"] != ADMIN or not env["PELICAN_TEST_MYSQL_PASSWORD"]:
        raise RuntimeError("需要专用测试账号")
    check_socket(path, pid)
    identity = mysql(env, "SELECT @@hostname, @@socket, @@server_uuid, CURRENT_USER(), @@datadir, @@skip_networking")
    host, server_socket, uuid, account, directory, offline = identity.split("\t")
    if (host != socket.gethostname() or not Path(path).samefile(server_socket) or not uuid
            or account != ADMIN + "@localhost" or Path(directory) != datadir or offline != "1"):
        raise RuntimeError("MySQL 测试实例身份异常")
    databases = mysql(env, "SHOW DATABASES").splitlines()
    for name in databases:
        if name not in ("information_schema", "mysql", "performance_schema", "sys") and not re.fullmatch(
                r"pelican_test_[0-9a-f]{16}", name):
            raise RuntimeError("实例包含非测试数据库，停止写入")
    accounts = mysql(env, "SELECT user, host FROM mysql.user ORDER BY user, host")
    return identity, sorted(databases), accounts


def create_table_seconds(env):
    # The disposable server has no other clients doing DDL. This timer is
    # part of store startup, not an additional interval to add to it.
    value = mysql(env, """SELECT SUM_TIMER_WAIT FROM performance_schema.events_statements_summary_global_by_event_name
                         WHERE EVENT_NAME='statement/sql/create_table'""")
    return int(value) / 1e12 if value else 0


class GuardExited(RuntimeError):
    pass


class MySQLProcess:
    def __init__(self):
        self.reset()

    def reset(self):
        self.guard = None
        self.pid = None
        self.pidfd = None
        self.tail = b""
        self.recovered = False

    def shutdown_confirmed(self):
        if self.guard is None:
            return True
        status = self.guard.poll()
        return status is not None and (status == 0 or self.recovered)

    def receive_pid(self):
        if not select.select([self.guard.stdout], [], [], 10)[0]:
            raise RuntimeError("临时 MySQL PID 交接超时")
        identity = self.guard.stdout.readline()
        if not identity.strip().isdigit():
            raise RuntimeError("临时 MySQL 未启动")
        self.pid = int(identity)
        try:
            descriptor = pidfd_call("pidfd_open", self.pid, 0)
        except ProcessLookupError:
            return
        try:
            status = Path(f"/proc/{self.pid}/status").read_text()
            if f"PPid:\t{self.guard.pid}" in status.splitlines():
                self.pidfd = descriptor
        except (FileNotFoundError, ProcessLookupError):
            pass
        finally:
            if self.pidfd is None:
                os.close(descriptor)

    def recover_server(self):
        if self.pidfd is None:
            return
        with suppress(ProcessLookupError):
            pidfd_call("pidfd_send_signal", self.pidfd, signal.SIGKILL, None, 0)
        self.recovered = bool(select.select([self.pidfd], [], [], 10)[0])

    def terminate(self):
        with suppress(BrokenPipeError):
            os.write(self.guard.stdin.fileno(), SHUTDOWN)

    def stop(self, initializing):
        running = self.guard.poll() is None
        try:
            if self.pid is not None and not initializing and running:
                self.terminate()
                self.guard.wait(timeout=20)
        finally:
            self.guard.stdin.close()
            try:
                if self.guard.wait(timeout=10):
                    self.recover_server()
                    raise GuardExited("临时 MySQL 看护进程异常退出")
            except subprocess.TimeoutExpired:
                self.recover_server()
                if self.recovered:
                    self.guard.kill()
                else:
                    self.guard.send_signal(signal.SIGCONT)
                try:
                    self.guard.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    raise RuntimeError("临时 MySQL 看护进程未退出") from None
                raise RuntimeError("临时 MySQL 看护进程清理超时") from None
            result = self.guard.stdout.readline()
            self.tail = self.guard.stdout.read()
        if self.pid is None or (initializing and running):
            return
        if not result:
            raise RuntimeError("临时 MySQL 看护进程异常退出")
        status, requested = map(int, result.split())
        if initializing and status:
            raise subprocess.CalledProcessError(status, ["mysqld", "--initialize-insecure"])
        if not initializing and (not requested or status not in (0, -signal.SIGTERM)):
            raise RuntimeError(f"临时 MySQL 异常退出 ({status})")

    @contextmanager
    def run(self, args, env, initializing=False):
        launcher = Path(__file__).with_name("exec_test_mysql.py")
        command = [sys.executable, "-I", "-S", str(launcher), *args]
        self.reset()
        try:
            with defer_interrupts():
                self.guard = subprocess.Popen(command, env=env, start_new_session=True,
                                              stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                              stderr=subprocess.DEVNULL)
                self.receive_pid()
            yield self.guard
        finally:
            if self.guard is not None:
                with defer_interrupts(), self.guard.stdout:
                    try:
                        self.stop(initializing)
                    finally:
                        if self.pidfd is not None:
                            os.close(self.pidfd)
                            self.pidfd = None


def initialize_mysql(instance, args, env, storage):
    try:
        with instance.run([*args, "--initialize-insecure"], env, initializing=True) as guard:
            guard.wait(timeout=60)
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
        if storage == "tmpfs" and instance.shutdown_confirmed():
            return False
        raise
    return True


def remove_mysql_directory(work):
    try:
        shutil.rmtree(work)
    except PermissionError:
        # Go 被中断时没有机会恢复只读指纹包的权限。只操作本次私有树内的目录句柄。
        for _, _, _, fd in os.fwalk(work, follow_symlinks=False):
            mode = os.fstat(fd).st_mode
            if not mode & 0o200:
                os.fchmod(fd, (mode & 0o777) | 0o700)
        shutil.rmtree(work)
    if os.path.lexists(work):
        raise RuntimeError("临时 MySQL 目录残留")


@contextmanager
def temporary_mysql(env, disk, diagnostic=None):
    with mysql_attempt(env, disk, diagnostic) as current:
        if current is not None:
            yield current
            return
    print("mysqld 无法在 tmpfs 初始化，改用私有磁盘临时目录", file=sys.stderr)
    with mysql_attempt(env, True, diagnostic) as fallback:
        yield fallback


@contextmanager
def mysql_attempt(env, disk, diagnostic):
    parent, storage = storage_root(disk)
    instance = MySQLProcess()
    work = None
    try:
        try:
            with defer_interrupts():
                work = tempfile.mkdtemp(prefix="relaygauge-test-", dir=parent)
                if diagnostic is not None:
                    diagnostic['instance_removed'] = False
            root = Path(work)
            data = root / "data"
            data.mkdir()
        except OSError:
            if storage != "tmpfs":
                raise
            yield None
            return
        path = str(root / "mysql.sock")
        env["PELICAN_TEST_MYSQL_PASSWORD"] = secrets.token_hex(24)
        env.update(PELICAN_TEST_MYSQL_SOCKET=path, PELICAN_TEST_MYSQL_USER=ADMIN,
                   RELAYGAUGE_TEST_PARALLEL_DB="1", RELAYGAUGE_TEST_MYSQL_STORAGE=storage, TMPDIR=work)
        args = ["--no-defaults", f"--datadir={data}", f"--tmpdir={work}",
                f"--socket={path}", f"--pid-file={work}/mysqld.pid", "--secure-file-priv=NULL",
                "--skip-networking", "--mysqlx=OFF", "--log-error-verbosity=1"]
        if not initialize_mysql(instance, args, env, storage):
            yield None
            return
        with instance.run(args, env) as guard:
            deadline = time.monotonic() + 30
            while not Path(path).is_socket():
                if guard.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError("临时 MySQL 未就绪")
                time.sleep(0.05)
            check_socket(path, instance.pid)
            env["RELAYGAUGE_TEST_MYSQL_PID"] = str(instance.pid)
            mysql(env, f"""
                CREATE USER '{ADMIN}'@'localhost' IDENTIFIED BY '{env["PELICAN_TEST_MYSQL_PASSWORD"]}';
                GRANT ALL ON *.* TO '{ADMIN}'@'localhost' WITH GRANT OPTION;
                ALTER USER 'root'@'localhost' ACCOUNT LOCK;
            """, bootstrap=True)
            print(f"临时 MySQL 已启动，PID {instance.pid}，存储 {storage}", flush=True)
            yield data, instance.pid
    except Exception as error:
        codes = sorted(set(re.findall(rb"\bMY-\d{6}\b", instance.tail)))
        if codes:
            print("临时 MySQL 错误码:", b", ".join(codes).decode(), file=sys.stderr)
        if isinstance(error, subprocess.TimeoutExpired) and error.cmd == getattr(instance.guard, "args", None):
            raise subprocess.TimeoutExpired(["mysqld"], error.timeout) from None
        raise
    finally:
        with defer_interrupts():
            if not instance.shutdown_confirmed():
                raise RuntimeError("无法确认临时 MySQL 退出，保留本轮目录等待复核")
            if work:
                remove_mysql_directory(work)
                if diagnostic is not None:
                    diagnostic['instance_removed'] = True


def run_mysql_fault(phase, storage):
    with defer_interrupts(), tempfile.TemporaryDirectory() as work:
        path = Path(work) / "receipt.json"
        command = [sys.executable, "scripts/test_mysql_lifecycle.py", phase, "--receipt", str(path)]
        if storage == "tmpfs":
            command.append("--tmpfs")
        try:
            subprocess.run(command, env=test_environment(os.environ, "quick"), check=True)
        except subprocess.CalledProcessError as error:
            raise subprocess.CalledProcessError(error.returncode, ["MySQL 故障注入", phase]) from None
        try:
            receipt = json.loads(path.read_text())
        except (OSError, ValueError):
            raise RuntimeError(f"缺少有效的 MySQL 故障凭证: {phase}") from None
        verify_receipt(receipt, phase, storage)
        return receipt


def run_mysql_faults(report, env, data, pid, before):
    phases = ("initialize", "running", "guard")
    storage = report["mysql_storage"]
    report.update(mysql_faults=[], mysql_fault_evidence=[], mysql_fault_cleanup="unverified")
    ci = report.get("ci", {})
    parallel = (ci.get("role") == "full" and ci.get("executor") == 0
                and runner_preflight.available_memory() >= (len(phases) + 1) * 1024**3
                and shutil.disk_usage(data).free >= len(phases) * 1024**3)

    def check(phase):
        started = time.monotonic()
        try:
            receipt = run_mysql_fault(phase, storage)
        except subprocess.CalledProcessError as error:
            return None, error, round((time.monotonic() - started) * 1000)
        if snapshot(env, data, pid) != before:
            raise RuntimeError("故障注入影响了并行实例")
        return receipt, None, None

    with ExitStack() as stack:
        if parallel:
            # 各收割器仍是独立进程。线程继承中断屏蔽，失败也先等全部收割器退出。
            stack.enter_context(defer_interrupts())
            pool = stack.enter_context(ThreadPoolExecutor(max_workers=len(phases)))
            futures = [pool.submit(check, phase) for phase in phases]
            results = (future.result() for future in futures)
        else:
            results = map(check, phases)
        for phase, (receipt, error, elapsed) in zip(phases, results):
            if error is not None:
                report["mysql_fault_failure"] = dict(
                    phase=phase, code=FaultCode.from_exit(error.returncode).name, elapsed_ms=elapsed)
                raise error
            report["mysql_fault_evidence"].append(receipt)
            report["mysql_faults"].append(receipt["phase"])
    report["mysql_fault_cleanup"] = "pass"


@contextmanager
def database(mode, env, report, fault_tests=False, *, deadline=None):
    if mode == "quick":
        report["cleanup"] = "not_required"
        for key in list(env):
            if key.startswith(("PELICAN_TEST_", "RELAYGAUGE_TEST_")) or key == "RELAYGAUGE_LIVE_PRICE_TEST":
                del env[key]
        yield
        return
    if os.getuid() == 0:
        raise RuntimeError("请以普通用户运行数据库测试")
    report["cleanup"] = "unverified"
    report.update(mysql_identity="unverified", mysql_inventory="unverified")
    failure = None
    diagnostic = report.get('diagnostic')
    with measured_stage(report, "mysql_lifecycle"):
        instances = ExitStack()
        try:
            with measured_stage(report, "mysql_startup"), mysql_repeat.limit(deadline):
                instance = temporary_mysql(env, False, diagnostic) if diagnostic else temporary_mysql(env, mode == "disk")
                data, pid = instances.enter_context(instance)
                report["mysql_storage"] = env.get("RELAYGAUGE_TEST_MYSQL_STORAGE", "unknown")
            with mysql_repeat.limit(deadline):
                before = snapshot(env, data, pid)
            report["mysql_identity"] = "pass"

            def inventory():
                current = snapshot(env, data, pid)
                return dict(identity=current[0] == before[0], databases=current[1] == before[1],
                            accounts=current[2] == before[2])

            try:
                if fault_tests:
                    with measured_stage(report, "mysql_fault_tests"):
                        run_mysql_faults(report, env, data, pid, before)
                # 只调整已核验的临时内存实例，保留重做日志及刷盘策略。
                if mode in ("affected", "race") and report["mysql_storage"] == "tmpfs":
                    mysql(env, "SET GLOBAL innodb_log_writer_threads=OFF")
                yield inventory
            except (Exception, KeyboardInterrupt) as error:
                # Finish verification and instance teardown even on a test failure.
                failure = error
            if snapshot(env, data, pid) == before:
                report["mysql_inventory"] = "pass"
                print("MySQL 实例、库和账号清单复核通过")
            elif isinstance(failure, KeyboardInterrupt):
                print("测试已中断，正在回收整个临时实例", file=sys.stderr)
            else:
                raise RuntimeError("测试前后的实例、库或账号清单不一致，请检查本次残留") from failure
        except mysql_repeat.Deadline:
            if diagnostic and diagnostic.get('instance_removed'):
                report['cleanup'] = 'pass'
            raise
        finally:
            with defer_interrupts():
                if "mysql_storage" in report:
                    with measured_stage(report, "mysql_cleanup"):
                        instances.close()
                    if "checkpoints" in report:
                        evidence.checkpoint(report, "mysql_cleanup", stop=False)
                else:
                    instances.close()
    report["cleanup"] = report.get("mysql_fault_cleanup", "pass")
    if any(part.get("cleanup") != "pass" for part in report.get("mysql_partitions", [])[1:]):
        report["cleanup"] = "unverified"
    if failure is not None:
        raise failure


def test_environment(source, mode):
    allowed = set()
    if mode == "accept" and source.get("RELAYGAUGE_TEST_SSE_TIMINGS") == "1":
        allowed.add("RELAYGAUGE_TEST_SSE_TIMINGS")
    if mode not in ('quick', 'delivery'):
        allowed.update({"RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_ROWS", "RELAYGAUGE_RANKING_WRITES"})
    if mode == "full":
        allowed.update({"PELICAN_TEST_BACKUP_DIR", "RELAYGAUGE_TEST_CODEX"})
        allowed.update("PELICAN_TEST_WORKBENCH_" + name for name in runner_preflight.WORKBENCHES)
    env = {k: v for k, v in source.items() if (k in allowed or not k.startswith(("PELICAN_", "MYSQL_", "RELAYGAUGE_")))
           and k.lower() not in ("http_proxy", "https_proxy", "all_proxy", "no_proxy", "pythonoptimize")}
    env["GOFLAGS"] = ""
    env.pop("GORACE", None)
    env["TZ"] = "UTC"
    return env


@contextmanager
def local_upstream(env, mode):
    if not mode:
        yield
        return
    root = Path(env["TMPDIR"])
    binary = root / "test-upstream"
    child_env = {k: v for k, v in env.items() if not k.startswith(("PELICAN_", "RELAYGAUGE_"))}
    with resource_go.use(Path.cwd(), child_env) as fds:
        subprocess.run(["go", "build", "-trimpath", "-o", binary, "./cmd/test-upstream"],
                       env=child_env, pass_fds=fds, check=True)
    log = root / "upstream.log"
    with log.open("x") as stream:
        proc = subprocess.Popen([binary, "-listen", "127.0.0.1:0"], env=child_env, stderr=stream, start_new_session=True)
    try:
        deadline = time.monotonic() + 10
        while proc.poll() is None and time.monotonic() < deadline:
            line, sep, _ = log.read_text().partition("\n")
            if sep:
                entry = json.loads(line)
                address = entry.get("address", "")
                if entry.get("event") == "test_upstream.listening" and re.fullmatch(r"127\.0\.0\.1:[1-9]\d{0,4}", address):
                    break
                raise RuntimeError("模拟上游监听地址无效")
            time.sleep(0.05)
        else:
            raise RuntimeError("模拟上游启动失败")
        conn = http.client.HTTPConnection(address, timeout=3)
        try:
            conn.request("GET", "/healthz")
            if conn.getresponse().status != 200:
                raise RuntimeError("模拟上游健康检查失败")
        finally:
            conn.close()
        env.update(RELAYGAUGE_TEST_SESSION=mode, RELAYGAUGE_TEST_PYTHON=sys.executable,
                   RELAYGAUGE_TEST_UPSTREAM="http://" + address)
        print(f"本地模拟上游已启动 http://{address}", flush=True)
        yield
    finally:
        if proc.poll() is not None:
            raise RuntimeError("模拟上游意外退出")
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise


def unexpected_skips(tests, mode="full", inputs=()):
    return [name for name, result in tests.items() if result["status"] == "skip"
            and (not evidence.expected_skip(name, mode, inputs) or result.get("reason") == "unexpected_skip")]


def can_split_mysql(root):
    return (len(os.sched_getaffinity(0)) >= 4 and runner_preflight.available_memory() >= 4 * 1024**3
            and shutil.disk_usage(root).free >= 3 * 1024**3)


class GoProcesses:
    """在主线程接到中断时，取消已启动和尚在等待实例就绪的 Go 命令。"""

    def __init__(self, binary):
        self.binary = binary
        self.lock = threading.Lock()
        self.cancelled = False
        self.active = set()

    def start(self, command, **kwargs):
        from ci_go import SHARD_BINARY

        with self.lock:
            if self.cancelled:
                raise RuntimeError("分片已中断")
            argv = [self.binary if arg == SHARD_BINARY else arg for arg in command]
            kwargs["cwd"] = TRAFFIC_PACKAGE
            process = subprocess.Popen(argv, **kwargs)
            self.active.add(process)
            return process

    def unregister(self, process):
        with self.lock:
            self.active.discard(process)

    def cancel(self):
        with self.lock:
            self.cancelled = True
            for process in self.active:
                if process.poll() is None:
                    with suppress(ProcessLookupError):
                        os.killpg(process.pid, signal.SIGKILL)


def run_full_instances(args, env, report, groups):
    import ci_go

    started = time.monotonic()
    # 主实例的私有可执行目录在所有工作线程退出后才会清理。
    binary = Path(env["TMPDIR"]).resolve() / "shard.test"
    report["go_build"] = ci_go.build_command()
    try:
        subprocess.run(ci_go.build_command(binary), env=env, check=True)
    except subprocess.CalledProcessError:
        raise RuntimeError("分片 Go 测试编译失败") from None
    processes = GoProcesses(binary)
    parts = report["mysql_partitions"] = [{} for _ in groups]

    def run(index, names):
        part = parts[index]
        command = ci_go.instance_command(report["ci"], names)
        # 首组使用外层已完成身份核验的主实例。额外实例各自启动、复核和清理。
        child_env = test_environment(env, "full") if index else env.copy()
        if index:
            child_env.pop("TMPDIR", None)
            child_env["RELAYGAUGE_TEST_TIMINGS"] = "1"
        with (database("full", child_env, part) if index else nullcontext()):
            # 这些实例每个仅服务一个低并发 Go 进程。保留 redo 和原刷盘策略。
            mysql(child_env, "SET GLOBAL innodb_log_writer_threads=OFF")
            execute_go(command, args, child_env, None, part, processes=processes)

    with ThreadPoolExecutor(max_workers=len(groups)) as pool:
        try:
            futures = [pool.submit(run, i, group) for i, group in enumerate(groups)]
            for future in as_completed(futures):
                future.result()
        except BaseException:
            with defer_interrupts():
                processes.cancel()
                pool.shutdown(wait=True, cancel_futures=True)
            raise
    report.update(ci_go.merge_instances(parts), go_seconds=round(time.monotonic() - started, 3))


def run_go(args, env, selection, report):
    if args.mode != "quick":
        env["RELAYGAUGE_TEST_TIMINGS"] = "1"
    if "ci" in report and args.mode in ("quick", "full"):
        import ci_go
        groups = ci_go.instance_groups(report["ci"])
        if groups and can_split_mysql(env["TMPDIR"]):
            return run_full_instances(args, env, report, groups)
        commands = ci_go.commands(report["ci"])
        execute_go(commands[0], args, env, selection, report, remaining=commands[1:])
        return
    command = go_command(args.mode, args.parallel, fresh=args.mode != "quick" or report.get("formal"))
    if args.mode == "race":
        command.extend(["-race", db_traffic.race_view_overlay(Path(env["TMPDIR"]).resolve())])
        if "ci" in report:
            names = sorted({name for values in report["ci"].get("test_filters", {}).values() for name in values})
            if not names:
                raise RuntimeError("CI 竞态清单为空")
            command.extend(["-run", "^(" + "|".join(re.escape(name) for name in names) + ")$"])
    if args.mode in ("serve", "accept"):
        command.extend(["-run", f"^{WORKSPACE}$"])
    elif args.mode in FILTERS:
        command.extend(["-run", FILTERS[args.mode]])
    if args.shuffle:
        # affected 可能把同包拆成普通与竞态两次启动，统一指定可复现的顺序。
        command.append(f"-shuffle={secrets.randbits(63)}" if args.mode == "affected" else "-shuffle=on")
    if args.mode == "affected" and selection.get("go_filters"):
        commands = []
        races = selection.get("race_filters", {})
        for package, pattern in selection["go_filters"].items():
            skip = []
            if package in races:
                race = races[package]
                commands.append(command + ["-race"] + (["-run", race] if race else []) + [package])
                if race == pattern:
                    continue
                # 同包的低风险用例保留普通执行，交集只在 -race 下运行一次。
                skip = ["-skip", race]
            commands.append(command + (["-run", pattern] if pattern else []) + skip + [package])
        execute_go(commands[0], args, env, selection, report, remaining=commands[1:])
        try:
            evidence.verify_go(report, evidence.expected_go(args.mode, selection, None), report)
        except evidence.Rejected as error:
            raise RuntimeError(str(error)) from None
    else:
        command.extend(go_packages(args.mode, selection))
        execute_go(command, args, env, selection, report)


def go_events(proc, sampling):
    while True:
        try:
            line = next(proc.stdout, None)
        except KeyboardInterrupt as error:
            if sampling and proc.poll() is None:
                raise db_traffic.SamplingInterrupted from error
            raise
        if line is None:
            return
        event = json.loads(line)
        if sampling and (event['Action'] in ('pass', 'skip', 'fail', 'build-fail')
                         or 'DB_TRAFFIC ' in event.get('Output', '')):
            sampling = False
        yield event


def go_command_events(commands, args, env, report, compiled_test, compiled_cwd, processes):
    diagnostic = args.mode == "mysql-repeat"
    for command in commands:
        if not compiled_test:
            print(" ".join("-overlay=<views>" if arg.startswith("-overlay=") else arg for arg in command), flush=True)
        expected_seed = next((arg.split("=")[1] for arg in command if str(arg).startswith("-shuffle=")), None)
        ran_test = seed_seen = False
        child_env = env
        if args.mode == "affected" and command[-1] not in (TRAFFIC_PACKAGE, "./..."):
            child_env = env.copy()
            child_env.pop("RELAYGAUGE_TEST_SESSION", None)
        start = processes.start if processes is not None else subprocess.Popen
        with resource_go.use(Path.cwd(), child_env, "ci" not in report) as fds:
            proc = start(command, env=child_env, stdout=subprocess.PIPE, text=True, start_new_session=True,
                         pass_fds=fds, stderr=subprocess.DEVNULL if diagnostic else None,
                         cwd=(compiled_cwd or TRAFFIC_PACKAGE) if compiled_test else None)
        try:
            if "go_commands" in report:
                report["go_commands"].append(command)
            for event in go_events(proc, compiled_test in (TRAFFIC_WINDOW, TRAFFIC_VIEWS)):
                test = event.get("Test", "")
                if args.mode == "affected" and expected_seed and not test:
                    seed_seen |= event.get("Output", "").strip() == f"-test.shuffle {expected_seed}"
                if ((args.mode == "affected" or (args.mode == "race" and "ci" in report))
                        and event["Action"] == "run" and test and "/" not in test):
                    ran_test = True
                    if "-race" in command:
                        report.setdefault("race_started", []).append(event["Package"] + "/" + test)
                yield event
            status = proc.wait()
            if not status and ran_test and expected_seed and not seed_seen:
                raise RuntimeError("Go 进程未回显指定的洗牌种子")
        finally:
            if processes is not None:
                processes.unregister(proc)
            if diagnostic and proc.returncode is None:
                with suppress(ProcessLookupError):
                    os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
            if proc.poll() is None:
                if args.mode == "serve" and (Path(env["TMPDIR"]) / "workspace").is_dir():
                    (Path(env["TMPDIR"]) / "workspace" / "stop").touch()
                else:
                    with suppress(ProcessLookupError):
                        os.killpg(proc.pid, signal.SIGTERM)
                try:
                    # Keep draining go test's JSON output during graceful teardown.
                    proc.communicate(timeout=10)
                except subprocess.TimeoutExpired:
                    with suppress(ProcessLookupError):
                        os.killpg(proc.pid, signal.SIGKILL)
                    proc.wait()
            proc.stdout.close()
            report["go_exit"] = proc.returncode
        if status:
            break


def execute_go(command, args, env, selection, report, *, remaining=(), compiled_test=None, compiled_cwd=None,
               processes=None):
    tests, phases, logs = {}, Counter(), defaultdict(list)
    diagnostic = args.mode == "mysql-repeat"
    report.update(shuffle_seeds={}, go_packages={}, go_started=[])
    if processes is not None or ("ci" in report and args.mode in ("quick", "full")):
        report.update(go_commands=[], go_cached=[])
    parallel = [int(arg.split("=")[1]) for arg in command if str(arg).startswith(("-parallel=", "-test.parallel="))]
    if len(parallel) == 1:
        report["go_parallel"] = parallel[0]
    timings = defaultdict(Counter)
    payload = None
    started = time.monotonic()
    measure_ddl = args.mode not in ("quick", "disk") and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    ddl_before = create_table_seconds(env) if measure_ddl else 0
    events = go_command_events([command, *remaining], args, env, report, compiled_test, compiled_cwd, processes)
    try:
        for event in events:
            if diagnostic:
                mysql_repeat.observe(report, event)
            if "mysql_upgrade phase=" in event.get("Output", ""):
                mysql_repeat.observe_upgrade(report, event)
            package = event.get("Package", "")
            test = event.get("Test", "")
            name = package + "/" + test
            action = event["Action"]
            output = event.get("Output", "")
            if action == "run" and test and "/" not in test:
                report["go_started"].append(name)
            if not test and action in ("pass", "fail", "skip"):
                if ("ci" in report or processes is not None) and package in report["go_packages"]:
                    raise RuntimeError("Go 包重复结束，无法核实结果")
                report["go_packages"][package] = action
            if action == "build-fail" and "go_commands" in report:
                raise RuntimeError("普通 Go 编译失败")
            if action == "build-output" and not diagnostic:
                print(output, file=sys.stderr, end="")
                continue
            if output:
                if "go_cached" in report and not test and "(cached)" in output:
                    report["go_cached"].append(package)
                if ranking_scale_log(test, output):
                    print(output, end="", flush=True)
                if (env.get("RELAYGAUGE_TEST_SESSION") == "accept" and package == TRAFFIC_GO_PACKAGE
                        and test.partition("/")[0] == WORKSPACE):
                    browser = re.fullmatch(r"browser_passed ([a-z-]+) (\d+(?:\.\d+){3}) (\d+\.\d+\.\d+)", output.strip())
                    if browser:
                        report["browser"]["scenarios"].append(dict(scenario=browser[1], version=browser[2],
                                                                  playwright_version=browser[3]))
                if test == WORKSPACE and env.get("RELAYGAUGE_TEST_SESSION") and not output.startswith(("===", "---", "    ")):
                    print(output, end="", flush=True)
                if not diagnostic and not ranking_scale_log(test, output):
                    logs[name].append(output)
                seed = re.fullmatch(r"-test.shuffle (-?\d+)", output.strip())
                if seed and not diagnostic:
                    report["shuffle_seeds"][package] = int(seed[1])
                    print(package, output.strip())
                phase = re.search(r"test_phase (\w+) (\d+)", output)
                if phase and (not diagnostic or phase[1] in mysql_repeat.DATABASE_PHASES):
                    if diagnostic:
                        report["phase_counts"][phase[1]] += 1
                    phases[phase[1]] += int(phase[2])
                    timings[name][phase[1]] += int(phase[2])
            if action in ("fail", "build-fail") and not compiled_test:
                # A crash can terminate a package without a final test event.
                for key, lines in logs.items():
                    if key == name or (not test and key.startswith(package + "/")):
                        print("".join(lines), file=sys.stderr)
            if test and action in ("pass", "fail", "skip"):
                if name in tests:
                    raise RuntimeError("Go 用例重复结束，无法核实结果")
                if test == compiled_test and not diagnostic:
                    payload = "".join(logs[name])
                tests[name] = dict(status=action, seconds=event.get("Elapsed", 0))
                if name in timings:
                    tests[name]["phases"] = {k: v / 1e6 for k, v in timings[name].items()}
                if action == "skip":
                    category = evidence.expected_skip(name, args.mode, report.get("optional_inputs", ()))
                    if category == "quick_mysql" and not any(line.strip().endswith(
                            "run ./scripts/test.sh full for a disposable MySQL instance") for line in logs[name]):
                        category = None
                    reason = "基准测试不允许跳过" if compiled_test else (category or "unexpected_skip")
                    tests[name]["reason"] = reason
                    if category:
                        tests[name]["skip_category"] = category
                    if args.mode != "quick" and not diagnostic:
                        print(f"跳过 {test}  {reason}")
                logs.pop(name, None)
    finally:
        events.close()
        report.update(tests=tests,
                      phases={phase: value / 1e6 for phase, value in phases.items()})
    status = report["go_exit"]
    elapsed = round(time.monotonic() - started, 3)
    seconds = report['phases']
    ddl = round(create_table_seconds(env) - ddl_before, 3) if measure_ddl else None
    report.update(go_seconds=elapsed, create_table_seconds=ddl)
    if diagnostic:
        return
    if compiled_test:
        if status or payload is None or not phases['create_database'] or any(
                result['status'] != 'pass' for result in tests.values()):
            raise RuntimeError(f"{compiled_test} 未成功执行或缺少建库记录，不能判定")
        return payload
    print(f"Go 用时 {elapsed} 秒（含子用例）", dict(Counter(x["status"] for x in tests.values())))
    if args.mode == "quick":
        print("快速模式未执行 MySQL 集成和外部验收，不能替代 full")
    print("最慢的 20 项（父子用例耗时可能重叠）")
    for name in sorted(tests, key=lambda n: tests[n]["seconds"], reverse=True)[:20]:
        if tests[name]["seconds"]:
            print(f'{tests[name]["seconds"]:7.2f}s  {name.removeprefix("relaygauge/internal/")}')
    if seconds:
        print("测试准备和清理累计秒数（含并行）", seconds)
    if ddl is not None:
        print(f"其中 CREATE TABLE 累计 {ddl} 秒")
    inputs = report.get("optional_inputs", ())
    if env.get("RELAYGAUGE_TEST_SESSION") == "accept":
        report["accept"] = tests.get("relaygauge/internal/relaygauge/" + WORKSPACE, {}).get("status", "not_run")
        report["browser"]["status"] = report["accept"]
        if report["accept"] != "pass":
            raise RuntimeError("本地工作台验收未执行或失败")
        if not evidence.browser_passed(report, selection):
            report["accept"] = report["browser"]["status"] = "fail"
            raise RuntimeError("浏览器实际执行不完整或版本不一致")
        print("浏览器场景通过：" + "、".join(browser_scenarios(selection)))
    if status or not tests:
        raise RuntimeError(f"Go 测试未通过或没有执行用例 ({status})")
    requires_database = args.mode not in ("quick",) and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    if unexpected_skips(tests, args.mode, inputs) or not all(
            evidence.consistent_condition(name, tests, args.mode, inputs) for name in tests if tests[name]["status"] != "skip"):
        raise RuntimeError("Go 用例执行条件不符或有非预期跳过项")
    if requires_database and not phases["create_database"]:
        raise RuntimeError("MySQL 未执行")


def verify_cli_smoke(events):
    expected = {"TestAstraCLI", "TestAstraCLI/offline_features", "TestAstraCLI/high"}
    actions = defaultdict(list)
    for line in events:
        event = json.loads(line)
        action = event["Action"]
        if action in ("run", "pass", "fail", "skip", "build-fail"):
            if event.get("Package") != evidence.GO_PREFIX.rstrip("/"):
                raise RuntimeError("CLI 窄测包不符")
            actions[event.get("Test", "")].append(action)
    if actions.pop("", None) != ["pass"] or actions != dict.fromkeys(expected, ["run", "pass"]):
        raise RuntimeError("CLI 窄测失败、跳过或覆盖不足")


def cli_smoke(argv):
    parser = evidence.SafeParser(prog="./scripts/test.sh cli-smoke", allow_abbrev=False,
                                 description="使用 RELAYGAUGE_TEST_CODEX 窄测离线开关、模拟请求及进程回收，不作正式验收。")
    parser.set_defaults(mode="cli-smoke", preflight=False, parallel_verification=False)
    runner_coordination.add_wait_option(parser)
    args = parser.parse_args(argv)
    report = dict(mode=args.mode, selection=None, formal=False, checkpoints=[], cleanup="not_started",
                  evidence=dict(reasons=[]), run_id=secrets.token_hex(16), started_at=timestamp())
    evidence.checkpoint(report, "before_selection")
    with runner_coordination.coordinate(args, report, select_tests):
        run_cli_smoke(os.environ.get("RELAYGAUGE_TEST_CODEX", ""), report)
    print("CLI 离线开关、模拟请求与进程回收通过，不替代 full")


def run_cli_smoke(binary, report):
    if not os.path.isabs(binary) or not os.access(binary, os.X_OK) or not os.path.isfile(binary):
        raise RuntimeError("请用 RELAYGAUGE_TEST_CODEX 指定已审核的 CLI 可执行文件绝对路径")
    env = test_environment(os.environ, "quick")
    env.update(RELAYGAUGE_TEST_CODEX=binary, GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
    command = ["go", "test", "-json", "-count=1", "-timeout=2m", "-run",
               "^TestAstraCLI$/^(offline_features|high)$", TRAFFIC_PACKAGE]
    try:
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryFile(mode="w+", dir=root) as events:
            env.update(TMPDIR=root, GOTMPDIR=root)
            with resource_go.use(Path.cwd(), env, "ci" not in report) as fds, child_scope(report, independent=True):
                subprocess.run(command, env=env, pass_fds=fds, stdout=events, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL,
                               timeout=CLI_SMOKE_TIMEOUT, start_new_session=True, check=True)
            events.seek(0)
            verify_cli_smoke(events)
    except subprocess.TimeoutExpired:
        raise RuntimeError("CLI 窄测超时") from None
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        raise RuntimeError("无法运行 CLI 窄测，请核对本机 Go、依赖和 CLI") from None


def parse_args(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if argv[:1] == ["mysql-repeat"]:
        return mysql_repeat.parse(argv[1:])
    parser = evidence.SafeParser(prog="./scripts/test.sh", allow_abbrev=False,
                                     epilog="只读核验：verify-report --help；隔离诊断：mysql-repeat --help 或 cli-smoke --help")
    parser.add_argument("mode", choices=[*evidence.MODES, "serve"])
    parser.add_argument("--ci-role", choices=CI_ROLES, help="仅 reg 推送工作流：核验固定分工，生成待汇总分片")
    parser.add_argument("--scenario", choices=BROWSER_SCENARIOS, help="accept 仅运行指定浏览器场景")
    parser.add_argument("--baseline", help="db-traffic 对照的本地可信 Git 提交，默认同版本自对照")
    parser.add_argument("--smoke", action="store_true", help="db-traffic 短窗诊断，不能用于验收")
    traffic_mode = parser.add_mutually_exclusive_group()
    traffic_mode.add_argument("--views", action="store_true", help="仅回放四个独立页面场景，不参与加权或正式总体验收")
    traffic_mode.add_argument("--mixed-only", action="store_true", help="仅执行同构建的四个混合短窗，用于本机诊断")
    traffic_mode.add_argument("--reads", action="store_true", help="仅执行 db-traffic 单次读取及规模并发矩阵")
    traffic_mode.add_argument("--pools", action="store_true", help="仅对照同一构建的数据库连接策略")
    checkpoint = parser.add_mutually_exclusive_group()
    checkpoint.add_argument("--checkpoint", type=Path, help="逐窗写入新的流量断点目录")
    checkpoint.add_argument("--resume", type=Path, help="从已有流量断点目录继续同一排程")
    parser.add_argument("--local-workers", type=int, choices=range(1, 5), help="本机 affected 独立专项并发上限，默认 4，1 为串行")
    parser.add_argument("--parallel", type=int, choices=[1, 2, 4, 8], default=8)
    parser.add_argument("--shuffle", action="store_true", help="随机运行 Go 用例，显示种子")
    parser.add_argument("--report", type=Path, help="保存阶段结果、计时和 Go 用例状态到新 JSON 文件")
    parser.add_argument("--formal", action="store_true", help="正式验收，要求干净版本和正式报告")
    parser.add_argument("--reuse-report", type=Path, help="仅正式 affected，核验并复用已有报告，失败时不自动重跑")
    parser.add_argument("--no-new-risk", action="store_true", help="确认已复核无新增风险，仅与 --reuse-report 合用")
    runner_coordination.add_wait_option(parser)
    parser.add_argument("--parallel-verification", action="store_true", help="仅用于并发隔离与清理验证，必须记录报告")
    parser.add_argument("--base", help="affected 模式的 Git 比较基线，默认 HEAD")
    action = parser.add_mutually_exclusive_group()
    action.add_argument("--dry-run", action="store_true", help="只显示 affected 模式选择结果，不运行测试")
    action.add_argument("--preflight", action="store_true", help="只预检本轮依赖（full 指定 CLI 时含离线窄测），不启动数据库")
    args = parser.parse_args(argv)
    if args.local_workers is not None and args.mode != "affected":
        parser.error("--local-workers 只适用于 affected")
    if args.scenario and args.mode != "accept":
        parser.error("--scenario 只适用于 accept")
    if args.parallel_verification and (not args.report or args.formal or args.preflight or args.dry_run):
        parser.error("并行验证需要 --report，不能用于正式验收、预检或预览")
    if (args.reads or args.pools) and (args.mode != "db-traffic" or args.formal or args.baseline is not None
                       or args.checkpoint or args.resume or not (args.report or args.preflight)):
        parser.error("--reads、--pools 仅用于独立 db-traffic --report 或预检，不与双版本、正式验收、混合短窗或断点合用")
    if args.mode == "db-traffic" and args.shuffle:
        parser.error("db-traffic 使用固定配对顺序，不支持 --shuffle")
    if args.views and (args.mode != 'db-traffic' or args.formal):
        parser.error("--views 仅用于 db-traffic 页面专项，不能与 --mixed-only 或 --formal 合用")
    if args.mixed_only and (args.mode != 'db-traffic' or not args.smoke or args.baseline is not None
                            or args.checkpoint or args.resume):
        parser.error("--mixed-only 仅用于 db-traffic --smoke，不能指定基线或断点")
    if args.mode != "db-traffic" and (args.baseline is not None or args.smoke or args.checkpoint or args.resume):
        parser.error("--baseline、--smoke、--checkpoint 和 --resume 只适用于 db-traffic")
    if args.checkpoint and (args.checkpoint.exists() or args.checkpoint.is_symlink() or not args.checkpoint.parent.is_dir()):
        parser.error("断点目录必须是已有目录下的新目录")
    if args.resume and not (args.resume / 'manifest.json').is_file():
        parser.error("未找到流量断点清单")
    if args.reuse_report or args.no_new_risk:
        if (not args.reuse_report or not args.no_new_risk or not args.formal or args.mode != "affected"
                or args.report or args.wait_seconds is not None):
            parser.error("复用需正式 affected 和无新增风险确认，不能同时写新报告或排队")
    if args.formal and (not (args.report or args.reuse_report) or args.preflight or args.dry_run
                        or args.smoke or args.resume or args.mode == "serve"):
        parser.error("正式验收要求 --report 新文件，不能仅预检、预览、冒烟、续跑或手动调试")
    if args.formal and args.mode == "affected" and not args.base:
        parser.error("正式 affected 必须提供 --base")
    if args.report and (os.path.lexists(args.report) or not args.report.parent.is_dir()):
        parser.error("报告路径应为已有目录下的新文件")
    root = args.resume or args.checkpoint
    if root and args.report and args.report.resolve().is_relative_to(root.resolve()):
        parser.error("报告必须写在流量断点目录之外")
    if args.mode != "affected" and (args.base or args.dry_run):
        parser.error("--base 和 --dry-run 只适用于 affected 模式")
    return args


def selected_files(paths, source=None, base=None):
    selection = affected_selection(paths, source)
    scheduled = any(selection.get(key) for key in (
        "go", "node", "tooling", "python_tests", "deploy_local", "framework_tests", "frontend_static"))
    if not scheduled and runner_docs.eligible(evidence.git, paths, base, source.commit if source else None):
        selection["gaps"].clear()
        selection["documentation_only"] = True
        selection["reasons"].append("仅普通文档 → documentation_only，不运行编排器自测和业务回归")
    else:
        if FEATURE_MAP_DOCUMENTS.intersection(paths):
            suite = "scripts/test_feature_map.py"
            if suite not in selection["python_tests"]:
                selection["python_tests"] = sorted([*selection["python_tests"], suite])
                selection["reasons"].append(f"功能地图引用的文档变更 → Python 专项 {suite}")
        if any((path not in source if source is not None else not Path(path).is_file())
               for path in runner_docs.DOCUMENTS.intersection(paths)):
            # 混合改动不会运行文档入链检查。保留原有缺口，单独检查技能对已删文档的引用。
            selection["python_tests"] = sorted(set(selection["python_tests"]) | {SKILL_SUITE})
            selection["reasons"].append(f"普通文档删除或改名 → Python 专项 {SKILL_SUITE} 核对技能引用")
        if not scheduled and not selection["python_tests"]:
            selection["gaps"].append("没有可执行的检查，请核对比较基线或补充定向验证")
    return {key: sorted(value) if isinstance(value, set) else value for key, value in selection.items()}


def select_tests(args, report):
    selection = None
    if args.mode == "accept" and args.scenario:
        selection = single_browser(args.scenario)
    if args.mode in ("affected", "delivery"):
        verify_python_suites()
    if args.mode == "delivery":
        executor = report.get("ci", {}).get("executor")
        if executor is not None:
            import ci_delivery
            selection = ci_delivery.selection(executor)
        else:
            selection = {"python_tests": sorted(PYTHON_SUITES)}
    if args.mode == "affected":
        try:
            report["base"] = evidence.resolve(args.base or "HEAD")
        except RuntimeError:
            if args.formal:
                raise
        if args.formal and report["base"] == report["commit"]:
            raise RuntimeError("正式 affected 不允许与自身比较")
        base = report["base"] or args.base or "HEAD"
        if args.formal:
            source = evidence.Snapshot(report["commit"])
            selection = selected_files(source.changes(base), source, base)
        else:
            head = report.get("commit") or ("HEAD" if report["base"] else None)
            selection = selected_files(git_changed_files(base, head), base=base)
    return selection


def announce_selection(selection):
    print("affected 改动文件:")
    for path in selection["paths"]:
        print(f"  - {path}")
    print("affected 测试选择:")
    for reason in selection["reasons"] or ["没有匹配到代码改动"]:
        print(f"  - {reason}")
    for gap in selection["gaps"]:
        print(f"  - 覆盖缺口：{gap}")
    print(json.dumps({key: value for key, value in selection.items() if key != "paths"}, ensure_ascii=False, sort_keys=True))


def prepare(args, report):
    evidence.checkpoint(report, "before_selection")
    selection = report["selection"] = select_tests(args, report)
    if args.mode == "affected" and not args.preflight and not selection.get("documentation_only") and "ci" not in report:
        # 入队前固定调度方案，使实验互斥和正式核验使用相同的并发条件。
        import resource_capacity
        report["local_worker_limit"] = args.local_workers or 4
        report["local_workers"] = local_workers(report["local_worker_limit"], resource_capacity.probe()["memory_available_bytes"])
    plan = runner_preflight.scope(args.mode, selection)
    env = test_environment(os.environ, args.mode if plan['needs_mysql'] else 'quick')
    if args.mode == 'mysql-repeat':
        env.update(GOPROXY="off", GOSUMDB="off", GOVCS="*:off", RELAYGAUGE_TEST_DIAGNOSTIC="1")
    report.update(optional_inputs=evidence.optional_inputs(env), ranking_rows=evidence.ranking_rows(env))
    if plan['needs_mysql']:
        report['mysql_environment'] = evidence.mysql_environment(env)
    return selection, plan, env


def main():
    if sys.argv[1:2] == ["cli-smoke"]:
        return cli_smoke(sys.argv[2:])
    if sys.argv[1:2] == ["verify-report"]:
        sys.exit(evidence.review(sys.argv[2:], selected_files))
    args = parse_args()
    started = time.monotonic()
    report = dict(format_version=evidence.FORMAT_VERSION, policy_version=evidence.POLICY_VERSION,
                  run_id=secrets.token_hex(16), started_at=timestamp(), formal=args.formal,
                  evidence=dict(valid=False, reasons=[] if args.formal else ["development"]), checkpoints=[],
                  mode=args.mode, parallel=args.parallel, shuffle=args.shuffle, base=None, baseline=None,
                  python_counts={}, checked_scripts=[], stages=[], planned_stages=[], preflight={},
                  optional_inputs=[], ranking_rows=None,
                  selection=None, status="fail", cleanup="not_started",
                  preflight_only=args.preflight,
                  host_os=platform.system(), python_version=platform.python_version())
    ci = None
    if getattr(args, "ci_role", None):
        import ci_evidence
        ci = report["ci"] = ci_evidence.begin(args)
        report["evidence"] = dict(valid=False, reasons=["pending_round"])
    if args.mode == "mysql-repeat":
        report["diagnostic"] = mysql_repeat.plan(args)
    if args.dry_run:
        announce_selection(select_tests(args, report))
        return
    if getattr(args, "reuse_report", None):
        _, plan, env = prepare(args, report)
        with resource_go.use(Path.cwd(), env, plan["go"]):
            return evidence.reuse(args, report, env, selected_files)
    try:
        selection, plan, env = prepare(args, report)
        selected = plan['accept']
        report["browser"] = dict(selected=selected, status="not_run" if selected else "not_selected", scenarios=[])
        report["planned_stages"] = evidence.stages(args.mode, selection, args.preflight, ci=ci,
                                                   local_workers=report.get("local_workers", 1))
        with runner_coordination.coordinate(args, report, select_tests), \
                resource_go.use(Path.cwd(), env, plan["go"] and not ci and not args.preflight), \
                resource_manager.local_run(args, plan, env, report), child_scope(report):
            if args.mode == "affected":
                announce_selection(selection)
            with measured_stage(report, "orchestrator"):
                with measured_stage(report, "preflight"):
                    runner_preflight.check(args, selection, env, report, run_cli_smoke)
                    if args.formal or ci:
                        report["environment_digest"] = evidence.environment_digest(report, env)
                    report["baseline"] = report["preflight"].get("baseline", {}).get("commit")
                if args.preflight:
                    report["status"] = "preflight_only"
                    print("仅完成环境预检，不代表测试通过。")
                    return
                try:
                    execute(args, selection, env, report)
                finally:
                    evidence.checkpoint(report, "after_cleanup", stop=False)
        report["status"] = "pass"
    except mysql_repeat.Deadline:
        report["diagnostic"]["stop_reason"] = "batch_timeout"
        raise
    except (OSError, subprocess.SubprocessError, ValueError):
        if args.mode == "mysql-repeat":
            raise RuntimeError("隔离诊断环境或子进程异常，请核对阶段与清理状态") from None
        raise
    except KeyboardInterrupt:
        report["status"] = "interrupted"
        raise
    finally:
        evidence.checkpoint(report, "final", stop=False)
        report["finished_at"] = timestamp()
        report["seconds"] = round(time.monotonic() - started, 3)
        report["end_to_end_seconds"] = report["seconds"]
        if args.mode == "mysql-repeat":
            mysql_repeat.summarize(report)
        evidence.finalize(report, selected_files, ci=ci)
        print("阶段耗时基线:")
        for stage in report.get("stages", []):
            print(f'  {stage["name"]}: {stage["status"]}, {stage["duration_seconds"]:.3f}s '
                  f'({stage["started_at"]} – {stage["finished_at"]})')
        print(f'  end_to_end: {report["status"]}, {report["end_to_end_seconds"]:.3f}s '
              f'({report["started_at"]} – {report["finished_at"]})')
        timing = report["timing"]
        if timing["target_seconds"] is not None:
            print(f"  等待 {timing['wait_seconds']:.3f}s，执行 {timing['execution_seconds']:.3f}s，"
                  f"目标 {timing['target_seconds']}s，偏差 {timing['delta_seconds']:+.3f}s")
            if timing["delta_seconds"] > 0:
                print("验证超出耗时目标，请结合阶段耗时排查，执行结果单独判定。")
        elif "wait_seconds" in report.get("coordination", {}):
            print(f"  等待 {timing['wait_seconds']:.3f}s，执行 {timing['execution_seconds']:.3f}s")
        if args.report:
            with args.report.open("x") as stream:
                json.dump(report, stream, indent=2, sort_keys=True)
    if report["status"] == "fail":
        raise RuntimeError("正式证据无效：" + "；".join(report["evidence"]["reasons"]))
    result = f"执行完成，流量判定：{report['traffic']['verdict']}" if args.mode == 'db-traffic' else '通过'
    if args.mode == "affected" and selection["gaps"]:
        result = f"已选检查通过，仍有 {len(selection['gaps'])} 项覆盖缺口"
    if ci:
        result += "（仅本任务实跑，待同轮汇总核验）"
    print(f"{args.mode} {result}，共 {report['seconds']:.2f} 秒")


def captured(command, env, *, stderr=None):
    with tempfile.TemporaryFile(mode='w+', encoding='utf-8') as output:
        result = subprocess.run(command, env=env, stdout=output, stderr=stderr, start_new_session=True)
        output.seek(0)
        result.stdout = output.read()
        return result


def record_node_result(path, node, report, expected):
    summary = re.findall(r"^# (tests|pass|fail|skipped|cancelled|todo) (\d+)$", node.stdout, re.MULTILINE)
    totals = {key: int(value) for key, value in summary}
    names = re.findall(r"^\s*ok \d+ - (.+)$", node.stdout, re.MULTILINE)
    cases = sum(name not in (path, './' + path, os.path.abspath(path)) for name in names)
    report["node_counts"].update(totals)
    item = dict(file=path, exit=node.returncode, counts=totals, cases=cases)
    report["node_results"].append(item)
    if expected is not None:
        runner_node.collect(item, node.stdout, node.stderr, expected)
    if len(summary) != 6 or not evidence.node_passed(item):
        raise RuntimeError(f"Node 失败、空跑、跳过或缺少完整结果：{path}")


def run_node(files, env, report, cancelled=None):
    counts = Counter()
    report.update(node="fail", node_files=files, node_results=[], node_counts=counts)
    if "ci" in report:
        run_ci_node(files, env, report, cancelled)
    else:
        for path in files:
            with child_scope(report):
                node = captured(["node", "--test", "--test-reporter=tap", path], env, stderr=subprocess.DEVNULL)
            record_node_result(path, node, report, None)
    report["node"] = "pass"
    print(f"Node 通过 {counts['pass']} 项，覆盖 {len(files)} 个文件", flush=True)


def run_ci_node(files, env, report, cancelled=None):
    source = evidence.Snapshot(report["commit"])
    # 每个文件仍有独立进程和 TAP 流。按清单顺序核验，失败时先终止同批进程再回收后代。
    width = 4
    for offset in range(0, len(files), width):
        # CI Quick 在主线程统一回收两组进程，工作线程不改变进程级 subreaper。
        with ExitStack() as batch:
            jobs = []
            for path in files[offset:offset + width]:
                expected = runner_node.declarations(path, source)
                output = batch.enter_context(tempfile.TemporaryFile(mode="w+", encoding="utf-8"))
                errors = batch.enter_context(tempfile.TemporaryFile())
                command = ["node", "--test", "--test-reporter=tap", path]
                process = batch.enter_context(subprocess.Popen(command, env=env, stdout=output, stderr=errors,
                                                                start_new_session=True))
                batch.callback(process.kill)
                jobs.append((path, process, output, errors, expected))
            for path, process, output, errors, expected in jobs:
                while True:
                    try:
                        process.wait(timeout=0.1 if cancelled is not None else None)
                        break
                    except subprocess.TimeoutExpired:
                        if cancelled is not None and cancelled.is_set():
                            raise RuntimeError("Quick 已中断，停止 Node 测试")
                output.seek(0)
                errors.seek(0)
                stderr = errors.read().decode(errors="replace")
                node = subprocess.CompletedProcess(process.args, process.returncode, output.read(), stderr)
                record_node_result(path, node, report, expected)


def run_ci_quick(args, files, env, report):
    started = threading.Event()
    cancelled = threading.Event()

    def node():
        try:
            with measured_stage(report, "node_tests"):
                started.set()
                run_node(files, env, report, cancelled)
        finally:
            started.set()  # 版本检查点失败时也要唤醒主线程。

    with database("quick", env, report), child_scope(report), ThreadPoolExecutor(max_workers=1) as pool:
        pending = pool.submit(node)
        try:
            started.wait()
            if pending.done():
                pending.result()
            with measured_stage(report, "go_tests"):
                run_go(args, env, None, report)
            pending.result()
        finally:
            cancelled.set()


def execute(args, selection, env, report):
    if args.mode == "mysql-repeat":
        deadline = time.monotonic() + args.batch_timeout
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory).resolve() / "diagnostic.test"
            run = mysql_repeat.DiagnosticRun(args, env, report, binary, deadline)
            with measured_stage(report, "go_build"):
                mysql_repeat.build(run)
            with database(args.mode, env, report, deadline=deadline) as inventory, measured_stage(report, "go_tests"):
                mysql_repeat.sample(run, inventory, execute_go, timestamp)
        return
    if args.mode == "affected" and selection.get("documentation_only"):
        with measured_stage(report, "documentation_only"), child_scope(report):
            report["documentation_only"] = runner_docs.check(evidence.git, report, env)
        return
    workers = report.get("local_workers", 1)
    stages = evidence.stages(args.mode, selection, ci=report.get("ci"), local_workers=workers)
    if "local_workers" in report:
        print(f"本机隔离专项并发上限 {workers}")
    if "orchestrator_tests" in stages and not (args.mode == "delivery" and "python_cases" in selection):
        with measured_stage(report, "orchestrator_tests"), child_scope(report):
            if "ci" in report:
                run_framework_tests(ci_report=report)
            else:
                report["orchestrator_passed"] = run_framework_tests((selection or {}).get("framework_tests"), workers=workers)
    if args.mode in ("affected", "delivery"):
        if selection.get("deploy_local"):
            with measured_stage(report, "deploy_local"), child_scope(report):
                script = selection["deploy_local"]
                result = captured(["bash", script], env, stderr=subprocess.DEVNULL)
                if result.returncode or "本机部署回归通过" not in result.stdout.splitlines():
                    raise RuntimeError(f"模拟部署失败或缺少完成凭证，请单独运行 bash {script}")
                report["deploy_local"] = script
        if args.mode == "affected" and selection["tooling"]:
            with measured_stage(report, "script_checks"):
                report["checked_scripts"] = check_changed_scripts(selection["paths"], env, getattr(args, "script_cache", None))
        # 正式 affected 在每组执行完成后复核工作树，发现漂移必须阻止下一组启动。
        if args.mode == "delivery":
            run_delivery_python_suites(selection["python_tests"], env, report)
        elif workers > 1 and len(selection["python_tests"]) > 1:
            # 按批复核版本，下一批不能在上一批失败或版本漂移后启动。
            suites = evidence.scheduled_suites(selection["python_tests"], workers)
            for start in range(0, len(suites), workers):
                run_delivery_python_suites(suites[start:start + workers], env, report, local_limit=workers)
        else:
            for suite in selection["python_tests"]:
                with measured_stage(report, suite), child_scope(report):
                    print(f"运行 Python 专项 {suite}", flush=True)
                    result = captured([sys.executable, "-I", "-B", "scripts/run_python_suite.py", suite], env)
                    print(result.stdout, end="")
                    result.check_returncode()
                    count = re.search(r"^suite_passed=([1-9]\d*)\n\Z", result.stdout, re.MULTILINE)
                    if not count:
                        raise RuntimeError("缺少 Python 专项完成凭证")
                    report.setdefault("python_counts", {})[suite] = int(count[1])
        if args.mode == "delivery":
            return
    if args.mode == "db-traffic":
        if 'orchestrator_passed' in report:
            report['orchestrator_count'] = len(report['orchestrator_passed'])
        frozen = db_traffic.freeze(report['baseline'], args.smoke)

        checkpoint_lock = threading.Lock()

        def invoke(binary, environment, test, *, cwd=None, target=report):
            with checkpoint_lock:
                evidence.checkpoint(report, "traffic_run")
            entry = dict(build=binary.name, test=test)
            target.setdefault('go_runs', []).append(entry)
            command = ['go', 'tool', 'test2json', '-t', '-p', TRAFFIC_GO_PACKAGE,
                       binary, '-test.v=test2json', '-test.run', f'^{test}$',
                       '-test.timeout=2h' if (args.reads or args.pools) and not args.smoke else '-test.timeout=12m',
                       f'-test.parallel={args.parallel}']
            with measured_stage(entry, 'go_tests'):
                return execute_go(command, args, dict(environment, RELAYGAUGE_TEST_TIMINGS='1'), None, entry,
                                  compiled_test=test, compiled_cwd=cwd)

        @contextmanager
        def traffic_database():
            # Each concurrent pair starts from the environment before the first
            # database populated its own socket, account and temporary directory.
            source = env.copy()

            @contextmanager
            def pair_database(instance):
                private = env if instance is report else source.copy()
                with database(args.mode, private, instance):
                    if instance is report:
                        with measured_stage(report, 'db_traffic'):
                            yield private
                    else:
                        yield private

            if experiment is db_traffic and db_traffic.parallel_smoke(args, report):
                with child_scope(report):
                    yield pair_database
            else:
                with database(args.mode, env, report):
                    with measured_stage(report, 'db_traffic'), child_scope(report):
                        yield None

        if args.pools:
            import db_traffic_pools as experiment
        elif args.reads:
            import db_traffic_reads as experiment
        else:
            experiment = db_traffic
        experiment.run(args, env, report, invoke, frozen, traffic_database())
        return
    plan = runner_preflight.scope(args.mode, selection)
    if selection and selection.get("frontend_static"):
        with measured_stage(report, "frontend_static"):
            report["frontend_static"] = runner_frontend.check_static(selection["frontend_static"])
    if "node_tests" in stages:
        if args.mode == "affected" and selection and not selection.get("node_all"):
            files = sorted(selection.get("node_files", ()))
        else:
            files = [str(file) for root in ("web", "browser-extension") for file in sorted(Path(root).glob("*.test.cjs"))]
        if not files:
            if args.mode == "affected":
                raise RuntimeError("affected 选中了 Node 测试但没有可运行的测试文件")
            raise RuntimeError("没有可运行的 Node 测试文件")
        if args.mode == "quick" and "ci" in report:
            return run_ci_quick(args, files, env, report)
        with measured_stage(report, "node_tests"):
            run_node(files, env, report)
    if plan["go"]:
        db_mode = args.mode if plan["needs_mysql"] else "quick"
        mode = "accept" if plan["accept"] else ("serve" if args.mode == "serve" else None)
        if plan["accept"]:
            env["RELAYGAUGE_TEST_BROWSER_SCENARIOS"] = ",".join(browser_scenarios(selection))
        ci = report.get("ci")
        fault_tests = ((db_mode in ("full", "disk")
                       and (not ci or ci.get("executor") in (None, 0)))
                       or bool(selection and selection.get("full")))
        with database(db_mode, env, report, fault_tests=fault_tests), local_upstream(env, mode):
            with measured_stage(report, "go_tests"), child_scope(report):
                run_go(args, env, selection, report)
    if args.mode == "affected" and not (plan["node"] or plan["go"] or report.get("checked_scripts")
                                        or selection.get("frontend_static") or selection["framework_tests"]
                                        or selection["python_tests"] or selection.get("deploy_local")):
        raise RuntimeError("affected 没有执行任何定向检查，不能判定通过")


def run_framework_tests(cases=None, *, ci_report=None, workers=1):
    """Test the test-selection and safety logic before invoking project tests."""
    options = ["--ci-results"] if ci_report is not None else cases or ()
    if cases and sys.platform.startswith("linux"):
        options = ["--local-workers", str(workers), *cases]
    result = captured([sys.executable, "-B", "scripts/test_run_tests.py", *options],
                      test_environment(os.environ, "quick"))
    if ci_report is None:
        result.check_returncode()
    try:
        passed = json.loads(result.stdout, object_pairs_hook=evidence.unique_fields)
    except ValueError:
        raise RuntimeError("编排器自测缺少有效结果") from None
    if ci_report is not None:
        if not isinstance(passed, dict) or set(passed) != {"started", "passed"}:
            raise RuntimeError("编排器自测缺少逐项结果")
        ci_report.update(orchestrator_started=passed["started"], orchestrator_passed=passed["passed"])
        verify_ci_self_tests(ci_report, self_test_cases())
        result.check_returncode()
        return
    verify_self_tests(passed, cases)
    return passed


DELIVERY_PYTHON_WORKERS = 6


def local_workers(limit, available):
    cpus = len(os.sched_getaffinity(0)) if hasattr(os, "sched_getaffinity") else os.cpu_count() or 1
    return max(1, min(limit, cpus, (available or 0) // 1024**3))


def run_delivery_python_suites(suites, env, report, *, local_limit=None):
    """Run independent Python delivery suites concurrently and retain their evidence."""
    selection = report.get("selection") or {}
    assigned = selection.get("python_cases")
    if report.get("ci", {}).get("executor") is not None and (
            not assigned or sorted(assigned) != suites or not all(assigned.values()) or not selection["framework_tests"]):
        raise RuntimeError("delivery 专项分片缺少用例清单")
    framework = "orchestrator_tests"
    stages = [framework, *suites] if assigned is not None else suites
    processes = set()
    process_lock = threading.Lock()
    cancelled = threading.Event()

    def run(suite, cases):
        started_at = timestamp()
        started = time.monotonic()
        try:
            with tempfile.TemporaryFile(mode="w+", encoding="utf-8") as output:
                with process_lock:
                    if cancelled.is_set():
                        return None
                    if suite == framework:
                        command = [sys.executable, "-B", "scripts/test_run_tests.py", "--ci-results",
                                   *(name.split(".", 1)[1] for name in cases)]
                    else:
                        command = [sys.executable, "-I", "-B", "scripts/run_python_suite.py", suite, *cases]
                    process = subprocess.Popen(command, env=env, stdout=output, start_new_session=True)
                    processes.add(process)
                try:
                    returncode = process.wait()
                    output.seek(0)
                    stdout = output.read()
                finally:
                    with process_lock:
                        processes.discard(process)
            record = None
            if cases == ["--list-cases"]:
                names = json.loads(stdout) if returncode == 0 else None
                if (not isinstance(names, list) or not names
                        or not all(isinstance(name, str) and name.startswith(Path(suite).stem + ".") for name in names)
                        or names != sorted(set(names))):
                    return dict(suite=suite, exit_code=returncode, started_at=started_at, started=started,
                                finished_at=timestamp(), finished=time.monotonic(), output=stdout,
                                count=None, status="fail")
                return dict(suite=suite, started_at=started_at, started=started, names=names, status="pass")
            if cases and returncode == 0:
                import ci_delivery
                record = ci_delivery.read_result(stdout, cases, framework=suite == framework)
                count = len(cases)
            else:
                match = re.search(r"^suite_passed=([1-9]\d*)\n\Z", stdout, re.MULTILINE)
                count = int(match[1]) if match else None
            status = "pass" if returncode == 0 and count else "fail"
            if returncode < 0 and cancelled.is_set():
                status = "interrupted"
            return dict(exit_code=returncode, suite=suite, started_at=started_at, started=started,
                        finished_at=timestamp(), finished=time.monotonic(), output=stdout,
                        count=count, status=status, record=record)
        except Exception as error:
            return dict(error=type(error).__name__, suite=suite, started_at=started_at, started=started,
                        finished_at=timestamp(), finished=time.monotonic(), output="", count=None,
                        status="fail")

    discovery = {}
    futures = {stage: [] for stage in stages}
    try:
        with child_scope(report):
            workers = local_limit or DELIVERY_PYTHON_WORKERS
            if report.get("mode") == "affected" and local_limit is None:
                workers = min(3, len(os.sched_getaffinity(0)))
            split = report.get("mode") == "affected" and report.get("formal") is False and workers > 1
            if assigned is not None:
                # 分片内编排器还有独立进程池，给它预留 CPU，避免嵌套 CLI 超时。
                workers = min(workers, max(2, len(os.sched_getaffinity(0)) - 1))
            pool = ThreadPoolExecutor(max_workers=min(workers, max(1, len(stages))))
            try:
                for suite in stages:
                    evidence.checkpoint(report, suite)
                    if suite == framework:
                        futures[suite].append(pool.submit(run, suite, selection["framework_tests"]))
                    elif split and suite in ("scripts/test_delivery_batch.py", "scripts/test_delivery_check.py"):
                        discovery[suite] = pool.submit(run, suite, ["--list-cases"])
                    elif assigned is None:
                        futures[suite].append(pool.submit(run, suite, []))
                for suite, future in discovery.items():
                    listing = future.result()
                    if listing["status"] != "pass":
                        futures[suite].append(future)
                        continue
                    names = listing["names"]
                    for offset in range(0, len(names), 4):
                        futures[suite].append(pool.submit(run, suite, names[offset:offset + 4]))
                if assigned is not None:
                    from ci_delivery import execution_batches
                    for suite, cases in execution_batches(assigned):
                        futures[suite].append(pool.submit(run, suite, cases))
                for batch in futures.values():
                    for future in batch:
                        future.result()
            except BaseException:
                with defer_interrupts():
                    cancelled.set()
                    with process_lock:
                        active = tuple(processes)
                    for process in active:
                        with suppress(ProcessLookupError):
                            os.killpg(process.pid, signal.SIGTERM)
                    deadline = time.monotonic() + 2
                    while time.monotonic() < deadline and any(process.poll() is None for process in active):
                        time.sleep(0.02)
                    for process in active:
                        with suppress(ProcessLookupError):
                            os.killpg(process.pid, signal.SIGKILL)
                    pool.shutdown(wait=True, cancel_futures=True)
                raise
            else:
                pool.shutdown(wait=True)
    finally:
        # 版本检查、信号或清理报错也要保留已启动的专项，未启动的仍由 finalize 标成未执行。
        failures = record_python_suites(report, futures, assigned, discovery)
    if failures:
        raise RuntimeError("Python 专项失败或缺少完成凭证：" + ", ".join(failures))


def record_python_suites(report, futures, assigned, discovery):
    failures = []
    for suite, pending in futures.items():
        batch = [item for task in pending if not task.cancelled() and task.done() and (item := task.result())]
        if not batch:
            continue
        print(f"运行 Python 专项 {suite}", flush=True)
        for item in batch:
            print(item["output"], end="")
        # 提交用例的前提是该专项已完成枚举。
        first = discovery[suite].result() if suite in discovery else min(batch, key=lambda item: item["started"])
        last = max(batch, key=lambda item: item["finished"])
        passed = all(item["status"] == "pass" for item in batch)
        status = "pass" if passed else "fail"
        if not passed and all(item["status"] != "fail" for item in batch):
            status = "interrupted"
        stage = dict(name=suite, started_at=first["started_at"], finished_at=last["finished_at"],
                     status=status, duration_seconds=round(last["finished"] - first["started"], 3))
        if not passed:
            stage["diagnostics"] = [
                dict(error=item.get("error") or ("exit" if item["exit_code"] else "missing_receipt"),
                     exit_code=item.get("exit_code"))
                for item in batch if item["status"] != "pass"]
        report.setdefault("stages", []).append(stage)
        if passed and suite == "orchestrator_tests":
            record = first["record"]
            report.update(orchestrator_started=record["started"], orchestrator_passed=record["passed"])
        elif passed:
            report.setdefault("python_counts", {})[suite] = sum(item["count"] for item in batch)
            if assigned is not None:
                report.setdefault("python_results", {})[suite] = {
                    key: [name for item in batch for name in item["record"][key]] for key in ("started", "passed")}
        else:
            failures.append(suite)
    return failures


def check_changed_scripts(paths, env, cache=None):
    checked = []
    for path in paths:
        file = Path(path)
        if not file.is_file() or not file.parts or file.parts[0] != "scripts":
            continue
        if file.suffix == ".py":
            if cache is None:
                subprocess.run([sys.executable, "-m", "py_compile", str(file)], env=env, check=True)
            else:
                # 只让编译进程使用租约；不把报告、数据库或用户路径带入自动清理范围。
                subprocess.run([sys.executable, "-I", "-B", "-c",
                                "import py_compile,sys; py_compile.compile(sys.argv[1],sys.argv[2],doraise=True)",
                                str(file), cache.path / f"{len(checked)}.pyc"],
                               env=env, pass_fds=(cache.fd,), check=True)
        elif file.suffix == ".sh":
            subprocess.run(["bash", "-n", str(file)], env=env, check=True)
        else:
            continue
        checked.append(path)
    return checked


def interrupt(signum, frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupt)
    signal.signal(signal.SIGHUP, interrupt)
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
