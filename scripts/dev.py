"""为当前工作树启动独立的日常开发服务。"""

import argparse
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import secrets
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

import resource_go


ROOT = Path(__file__).resolve().parents[1]
CREDENTIALS = ("master-key", "node-id")
stopping = False


class StartupInterrupted(Exception):
    pass


def request_stop(signum, frame):
    global stopping
    stopping = True


def default_dir():
    home = os.environ.get("XDG_DATA_HOME") or Path.home() / ".local/share"
    worktree = hashlib.sha256(os.fsencode(ROOT)).hexdigest()[:16]
    return Path(home) / "relay-gauge/dev" / worktree


@contextmanager
def child(command, **kwargs):
    with subprocess.Popen(command, start_new_session=True, stdout=subprocess.DEVNULL, **kwargs) as process:
        try:
            yield process
        finally:
            process.terminate()
            try:
                process.wait(timeout=20)
            except subprocess.TimeoutExpired:
                process.kill()
                raise


def run(command, stage, **kwargs):
    result = subprocess.run(command, start_new_session=True, stdout=subprocess.PIPE,
                            text=True, **kwargs)
    if result.returncode:
        raise RuntimeError(f"{stage}失败")
    return result.stdout.strip()


def startup_command(command, stage, timeout=None, **kwargs):
    with child(command, **kwargs) as process:
        started = time.monotonic()
        while not stopping:
            if process.poll() is not None:
                if process.returncode:
                    raise RuntimeError(f"{stage}失败")
                return
            if timeout and time.monotonic() - started >= timeout:
                raise RuntimeError(f"{stage}超时（{timeout} 秒），请检查本机环境并另选空目录")
            time.sleep(0.1)
        raise StartupInterrupted


def wait_mysql(process, path):
    deadline = time.monotonic() + 60
    while not stopping:
        if path.is_socket():
            break
        if process.poll() is not None or time.monotonic() >= deadline:
            raise RuntimeError("独立 MySQL 未就绪")
        time.sleep(0.1)
    else:
        raise StartupInterrupted
    with socket.socket(socket.AF_UNIX) as conn:
        conn.connect(str(path))
        peer, _, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if peer != process.pid:
            raise RuntimeError("MySQL socket 不属于本次启动的实例")


def initialize(data, path):
    password = secrets.token_hex(24)
    uuid = run(["mysql", "--no-defaults", "--protocol=socket", "-BN", "--connect-timeout=5",
                "-S", path, "-u", "root"], "创建开发库", timeout=15, stderr=subprocess.DEVNULL,
               env={**os.environ, "MYSQL_TEST_LOGIN_FILE": "/dev/null/.mylogin.cnf", "MYSQL_PWD": ""},
               input=f"""
        CREATE DATABASE dev CHARACTER SET utf8mb4;
        CREATE USER 'dev'@'localhost' IDENTIFIED BY '{password}';
        GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON dev.* TO 'dev'@'localhost';
        ALTER USER 'root'@'localhost' ACCOUNT LOCK;
        SELECT @@server_uuid;
    """)
    config = dict(database="dev", user="dev", password=password,
                  expected_target=dict(server_uuid=uuid, database="dev", account="dev@localhost",
                                       database_id=secrets.token_hex(16)))
    (data / "mysql.json").write_text(json.dumps(config))
    (data / "master-key").write_text(secrets.token_hex(32) + "\n")
    (data / "access-password").write_text(secrets.token_urlsafe(24) + "\n")
    (data / "node-id").write_text(secrets.token_hex(16) + "\n")


def serve(command, mysql, data, port):
    with child([*command, "-listen", f"127.0.0.1:{port}"], stderr=subprocess.PIPE) as app:
        pending = b""
        ready = False
        while not stopping:
            if mysql.poll() is not None:
                raise RuntimeError("独立 MySQL 异常退出")
            if not select.select([app.stderr], [], [], 0.2)[0]:
                continue
            chunk = os.read(app.stderr.fileno(), 65536)
            if not chunk:
                raise RuntimeError("工作台已退出，请检查开发库及凭据")
            sys.stderr.buffer.write(chunk)
            sys.stderr.buffer.flush()
            if ready:
                continue
            *lines, pending = (pending + chunk).split(b"\n")
            for line in lines:
                try:
                    event = json.loads(line)
                except ValueError:
                    continue
                if not isinstance(event, dict):
                    continue
                if (port and event.get("event") == "service.run_failed"
                        and "address already in use" in event.get("error", "")):
                    print("原端口已被占用，改用系统分配的空闲端口；请重新授权浏览器扩展。", file=sys.stderr)
                    return True
                if event.get("event") == "http.server_listening":
                    (data / "first-start").unlink(missing_ok=True)
                    (data / "port").write_text(event["address"].split(":")[1] + "\n")
                    print(f"URL: http://{event['address']}")
                    print(f"Data directory: {data}")
                    print(f"Password file: {data / 'access-password'}", flush=True)
                    print("按 Ctrl+C 停止开发服务。", file=sys.stderr)
                    ready = True


