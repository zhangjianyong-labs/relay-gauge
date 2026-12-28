"""工单与交付检查共用的隔离 gh 模拟环境。"""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


FAKE_GH = r'''
import fcntl
import json
from pathlib import Path
import sys
import re

args = sys.argv[1:]
prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
log = Path(__file__).with_name("requests").open("a")
fcntl.flock(log, fcntl.LOCK_EX)
data = json.loads(Path(__file__).with_name("fixtures.json").read_text())
options = []
if args == ["api", "graphql", "--input", "-"]:
    request = json.load(sys.stdin)
    assert request["query"].strip().startswith("query") and isinstance(request["variables"], dict)
    endpoint = "graphql"
    print("POST graphql", file=log)
elif (args[:2] == ["api", "--method"] and args[4:] == ["--input", "-", "--silent"]
      and "writes" in data):
    method, path = args[2:4]
    match = re.fullmatch(r'repos/(\w+/\w+)/issues/(\d+)(/comments)?', path)
    repo, number, comment = match.groups()
    key = 'repos/{owner}/{repo}/issues/' + number
    issue = data[key]
    assert issue['repository_url'] == 'https://api.github.com/repos/' + repo
    payload = json.load(sys.stdin)
    step = 'comment' if comment else 'checklist' if 'body' in payload else 'close'
    assert method == ('POST' if comment else 'PATCH')
    print(method, step, file=log)
    outcome = data['writes'][step]
    if outcome in ('lost', 'ok'):
        if comment:
            body = payload['body']
            html = ''.join(f'<p><a href="{p}">link</a></p>' if p.startswith('https://') else f'<p>{p}</p>'
                           for p in body.splitlines())
            notes = data[key + '/comments?per_page=100'][-1]
            notes.append(dict(id=len(notes)+1, author_association='OWNER', body=body, body_html=html,
                              issue_url='https://api.github.com/' + path.removesuffix('/comments'),
                              user=data['user'], updated_at='time'))
            issue['comments'] += 1
        else:
            issue.update(payload)
            if step == 'checklist':
                issue['body_html'] = '<li><input type="checkbox" checked>验收</li>'
        Path(__file__).with_name("fixtures.json").write_text(json.dumps(data))
    if outcome == 'ok':
        sys.exit(0)
    if outcome == 'denied':
        sys.exit('gh: private-diagnostic (HTTP 403)')
    sys.exit('private-diagnostic: unexpected EOF')
elif args[:5] == prefix and len(args) >= 6:
    target = args[5]
    endpoint = re.sub(r'&page=\d+$', '', target)
    options = ["--include"] if "per_page=100" in endpoint else []
    if args[6:] != options:
        Path(__file__).with_name("unexpected").touch()
        sys.exit(1)
    print("GET", target, file=log)
else:
    endpoint = None
if endpoint not in data:
    Path(__file__).with_name("unexpected").touch()
    sys.exit(1)

def next_response(response):
    if isinstance(response, dict) and "sequence" in response:
        sequence = response["sequence"]
        if len(sequence) > 1:
            response = sequence.pop(0)
            Path(__file__).with_name("fixtures.json").write_text(json.dumps(data))
            return response
        return sequence[0]
    return response

response = next_response(data[endpoint])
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
clock = types.ModuleType("time")
clock.__dict__.update(vars(time))
clock.monotonic = lambda: now
clock.sleep = advance
sys.modules["time"] = clock
sys.argv.pop(0)
runpy.run_path(sys.argv[0], run_name="__main__")
'''


class GitHubFixture(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -I\n" + FAKE_GH)
        gh.chmod(0o700)

    def requests(self):
        return (self.root / "requests").read_text().splitlines()

    def prepare_gh(self, data):
        (self.root / "requests").write_text("")
        (self.root / "fixtures.json").write_text(json.dumps(data))
        return {"HOME": str(self.root), "PATH": str(self.root)}

    def run_check(self, expected, env, script, *args, controlled_time=False):
        clock = ["-c", CONTROLLED_TIME] if controlled_time else []
        result = subprocess.run([sys.executable, "-I", "-B", *clock, script, *args], cwd=self.root, env=env,
                                capture_output=True, text=True, timeout=10)
        report = result.stdout + result.stderr
        self.stdout, self.stderr = result.stdout, result.stderr
        self.assertFalse((self.root / "unexpected").exists(), report)
        self.assertNotIn("Traceback", report)
        self.assertNotIn("private-", report)
        self.assertEqual(result.returncode, expected, report)
        return report
