"""本机交付会话。只读核实远端，禁止凭进度自动重发。"""
import argparse
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from issue_check import read_api, list_rows, VerificationError
from resource_worktrees import _common, _git, _owned
from delivery_check import sha, positive, contains_merge, ROOT


def require(condition, message):
    if not condition:
        raise ValueError(message)


def reconcile(plan, tip, pr, main):
    """只比较一次操作的后置条件，不能用作合并授权或 CI 证据。"""
    op = plan["operation"]
    if not sha(tip) or tip != plan["head"] or not sha(main):
        return False
    if op == "push":
        return True
    if not pr or not positive(pr.get("number")) or (plan.get("pr") and plan["pr"] != pr["number"]):
        return False
    if op != "create" and not positive(plan.get("pr")):
        return False
    for side, ref in (("base", "main"), ("head", plan["branch"])):
        if pr[side]["repo"]["full_name"] != plan["repository"] or pr[side]["ref"] != ref:
            return False
    if (pr["head"]["sha"] != tip or pr["title"] != plan["title"]
            or (pr["body"] or "").replace("\r\n", "\n").rstrip("\n") != plan["body"]):
        return False
    if op == "merge":
        return (pr["state"] == "closed" and pr["merged"] is True
                and sha(pr["merge_commit_sha"]) and pr["merge_commit_sha"] == main)
    return (op in ("create", "update") and pr["state"] == "open" and pr["merged"] is False
            and pr["base"]["sha"] == main == plan["base"])


def remote(plan):
    repo = read_api(ROOT)["full_name"]
    require(repo == plan["repository"] and re.fullmatch(r"task/[1-9]\d*", plan["branch"]), "目标不符")
    main = read_api(ROOT + "/branches/main")["commit"]["sha"]
    pr = None
    if plan["operation"] == "merge":
        tip = plan["head"]  # 合并后分支可能消失，核对 PR 中保存的任务头。
    else:
        tip = read_api(ROOT + "/git/ref/heads/" + plan["branch"])["object"]["sha"]
    if plan["operation"] != "push":
        number = plan.get("pr")
        if not number and plan["operation"] == "create":
            owner = repo.split("/")[0]
            rows = list_rows(ROOT + "/pulls?state=all&base=main&head=" + owner + ":" +
                             plan["branch"] + "&per_page=100", "任务 PR")
            matches = [r for r in rows if r["head"]["sha"] == plan["head"]]
            require(len(matches) == 1, "创建结果不唯一")
            number = matches[0]["number"]
        require(positive(number), "PR 编号无效")
        pr = read_api(ROOT + f"/pulls/{number}")
        require(pr["number"] == number, "PR 身份不符")
        merge = pr.get("merge_commit_sha")
        if (plan["operation"] == "merge" and pr["merged"] is True and sha(merge)
                and main != merge and contains_merge(merge, main, strict=True)):
            main = merge
    require(reconcile(plan, tip, pr, main), "结果未知或远端变化")
    return dict(pr=pr and pr["number"], merge=pr and pr.get("merge_commit_sha") if plan["operation"] == "merge" else None)


def write_private(path, data):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as out:
        json.dump(data, out)
        out.flush()
        os.fsync(out.fileno())
    os.replace(out.name, path)


@contextmanager
def exclusive(folder, name):
    fd = os.open(folder / name, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "r+") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield lock.fileno()


def cancel_unsent(folder, plan):
    pending = folder / "merge-pending"
    require(plan["operation"] == "merge" and json.loads(pending.read_bytes()) == plan,
            "待验证操作与声明不匹配")
    pending.rename(folder / ("cancelled-" + str(time.time_ns())))


