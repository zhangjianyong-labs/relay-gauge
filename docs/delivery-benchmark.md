# 工单交付离线性能对照

#720 在同一套模拟 GitHub 上比较 `f75d109` 和 #712 开发版。每版 8 个场景各串行运行 3 轮，共 48 次，使用 Python 3.14.4。请求数三轮一致，耗时为各列独立中位数，单位为秒。箭头左侧为基线，右侧为开发版。

## 模拟结果

| 场景 | 逻辑请求 | 分页请求 | 模拟网络 | 本地 | 墙钟 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 批量 5 子单，本地工作流 | 61 → 61 | 41 → 41 | 2.079 → 2.073 | 0.446 → 0.467 | 2.963 → 2.986 |
| 批量 5 子单，远端工作流 | 65 → 65 | 41 → 41 | 2.225 → 2.195 | 0.472 → 0.435 | 3.099 → 3.110 |
| 批量 10 子单，本地工作流 | 96 → 96 | 61 → 61 | 3.442 → 3.314 | 0.976 → 0.903 | 4.859 → 4.682 |
| 批量 10 子单，远端工作流 | 100 → 100 | 61 → 61 | 3.630 → 3.422 | 0.889 → 0.961 | 4.998 → 4.841 |
| 联合检查 1 子单，0 后继 | 11 → 10 | 7 → 6 | 0.019 → 0.045 | 0.006 → 0.011 | 0.147 → 0.186 |
| 联合检查 1 子单，50 后继 | 60 → 10 | 7 → 6 | 0.091 → 0.044 | 0.009 → 0.010 | 0.223 → 0.181 |
| 联合检查 5 子单，0 后继 | 15 → 10 | 11 → 6 | 0.020 → 0.043 | 0.008 → 0.012 | 0.151 → 0.183 |
| 联合检查 5 子单，50 后继 | 64 → 10 | 11 → 6 | 0.094 → 0.044 | 0.010 → 0.012 | 0.228 → 0.184 |

各组重试和异常恢复均为 0 次，实际请求数等于逻辑请求数。CI 已完成，未执行部署，未注入故障。CI 等待、重试退避、部署和异常恢复用时各为 0 秒。这些正常样本不覆盖异常耗时。分页请求按 `stats.pages` 计，包含第一页。

