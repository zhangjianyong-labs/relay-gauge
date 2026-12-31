"""在临时 main 及本地裸仓库中运行真实来源入口，GitHub 只走模拟 gh。"""

import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import GitHubFixture

SCRIPT = Path(__file__).resolve().with_name("release_source.py")
REPO = "repos/{owner}/{repo}"


class ReleaseSourceTests(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.tree = self.root / "private-tree"
        self.tree.mkdir()
        self.env = dict(HOME=str(self.root), PATH=os.defpath, GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="file:ssh",
                        GIT_SSH=str(self.root / "ssh"), GIT_SSH_VARIANT="ssh")
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.email", "test@example.invalid")
        self.git("config", "user.name", "Test")
        (self.tree / "file").write_text("release\n")
        self.git("add", "file")
        self.git("commit", "-qm", "发布测试")
        self.sha = self.git("rev-parse", "HEAD")
        remote = self.root / "private-remote.git"
        self.git("clone", "-q", "--bare", ".", remote)
        # 只用模拟 SSH 在本机连接裸仓库，保留真实 Git 的 URL 展开逻辑。
        helper = self.root / "ssh"
        helper.write_text("""#!/bin/sh
case "$*" in
  *git-upload-pack*) exec git upload-pack "$HOME/private-remote.git" ;;
  *git-receive-pack*) exec git receive-pack "$HOME/private-remote.git" ;;
  *) exit 1 ;;
esac
""")
        helper.chmod(0o700)
        self.git("remote", "add", "origin", "git@github.com:example/project.git")
        self.repo = dict(full_name="example/project")
        self.pulls = f"repos/example/project/commits/{self.sha}/pulls?per_page=100"
        self.row = dict(merged_at="2026-01-01T00:00:00Z", merge_commit_sha=self.sha,
                        head=dict(ref="task/42", repo=self.repo), base=dict(ref="main", repo=self.repo))

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.tree, env=self.env, text=True).strip()

    def check(self, status, data, sha=None):
        self.prepare_gh(data)
        env = dict(self.env, PATH=str(self.root) + ":" + os.defpath)
        return self.run_check(status, env, SCRIPT, self.tree, sha or self.sha, controlled_time=True)

    def serve_pr(self, *responses):
        """逐次返回带原始响应头的模拟 gh 输出，允许故障与正常数据交错。"""
        (self.root / "gh").write_text(f"""#!{sys.executable} -I
from pathlib import Path
import sys
log = Path(__file__).with_name("requests")
request = len(log.read_text().splitlines())
with log.open("a") as stream:
    print(sys.argv[6], file=stream)
if not request:
    print({json.dumps(self.repo)!r})
else:
    stdout, stderr = {responses!r}[request - 1]
    print(stdout)
    if stderr:
        sys.exit(stderr)
""")

    def test_http_denial_in_headers_precedes_transient_stderr(self):
        for status, reason in (("403 Forbidden", "权限"), ("429 Too Many Requests", "限流")):
            with self.subTest(status=status):
                self.serve_pr((f"HTTP/2.0 {status}\r\n\r\nprivate-body", "gh: EOF"),
                              ("HTTP/2.0 200 OK\n\n" + json.dumps([self.row]), ""))
                self.assertRegex(self.check(1, {}), f"关联 PR 查询.*{reason}.*请")
                self.assertEqual(self.requests(), [REPO, self.pulls])

    def page(self, link):
        return "HTTP/2.0 200 OK\r\nLink: " + link + "\r\n\r\n" + json.dumps([self.row]), ""

    def test_next_link_cannot_hide_a_second_matching_pr(self):
        first = "<https://api.github.com/items?page=1&per_page=100>"
        second = "<https://api.github.com/items?per_page=100&page=2>"
        for link in (f'{second}; rel=next, {second}; rel="last"',
                     f'{second}; rel="next last"', f'{second}; rel="last"\r\nLink: {second}; rel="next"'):
            with self.subTest(link=link):
                self.serve_pr(self.page(link), self.page(f'{first}; rel="prev", {first}; rel="first"'))
                self.assertRegex(self.check(1, {}), "来源唯一性.*多条")
                self.assertEqual(self.requests(), [REPO, self.pulls, self.pulls + "&page=2"])

    def test_incomplete_or_conflicting_links_block_release(self):
        second = "<https://api.github.com/items?page=2>"
        for link in (f'{second}; rel="nex', f'{second}; rel=nex', f'{second}; rel="last"',
                     f'{second}; rel="next",', f'{second}; rel="next", {second}; rel="next"',
                     '<https://api.github.com/items?page=2&page=3>; rel="next"',
                     '<https://api.github.com/items?page=3>; rel="next"'):
            with self.subTest(link=link):
                self.serve_pr(self.page(link))
                self.assertRegex(self.check(1, {}), "关联 PR 查询.*数据异常")
                self.assertEqual(self.requests(), [REPO, self.pulls])

    def test_pagination_must_reach_announced_last_page(self):
        link = '<https://api.github.com/items?page=2>; rel="next", <https://api.github.com/items?page=3>; rel="last"'
        self.serve_pr(self.page(link), ("HTTP/2.0 200 OK\n\n" + json.dumps([dict(self.row, merged_at=None)]), ""))
        self.assertRegex(self.check(1, {}), "关联 PR 查询.*数据异常")
        self.assertEqual(self.requests(), [REPO, self.pulls, self.pulls + "&page=2"])

    def test_github_lookup_must_match_the_repository_of_origin(self):
        other = dict(full_name="example/other")
        pulls = self.pulls.replace("example/project", "example/other")
        row = dict(self.row, head=dict(ref="task/42", repo=other), base=dict(ref="main", repo=other))
        report = self.check(1, {REPO: other, pulls: [[row]]})
        self.assertRegex(report, "仓库.*不一致.*请")
        self.assertNotIn(other["full_name"], report)
        self.assertEqual(self.requests(), ["GET " + REPO])

    def test_rewritten_origin_must_match_the_github_repository(self):
        self.git("config", "url.git@github.com:example/other.git.insteadOf", "git@github.com:example/project.git")
        report = self.check(1, {REPO: self.repo, self.pulls: [[self.row]]})
        self.assertRegex(report, "仓库.*不一致.*请")
        self.assertEqual(self.requests(), ["GET " + REPO])

    def test_unexpected_github_host_stops_before_lookup(self):
        self.env["GH_HOST"] = "private.invalid"
        report = self.check(1, {REPO: self.repo, self.pulls: [[self.row]]})
        self.assertRegex(report, "仓库.*请")
        self.assertNotIn("private.invalid", report)
        self.assertEqual(self.requests(), [])

    def test_wrong_commit_reports_stage_and_remedy_before_network_reads(self):
        report = self.check(1, {}, "a" * 40)
        self.assertRegex(report, "main 发布来源.*指定提交.*不一致.*请")
        self.assertNotIn(self.sha, report)
        self.assertEqual(self.requests(), [])

    def test_failed_pr_page_is_retried_without_repeating_successful_reads(self):
        self.check(0, {REPO: self.repo, self.pulls: [dict(sequence=["eof", [self.row]])]})
        self.assertEqual(self.stdout.strip(), self.sha)
        self.assertEqual(self.requests(), ["GET " + REPO, "GET " + self.pulls, "GET " + self.pulls])

    def test_repo_lookup_has_its_own_budget_and_stops_before_pr_on_failure(self):
        for response, attempts, outcome in (("network", 3, "重试"), ("limited", 1, "限流"),
                                            ("denied", 1, "权限"), ("truncated", 1, "数据异常")):
            with self.subTest(response=response):
                self.assertRegex(self.check(1, {REPO: response}), f"仓库查询.*{outcome}.*请")
                self.assertEqual(self.requests(), ["GET " + REPO] * attempts)
        self.check(0, {REPO: dict(sequence=["network", "eof", self.repo]),
                       self.pulls: [dict(sequence=["network", "eof", [self.row]])]})
        self.assertEqual(self.requests(), ["GET " + REPO] * 3 + ["GET " + self.pulls] * 3)

    def test_pr_read_diagnosis_does_not_retry_denials_or_bad_data(self):
        for response, reason in (("denied", "权限"), ("limited", "限流"), ("truncated", "数据异常")):
            with self.subTest(response=response):
                report = self.check(1, {REPO: self.repo, self.pulls: [response]})
                self.assertRegex(report, f"关联 PR 查询.*{reason}.*请")
                self.assertEqual(self.requests(), ["GET " + REPO, "GET " + self.pulls])

    def test_pagination_shares_two_retries_and_still_requires_one_merge(self):
        for final, status, diagnosis in (([self.row], 0, self.sha), ("eof", 1, "重试.*请"),
                                         ([dict(self.row, merged_at=None)], 1, "唯一性.*缺少.*请")):
            with self.subTest(status=status, diagnosis=diagnosis):
                pages = [dict(sequence=["eof", [dict(self.row, merged_at=None)]]),
                         dict(sequence=["network", final])]
                report = self.check(status, {REPO: self.repo, self.pulls: pages})
                self.assertRegex(report, diagnosis)
                self.assertEqual(self.requests(), ["GET " + REPO] + ["GET " + self.pulls] * 2
                                 + ["GET " + self.pulls + "&page=2"] * 2)

    def test_page_deadline_counts_reads_and_backoff(self):
        # 真实命令，虚拟耗时。第一页失败耗时 30s，退避 0.25s 后重读耗时 29.25s。
        # 下一页只剩 0.5s，若再次失败则预算不足以完成第二次退避。
        probe = self.root / "probe.py"
        probe.write_text("""
import runpy, subprocess, sys, time
run = subprocess.run
durations = iter([30, 29.25, 0])
def timed(command, **options):
    if command[0] == 'gh' and '--include' in command:
        print(options['timeout'])
        time.sleep(next(durations))
    return run(command, **options)
subprocess.run = timed
sys.argv.pop(0)
runpy.run_path(sys.argv[0], run_name="__main__")
""")
        pages = [dict(sequence=["eof", [self.row]]), "network"]
        self.prepare_gh({REPO: self.repo, self.pulls: pages})
        env = dict(self.env, PATH=str(self.root) + ":" + os.defpath)
        self.run_check(1, env, probe, SCRIPT, self.tree, self.sha, controlled_time=True)
        self.assertIn("预算耗尽", self.stderr)
        self.assertEqual([float(value) for value in self.stdout.splitlines()], [60, 29.75, 0.5])
        self.assertEqual(len(self.requests()), 4)

    def test_recovered_read_rejects_duplicate_or_malformed_evidence(self):
        for extra, diagnosis in ((self.row, "唯一性.*多条"), ({}, "数据异常"),
                                 (dict(self.row, merged_at=True), "数据异常"),
                                 (dict(self.row, merge_commit_sha=None), "数据异常")):
            with self.subTest(extra=extra):
                pages = [[self.row], dict(sequence=["network", [extra]])]
                self.assertRegex(self.check(1, {REPO: self.repo, self.pulls: pages}), diagnosis)
                self.assertEqual(len(self.requests()), 4)

    def test_only_clean_main_at_exact_sha_is_accepted(self):
        self.check(0, {REPO: self.repo, self.pulls: [[self.row]]})
        self.git("checkout", "-qb", "reg")
        self.assertRegex(self.check(1, {}), "工作树.*请.*main")
        self.assertEqual(self.requests(), [])

    def test_detached_head_and_invalid_sha_are_refused_before_reads(self):
        self.assertRegex(self.check(1, {}, "private-input"), "指定提交.*无效.*请")
        self.git("checkout", "-q", "--detach")
        self.assertRegex(self.check(1, {}), "工作树.*请.*main")
        self.assertEqual(self.requests(), [])

    def test_release_must_be_an_actual_same_repository_main_merge(self):
        repo = self.repo
        row = self.row
        for rows, accepted in (([row], True), ([dict(row, head=dict(ref="reg", repo=repo))], True),
                               ([], False), ([row, row], False), ([dict(row, merged_at=None)], False),
                               ([dict(row, merge_commit_sha="a"*40)], False),
                               ([dict(row, head=dict(ref="reg", repo=dict(full_name="other/repo")))], False),
                               ([dict(row, base=dict(ref="reg", repo=repo))], False)):
            with self.subTest(rows=rows):
                self.check(0 if accepted else 1, {REPO: repo, self.pulls: [rows]})
                self.assertEqual(self.requests(), ["GET " + REPO, "GET " + self.pulls])

    def test_dirty_worktree_is_rejected(self):
        (self.tree / "file").write_text("dirty\n")
        self.assertIn("不干净", self.check(1, {}))
        self.assertEqual(self.requests(), [])

    def test_remote_history_retries_only_transient_failures(self):
        helper = self.root / "git"
        log = self.root / "fetches"
        helper.write_text("""#!/bin/sh
case " $* " in
    *" fetch "*)
        echo fetch >> "$HOME/fetches"
        if test "$(wc -l < "$HOME/fetches")" -le 2; then
            cat "$HOME/failure" >&2
            exit 128
        fi ;;
esac
PATH=${PATH#*:} exec git "$@"
""")
        helper.chmod(0o700)
        for error, attempts, diagnosis in (("Connection reset by peer", 3, self.sha),
                                           ("Authentication failed: EOF", 1, "权限"),
                                           ("HTTP 429 timeout", 1, "限流"),
                                           ("unknown", 1, "原因不明")):
            with self.subTest(error=error):
                log.write_text("")
                (self.root / "failure").write_text("private-host " + error)
                report = self.check(0 if attempts > 1 else 1, {REPO: self.repo, self.pulls: [[self.row]]})
                self.assertEqual(len(log.read_text().splitlines()), attempts)
                self.assertIn(diagnosis, report)
                if attempts == 1:
                    self.assertRegex(report, "远端 main.*请")
                    self.assertEqual(self.requests(), [])

    def test_clean_head_drift_during_pr_recovery_is_rejected(self):
        gh = self.root / "gh"
        gh.write_text(gh.read_text() + """
if '--include' in args:
    import subprocess
    subprocess.run(['git', 'commit', '-q', '--allow-empty', '-m', 'drift'], check=True)
""")
        report = self.check(1, {REPO: self.repo, self.pulls: [dict(sequence=["eof", [self.row]])]})
        self.assertRegex(report, "指定提交.*不一致.*请")
        self.assertEqual(len(self.requests()), 3)

    def test_unpushed_local_main_commit_is_rejected(self):
        (self.tree / "file").write_text("local only\n")
        self.git("commit", "-qam", "本地未推送")
        self.assertRegex(self.check(1, {}, self.git("rev-parse", "HEAD")), "远端 main.*历史.*请")
        self.assertEqual(self.requests(), [])

    def test_sha_missing_from_remote_main_is_rejected(self):
        self.git("checkout", "-q", "--orphan", "other-history")
        (self.tree / "file").write_text("unrelated\n")
        self.git("add", "file")
        self.git("commit", "-qm", "独立远端历史")
        self.git("push", "-q", "--force", "origin", "HEAD:refs/heads/main")
        self.git("checkout", "-q", "main")
        self.assertRegex(self.check(1, {}), "远端 main.*历史.*请")
        self.assertEqual(self.requests(), [])

    def test_valid_merged_ancestor_of_remote_main_is_accepted(self):
        (self.tree / "file").write_text("remote descendant\n")
        self.git("commit", "-qam", "远端后续提交")
        self.git("push", "-q", "origin", "main:main")
        self.git("reset", "-q", "--hard", self.sha)
        self.check(0, {REPO: self.repo, self.pulls: [[self.row]]})


if __name__ == "__main__":
    unittest.main()
