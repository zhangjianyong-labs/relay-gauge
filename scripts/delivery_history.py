"""只读核实交付范围，发布批次中的其他任务不参与本组部署判断。"""

from pathlib import PurePosixPath
import re
from types import SimpleNamespace

import delivery_check as audit
from issue_check import VerificationError, list_rows, read_api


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


def linked_prs(issues):
    """分支和事件都只是定位线索。即使已有同名分支，也须查完整组的历史。"""
    parent = issues[0]
    owner = parent.repository.split("/")[0]
    rows = list_rows(f"{audit.ROOT}/pulls?state=all&base=main&head={owner}:task/{parent.number}&per_page=100",
                     "任务 PR")
    branches = {}
    for row in rows:
        require(isinstance(row, dict) and audit.positive(row.get("number")) and row["number"] not in branches,
                "任务 PR 编号异常或分页重复")
        branches[row["number"]] = row
    linked = {}
    for issue in issues:
        events = list_rows(f"{audit.ROOT}/issues/{issue.number}/timeline?per_page=100", "工单关联")
        seen = set()
        for event in events:
            require(isinstance(event, dict) and isinstance(event.get("event"), str), "工单关联事件不完整")
            if event["event"] != "cross-referenced":
                continue
            source = event.get("source")
            ref = source.get("issue") if isinstance(source, dict) else None
            require(isinstance(ref, dict) and isinstance(ref.get("repository_url"), str)
                    and re.fullmatch(r"https://api\.github\.com/repos/[\w.-]+/[\w.-]+", ref["repository_url"])
                    and audit.positive(ref.get("number")), "无法核实工单关联来源")
            if ref["repository_url"] != f"https://api.github.com/repos/{parent.repository}" or "pull_request" not in ref:
                continue
            require(isinstance(ref["pull_request"], dict), "工单关联 PR 字段异常")
            if "id" in event:
                require(audit.positive(event["id"]) and event["id"] not in seen, "工单关联事件编号异常或重复")
                seen.add(event["id"])
            linked.setdefault(ref["number"], set()).add(issue.number)
    return branches, linked


def inspect_candidate(pr, issues, row, listed):
    parent = issues[0]
    number = row["number"]
    result = audit.AuditResult(parent.number, number)
    target = pr["base"]["ref"]
    audit.check_target(pr, SimpleNamespace(pr=number, branch=target), parent.repository, result, strict=True)
    if listed is not None:
        require(target == "main" and pr["head"].get("ref") == f"task/{parent.number}"
                and all(listed[side]["sha"] == pr[side]["sha"] for side in ("head", "base") if side in listed)
                and all(listed[key] == pr[key] for key in ("state", "merged_at") if key in listed),
                f"查询期间 PR #{number} 的分支、版本或状态发生变化，请重新查询")
    declared = audit.check_scope(pr, issues, result, quiet=True)
    missing = sorted({issue.number for issue in issues} - declared)
    head = pr["head"]
    source = head.get("ref")
    if (not isinstance(head.get("repo"), dict) or head["repo"].get("full_name") != parent.repository
            or not isinstance(source, str) or not source.strip() or source == target
            or target not in ("reg", "main")):
        result.add("blocked", "pr", "PR 来源仓库或分支不符")
    elif target == "main":
        allowed = issues if pr["merged"] else [parent]
        if source not in {f"task/{item.number}" for item in allowed}:
            result.add("blocked", "pr", "主线 PR 任务分支不符")
    elif not pr["merged"]:
        result.add("pending", "pr", "历史 PR 尚未合入 reg")
    if not audit.sha(head.get("sha")) or not audit.sha(pr["base"].get("sha")):
        result.add("blocked", "pr", "PR 源提交或基线版本异常")
    if pr["merged"] and (pr["state"] != "closed" or pr["draft"] or not audit.sha(pr.get("merge_commit_sha"))
                         or not pr.get("merged_at")):
        result.add("blocked", "pr", "合并状态或版本异常")
    if not pr["merged"] and pr.get("merged_at") is not None:
        result.add("blocked", "pr", "PR 合并状态不一致")
    row.update(branch=target if target in ("reg", "main") else "其他",
               kind="历史集成" if target == "reg" else "主线任务" if target == "main" else "其他",
               state="merged" if pr["merged"] else pr["state"], draft=pr["draft"],
               declared=sorted(declared), uncovered=missing, diagnostics=result.diagnostics,
               selection="排除，见核验诊断" if result.diagnostics else "待指定")


