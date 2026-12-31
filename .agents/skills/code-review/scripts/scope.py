"""只读列出审查对象。补丁仅在本地计算摘要，不作为审查结论。"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys


class Gap(Exception):
    """无法完整确定或读取请求的范围。"""


def git(*args, allowed=(0,), stdin=b""):
    result = subprocess.run(
        ["git", "--no-optional-locks", "--literal-pathspecs",
         "-c", "core.fsmonitor=false", *args],
        env=dict(os.environ, LC_ALL="C", GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="",
                 GIT_NO_REPLACE_OBJECTS="1"), input=stdin,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
    )
    if result.returncode not in allowed:
        raise Gap(f"git {args[0]} 失败")
    if b"warning:" in result.stderr or b"error:" in result.stderr:
        raise Gap(f"git {args[0]} 发出警告，需核对读取范围")
    return result.stdout


def resolve(ref, label):
    try:
        return git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}").decode().strip()
    except Gap:
        raise Gap(f"无法解析{label}") from None


def layers(args, report):
    local = args.mode in ("implementation", "staged")
    target = report["target"] = resolve("HEAD" if local else args.target, "目标")
    if args.mode != "staged":
        try:
            base = report["base"] = resolve(args.base, "基准")
            if args.mode in ("branch", "pr"):
                bases = git("merge-base", "--all", base, target).decode().splitlines()
                if len(bases) != 1:
                    raise Gap("无法确定唯一共同祖先")
                base = bases[0]
            else:
                git("merge-base", "--is-ancestor", base, target)
            report["from"] = base
            yield "committed", [base, target]
        except Gap as error:
            report["gaps"].append(f"committed: {error}")
    if local:
        yield "staged", ["--cached", target]
    if args.mode == "implementation":
        yield "unstaged", []
        yield "untracked", None


DIFF = ("diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames",
        "--ignore-submodules=none", "--full-index")


def guard_filters(paths):
    keys = git("config", "-z", "--name-only", "--get-regexp",
               r"^filter\..*\.(clean|process)$", allowed=(0, 1))
    if not keys or not paths:
        return
    drivers = {key.split(b".", 1)[1].rsplit(b".", 1)[0] for key in keys.split(b"\0") if key}
    data = git("check-attr", "-z", "--stdin", "filter",
               stdin=b"".join(os.fsencode(path) + b"\0" for path in paths))
    if drivers.intersection(data.split(b"\0")[2::3]):
        raise Gap("可能执行外部过滤器，未读取该层")


def guard_worktree(wanted, report):
    tracked = []
    for entry in git("ls-files", "-v", "-z").split(b"\0"):
        if not entry:
            continue
        name = os.fsdecode(entry[2:])
        tracked.append(name)
        if (not wanted or name in wanted) and (entry[:1].islower() or entry.startswith(b"S")):
            report["gaps"].append(f"unstaged {name}: 索引标记可能隐藏本地修改")
    # 枚举差异本身就可能触发 clean/process，必须先覆盖整个待枚举集合。
    guard_filters(tracked)


def changes(revisions):
    if revisions is None:
        data = git("ls-files", "-z", "--others", "--exclude-standard")
        return {os.fsdecode(name): "A" for name in data.split(b"\0") if name}
    data = git(*DIFF, "--name-status", "-z", *revisions, "--")
    fields = data.split(b"\0")[:-1]
    entries = {}
    for status, name in zip(fields[::2], fields[1::2]):
        # 冲突路径可能同时有 U 和 M，必须保留冲突状态。
        key = os.fsdecode(name)
        if entries.get(key) != "U":
            entries[key] = status.decode()
    return entries


def patch(revisions, name, status):
    if status not in ("A", "D", "M", "T"):
        raise Gap("冲突或未知变更类型")
    if not revisions and status != "D":
        path = Path(name)
        if path.is_symlink() or not path.is_file():
            raise Gap("需单独核查链接或特殊文件")
    if revisions is None:
        data = git(*DIFF, "--no-index", "--", os.devnull, "./-" if name == "-" else name, allowed=(1,))
    else:
        data = git(*DIFF, f"--diff-filter={status}", *revisions, "--", name)
    if not data:
        raise Gap("无法读取差异或文件已变化")
    if any(marker in data for marker in (b"\nBinary files ", b"\n+Subproject commit ", b"\n-Subproject commit ")):
        raise Gap("需单独核查二进制或子模块")
    return data


def scope(args):
    if git("rev-parse", "--show-prefix").strip():
        raise Gap("请从仓库根目录运行")
    report = {"mode": args.mode, "layers": {}, "gaps": []}
    wanted = set(args.path)
    unmatched = wanted.copy()
    for layer, revisions in layers(args, report):
        try:
            if layer == "unstaged":
                guard_worktree(wanted, report)
            entries = changes(revisions)
            selected = wanted.intersection(entries) if wanted else entries.keys()
            if layer == "untracked":
                guard_filters(selected)
        except Gap as error:
            report["gaps"].append(f"{layer}: {error}")
            continue
        unmatched.difference_update(selected)
        files = []
        report["layers"][layer] = {"files": files, "excluded": len(entries) - len(selected)}
        for name in sorted(selected):
            try:
                data = patch(revisions, name, entries[name])
                files.append({"path": name, "status": entries[name],
                              "sha256": hashlib.sha256(data).hexdigest()})
            except (Gap, OSError) as error:
                reason = str(error) if isinstance(error, Gap) else "无法读取目标"
                report["gaps"].append(f"{layer} {name}: {reason}")
    for name in sorted(unmatched):
        report["gaps"].append(f"未匹配指定文件 {name}")
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("mode", choices=("implementation", "staged", "branch", "pr", "candidate"))
    parser.add_argument("--base")
    parser.add_argument("--target")
    owner = parser.add_mutually_exclusive_group()
    owner.add_argument("--path", action="append", default=[], help="已确认归属的仓库相对文件，可重复")
    owner.add_argument("--all", action="store_true", help="已确认全部变更属于审查对象")
    args = parser.parse_args()
    if args.mode == "implementation" and not (args.path or args.all):
        parser.error("需确定归属，指定 --path 或确认全部归属后使用 --all")
    if args.mode == "staged":
        if args.base or args.target:
            parser.error("staged 仅比较 HEAD 与索引")
    elif not args.base:
        parser.error("需要 --base")
    if args.mode in ("branch", "pr", "candidate"):
        if not args.target:
            parser.error("需要 --target")
    elif args.target:
        parser.error("本地审查的提交端固定为 HEAD")
    try:
        report = scope(args)
    except Gap as error:
        report = {"gaps": [str(error)]}
    except OSError:
        report = {"gaps": ["无法执行 Git"]}
    print(json.dumps(report, ensure_ascii=False))
    return 2 if report["gaps"] else 0


if __name__ == "__main__":
    sys.exit(main())
