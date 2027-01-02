"""按已审阅的本地计划交付同一仓库的父单和直接子单。"""

from contextlib import ExitStack, redirect_stdout
from dataclasses import replace
import fcntl
from graphlib import CycleError, TopologicalSorter
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).resolve().parent))
import delivery_check as audit
import delivery_decisions as decisions
import delivery_history
import delivery_review as review
from delivery_review import CommentError
from delivery_graph import read_group
from delivery_stats import stats
from issue_check import (RequestDenied, VerificationError, check_issues, parse_issue,
                         pending_lines, read_api, rejected)


PARENT_NEXT = '待发布：合入 main 并完成本地部署'


def require(condition, reason):
    if not condition:
        raise VerificationError(reason)


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=False).encode()).hexdigest()


def order(parent, graph):
    edges = dict(graph)
    edges[parent] = set(graph) - {parent}
    try:
        return list(TopologicalSorter(edges).static_order())
    except CycleError:
        raise VerificationError('工单依赖成环或子单依赖父单') from None


def checked_body(body, lines):
    require(isinstance(lines, list) and all(map(audit.positive, lines)) and lines == pending_lines(body),
            '待勾选行与逐项确认不符')
    parts = body.splitlines(keepends=True)
    for index in lines:
        parts[index - 1] = parts[index - 1].replace('[ ]', '[x]', 1)
    return ''.join(parts)


def require_verification(verification):
    evidence = audit.VERIFIED.search(verification)
    require(evidence and not audit.CONDITIONAL.search(verification, 0, evidence.start()), '验证须单独给出实测通过结论')


def draft(issue, data, merge, commits, history):
    summary, verification, manual = data['summary'], data['verification'], data['manual']
    require(all(isinstance(value, str) and all(char.isprintable() for char in value)
                for value in (summary, verification, manual)) and len(summary.strip()) >= 3 and verification.strip(),
            f'#{issue.number} 须填写单行摘要与实测结果')
    if manual or data.get('review', {}).get('manual') or audit.needs_manual_review(issue, summary + '\n' + verification):
        require(re.fullmatch(r'(通过|不适用)：\S.+', manual.strip()), '人工验收需在 manual 填写结论及依据')
    require_verification(verification)
    require(isinstance(data['commits'], list) and all(value in commits for value in data['commits']),
            '提交不在本次 PR 中')
    links = [f'https://github.com/{issue.repository}/commit/{value}'
             for value in dict.fromkeys([merge, *data['commits']])]
    fields = [f'改动：{summary}', *links, history, f'验证：{verification}']
    prior = data.get("history", "")
    require(isinstance(prior, str) and (not prior or prior.isprintable()), "历史处理结果须为单行")
    if prior:
        require(not re.search(r"[<>`~]", prior), "历史处理结果须为可见纯文本")
        require(re.search(r"已解决|已修复|复测通过|已恢复", prior), "请记录历史问题的处理结果")
        fields.extend(["历史：" + prior, "当前结论：通过"])
    if manual:
        fields.append('人工验收：' + ('已' if manual.startswith('通过') else '') + manual)
    fields.extend(decisions.statements(issue.number, data))
    if 'review' in data:
        require('revision' not in data, '复核须追加新记录，不能修改原评论')
        fields.extend(review.statements(issue.number, data['review'], merge))
    text = '\n\n'.join(filter(None, fields))
    result = audit.AuditResult()
    audit.check_explanation(issue, text, result)
    require(not result.pending, '；'.join(result.pending))
    return text


def pr_info(number, repository, branch='reg', *, known=None):
    require(audit.positive(number), 'PR 号无效')
    pr = known if known is not None else read_api(f'{audit.ROOT}/pulls/{number}')
    result = audit.AuditResult()
    merge = audit.check_pr(pr, SimpleNamespace(pr=number, branch=branch, ci_only=False), repository, result)
    require(merge, f'PR 未合并到目标仓库 {branch}')
    return pr, merge


def history_note(previous, repository, merge):
    if previous is None:
        return ''
    _, original = pr_info(previous, repository)
    require(audit.contains_merge(original, merge, strict=True), '补修未包含原合并提交')
    run = audit.exact_run(audit.workflow('reg'), original)
    url = f'https://github.com/{repository}'
    status = 'missing'
    if run is not None:
        path = audit.run_path(run, repository, 'reg', original)
        outcome = audit.verified_outcome(run, '原合并提交 CI')
        require(outcome != 'cancelled', '原 CI 已取消，须另行审查差异、覆盖并确认补充验收，不能批量关单')
        status = f'{outcome} {url}/{path}'
    return f'原 PR #{previous}：{url}/commit/{original}，原 CI 记录：{status}。本次按补修合并提交验收。'


def completed(issue):
    return issue.state == 'closed' and issue.state_reason == 'completed'


def refresh(scope):
    actor, body, tips, rows = read_group(scope.repository, scope.parent, scope.numbers, scope.pr, scope.branch,
                                          expected_pr=scope.pr_info)
    scope.tip = audit.checked_group_tip(scope.required_commit, tips, scope.tip)
    load_issues(scope, actor, body, rows)


def load_issues(scope, actor, body, rows, *, readonly=False):
    scope.actor, scope.rows = actor, rows
    scope.issues = {n: parse_issue(rows[n][0]) for n in scope.numbers}
    result = audit.AuditResult()
    scope.declared = audit.check_scope(dict(body_html=body), list(scope.issues.values()), result, quiet=True)
    require(not result.blockers and not result.pending, '；'.join(result.blockers + result.pending))
    scope.graph = {}
    for n, issue in scope.issues.items():
        raw, _, blockers = rows[n]
        require(issue.has_checklist and isinstance(raw['body'], str), f'#{n} 工单或清单异常')
        require(readonly or completed(issue) and issue.complete or issue.state == 'open' and
                any(user['login'] == actor for user in raw['assignees']), f'#{n} 未领取或关闭状态不符')
        for dep in blockers:
            key = dep['number']
            other = scope.issues.get(key)
            require(key != n, f'#{n} 存在循环依赖')
            if other:
                require((dep['state'], dep['state_reason']) == (other.state, other.state_reason),
                        f'#{n} 依赖状态不一致')
            else:
                require(dep['state'] == 'closed' and dep['state_reason'] == 'completed',
                        f'#{n} 的外部依赖 #{key} 尚未完成')
        scope.graph[n] = sorted(dep['number'] for dep in blockers)


def run_version(run, repository, merge):
    require(run and audit.verified_outcome(run, '合并提交 CI') == 'success', '合并提交 CI 未通过')
    return audit.run_path(run, repository, 'reg', merge)


def task_version(repository, pr, merge):
    report = audit.CIReport(pr['number'], 'main', merge_sha=merge)
    require(audit.task_source(repository, pr, report), '仅支持同仓库任务 PR 直接合入 main')
    pending = audit.inspect_run(repository, report, audit.CIQuery(None), task_pr=pr)
    require(not pending and not report.reasons and report.run.conclusion == 'success'
            and all(state == 'success' for state in report.jobs.values()), f"任务合并提交 CI 未通过（PR #{pr['number']}）")
    return audit.attempt_path(report.run.run_id, report.run.run_attempt)


def child_tasks(scope, pairs):
    """沿用独立任务的来源、合并轮次与评论归属核验，保留每个子任务自己的提交集合。"""
    scope.children = {}
    scope.allowed = dict.fromkeys(scope.numbers, scope.commits)
    seen = {scope.pr}
    for child, number in pairs:
        require(scope.branch == 'main' and child in scope.numbers and child != scope.parent
                and child not in scope.children and number not in seen and number not in scope.numbers,
                '独立任务须为主线整组已声明的直接子单、编号唯一、PR 独立')
        issue = scope.issues[child]
        require(completed(issue) and issue.complete, f'#{child} 独立任务尚未验收关闭或已重开')
        pr, merge = pr_info(number, scope.repository, 'main')
        require(audit.sha(pr['base'].get('sha')), f'#{child} 原任务 PR 基线版本异常')
        result = audit.AuditResult()
        audit.check_scope(pr, [issue], result, quiet=True)
        require(not result.blockers and not result.pending and pr['head']['ref'] == f'task/{child}',
                f'#{child} 原任务 PR 来源或声明范围不符')
        commits = audit.pr_commits(pr)
        head = pr['head']['sha']
        require(audit.sha(head) and head in commits, f'#{child} 原任务提交归属不符')
        audit.check_record(issue, commits, result, comments=scope.rows[child][1], merge=merge)
        require(not result.diagnostics, f'#{child} 原任务交付记录未通过')
        ci = task_version(scope.repository, pr, merge)
        require(ancestor_or_same(merge, scope.merge),
                f'#{child} 整组交付版本未包含原任务合并提交')
        scope.children[child] = SimpleNamespace(pr=number, pr_info=pr, merge=merge, ci=ci,
                                              repository=scope.repository, branch='main',
                                              commits_digest=digest([head, pr['merged_at'], sorted(commits)]))
        scope.allowed[child] = commits
        seen.add(number)
        print(f'独立子单 #{child} PR #{number} 合并 {merge}，CI {ci}')


