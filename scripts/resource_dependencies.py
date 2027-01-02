"""从仓库根目录使用预先维护的依赖；不安装、不清理、不重写 Go 缓存。

首次准备（仅由维护者在没有使用者时执行，不能覆盖已有目录）：
  V=$(python3 -I -B scripts/resource_dependencies.py path)
  B=$(python3 -I -B scripts/resource_dependencies.py browser-path)
  (umask 077; mkdir -p -- "$(dirname "$V")" && mkdir -- "$V" && python3 -m venv "$V" &&
   "$V/bin/python3" -m pip install -r requirements.txt && mkdir -- "$B" &&
   PLAYWRIGHT_BROWSERS_PATH="$B" "$V/bin/python3" -m playwright install chromium)

exec -- COMMAND ... 严格使用配套环境；auto 仅绑定环境，由浏览器预检按需调用
validate_browser()。没有受控副本时优先沿用本树已激活的 venv，再尝试本树 .venv、系统环境。
路径查询只供本机使用，不写入公开报告。实际启动和验收仍由原预检和测试执行。
"""

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


class DependencyError(RuntimeError):
    """仅携带可公开的固定诊断，不带路径或子进程输出。"""


FILTERED = "RELAYGAUGE_FILTERED_VENV"


def environment_kind():
    if sys.prefix == sys.base_prefix:
        return "system"
    if Path(sys.prefix).parent == Path.home() / ".local/share/relay-gauge/dependencies":
        return "managed"
    return "worktree" if Path(sys.prefix).resolve().is_relative_to(Path.cwd()) else "external"


def locations(optional=False):
    requirements = Path("requirements.txt").read_bytes()
    root = Path.home() / ".local/share/relay-gauge/dependencies"
    if not root.is_absolute():
        raise ValueError
    key = sys.implementation.cache_tag + "-" + hashlib.sha256(requirements).hexdigest()
    venv = root / key
    if optional:
        try:
            venv.lstat()
        except FileNotFoundError:
            return None
    pins = re.findall(rb"^playwright==(\d+\.\d+\.\d+)\r?$", requirements, re.MULTILINE)
    if len(pins) != 1:
        raise ValueError
    return venv, root / ("playwright-" + pins[0].decode())


# 只读取受控解释器实际看到的包和驱动清单，不启动浏览器或请求网络。
PROBE = """
from importlib.metadata import distribution, PackageNotFoundError
from pathlib import Path
import json, sys
if sys.prefix == sys.base_prefix or sys.prefix != sys.argv[1] or sys.implementation.cache_tag != sys.argv[2]:
    sys.exit(1)
versions = {}
for name in ('playwright', 'PyMySQL', 'cryptography'):
    try:
        package = distribution(name)
        if Path(package.locate_file('')).resolve().is_relative_to(sys.prefix):
            versions[name] = package.version
    except PackageNotFoundError:
        pass
try:
    manifest = Path(distribution('playwright').locate_file('playwright/driver/package/browsers.json'))
    revision, = [item['revision'] for item in json.loads(manifest.read_text())['browsers'] if item['name'] == 'chromium']
except (OSError, ValueError, TypeError, KeyError, PackageNotFoundError):
    revision = ''
print(json.dumps([versions, revision]))
"""


def check_venv(venv, *, worktree=False):
    # 本树目录可继承开发者的组写权限，共享副本沿用更严格的权限约束。
    writable = 0o002 if worktree else 0o022
    for folder in (venv.parent, venv, venv / "bin"):
        status = folder.stat()
        if folder.resolve() != folder or status.st_uid != os.getuid() or status.st_mode & writable:
            raise ValueError
    config = venv / "pyvenv.cfg"
    if config.is_symlink() or "include-system-site-packages = false" not in config.read_text().splitlines():
        raise ValueError
    if not os.access(venv / "bin/python3", os.X_OK):
        raise ValueError