def candidate_evidence(row, issues, state):
    """只有选中后完成的核验才能计入 CI、发布和交付记录。"""
    verified, missing, unverified = [], [], []
    if row["state"] != "merged":
        missing.append("合并提交")
    else:
        original = state.get("issues", {}).get(str(issues[0].number), {})
        (verified if original.get("ci") else unverified).append("原合并提交 CI")
        (verified if state.get("in_main") else unverified).append("主线包含关系")
    for issue in issues:
        number = issue.number
        current = state.get("issues", {}).get(str(number), {})
        if number not in row["declared"]:
            missing.append(f"#{number} 声明")
            continue
        complete = current["checked"] > 0 and not current["unchecked"] if current else issue.complete
        (verified if complete else missing).append(f"#{number} 清单完成")
        if current.get("record_verified"):
            verified.append(f"#{number} 交付记录")
        elif "record_verified" in current or issue.comment_count == 0:
            missing.append(f"#{number} 有效交付记录")
        else:
            unverified.append(f"#{number} 交付记录")
    row["evidence"] = dict(verified=verified, missing=missing, unverified=unverified)


def discover_pr(issues, explicit, state):
    require(explicit is None or audit.positive(explicit), "任务 PR 编号无效")
    branches, linked = linked_prs(issues)
    numbers = branches.keys() | linked.keys()
    if explicit is not None:
        numbers.add(explicit)
    if not numbers:
        return None
    pulls = {}
    choices = []
    for number in sorted(numbers):
        row = dict(number=number, task_branch=number in branches, linked_issues=sorted(linked.get(number, ())),
                   selection="尚未核实")
        state["candidates"].append(row)
        pr = pulls[number] = read_api(f"{audit.ROOT}/pulls/{number}")
        inspect_candidate(pr, issues, row, branches.get(number))
        candidate_evidence(row, issues, {})
        if not row["diagnostics"]:
            if explicit is None or explicit == number:
                choices.append(row)
            else:
                row["selection"] = "已指定其他 PR"
    for row in state["candidates"]:
        # 后建且声明重叠只表示可能补修，不能据此认定包含原合并或已经交付。
        created = pulls[row["number"]].get("created_at")
        row["follow_up_of"] = [other["number"] for other in state["candidates"]
                               if other["state"] == "merged" and other["branch"] == "reg"
                               and set(row["declared"]) & set(other["declared"])
                               and created and pulls[other["number"]].get("merged_at")
                               and created > pulls[other["number"]]["merged_at"]]
    if explicit is not None:
        require(choices, f"指定 PR #{explicit} 的身份、版本或整组声明未通过核验，请查看候选诊断")
    require(choices, "暂无可核实的整组 PR，请逐项核对各候选缺少的声明、版本与验收证据")
    require(len(choices) == 1, "多个 PR 符合整组范围，须用 --pr 指定并复核")
    chosen = choices[0]
    chosen["selection"] = "显式指定，已核对来源和声明" if explicit else "唯一符合来源和声明的候选"
    return pulls[chosen["number"]]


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
        audit.check_record(issue, scope.allowed[n], result, comments=scope.rows[n][1], merge=version.merge)
        is_closed = issue.state == "closed" and issue.state_reason == "completed"
        accepted = is_closed and issue.complete and not result.diagnostics
        rows[str(n)] = dict(state=issue.state, checked=issue.checked, unchecked=len(issue.missing), pr=version.pr,
                            merge=version.merge, ci=version.ci, accepted=accepted,
                            record_verified=not result.diagnostics, dependencies=scope.graph[n],
                            next="已验收关闭" if accepted else "核对交付记录" if result.diagnostics
                            else "逐项核对清单" if not issue.complete else "关单前复核",
                            diagnostics=result.diagnostics)
    return rows