def snapshot(parent, number, previous, plan=None, *, branch='reg', deployed=None, joint=False, child_pr=(),
             discovered=None):
    require(branch in ('reg', 'main') and (branch == 'reg' or previous is None),
            '仅支持 reg 或 main，原 PR 补修仅适用于 reg')
    require(previous is None or audit.positive(previous) and previous != number, '原 PR 号无效或与补修重复')
    if plan is None:
        issues = discovered[0] if discovered else check_issues(parent)
        repo = issues[0].repository
        require(all(item.repository == repo for item in issues), '跨仓库范围须人工处理')
        numbers = [item.number for item in issues]
    else:
        # 计划仅给出期望范围；当前仓库由 PR 确认，父子关系及完整成员由每次图查询确认。
        repo = plan['repository']
        numbers = [int(key) for key in plan['dependencies']]
        require(parent in numbers, '计划缺少父单，请重新预览')
    numbers = [parent, *sorted(n for n in numbers if n != parent)]
    pr, merge = pr_info(number, repo, branch, known=discovered[1] if discovered else None)
    source = pr.get("head")
    require(isinstance(source, dict) and isinstance(source.get("repo"), dict)
            and source["repo"].get("full_name") == repo and isinstance(source.get("ref"), str)
            and bool(source["ref"].strip()) and source["ref"] != branch,
            "PR 来源仓库或分支不符")
    if branch == "main":
        require(source["ref"] in {f"task/{number}" for number in numbers}, "主线任务 PR 来源分支不符")
    result = audit.AuditResult()
    require(audit.sha(pr['base'].get('sha')), 'PR 基线版本异常')
    actor, body, tips, rows = read_group(repo, parent, numbers, number, branch, expected_pr=pr)
    required_commit = merge
    if branch == 'main':
        if deployed is not None:
            require(audit.sha(deployed) and ancestor_or_same(merge, deployed),
                    '无法证明部署版本包含任务合并提交')
            required_commit = deployed
        audit.checked_group_tip(required_commit, tips)
        ci = task_version(repo, pr, merge)
    else:
        run = audit.check_ci(repo, branch, merge, pr.get('merged_at'), result, tips=tips, strict=True,
                             recheck=joint)
        require(not result.blockers and not result.pending, '；'.join(result.blockers + result.pending))
        ci = run_version(run, repo, merge)
    commits = audit.pr_commits(pr)
    head = pr['head']['sha']
    require(audit.sha(head) and head in commits, 'PR 源提交与提交列表不符')
    scope = SimpleNamespace(repository=repo, parent=parent, pr=number, pr_info=pr, merge=merge, tip=tips[-1], previous=previous,
                            history=history_note(previous, repo, merge), numbers=numbers,
                            commits=commits, commits_digest=digest([head, pr['merged_at'], sorted(commits)]),
                            ci=ci, branch=branch, required_commit=required_commit)
    load_issues(scope, actor, body, rows, readonly=bool(discovered))
    audit.check_scope(pr, list(scope.issues.values()), result)
    require(not result.blockers and not result.pending, '；'.join(result.blockers + result.pending))
    if plan is not None:
        child_pr = [(int(key), data['pr']) for key, data in plan.get('child_prs', {}).items()]
    child_tasks(scope, child_pr)
    scope.order = order(parent, {n: [d for d in deps if d in scope.graph] for n, deps in scope.graph.items()})
    return scope


def pr_identity(scope):
    # PR 编号、合并和提交集合已在原计划中。另绑定来源分支与 PR 基线，不能用分支当前顶端代替。
    return digest({item.pr: [item.pr_info['head']['ref'], item.pr_info['base']['sha']]
                   for item in (scope, *scope.children.values())})


def header(scope, tickets):
    target = {'branch': 'main'} if scope.branch == 'main' else {}
    if scope.children:
        target['child_prs'] = {str(n): dict(pr=item.pr, merge=item.merge, ci=item.ci, commits_digest=item.commits_digest)
                               for n, item in scope.children.items()}
    return dict(**target, repository=scope.repository, actor=scope.actor, parent=scope.parent, pr=scope.pr, merge=scope.merge,
                previous=scope.previous, history=scope.history, dependencies={str(n): v for n, v in scope.graph.items()},
                ci=scope.ci, commits_digest=scope.commits_digest, pr_identity=pr_identity(scope),
                assignees={str(n): sorted(user['login'] for user in raw['assignees'])
                           for n, (raw, _, _) in scope.rows.items()},
                counts={str(n): issue.checked + len(issue.missing) for n, issue in scope.issues.items()},
                completed={str(n): digest([raw['body'], digest_notes(notes)])
                           for n, (raw, notes, _) in scope.rows.items() if str(n) not in tickets})


def ticket_template(scope, number, review_id=None):
    issue = scope.issues[number]
    raw, notes, _ = scope.rows[number]
    body = raw['body']
    lines = pending_lines(body)
    require(len(lines) == len(issue.missing), f'#{number} 正文与渲染清单不符，需人工处理')
    origin = {'state_reason': issue.state_reason} if issue.state_reason else {}
    if review_id is None:
        check_notes(issue, notes, scope.commits, scope.merge)
    else:
        origin['review'] = review.template(issue, notes, scope.commits, scope.merge, review_id)
    return dict(**origin, before=digest(body), after=digest(checked_body(body, lines)),
                comments=digest_notes(notes), pending=lines, verified=[],
                summary='', verification='', manual='', commits=[])


def template(scope, reviews=()):
    targets = dict(reviews)
    require(len(targets) == len(reviews) and all(n in scope.issues and not completed(scope.issues[n]) and
            audit.positive(ident) for n, ident in reviews), '复核须指定计划内开放工单及评论编号，每单限一次')
    tickets = {str(n): ticket_template(scope, n, targets.get(n)) for n in scope.order if not completed(scope.issues[n])}
    return dict(**header(scope, tickets), tickets=tickets)


def digest_notes(notes):
    return digest([(item['id'], item['user']['login'], item['author_association'], item['updated_at'], item['body'])
                   for item in notes])


def check_notes(issue, notes, commits, merge):
    record, correction = audit.review_comments(issue, notes, commits)
    if record and audit.has_unresolved(record[1].text):
        raise CommentError(review.problem(issue, notes, record[0]))
    if record and record[1].render_difference:
        raise CommentError(audit.render_problem(issue.number, *record))
    links = record[1].commits & commits if record else set()
    review.check_history(issue, notes, record, correction, merge, links, commits)
    return record


def revision_target(scope, number, ident, record):
    notes = scope.rows[number][1]
    require(audit.positive(ident) and notes and notes[-1]['id'] == ident
            and notes[-1]['user']['login'] == scope.actor and record and record[0] == ident
            and scope.merge in record[1].commits,
            f'#{number} 仅能修订本人最后一条可信且属于本次合并的交付评论')
    return dict(id=ident, earlier=digest_notes(notes[:-1]))