def recover(args, folder, repo):
    path = args.plan.absolute()
    require(not path.is_symlink() and not path.resolve().is_relative_to(repo)
            and path.parent.stat().st_uid == os.getuid() and not path.parent.stat().st_mode & 0o077,
            "须使用仓库外私有目录")
    from contextlib import ExitStack
    with ExitStack() as stack:
        if args.command == "prepare" and args.operation == "merge":
            stack.enter_context(exclusive(folder, "acceptance.lock"))
            resolve_pending(folder)
        stack.enter_context(exclusive(folder, "operations.lock"))
        intent = folder / "merge-pending"
        if args.command == "prepare":
            branch = _git(repo, "symbolic-ref", "--short", "HEAD").decode().strip()
            require(re.fullmatch(r"task/[1-9]\d*", branch), "须在任务分支运行")
            plan = dict(operation=args.operation, branch=branch, repository=read_api(ROOT)["full_name"],
                        head=_git(repo, "rev-parse", "HEAD").decode().strip(),
                        base=read_api(ROOT + "/branches/main")["commit"]["sha"],
                        actor=read_api("user")["login"], pr=args.pr)
            if args.operation != "push":
                require(args.title and args.body_file and (args.operation == "create" or positive(args.pr)),
                        "缺少目标标题、正文或 PR")
                plan.update(title=args.title, body=args.body_file.read_text().rstrip("\n"))
            if args.operation == "merge":
                verify_previous(repo, folder, plan["base"])
                require(not intent.exists(), "有合并结果待核实")
            with path.open("x") as out:
                json.dump(plan, out)
                out.flush()
                os.fsync(out.fileno())
            if args.operation == "merge":
                write_private(intent, plan)
            print("已登记，操作须另行核实授权及门禁")
            return
        info = _owned(path)
        require(not info.st_mode & 0o077, "进度文件必须私有")
        plan = json.loads(path.read_bytes())
        require(plan["actor"] == read_api("user")["login"] and
                plan["head"] == _git(repo, "rev-parse", "HEAD").decode().strip() and
                plan["branch"] == _git(repo, "symbolic-ref", "--short", "HEAD").decode().strip(),
                "账号、版本或分支变化")
        if args.command == "cancel-unsent":
            require(args.verified_not_sent and plan["repository"] == read_api(ROOT)["full_name"],
                    "仅限有证据确定从未发送的操作")
            cancel_unsent(folder, plan)
            print("保留未发送记录，重新核验授权和基线后才能继续")
            return
        result = remote(plan)
        if plan["operation"] == "merge" and intent.exists() and json.loads(intent.read_bytes()) == plan:
            write_private(folder / "last-merge", result)
            intent.unlink()
        print(json.dumps(dict(verified=True, **result)))


def reusable(saved, current, changes, task):
    from runner_docs import DOCUMENTS
    return (saved == current and bool(current["tests"]) and changes <= DOCUMENTS
            and not changes.intersection(task))


def difference(repo, base, tip):
    require(sha(base) and sha(tip) and
            _git(repo, "merge-base", base, tip).decode().strip() == base, "无法核实共同基线")
    return set(os.fsdecode(_git(repo, "diff", "--no-renames", "--name-only", "-z",
                                base, tip, "--")).split("\0")) - {""}


def targeted(args, folder, repo):
    """仅支持隔离标准库专项，限定可见输入。其他场景保留原有测试入口。"""
    from runner_docs import eligible
    import platform
    name = args.suite
    require(name in ("test_task_pr", "test_delivery_check", "test_delivery_batch",
                     "test_resource_worktrees", "test_delivery_transport"), "范围未核实，使用原测试入口")
    cmd = [sys.executable, "-I", "-B", "scripts/run_python_suite.py", "scripts/" + name + ".py"]
    cache = folder / ("targeted-" + name)
    def current():
        require(not _git(repo, "status", "--porcelain", "--untracked-files=all", "--ignored", "--", "scripts")
                and not _git(repo, "status", "--porcelain", "--untracked-files=all"), "工作树不干净")
        require(all(line.startswith(b"H ") for line in _git(repo, "ls-files", "-v", "-z").split(b"\0") if line),
                "索引标记无法核实")
        head = _git(repo, "rev-parse", "HEAD").decode().strip()
        main = _git(repo, "rev-parse", "refs/remotes/origin/main").decode().strip()
        require(main == args.main and sha(main), "基线与已获取主线不同")
        tools = [sys.executable]
        import shutil
        for tool in ("git", "bash", "python3", "go", "gh", "gitleaks"):
            tools.append(shutil.which(tool) or "")
        inputs = [platform.platform(), os.getuid(), str(repo), sorted(os.environ.items()),
                  _git(repo, "config", "--local", "--list", "-z")]
        for path in tools:
            if not path:
                inputs.append(None)
                continue
            info = Path(path).stat()
            inputs.append((path, info.st_dev, info.st_ino, info.st_size, info.st_ctime_ns))
        return dict(head=head, tests=cmd, inputs=hashlib.sha256(repr(inputs).encode()).hexdigest())

    def git(*params):
        return os.fsdecode(_git(repo, *params)).rstrip("\n")

    with exclusive(folder, name + ".lock"):
        try:
            now = current()
        except (ValueError, OSError, subprocess.SubprocessError):
            print("无法冻结输入，重新执行普通专项", flush=True)
            return subprocess.call(cmd)
        try:
            _owned(cache)
            previous = json.loads(cache.read_text())
            old = previous["base"]
            delta = difference(repo, old, args.main)
            task = difference(repo, old, now["head"])
            if (old != args.main and reusable(previous["target"], now, delta, task)
                    and (not delta or eligible(git, sorted(delta), old, args.main))
                    and now == current()):
                print(json.dumps(dict(suite=name, reused=True, executions=0,
                                      prior_seconds=previous["seconds"], reason="disjoint_plain_docs")))
                return 0
        except (ValueError, OSError, KeyError, TypeError, subprocess.SubprocessError):
            pass
        cache.unlink(missing_ok=True)
        start = time.monotonic()
        code = subprocess.call(cmd)
        elapsed = round(time.monotonic() - start, 3)
        print(json.dumps(dict(suite=name, reused=False, executions=1, seconds=elapsed,
                              reason="missing_or_changed_inputs")))
        if not code:
            require(now == current(), "测试期间发生变化")
            try:
                difference(repo, args.main, now["head"])
            except (ValueError, subprocess.SubprocessError):
                print("任务头未包含新基线，仅保留本轮实测结果")
                return code
            write_private(cache, dict(base=args.main, target=now, seconds=elapsed))
        return code