- **批量交付**沿用 reg 十子单预算夹具，另有一张保持开放的父单。首张子单依赖倒数第二张。每单依次发布评论、更新清单、关闭，逐次回读，共 15 或 30 写和同等次数回读。初始化、预览、执行（含最终复核）在五单时分别为 7/5/49 次，十单时为 7/5/84 次。模拟本地缺少工作流时改从远端读取，分别为 8/6/51 和 8/6/86 次。两版均满足十子单 100 次预算及五单 90 秒、十单 180 秒的模拟耗时目标，远端十单已用满预算。
- **历史联合检查**走 `--phase after --json`，复核父单和全部子单。原合并提交第二轮成功，分支顶端固定为其后代。0 后继时顶端没有运行，50 后继时最后一个运行来自顶端。基线逐条比较后继，顶端已核对，故另增 49 次。开发版只比较顶端，按原提交复查最新轮次，并一次读取全部工单评论，均达到 10 次请求和 15 秒目标。显式 `--history` 仍展开候选，另由专项测试验证。
- **计时边界**沿用 [请求统计与恢复](issue-check.md#请求统计与恢复) 的分段计时。网络列计模拟 gh 请求区间，本地列计命令内其余处理，墙钟另含进程启动、退出等开销。联合检查的静态 REST 响应走快速路径，GraphQL 由 Python 进程生成，零后继时开发版墙钟反而稍长。耗时目标仅用于对照，不能用作跨环境硬超时。

## 真实交付

本轮没有可比的真实前后测量。未为测量创建工单、触发真实 CI 或部署。模拟数据不能用于推算真实节省时间。

## 复跑

在仓库根目录运行以下专项，检查原有预算、显式历史诊断、评论范围与分页重试。

```bash
(
  unset RELAYGAUGE_LIVE_PRICE_TEST
  cd scripts || exit 1
  python3 -B -m unittest \
    test_delivery_batch.BatchCLITests.test_ten_issues_request_budget \
    test_delivery_batch.BatchCLITests.test_ten_issues_request_budget_without_local_workflow \
    test_delivery_check.DeliveryTests.test_joint_history_is_explicit_and_normal_reads_are_constant \
    test_delivery_check.DeliveryTests.test_joint_comment_window_checks_the_same_issues_and_rejects_drift \
    test_delivery_transport.TransportTests.test_retry_failed_page_only
)
```

下方离线脚本复用基线的测试方法和当前版的模拟 gh，补齐同一份评论原文、可见链接与 GraphQL 数据。批量场景沿用临时 Git 仓库、模拟扫描器和并发记录。联合场景沿用只读工作流夹具。每次命令的 gh 搜索路径只包含模拟程序。需要本地已有基线提交。运行时保持待测脚本不变。

```bash
python3 -IB - <<'PY'
from pathlib import Path
doc = Path("docs/delivery-benchmark.md").read_text()
exec(doc.split("```python\n", 1)[1].split("\n```", 1)[0])
PY
```

<details>
<summary>完整离线测量脚本</summary>

```python
import base64
import json
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time

os.umask(0o077)
work = tempfile.TemporaryDirectory()
root = Path(work.name)
base = root / "base"
base.mkdir()
archive = subprocess.check_output(["git", "archive", "f75d109", "scripts"])
subprocess.run(["tar", "-x", "-C", base], input=archive, check=True)
shutil.copy("scripts/gh_fixture.py", root)
os.environ.clear()
os.environ.update(PATH=os.defpath, HOME=str(root), TMPDIR=str(root),
                  GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
tempfile.tempdir = str(root)
sys.path[:0] = [str(root), str(base / "scripts")]
import gh_fixture
from test_delivery_batch import BatchCLITests, TEN_CHILDREN, STEPS, CHILD, PARENT, BLOCKERS, SUB, COMMENTS
from test_delivery_check import DeliveryTests, ROOT, JOBS, EXACT, SINCE_MERGE, MERGE, issue, comment, runs


def stage(case):
    folder = case.root / "scripts"
    folder.mkdir(exist_ok=True)
    for path in (source / "scripts").glob("*.py"):
        if not path.name.startswith("test_") and path.name != "gh_fixture.py":
            shutil.copy(path, folder)
    return folder


def measure(case, size, variant):
    try:
        case.setUp()
        folder = stage(case)
        if isinstance(case, BatchCLITests):
            return batch(case, size, variant)
        return joint(case, folder, size, variant)
    finally:
        case.doCleanups()


def batch(case, size, remote):
    if remote:
        (case.root / "git").unlink()
        key = ROOT + "/contents/.github/workflows/ci.yml?ref=" + MERGE
        case.data[key] = dict(type="file", path=".github/workflows/ci.yml", encoding="base64",
                              content=base64.b64encode(case.workflow.read_bytes()).decode())
    children = TEN_CHILDREN[:size]
    case.group(children)
    case.data[CHILD]["issue_dependencies_summary"] = {"total_blocked_by": 1}
    case.data[CHILD + BLOCKERS] = [[case.data[f"{ROOT}/issues/{children[-2]}"]]]
    case.observe_concurrency()
    start = time.monotonic()
    init = case.init(timeout=None)
    assert not case.writes()
    requests = case.preview(timeout=None)
    # 保留文本预览的审批摘要，从同一命令的统计提取计时。
    match = re.search(r"分页 (\d+)），实际 (\d+)，重试 (\d+)；网络 ([\d.]+)s，等待 ([\d.]+)s，本地 ([\d.]+)s", case.stderr)
    pages, actual, retries, network, wait, local = match.groups()
    assert requests == int(actual)
    preview = dict(logical=requests, actual=requests, retries=int(retries), pages=int(pages),
                   network_seconds=float(network), wait_seconds=float(wait), local_seconds=float(local))
    apply = case.apply(timeout=None)
    wall = time.monotonic() - start
    phases = apply["phases"]
    order = case.writes()
    log = case.requests()
    closed = [int(line.split()[1]) for line in order if line.startswith("close ")]
    assert sorted(closed) == list(children) and closed.index(children[-2]) < closed.index(322)
    assert order == [f"{step} {n}" for n in closed for step in STEPS]
    assert case.report["confirmed"] == 3 * size and case.report["waiting_parent"] == 320
    assert case.report["before_parent"] is None and not case.report["recovered"] and not case.report["resumed"]
    assert phases["readback"]["graphql"] >= 3 * size and phases["final"]["graphql_objects"] >= size
    assert log.count("POST graphql") == apply["graphql"]
    assert apply["graphql_objects"] == (size + 3) * apply["graphql"]
    assert "GET " + ROOT + "/branches/reg" not in log
    for index, request in enumerate(log):
        if request in ("POST comment", "PATCH checklist", "PATCH close"):
            assert log[index + 1] == "POST graphql"
    for endpoint in (EXACT, JOBS):
        assert "GET " + endpoint in log[-phases["final"]["actual"]:]
    if remote:
        assert "GET " + key in log
    total = init["logical"] + requests + apply["logical"]
    case.check_concurrency(total)
    assert total <= 100
    return [init, preview, apply], wall


def joint(case, folder, size, later):
    children = TEN_CHILDREN[:size]
    case.parent["sub_issues_summary"]["total"] = size
    case.data[PARENT + SUB] = [[issue(n) for n in children]]
    case.pr["body_html"] = "<p>" + " · ".join(f"Refs #{n}" for n in (320, *children)) + "</p>"
    case.data["user"] = dict(login="reviewer")
    for n in (320, *children):
        key = f"{ROOT}/issues/{n}"
        if n != 320:
            case.data[key] = dict(issue(n), sub_issues_summary=dict(total=0))
        note = comment(n)
        link = f"https://github.com/example/project/commit/{MERGE}"
        note.update(body=f"改动：实现工单清单核对。\n合并提交 {link}\n验证：隔离回归测试通过。",
                    body_html=note["body_html"].replace(">链接</a>", f">{link}</a>"),
                    user=case.data["user"], updated_at="time")
        case.data[key + COMMENTS] = [[note]]
        case.data[key + BLOCKERS] = [[]]
        case.data[key].update(assignees=[case.data["user"]], body="- [x] 验收",
                              issue_dependencies_summary=dict(total_blocked_by=0))
    tip = "f" * 40
    case.data[ROOT + "/branches/reg"]["commit"]["sha"] = tip
    shas = [f"{i:040x}" for i in range(1, 50)] + [tip]
    for sha in shas:
        case.data[f"{ROOT}/compare/{MERGE}...{sha}?per_page=1"] = dict(
            status="ahead", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
    candidates = [dict(case.run_info, id=82 + i, head_sha=sha) for i, sha in enumerate(shas[:later])]
    case.data[SINCE_MERGE] = runs(*reversed(candidates), case.run_info)
    env = case.prepare_gh(case.data)
    start = time.monotonic()
    case.run_check(0, env, folder / "delivery_check.py", "320", "325", "--phase", "after", "--json", timeout=None)
    wall = time.monotonic() - start
    log = case.requests()
    report = json.loads(case.stdout)
    stats = report["stats"]
    assert report["decision"] == "accepted_closed" and not (case.root / "write-order").read_text()
    assert stats["actual"] == len(log) and "GET " + EXACT in log and "GET " + JOBS in log
    assert f"GET {ROOT}/compare/{MERGE}...{tip}?per_page=1" in log
    if source == base:
        assert sum("/comments?" in call for call in log) == size + 1 and "GET " + SINCE_MERGE in log
    else:
        assert log.count("POST graphql") == 1 and stats["graphql_objects"] == size + 1
        assert log.count("GET " + EXACT) == 2 and "GET " + SINCE_MERGE not in log
        assert stats["logical"] <= 10
    return [stats], wall


fields = ("logical", "actual", "pages", "retries", "network_seconds", "local_seconds", "wait_seconds")
for source in (Path.cwd(), base):
    rows = {}
    for _ in range(3):
        for test, sizes, variants in ((BatchCLITests, (5, 10), ("local", "remote")),
                                      (DeliveryTests, (1, 5), (0, 50))):
            for size in sizes:
                for variant in variants:
                    option = variant == "remote" if test is BatchCLITests else variant
                    stages, wall = measure(test(), size, option)
                    totals = [sum(stage[key] for stage in stages) for key in fields]
                    assert totals[0] == totals[1] and totals[3] == totals[-1] == 0
                    rows.setdefault((test.__name__, size, variant), []).append([*totals, wall])
    print("基线" if source == base else "开发版", *fields, "wall_seconds")
    for name, samples in rows.items():
        assert len({tuple(row[:4]) for row in samples}) == 1
        print(*name, *(round(statistics.median(col), 3) for col in zip(*samples)))
work.cleanup()
```

</details>