def check_target(scope, number, data, text):
    issue = scope.issues[number]
    raw, notes, _ = scope.rows[number]
    body = raw['body']
    require(completed(issue) or issue.state_reason == data.get('state_reason'),
            f'#{number} 已重开或状态原因变化，请核实原计划及后续操作')
    lines = data['verified']
    require(isinstance(lines, list) and all(map(audit.positive, lines)) and lines == data['pending'],
            f'#{number} 尚有未确认的清单行')
    if digest(body) == data['before']:
        body = checked_body(body, data['verified'])
        require(len(issue.missing) == len(data['verified']), '渲染清单已变化')
    else:
        # 续办也必须能根据已确认行号还原原始清单，不能只认一份已勾选正文。
        parts = body.splitlines(keepends=True)
        for index in lines:
            require(index <= len(parts), '正文或清单已变化')
            parts[index - 1] = parts[index - 1].replace('[x]', '[ ]', 1)
        before = ''.join(parts)
        require(issue.complete and digest(before) == data['before'] and checked_body(before, lines) == body,
                '正文或清单已变化')
    require(digest(body) == data['after'], '正文或清单已变化')
    posted = bool(notes and notes[-1]['body'] == text and notes[-1]['user']['login'] == scope.actor)
    if 'review' in data:
        original = notes[:-1] if posted else notes
        supplied = data['review']
        expected = review.template(replace(issue, comment_count=len(original)), original,
                                   scope.commits, scope.merge, supplied['id'])
        for item, row in zip(expected['items'], supplied['items']):
            item['verification'] = row['verification']
        if expected != supplied or digest_notes(original) != data['comments']:
            raise review.failure(number, supplied['id'], '原评论、更正、工单范围或验收版本已变化')
    record = check_notes(issue, notes, scope.commits, scope.merge) if posted or 'review' not in data else None
    if 'revision' in data:
        revision = data['revision']
        require(revision_target(scope, number, revision['id'], record) == revision,
                f'#{number} 原评论或其他评论已变化，需重新审阅')
        require(posted or digest_notes(notes) == data['comments'], f'#{number} 原评论已变化，需重新审阅')
    else:
        require(digest_notes(notes[:-1] if posted else notes) == data['comments'], '评论已变化，需重新审阅')
    if posted or completed(issue):
        require(posted and record and record[0] == notes[-1]['id'] and scope.merge in record[1].commits,
                '未确认本次账号、评论与合并提交')
        result = audit.AuditResult()
        visible = record[1].text
        for statement in decisions.statements(number, data):
            require(statement in visible, f'#{number} 替代依据或逐项实测结果与预览不符')
        if scope.branch == 'main':
            # 自动附加的 CI 和部署结论不能替代逐单填写的实测证据。
            # GitHub 可把正文中的完整 SHA 渲染成短链接，原文已在 posted 中逐字比对。
            declaration = scope.deployment
            if scope.required_commit in record[1].commits and declaration.startswith('本地部署'):
                declaration = declaration.replace(scope.required_commit, '')
                visible = visible.replace(scope.required_commit, '')
            require(' '.join(declaration.split()) in ' '.join(visible.split()), '远端部署声明不可见或与预览不符')
            if data.get("history"):
                require("历史：" + data["history"] in visible and "当前结论：通过" in visible,
                        "历史处理结果或当前结论不可见")
            visible = '\n'.join(line for line in visible.splitlines()
                                if line.startswith(('改动：', '验证：', '人工验收：')))
            require_verification(next((line.removeprefix('验证：') for line in visible.splitlines()
                                       if line.startswith('验证：')), ''))
        audit.check_explanation(issue, visible, result)
        require(not result.pending, '远端交付记录未通过复核')
    return body, posted


def write(scope, number, payload, *, comment=False, revision=None):
    """只写一次。False 表示响应不确定，调用方必须验证远端后置条件。"""
    endpoint = f'repos/{scope.repository}/issues/{number}' + ('/comments' if comment else '')
    if revision is not None:
        endpoint = f'repos/{scope.repository}/issues/comments/{revision}'
    command = ['gh', 'api', '--method', 'POST' if comment else 'PATCH', endpoint, '--input', '-', '--silent']
    try:
        with stats.request():
            subprocess.run(command, input=json.dumps(payload).encode(), capture_output=True, check=True, timeout=60)
    except subprocess.CalledProcessError as error:
        diagnostic = error.stderr or b''
        # 请求超时也可能由代理返回 408，不能像明确拒绝那样撤销本次登记。
        if re.search(rb'http(?:/[\d.]+)? 408\b|returned error: 408\b', diagnostic, re.I):
            return False
        if re.search(rb'http(?:/[\d.]+)? (?:401|403|404|422)\b|returned error: (?:401|403|404|422)\b|secondary rate limit', diagnostic, re.I):
            stats.stopped.set()
            raise RequestDenied(f'#{number} 写入被明确拒绝，请核对权限和限流状态') from None
        return False
    except subprocess.TimeoutExpired:
        return False
    except OSError:
        raise VerificationError(f'#{number} 无法执行 gh 写入') from None
    return True


def recheck_ci(scope):
    for n, item in getattr(scope, 'children', {}).items():
        pr, merge = pr_info(item.pr, scope.repository, 'main')
        require(merge == item.merge and pr['head']['sha'] == item.pr_info['head']['sha']
                and pr['base'].get('sha') == item.pr_info['base']['sha']
                and pr['merged_at'] == item.pr_info['merged_at']
                and pr['head']['ref'] == f'task/{n}' and pr['head']['repo']['full_name'] == scope.repository
                and pr['body_html'] == item.pr_info['body_html'], f'#{n} 原任务 PR 已变化')
        recheck_ci(item)
    if scope.branch == 'main':
        report = audit.CIReport(scope.pr, 'main', merge_sha=scope.merge)
        current = audit.read_run(scope.repository, report, audit.CIQuery(None), task=True)
        require(current and current[1] == scope.ci and report.run.conclusion == 'success'
                and report.run.status == 'completed', '任务 CI 运行或轮次已变动')
        return
    if scope.previous is not None:
        require(history_note(scope.previous, scope.repository, scope.merge) == scope.history, '原 PR 或 CI 记录已变化')
    run = audit.exact_run(audit.workflow('reg'), scope.merge)
    require(run_version(run, scope.repository, scope.merge) == scope.ci, 'CI 运行或轮次已变动')


def joint_check(scope, closing=None, *, children_only=False):
    options = SimpleNamespace(parent=scope.parent, phase='before' if closing else 'after', closing=closing)
    result = audit.AuditResult()
    issues = [issue for n, issue in scope.issues.items() if not children_only or n != scope.parent]
    if children_only:
        print('仅复核子单：')
    audit.check_phase(options, issues, scope.declared, result)
    for issue in issues:
        n = issue.number
        if closing in (None, scope.parent, n):
            audit.check_record(issue, scope.allowed[n], result, comments=scope.rows[n][1],
                               merge=scope.children.get(n, scope).merge)
    require(result.report(options.phase) == 0, '联合检查未通过')


def verify(scope, plan, drafts):
    """从远端重建已完成的步骤。只接受执行顺序的完整前缀。"""
    tickets = plan['tickets']
    done, todo, bodies = [], [], {}
    for number in scope.order:
        issue = scope.issues[number]
        if str(number) not in tickets:
            result = audit.AuditResult()
            audit.check_record(issue, scope.allowed[number], result, comments=scope.rows[number][1],
                               merge=scope.children.get(number, scope).merge)
            require(completed(issue) and not result.pending, f'#{number} 不在计划且无完整交付证据')
            continue
        data = tickets[str(number)]
        if number not in drafts:
            ident = data.get('review', {}).get('id')
            require(number == scope.parent and issue.state == 'open' and data == ticket_template(scope, number, ident),
                    '待发布父单或计划已变化，须重新核对')
            continue
        bodies[number], posted = check_target(scope, number, data, drafts[number])
        actions = [('revise' if 'revision' in data else 'comment', posted)]
        if data['pending']:
            actions.append(('checklist', issue.complete))
        actions.append(('close', completed(issue)))
        for step, finished in actions:
            require(not (todo and finished), f'#{number} 远端进度与审批顺序不符')
            (done if finished else todo).append((number, step))
    require(plan == dict(**header(scope, tickets), tickets=tickets),
            '仓库、账号、版本、负责人、清单、已完成工单或依赖与计划不符，请重新预览')
    return done, todo, bodies


def progress():
    return SimpleNamespace(confirmed=0, recovered=0, pending=None, resumed=0, before_parent=None, waiting_parent=None)