def validate(venv, browsers, env):
    probe = subprocess.check_output(
        [venv / "bin/python3", "-I", "-B", "-c", PROBE, str(venv), sys.implementation.cache_tag],
        env=env, stderr=subprocess.DEVNULL, timeout=5)
    versions, revision = json.loads(probe)
    # 仅支持本项目当前的两类约束。新增依赖不能仅凭目录名判定兼容。
    pins = [line.strip() for line in Path("requirements.txt").read_text().splitlines()
            if line.strip() and not line.lstrip().startswith("#")]
    if not versions.get("playwright"):
        raise DependencyError("受控 Python 无法加载 Playwright")
    if len(pins) != 2 or "playwright==" + versions["playwright"] not in pins:
        raise DependencyError("受控 Playwright 版本与 requirements.txt 不符")
    mysql = next((re.fullmatch(r"PyMySQL\[rsa\]>=(\d+\.\d+\.\d+),<2", pin)
                  for pin in pins if pin.startswith("PyMySQL")), None)
    if not mysql or not versions.get("cryptography") or not re.fullmatch(r"\d+\.\d+\.\d+", versions.get("PyMySQL") or ""):
        raise DependencyError("受控 PyMySQL 或 cryptography 缺失或版本不符")
    version = tuple(map(int, versions["PyMySQL"].split(".")))
    if not tuple(map(int, mysql[1].split("."))) <= version < (2,):
        raise DependencyError("受控 PyMySQL 版本与 requirements.txt 不符")
    if not isinstance(revision, str) or not re.fullmatch(r"[0-9]+", revision):
        raise DependencyError("受控 Playwright 驱动未声明有效的配套 Chromium 版本")
    if not browsers.is_dir():
        raise DependencyError("受控环境缺少配套 Chromium 目录")
    status = browsers.stat()
    if browsers.resolve() != browsers or status.st_uid != os.getuid() or status.st_mode & 0o022:
        raise DependencyError("受控环境配套 Chromium 目录或权限不符")
    for directory in ("chrome-linux64", "chrome-linux"):
        binary = browsers / ("chromium-" + revision) / directory / "chrome"
        if binary.resolve() == binary and binary.is_file() and os.access(binary, os.X_OK):
            return
    raise DependencyError("受控环境配套 Chromium 缺失、版本不符或无法执行")


def validate_browser():
    """仅在选中浏览器预检时验证受控副本，原有本地环境由原预检直接探测。"""
    if environment_kind() != "managed":
        return
    try:
        venv, browsers = locations()
        if sys.prefix != str(venv):
            raise DependencyError("受控 Python 版本或 requirements.txt 不匹配")
        if os.environ.get("PLAYWRIGHT_BROWSERS_PATH") != str(browsers):
            raise DependencyError("受控环境配套 Chromium 目录不匹配")
        check_venv(venv)
        validate(venv, browsers, os.environ)
    except DependencyError:
        raise
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError, KeyError, TypeError):
        raise DependencyError("受控 Python 解释器或依赖清单无法核实") from None


def local_environment(managed=None):
    """保留工作树自己的虚拟环境与系统工具，不从父任务继承外部虚拟环境。"""
    env = os.environ.copy()
    env.pop(FILTERED, None)
    repo = Path.cwd()
    active = env.get("VIRTUAL_ENV")
    foreign = None
    if active and not Path(active).resolve().is_relative_to(repo):
        foreign = Path(env.pop("VIRTUAL_ENV")).resolve()
        if foreign != managed:
            env[FILTERED] = "1"

    def allowed(directory):
        folder = Path(directory).resolve()
        if foreign and folder.is_relative_to(foreign):
            return False
        if not folder.is_relative_to(repo) and (folder.parent / "pyvenv.cfg").is_file():
            if folder.parent != managed:
                env[FILTERED] = "1"
            return False
        return True

    path = [entry for entry in env.get("PATH", os.defpath).split(os.pathsep) if entry and allowed(entry)]
    env["PATH"] = os.pathsep.join(path) or os.defpath
    for key in ("PYTHONHOME", "PYTHONUSERBASE", "PYTHONPATH", "PLAYWRIGHT_BROWSERS_PATH"):
        value = env.get(key)
        if value and not all(Path(item).resolve().is_relative_to(repo) for item in value.split(os.pathsep)):
            env.pop(key)
    return env


