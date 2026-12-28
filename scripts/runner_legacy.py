"""仅供只读核验 v1 报告。冻结旧选测与理由，禁止从候选提交加载或执行脚本。"""

from pathlib import Path
import re

import runner_docs
from runner_evidence import git
from test_manifest import FULL_RUNNER_PATHS, NON_DELIVERY_SCRIPTS, PYTHON_SUITES, TEST_DOMAINS, classify_go_path

FILTERS = {domain["name"]: domain["regex"] for domain in TEST_DOMAINS if domain.get("regex")}


def selected_files(paths, source, base):
    whole_package = False
    python_tests = set()
    selection = {
        "paths": paths, "node": False, "go": False, "needs_mysql": False,
        "go_packages": set(), "go_regex": [], "go_test_files": set(),
        "node_files": set(), "node_all": False, "reasons": [], "full": False,
        "tooling": False, "accept": False,
    }

    def reason(message):
        if message not in selection["reasons"]:
            selection["reasons"].append(message)

    for raw_path in paths:
        path = raw_path.replace("\\", "/")
        suites = {suite for suite, inputs in PYTHON_SUITES.items() if path == suite or path in inputs}
        if path in FULL_RUNNER_PATHS or path == ".github/workflows/ci.yml":
            reason(f"{path} 编排或 CI 改动 → 全部 Python 专项")
            python_tests.update(PYTHON_SUITES)
        elif suites:
            for suite in sorted(suites):
                reason(f"{path} → Python 专项 {suite}")
            python_tests.update(suites)
        elif path.startswith(("scripts/", ".githooks/")) and path not in NON_DELIVERY_SCRIPTS:
            reason(f"{path} 未归类 → 全部 Python 专项")
            python_tests.update(PYTHON_SUITES)
        if path == "requirements.txt":
            selection["accept"] = True
            reason("requirements.txt → 浏览器验收依赖")
        if path.startswith(("web/", "browser-extension/", "scripts/accept-", "scripts/seed-codex-overview-",
                            "cmd/", "internal/testupstream/", "internal/routeprobe/", "testdata/test-upstream")) or (
                path.startswith("internal/relaygauge/") and re.search(
                    r"(http|browser|site_egress|station_egress|overview|route_fixture|local_workspace|app_startup|workspace_auth|codex_routes)", path)):
            selection["accept"] = True
        if path.startswith(("web/", "browser-extension/")):
            selection["node"] = True
            target = path if path.endswith(".test.cjs") else str(Path(path).with_suffix(".test.cjs"))
            if target in source:
                selection["node_files"].add(target)
                reason(f"{path} → 同名 Node 测试 {target}")
            else:
                selection["node_all"] = True
                reason(f"{path} 无唯一同名 Node 测试 → 全部前端和扩展 Node 测试")
            continue
        if path in {"go.mod", "go.sum"} or path.startswith(("cmd/", "internal/")) and path.endswith(".go"):
            selection["go"] = True
        if path in FULL_RUNNER_PATHS:
            selection["full"] = True
            selection["go"] = True
            selection["tooling"] = True
            reason("测试编排器改动 → 编排器自测和完整回归")
        elif path.startswith("scripts/"):
            selection["tooling"] = True
            reason("辅助脚本改动 → 编排器自测与改动脚本语法检查")
        if path.startswith("deploy/"):
            selection["deploy_local"] = "deploy/test-deploy-local.sh"
            reason("部署文件改动 → 本机模拟部署与回滚回归")
            if "ranking" in path or path.endswith(".sql"):
                selection["go"] = True
                selection["needs_mysql"] = True
                selection["go_packages"].add("./internal/relaygauge")
                selection["go_regex"].append(FILTERS["billing"])
                reason("数据库/排名部署脚本改动 → billing 专项")
            continue
        if path in {"go.mod", "go.sum"} or path.startswith("cmd/") and path.endswith(".go"):
            selection["full"] = True
            selection["needs_mysql"] = True
            selection["go_packages"] = {"./..."}
            selection["go_regex"] = []
            reason("Go 入口或依赖改动 → 全部 Go 回归")
            continue
        if path.startswith("internal/relaygauge/") and path.endswith(".go"):
            selection["go"] = True
            selection["go_packages"].add("./internal/relaygauge")
            domain = classify_go_path(path)
            if domain and domain["name"] == "relaygauge_core":
                whole_package = True
                selection["accept"] = True
                selection["needs_mysql"] = True
                selection["go_regex"] = []
                reason(f"{path} 属于 relaygauge_core 公共入口 → relaygauge 全包测试")
            else:
                test_file = path if path.endswith("_test.go") else path[:-3] + "_test.go"
                tests = source.read(test_file) if test_file in source else ""
                names = sorted(set(re.findall(r"^func (Test[A-Z][A-Za-z0-9_]*)\s*\(", tests, re.MULTILINE)))
                if names:
                    selection["go_test_files"].add(test_file)
                    selection["go_regex"].append("^(" + "|".join(re.escape(name) for name in names) + ")$")
                    # Unknown relaygauge domains may still use database fixtures.
                    selection["needs_mysql"] = True if domain is None else bool(domain.get("mysql"))
                    reason(f"{path} → 同名 Go 测试 {test_file}（{len(names)} 个顶层用例）")
                elif domain and domain.get("regex"):
                    selection["needs_mysql"] = bool(domain.get("mysql"))
                    selection["go_regex"].append(domain["regex"])
                    reason(f"{path} 无同名测试文件 → {domain['name']} 测试域专项")
                else:
                    # Unknown changes can affect database-backed behavior; fail safe.
                    whole_package = True
                    selection["needs_mysql"] = True
                    selection["go_regex"] = []
                    reason(f"{path} 无法细分 → 带临时 MySQL 的 relaygauge 全包测试")
            continue
        embedded_catalog = path in {"internal/responses/catalog/models.json", "internal/responses/catalog/astra.json"}
        domain = classify_go_path(path) if path.endswith(".go") or embedded_catalog else None
        if domain and domain["kind"] == "go_package":
            selection["go"] = True
            selection["needs_mysql"] |= bool(domain.get("mysql"))
            selection["go_packages"].update(domain["packages"])
            reason(f"{path} 属于 {domain['name']} 测试域 → {domain['name']} 包测试")
            continue
        if path.startswith("internal/") and path.endswith(".go"):
            package = "./" + "/".join(Path(path).parts[:2])
            selection["go"] = True
            selection["go_packages"].add(package)
            reason(f"{path} → {package} 测试")

    if selection["full"]:
        selection["node"] = True
        selection["node_all"] = True
        selection["node_files"].clear()
        selection["go_test_files"].clear()
        selection["accept"] = True
        reason("完整回归范围 → 全部 Go 与 Node 测试")
    if selection["accept"]:
        reason("涉及工作台或验收流程 → 本地浏览器、扩展及路线验收")
        selection["needs_mysql"] = True
        selection["go"] = True
        selection["go_packages"].add("./internal/relaygauge")
        selection["go_regex"].append("^TestLocalWorkspaceMySQL$")
    if selection["go"] and not selection["go_packages"]:
        selection["go_packages"].add("./internal/relaygauge")
    if any(package != "./internal/relaygauge" for package in selection["go_packages"]):
        selection["go_regex"] = []
        reason("包含独立 Go 包改动 → 该包运行全部测试")
    if selection["go_regex"] and not selection["full"] and not whole_package:
        selection["go_regex"] = ["|".join(sorted(set(selection["go_regex"])))]
    else:
        selection["go_regex"] = []
    if selection["full"]:
        selection["go_packages"] = {"./..."}
        selection["needs_mysql"] = True
    if whole_package:
        selection["go_test_files"].clear()
    selection["python_tests"] = sorted(python_tests)
    if runner_docs.eligible(git, paths, base, source.commit):
        selection["documentation_only"] = True
        selection["reasons"].append("仅普通文档 → documentation_only，不运行编排器自测和业务回归")
    return {key: sorted(value) if isinstance(value, set) else value for key, value in selection.items()}
