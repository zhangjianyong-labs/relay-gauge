"""只读比较本次候选与同仓开放 main PR 的路径重叠，不能代替合并检查。"""

import os
from pathlib import Path, PurePosixPath
import subprocess
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from delivery_check import ROOT, branch_tip, positive, sha
from issue_check import VerificationError, list_rows, read_api
from preflight_check import Parser, git, overlap


PULLS = ROOT + "/pulls"


def path(name):
    result = PurePosixPath(name)
    if (not result.parts or result.is_absolute() or ".." in result.parts
            or str(result) != name or "\0" in name):
        raise ValueError
    return result


def identity(row, repo, tip):
    base, head = row["base"], row["head"]
    if (not positive(row["number"]) or row["state"] != "open"
            or base["repo"]["full_name"] != repo or base["ref"] != "main"
            or base["sha"] != tip or not sha(head["sha"])):
        raise ValueError
    source = head["repo"]["full_name"]
    if not isinstance(source, str) or not source:
        raise ValueError
    return row["number"], source, head["sha"]


def open_pulls(repo, tip):
    pulls = {}
    for row in list_rows(PULLS + "?state=open&base=main&per_page=100", "开放 PR"):
        number, source, head = identity(row, repo, tip)
        if number in pulls:
            raise ValueError
        pulls[number] = (source, head)
    return {n: head for n, (source, head) in pulls.items() if source == repo}


def pull_paths(number, head, repo, tip):
    endpoint = f"{PULLS}/{number}"
    detail = read_api(endpoint)
    if identity(detail, repo, tip) != (number, repo, head):
        raise ValueError
    rows = list_rows(endpoint + "/files?per_page=100", "PR 文件")
    if not positive(detail["changed_files"]) or len(rows) != detail["changed_files"]:
        raise ValueError
    paths = {path(row["filename"]) for row in rows}
    if len(paths) != len(rows):
        raise ValueError
    for row in rows:
        if row["status"] == "renamed":
            paths.add(path(row["previous_filename"]))
        elif row["status"] not in {"added", "removed", "modified", "changed", "copied"}:
            raise ValueError
    return paths


def local_commit(ref):
    commit = git("rev-parse", "--verify", f"{ref}^{{commit}}")
    if not sha(commit):
        raise ValueError
    return commit


def local_paths(head, tip):
    if git("rev-parse", "--is-shallow-repository") != "false":
        raise ValueError
    common, = git("merge-base", "--all", tip, head).splitlines()
    names = git("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv",
                "--ignore-submodules=none", common, head, "--")
    return {path(name) for name in names.split("\0") if name}, common != tip


def main():
    parser = Parser(description=__doc__, allow_abbrev=False)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--pr", type=int, help="本次同仓开放 main PR 编号，比较时排除自身")
    source.add_argument("--head", help="本地 HEAD 或完整提交 SHA，仅比较已提交改动，包含全部同仓开放 main PR")
    args = parser.parse_args()
    if ((args.pr is not None and args.pr < 1)
            or (args.head is not None and args.head != "HEAD" and not sha(args.head))):
        parser.error("候选无效")
    os.environ.update(GIT_NO_REPLACE_OBJECTS="1", GIT_NO_LAZY_FETCH="1", GIT_TERMINAL_PROMPT="0")
    try:
        check(args.pr, args.head)
    except (KeyError, ValueError, TypeError, OSError, subprocess.SubprocessError, VerificationError):
        print("路径重叠未知，无法核实完整范围")
        return 2


def check(subject, ref):
    local = local_commit(ref) if ref else None
    repo = read_api(ROOT)["full_name"]
    if not isinstance(repo, str) or not repo:
        raise ValueError
    tip = branch_tip("main")
    pulls = open_pulls(repo, tip)
    if local:
        targets, behind = local_paths(local, tip)
    else:
        targets = pull_paths(subject, pulls[subject], repo, tip)
    counts = {n: overlap(targets, pull_paths(n, head, repo, tip))
              for n, head in pulls.items() if n != subject}
    if open_pulls(repo, tip) != pulls or branch_tip("main") != tip:
        raise ValueError
    if local:
        if local_commit(ref) != local:
            raise ValueError
        print("仅含提交，" + ("本地候选未包含当前 main" if behind else "本地候选已包含当前 main"))
    print(f"仅供提示，本次 {len(targets)} 个路径，其他同仓开放 main PR 共 {len(counts)} 个")
    for number, count in sorted(counts.items()):
        print(f"#{number} 重叠 {count}")


if __name__ == "__main__":
    sys.exit(main())