def verify_previous(repo, folder, main):
    history = folder / "last-merge"
    if not history.exists():
        return
    previous = json.loads(history.read_bytes())
    require(previous["merge"] == main or contains_merge(previous["merge"], main, strict=True),
            "前次合入版本无法定位")
    subprocess.run([sys.executable, "-I", "-B", "scripts/delivery_check.py", "--ci-only",
                    "--pr", str(previous["pr"]), "--branch", "main"], check=True, cwd=repo)


def resolve_pending(folder):
    with exclusive(folder, "operations.lock"):
        intent = folder / "merge-pending"
        if intent.exists():
            result = remote(json.loads(intent.read_bytes()))
            write_private(folder / "last-merge", result)
            intent.unlink()


def admission(args, folder, repo):
    # 只覆盖本机最终验收。持锁命令退出后内核释放，不影响远端队列顺序。
    deadline = time.monotonic() + args.wait
    from contextlib import ExitStack
    with ExitStack() as stack:
        while True:
            try:
                guard = stack.enter_context(exclusive(folder, "acceptance.lock"))
                break
            except BlockingIOError:
                require(time.monotonic() < deadline, "本机验收繁忙，稍后重新排队")
                time.sleep(0.5)
        resolve_pending(folder)
        base = read_api(ROOT + "/branches/main")["commit"]["sha"]
        tip = _git(repo, "rev-parse", "HEAD").decode().strip()
        require(sha(base) and sha(tip) and base == args.main, "主线已变化，请重新核验")
        if args.command == "guard":
            verify_previous(repo, folder, base)
            return 0
        require(args.run and args.run[0] == "--" and len(args.run) > 1, "缺少最终验收命令")
        # 即使协调进程意外退出，也要让仍在执行的验收命令持有同一锁。
        result = subprocess.run(args.run[1:], cwd=repo, pass_fds=(guard,))
        require(base == read_api(ROOT + "/branches/main")["commit"]["sha"]
                and tip == _git(repo, "rev-parse", "HEAD").decode().strip(), "候选变化，须重新核验")
        return result.returncode


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="command", required=True)
    prepare = commands.add_parser("prepare")
    prepare.add_argument("operation", choices=("push", "create", "update", "merge"))
    prepare.add_argument("--title")
    prepare.add_argument("--body-file", type=Path)
    prepare.add_argument("--pr", type=int)
    cancel = commands.add_parser("cancel-unsent", allow_abbrev=False)
    cancel.add_argument("--verified-not-sent", action="store_true", required=True)
    for sub in (prepare, commands.add_parser("recover"), cancel):
        sub.add_argument("plan", type=Path)
    for name in ("guard", "accept", "targeted"):
        sub = commands.add_parser(name)
        sub.add_argument("--main", required=True)
        if name == "targeted":
            sub.add_argument("suite")
        else:
            sub.add_argument("--wait", type=int, default=300)
            if name == "accept":
                sub.add_argument("run", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    repo = Path.cwd()
    require(repo == Path(__file__).resolve().parents[1], "请在仓库根目录执行")
    folder = _common(repo) / "relay-delivery"
    folder.mkdir(exist_ok=True, mode=0o700)
    require(not _owned(folder, directory=True).st_mode & 0o077, "目录权限不符")
    if args.command == "targeted":
        return targeted(args, folder, repo)
    if args.command in ("guard", "accept"):
        return admission(args, folder, repo)
    return recover(args, folder, repo)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (VerificationError, ValueError, TypeError, KeyError, IndexError, OSError,
            AttributeError, RuntimeError, subprocess.SubprocessError):
        sys.exit("无法确认交付条件。暂停相关操作，保留记录，核实远端、权限及版本。禁止因超时或同意继续而重发。")
