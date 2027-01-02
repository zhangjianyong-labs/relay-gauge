"""工单与交付检查共用的隔离 gh 模拟环境。"""

import json
import os
from pathlib import Path
from shlex import quote
import subprocess
import sys
import tempfile
import unittest


FAKE_GH = r'''
import fcntl
import json
import os
import sys
import re

args = sys.argv[1:]
prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
# prepare_gh 预建日志以启用记录；只读预检不创建日志文件。
folder = os.path.dirname(__file__)
log_path = os.path.join(folder, "requests")
log = open(log_path, "a") if os.path.exists(log_path) else None
if log is not None:
    fcntl.flock(log, fcntl.LOCK_EX)

def record(method, target):
    if log is not None:
        print(method, target, file=log)

fixtures = os.path.join(folder, "fixtures.json")
with open(fixtures) as stream:
    data = json.load(stream)

def save():
    with open(fixtures, "w") as stream:
        stream.write(json.dumps(data))

def unexpected():
    with open(os.path.join(folder, "unexpected"), "a"):
        pass
    sys.exit(1)

def next_response(response):
    if isinstance(response, dict) and "sequence" in response:
        sequence = response["sequence"]
        if len(sequence) > 1:
            response = sequence.pop(0)
            save()
            return response
        return sequence[0]
    return response

options = []
if args == ["api", "graphql", "--input", "-"]:
    request = json.load(sys.stdin)
    assert request["query"].strip().startswith("query") and isinstance(request["variables"], dict)
    endpoint = "graphql"
    record("POST", "graphql")
    if data.get('graph_changes'):
        for key, change in data['graph_changes'].pop(0).items():
            if isinstance(data.get(key), dict) and isinstance(change, dict):
                data[key].update(change)
            else:
                data[key] = change
        save()
elif (args[:2] == ["api", "--method"] and args[4:] == ["--input", "-", "--silent"]
      and "writes" in data):
    method, path = args[2:4]
    revision = re.fullmatch(r'repos/([\w.-]+/[\w.-]+)/issues/comments/(\d+)', path)
    if revision:
        repo, ident = revision.groups()
        (key, original), = [(endpoint.split('/comments?')[0], note)
                            for endpoint, pages in data.items() if endpoint.endswith('/comments?per_page=100')
                            for page in pages for note in page if note['id'] == int(ident)]
        number = key.split('/')[-1]
        comment = None
    else:
        match = re.fullmatch(r'repos/([\w.-]+/[\w.-]+)/issues/(\d+)(/comments)?', path)
        repo, number, comment = match.groups()
        key = 'repos/{owner}/{repo}/issues/' + number
    issue = data[key]
    assert issue['repository_url'] == 'https://api.github.com/repos/' + repo
    payload = json.load(sys.stdin)
    step = 'revise' if revision else 'comment' if comment else 'checklist' if 'body' in payload else 'close'
    assert method == ('POST' if comment else 'PATCH')
    record(method, step)
    with open(os.path.join(folder, "write-order"), "a") as order:
        print(step, number, file=order)
    outcome = next_response(data['writes'][step])
    if outcome in ('lost', 'ok'):
        if comment or revision:
            body = payload['body']
            html = ''.join(f'<p><a href="{p}">{p}</a></p>' if p.startswith('https://') else f'<p>{p}</p>'
                           for p in body.splitlines())
            if 'render_refs' in data:
                project = data['render_refs']
                html = html.replace(' #463 ', f'<a href="https://github.com/{repo}/issues/463">#463</a>')
                html = html.replace('bbbbbbb ', f' <a href="https://github.com/{project}/commit/{"b"*40}">'
                                    '<tt>bbbbbbbbb</tt></a>')
            if data.get('link_deployment'):
                html = re.sub(r'（main） ([a-f0-9]{40})，',
                              rf'（main） <a href="https://github.com/{repo}/commit/\1"><tt>\1</tt></a>，', html)
            if revision:
                original.update(body=body, body_html=html, updated_at='after')
            else:
                pages = data[key + '/comments?per_page=100']
                ident = max((note['id'] for page in pages for note in page), default=0) + 1
                pages[-1].append(dict(id=ident, author_association='OWNER', body=body, body_html=html,
                                      issue_url='https://api.github.com/' + path.removesuffix('/comments'),
                                      user=data['user'], updated_at='time'))
                issue['comments'] += 1
        else:
            issue.update(payload)
            if step == 'checklist':
                issue['body_html'] = '<li><input type="checkbox" checked>验收</li>'
        # JSON 序列化后副本独立，原生关系中的同一工单也应反映写入结果。
        for endpoint, pages in data.items():
            if endpoint.endswith(('/sub_issues?per_page=100', '/dependencies/blocked_by?per_page=100')):
                for page in pages:
                    for item in page:
                        if item['number'] == int(number) and item['repository_url'] == issue['repository_url']:
                            item.update(issue)
        save()
    if outcome == 'ok':
        sys.exit(0)
    if outcome == 'client_closed':
        sys.exit('gh: private-diagnostic (HTTP 499)')
    if outcome == 'request_timeout':
        sys.exit('gh: private-diagnostic (HTTP 408)')
    if outcome == 'denied':
        sys.exit('gh: private-diagnostic (HTTP 403)')
    sys.exit('private-diagnostic: unexpected EOF')
elif args[:5] == prefix and len(args) >= 6:
    target = args[5]
    endpoint = re.sub(r'&page=\d+$', '', target)
    options = ["--include"] if "per_page=100" in endpoint else []
    if args[6:] != options:
        unexpected()
    record("GET", target)
else:
    endpoint = None
if endpoint != 'graphql' and endpoint not in data:
    unexpected()

def graph_response(request):
    # 使用与 REST 相同的合成工单。仅生成批量读取用到的查询字段。
    query, variables = request['query'], request['variables']
    repo = dict(nameWithOwner=variables['owner'] + '/' + variables['name'])
    root = 'repos/{owner}/{repo}/issues/'
    prefix = 'https://api.github.com/repos/'
    sub = '/sub_issues?per_page=100'

    if match := re.search(r'pullRequest\(number:(\d+)\)', query):
        pr = data['repos/{owner}/{repo}/pulls/' + match[1]]
        repo['pullRequest'] = dict(number=pr['number'], bodyHTML=pr.get('body_html'),
                                   merged=pr['merged'], mergedAt=pr['merged_at'], isDraft=pr['draft'],
                                   state='MERGED' if pr['merged'] and pr['state'] == 'closed' else pr['state'].upper(),
                                   mergeCommit=dict(oid=pr['merge_commit_sha']),
                                   headRepository=dict(nameWithOwner=pr['head']['repo']['full_name']),
                                   headRefName=pr['head']['ref'], headRefOid=pr['head']['sha'],
                                   baseRefName=pr['base']['ref'], baseRefOid=pr['base']['sha'])

    if match := re.search(r'ref\(qualifiedName:"refs/heads/(reg|main)"\)', query):
        branch = data['repos/{owner}/{repo}/branches/' + match[1]]
        repo['ref'] = dict(name=branch['name'], target=dict(oid=branch['commit']['sha']))

    def reference(row):
        return dict(number=row['number'], repository=dict(nameWithOwner=row['repository_url'].removeprefix(prefix)))

    def status(row):
        reason = row.get('state_reason')
        return dict(reference(row), state=row['state'].upper(), stateReason=reason.upper() if reason else None)

    def note(row):
        project, number = row['issue_url'].removeprefix(prefix).split('/issues/')
        return dict(fullDatabaseId=str(row['id']), author=row.get('user'), authorAssociation=row['author_association'],
                    body=row.get('body'), bodyHTML=row.get('body_html'), updatedAt=row.get('updated_at'),
                    issue=dict(number=int(number), repository=dict(nameWithOwner=project)))

    def connection(pages, total, convert):
        pages = [page[start:start + 100] for page in pages for start in range(0, max(len(page), 1), 100)]
        index = int(variables['cursor']) if 'after:$cursor' in query else 0
        items = pages[index]
        return dict(totalCount=total, nodes=[convert(item) for item in items],
                    pageInfo=dict(hasNextPage=index + 1 < len(pages), endCursor=str(index + 1) if items else None))

    parents = {item['number']: reference(data[key.removesuffix(sub)])
               for key, pages in data.items() if key.endswith(sub) for page in pages for item in page}
    for alias, number in re.findall(r'(i\d+):issue\(number:(\d+)\)', query):
        key = root + number
        row = data.get(key)
        if row is None and 'assignees(' not in query:
            row = next(item for endpoint, pages in data.items() if endpoint.endswith(sub)
                       for page in pages for item in page if item['number'] == int(number))
        node = dict(status(row), parent=parents.get(int(number)), body=row.get('body'), bodyHTML=row.get('body_html'),
                    updatedAt=row.get('updated_at', 'time'))
        if 'assignees(' in query:
            users = row['assignees']
            node['assignees'] = connection([users], len(users), dict)
        if 'comments(' in query:
            node['comments'] = connection(data[key + '/comments?per_page=100'], row['comments'], note)
        if 'blockedBy(' in query:
            node['blockedBy'] = connection(data[key + '/dependencies/blocked_by?per_page=100'],
                                           row['issue_dependencies_summary']['total_blocked_by'], status)
        if 'subIssues(' in query and key + sub in data:
            node['subIssues'] = connection(data[key + sub], row['sub_issues_summary']['total'], reference)
        elif 'subIssues(first:1)' in query:
            node['subIssues'] = dict(totalCount=row['sub_issues_summary']['total'])
        repo[alias] = node
    if 'viewer {' not in query:
        return dict(data=dict(repository=repo))
    return dict(data=dict(viewer=data['user'], repository=repo))

response = next_response(data.get(endpoint, 'auto'))
if endpoint == 'graphql' and response == 'auto':
    response = graph_response(request)
if options and isinstance(response, list):
    page = int(target.split("&page=")[-1]) if target != endpoint else 1
    print("HTTP/2.0 200 OK")
    if page < len(response):
        print(f'Link: <https://api.github.com/repos/example/project/items?page={page+1}&per_page=100>; rel="next"')
    print()
    response = next_response(response[page - 1])
if response == "denied":
    print("private-response")
    sys.exit("gh: private-diagnostic (HTTP 403)")
if response == "limited":
    sys.exit("gh: private-diagnostic: secondary rate limit, timed out")
if response == "eof":
    sys.exit("Get private-url: EOF")
if response == "network":
    sys.exit("Get private-url: dial tcp: i/o timeout")
if response == "truncated":
    print("[[")
    sys.exit(0)
print(json.dumps(response))
'''


