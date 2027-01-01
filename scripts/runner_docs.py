"""仅供 affected 使用的普通文档边界与离线检查。"""

from functools import lru_cache
from pathlib import Path
import posixpath
import re
import stat
import subprocess
import sys
from urllib.parse import unquote


# 逐项核实用途；新增生成器、嵌入或运行时输入时同步移出。会话钩子解析的
# AGENTS.md、知识索引、技能与工作区不在此列。不得按后缀放行整个目录。
DOCUMENTS = frozenset("""
README.md CODING_STANDARDS.md GLOSSARY.md
.trellis/research/README.md .trellis/research/codex-cli-custom-provider.md
.trellis/research/db-traffic-baseline.md .trellis/research/dubias-model-detection.md
.trellis/research/github-existing-projects.md .trellis/research/go-native-proxy-library-evaluation.md
.trellis/research/new-api-log-throughput.md .trellis/research/new-api-request-cost.md
.trellis/research/sub2api-request-cost.md .trellis/spec/guides/batch-generation.md
.trellis/spec/guides/delivery-assurance.md .trellis/spec/guides/go-package-boundaries.md
.trellis/spec/guides/go-project-layout.md .trellis/spec/guides/logging.md .trellis/spec/guides/mini-memory.md
.trellis/spec/guides/relay-detection.md .trellis/spec/guides/relay-workspace.md docs/agents/domain.md
docs/agents/issue-tracker.md docs/agents/triage-labels.md docs/astra-capability-baseline.md
docs/billing-upgrade.md docs/browser-extension-import-acceptance-report.md
docs/browser-extension-import-acceptance.md docs/codex-cli.md docs/codex-overview-fixtures.md
docs/db-connections.md docs/db-traffic-pools.md docs/db-traffic-probes.md docs/db-traffic-reads.md
docs/db-traffic-rehearsal.md docs/db-traffic-results.md docs/db-traffic.md docs/deployment.md
docs/delivery-benchmark.md docs/group-ranking-performance.md docs/history-pages.md docs/issue-check.md docs/logging.md
docs/model-fingerprint-acceptance.md docs/model-fingerprint-design.md docs/mysql-test-environment.md
docs/new-api-channels.md docs/pelican-acceptance.md docs/ranking-marker-compatibility.md
docs/relay-stations.md docs/request-billing-acceptance.md docs/request-billing.md
docs/resource-management.md docs/shared-database-rehearsal.md docs/test-environment.md docs/test-framework.md docs/test-upstream.md
""".split())


def plain_file(name):
    path = Path(name)
    return (not any(parent.is_symlink() for parent in path.parents) and not path.is_symlink()
            and (not path.exists() or (path.is_file() and not path.stat().st_mode & stat.S_IXUSR)))


def eligible(git, paths, base, commit):
    if not paths or not set(paths) <= DOCUMENTS:
        return False
    if commit:
        # range 扫描只覆盖 base..commit；反向或分叉比较可能漏掉目标文件。
        if git("merge-base", base, commit) != base:
            return False
    for revision in (base, commit):
        if revision:
            entries = git("ls-tree", "-r", "-z", "--end-of-options", revision, "--", *paths)
        else:
            if not all(map(plain_file, paths)):
                return False
            entries = git("ls-files", "--stage", "-z", "--", *paths)
        if any(entry and not entry.startswith("100644 ") for entry in entries.split("\0")):
            return False
    return True


