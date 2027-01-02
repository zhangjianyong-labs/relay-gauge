"""本机交付会话。核实远端回执，原提交 CI 仅按授权补跑一次。"""
import argparse
from contextlib import contextmanager, ExitStack
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import signal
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


def matches_plan(plan, tip, pr, main):
    """只核对操作目标，不能用作合并授权或 CI 证据。"""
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
    return True


def reconcile(plan, tip, pr, main):
    if not matches_plan(plan, tip, pr, main):
        return False
    op = plan["operation"]
    if op == "push":
        return True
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
    advanced = plan["operation"] in ("create", "update") and plan["base"] != main
    if advanced:
        require(sha(plan["base"]) and sha(main) and contains_merge(plan["base"], main, strict=True),
                "主线历史不连续")
    require(reconcile(dict(plan, base=main), tip, pr, main), "结果未知或远端变化")
    if advanced:
        return dict(pr=pr["number"], merge=None, recheck_base=True, main=main)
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


def intent_path(folder, plan):
    if plan["operation"] == "merge":
        return folder / "merge-pending"
    key = [plan["repository"].lower(), plan["branch"]]
    return folder / ("pending-" + hashlib.sha256(json.dumps(key).encode()).hexdigest())


def cancel_unsent(folder, plan):
    pending = intent_path(folder, plan)
    require(json.loads(pending.read_bytes()) == plan,
            "待验证操作与声明不匹配")
    pending.rename(folder / ("cancelled-" + str(time.time_ns())))


def check_local(repo, plan, get):
    require(plan["actor"] == get("user")["login"] and
            plan["head"] == _git(repo, "rev-parse", "HEAD").decode().strip() and
            plan["branch"] == _git(repo, "symbolic-ref", "--short", "HEAD").decode().strip(),
            "账号、版本或分支变化")


def finish_intent(folder, plan, result):
    intent = intent_path(folder, plan)
    if intent.exists():
        require(json.loads(intent.read_bytes()) == plan, "登记已变化")
        if plan["operation"] == "merge":
            write_private(folder / "last-merge", result)
        intent.unlink()


class RegistrationBlocked(Exception):
    """只向调用者报告固定的本地检查类别。"""


def prepare_inputs(args):
    if args.operation == "push":
        try:
            from reg_push import push_hooks_ready
            ready = push_hooks_ready()
        except (Exception, SystemExit):
            ready = False
        if not ready:
            raise RegistrationBlocked("推送预检未通过，未登记。请按 docs/deployment.md 核对当前树的安全钩子、规则和历史。")
        return {}

    require(args.title and args.body_file and (args.operation == "create" or positive(args.pr)),
            "缺少目标标题、正文或 PR")
    try:
        body = args.body_file.read_text(encoding="utf-8").rstrip("\n")
    except (OSError, UnicodeError):
        raise RegistrationBlocked("无法读取 PR 正文，未登记。请核对文件及 UTF-8 编码。") from None
    if args.operation in ("create", "update"):
        for field, value in (("标题", args.title), ("正文", body)):
            try:
                from check_pr_body import scan
                scan(value)
            except subprocess.TimeoutExpired:
                raise RegistrationBlocked(f"PR {field}敏感信息检查超时，未登记。") from None
            except (Exception, SystemExit):
                raise RegistrationBlocked(f"PR {field}敏感信息检查未通过，未登记。请核实 message 检查。") from None
    return dict(title=args.title, body=body)


