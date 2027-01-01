"""在临时 Git 工作树中运行真实 Go。只从本机准备好的缓存读取模块和工具链。"""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time

ENTRY = [sys.executable, "-I", "-B", str(Path(__file__).with_name("resource_go.py").resolve())]


def trend(samples):
    if len(samples) < 2:
        return "snapshot"
    if len(set(samples)) == 1:
        return "stable"
    if len(samples) >= 3 and all(a < b for a, b in zip(samples, samples[1:])):
        return "increasing"
    return "mixed"


def failure(stage, detail):
    if stage == "clean":
        return "reclaim_refused"
    if stage == "download":
        return "download_failed"
    if "GOPROXY=off" in detail or "lookup disabled" in detail:
        return "offline_missing"
    return "build_failed"


def run(folder, env, *cmd, stage="build"):
    try:
        p = subprocess.run(cmd, cwd=folder, env=env, capture_output=True, text=True, timeout=240)
    except (OSError, subprocess.TimeoutExpired):
        raise RuntimeError(failure(stage, "")) from None
    if p.returncode:
        raise RuntimeError(failure(stage, p.stderr))
    return p.stdout.strip(), p.stderr


@contextmanager
def proxy(archive):
    hits = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            if self.path != "/golang.org/toolchain/@v/" + archive.name:
                self.send_error(404)
                return
            hits.append(True)
            self.send_response(200)
            self.send_header("Content-Length", str(archive.stat().st_size))
            self.end_headers()
            with archive.open("rb") as source:
                shutil.copyfileobj(source, self.wfile)

    with HTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}", hits
        finally:
            server.shutdown()
            thread.join()


def toolchain(root, env, modules, required):
    # 使用 Go 自身的测试版本变量只模拟较旧的启动器，实际工具链由 Go 自动选择及验签。
    arch, _ = run(root, env, "go", "env", "GOHOSTARCH")
    version = f"v0.0.1-go{required}.{sys.platform}-{arch}"
    source = modules / "cache/download"
    archive = source / "golang.org/toolchain/@v" / (version + ".zip")
    if not archive.is_file() or not (source / "sumdb/sum.golang.org").is_dir():
        raise RuntimeError("offline_missing")
    private = root / "modules"
    shutil.copytree(source / "sumdb", private / "cache/download/sumdb")
    tools = root / "tools"
    tools.mkdir()
    run(root, dict(env, GOCACHE=str(root / "bootstrap"), GOTOOLCHAIN="local"),
        "go", "build", "-ldflags=-X=cmd/go/internal/gover.TestVersion=go1.24.0",
        "-o", tools / "go", "cmd/go")
    isolated = dict(env, PATH=str(tools) + os.pathsep + os.defpath, GOMODCACHE=str(private),
                    GOSUMDB="sum.golang.org http://127.0.0.1:1")
    with proxy(archive) as (address, hits):
        result, _ = run(root / "a", dict(isolated, GOPROXY=address), *ENTRY, "go", "version", stage="download")
        if not hits or not result.startswith("go version go" + required + " "):
            raise RuntimeError("download_failed")
    offline, _ = run(root / "b", isolated, *ENTRY, "go", "version")
    if offline != result:
        raise RuntimeError("offline_missing")
    return dict(download="loopback", verified=True, offline=offline)


def measure(root, env, modules, required):
    a, b = root / "a", root / "b"
    run(root, env, "git", "init", "-q", "--template=", a)
    dep = re.search(r"^\s*(golang.org/x/mod v[\d.]+)$", Path("go.mod").read_text(), re.M)[1]
    (a / "go.mod").write_text(f"module example.org/probe\n\ngo {required}\n\nrequire {dep}\n")
    (a / "go.sum").write_text(Path("go.sum").read_text())
    (a / "probe.go").write_text('package probe\nimport "golang.org/x/mod/semver"\nvar Valid = semver.IsValid("v1.0.0")\n')
    run(a, env, "git", "add", ".")
    run(a, env, "git", "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "probe")
    run(a, env, "git", "worktree", "add", "-q", "--detach", b)
    rows = []

    def build(folder, phase, reuse, *options):
        start = time.monotonic()
        _, log = run(folder, env, *ENTRY, "go", "build", "-v", "-buildvcs=false", *options, ".")
        elapsed = round(time.monotonic() - start, 3)
        snapshot = json.loads(run(folder, env, *ENTRY, "status")[0])
        size = snapshot["bytes"]
        compiled = log.splitlines()
        hit = not compiled
        row = dict(phase=phase, seconds=elapsed, bytes=size, delta=size - (rows or [snapshot])[0]["bytes"],
                   reused=hit, packages=len(compiled))
        print(json.dumps(row), flush=True)
        if (reuse != hit or not size or not reuse and "example.org/probe" not in compiled
                or phase in ("cold", "rebuild") and "golang.org/x/mod/semver" not in compiled):
            raise RuntimeError("reuse_mismatch")
        rows.append(row)

    build(a, "cold", False)
    for folder in (a, b, a, b):
        build(folder, "warm" if folder == a else "linked", True)
    build(b, "changed", False, "-gcflags=example.org/probe=-N")
    run(a, env, *ENTRY, "clean", stage="clean")
    if json.loads(run(b, env, *ENTRY, "status")[0])["bytes"]:
        raise RuntimeError("reclaim_refused")
    build(b, "rebuild", False)
    build(a, "rewarm", True)
    sample = [row["bytes"] for row in rows[1:5]]
    print(json.dumps(dict(warm_trend=trend(sample), offline_module=dep,
                          toolchain=toolchain(root, env, modules, required), status="pass")))


def main():
    if os.getenv("GITHUB_ACTIONS") == "true":
        raise RuntimeError("仅限本机验收")
    try:
        required = re.search(r"^go (\d+\.\d+\.\d+)$", Path("go.mod").read_text(), re.M)[1]
        modules = Path(run(Path.cwd(), dict(os.environ, GOTOOLCHAIN="local"), "go", "env", "GOMODCACHE")[0])
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            env = dict(GOCACHE=str(root / "bootstrap"), HOME=str(root), PATH=os.environ["PATH"], TMPDIR=str(root), GIT_CONFIG_NOSYSTEM="1",
                       GIT_ALLOW_PROTOCOL="", GOENV="off", GOWORK="off", GOTOOLCHAIN="auto", GOPROXY="off",
                       GOMODCACHE=str(modules), GOVCS="*:off", CGO_ENABLED="0", GOTELEMETRY="off")
            measure(root, env, modules, required)
    except (OSError, TypeError, ValueError, KeyError):
        raise RuntimeError("请检查本机 Git、项目依赖、临时空间及 Go 版本") from None