@contextmanager
def locked_directory(data):
    if ROOT in data.parents or any((parent / ".git").exists() for parent in (data, *data.parents)):
        raise RuntimeError("请在仓库外保存开发数据")
    data.mkdir(mode=0o700, parents=True, exist_ok=True)
    descriptor = os.open(data, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError("开发数据目录使用中，请先停止原服务") from None
        info = os.fstat(descriptor)
        if info.st_uid != os.getuid() or info.st_mode & 0o777 != 0o700:
            raise RuntimeError("请使用当前用户拥有、权限为 0700 的开发目录")
        yield
    finally:
        os.close(descriptor)


def validate_existing_data(data):
    database = data / "mysql/dev"
    if database.parent.is_symlink() or database.is_symlink() or not database.is_dir():
        raise RuntimeError("开发库不完整，请恢复原数据或另选空目录")
    for name in (*CREDENTIALS, "access-password", "mysql.json", "mysql/auto.cnf", "mysql/ibdata1", "mysql/mysql.ibd"):
        file = data / name
        if file.is_symlink() or not file.is_file() or not file.stat().st_size:
            raise RuntimeError(f"开发数据不完整，请恢复 {name} 或另选空目录")
    record = data / "port"
    if record.is_symlink():
        raise RuntimeError("开发服务端口记录不能为符号链接")
    if not record.exists():
        return 0
    port = int(record.read_text())
    if not 1 <= port <= 65535:
        raise RuntimeError("开发服务端口记录无效")
    return port


def start(data, work):
    fresh = not any(data.iterdir())
    port = 0 if fresh else validate_existing_data(data)
    binary = work / "relaygauge"
    try:
        env = os.environ.copy()
        with resource_go.use(ROOT, env) as fds:
            startup_command(["go", "build", "-trimpath", "-o", binary, "./cmd/relaygauge"],
                            "编译工作台", cwd=ROOT, env=env, pass_fds=fds)
    except StartupInterrupted:
        return
    path = work / "mysql.sock"
    args = ["mysqld", "--no-defaults", f"--datadir={data}/mysql", f"--tmpdir={work}",
            f"--socket={path}", f"--pid-file={work}/mysql.pid", "--secure-file-priv=NULL",
            "--skip-networking", "--mysqlx=OFF", "--persisted-globals-load=OFF"]
    if fresh:
        (data / "mysql").mkdir(mode=0o700)
    try:
        if fresh:
            startup_command([*args, "--initialize-insecure"], "初始化独立 MySQL", timeout=60, stderr=subprocess.DEVNULL)
        with child(args, stderr=subprocess.DEVNULL) as mysql:
            wait_mysql(mysql, path)
            run_workspace(data, work, binary, path, mysql, fresh, port)
    except StartupInterrupted:
        if fresh:
            shutil.rmtree(data / "mysql")


def run_workspace(data, work, binary, path, mysql, fresh, port):
    if fresh:
        initialize(data, path)
    config = json.loads((data / "mysql.json").read_text())
    if not isinstance(config, dict) or set(config) != {"user", "database", "password", "expected_target"}:
        raise RuntimeError("开发库配置无效，请恢复原配置")
    config["unix_socket"] = str(path)
    (work / "mysql.json").write_text(json.dumps(config))
    for name in CREDENTIALS:
        (work / name).symlink_to(data / name)
    command = [binary, "-config-dir", work]
    if fresh:
        run([*command, "-init-db-identity"], "登记开发库身份")
        (data / "first-start").touch(exist_ok=False)
    if not port and (data / "first-start").is_file():
        (work / "access-password").symlink_to(data / "access-password")
    if not stopping and serve(command, mysql, data, port):
        serve(command, mysql, data, 0)


def main():
    parser = argparse.ArgumentParser(prog="scripts/dev.sh", description=__doc__, allow_abbrev=False)
    parser.add_argument("--data-dir", type=Path, help="仓库外私有开发目录（默认按工作树隔离）")
    args = parser.parse_args()
    os.umask(0o077)
    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(signum, request_stop)
    data = (args.data_dir or default_dir()).resolve()
    with locked_directory(data), tempfile.TemporaryDirectory(prefix="rg-dev-", dir="/tmp") as work:
        start(data, Path(work))


if __name__ == "__main__":
    try:
        main()
    except RuntimeError as error:
        sys.exit(str(error))
    except (OSError, ValueError, subprocess.SubprocessError):
        sys.exit("开发服务启动或停止失败，请检查目录、权限及本机 Go 和 MySQL 环境。")