def check_interpreter(venv, env, *, managed):
    # 本树 venv 可以使用另一个受支持的 Python 版本，受控副本还须与查找键一致。
    check = """import sys
if sys.prefix == sys.argv[1] and sys.prefix != sys.base_prefix and (3, 9) <= sys.version_info < (4,):
    if not sys.argv[2] or sys.implementation.cache_tag == sys.argv[2]:
        print("compatible")
"""
    try:
        result = subprocess.check_output(
            [venv / "bin/python3", "-I", "-B", "-c", check, str(venv), sys.implementation.cache_tag if managed else ""],
            env=env, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
    except (OSError, subprocess.SubprocessError):
        result = b""
    if result.strip() != b"compatible":
        raise DependencyError("Python 虚拟环境解释器不可用或版本不符")


def use_worktree_venv(env):
    """沿用本树已激活的环境，否则只自动选择隔离、可运行的 .venv。"""
    repo = Path.cwd()
    python = shutil.which("python3", path=env["PATH"])
    if python:
        active = Path(python).parent.resolve().parent
        if active.is_relative_to(repo) and (active / "pyvenv.cfg").is_file():
            try:
                check_venv(active, worktree=True)
                check_interpreter(active, env, managed=False)
            except (OSError, ValueError, RuntimeError):
                raise DependencyError("当前工作树已激活的虚拟环境不兼容，请核实隔离配置和 Python 版本") from None
            env.pop("PYTHONHOME", None)
            env["VIRTUAL_ENV"] = str(active)
            return
    venv = repo / ".venv"
    if not venv.is_dir():
        return
    try:
        check_venv(venv, worktree=True)
        check_interpreter(venv, env, managed=False)
    except (OSError, ValueError, RuntimeError):
        return
    env.pop("PYTHONHOME", None)
    env.update(VIRTUAL_ENV=str(venv), PATH=str(venv / "bin") + os.pathsep + env["PATH"])


def main(args):
    if args in (["path"], ["browser-path"]):
        venv, browsers = locations()
        print(venv if args[0] == "path" else browsers)
        return
    if len(args) < 3 or args[0] not in ("exec", "auto") or args[1] != "--":
        sys.exit("用法：resource_dependencies.py path | browser-path | (exec|auto) -- COMMAND ...")
    strict = args[0] == "exec"
    managed = locations(optional=not strict) if strict or Path("requirements.txt").is_file() else None
    env = local_environment(managed[0] if managed else None)
    if managed:
        venv, browsers = managed
        for key in ("PYTHONPATH", "PYTHONHOME", "PYTHONOPTIMIZE"):
            env.pop(key, None)
        env.update(VIRTUAL_ENV=str(venv), PATH=str(venv / "bin") + os.pathsep + env["PATH"],
                   PLAYWRIGHT_BROWSERS_PATH=str(browsers), PYTHONNOUSERSITE="1", PYTHONDONTWRITEBYTECODE="1")
        check_venv(venv)
        if strict:
            validate(venv, browsers, env)
        else:
            check_interpreter(venv, env, managed=True)
    else:
        use_worktree_venv(env)
    os.execvpe(args[2], args[2:], env)


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except DependencyError as error:
        sys.exit(f"{error}。请按 docs/resource-management.md#共享工具 核对 Python 环境及受控依赖。")
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError, KeyError, TypeError):
        sys.exit("无法执行命令或受控 Python 环境不匹配，请按 docs/resource-management.md#共享工具 核对解释器和目录权限。")