CONTROLLED_TIME = '''
import runpy, subprocess, sys, time, types
now = 0
def advance(seconds):
    global now
    now += seconds
real_run = subprocess.run
def timed_run(*args, **kwargs):
    result = real_run(*args, **kwargs)
    if result.stdout and result.stdout.rstrip().endswith(b'"request_timeout"'):
        advance(kwargs["timeout"])
        raise subprocess.TimeoutExpired(result.args, kwargs["timeout"])
    return result
subprocess.run = timed_run
clock = types.ModuleType("time")
clock.__dict__.update(vars(time))
clock.monotonic = lambda: now
clock.sleep = advance
sys.modules["time"] = clock
sys.argv.pop(0)
runpy.run_path(sys.argv[0], run_name="__main__")
'''


def fixed_reads(root, data):
    """静态 REST 成功响应只序列化一次。会写入夹具的场景全程走原来的进程锁。"""
    if "writes" in data or "graph_changes" in data:
        return str(root)
    routes = []
    for endpoint, response in data.items():
        if not endpoint.startswith("repos/") or "&page=" in endpoint:
            continue
        paged = "per_page=100" in endpoint
        if paged:
            if not isinstance(response, list) or len(response) != 1:
                continue
            response = response[0]
        if not isinstance(response, (dict, list)) or "sequence" in response:
            continue
        key = f"7:{endpoint}:--include" if paged else f"6:{endpoint}:"
        body = ("HTTP/2.0 200 OK\n\n" if paged else "") + json.dumps(response)
        routes.append(f"    {quote(key)}) body={quote(body)} ;;")
    if not routes:
        return str(root)
    tools = root / "fixed-reads"
    tools.mkdir(exist_ok=True)
    gh = tools / "gh"
    gh.write_text(r'''#!/bin/sh
set -e
if [ "$1" = api ] && [ "$2" = -X ] && [ "$3" = GET ] && [ "$4" = -H ] &&
   [ "$5" = "Accept: application/vnd.github.full+json" ]; then
  case "$#:$6:$7" in
''' + "\n".join(routes) + r'''
    *) exec "$HOME/gh" "$@" ;;
  esac
  printf 'GET %s\n' "$6" >> "$HOME/requests"
  printf '%s\n' "$body"
else
  exec "$HOME/gh" "$@"
fi
''')
    gh.chmod(0o700)
    return os.pathsep.join((str(tools), str(root)))


class GitHubFixture(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -IS\n" + FAKE_GH)
        gh.chmod(0o700)

    def requests(self):
        return (self.root / "requests").read_text().splitlines()

    def prepare_gh(self, data):
        (self.root / "requests").write_text("")
        (self.root / "write-order").write_text("")
        (self.root / "fixtures.json").write_text(json.dumps(data))
        return {"HOME": str(self.root), "PATH": fixed_reads(self.root, data)}

    def run_check(self, expected, env, script, *args, controlled_time=False, timeout=10):
        clock = ["-c", CONTROLLED_TIME] if controlled_time else []
        result = subprocess.run([sys.executable, "-I", "-B", *clock, script, *args], cwd=self.root, env=env,
                                capture_output=True, text=True, timeout=timeout)
        report = result.stdout + result.stderr
        self.stdout, self.stderr = result.stdout, result.stderr
        self.assertFalse((self.root / "unexpected").exists(), report)
        self.assertNotIn("Traceback", report)
        self.assertNotIn("private-", report)
        self.assertEqual(result.returncode, expected, report)
        return report
