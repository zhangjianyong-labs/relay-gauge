"""只读核实交付范围，发布批次中的其他任务不参与本组部署判断。"""

from pathlib import PurePosixPath
import re

import delivery_check as audit
from issue_check import VerificationError, list_rows


def require(condition, reason):
    if not condition:
        raise VerificationError(reason)


def changes(pr):
    number = pr["number"]
    error = f"PR #{number} 文件清单缺失、重复或不完整，请核实全部分页及重命名前后路径后重新预览"
    require(audit.positive(pr.get("changed_files")), error)
    rows = list_rows(f"{audit.ROOT}/pulls/{number}/files?per_page=100", "PR 文件")
    require(len(rows) == pr["changed_files"], error)
    names = set()
    manifest = []
    for row in rows:
        require(isinstance(row, dict) and isinstance(row.get("filename"), str)
                and row["filename"] not in names and row.get("status") in
                ("added", "removed", "modified", "changed", "copied", "renamed"), error)
        names.add(row["filename"])
        previous = row.get("previous_filename")
        if row["status"] == "renamed" or "previous_filename" in row:
            require(isinstance(previous, str) and previous != row["filename"], error)
        for name in (row["filename"], previous):
            if name is None:
                continue
            path = PurePosixPath(name)
            require(path.parts and not path.is_absolute() and ".." not in path.parts
                    and name == str(path) and name.isprintable() and "\\" not in name, error)
        manifest.append((row["filename"], row["status"], previous))
    return sorted(manifest)


def non_runtime(path):
    if path == "deploy/test-deploy-local.sh":
        return True
    # web/*.js 等会嵌入程序，不能仅凭文件名含 test 或说明字样放行。
    return bool(re.fullmatch(
        r"(?:README|AGENTS|GLOSSARY|CODING_STANDARDS|CONTRIBUTING|CHANGELOG)\.md"
        r"|(?:docs|\.trellis)/.+\.md|\.agents/skills/.+|\.github/.+"
        r"|scripts/[^/]+\.(?:py|sh)|(?:.*/)?[^/]+_test\.go", path))


def deployment_reason(path):
    if non_runtime(path):
        return None
    if path in {"deploy/deploy-local.sh", "deploy/deploy-ecs2.sh", "deploy/ecs2-upgrade.sh"}:
        return "生产部署脚本"
    if (re.fullmatch(r"web/[^/]+\.(?:html|css|js)", path)
            or path == "internal/relaygauge/quality_closure_preview.sql"
            or path.startswith(("browser-extension/", "internal/dubiaspackage/builtin/", "internal/responses/catalog/"))):
        return "运行时嵌入内容或相关资源"
    if path.endswith(".go"):
        return "Go 源码可能进入运行版本"
    return "用途不明，无法排除运行影响"


def deployment_scope(pulls, *, preview=False):
    manifest = {}
    files = set()
    triggers = []
    for pr in pulls:
        manifest[pr["number"]] = changes(pr)
        for name, _, previous in manifest[pr["number"]]:
            label = f"{previous} → {name}" if previous else name
            for path, side in ((previous, "原路径，"), (name, "新路径，" if previous else "")):
                if path is None:
                    continue
                files.add(path)
                reason = deployment_reason(path)
                if reason:
                    triggers.append(f"PR #{pr['number']} 需部署 {label}（{side}{reason}）")
    if preview:
        for line in triggers:
            print(line)
    return dict(files=len(files), requires_deployment=bool(triggers)), manifest


def discover_pr(repository, parent):
    owner = repository.split("/")[0]
    rows = list_rows(f"{audit.ROOT}/pulls?state=all&base=main&head={owner}:task/{parent}&per_page=100", "任务 PR")
    require(len(rows) <= 1, "同一任务存在多个 PR，须用 --pr 指定并复核")
    if rows:
        return rows[0]["number"]
    events = list_rows(f"{audit.ROOT}/issues/{parent}/timeline?per_page=100", "工单关联")
    matches = set()
    for event in events:
        if event["event"] != "cross-referenced":
            continue
        issue = event["source"].get("issue")
        if (issue and issue["repository_url"] == f"https://api.github.com/repos/{repository}"
                and issue.get("pull_request", {}).get("merged_at")):
            require(audit.positive(issue["number"]), "工单关联 PR 编号异常")
            matches.add(issue["number"])
    require(len(matches) <= 1, "有多个已合并的关联 PR，须用 --pr 指定并复核")
    return next(iter(matches), None)


def discover_release(scope):
    owner = scope.repository.split("/")[0]
    rows = list_rows(f"{audit.ROOT}/pulls?state=closed&base=main&head={owner}:reg&per_page=100", "发布 PR")
    candidates = [row for row in rows if row.get("merged_at") and row["merged_at"] >= scope.pr_info["merged_at"]]
    # 先查最早的可能发布，仍须另查 PR 实体、源提交、合并提交和主线包含关系。
    require(candidates, "尚无可核实的发布 PR，核实合入 main 进度")
    earliest = min(row["merged_at"] for row in candidates)
    found = [row["number"] for row in candidates if row["merged_at"] == earliest]
    require(len(found) == 1 and audit.positive(found[0]), "发布 PR 不唯一，请指定 --verified-release-pr")
    return found[0]


def issue_status(scope):
    rows = {}
    for n, issue in scope.issues.items():
        version = scope.children.get(n, scope)
        result = audit.AuditResult(n, version.pr)
        audit.check_record(issue, scope.allowed[n], result, comments=scope.rows[n][1])
        is_closed = issue.state == "closed" and issue.state_reason == "completed"
        accepted = is_closed and issue.complete and not result.diagnostics
        rows[str(n)] = dict(state=issue.state, unchecked=len(issue.missing), pr=version.pr,
                            merge=version.merge, ci=version.ci, accepted=accepted,
                            record_verified=not result.diagnostics, dependencies=scope.graph[n],
                            next="已验收关闭" if accepted else "核对交付记录" if result.diagnostics
                            else "逐项核对清单" if not issue.complete else "关单前复核",
                            diagnostics=result.diagnostics)
    return rows