def recover(args, folder, repo):
    path = args.plan.absolute()
    require(not path.is_symlink() and not path.resolve().is_relative_to(repo)
            and path.parent.stat().st_uid == os.getuid() and not path.parent.stat().st_mode & 0o077,
            "须使用仓库外私有目录")
    if args.command == "prepare":
        # 本地检查不占用同仓操作锁。登记直接使用已读入的内容，不重读可能变化的正文。
        inputs = prepare_inputs(args) if args.operation != "merge" else {}
    else:
        require(not _owned(path).st_mode & 0o077, "进度文件必须私有")
        plan = json.loads(path.read_bytes())
        if args.command == "recover" and args.wait:
            from delivery_queue import track
            require(plan["operation"] == "merge", "仅合并可等待")
            return track(plan, repo, folder, args.timeout_minutes or 60)
    with ExitStack() as stack:
        if args.command == "prepare" and args.operation == "merge":
            stack.enter_context(queued(folder, args.wait, 0))
            resolve_pending(folder)
        stack.enter_context(exclusive(folder, "operations.lock"))
        if args.command == "prepare":
            branch = _git(repo, "symbolic-ref", "--short", "HEAD").decode().strip()
            require(re.fullmatch(r"task/[1-9]\d*", branch), "须在任务分支运行")
            plan = dict(operation=args.operation, branch=branch, attempt=os.urandom(16).hex(),
                        repository=read_api(ROOT)["full_name"],
                        head=_git(repo, "rev-parse", "HEAD").decode().strip(),
                        base=read_api(ROOT + "/branches/main")["commit"]["sha"],
                        actor=read_api("user")["login"], pr=args.pr, **inputs)
            intent = intent_path(folder, plan)
            branch_intent = intent_path(folder, dict(plan, operation="push"))
            require(not branch_intent.exists(), "本分支有待核实操作")
            merge = folder / "merge-pending"
            if merge.exists():
                require(json.loads(merge.read_bytes())["branch"] != branch, "本分支合并待核实")
            if args.operation == "merge":
                plan.update(prepare_inputs(args))
                verify_previous(repo, folder, plan["base"])
                plan["prepared_at"] = int(time.time())
                require(not intent.exists(), "有合并结果待核实")
            with path.open("x") as out:
                json.dump(plan, out)
                out.flush()
                os.fsync(out.fileno())
            write_private(intent, plan)
            print("已登记，操作须另行核实授权及门禁")
            return
        check_local(repo, plan, read_api)
        if args.command == "cancel-unsent":
            require(args.verified_not_sent and plan["repository"] == read_api(ROOT)["full_name"],
                    "仅限有证据确定从未发送的操作")
            cancel_unsent(folder, plan)
            print("保留未发送记录，重新核验授权和基线后才能继续")
            return
        intent = intent_path(folder, plan)
        if intent.exists():
            require(json.loads(intent.read_bytes()) == plan, "登记已变化")
        result = remote(plan)
        finish_intent(folder, plan, result)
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
            now = None
        try:
            require(now is not None, "无法冻结输入")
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
                              reason="missing_or_changed_inputs" if now else "unknown_inputs")))
        if not code and now is not None:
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


@contextmanager
def queued(folder, wait, rank):
    """就绪合并检查优先，同级按登记顺序。等待进程退出后由下一位清理空位。"""
    deadline = time.monotonic() + wait
    name = f"waiting-{rank}-{time.monotonic_ns():020}-{os.urandom(8).hex()}"
    ticket = folder / name
    with exclusive(folder, name), ExitStack() as cleanup:
        cleanup.callback(ticket.unlink, missing_ok=True)
        while True:
            with ExitStack() as turn:
                try:
                    fd = turn.enter_context(exclusive(folder, "acceptance.lock"))
                except BlockingIOError:
                    pass
                else:
                    for other in sorted(folder.glob("waiting-*")):
                        if other >= ticket:
                            ticket.unlink()
                            yield fd
                            return
                        try:
                            with exclusive(folder, other.name):
                                other.unlink(missing_ok=True)
                        except BlockingIOError:
                            break
            require(time.monotonic() < deadline, "本机验收繁忙，稍后重新排队")
            time.sleep(.1)


def run_acceptance(cmd, repo, guard, timeout):
    require(timeout > 0, "验收时限须为正数")
    # 只终止本次启动的命令组。父进程退出时，仍在执行的验收命令继承锁。
    with subprocess.Popen(cmd, cwd=repo, pass_fds=(guard,), start_new_session=True) as proc:
        try:
            return proc.wait(timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt):
            try:
                os.killpg(proc.pid, signal.SIGTERM)
                # 不提前回收组长，避免其退出后组号被复用。孙进程也可能持锁。
                time.sleep(2)
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.wait()
            raise