def markdown(text):
    headings, links, prose = set(), [], []
    suffixes = {}
    fence = None
    for line in text.splitlines():
        marker = re.match(r"^ {0,3}(`{3,}|~{3,})(.*)$", line)
        if fence:
            if marker and marker[1].startswith(fence) and not marker[2].strip():
                fence = None
            continue
        if marker:
            fence = marker[1]
            prose.append("")
            continue
        if heading := re.match(r"^ {0,3}#{1,6}\s+(.+)", line):
            slug = re.sub(r"[^\w -]", "", heading[1].strip().lower()).replace(" ", "-")
            anchor = slug
            while anchor in headings:
                suffixes[slug] = suffixes.get(slug, 0) + 1
                anchor = f"{slug}-{suffixes[slug]}"
            headings.add(anchor)
        prose.append(line)
    # 链接目标与行内代码均可跨行，但不能穿过空行或代码围栏。
    for paragraph in re.split(r"\n[ \t]*\n", "\n".join(prose)):
        paragraph = re.sub(r"(?<!`)(`+)(?!`).*?(?<!`)\1(?!`)", "", paragraph, flags=re.S)
        headings.update(re.findall(r'<a (?:id|name)="([^"]+)"', paragraph))
        links.extend(re.findall(r"""<(?:a|img)\s+[^>]*?\b(?:href|src)=["']([^"']+)["']""", paragraph, re.I))
        for match in re.finditer(r"(?:\]\(\s*|^[ \t]*\[[^]\n]+\]:\s*)(?:<([^>]+)>|([^\s)]+))", paragraph, re.M):
            links.append(match[1] or match[2])
    return headings, links, fence


def check_documents(git, paths, commit):
    if commit:
        files = set(git("ls-tree", "-r", "--name-only", "-z", commit).split("\0"))
    else:
        files = set(git("ls-files", "--cached", "--others", "--exclude-standard", "-z").split("\0"))
        files = {name for name in files if name and Path(name).is_file() and (name not in DOCUMENTS or plain_file(name))}

    @lru_cache(None)
    def parse(path):
        text = git("cat-file", "blob", f"{commit}:{path}", strip=False) if commit else Path(path).read_text(encoding="utf-8")
        headings, links, fence = markdown(text)
        if path in paths and (fence or not text.strip() or "\0" in text or not text.endswith("\n")
                              or re.search(r"[ \t]+$", text, re.MULTILINE)):
            raise RuntimeError(f"{path} 格式无效，请核对正文、行尾空白、换行和代码围栏")
        return headings, links

    referring = files & (DOCUMENTS | {"docs/agents/feature-map.md"})
    if set(paths) - files:
        # 技能定义引用普通文档时只依赖文件存在，删除或改名才检查这些入链。
        referring.update(path for path in files if re.fullmatch(r"\.agents/skills/[^/]+/SKILL\.md", path))
    for path in sorted(referring):
        if not commit and not plain_file(path):
            raise RuntimeError(f"{path} 不能作为普通文件检查引用")
        for href in parse(path)[1]:
            if re.match(r"(?:https?://|mailto:|//)", href, re.I):
                continue
            name, _, anchor = href.partition("#")
            name = unquote(name.partition("?")[0])
            target = posixpath.normpath(posixpath.join(posixpath.dirname(path), name)) if name else path
            if path not in paths and target not in paths:
                continue
            if target not in files and not any(item.startswith(target + "/") for item in files):
                raise RuntimeError(f"{path} 的本地链接目标不存在")
            if anchor and target in DOCUMENTS and unquote(anchor) not in parse(target)[0]:
                raise RuntimeError(f"{path} 的本地标题锚点不存在")


def receipt(report):
    return dict(base=report["base"], commit=report["commit"], checks=["diff", "format", "links", "sensitive"])


def check(git, report, env):
    base = report["base"]
    target = [report["commit"]] if report["formal"] else []
    try:
        git("diff", "--check", "--no-ext-diff", "--no-textconv", "--end-of-options", base, *target, "--")
    except RuntimeError:
        raise RuntimeError("文档 Git 差异检查失败，请核对 git diff --check") from None
    try:
        check_documents(git, report["selection"]["paths"], report["commit"] if target else None)
    except (OSError, UnicodeError):
        raise RuntimeError("无法读取 UTF-8 文档") from None
    scan = ["range", base, *target] if target else ["working"]
    result = subprocess.run([sys.executable, "-I", "-B", "scripts/check_sensitive.py", *scan],
                            env=dict(env, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="", GIT_NO_REPLACE_OBJECTS="1"),
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if result.returncode:
        raise RuntimeError("文档敏感信息检查失败，请单独运行敏感信息检查核实")
    return receipt(report)
