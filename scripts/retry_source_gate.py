"""核对任务 PR 来源等待超时，授权且持独占执行权的交付端可补跑一次来源门禁。"""

from contextlib import contextmanager
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_task_pr as review
import main_release_gate as gate
import reg_push
from check_pr_body import Blocked, add_inputs, local_body, require
from delivery_check import ROOT, branch_tip, positive, sha, verified_outcome
from issue_check import NetworkError, RequestDenied, read_api, rejected
from runner_evidence import SafeParser, git
from task_evidence import READ_ERRORS


def digest(*values):
    return sha256(json.dumps(values).encode()).hexdigest()


@contextmanager
def executor(*, initialize=False):
    common = Path(git("rev-parse", "--path-format=absolute", "--git-common-dir")).resolve(strict=True)
    origin = reg_push.repository(git("remote", "get-url", "origin"))
    machine = Path("/etc/machine-id").read_text().strip()
    ledger = common / "relaygauge-source-retries"
    if initialize:
        ledger.mkdir(mode=0o700, exist_ok=True)
    directory = os.open(ledger, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(directory)
        require(re.fullmatch("[a-f0-9]{32}", machine) and machine != "0" * 32
                and info.st_uid == os.getuid() and not info.st_mode & 0o077,
                "无法确认本机身份或仓库共享目录权限")
        local = digest(machine, os.getuid(), str(common), info.st_dev, info.st_ino, origin)
        yield directory, origin, local
    finally:
        os.close(directory)


def executor_id():
    with executor(initialize=True) as (_, _, local):
        return local


def reserve(identity, source):
    with executor() as (directory, origin, local):
        require(os.environ.get("RELAYGAUGE_SOURCE_EXECUTOR") == local and identity.repository.lower() == origin
                and os.environ.get("GH_HOST", "github.com") == "github.com" and not os.environ.get("GITHUB_ACTIONS"),
                "当前执行端未获指定或仓库不符，只诊断")
        key = digest(origin, identity.pr, identity.base_sha, identity.head_sha, identity.candidate_sha)
        # 先持久占用，任何现有条目（包括空文件、损坏记录和链接）一律阻断，不释放、不覆盖。
        try:
            fd = os.open(key, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=directory)
        except FileExistsError:
            raise Blocked("同一候选已有补跑占用，请只读回查；记录不明时保持阻断") from None
        with os.fdopen(fd, "w") as stream:
            print(f"{source}/1", file=stream)
            stream.flush()
            os.fsync(stream.fileno())
        os.fsync(directory)


def check_timeout(get, pr, identity, source, attempt=1):
    job = review.source_job(get, identity, (source, attempt))
    expected = "Wait expired " + gate.timeout_marker(identity, pr)
    states = [(step["name"], verified_outcome(step, "来源步骤")) for step in job["steps"]]
    require(verified_outcome(job, "来源门禁") == "failure"
            and len({name for name, _ in states}) == len(states)
            and all(state == "skipped" for name, state in states if name.startswith("Verified "))
            and [(name, state) for name, state in states if state not in ("success", "skipped")]
            == [("Verify release phase and source-specific evidence", "failure")]
            and [(name, state) for name, state in states if name.startswith("Wait expired ")]
            == [(expected, "success")], "无法证实仅因等待同一轮任务超时，禁止补跑")


def post_rerun(endpoint, timeout):
    subprocess.run(["gh", "api", "-X", "POST", endpoint], check=True, capture_output=True, timeout=timeout)


def recover(args, body, *, get=read_api, post=post_rerun, sleep=time.sleep):
    deadline = time.monotonic() + args.timeout
    get = gate.bounded_reader(get, deadline)
    root = get(ROOT)
    repository = root["full_name"]
    require(re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", repository), "无法核实目标仓库")
    history = gate.RunHistory(freeze_task=True)
    history.observe_repositories(root)
    source = identity = None
    submitted = False
    frozen = None

    def validate_sources(latest, rows):
        nonlocal frozen
        require(len({row["id"] for row in rows}) == len(rows), "来源运行重复")
        current = {}
        for row in rows:
            require(positive(row.get("run_attempt")) and row.get("path") == review.WORKFLOW
                    and row.get("head_sha") == args.head_sha
                    and gate.same_pr_run(row, args.pr, repository, f"task/{args.issue[0]}", args.head_sha,
                                         args.base_sha, event="pull_request_target"), "来源运行归属不明")
            history.observe_repositories(row["repository"], row["head_repository"])
            state = verified_outcome(row, "来源门禁")
            # 仅目标允许从第一轮失败进入第二轮。其它来源即使不是最新运行也必须保持原结论。
            target = row["id"] == latest["id"]
            if target:
                require((row["run_attempt"] == 1 and state == "failure")
                        or (submitted and row["id"] == source and row["run_attempt"] == 2),
                        "来源门禁并非原失败轮次或本次补跑，只诊断")
            else:
                require(row["run_attempt"] == 1 and state not in ("waiting", "in_progress"),
                        "来源已有重跑或并行运行，只诊断")
            current[row["id"]] = (None if target else state, row["repository"].get("id"),
                                  row["head_repository"].get("id"))
        if frozen is None:
            frozen = current
        require(current == frozen, "来源运行已变化，保持阻断")

    def read_source():
        latest, _ = review.source_runs(get, repository, args, history, validate_sources)
        return latest

    while True:
        try:
            pr = review.current_pr(get, repository, args, body, args.candidate_sha, history)
            if not submitted:
                source = read_source()["id"]
                identity = gate.verify_task(dict(number=args.pr, pull_request=pr), repository,
                                            get=get, once=True, history=history)
                check_timeout(get, pr, identity, source)
                require(branch_tip("main", get) == args.base_sha, "主线已前移，请重新核实基线")
                current = review.current_pr(get, repository, args, body, args.candidate_sha, history)
                require(current.get("title") == pr.get("title") and current["body"] == pr["body"],
                        "来源核验期间 PR 标题或正文已变化")
                gate.confirm_task(get, pr, identity, history)
                read_source()
                print(f"来源门禁 {source}/1 等待超时，同轮任务已通过", flush=True)
                if not args.authorized_exclusive:
                    print("未声明授权和独占执行权，只诊断")
                    return 1
                reserve(identity, source)
                remaining = deadline - time.monotonic()
                require(remaining > 0, "已登记但预算耗尽，保持阻断")
                submitted = True
                try:
                    post(f"repos/{repository}/actions/runs/{source}/rerun", min(remaining, 60))
                except (OSError, subprocess.SubprocessError) as error:
                    if isinstance(error, subprocess.CalledProcessError) and rejected(error.stderr or b""):
                        raise RequestDenied("来源补跑被拒绝，请检查权限和限流状态") from None
                    print("补跑回执不明，仅回查来源门禁，不重发", flush=True)
            latest = read_source()
            state = verified_outcome(latest, "来源补跑")
            if latest["run_attempt"] == 1 or state in ("waiting", "in_progress"):
                raise gate.Pending("尚未确认来源补跑完成，保持阻断")
            if state == "failure":
                check_timeout(get, pr, identity, source, 2)
                raise Blocked("来源补跑再次等待超时，保持阻断")
            require(state == "success", "来源补跑未通过，保持阻断")
            final = gate.verify_task(dict(number=args.pr, pull_request=pr), repository, get=get,
                                     once=True, history=history)
            require(final == identity, "任务轮次已变化，补跑结果无效")
            return review.verify_final(get, repository, args, body, pr, identity, (source, 2), history, deadline,
                                       validate_sources=validate_sources)
        except gate.Pending as pending:
            print(pending, flush=True)
            if not args.wait:
                return 1
            remaining = deadline - time.monotonic()
            require(remaining > 0, "来源补跑核验超时，保持阻断")
            sleep(min(15, remaining))


def main():
    parser = SafeParser(description=__doc__, allow_abbrev=False)
    if sys.argv[1:] == ["--executor-id"]:
        print(executor_id())
        return 0
    add_inputs(parser)
    parser.add_argument("--pr", type=int, required=True)
    parser.add_argument("--body-file", type=Path, required=True)
    parser.add_argument("--candidate-sha", required=True)
    parser.add_argument("--authorized-exclusive", action="store_true", help="已获补跑授权且已排除外部并发写入")
    parser.add_argument("--wait", action="store_true")
    parser.add_argument("--timeout", type=int, default=900)
    args = parser.parse_args()
    require(positive(args.pr) and positive(args.timeout) and sha(args.candidate_sha), "请核对 PR、候选和预算")
    return recover(args, local_body(args))


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Blocked as error:
        sys.exit(str(error))
    except (NetworkError, RequestDenied):
        sys.exit("GitHub 请求失败，请核对网络、权限与限流状态，保持阻断")
    except READ_ERRORS + (AttributeError, OverflowError):
        sys.exit("无法核实执行权、占用记录或远端证据，保持阻断")
