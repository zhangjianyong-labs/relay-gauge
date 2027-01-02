"""一次读取批量交付的账号、工单及原生关系，向审查逻辑提供 REST 同形数据。"""

import re
import time

from issue_check import BACKOFF, VerificationError, read_graphql


REFERENCE = 'number repository { nameWithOwner }'
STATUS = REFERENCE + ' state stateReason'
FIELDS = STATUS + ' updatedAt body bodyHTML parent { ' + REFERENCE + ' }'
WINDOW = 20  # 限制一次请求的别名和连接总数，普通十单只需一个窗口。
CONNECTIONS = {
    'assignees': 'login',
    'comments': ('fullDatabaseId author { login } authorAssociation body bodyHTML updatedAt '
                 'issue { ' + REFERENCE + ' }'),
    'blockedBy': STATUS,
    'subIssues': REFERENCE,
}


def require(condition, reason):
    if not condition:
        raise VerificationError(reason)


def connection(name, after=''):
    return (f'{name}(first:100{after}) {{ totalCount pageInfo {{ hasNextPage endCursor }} '
            f'nodes {{ {CONNECTIONS[name]} }} }}')


class Group:
    def __init__(self, repository, parent, pr, branch):
        self.branch = branch
        self.repository = repository
        self.parent = parent
        self.pr = pr
        self.body = None
        self.tips = []
        self.actor = None
        self.deadline = time.monotonic() + 60
        self.backoff = iter(BACKOFF)

    def tickets(self, numbers):
        for offset in range(0, len(numbers), WINDOW):
            window = numbers[offset:offset + WINDOW]
            repo = self.fetch(window)
            for number in window:
                yield number, repo[f'i{number}']

    def fetch(self, numbers, field=None, cursor=None):
        # 只将已验证的正整数用作别名和编号，仓库名与不透明游标走变量。
        owner, name = self.repository.split('/')
        variables = dict(owner=owner, name=name)
        if field:
            variables['cursor'] = cursor
            details = connection(field, ', after:$cursor')
            children = ''
        else:
            details = ' '.join(connection(key) for key in ('assignees', 'comments', 'blockedBy'))
            children = connection('subIssues')
        count = '' if field else 'subIssues(first:1) { totalCount }'
        tickets = '\n'.join(f'i{n}:issue(number:{n}) {{ ...Ticket {children if n == self.parent else count} }}'
                            for n in numbers)
        params = ', '.join(f'${key}:String!' for key in variables)
        query = f'''query({params}) {{
          viewer {{ login }}
          repository(owner:$owner, name:$name) {{ nameWithOwner
            pullRequest(number:{self.pr}) {{
              number bodyHTML merged mergedAt isDraft state mergeCommit {{ oid }}
              headRepository {{ nameWithOwner }} headRefName headRefOid baseRefName baseRefOid
            }}
            ref(qualifiedName:"refs/heads/{self.branch}") {{ name target {{ oid }} }}
            {tickets}
          }}
        }}
        fragment Ticket on Issue {{ {FIELDS} {details} }}'''
        data = read_graphql(query, variables, objects=len(numbers) + 2, page=True,
                            timeout=self.deadline - time.monotonic(), backoff=self.backoff)
        actor = login(data['viewer'])
        require(self.actor is None or self.actor == actor, '图查询期间操作账号变化')
        self.actor = actor
        repo = data['repository']
        require(repo['nameWithOwner'] == self.repository, '批量工单仓库不符')
        pr = repo['pullRequest']
        require(type(pr['number']) is int and pr['number'] == self.pr and isinstance(pr['bodyHTML'], str),
                '批量 PR 编号或正文不符')
        expected = self.expected_pr
        require(pr['merged'] is True and pr['state'] == 'MERGED' and pr['isDraft'] is False
                and pr['mergedAt'] == expected['merged_at']
                and pr['mergeCommit']['oid'] == expected['merge_commit_sha']
                and pr['headRepository']['nameWithOwner'] == self.repository
                and pr['headRefName'] == expected['head']['ref'] and pr['headRefOid'] == expected['head']['sha']
                and pr['baseRefName'] == self.branch and pr['baseRefOid'] == expected['base']['sha'],
                '批量 PR 身份、版本或合并状态已变化')
        require(self.body is None or self.body == pr['bodyHTML'], '分页期间 PR 正文已变化')
        self.body = pr['bodyHTML']
        ref = repo['ref']
        tip = ref['target']['oid']
        require(ref['name'] == self.branch and isinstance(tip, str), '批量目标分支异常')
        if not self.tips or self.tips[-1] != tip:
            self.tips.append(tip)
        return repo

    def nodes(self, node, field):
        number = node['number']
        page = node[field]
        total = page['totalCount']
        rows, cursors = [], set()
        error = f'#{number} {field} 分页不完整或数量异常'
        while True:
            items, info = page['nodes'], page['pageInfo']
            require(type(page['totalCount']) is int and page['totalCount'] == total
                    and isinstance(items, list) and len(items) <= 100 and (items or total == 0)
                    and type(info['hasNextPage']) is bool, error)
            cursor = info['endCursor']
            if items:
                require(isinstance(cursor, str) and cursor and cursor not in cursors, error)
            rows.extend(items)
            if not info['hasNextPage']:
                require(len(rows) == total, f'#{number} 评论数量不符，分页不完整' if field == 'comments' else error)
                return rows
            require(len(rows) < total, error)
            cursors.add(cursor)
            current = self.fetch([number], field, cursor)[f'i{number}']
            require(all(current[key] == node[key] for key in node if key not in CONNECTIONS),
                    f'#{number} 分页期间工单已变化')
            page = current[field]


