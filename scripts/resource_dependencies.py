"""从仓库根目录使用预先维护的依赖；不安装、不清理、不重写 Go 缓存。

首次准备（仅由维护者在没有使用者时执行，不能覆盖已有目录）：
  V=$(python3 -I -B scripts/resource_dependencies.py path)
  B=$(python3 -I -B scripts/resource_dependencies.py browser-path)
  (umask 077; mkdir -p -- "$(dirname "$V")" && mkdir -- "$V" && python3 -m venv "$V" &&
   "$V/bin/python3" -m pip install -r requirements.txt && mkdir -- "$B" &&
   PLAYWRIGHT_BROWSERS_PATH="$B" "$V/bin/python3" -m playwright install chromium)

exec -- COMMAND ... 严格使用配套环境；auto 仅绑定环境，由浏览器预检按需调用
validate_browser()。没有匹配副本时仅继承当前工作树的 venv 或使用系统环境。
路径查询只供本机使用，不写入公开报告。实际启动和验收仍由原预检和测试执行。
"""

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def locations(optional=False):
    requirements = Path("requirements.txt").read_bytes()
    root = Path.home() / ".local/share/relay-gauge/dependencies"
    if not root.is_absolute():
        raise ValueError
    key = sys.implementation.cache_tag + "-" + hashlib.sha256(requirements).hexdigest()
    venv = root / key
    if optional and not os.path.lexists(venv):
        return None
    pins = re.findall(rb"^playwright==(\d+\.\d+\.\d+)\r?$", requirements, re.MULTILINE)
    if len(pins) != 1:
        raise ValueError
    return venv, root / ("playwright-" + pins[0].decode())


# 只读取受控解释器实际看到的包和驱动清单，不启动浏览器或请求网络。
PROBE = """
from importlib.metadata import distribution
from pathlib import Path
import json, sys
if sys.prefix == sys.base_prefix or sys.prefix != sys.argv[1] or sys.implementation.cache_tag != sys.argv[2]:
    sys.exit(1)
versions = {}
for name in ('playwright', 'PyMySQL', 'cryptography'):
    package = distribution(name)
    if not Path(package.locate_file('')).resolve().is_relative_to(sys.prefix):
        sys.exit(1)
    versions[name] = package.version
manifest = Path(distribution('playwright').locate_file('playwright/driver/package/browsers.json'))
revisions = [item['revision'] for item in json.loads(manifest.read_text())['browsers'] if item['name'] == 'chromium']
revision, = revisions
print(json.dumps([versions, revision]))
"""


def check_venv(venv):
    for folder in (venv.parent, venv, venv / "bin"):
        status = folder.stat()
        if folder.resolve() != folder or status.st_uid != os.getuid() or status.st_mode & 0o022:
            raise ValueError
    config = venv / "pyvenv.cfg"
    if config.is_symlink() or "include-system-site-packages = false" not in config.read_text().splitlines():
        raise ValueError
    if not os.access(venv / "bin/python3", os.X_OK):
        raise ValueError


def validate(venv, browsers, env):
    status = browsers.stat()
    if browsers.resolve() != browsers or status.st_uid != os.getuid() or status.st_mode & 0o022:
        raise ValueError
    probe = subprocess.check_output(
        [venv / "bin/python3", "-I", "-B", "-c", PROBE, str(venv), sys.implementation.cache_tag],
        env=env, stderr=subprocess.DEVNULL, timeout=5)
    versions, revision = json.loads(probe)
    # 仅支持本项目当前的两类约束。新增依赖不能仅凭目录名判定兼容。
    pins = [line.strip() for line in Path("requirements.txt").read_text().splitlines()
            if line.strip() and not line.lstrip().startswith("#")]
    if len(pins) != 2 or "playwright==" + versions["playwright"] not in pins:
        raise ValueError
    mysql = next((re.fullmatch(r"PyMySQL\[rsa\]>=(\d+\.\d+\.\d+),<2", pin)
                  for pin in pins if pin.startswith("PyMySQL")), None)
    if not mysql or not versions["cryptography"] or not re.fullmatch(r"\d+\.\d+\.\d+", versions["PyMySQL"]):
        raise ValueError
    version = tuple(map(int, versions["PyMySQL"].split(".")))
    if not tuple(map(int, mysql[1].split("."))) <= version < (2,):
        raise ValueError
    if not re.fullmatch(r"[0-9]+", revision):
        raise ValueError
    for directory in ("chrome-linux64", "chrome-linux"):
        binary = browsers / ("chromium-" + revision) / directory / "chrome"
        if binary.resolve() == binary and binary.is_file() and os.access(binary, os.X_OK):
            return
    raise ValueError


def validate_browser():
    """仅在选中浏览器预检时验证受控副本，原有本地环境由原预检直接探测。"""
    root = Path.home() / ".local/share/relay-gauge/dependencies"
    if Path(sys.prefix).parent != root:
        return
    try:
        venv, browsers = locations()
        if sys.prefix != str(venv) or os.environ.get("PLAYWRIGHT_BROWSERS_PATH") != str(browsers):
            raise ValueError
        check_venv(venv)
        validate(venv, browsers, os.environ)
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError, KeyError, TypeError):
        raise RuntimeError("受控 Python 环境或配套 Chromium 不可用") from None


def local_environment():
    """保留工作树自己的虚拟环境与系统工具，不从父任务继承外部虚拟环境。"""
    env = os.environ.copy()
    repo = Path.cwd()
    active = env.get("VIRTUAL_ENV")
    foreign = None
    if active and not Path(active).resolve().is_relative_to(repo):
        foreign = Path(env.pop("VIRTUAL_ENV")).resolve()

    def allowed(directory):
        folder = Path(directory).resolve()
        if foreign and folder.is_relative_to(foreign):
            return False
        return folder.is_relative_to(repo) or not (folder.parent / "pyvenv.cfg").is_file()

    path = [entry for entry in env.get("PATH", os.defpath).split(os.pathsep) if entry and allowed(entry)]
    env["PATH"] = os.pathsep.join(path) or os.defpath
    for key in ("PYTHONHOME", "PYTHONUSERBASE", "PYTHONPATH", "PLAYWRIGHT_BROWSERS_PATH"):
        value = env.get(key)
        if value and not all(Path(item).resolve().is_relative_to(repo) for item in value.split(os.pathsep)):
            env.pop(key)
    return env


def main(args):
    if args in (["path"], ["browser-path"]):
        venv, browsers = locations()
        print(venv if args[0] == "path" else browsers)
        return
    if len(args) < 3 or args[0] not in ("exec", "auto") or args[1] != "--":
        sys.exit("用法：resource_dependencies.py path | browser-path | (exec|auto) -- COMMAND ...")
    env = local_environment()
    if args[0] == "exec" or Path("requirements.txt").is_file():
        managed = locations(optional=args[0] == "auto")
        if managed:
            venv, browsers = managed
            for key in ("PYTHONPATH", "PYTHONHOME", "PYTHONOPTIMIZE"):
                env.pop(key, None)
            env.update(VIRTUAL_ENV=str(venv), PATH=str(venv / "bin") + os.pathsep + env.get("PATH", os.defpath),
                       PLAYWRIGHT_BROWSERS_PATH=str(browsers), PYTHONNOUSERSITE="1", PYTHONDONTWRITEBYTECODE="1")
            check_venv(venv)
            if args[0] == "exec":
                validate(venv, browsers, env)
    os.execvpe(args[2], args[2:], env)


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError, KeyError, TypeError):
        sys.exit("无法执行命令或受控依赖不匹配，请核对 Python、requirements.txt 和配套 Chromium。")
