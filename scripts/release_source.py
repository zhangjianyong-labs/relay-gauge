"""验证本机部署只能来自指定 main 合并提交的干净工作树。"""

import json
import re
import subprocess
import sys
from pathlib import Path


def git(root, *args):
    return subprocess.check_output(
        ["git", "-C", str(root), "--no-pager", *args],
        text=True, stderr=subprocess.DEVNULL, timeout=10).strip()


def merged_release(root, expected):
    """按 GitHub 实际合并记录确认来源，不能将侧分支祖先当作发布版本。"""
    def read(*arguments):
        return json.loads(subprocess.check_output(
            ["gh", *arguments], cwd=root, stderr=subprocess.DEVNULL, timeout=30))

    try:
        repository = read("repo", "view", "--json", "nameWithOwner")["nameWithOwner"]
        if not isinstance(repository, str) or not re.fullmatch(r"[\w.-]+/[\w.-]+", repository):
            return False
        pages = read("api", "--paginate", "--slurp",
                     f"repos/{repository}/commits/{expected}/pulls?per_page=100")
        if not isinstance(pages, list) or not all(isinstance(page, list) for page in pages):
            return False
        matches = [row for page in pages for row in page if row.get("merged_at")
                   and row["merge_commit_sha"] == expected and row["base"]["ref"] == "main"
                   and row["base"]["repo"]["full_name"] == row["head"]["repo"]["full_name"] == repository
                   and re.fullmatch(r"reg|task/[1-9][0-9]*", row["head"]["ref"])]
        return len(matches) == 1
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, AttributeError, TypeError):
        return False


def verify(root, expected):
    if not re.fullmatch(r"[0-9a-f]{40}", expected) or expected == "0" * 40:
        raise ValueError("发布 SHA 无效")
    root = Path(root).resolve()
    if git(root, "rev-parse", "--show-toplevel") != str(root):
        raise ValueError("部署来源不是完整工作树")
    if git(root, "symbolic-ref", "--short", "HEAD") != "main":
        raise ValueError("部署来源必须是 main 分支")
    if git(root, "status", "--porcelain"):
        raise ValueError("部署来源工作树不干净")
    if git(root, "rev-parse", "HEAD") != expected:
        raise ValueError("部署来源不是指定的 main 合并 SHA")
    # 跟踪分支可能过期；以本次从 origin 直接获取的 main 为准，不打印远端配置。
    try:
        subprocess.run(
            ["git", "-C", str(root), "--no-pager", "fetch", "--quiet",
             "--no-tags", "origin", "refs/heads/main"],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            timeout=30)
        remote_main = git(root, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
        subprocess.run(
            ["git", "-C", str(root), "--no-pager", "merge-base", "--is-ancestor",
             expected, remote_main],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            timeout=10)
    except (OSError, subprocess.SubprocessError):
        raise ValueError("无法确认指定 SHA 属于远端 main 发布历史") from None
    if not merged_release(root, expected):
        raise ValueError("无法确认指定 SHA 是唯一的 main PR 合并提交")
    return expected


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 2:
        raise ValueError("用法：release_source.py 工作树 发布 SHA")
    print(verify(args[0], args[1]))


if __name__ == "__main__":
    try:
        main()
    except (OSError, subprocess.SubprocessError, ValueError):
        print("无法核实 main 发布来源；拒绝部署。", file=sys.stderr)
        raise SystemExit(1)
