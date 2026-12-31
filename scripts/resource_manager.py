"""本机开发资源入口；历史缓存和工作树必须单独显式选择。"""

import argparse
from contextlib import contextmanager, ExitStack
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import resource_capacity
import resource_cleanup
import resource_inventory


def _go_paths(env):
    # 与 Go 的用户配置优先级一致，显式环境覆盖 GOENV。不运行可能下载工具链的命令。
    config = Path(env.get("XDG_CONFIG_HOME") or Path.home() / ".config")
    settings = Path(env.get("GOENV") or config / "go/env")
    options = {}
    if settings != Path("off") and settings.is_file():
        for line in settings.read_text().splitlines():
            key, _, value = line.partition("=")
            if key in ("GOCACHE", "GOPATH", "GOMODCACHE", "GOTMPDIR"):
                options[key] = value
    options.update({k: v for k, v in env.items() if v})
    cache = Path(env.get("XDG_CACHE_HOME") or Path.home() / ".cache")
    modules = (options.get("GOPATH") or str(Path.home() / "go")).split(os.pathsep)[0]
    paths = dict(go_cache=options.get("GOCACHE") or cache / "go-build",
                 module_cache=options.get("GOMODCACHE") or Path(modules) / "pkg/mod")
    if options.get("GOTMPDIR"):
        paths["go_temp"] = options["GOTMPDIR"]
    return paths


def _targets(repo, args, plan, env):
    common = subprocess.check_output(
        ["git", "rev-parse", "--git-common-dir"], cwd=repo, stderr=subprocess.DEVNULL, timeout=5)
    paths = dict(workspace=repo, temp=env.get("TMPDIR") or env.get("TEMP") or env.get("TMP") or "/tmp",
                 python_cache=repo / os.fsdecode(common.rstrip(b"\n")))
    refs = dict(worktree=repo, process=str(os.getpid()), dependency=sys.prefix)
    if args.report:
        paths["report"] = args.report.parent
        refs["report"] = args.report
    if plan["go"]:
        paths.update(_go_paths(env))
        refs.update({"build-cache": paths["go_cache"], "module-cache": paths["module_cache"]})
    if plan["needs_mysql"]:
        from exec_test_mysql import storage_root
        try:
            paths["mysql"], _ = storage_root(args.mode == "disk")
        except (OSError, subprocess.SubprocessError, RuntimeError):
            # 单独预检仍由原有探针逐项报告缺失的 MySQL 工具和介质。
            if not args.preflight:
                paths["mysql"] = None  # 实跑标为未知，回收或延后后重新选取介质。
    if plan["accept"]:
        refs["browser"] = env.get("PLAYWRIGHT_BROWSERS_PATH") or Path.home() / ".cache/ms-playwright"
    return paths, refs


@contextmanager
def local_run(args, plan, env, report):
    """在已有重型协调锁内准入；先收尾子进程，再释放本轮租约和容量。"""
    if "ci" in report or os.environ.get("GITHUB_ACTIONS") == "true":
        yield
        return
    import resource_admission
    from test_manifest import heavy_run
    repo = Path.cwd()
    heavy = heavy_run(args.mode, report["selection"]) or plan["needs_mysql"] or plan["accept"]
    try:
        paths, refs = _targets(repo, args, plan, env)
    except (OSError, subprocess.SubprocessError, UnicodeError):
        raise RuntimeError("无法核实本机仓库和缓存位置，请检查环境后重试") from None
    snapshot = resource_capacity.probe(heavy=heavy, paths=paths)
    print("资源预检:", json.dumps(snapshot, ensure_ascii=False), file=sys.stderr, flush=True)
    if args.preflight:
        if not snapshot["ok"]:
            raise RuntimeError(snapshot["reason"])
        yield
        return
    with ExitStack() as stack:
        if heavy:
            def targets():
                if plan["needs_mysql"]:
                    return _targets(repo, args, plan, env)[0]
                return paths

            budget = resource_admission.admit(repo, args.parallel, lambda: resource_cleanup.sweep(repo),
                                              paths=targets)
            report["parallel"] = args.parallel = stack.enter_context(budget)
        lease = stack.enter_context(resource_cleanup.run_scope(repo, report["run_id"], references=refs))
        args.script_cache = lease
        yield


def _emit(data):
    print(json.dumps(data, ensure_ascii=False, sort_keys=True))


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=("list", "preview", "apply"))
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--legacy-root", type=Path)
    group.add_argument("--worktrees", metavar="BASE")
    parser.add_argument("--confirm", help="当前 preview 的 digest")
    args = parser.parse_args()
    repo = Path.cwd()
    if args.legacy_root is not None:
        import resource_legacy as handler
        scope, query = "legacy", (repo, args.legacy_root)
        rows = handler.preview(*query)
    elif args.worktrees is not None:
        import resource_worktrees as handler
        scope, query = "worktrees", (repo, args.worktrees)
        rows = handler.preview(*query)
    else:
        handler = resource_cleanup
        scope, query = "managed", (repo,)
        rows = resource_inventory.inventory(repo)

    # 不从用户提供的清单恢复路径；复查整个选择集，再由执行器持锁复核各条目。
    snapshot = json.dumps([scope, list(map(str, query)), rows], sort_keys=True)
    digest = hashlib.sha256(snapshot.encode()).hexdigest()
    if args.action == "apply":
        if args.confirm != digest:
            _emit(dict(scope=scope, status="retained", reason="缺少匹配的预览或资源已变化，请重新预览"))
            return 1
        results = handler.cleanup(*query, rows)
        _emit(dict(scope=scope, items=results))
        return int(any(row["status"] not in ("removed", "retained") for row in results))
    report = dict(scope=scope, items=rows)
    if args.action == "preview":
        report["digest"] = digest
    _emit(report)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError):
        sys.exit("无法核实资源状态，请检查仓库、权限与范围，重新预览。")
