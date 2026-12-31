"""在隔离的本地副本复验换机流程，仅运行已审阅且可信的提交。"""

import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
PYTHON = ("python3", "-I", "-B")


class Failed(Exception):
    pass


def rehearse(base, revision):
    home, tools, repo = base / "home", base / "bin", base / "project"
    for folder in (home, tools, repo):
        folder.mkdir()
    # 从空环境开始。只向子进程提供本次用到的程序，不引入 gh、下载器或个人工作流。
    env = {
        "PATH": str(tools), "HOME": str(home), "TMPDIR": str(base),
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_ALLOW_PROTOCOL": "file", "GIT_TERMINAL_PROMPT": "0",
        "GIT_NO_LAZY_FETCH": "1", "LC_ALL": "C", "PYTHONUTF8": "1",
    }
    (tools / "python3").symlink_to(sys.executable)
    for name in ("git", "bash", "dirname", "rm", "gitleaks"):
        executable = shutil.which(name)
        if executable:
            (tools / name).symlink_to(Path(executable).absolute())

    def run(label, *cmd, cwd=repo, code=0, expect=()):
        try:
            result = subprocess.run(cmd, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                                    capture_output=True, encoding="utf-8", errors="replace", timeout=120)
        except (OSError, subprocess.TimeoutExpired):
            raise Failed(f"{label} 无法启动或超时") from None
        if result.returncode != code or any(s not in result.stdout + result.stderr for s in expect):
            raise Failed(f"{label} 结果不符，退出码 {result.returncode}")
        return result.stdout.strip()

    if not (tools / "git").exists():
        raise Failed("缺少 Git，无法核实版本。可直接阅读仓库文档")
    sha = run("核实本地提交", "git", "rev-parse", "--verify", revision + "^{commit}", cwd=ROOT)
    if not re.fullmatch("[0-9a-f]{40}", sha) or revision not in ("HEAD", sha):
        raise Failed("提交不匹配，请提供完整提交 SHA")
    run("初始化", "git", "init", "--template=", "--quiet")
    run("从本地提取提交", "git", "fetch", "--no-tags", "--depth=1", str(ROOT), sha)
    run("检出", "git", "checkout", "--detach", sha)
    if run("核对版本", "git", "rev-parse", "HEAD") != sha or run("排除远端", "git", "remote"):
        raise Failed("隔离副本的提交或远端异常")
    print(f"commit={sha} Python={sys.version.split()[0]}")
    failed = []

    def version(name, flag):
        value = run(name, name, flag)
        match = re.search(r"\b\d+\.\d+(?:\.\d+)?\b", value)
        if not match:
            raise Failed(f"{name} 版本无法识别")
        print(f"{name}={match.group()}")
        return value

    def discover():
        entries = ("docs/agents/issue-tracker.md", "docs/test-environment.md",
                   "docs/deployment.md", "docs/issue-check.md")
        instructions = (repo / "AGENTS.md").read_text(encoding="utf-8")
        if any(item not in instructions or not (repo / item).is_file() for item in entries):
            raise Failed("协作、验证、安全或交付入口缺失")
        tracked = run("读取技能清单", "git", "ls-tree", "-r", "--name-only", sha,
                      "--", ".agents/skills", cwd=ROOT).splitlines()
        paths = {path.relative_to(repo).as_posix() for path in repo.glob(".agents/skills/*/SKILL.md")}
        if not paths or paths != {name for name in tracked if name.endswith("/SKILL.md")}:
            raise Failed("项目技能与源提交不一致")
        print(f"技能文件与源提交一致，共 {len(paths)} 项")
        if (repo / "docs/agents/check-setup.py").is_file():
            run("技能目录与引用", *PYTHON, "docs/agents/check-skills.py")
            print("项目技能清单与引用检查通过")
        else:
            print("旧版本缺少换机入口，未验证新版技能目录与引用")

    def issues():
        draft = base / "draft.md"
        draft.write_text("## 验收标准\n- [ ] 可离线核对清单\n", encoding="utf-8")
        run("缺少 gh", *PYTHON, "scripts/issue_check.py", "1", code=2, expect=("无法执行 gh",))
        run("合成草稿", *PYTHON, "scripts/issue_check.py", "--draft", draft, expect=("1 项未勾选",))
        result = run("工单专项", *PYTHON, "scripts/run_python_suite.py", "scripts/test_issue_check.py",
                     expect=("suite_passed=",))
        count = re.search(r"^suite_passed=([1-9][0-9]*)$", result, re.MULTILINE)
        if not count:
            raise Failed("未能核实工单专项执行数量")
        print(f"无 gh 时线上查询受阻，离线草稿通过，工单专项通过 {count[1]} 项")

    def hooks():
        version("git", "--version")
        version("bash", "--version")
        if not all((tools / name).exists() for name in ("dirname", "rm")):
            raise Failed("钩子安装需要 dirname 和 rm")
        if not (tools / "gitleaks").exists() or version("gitleaks", "version") != "8.30.1":
            raise Failed("缺少指定版本 Gitleaks 8.30.1，停止钩子安装与提交预检")
        check = (*PYTHON, "scripts/commit_preflight.py")
        run("未安装钩子", *PYTHON, "scripts/security_hooks.py", code=1, expect=("config=not-installed",))
        rules = home / ".config" / "relaygauge" / "sensitive-patterns.json"
        rules.parent.mkdir(parents=True)
        rules.write_text('["' + base.name + '.example.invalid"]', encoding="utf-8")
        rules.chmod(0o600)
        run("临时私有钩子安装与扫描", "./scripts/install-security-hooks.sh", "--private")
        run("独立提交预检", *check, expect=("mode=private", "public=ok", "private=ok"))
        rules.chmod(0o644)
        run("私有规则权限错误", *check, code=1, expect=("mode=private", "private=invalid"))
        rules.chmod(0o600)
        rules.rename(base / "backup")
        run("缺少私有规则", *check, code=1, expect=("mode=private", "private=missing"))
        (base / "backup").rename(rules)
        (tools / "gitleaks").unlink()
        run("缺少扫描工具", *check, code=1, expect=("gitleaks=missing", "private=ok"))
        print("临时钩子与独立预检通过。私有规则权限错误、规则缺失、工具缺失各自阻止提交")

    for label, action in (("只读调查", discover), ("定向验证", issues), ("安全预检", hooks)):
        try:
            action()
        except (Failed, OSError) as error:
            print(f"{label}失败，{error if isinstance(error, Failed) else '文件或权限异常'}")
            failed.append(label)
    if run("核对工作树", "git", "status", "--porcelain"):
        raise Failed("临时工作树产生意外改动")
    return int(bool(failed))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("commit", nargs="?", default="HEAD", help="本地完整提交 SHA，默认 HEAD")
    args = parser.parse_args()
    if args.commit != "HEAD" and not re.fullmatch("[0-9a-f]{40}", args.commit):
        parser.error("请提供完整提交 SHA")
    if sys.version_info < (3, 9):
        sys.exit("需要 Python 3.9+，可直接阅读仓库文档")
    try:
        with tempfile.TemporaryDirectory(prefix="setup-") as directory:
            try:
                status = rehearse(Path(directory).resolve(), args.commit)
            except Failed as error:
                print(error)
                status = 1
    except OSError:
        sys.exit("临时文件创建、访问或清理异常，请核对临时目录权限和本轮残留")
    print("临时环境已清理")
    return status


if __name__ == "__main__":
    sys.exit(main())
