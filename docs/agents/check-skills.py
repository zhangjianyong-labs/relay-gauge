"""按需核对项目技能发现与引用，不调用模型。"""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import threading

ROOT = Path(__file__).resolve().parents[2]
SKILLS = ROOT / ".agents/skills"
INDEX = ROOT / "docs/agents/skills.md"


def check_files():
    table = INDEX.read_text(encoding="utf-8")
    rows = re.findall(r"^\| `([a-z0-9-]+)` \| (显式|按需) \|", table, re.M)
    entries = dict(rows)
    files = {p.parent.name: p for p in SKILLS.glob("*/SKILL.md")}
    if not files or len(rows) != len(entries) or entries.keys() != files.keys():
        raise ValueError("技能清单重复或与仓库目录不符")
    for name, path in files.items():
        if path.resolve() != path:
            raise ValueError(f"{name} 请使用仓库内真实文件")
        text = path.read_text(encoding="utf-8")
        header, sep, body = text.removeprefix("---\n").partition("\n---\n")
        descriptions = re.findall(r"^description: (.+)$", header, re.M)
        if (not text.startswith("---\n") or not sep or not body.strip()
                or re.findall(r"^name: (.+)$", header, re.M) != [name]
                or len(descriptions) != 1 or not descriptions[0].strip(" '\"")):
            raise ValueError(f"{name} 头字段或正文缺失")
        policy = path.parent / "agents/openai.yaml"
        if policy.resolve() != policy:
            raise ValueError(f"{name} 请使用仓库内真实策略文件")
        config = policy.read_text(encoding="utf-8") if policy.exists() else ""
        explicit = re.search(r"^policy:\n  allow_implicit_invocation: false$", config, re.M)
        if bool(explicit) != (entries[name] == "显式") or (
                not explicit and "allow_implicit_invocation" in config):
            raise ValueError(f"{name} 的调用策略与清单不符或格式不受支持")
        for ref in re.findall(r"(?:\$|(?<!\w)`/)([a-z][a-z0-9-]*)\b", text + config):
            if ref not in entries:
                raise ValueError(f"{name} 引用了未知技能 {ref}")
        for ref in re.findall(r"\]\(([^#()<]+)(?:#[^)]*)?\)", text):
            if "://" in ref:
                continue
            target = (path.parent / ref).resolve()
            if ROOT not in target.parents or not target.is_file():
                raise ValueError(f"{name} 有无法读取的仓库引用 {ref}")
    explicit_count = list(entries.values()).count("显式")
    print(f"技能与引用通过，共 {len(files)} 项，显式 {explicit_count}，按需 {len(files) - explicit_count}")
    return files


def check_client(binary, files):
    # 使用独立主目录。仅复制技能定义，不带入项目钩子、个人凭据或工作流。
    with tempfile.TemporaryDirectory() as temp:
        home = Path(temp).resolve()
        repo = home / "repo"
        (repo / ".git").mkdir(parents=True)
        for name, path in files.items():
            dest = repo / ".agents/skills" / name
            dest.mkdir(parents=True)
            shutil.copyfile(path, dest / "SKILL.md")
            config = path.parent / "agents/openai.yaml"
            if config.exists():
                (dest / "agents").mkdir()
                shutil.copyfile(config, dest / "agents/openai.yaml")
        (home / "config.toml").write_text(
            f'[projects.{json.dumps(str(repo), ensure_ascii=False)}]\ntrust_level = "trusted"\n',
            encoding="utf-8",
        )
        env = dict(HOME=temp, CODEX_HOME=temp, PATH=os.environ["PATH"],
                   HTTPS_PROXY="http://127.0.0.1:1", HTTP_PROXY="http://127.0.0.1:1")
        with subprocess.Popen([binary, "app-server", "--stdio"], cwd=repo, env=env,
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL, encoding="utf-8") as proc:
            timer = threading.Timer(25, proc.kill)
            timer.start()
            try:
                rpc(proc, "initialize", {"clientInfo": {"name": "skillcheck", "version": "1"}}, 1)
                rpc(proc, "initialized", {})
                result = rpc(proc, "skills/list", {"cwds": [str(repo)], "forceReload": True}, 2)
            finally:
                timer.cancel()
                proc.kill()
        entry, = result["data"]
        skills = [item for item in entry["skills"] if item["scope"] == "repo"]
        found = {item["name"]: Path(item["path"]) for item in skills if item["enabled"]}
        expected = {name: repo / path.relative_to(ROOT) for name, path in files.items()}
        if entry["errors"] or len(skills) != len(files) or found != expected:
            raise ValueError("客户端未完整发现并启用仓库技能，检查版本、来源及格式")
    print(f"客户端发现 {len(found)} 项仓库技能，临时副本已清理，模型效果未评估")


def rpc(proc, method, params, request_id=None):
    request = {"method": method, "params": params}
    if request_id is not None:
        request["id"] = request_id
    print(json.dumps(request), file=proc.stdin, flush=True)
    if request_id is not None:
        for line in proc.stdout:
            response = json.loads(line)
            if response.get("id") == request_id:
                if "result" in response:
                    return response["result"]
                break
        raise ValueError(f"{method} 未完成或超时")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--client", help="另用指定的 Codex CLI 核对本机发现结果")
    args = parser.parse_args()
    try:
        inventory = check_files()
        if args.client:
            check_client(args.client, inventory)
        else:
            print("客户端未运行，模型效果未评估")
    except ValueError as exc:
        raise SystemExit(str(exc)) from None
    except (OSError, KeyError, TypeError):
        raise SystemExit("无法读取文件、执行客户端或解析发现结果") from None
