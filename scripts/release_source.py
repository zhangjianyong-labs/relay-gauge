"""验证本机部署只能来自指定 main 合并提交的干净工作树。"""

from contextlib import contextmanager
from datetime import datetime
import os
import re
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from reg_push import repository as github_repository
from issue_check import (BACKOFF, NetworkError, RateLimited, ReadCommandError, RequestDenied,
                         VerificationError, list_rows, read_api, retry_read)


class SourceError(ValueError):
    """只使用固定阶段、原因和操作建议，不拼接参数、异常或远端数据。"""


def git(root, *args):
    return subprocess.check_output(
        ["git", "-C", str(root), "--no-pager", *args],
        stderr=subprocess.DEVNULL, timeout=10).decode().strip()


def valid_sha(value):
    return isinstance(value, str) and re.fullmatch(r"[0-9a-f]{40}", value) and value != "0" * 40


def matches_release(row, repository, expected):
    merged = row["merged_at"]
    if merged is None:
        return False
    datetime.strptime(merged, "%Y-%m-%dT%H:%M:%SZ")
    sha = row["merge_commit_sha"]
    base, head = row["base"], row["head"]
    repos = base["repo"]["full_name"], head["repo"]["full_name"]
    if not valid_sha(sha) or not all(isinstance(item, str) and item for item in (*repos, base["ref"], head["ref"])):
        raise ValueError
    return (sha == expected and base["ref"] == "main" and repos == (repository, repository)
            and re.fullmatch(r"reg|task/[1-9][0-9]*", head["ref"]))


@contextmanager
def source_read(stage):
    try:
        yield
    except NetworkError:
        raise SourceError(f"{stage}网络重试次数或时间预算耗尽，请检查网络后重新核验") from None
    except RateLimited:
        raise SourceError(f"{stage}被限流，请等待额度恢复后再核验") from None
    except RequestDenied:
        raise SourceError(f"{stage}被拒绝或权限不足，请核对登录状态和仓库访问授权") from None
    except ReadCommandError:
        raise SourceError(f"{stage}失败且原因不明，请检查查询工具、网络和仓库配置") from None
    except (VerificationError, ValueError, KeyError, TypeError, RecursionError):
        raise SourceError(f"{stage}数据异常，请核对仓库和 GitHub 返回记录") from None


def origin_repository(root):
    try:
        if os.environ.get("GH_HOST", "github.com").lower() != "github.com":
            raise ValueError
        return github_repository(git(root, "remote", "get-url", "--all", "origin"))
    except (ValueError, OSError, subprocess.SubprocessError):
        raise SourceError("仓库来源无法确认，请核对 origin 地址和 GitHub 主机设置") from None


def merged_release(root, expected, origin):
    """按 GitHub 实际合并记录确认来源，不能将侧分支祖先当作发布版本。"""
    with source_read("仓库查询"):
        repository = read_api("repos/{owner}/{repo}", cwd=root)["full_name"]
        if not isinstance(repository, str) or not re.fullmatch(r"[A-Za-z0-9-]+/(?!\.\.?$)[A-Za-z0-9_.-]+", repository):
            raise TypeError
    if repository.lower() != origin:
        raise SourceError("仓库查询结果与 origin 不一致，请核对 GitHub 默认仓库和环境设置")
    with source_read("关联 PR 查询"):
        rows = list_rows(f"repos/{repository}/commits/{expected}/pulls?per_page=100", "关联 PR", cwd=root)
        matches = [row for row in rows if matches_release(row, repository, expected)]
    if not matches:
        raise SourceError("来源唯一性核验缺少匹配的 main PR，请核对合并版本、仓库和分支")
    if len(matches) != 1:
        raise SourceError("来源唯一性核验发现多条匹配的 main PR，请人工核对合并记录")


def verify_local(root, expected):
    if not valid_sha(expected):
        raise SourceError("指定提交的 SHA 无效，请使用完整的合并 SHA")
    root = Path(root).resolve()
    if git(root, "rev-parse", "--show-toplevel") != str(root):
        raise SourceError("工作树不完整，请在仓库根目录执行")
    if git(root, "rev-parse", "--abbrev-ref", "HEAD") != "main":
        raise SourceError("工作树分支不符，请检出 main 分支")
    if git(root, "status", "--porcelain", "--untracked-files=all"):
        raise SourceError("工作树不干净，请先保留改动并准备干净的 main 工作树")
    if git(root, "rev-parse", "HEAD") != expected:
        raise SourceError("指定提交与当前版本不一致，请核对 main 的实际合并 SHA")
    return root


def verify_history(root, expected):
    # 只读 origin/main，不更新跟踪分支。保留本次 FETCH_HEAD 供本地祖先检查。
    def fetch(remaining, _retry):
        subprocess.run(
            ["git", "-C", str(root), "--no-pager", "fetch", "--quiet", "--no-tags",
             "--no-recurse-submodules", "--refmap=", "origin", "refs/heads/main"],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=remaining)

    with source_read("远端 main 历史读取"):
        retry_read(fetch, deadline=time.monotonic() + 60, backoff=iter(BACKOFF))
    try:
        remote_main = git(root, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
        git(root, "merge-base", "--is-ancestor", expected, remote_main)
    except (OSError, subprocess.SubprocessError, UnicodeError):
        raise SourceError("无法确认指定提交属于远端 main 历史，请核对远端分支和本地历史完整性") from None


def verify(root, expected):
    root = verify_local(root, expected)
    origin = origin_repository(root)
    verify_history(root, expected)
    merged_release(root, expected, origin)
    if origin_repository(root) != origin:
        raise SourceError("仓库来源已变化，请核对 origin 后重新核验")
    verify_local(root, expected)
    return expected


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if len(args) == 3 and args[0] == "--check-local":
        verify_local(args[1], args[2])
        return
    if len(args) != 2:
        raise SourceError("核验参数不完整，请提供工作树和发布 SHA")
    print(verify(args[0], args[1]))


if __name__ == "__main__":
    try:
        main()
    except SourceError as error:
        print(f"main 发布来源核验失败，{error}。", file=sys.stderr)
        raise SystemExit(1)
    except (OSError, subprocess.SubprocessError, ValueError, RuntimeError):
        print("main 发布来源核验失败，工作树读取异常，请检查 Git、仓库状态和访问权限。", file=sys.stderr)
        raise SystemExit(1)
