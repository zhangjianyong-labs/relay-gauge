"""手动运行 python3 scripts/smoke-dev.py，仅使用临时开发数据。"""

from contextlib import contextmanager
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from urllib.parse import urlsplit


DEV = Path(__file__).resolve().with_name("dev.sh")


class DevSmoke(unittest.TestCase):
    root = None

    def setUp(self):
        self.home = Path(tempfile.mkdtemp(dir=self.root)).resolve()
        self.env = {key: value for key, value in os.environ.items()
                    if not key.startswith(("RELAYGAUGE_", "PELICAN_", "MYSQL_"))}
        self.env.update(XDG_DATA_HOME=str(self.home), GOPROXY="off",
                        HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1", NO_PROXY="")

    @contextmanager
    def launched(self, *args):
        with tempfile.TemporaryFile(dir=self.home) as output, tempfile.TemporaryFile(dir=self.home) as notices:
            process = subprocess.Popen([DEV, *args], env=self.env, stdout=output, stderr=notices,
                                       start_new_session=True)
            try:
                yield process, output, notices
                self.assertIsNone(process.poll(), "开发服务提前退出")
            finally:
                if process.poll() is None:
                    process.send_signal(signal.SIGINT)
                self.assertEqual(process.wait(timeout=60), 0)

    @contextmanager
    def running(self, *args):
        with self.launched(*args) as (process, output, notices):
            deadline = time.monotonic() + 180
            while time.monotonic() < deadline:
                self.assertIsNone(process.poll(), "开发服务在就绪前退出")
                lines = os.pread(output.fileno(), 8192, 0).decode().splitlines()
                if len(lines) >= 3:
                    self.notice = os.pread(notices.fileno(), 65536, 0).decode()
                    self.assertTrue(re.fullmatch(r"URL: http://127\.0\.0\.1:[1-9]\d*", lines[0]))
                    self.assertTrue(lines[1].startswith("Data directory: /"))
                    self.assertTrue(lines[2].startswith("Password file: /"))
                    yield (urlsplit(lines[0][5:]).port, Path(lines[1].split(": ", 1)[1]),
                           Path(lines[2].split(": ", 1)[1]))
                    return
                time.sleep(0.1)
            self.fail("等待开发服务超时")

    def assert_refused(self, data, reason):
        result = subprocess.run([DEV, "--data-dir", data], capture_output=True, timeout=5,
                                env={**self.env, "GOFLAGS": "-invalid-build-option"})
        self.assertTrue(result.returncode and reason in result.stderr.decode(),
                        f"编译前应拒绝启动：{reason}")

    def test_start_and_reuse(self):
        with self.running() as (port, data, password):
            self.assertTrue("http.server_listening" in self.notice, "未转发工作台日志")
            self.assertTrue(data.is_relative_to(self.home / "relay-gauge/dev"))
            self.assertEqual(data.stat().st_mode & 0o777, 0o700)
            self.assertTrue(password.is_relative_to(data) and password.stat().st_size > 0)
            self.assertEqual(password.stat().st_mode & 0o777, 0o600)
            original = password.read_bytes()
            self.assert_refused(data, "使用中")
        with self.running("--data-dir", data) as (again, directory, password):
            self.assertTrue(again == port and directory == data)
            self.assertTrue(password.read_bytes() == original)
        password.unlink()
        self.assert_refused(data, "不完整")
        self.assertFalse(password.exists())

    def test_busy_port(self):
        with self.running() as (port, data, password):
            pass
        with socket.socket() as occupied:
            occupied.bind(("127.0.0.1", port))
            occupied.listen()
            with self.running("--data-dir", data) as (replacement, _, _):
                self.assertTrue(port != replacement and "端口" in self.notice)

    def test_interrupt_initialization(self):
        data = self.home / "development"
        with self.launched("--data-dir", data) as (process, _, _):
            deadline = time.monotonic() + 180
            while not (data.exists() and any(data.iterdir())):
                self.assertIsNone(process.poll())
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.05)
        with self.running("--data-dir", data) as (_, directory, _):
            self.assertTrue(directory == data)


if __name__ == "__main__":
    DevSmoke.root = tempfile.mkdtemp(prefix="rg-dev-smoke-")
    if not unittest.main(exit=False).result.wasSuccessful():
        sys.exit(f"烟测失败，临时数据已保留：{DevSmoke.root}")
    shutil.rmtree(DevSmoke.root)