def admission(args, folder, repo):
    with queued(folder, args.wait, 0 if args.command == "guard" else 1) as guard:
        resolve_pending(folder)
        base = read_api(ROOT + "/branches/main")["commit"]["sha"]
        tip = _git(repo, "rev-parse", "HEAD").decode().strip()
        require(sha(base) and sha(tip) and base == args.main, "主线已变化，请重新核验")
        if args.command == "guard":
            verify_previous(repo, folder, base)
            return 0
        require(args.run and args.run[0] == "--" and len(args.run) > 1, "缺少最终验收命令")
        # 即使协调进程意外退出，也要让仍在执行的验收命令持有同一锁。
        code = run_acceptance(args.run[1:], repo, guard, args.timeout)
        require(base == read_api(ROOT + "/branches/main")["commit"]["sha"]
                and tip == _git(repo, "rev-parse", "HEAD").decode().strip(), "候选变化，须重新核验")
        return code


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="command", required=True)
    prepare = commands.add_parser("prepare")
    prepare.add_argument("operation", choices=("push", "create", "update", "merge"))
    prepare.add_argument("--wait", type=int, default=300)
    prepare.add_argument("--title")
    prepare.add_argument("--body-file", type=Path)
    prepare.add_argument("--pr", type=int)
    cancel = commands.add_parser("cancel-unsent", allow_abbrev=False)
    cancel.add_argument("--verified-not-sent", action="store_true", required=True)
    resume = commands.add_parser("recover", allow_abbrev=False)
    resume.add_argument("--wait", action="store_true", help="只读跟踪队列与实际合并提交的主线 CI")
    resume.add_argument("--timeout-minutes", type=int, help="等待总分钟数，默认 60")
    for sub in (prepare, resume, cancel):
        sub.add_argument("plan", type=Path)
    for name in ("guard", "accept", "targeted"):
        sub = commands.add_parser(name)
        sub.add_argument("--main", required=True)
        if name == "targeted":
            sub.add_argument("suite")
        else:
            sub.add_argument("--wait", type=int, default=300)
            if name == "accept":
                sub.add_argument("--timeout", type=int, default=3600)
                sub.add_argument("run", nargs=argparse.REMAINDER)
    retry = commands.add_parser("retry-ci", allow_abbrev=False, help="预览、执行或回查合并提交 CI 补跑")
    retry.add_argument("--pr", type=int, required=True)
    retry.add_argument("--branch", choices=("reg", "main"), required=True)
    retry.add_argument("--merge-sha", required=True)
    retry.add_argument("--apply", help="本批只读预览的摘要")
    retry.add_argument("--authorized-exclusive", action="store_true", help="已获交付授权、满足专项限制且排除外部并发")
    retry.add_argument("--wait", action="store_true", help="只读回查时等待已登记的补跑")
    retry.add_argument("--timeout-minutes", type=int, default=60)
    retry.add_argument("--json", action="store_true")
    args = parser.parse_args()
    if args.command == "recover" and args.timeout_minutes is not None and (
            not args.wait or not positive(args.timeout_minutes)):
        parser.error("--timeout-minutes 需与 --wait 一起使用，须为正整数")
    repo = Path.cwd()
    require(repo == Path(__file__).resolve().parents[1], "请在仓库根目录执行")
    folder = _common(repo) / "relay-delivery"
    folder.mkdir(exist_ok=True, mode=0o700)
    require(not _owned(folder, directory=True).st_mode & 0o077, "目录权限不符")
    if args.command == "retry-ci":
        from delivery_retry import retry_ci
        return retry_ci(args, folder, repo, exclusive)
    if args.command == "targeted":
        return targeted(args, folder, repo)
    if args.command in ("guard", "accept"):
        return admission(args, folder, repo)
    return recover(args, folder, repo)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except RegistrationBlocked as error:
        sys.exit(str(error))
    except (VerificationError, ValueError, TypeError, KeyError, IndexError, OSError,
            AttributeError, RuntimeError, subprocess.SubprocessError):
        sys.exit("无法确认交付条件。暂停相关操作，保留记录，核实远端、权限及版本。禁止因超时或同意继续而重发。")