def login(user):
    value = user['login']
    require(isinstance(value, str) and value.strip(), '缺少 GitHub 账号')
    return value


def reference(node, repository):
    number = node['number']
    require(type(number) is int and number > 0 and node['repository']['nameWithOwner'] == repository,
            '工单编号或所属仓库不符')
    return number


def status(node, repository):
    number = reference(node, repository)
    state, reason = node['state'], node['stateReason']
    require(state in ('OPEN', 'CLOSED') and (reason is None or isinstance(reason, str)), f'#{number} 工单状态异常')
    return dict(number=number, state=state.lower(), state_reason=reason.lower() if reason else None,
                repository_url=f'https://api.github.com/repos/{repository}')


def check_body(node, number):
    require(isinstance(node['body'], str) and isinstance(node['bodyHTML'], str)
            and isinstance(node['updatedAt'], str) and node['updatedAt'], f'#{number} 缺少正文或更新时间')


def comment(node, repository, number):
    ident = node['fullDatabaseId']
    check_body(node, number)
    require(reference(node['issue'], repository) == number and isinstance(ident, str)
            and re.fullmatch('[1-9][0-9]*', ident) and isinstance(node['authorAssociation'], str)
            and node['authorAssociation'], f'#{number} 评论来源或编号异常')
    return dict(id=int(ident), user=dict(login=login(node['author'])), author_association=node['authorAssociation'],
                body=node['body'], body_html=node['bodyHTML'], updated_at=node['updatedAt'],
                issue_url=f'https://api.github.com/repos/{repository}/issues/{number}')


