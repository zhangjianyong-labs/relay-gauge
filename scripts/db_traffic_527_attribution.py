"""Read-only, fail-closed verification of #527 database-identity attribution."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, allow_nan=False).encode()).hexdigest()


def fail(condition, message):
    if not condition:
        raise ValueError(message)


def raw_row(row):
    keys = ("Pool", "Business", "Kind", "Stage", "Detail", "SQL", "Sent", "Received")
    return {key: row[key] for key in keys}


def identity_function(source):
    match = re.search(r"func\s*\([^)]*\)\s+checkConnection\([^)]*\)[^{]*\{", source)
    fail(match is not None, "冻结源码中缺少 checkConnection")
    start = match.end()
    # The function body in the frozen source has no nested function declarations.
    end = re.search(r"\nfunc\s", source[start:])
    return source[start:start + end.start()] if end else source[start:]


def verify_attribution(formal_reports, diagnostic_reports, sidecar, frozen_source):
    """Verify exact bindings without changing or recomputing the raw comparator verdict."""
    fail(len(formal_reports) == 18, "需要 18 份正式窗口原件")
    fail(sidecar.get("schema") == "527-identity-attribution-v1", "sidecar schema 不受支持")
    source = sidecar.get("source", {})
    fail(hashlib.sha256(frozen_source.encode()).hexdigest() == source.get("sha256"), "冻结源码摘要不符")
    fail(source.get("path") == "internal/relaygauge/db_identity.go", "冻结源码路径不符")
    statement = sidecar.get("sql")
    function = identity_function(frozen_source)
    fail(isinstance(statement, str) and statement in function, "checkConnection 未执行 sidecar 指定 SQL")

    formal_by_run = {}
    expected = {}
    arms = {"A": 0, "B": 0}
    for report in formal_reports:
        fail(report.get("contract") == "527-v1" and report.get("formal") is True and report.get("status") == "pass",
             "正式原件身份或状态不符")
        run_id, checksum = report.get("run_id"), report.get("checksum")
        fail(isinstance(run_id, str) and re.fullmatch(r"[0-9a-f]{32}", run_id), "正式原件 run_id 非法")
        fail(isinstance(checksum, str) and re.fullmatch(r"[0-9a-f]{64}", checksum), "正式原件 checksum 非法")
        fail(checksum == digest({key: value for key, value in report.items() if key != "checksum"}),
             "正式原件 checksum 校验失败")
        fail(run_id not in formal_by_run, "正式原件 run_id 重复")
        formal_by_run[run_id] = report
        fail(report.get("arm") in arms, "正式原件 arm 非法")
        arms[report["arm"]] += 1
        if report.get("arm") == "A":
            fail(report.get("base") == source.get("commit"), "sidecar 源码提交与正式 A 冻结版本不符")
        if report.get("arm") == "A":
            for node_index, node in enumerate(report.get("window", {}).get("Nodes", [])):
                for row in node.get("Rows") or []:
                    # Only A-arm identity rows are eligible. B-arm unattributed rows
                    # remain unclaimed and can never be attributed by this sidecar.
                    if row.get("Stage") == "unattributed":
                        key = (run_id, node_index, digest(raw_row(row)))
                        fail(key not in expected, "正式 A 原件含重复未归因行")
                        expected[key] = (report, row)
    fail(arms == {"A": 9, "B": 9}, "正式原件需包含 9 个 A 窗口和 9 个 B 窗口")

    diagnostics = {}
    for report in diagnostic_reports:
        fail(report.get("contract") == "diagnostic-only" and report.get("formal") is False
             and report.get("status") == "pass", "诊断报告不得冒充正式报告")
        actual = digest({key: value for key, value in report.items() if key != "checksum"})
        fail(report.get("checksum") == actual, "诊断报告 checksum 不符")
        key = (report.get("run_id"), report.get("checksum"))
        fail(key not in diagnostics, "诊断报告重复")
        diagnostics[key] = report
    declared_diags = {(item.get("run_id"), item.get("checksum")) for item in sidecar.get("diagnostics", [])}
    fail(declared_diags == set(diagnostics), "sidecar 与输入诊断报告集合不一致")

    seen = set()
    for mapping in sidecar.get("mappings", []):
        run_id = mapping.get("run_id")
        fail(run_id in formal_by_run, "sidecar 引用了未知正式 run_id")
        report = formal_by_run[run_id]
        fail(mapping.get("checksum") == report["checksum"]
             and mapping.get("scenario") == report.get("scenario")
             and mapping.get("arm") == report.get("arm") == "A", "sidecar 正式原件绑定不符")
        node_index = mapping.get("node_index")
        fail(type(node_index) is int and 0 <= node_index < len(report["window"]["Nodes"]), "sidecar 节点编号非法")
        mapped_row = raw_row(mapping.get("row", {}))
        match_key = (run_id, node_index, digest(mapped_row))
        fail(match_key in expected and match_key not in seen, "sidecar 行未精确匹配或重复")
        fail(raw_row(expected[match_key][1]) == mapped_row, "sidecar 原始行字段不一致")
        diag_key = (mapping.get("diagnostic_run_id"), mapping.get("diagnostic_checksum"))
        fail(diag_key in diagnostics, "sidecar 诊断证据缺失或摘要错配")
        diagnostic = diagnostics[diag_key]
        fail(node_index < len(diagnostic.get("window", {}).get("Nodes", [])), "诊断节点编号缺失")
        diagnostic_node = diagnostic["window"]["Nodes"][node_index]
        diagnostic_rows = [r for r in diagnostic_node.get("Rows") or []
                           if r.get("Detail") == "databaseIdentity"]
        fail(bool(diagnostic_rows), "诊断报告没有身份 SQL 标记")
        multiplier = mapping.get("diagnostic_multiplier", 1)
        fail(type(multiplier) is int and multiplier >= 1, "诊断倍率非法")
        signatures = {(r.get("Pool"), r.get("Kind"), r.get("SQL"), r.get("Sent"), r.get("Received"))
                      for r in diagnostic_rows}
        signature = (mapped_row["Pool"], mapped_row["Kind"], mapped_row["SQL"] // multiplier,
                     mapped_row["Sent"] // multiplier, mapped_row["Received"] // multiplier)
        fail(mapped_row["SQL"] % multiplier == mapped_row["Sent"] % multiplier == mapped_row["Received"] % multiplier == 0
             and signature in signatures, "正式行与诊断 SQL 指纹不符")
        if multiplier != 1:
            fail(report["scenario"] == "idle" and diagnostic["scenario"] == "relay" and multiplier == 6,
                 "仅允许显式标注的 idle/relay 六倍旁证")
        fail(mapping.get("equivalent_idle_claim") is False, "idle 归因不得声明等价达标")
        seen.add(match_key)
    fail(seen == set(expected), "未归因行存在遗漏或 sidecar 多余映射")
    return {"mapped_rows": len(seen), "formal_reports": len(formal_reports), "diagnostic_reports": len(diagnostics),
            "raw_verdict_overridden": False, "idle_equivalent_target_pass": False,
            "note": "归因成本仍计入原 T；raw comparator verdict 保持不变。"}


def load(path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def git_source(repo, commit, path):
    return subprocess.run(["git", "-C", str(repo), "show", f"{commit}:{path}"], check=True,
                          capture_output=True, text=True, encoding="utf-8").stdout


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("formal", nargs=18, help="18 个正式报告，按采集顺序")
    parser.add_argument("--sidecar", required=True)
    parser.add_argument("--diagnostic", action="append", required=True)
    parser.add_argument("--repo", default=".", help="包含冻结 A 提交的本地 Git 仓库")
    args = parser.parse_args(argv)
    try:
        sidecar = load(args.sidecar)
        source = git_source(args.repo, sidecar["source"]["commit"], sidecar["source"]["path"])
        result = verify_attribution([load(p) for p in args.formal], [load(p) for p in args.diagnostic], sidecar, source)
    except Exception:
        sys.exit("归因旁证不可判定：输入、checksum 或冻结源码核验失败")
    print(json.dumps(result, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