def check_plan(args):
    info = args.plan.lstat()
    require(os.path.samestat(info, args.plan_stat) and not info.st_mode & 0o077 and info.st_uid == os.getuid()
            and digest(json.loads(args.plan.read_bytes())) == args.progress.plan_digest,
            '计划文件或权限已变动，请重新预览')


def receipts(scope, done):
    return {str(n): digest_notes(scope.rows[n][1]) for n, step in done if step in ('comment', 'revise')}


def validate_checkpoint(path, bindings, done, todo, notes, *, member=None, completed_members=None, closed_members=None):
    # 只作否决条件。完成步骤、评论和验收证据均由本次远端数据独立得出。
    require(not path.is_symlink(), '进度文件异常')
    if not path.exists():
        return
    info = path.stat()
    require(path.is_file() and info.st_uid == os.getuid() and not info.st_mode & 0o077, '进度文件须私有')
    saved = json.loads(path.read_bytes())
    error = '原审批计划、已发评论或远端步骤与进度不符，须人工核对后重新预览'
    # 父单新计划可复核已完成的独立子单。原单的正文和全部评论仍须符合关单回读。
    if member is not None and saved.get('closed') is not None:
        require(saved['closed'] == completed_members.get(str(member)), error)
        return
    # 可在已核实的子单进度上追加授权；发布阶段写入后只认同一发布 PR、合并提交和部署版本。
    require(saved['binding'] in bindings
            and all(notes.get(n) == value for n, value in saved['comments'].items()), error)
    if 'confirmed' not in saved:
        # 旧记录不能区分已确认与待核对，仍只接受原先的精确匹配。
        require(saved['expected'] == len(done), error)
        return
    count, pending = saved['confirmed'], saved['pending']
    require(type(count) is int and 0 <= count <= len(done), error)
    require(set(saved['comments']) == {str(n) for n, step in done[:count] if step in ('comment', 'revise')}, error)
    if closed_members and count < len(done) and all(n in closed_members for n, _ in done[count:]):
        require(pending is None or done[count] == (pending['number'], pending['step']), error)
        return
    if pending is None:
        require(member is not None or count == len(done), error)
        return
    step = (pending['number'], pending['step'])
    if len(done) == count + 1 and done[-1] == step:
        return  # 本次已独立核实待定步骤成功，无需重发。
    require(len(done) == count and todo and todo[0] == step and pending['acknowledged'] is False, error)
    return digest(saved)