def read_group(repository, parent, numbers, pr, branch, *, expected_pr):
    """返回操作账号、PR 渲染正文、各页观察到的目标分支顶端及 {工单号: (工单, 评论, 直接阻塞项)}；不接受部分数据。"""
    require(isinstance(repository, str) and re.fullmatch(r'[\w.-]+/[\w.-]+', repository), '批量仓库无效')
    require(type(pr) is int and pr > 0, '批量 PR 编号无效')
    require(branch in ('reg', 'main'), '批量目标分支无效')
    numbers = list(numbers)
    require(type(parent) is int and all(type(n) is int and n > 0 for n in numbers)
            and parent in numbers and len(set(numbers)) == len(numbers), '批量工单编号无效或重复')
    rows = {}
    try:
        group = Group(repository, parent, pr, branch)
        group.expected_pr = expected_pr
        for number, node in group.tickets(numbers):
            raw = status(node, repository)
            require(raw['number'] == number, f'#{number} 返回编号不符')
            check_body(node, number)
            if number == parent:
                children = [reference(child, repository) for child in group.nodes(node, 'subIssues')]
                require(len(children) == len(numbers) - 1 and set(children) == set(numbers) - {parent},
                        '批量子工单范围已变化或重复')
                require(not children or node['parent'] is None, f'#{number} 还有上级工单，不支持多层批量交付，请人工按层核对')
            else:
                require(reference(node['parent'], repository) == parent, f'#{number} 父工单不符')
                count = node['subIssues']['totalCount']
                require(type(count) is int and count >= 0, f'#{number} 下级工单数无效')
                require(count == 0, f'#{number} 还有下级工单，不支持多层批量交付，请人工按层核对')
            users = [dict(login=login(user)) for user in group.nodes(node, 'assignees')]
            notes = [comment(note, repository, number) for note in group.nodes(node, 'comments')]
            blockers = [status(item, repository) for item in group.nodes(node, 'blockedBy')]
            require(len({user['login'].casefold() for user in users}) == len(users)
                    and len({note['id'] for note in notes}) == len(notes)
                    and len({item['number'] for item in blockers}) == len(blockers),
                    f'#{number} 负责人、评论或阻塞项重复')
            raw.update(assignees=users, body=node['body'], body_html=node['bodyHTML'], comments=len(notes),
                       issue_dependencies_summary=dict(total_blocked_by=len(blockers)))
            rows[number] = raw, notes, blockers
        return group.actor, group.body, group.tips, rows
    except (KeyError, TypeError, ValueError):
        raise VerificationError('批量工单数据缺失或格式异常') from None


class CommentWindow(Group):
    """按联合检查已读的范围核对状态和全部评论。分页沿用同一预算和快照检查。"""

    def fetch(self, numbers, field=None, cursor=None):
        owner, name = self.repository.split('/')
        variables = dict(owner=owner, name=name)
        if field:
            variables['cursor'] = cursor
        details = connection('comments', ', after:$cursor' if field else '')
        tickets = '\n'.join(f'i{n}:issue(number:{n}) {{ ...Ticket }}' for n in numbers)
        params = ', '.join(f'${key}:String!' for key in variables)
        query = f'''query({params}) {{
          repository(owner:$owner, name:$name) {{ nameWithOwner {tickets} }}
        }}
        fragment Ticket on Issue {{ {STATUS} bodyHTML updatedAt {details} }}'''
        data = read_graphql(query, variables, objects=len(numbers), page=True,
                            timeout=self.deadline - time.monotonic(), backoff=self.backoff)
        repo = data['repository']
        require(repo['nameWithOwner'] == self.repository, '联合检查工单仓库不符')
        return repo

    def read(self, issue, node):
        number = issue.number
        raw = status(node, self.repository)
        require(raw['number'] == number and raw['state'] == issue.state
                and raw['state_reason'] == issue.state_reason and node['bodyHTML'] == issue.body_html
                and isinstance(node['updatedAt'], str) and node['updatedAt'],
                f'#{number} 工单状态、编号或正文已变化')
        require(node['comments']['totalCount'] == issue.comment_count, f'#{number} 评论数量不符')
        notes = []
        for item in self.nodes(node, 'comments'):
            ident = item['fullDatabaseId']
            require(reference(item['issue'], self.repository) == number and isinstance(ident, str)
                    and re.fullmatch('[1-9][0-9]*', ident) and isinstance(item['authorAssociation'], str)
                    and item['authorAssociation'], f'#{number} 评论来源或编号异常')
            notes.append(dict(id=int(ident), author_association=item['authorAssociation'],
                              user=item.get('author'), updated_at=item.get('updatedAt'),
                              body=item['body'], body_html=item['bodyHTML'],
                              issue_url=f'https://api.github.com/repos/{self.repository}/issues/{number}'))
        return notes


def read_comments(repository, issues):
    """返回每单的评论或该单错误，整页读取失败不能推断其余工单通过。"""
    window = CommentWindow(repository, None, None, None)
    tickets = {issue.number: issue for issue in issues}
    try:
        for number, node in window.tickets(list(tickets)):
            try:
                yield tickets[number], window.read(tickets[number], node), None
            except (KeyError, TypeError, ValueError):
                yield tickets[number], None, f'#{number} 评论数据缺失或格式异常'
            except VerificationError as error:
                yield tickets[number], None, str(error)
    except (KeyError, TypeError, ValueError):
        raise VerificationError('联合检查工单数据缺失或格式异常') from None