def shared_targets(stack, scope):
    # 共同 Git 目录由普通仓库或 git worktree 的管理目录确定。
    git = Path.cwd() / ".git"
    if git.is_file():
        common = Path(os.fsdecode(subprocess.check_output(
            ["git", "rev-parse", "--path-format=absolute", "--git-common-dir"], timeout=10)).rstrip("\n"))
    else:
        common = git
    require(common.is_dir() and not common.is_symlink() and common.stat().st_uid == os.getuid(),
            "无法确认仓库管理目录")
    folder = common / "relay-delivery"
    folder.mkdir(mode=0o700, exist_ok=True)
    require(folder.resolve() == folder and folder.stat().st_uid == os.getuid()
            and not folder.stat().st_mode & 0o077, "交付目录必须私有")
    paths = {}
    for n in sorted(scope.numbers):
        key = "issue-" + digest([scope.repository.lower(), n])
        fd = os.open(folder / (key + ".lock"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
        lock = stack.enter_context(os.fdopen(fd, "r+"))
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise VerificationError(f"#{n} 正在交付，稍后重新核对") from None
        paths[n] = folder / key
    return paths


def checkpoint(path, token, confirmed, notes, pending=None, *, shared, closed=None):
    # 共享记录先落盘，即使换目录或在写入时中断，其他会话也必须回读。
    for target in (shared, path):
        with tempfile.NamedTemporaryFile(mode='w', dir=target.parent, delete=False) as stream:
            saved = dict(binding=digest(token), confirmed=confirmed, comments=notes, pending=pending)
            if target == shared and closed is not None:
                saved['closed'] = closed
            json.dump(saved, stream)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(stream.name, target)


def closed_receipts(scope):
    return {str(n): digest([raw['body'], digest_notes(notes)])
            for n, (raw, notes, _) in scope.rows.items() if completed(scope.issues[n])}


def ancestor_or_same(base, tip):
    return base == tip or audit.contains_merge(base, tip, strict=True)


def check_release(scope, number, deployed, expected=None):
    pr, merge = pr_info(number, scope.repository, branch='main')
    head = pr['head']
    require(head['ref'] == 'reg' and head['repo']['full_name'] == scope.repository and audit.sha(head.get('sha'))
            and number not in (scope.pr, scope.previous, *scope.numbers),
            '发布 PR 来源不是同仓库 reg')
    if expected is None:
        require(ancestor_or_same(scope.merge, head['sha']),
                '无法证明发布 PR 源提交包含 reg 合并提交')
        require(ancestor_or_same(head['sha'], merge), '无法证明发布 PR 源提交进入发布合并提交')
        if deployed is not None:
            require(ancestor_or_same(merge, deployed), '无法证明已部署提交包含发布 PR 合并提交')
    else:
        # 固定 SHA 间的包含关系不变，写入前和最终复核只重查发布 PR 与 main。
        require(merge == expected[0] and head['sha'] == expected[1], '发布 PR 合并提交已变化或源提交不符')
    require(ancestor_or_same(deployed or merge, audit.branch_tip('main')), '无法证明发布或部署提交属于 main')
    return merge, head['sha']


def defer_parent(scope, state):
    if len(scope.numbers) > 1:
        require(scope.issues[scope.parent].state == 'open', '父单已关闭，请按发布阶段复核或人工核实发布与部署')
        state.waiting_parent = scope.parent
        print(f'父单 #{scope.parent} 保持开放，{PARENT_NEXT}')


def deployment_statement(args):
    reason, deployed = args.no_deploy_reason, args.verified_local_main
    require((deployed is None) != (reason is None), '须声明已核实的部署版本或无需部署的理由')
    if deployed is not None:
        require(audit.sha(deployed), "部署版本须为完整提交")
    if deployed is None:
        require(reason.isprintable() and len(reason.strip()) >= 3 and not re.search(r'[<>`~\[\]]', reason)
                and not audit.has_unresolved(reason),
                '须用单行纯文本填写无需部署理由')
        deployment = f'无需部署，{reason.strip()}'
    else:
        deployment = f'本地部署核验通过（main） {deployed}，健康检查通过'
    return deployment


def task_history(number, repository, ci, deployment):
    require(audit.positive(number) and re.fullmatch(r"actions/runs/[1-9][0-9]*/attempts/[1-9][0-9]*", ci),
            "任务 PR 或 CI 轮次无效")
    return (f'任务 PR #{number} 已合入 main，任务 CI 通过，{deployment}。\n\n'
            f'https://github.com/{repository}/{ci}')


def deployment_review(scope, *, preview=False):
    pulls = [scope.pr_info, *(item.pr_info for item in scope.children.values())]
    if scope.previous is not None:
        pulls.append(pr_info(scope.previous, scope.repository)[0])
    return delivery_history.deployment_scope(pulls, preview=preview)


def recheck_exemption(scope, expected):
    coverage, manifest = deployment_review(scope)
    require(not coverage['requires_deployment'] and manifest == expected,
            '部署范围与审批不符，请核对整组文件清单及已完成步骤后重新预览')


def execute(scope, plan, args, targets):
    tickets, state = plan['tickets'], args.progress
    require(set(tickets) <= set(map(str, set(scope.numbers) - set(scope.children))), '计划范围不符，请重新预览')
    deployed, release_pr = args.verified_local_main, args.verified_release_pr
    history = scope.history
    coverage = {}
    exempt = args.no_deploy_reason is not None
    preview = args.apply is None and not args.status
    if exempt or args.status or (preview and scope.branch == 'main'):
        coverage, manifest = deployment_review(scope, preview=preview)
        require(not exempt or not coverage['requires_deployment'],
                '整组包含运行版本或范围不明，请核实部署版本、健康及回滚状态后改用 --verified-local-main 重新预览')
    if scope.branch == 'main':
        require(str(scope.parent) in tickets, '任务计划缺少父单，请人工核实交付记录')
        require(release_pr is None, '任务直发不能指定发布 PR')
        scope.deployment = deployment_statement(args)
        history = task_history(scope.pr, scope.repository, scope.ci, scope.deployment)
        for ticket in tickets.values():
            require(all('<!--' not in ticket[key] for key in ('summary', 'verification', 'manual')),
                    '任务交付字段不能包含隐藏评论')
    elif deployed is None and release_pr is None:
        defer_parent(scope, state)
    else:
        require(len(scope.numbers) > 1, '发布续办仅适用于父单')
        declaration = deployment_statement(args)
        require(str(scope.parent) in tickets, '原计划缺少父单，请人工核实发布与部署')
        require(audit.positive(release_pr) and release_pr not in (scope.pr, scope.previous, *scope.numbers),
                '须声明已核实的独立发布 PR 号')
        require(all(completed(scope.issues[n]) for n in scope.numbers if n != scope.parent),
                '发布阶段只交付父单，请先完成子单验收关单')
        release_sha, release_head = check_release(scope, release_pr, deployed)
        if deployed is None:
            require(scope.pr_info['head'].get('repo', {}).get('full_name') == scope.repository,
                    '无需部署前须核实原集成 PR 的来源仓库')
        print(f'发布 PR #{release_pr}（合并 {release_sha}），部署依据见父单预览')
    # 保留旧计划已填写的草稿和进度绑定；新计划的空白父单只核对原始指纹。
    drafts = {n: draft(scope.issues[n], tickets[str(n)], scope.merge, scope.commits, history)
              for n in scope.order if str(n) in tickets and
              (n != state.waiting_parent or tickets[str(n)]['summary'])}
    evidence = decisions.sources(scope, tickets)
    binding = [plan, drafts, state.plan_digest]
    if evidence:
        binding.append(evidence)
    token = digest(binding)
    if state.legacy_identity:
        # 旧指纹只用于识别原进度及待回读请求，不能授权写入。发布说明追加前冻结子单阶段摘要。
        legacy_plan = {key: value for key, value in plan.items() if key != 'pr_identity'}
        legacy_token = digest([legacy_plan, *binding[1:]])
    if release_pr is not None:
        drafts[scope.parent] += f'\n\n发布 PR #{release_pr}（合并 {release_sha}）；{declaration}'
        if deployed is None:
            drafts[scope.parent] += f'。整组核对 {coverage["files"]} 个路径，均不进入运行版本。'
    done, todo, bodies = verify(scope, plan, drafts)
    with tempfile.TemporaryDirectory() as folder:
        for n, text in drafts.items():
            Path(folder, f'{n}.md').write_text(text + '\n\n' + bodies[n])
        subprocess.run(['./scripts/check-sensitive.sh', 'snapshot', folder], check=True, capture_output=True)
    check_plan(args)

    def stage_approval(base):
        # 保持子单进度绑定不变，父单审批另绑定发布 PR 和部署版本。
        value = digest([base, release_pr, release_sha, deployed, drafts]) if release_pr is not None else base
        return digest([value, manifest]) if exempt else value

    approval = stage_approval(token)
    bindings = {digest(token), digest(approval)}
    if state.legacy_identity:
        bindings.update((digest(legacy_token), digest(stage_approval(legacy_token))))
    path = args.plan.with_name(f'delivery-progress-{digest(args.plan.name)}.json')
    notes = receipts(scope, done)
    closed = closed_receipts(scope)
    confirmation = None
    resolved = []
    for n, shared in targets.items():
        if not os.path.lexists(shared):
            continue
        attempt = validate_checkpoint(shared, bindings, done, todo, notes,
                                      member=n, completed_members=closed)
        if attempt:
            require(confirmation in (None, attempt), "共享进度与原计划不符，暂停重发")
            confirmation = attempt
        elif str(n) in tickets and (n, 'close') in done:
            resolved.append(n)
    # 另一入口已逐单确认关单时，仍核对旧审批及已发评论，仅接受远端已证实的完整前缀。
    local = validate_checkpoint(path, bindings, done, todo, notes,
                                closed_members=set(resolved))
    require(local is None or confirmation in (None, local), "共享进度与原计划不符，暂停重发")
    confirmation = local or confirmation
    if args.status:
        state.delivery_status = dict(
            parent=scope.parent, pr=scope.pr, branch=scope.branch, merge=scope.merge,
            stage="已合入，核对交付进度", delivery="已核实合入和 CI",
            comments="已核实本地草稿及远端进度",
            ci=scope.ci, verified_steps=len(done), remaining=len(todo),
            next="暂缓重发，保留计划，须核实未生效并排除延迟生效" if confirmation else todo[0] if todo else PARENT_NEXT if state.waiting_parent else "复核关单和清理",
            pending_confirmation=bool(confirmation),
            **local_status(scope, args),
            in_main=scope.branch == 'main' or release_pr is not None,
            release=dict(pr=release_pr, merge=release_sha) if release_pr is not None else None,
            deployment=dict(coverage, deployed=deployed, reason_provided=args.no_deploy_reason is not None),
            issues=delivery_history.issue_status(scope))
        print(json.dumps(state.delivery_status, ensure_ascii=False))
        return
    if args.apply is None:
        targets = [scope.parent] if release_pr is not None else [n for n in drafts if n != state.waiting_parent]
        print(f'{scope.repository} PR #{scope.pr}，执行账号 {scope.actor}，交付顺序 {targets}')
        for n in targets:
            text = drafts[n]
            if 'revision' in tickets[str(n)]:
                ident = tickets[str(n)]['revision']['id']
                print(f'修订本人原评论 https://github.com/{scope.repository}/issues/{n}#issuecomment-{ident}')
            print(f'#{n} 依赖 {scope.graph[n]}；确认行 [ ] → [x]：')
            lines = bodies[n].splitlines()
            for index in tickets[str(n)]['verified']:
                label = '正式取代并验证通过' if any(row['line'] == index for row in tickets[str(n)].get('decisions', [])) else '原要求已满足'
                print(f'  {index}: {lines[index - 1]}（{label}）')
            print(text)
        if confirmation:
            number, step = todo[0]
            print(f'#{number} {step} 结果待核对，仅凭回读为空或用户同意仍有重复风险。仅凭独立证据排除延迟生效后使用 --confirm-not-applied 和 --verified-no-late-write')
            print('未生效确认摘要：' + confirmation)
        print('计划摘要：' + approval)
        return
    require(args.apply == approval, '预览摘要不匹配，请核对计划、部署声明及文件清单后重新预览')
    if confirmation:
        state.recovery = "写入结果未知，重复写入风险。保留计划，继续独立工作，用 --status 回读。须有原请求未生效且排除延迟生效的证据。"
        require(args.verified_no_late_write, state.recovery)
    require(args.confirm_not_applied == confirmation, '待核对步骤或确认摘要不符，请重新预览并人工核对未生效步骤')
    state.recovery = None
    state.resumed = len(done)
    refresh(scope)
    require(verify(scope, plan, drafts)[0] == done and receipts(scope, done) == notes, '扫描期间工单进度变化')
    if todo and todo[0][0] != state.waiting_parent:
        if exempt:
            recheck_exemption(scope, manifest)
        recheck_ci(scope)
    for n in resolved:
        checkpoint(path, approval, len(done), notes, shared=targets[n], closed=closed[str(n)])
    for number, step in todo:
        if number == state.waiting_parent:
            break  # 父单始终排在最后，原计划的剩余步骤不在本次授权内。
        require(all(completed(scope.issues[d]) for d in scope.graph[number] if d in scope.issues),
                f'#{number} 依赖尚未完成')
        if number == scope.parent and release_pr is not None:
            check_release(scope, release_pr, deployed, (release_sha, release_head))
        if 'review' in tickets[str(number)] and step != 'close' and (number, step) != todo[0]:
            recheck_ci(scope)
        if step == 'close':
            recheck_ci(scope)
            joint_check(scope, number)
            if number == scope.parent:
                children = sorted(set(scope.numbers) - {number})
                state.before_parent = dict(confirmed=state.confirmed, recovered=state.recovered,
                                           resumed=state.resumed, children=children, stats=stats.snapshot())
                print(f'父单关闭前：子单已验收 {children}，本次确认 {state.confirmed} 步，'
                      f'续办跳过 {state.resumed} 步，响应丢失回读确认 {state.recovered} 次；{stats.summary()}', flush=True)
            payload = dict(state='closed', state_reason='completed')
        else:
            payload = dict(body=bodies[number] if step == 'checklist' else drafts[number])
        check_plan(args)
        require(decisions.sources(scope, tickets) == evidence, '替代依据变动，请重新核验')
        pending = dict(number=number, step=step, attempt=os.urandom(16).hex(), acknowledged=False)
        checkpoint(path, approval, len(done), notes, pending, shared=targets[number])
        try:
            revision = tickets[str(number)]['revision']['id'] if step == 'revise' else None
            acknowledged = write(scope, number, payload, comment=step == 'comment', revision=revision)
        except VerificationError:
            # 明确拒绝或无法执行，不是结果未知。
            checkpoint(path, approval, len(done), notes, shared=targets[number])
            raise
        state.pending = dict(number=number, step=step)
        if acknowledged:
            checkpoint(path, approval, len(done), notes, dict(pending, acknowledged=True), shared=targets[number])
        with stats.phase('readback'):
            refresh(scope)
            require(receipts(scope, done) == notes, '已发评论发生变化')
            done.append((number, step))
            require(verify(scope, plan, drafts)[0] == done, f'#{number} 写入结果未确认')
        notes = receipts(scope, done)
        checkpoint(path, approval, len(done), notes, shared=targets[number],
                   closed=closed_receipts(scope)[str(number)] if step == 'close' else None)
        state.pending = None
        state.confirmed += 1
        if not acknowledged:
            state.recovered += 1
    with stats.phase('final'):
        final = snapshot(scope.parent, scope.pr, scope.previous, plan, branch=scope.branch,
                         deployed=deployed)
        if exempt:
            recheck_exemption(final, manifest)
        if final.branch == 'main':
            final.deployment = scope.deployment
        require(verify(final, plan, drafts)[0] == done and receipts(final, done) == notes, '关单后进度不符')
        check_plan(args)
        require(decisions.sources(final, tickets) == evidence, '关单后替代依据变动，请重新核验')
        recheck_ci(final)
        if release_pr is not None:
            check_release(final, release_pr, deployed, (release_sha, release_head))
        joint_check(final, children_only=state.waiting_parent is not None)
        if state.waiting_parent:
            print(f'子单复核通过；父单 #{state.waiting_parent} 保持开放，{PARENT_NEXT}')


def worktree_status(scope, branch, head):
    import resource_tasks
    import resource_worktrees as trees

    matches = [row for row in trees._records(Path.cwd()) if row.get("branch") == "refs/heads/" + branch]
    if not matches:
        return dict(worktree="未发现任务分支工作树", cleanup="须核实登记")
    if len(matches) != 1 or matches[0].get("HEAD") != head:
        return dict(worktree="任务版本或归属已变化", cleanup="保留")
    root = Path(matches[0]["worktree"])
    admin = trees._admin(trees._common(Path.cwd()), root)
    result = dict(worktree="任务头一致，未核实本地改动", cleanup="保留，未确认交还")
    if os.path.lexists(admin / "locked") or os.path.lexists(root / ".relay-gauge-keep"):
        result["cleanup"] = "已标记保留"
    elif os.path.lexists(admin / trees.RETURN_MARKER):
        if scope.merge and resource_tasks.valid_return(
                Path.cwd(), root, branch.split("/")[1], str(scope.parent), str(scope.pr), head, scope.merge):
            result["cleanup"] = "已交还，原占用或权限限制待复核"
        else:
            result["cleanup"] = "交还记录未核实，保留"
    return result


def local_status(scope, args):
    """状态只作线索。审批、版本和清理仍须分别通过原有检查。"""
    pr = scope.pr_info
    head = pr["head"]["sha"]
    require(audit.sha(head), "PR 头提交无效")
    status = dict(head=head, review="未核实", local_evidence="未提供正式报告",
                  worktree="未核实", cleanup="未核实")
    if args.report is not None:
        import runner_evidence
        from run_tests import selected_files
        try:
            report = json.loads(args.report.read_text(encoding="utf-8"), object_pairs_hook=runner_evidence.unique_fields)
            runner_evidence.verify(report, selected_files)
        except (runner_evidence.Rejected, *runner_evidence.INVALID):
            raise VerificationError("正式报告未通过核验") from None
        require(report["mode"] == "affected" and report["commit"] == head and
                report["base"] == pr["base"]["sha"] and not report["coordination"].get("previous_cleanup_unverified"),
                "正式报告与任务版本不符")
        status.update(local_evidence="任务版本正式报告已核验", timing=report["timing"],
                      coverage_gaps=len(report["selection"]["gaps"]))
    branch = pr["head"].get("ref", "")
    if re.fullmatch(r"task/[1-9][0-9]*", branch):
        try:
            status.update(worktree_status(scope, branch, head))
        except (OSError, ValueError, ImportError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError):
            status["cleanup"] = "无法核实，保留"
    if scope.pr:
        reviews = audit.list_rows(f"{audit.ROOT}/pulls/{scope.pr}/reviews?per_page=100", "审查")
        status["review"] = dict(current_head_reviews=sum(r.get("commit_id") == head for r in reviews),
                                changes_requested=sum(r.get("commit_id") == head and r.get("state") == "CHANGES_REQUESTED"
                                                      for r in reviews))
    return status


def merged_status(args, state, issues, pr):
    deployed, release_pr = args.verified_local_main, args.verified_release_pr
    if deployed is not None or args.no_deploy_reason is not None:
        deployment_statement(args)
    scope = snapshot(args.task, state['pr'], None, branch=state['branch'], deployed=deployed,
                     joint=True, child_pr=args.child_pr, discovered=(issues, pr))
    state.update(merge=scope.merge, ci=scope.ci, issues=delivery_history.issue_status(scope),
                 delivery='原合并提交 CI 通过', next='核实原任务到发布 PR 以及 main 的包含关系')
    if scope.branch == 'reg':
        if release_pr is None:
            release_pr = delivery_history.discover_release(scope)
        merge, _ = check_release(scope, release_pr, deployed)
        state.update(release=dict(pr=release_pr, merge=merge))
    else:
        require(release_pr is None, '任务直发不能指定发布 PR')
    state.update(in_main=True, next='核实整组文件清单与部署依据')
    coverage, _ = deployment_review(scope)
    state['deployment'] = dict(coverage, deployed=deployed, reason_provided=args.no_deploy_reason is not None)
    if coverage['requires_deployment']:
        state.update(next='核实本机运行版本、健康和未回滚证据')
        require(deployed is not None, '整组涉及运行版本或范围不明，缺少部署证据')
    status = local_status(scope, args)
    state.update(status, base=pr['base'].get('sha') if audit.sha(pr['base'].get('sha')) else None,
                 delivery='已核实合入 main 及独立 CI', next='用原计划核对交付和清理状态')
    if not deployed and args.no_deploy_reason is None:
        state['next'] = '核对整组范围并填写无需部署的理由'
    unresolved = [int(key) for key, row in state['issues'].items()
                  if not row['accepted'] and (int(key) != scope.parent or row['state'] == 'closed')]
    if unresolved:
        state['next'] = f'先核实 {audit.numbers(unresolved)} 的独立交付、清单和关单状态，保留父单'
        require(all(scope.issues[n].state == 'open' for n in unresolved), '已关闭工单缺少有效交付记录')


def task_status(args):
    """没有计划时按工单发现同仓任务。查询不生成审批摘要或进度文件。"""
    parent = args.task
    issues = check_issues(parent)
    repo = issues[0].repository
    require(all(item.repository == repo for item in issues), "跨仓库范围须人工处理")
    branch = f"task/{parent}"

    state = dict(parent=parent, branch="main", pr=None, merge=None, ci="未核实", delivery="未核实",
                 candidates=[], issues={str(item.number): dict(state=item.state, checked=item.checked,
                                                               unchecked=len(item.missing)) for item in issues})
    args.progress.delivery_status = state
    state.update(next="核对工单关联及 PR 身份，必要时用 --pr 指定原任务或集成 PR")
    pr = delivery_history.discover_pr(issues, args.pr, state)
    if pr is None:
        require(not args.child_pr and args.verified_release_pr is None and args.verified_local_main is None
                and args.no_deploy_reason is None, '未发现可供复核的合并 PR')
        local = subprocess.run(["git", "--no-replace-objects", "rev-parse", "--verify", "--quiet",
                                "refs/heads/" + branch], text=True, timeout=10, capture_output=True)
        require(local.returncode in (0, 1), "无法核实本地任务分支")
        base = audit.branch_tip("main")
        if local.returncode == 1:
            state.update(stage="本地尚无任务分支", head=None, base=base, ci="未找到任务 PR",
                         next="核对任务归属及本机工作树")
            require(args.report is None, "无本地任务分支，无法核验正式报告")
            print(json.dumps(state, ensure_ascii=False))
            return
        pr = dict(head=dict(sha=local.stdout.strip(), ref=branch), base=dict(sha=base))
        state.update(stage="开发中", ci="未找到任务 PR", next="核对本机验证、审查和提交授权")
    else:
        number = pr["number"]
        if pr["merged"]:
            state.update(pr=number, branch=pr["base"]["ref"], merge=pr["merge_commit_sha"],
                         in_main=False, stage="已合入，核对任务交付",
                         next="核实 PR 声明、原合并提交及独立 CI 轮次和子单交付记录")
            try:
                with redirect_stdout(None):
                    merged_status(args, state, issues, pr)
            finally:
                row = next(item for item in state["candidates"] if item["number"] == number)
                delivery_history.candidate_evidence(row, issues, state)
            print(json.dumps(state, ensure_ascii=False))
            return
        require(not args.child_pr and args.verified_release_pr is None and args.verified_local_main is None
                and args.no_deploy_reason is None, '未合并 PR 不能核实整组交付')
        state.update(pr=number, stage="核对任务 PR", next="核对范围及候选，禁止依据摘要合入")
        if pr["state"] == "closed":
            state.update(stage="未合入已关闭", next="人工核对关闭原因")
        elif pr["draft"]:
            state.update(stage="草稿", next="完成验证和审查后核对转正式授权")
    scope = SimpleNamespace(pr_info=pr, parent=parent, pr=state["pr"], merge=state["merge"])
    state.update(local_status(scope, args), base=pr["base"]["sha"])
    if state["pr"] and pr["state"] == "open" and not pr["draft"]:
        import check_task_pr
        from task_evidence import READ_ERRORS
        inputs = SimpleNamespace(pr=state["pr"], issue=[item.number for item in issues],
                                 head_sha=state["head"], base_sha=state["base"], timeout=60, wait=False)
        try:
            with redirect_stdout(None):
                code = check_task_pr.check(inputs, pr["body"].replace("\r\n", "\n"))
        except READ_ERRORS:
            state.update(ci="无法核实", next="核对基线、声明与当前轮次，运行 check_task_pr.py")
            raise VerificationError("任务候选或来源检查未通过，请复核当前轮次") from None
        state.update(ci="运行中或待生成" if code else "任务候选与来源已核实",
                     next="继续只读跟踪" if code else "核对本机证据、审查与合入授权")
    print(json.dumps(state, ensure_ascii=False))


def offline(plan, args):
    """使用计划生成与在线流程相同的评论。离线结果不能用于授权写入。"""
    require(plan["tickets"] and audit.sha(plan["merge"]), "缺少工单或提交")
    require(re.fullmatch(r"[A-Za-z0-9-]+/[A-Za-z0-9_.-]+", plan["repository"])
            and plan.get("branch", "reg") in ("main", "reg"), "计划仓库或分支不符")
    history = plan.get("history", "")
    if plan.get("branch") == "main":
        require(args.verified_release_pr is None, "任务直发不能指定发布 PR")
        history = task_history(plan["pr"], plan["repository"], plan["ci"], deployment_statement(args))
    else:
        require(args.verified_local_main is None and args.verified_release_pr is None,
                "发布续办需在线核实发布 PR 和版本")
    drafts = {}
    for key, data in plan["tickets"].items():
        require(re.fullmatch("[1-9][0-9]{0,15}", key), "工单编号异常")
        if key == str(plan["parent"]) and plan.get("branch", "reg") == "reg" and len(plan["dependencies"]) > 1 and not data["summary"]:
            continue
        lines = data["verified"]
        require(isinstance(lines, list) and all(map(audit.positive, lines)) and lines == sorted(set(lines))
                and lines == data["pending"], f"#{key} 清单尚未确认")
        require(all(audit.sha(c) for c in data["commits"]), f"#{key} 提交格式无效")
        issue = SimpleNamespace(number=int(key), repository=plan["repository"], body_html="")
        text = draft(issue, data, plan["merge"], data["commits"], history)
        problems = list(audit.comment_problems(text, manual_required=bool(data["manual"]), draft=True))
        require(not problems, f"#{key} 评论需复核 " + "、".join(f"第{n}行 {reason}" for n, _, reason in problems))
        drafts[key] = text
    require(drafts, "没有待检查评论")
    with tempfile.TemporaryDirectory() as folder:
        for key, text in drafts.items():
            Path(folder, key + ".md").write_text(text, encoding="utf-8")
        subprocess.run(["./scripts/check-sensitive.sh", "snapshot", folder], check=True, capture_output=True)
    for key, text in drafts.items():
        print(f"#{key}\n{text}")
    print("离线预检通过，部署范围须在线核实。未核实远端、提交归属、人工验收要求或写入授权")


def run(args):
    os.umask(0o077)
    if args.task is not None:
        require(Path.cwd() == Path(__file__).resolve().parents[1], "须在仓库根目录执行")
        return task_status(args)
    require(Path.cwd() == Path(__file__).resolve().parents[1] and not args.plan.resolve().is_relative_to(Path.cwd()),
            '在仓库根目录执行，使用仓库外私有计划文件')
    if args.init:
        scope = snapshot(*args.init, args.previous_pr, branch=args.branch or 'reg', child_pr=args.child_pr)
        if scope.branch == 'reg':
            defer_parent(scope, args.progress)
        else:
            require(not completed(scope.issues[scope.parent]), '父单已关闭，请用原任务计划复核')
        require(args.single is None or scope.numbers == [args.single], '单工单编号或范围不符')
        plan = template(scope, args.review_comment)
        for number, ident in args.revise_comment:
            ticket = plan['tickets'].get(str(number))
            require(ticket and 'revision' not in ticket and 'review' not in ticket,
                    '修订须指定未关闭的计划工单，每单限一次，不能修订历史复核原文')
            record = check_notes(scope.issues[number], scope.rows[number][1], scope.commits, scope.merge)
            ticket['revision'] = revision_target(scope, number, ident, record)
        with args.plan.open('x') as stream:
            json.dump(plan, stream, ensure_ascii=False, indent=2)
        print('已生成本地模板；按依赖顺序核对：', [n for n in scope.order if n != args.progress.waiting_parent])
        return
    require(args.previous_pr is None and not args.plan.is_symlink() and args.plan.is_file(),
            '请使用普通计划文件；仅初始化时可指定原 PR')
    with args.plan.open() as stream:
        info = os.fstat(stream.fileno())
        require(info.st_uid == os.getuid() and not info.st_mode & 0o077, '计划文件须私有')
        try:
            fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise VerificationError('该计划正在使用') from None
        args.plan_stat = info
        plan = json.load(stream)
        args.progress.pr = plan['pr'] if audit.positive(plan.get('pr')) else None
        args.progress.plan_digest = digest(plan)
        if args.single is not None:
            require(plan['parent'] == args.single and list(plan['dependencies']) == [str(args.single)]
                    and list(plan['tickets']) == [str(args.single)], '单工单编号或范围不符')
        branch = plan.get('branch', 'reg')
        require(args.branch is None or args.branch == branch, '目标分支与计划不符')
        require(branch == 'main' or args.no_deploy_reason is None or args.verified_release_pr is not None,
                '历史父单无需部署也须核实发布 PR')
        if args.offline:
            return offline(plan, args)
        scope = snapshot(plan['parent'], plan['pr'], plan['previous'], plan, branch=branch,
                         deployed=args.verified_local_main, joint=args.apply is not None)
        # 原格式没有 CI 轮次、全体负责人和已闭单指纹。仅在内存补齐，摘要绑定新证据，
        # 旧审批摘要不能授权新执行；任何不完整的混合版本都由 verify 拒绝。
        added = {'ci', 'commits_digest', 'assignees', 'completed', 'counts'}
        if not added.intersection(plan):
            current = header(scope, plan['tickets'])
            plan.update({key: current[key] for key in added})
            print('旧计划已按远端证据补齐，请重新预览并核对摘要')
        args.progress.legacy_identity = 'pr_identity' not in plan
        if args.progress.legacy_identity:
            plan['pr_identity'] = pr_identity(scope)
            print('旧计划已核对任务 PR 来源和基线，请重新预览并核对摘要')
        with ExitStack() as locks:
            execute(scope, plan, args, shared_targets(locks, scope))


def save_pending(args):
    # 只保留本次中断的核对线索，不修改审批计划，也不读取线索作为授权。
    state = args.progress
    with tempfile.NamedTemporaryFile(mode='w', dir=args.plan.parent, prefix='delivery-pending-',
                                     suffix='.json', delete=False) as stream:
        json.dump(dict(**state.pending, plan_digest=state.plan_digest, confirmed=state.confirmed), stream)


def main():
    parser = audit.DeliveryParser(description=__doc__, allow_abbrev=False)
    parser.add_argument('plan', type=Path, nargs='?')
    parser.add_argument('--review-comment', type=int, nargs=2, metavar=('ISSUE', 'COMMENT'),
                        action='append', default=[], help='初始化历史复核项，追加交付记录并保留原评论')
    parser.add_argument('--revise-comment', type=int, nargs=2, metavar=('ISSUE', 'COMMENT'),
                        action='append', default=[], help='初始化时指定要修订的工单及原评论编号')
    parser.add_argument('--single', type=int, metavar='ISSUE', help='限定计划只交付这一张工单，保留全部检查')
    parser.add_argument('--task', type=int, help='无计划时按工单编号查询直发或历史交付')
    parser.add_argument('--pr', type=int, help='无计划查询时指定原任务或集成 PR')
    actions = parser.add_mutually_exclusive_group()
    actions.add_argument('--offline', action='store_true', help='仅离线检查计划与评论')
    actions.add_argument('--status', action='store_true', help='只读核实远端交付状态与下一步')
    actions.add_argument('--init', nargs=2, type=int, metavar=('PARENT', 'PR'))
    actions.add_argument('--apply', metavar='PREVIEW_DIGEST')
    parser.add_argument('--verified-no-late-write', action='store_true',
                        help='声明已取得原请求未生效且不能延迟生效的独立证据，不能仅凭等待或用户许可')
    parser.add_argument('--confirm-not-applied', metavar='DIGEST', help='仅限已人工核实待定步骤未生效后随 --apply 指定')
    parser.add_argument('--verified-release-pr', type=int, metavar='PR', help='同仓库 reg 合入 main 的发布 PR 号')
    parser.add_argument('--verified-local-main', metavar='SHA', help='声明本地部署成功，已核实 main 运行版本和健康检查')
    parser.add_argument('--branch', choices=('reg', 'main'), help='初始化默认 reg；任务直发指定 main，后续默认沿用计划')
    parser.add_argument('--no-deploy-reason', help='声明整组无需部署的理由，历史发布须同时核实发布 PR')
    parser.add_argument('--report', type=Path, help='状态查询时核验任务头的正式 affected 报告')
    parser.add_argument('--child-pr', type=int, action='append', nargs=2, default=[], metavar=('CHILD', 'PR'),
                        help='已完成子单与独立任务 PR，主线初始化或无计划查询时可重复指定')
    parser.add_argument('--previous-pr', type=int)
    parser.add_argument('--json', action='store_true', help='仅输出脱敏结果与请求统计')
    args = parser.parse_args()
    if args.review_comment and not args.init:
        parser.invalid('--review-comment 仅用于初始化计划')
    if args.revise_comment and not args.init:
        parser.invalid('--revise-comment 仅用于初始化计划')
    if args.single is not None and (args.task is not None or not audit.positive(args.single)):
        parser.invalid('--single 须提供单工单计划及其编号')
    if args.task is not None:
        if not args.status or not audit.positive(args.task) or any(value is not None for value in (
                args.plan, args.branch, args.previous_pr)):
            parser.invalid('--task 仅用于无计划的只读状态查询')
    elif args.plan is None:
        parser.invalid('须指定计划文件或用 --status --task 查询')
    if args.pr is not None and not args.task:
        parser.invalid('--pr 仅用于无计划的只读状态查询')
    if args.child_pr and not (args.init or args.task):
        parser.invalid('--child-pr 仅用于主线初始化或无计划查询，续办沿用计划')
    if args.report and not args.status:
        parser.invalid('报告仅用于状态核验')
    if args.init and any(value is not None for value in
                         (args.no_deploy_reason, args.verified_local_main, args.verified_release_pr)):
        parser.invalid('部署声明仅用于预览和执行')
    if args.verified_no_late_write and not args.confirm_not_applied:
        parser.invalid("须绑定本次未生效确认摘要")
    if args.confirm_not_applied is not None and args.apply is None:
        parser.invalid('--confirm-not-applied 仅用于执行原计划')
    phase = 'init' if args.init else 'preview' if args.apply is None else 'apply'
    if args.offline or args.status:
        phase = 'offline' if args.offline else 'status'
    stats.reset(phase)
    args.progress = progress()
    error = reason = None
    try:
        with redirect_stdout(None if args.json else sys.stdout):
            run(args)
    except VerificationError as exc:
        if isinstance(exc, CommentError):
            result = audit.AuditResult(pr=getattr(args.progress, "pr", None))
            result.add("blocked", **exc.problem)
            args.progress.diagnostics = result.diagnostics
        error = str(exc)
        reason = 'denied' if isinstance(exc, RequestDenied) else 'verification_failed'
    except (ValueError, TypeError, KeyError, IndexError, AttributeError, OSError, ImportError, subprocess.SubprocessError):
        error = '计划、远端数据或敏感信息检查异常，已停止；请核实后重新预览'
        reason = 'invalid_data_or_scan'
    if error and not getattr(args.progress, "diagnostics", None):
        args.progress.diagnostics = [dict(status="blocked", source="delivery", issue=None, pr=None,
                                          field=None, line=None, comment_id=None, reason=error,
                                          recoverable=False, next_step="核对远端、权限、版本和原计划后重新预览")]
    if error and phase == "status":
        status = getattr(args.progress, "delivery_status", {})
        status.update(blocked=True, reason=reason)
        if args.task is not None:
            status['gap'] = error
            if reason == 'denied':
                status['next'] = '停止操作，核对访问权限和限流状态'
        status.setdefault("next", "停止操作，复核远端、权限和本机证据")
        args.progress.delivery_status = status
        if not args.json:
            print(json.dumps(status, ensure_ascii=False))
    if args.progress.pending:
        args.progress.recovery = "保留计划，用 --status 核对远端，避免延迟生效导致重复写入。仅继续独立工作。"
        reason = 'write_unverified'
        error = '写入结果无法核实，先核对远端，禁止盲目重试：' + error
        try:
            save_pending(args)
            error += '；已在计划同目录保留核对线索'
        except OSError:
            reason = 'write_unverified_hint_failed'
            error += '；线索写入失败，请保留原计划'
    if args.json:
        print(json.dumps(dict(result='unverified' if error else 'passed', phase=phase, reason=reason,
                              recovered=args.progress.recovered, confirmed=args.progress.confirmed,
                              resumed=args.progress.resumed, before_parent=args.progress.before_parent,
                              waiting_parent=args.progress.waiting_parent,
                              next_step=getattr(args.progress, "recovery", None) or (PARENT_NEXT if args.progress.waiting_parent and not error else None),
                              delivery_status=getattr(args.progress, 'delivery_status', None),
                              diagnostics=getattr(args.progress, 'diagnostics', []),
                              stats=stats.snapshot())))
    else:
        print(stats.summary(), f"；响应不确定但回读确认 {args.progress.recovered} 次", file=sys.stderr)
        if error:
            print(error, file=sys.stderr)
    return int(bool(error))


if __name__ == '__main__':
    sys.exit(main())
