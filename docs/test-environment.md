# 本机隔离测试环境

## 当前结论

2026-12-23 确认：所有分支（含 `main`）统一在本机用当前工作区、临时工作台和[私有临时 MySQL](mysql-test-environment.md)验收。无需部署、SSH 隧道或常驻测试账号。工单里遗留的 ECS2/服务器验收字样不构成部署要求；只有验收目标本身要求核实真实服务器入口或配置时，才另行安排获准的服务器操作。禁止把测试指向日常工作台、共享实例或生产库。此前远端验收的[实测报告](browser-extension-import-acceptance-report.md)仅作历史证据。

本机按冻结候选与比较基线验证。独立任务合入 `main` 与组合回归合入 `reg` 的适用条件，见[任务直接发布](issue-check.md#任务直接发布)。

## 开发环境资源治理

常规测试自动登记并回收本轮临时资源，无需逐轮手动盘点。需要只读排查时按[本机资源与安全回收](resource-management.md)运行 `./scripts/test.sh resources preview`。新任务通过[任务入口](resource-management.md#任务工作树自动收尾)建树并在关单后收尾，历史缓存与非托管工作树必须单独预览和核实移交条件，不按名称、年龄、进程号或工单状态推断闲置。未交付成果、指定保留内容、验收报告、用户数据、备份和分支不自动删除。

本机实跑复用兼容工具，按轮隔离临时数据和证据。已有重型协调仍生效。容量紧张时先复核并回收合格遗留，再下调新增并发、延后复核，仍不足则暂停；不终止已有任务或缩减覆盖。

[资源治理规格 #628](https://github.com/zhangjianyong-labs/relay-gauge/issues/628) 分两步验收历史资源回收。先在隔离环境验证并发、中断、容量不足和误删防护，再对[历史资源与工作树](resource-management.md#显式范围历史资源与工作树)只读盘点、预览并逐项核实。仅回收已获授权且满足条件的对象，未能确认时保留。回收后复核保留内容和实际释放量，不设固定释放容量目标。

## 选择命令

在仓库根目录以普通用户运行。依赖、专项测试与报告选项见 [MySQL 集成测试](mysql-test-environment.md#本机自动化回归)，选测规则与 CI 见[测试框架](test-framework.md)。

| 目的 | 命令 | 浏览器范围 |
| --- | --- | --- |
| 开发和整合 | `./scripts/test.sh affected` | 按改动合并定向检查，浏览器按场景选测。`deploy/` 改动运行一次模拟部署回归 |
| 查看选测范围 | `./scripts/test.sh affected --dry-run` | 只看选择结果和原因，不启动服务或浏览器 |
| 仅检查本轮依赖 | `./scripts/test.sh affected --preflight` | 命中浏览器时启动 Chromium 空白页后关闭；不运行测试或启动数据库 |
| [真实 CLI 窄测](codex-cli.md#开发复验) | `./scripts/test.sh cli-smoke` | 指定 `RELAYGAUGE_TEST_CODEX`，只用本机模拟上游，不启动数据库或浏览器 |
| 复现 CI 的全部 Python 交付保障专项 | `./scripts/test.sh delivery` | 不启动数据库或浏览器，不执行 CI 的提交范围扫描 |
| [数据库流量](db-traffic.md) | `./scripts/test.sh db-traffic --smoke` | 工作区短窗只检查流程；另见[失败诊断与低资源复现](db-traffic.md#失败诊断与低资源复现)。去掉 `--smoke` 从冻结提交回放，支持[断点恢复与报告核验](db-traffic.md#中断恢复与核验)；正式总体验收须加 `--formal` 并从头执行 |
| [页面专项](db-traffic.md#页面专项) | `./scripts/test.sh db-traffic --views --smoke --report "$OUT/views-smoke.json"` | 单独配对四个页面场景，按 `--views` 核验，不计入整体加权。`OUT` 指向仓库外私有目录 |
| [单次读取矩阵](db-traffic-reads.md) | `./scripts/test.sh db-traffic --reads --smoke --report "$OUT/reads-smoke.json"` | 当前构建，按 `--reads` 核验，不接受基线或断点。使用新报告名，不替代正式验收 |
| [连接策略对照](db-traffic-pools.md) | `./scripts/test.sh db-traffic --pools --smoke --report "$OUT/pools-smoke.json"` | 当前构建，按 `--pools` 核验；证据完整不等于放行新策略 |
| [单用例隔离诊断](mysql-test-environment.md#单用例隔离诊断) | `./scripts/test.sh mysql-repeat TestDBTrafficMySQL --count 5` | 单包精确名称，默认首次失败即停，`--statistics` 仅在普通失败且隔离完好时继续；不接受 `--formal` |
| 快速反馈 | `./scripts/test.sh quick` | Node 和无需测试库的 Go 用例，不启动浏览器 |
| 复现完整回归或按要求执行 | `./scripts/test.sh full` | Node 和 Go，含 MySQL 集成测试；`full` 不含浏览器验收 |
| 磁盘持久化专项 | `./scripts/test.sh disk` | 与 `full` 相同的 Node/Go 集合，强制私有磁盘临时 MySQL；仅在需要验证落盘语义或介质对照时运行 |
| 并发竞态专项 | `./scripts/test.sh race` | `internal/relaygauge` 整包启用 Go Race Detector，并使用私有临时 MySQL；不替代全仓回归 |
| [浏览器单场景](#浏览器自动验收) | `./scripts/test.sh accept --scenario review` | 仅运行评审与确认弹窗场景，不代表完整验收 |
| 单独运行浏览器验收 | `./scripts/test.sh accept` | 自动运行整套本机浏览器场景，结束后清理。双窗口 SSE 默认核对一轮开始、进度和结束事件及节点切换。只有显式设置 `RELAYGAUGE_TEST_SSE_TIMINGS=1` 时才追加延迟采样和判断，共 20 轮 |
| 手动检查或调试 | `./scripts/test.sh serve` | 保持临时工作台运行，手动打开页面，不算自动验收通过 |

开发中先验证具体行为。检查 `affected --dry-run` 的选测理由及缺口，按[推荐执行分工](test-framework.md#推荐执行分工)补测或复用已有结果。推送到 `reg` 后由 [CI](test-framework.md#持续集成) 异步运行完整回归和按风险启用的竞态专项。失败时先定位任务和用例，做最小复现。合入 `main` 前须包含最新基线并通过当前提交的必需检查。

`disk` 和 `race` 是按风险选择的补充入口，不是每次合并前都要附加的重复步骤；各入口覆盖、重叠与不能删减的边界见[测试矩阵审计](test-framework.md#测试矩阵与覆盖审计)。需要在本机同时验证全仓回归和浏览器时，分别运行 `full` 与 `accept`。GitHub Actions 的 `browser_accept` job 使用同样的 `accept` 入口，并单独创建 Python Playwright、Chromium 和 MySQL 环境。若 `affected` 已跑完整套浏览器验收，无需为同一工作区重复运行 `accept`。

## 重型回归协调

2026-12-28 已确认[明确跨工作树并行验证时哪些资源需要排队](https://github.com/zhangjianyong66/relay-gauge/issues/481#issuecomment-8139835695)。轻量验证不设统一队列或固定全局上限。局部查询可各用私有临时 MySQL 并行，容量不足时只降低受影响任务的并发度或延后执行。性能基准独占影响测量的资源。工作台、浏览器配置和数据隔离且容量允许时，单场景可与另一场景或完整验收并行。Chromium 预检按系统和可见的 cgroup v2 估算可用内存，低于 1 GiB 时请延后该任务或降低并发度。预检不预留资源。

同一本机 Git 公共目录下的关联工作树（含嵌套工作树）共用两项协调规则。独立克隆、未接入协调的旧版入口和框架外负载仍须另行安排。

- **重型回归串行**。`full`、`disk`、`race`、完整 `accept`、`db-traffic` 和选中全部浏览器场景的 `affected` 共用一个重型名额。其余任务不占这个名额。重型负载的 Go `--parallel` 仍是上限，本机容量准入会在余量不足时逐档降低并记录实际值。
- **性能实验独占**。排名测试仅在实际选中对应 Go 用例且 `RELAYGAUGE_RANKING_ROWS` 为 1000 至 1000000 或 `RELAYGAUGE_RANKING_WRITES=1` 时生效。`db-traffic`（含短窗、读写专项及独立线路采样）和 `RELAYGAUGE_TEST_SSE_TIMINGS=1` 且选中 `service-nodes` 的 `accept` 也属实验。实验与其他实验、普通 Go 编译和测试、`delivery`、编排器自测、并行 Python 专项、全量 Node、模拟部署、浏览器执行、`mysql-repeat`、`cli-smoke` 和 `serve` 互斥，覆盖预检至清理。`serve` 调试期间持续占用，实验前请先正常退出。上述普通负载彼此仍可并行，另受重型名额和容量限制。文档、静态检查、窄 Node 和串行轻量 Python 专项可与实验并行。
- 本机冲突默认累计等 1800 秒。`--wait-seconds 120` 改为等 120 秒，接受 0 至 86400 的整数，0 表示冲突立即非零退出。取得名额后重新核对提交、工作树和选测，再按本轮条件预检。超时、版本或范围变化时须重新发起。参与协调的运行要求有可核实的提交，开发模式仍可带改动。CI 不采用本机默认等待。预览、独立预检、只读核验和报告复用不排队。显式设置 `RELAYGAUGE_TEST_CODEX` 的 `full --preflight` 会编译 CLI 窄测，遇到实验冲突立即退出。
- 报告的 `coordination.heavy` 标记是否申请重型名额，`coordination.experiments` 列出实验，普通共享负载为空列表。`timing.wait_seconds` 与 `timing.execution_seconds` 分开统计，执行时间包含准备和清理，测量窗口以实验原始记录为准。实验的 `coordination.cpu_pressure_us` 取获准复核后至清理结束的机器级 CPU 等待累计微秒增量，无法读取时为 `null`。仅用作干扰线索，不能归因或自动放宽判定。保留失败和慢样本，重跑请另用新报告文件。
- 限时等待时，开始等待、观察到持有者运行编号变化，以及持续等待每满 30 秒，均在标准错误显示持有者信息、本轮已等待秒数和剩余等待预算。缺少持锁描述时提示暂无法核实，仍按锁状态互斥。切换持有者不会重置预算。名额不保证先到先得，剩余预算不是预计获锁时间。
- 仅在明确安排并发、隔离或清理验证时，给**每个参与的重型命令**加 `--parallel-verification --report <独立新文件>`。只允许这些验证彼此并行，仍与普通重型回归互斥；性能实验不能使用此选项，也不能将此选项与 `--formal`、预检或预览合用。不得为了少等而启用。
- 锁异常时先核实本地 Git 公共目录、权限和文件系统锁支持，不删除锁文件强行放行。正常、失败或可处理中断均先清理再释放。强杀后内核解锁，旧描述不会独占名额，但会持续提示复核。请按运行编号联系执行者，独立核对进程归属、临时实例和目录清理；无法确认时暂停验收。不得靠 PID、文件年龄或超时判死，也不自动终止别的任务或清理不明资源。确认遗留记录所属任务已退出且资源清理完成后，仅由负责人处理该轮对应的描述，勿动共享名额文件。

等待时限包含锁登记；登记完成时已超时也会释放名额并要求重新发起。编排器在持锁期间接管本轮失去父进程的后代（含独立会话）。遇到残留会停止并回收，清理无法确认时保留警告记录，即使尚未启动数据库也不例外。

主代理指定一名重型回归执行者，交代冻结提交、基线、覆盖目标和报告位置，不重复启动。执行者按入口实际契约核验，遇到指令冲突先报告差异，不为不适用的检查重跑已核实的阶段。实施代理执行单元测试、局部专项及复现，交回脱敏结果并清理自身临时资源。审查代理默认只读，按需做轻量验证，独立核对版本和证据，不自行启动重型回归或删除工作树。

主代理汇总证据，并核对工作树和临时环境的归属。虚拟环境由当前任务独占或使用明确维护的稳定隔离环境，不借用其他任务的临时目录。报告保存在待回收工作树之外。实施树由负责人确认成果已集成且无遗漏后回收；集成树保留至交付结束并确认无未保存成果。代理能力明确不可用时，配置未变化不重复尝试同一路径。

### 需求变化时调整任务

用户缩小范围、改变负载预期或取消某类验证时，主代理立即重新核对[验收范围](test-framework.md#业务回归与性能实验)。

1. 对照新要求检查计划、验收条件、已运行及排队的命令和子代理任务。区分仍需覆盖的风险与已失去用途的实验。调整本轮计划，只有获得回写授权才修改远端工单。
2. 先撤掉本轮已超出范围的排队任务和后续自动启动步骤，再通知执行者停止相应工作。核实归属后，使用原执行会话或测试入口支持的中断方式，等待进程退出、临时实例清理和名额释放。归属不明时按[重型回归协调](#重型回归协调)处理。保留仍适用的业务回归和必需 CI。
3. 沿用已有的等待进程和报告，按提交、基线和覆盖范围[核验证据](#正式验收与只读核验)。已中断的结果仅供诊断。交接时说明已停止、仍在运行、可复用及尚缺的验证，清理未确认时单独标明。

## 正式验收与只读核验

默认是开发模式，即使工作树干净也不会自动切换。可带改动调试，报告可选。`operation`、`conflict`、`dirty`、`unknown` 或 `revision_changed` 提示进行中的 Git 操作、冲突、改动、无法确认状态或提交漂移。开发报告、预览、独立预检、`serve` 和 `--smoke` 不能充当正式验收。

正式验收前自行确认干净提交和比较基线。功能 PR 面向 `reg` 交付时先做[集成基线检查](issue-check.md#集成基线检查)，真实 CLI 夹具或进程清理变化时先做[窄测](codex-cli.md#开发复验)。把 `OUT` 指向已存在的仓库外私有目录，每次使用新文件。示例假定 `BASE` 是明确的本地比较提交，`TARGET` 是要核验的提交。以下示例只核验选中的范围：

```bash
./scripts/test.sh affected --formal --base "$BASE" --report "$OUT/affected.json"
./scripts/test.sh verify-report --report "$OUT/affected.json" --commit "$TARGET" --mode affected --base "$BASE"
```

任务、集成及 `reg` 推送 CI 按固定角色生成[待汇总分片](test-framework.md#持续集成)。普通 Go 和 Node 由 quick 实跑，full 核对同轮 quick 的逐项 Node 引用。各 Go 角色按当前提交枚举归属和逐包核对编译结果。本机无需指定角色，`quick` 和 `full` 各自执行全部 Node 单元测试，开发态 `quick` 仍允许 Go 结果缓存。CI 分片不能用于 `verify-report`、`--historical` 或 `--reuse-report`。

本机正式报告统一用 `verify-report`，通过时会显示 MySQL 故障凭证是“已核验”还是“未选中”。需要数据库凭证时加 `--require-mysql`。局部 MySQL 专项不含全仓故障注入。`scripts/check_mysql_faults.py` 的独立入口仅接收 `full`，不要再对 `affected` 调用。

合并前按目标分支使用独立入口，沿用已冻结的 `BASE` 与 `TARGET`。本机报告只证明对应版本与选测范围。

- **任务 PR → main** 按[生成和复核任务 PR 正文](issue-check.md#生成和复核任务-pr-正文)运行 `check_task_pr.py`，核实 PR 候选、任务 CI 和来源门禁。入队后[跟踪队列和实际合并提交](issue-check.md#主线合并队列)。
- **功能 PR → reg** 按[集成基线检查](issue-check.md#集成基线检查)运行 `delivery_check.py --pre-merge`，核实开放 PR 和冻结基线的 CI。该选项仅用于此入口。[直接推送 reg](issue-check.md#直接推送-reg) 由钩子检查实际提交范围。

`--formal` 不扩大选测。`affected` 必须显式给出可以解析成提交且不同于本次 HEAD 的 `--base`；未命中实际检查时不可空跑通过。允许干净的 detached HEAD 和正常忽略的缓存、虚拟环境；暂存、跟踪文件变化、未跟踪文件、冲突、合并或变基中、无法可靠读取的版本都不放行，文档和项目知识也无例外。工具不会替你提交、暂存、隐藏或删除改动。发现漂移时停止启动后续测试，保留清理流程；核对残留和版本后重新发起。

`verify-report` 只读本地报告和 Git 对象，无需切到旧提交，不执行报告中的代码或启动回归。除 `--report`、`--commit` 外，按目标补充 `--mode`、`--base`、`--baseline`（流量对照）、`--parallel`、`--shuffle` / `--no-shuffle`、`--require-browser`、`--require-mysql`。未指定条件不代表已覆盖，尤其 `quick` 不能当作 `full`。退出码 `0` 表示报告完整且满足条件，`1` 表示明确不符合，`2` 表示参数、格式、必要字段或本地对象不足以可靠核实。详见[报告契约](test-framework.md#正式证据契约)。

### 复用或追溯报告

已复核无新增风险时，给正式 `affected` 指定原报告，替代本次重新执行。只读追溯旧报告用第二条命令，变量须对应原提交和基线。

```bash
./scripts/test.sh affected --formal --base "$BASE" --reuse-report "$OUT/affected.json" --no-new-risk
./scripts/test.sh verify-report --historical --mode affected --commit "$TARGET" --base "$BASE" --report "$OUT/v1.json"
```

复用时不加 `--report` 或 `--wait-seconds`，保持原并行度和洗牌选项。若原报告指定了非默认的 `--local-workers` 上限，复用时也须指定相同上限。入口核验当前策略下的完整正式证据，核对干净候选提交及文件树、基线、选测范围、配置、工具及相关环境。重新预检所需依赖，浏览器预检会打开空白页，不启动 MySQL 或重跑业务用例。有覆盖缺口、前轮清理未确认或条件不一致时拒绝复用，不覆盖原报告或自动重跑。历史核验只接受 v1 原件，按旧策略追溯，不能用于当前正式验收。

涉及 Go 测试时，若启用了 Go 工作区（包括自动发现的父目录 `go.work`），外部模块可能在候选树之外发生变化，入口拒绝复用。纯文档报告复用前会重新校验敏感信息扫描配置。扫描规则或复核项发生变化、缺失或失效时拒绝复用，报告只保存摘要。

### 纯文档验收

照常运行 `affected --dry-run --base "$BASE"`。只有完整差异符合[普通文档范围](test-framework.md#普通文档范围)时才显示 `documentation_only`，无需手选。使用干净的目标提交、已冻结的祖先基线和仓库外的新报告文件：

```bash
./scripts/test.sh affected --formal --base "$BASE" --report "$OUT/docs.json"
./scripts/test.sh verify-report --report "$OUT/docs.json" --commit "$TARGET" --mode affected --base "$BASE"
```

文档报告必须显式核对 `--base`，只证明这两个版本间的文档检查通过。不能满足业务回归、浏览器、MySQL 或 Go 并行度与洗牌条件。检查失败时按提示核对 `git diff --check`、文档格式、本地链接或[敏感信息扫描](deployment.md#敏感信息检查)，修复后重新冻结版本。

## 环境预检

各模式选定范围后、编排器自测前自动预检，不提供跳过参数。不确定环境是否齐备时，可给同一命令加 `--preflight`，例如 `./scripts/test.sh full --preflight` 或 `./scripts/test.sh affected --base HEAD --preflight`。这与 `affected --dry-run` 互斥：后者只做选测，不要求业务依赖就绪。除下述显式启用的 CLI 窄测外，预检不运行测试；不初始化数据库或启动工作台，不安装、下载或替换工具，不访问外部服务。预检成功不是验收，下一次执行仍重新探测。

- 先核对入口使用的 `python3`（Python 3.9+、标准库）和编排器自测用的 Git。纯文档路径和安全专项均需在 `PATH` 中提供 Gitleaks 8.30.1。纯文档无需业务工具；`quick` 只额外需要 Node 与 Go。
- Node 需要支持 `--test --test-reporter=tap` 和 `node:test`；Go 必须能在本地满足 `go.mod`，预检关闭工具链下载。`race` 和定向竞态选测另查 `go env CGO_ENABLED` 和 `go env CC` 指定的 C 编译器能否编译。跨版本 `db-traffic` 核对本地 `--baseline` 提交、指定包的窗口和三个校准测试声明及安全解包支持。
- 需要数据库时按 [MySQL 静态预检](mysql-test-environment.md#静态预检) 排查。常规回归仅 `full` 读取指定的 CLI 和历史程序配置；设置 `RELAYGAUGE_TEST_CODEX` 时，请指向已审核的原生二进制绝对路径。`full` 和 `full --preflight` 都检查版本（≥ 0.179.0），并在建库前自动运行一次[CLI 离线窄测](codex-cli.md#开发复验)。即使包装程序能返回版本，模拟请求失败、超时或退出后残留活进程仍会阻止后续回归。未指定不探测 CLI。
- 仅 `accept` 和选中浏览器的 `affected` 要求 Playwright；`full` 和 `serve` 不需要。模块可导入不代表通道可用：核对当前 Python 环境的固定版本、配套 Chromium 及系统库。预检以独立临时配置、无头 `channel="chromium"` 打开空白页，禁用外部解析，关闭后检查进程和目录清理，不探测默认 headless shell。

失败或超时会列出各项原因和修复指引，汇总能独立检查的问题后非零退出。按提示修复再执行原命令。用 `--report <新 JSON 文件>` 保存[逐项结果](test-framework.md#预检结果)，不要把预检报告当作测试通过凭证。

### 当前 Python 无法加载 Playwright

测试入口优先使用[受控依赖](resource-management.md#共享工具)，会过滤工作树外的临时虚拟环境。诊断会说明采用受控环境、当前工作树虚拟环境或系统 Python，并指出被过滤的外部环境类型，不输出私人路径。已配置受控环境时先核对版本；权限或路径核验错误会明确阻断，不会按“未配置”处理。受控解释器版本或配套 Chromium 不符时也会阻断，不静默切换。没有受控环境时，沿用本树已激活的隔离环境，或自动查找本树已有的兼容 `.venv`，最后使用系统 Python。

本机已有 uv、缓存的 `requirements.txt` 依赖和配套 Chromium 时，可在仓库根目录离线准备新环境。仅在 `.venv` 不存在时执行前两行，已有环境不要覆盖。

```bash
uv venv --offline .venv
uv pip install --offline --python .venv/bin/python -r requirements.txt
source .venv/bin/activate
./scripts/test.sh accept --scenario review --preflight
./scripts/test.sh accept --scenario review
```

Playwright 导入失败与 Chromium 缺失或启动失败会分别报告，并给出本机离线准备或检查配套浏览器的步骤。没有缓存或 Chromium 无法启动时，按[浏览器自动验收](#浏览器自动验收)核对依赖。只跑前端用例时，单独说明浏览器路径尚未验证。未选中浏览器验证时不增加 Playwright 或 Chromium 检查。

## Python 交付保障专项

`affected` 会按改动选测。先用 `--dry-run` 查看 `python_tests` 和命中原因；清单失效时按提示补齐[专项归属与依赖](test-framework.md#测试归属声明)。预览、单独运行工单或联合交付专项不需要 Gitleaks。改动工单读取逻辑或共享 `gh` 夹具时还会选中开工预检，它使用临时仓库验证钩子，属于安全专项。选中安全专项时，自动和独立预检都要求 `PATH` 中的 `gitleaks version` 返回 `8.30.1`。缺失或版本不符会停止，请按[敏感信息检查](deployment.md#敏感信息检查)核对工具；测试入口不下载、不安装，也不要求当前工作树已安装钩子。

给 `affected` 或 `delivery` 加 `--report <新 JSON 文件>`，从 `selection.python_tests` 查看计划，从 `stages` 按测试文件名查看 `status` 和 `duration_seconds`。专项加载时提前退出（即使退出码为 0）、无用例或有跳过也算失败。首个失败使入口非零退出；计划中没有对应阶段的专项尚未执行。

本机 `affected` 默认最多四个执行单元，按可用内存及处理器数量降低并发。使用 `--local-workers 1` 可串行复现。报告的 `local_worker_limit` 记录指定上限，`local_workers` 记录本机容量允许的并发上限。Linux 上定向编排器自测采用独立进程。并行时优先安排耗时较长的钩子、安全扫描、交付和预检专项。各批次逐项核对版本，按 `planned_stages` 顺序保留已启动专项的结果和失败诊断。按整轮实际经过时间对比执行耗时，重叠阶段不能直接相加。保留原有数据库、浏览器及性能实验约束。

`delivery` 最多并行运行 6 个独立专项；其报告阶段时间可以相互重叠，但必须完整位于编排器自测之后，后续阶段只能在全部专项完成后开始。收到中断时会终止并回收正在运行的专项进程组，再结束本轮清理。

## 浏览器自动验收

`affected` 在 `browser_scenarios` 列出选中场景。`accept --scenario NAME` 可指定其中一个场景，支持 `workspace`、`review`、`desktop`、`route`、`fingerprint`、`quality-override`、`service-nodes`。完整 `accept` 运行全部七个场景。三个组并行执行。前三项共用一个工作台，指纹检测单独运行，第三组依次运行路线、质量覆盖和服务节点，各自使用隔离库。并行前统一安装进程内的模拟传输，按预期目标分派指纹和质量覆盖请求，拒绝未知目标。所有组结束后按清单顺序输出验收标志。只验收评审与确认弹窗时可按下面的示例绑定单场景。核验时指定 `--require-browser` 或只指定 `--mode accept` 均要求整套通过。

```bash
./scripts/test.sh accept --scenario review --formal --report "$OUT/review.json"
./scripts/test.sh verify-report --mode accept --scenario review --commit "$TARGET" --report "$OUT/review.json"
```

准备 `requirements.txt` 中固定版本的 Python Playwright 和配套 Chromium（CI 先检查缓存能否启动真实 Chromium，缺失时使用 `python3 -m playwright install --with-deps --no-shell chromium`）。Ubuntu 26.04 需使用 Playwright 1.66 或更新版本；Playwright 1.65 起还需系统库 `libatomic1`。`accept` 使用隔离的浏览器配置、合成数据和模拟接口。Chromium 禁用外部域名解析，模拟官网页面和 API 由 Playwright 本地响应；若扩展新标签页在拦截器就绪前发起导航，只对核验过的预期地址重放模拟页面。工作台进程通过本轮[模拟上游](test-upstream.md)读取模型目录。

单跑路线或指纹场景分别用 `./scripts/test.sh accept --scenario route`、`./scripts/test.sh accept --scenario fingerprint`。离线写入配置不会更新已启动节点的内存快照。路线夹具在创建和清理后都调用本节点的 `POST /api/workbench/sync-config`，并从工作台核对路由数量。指纹场景在读取模型目录和执行批次前同步工作台；工作台保存策略后，中转节点也要显式同步，重新登录不能替代同步。

指纹场景的两个节点都用本轮构建的工作台程序执行特征库自检和评分。即使 `affected` 用 `-race` 运行 Go 验收用例，也不把带竞态检测的测试程序当作子进程。自检和评分各自仍限 5 秒，采样不自动重试。

验收检查工作台 API、页面和正式扩展 ZIP，覆盖分组读取、重复读取与限流、首页在途请求状态、站点共享出口及刷新后的持久化。扩展故障注入和分项标准见[导入验收方案](browser-extension-import-acceptance.md)。缺少依赖或场景未执行时，不得用 Node 通过代替浏览器结果。

`accept` 中的 `scripts/accept-desktop.py` 从临时工作台下载正式扩展 ZIP，使用独立 Chromium 配置和合成事件，模拟通知权限、桌面接收、点击与失败。检查订阅筛选、前台抑制、后台和页面关闭后提醒、异常定位、登录返回评审及撤权。真实系统弹窗和送达须另行授权人工检查，不属于自动验收结果。

`accept-review.py` 为通知直达和铃铛列表分别准备独立数据，每次用两个登录会话检查已读未评、保存后跨组切换、末张停留和待评审归零。`accept-browser.py` 用模拟历史检查同组跨模型切换和末张停留。`accept-review.py` 还用浏览器内模拟的机器人设置接口检查移除确认，并覆盖键盘、嵌套、辅助技术语义和窄屏长内容。`TestLocalWorkspaceMySQL/QualityOverride` 单独运行 `accept-quality-override.py`，复用正式扩展与模拟桌面，沿用旧场景名，在双入口验证机器人和补提醒设置、重启继承关闭、暂停通知、取消及确认手动恢复。该子测试的模型和飞书请求都由 Go 测试传输层本地响应，不要在日常工作台运行该脚本。核对报告时须看到该子测试通过，不能只看父测试；详见[自动鹈鹕验收清单](pelican-acceptance.md)。

## 手动调试

### 日常开发服务

在 Linux 上以普通用户运行，需安装 Bash、Python 3.9+、Go 和本机 MySQL 8（`mysqld`、`mysql`）。

需要保留开发数据时，在仓库根目录运行 `./scripts/dev.sh`。每次启动都会编译当前工作树的代码，在前台运行独立的本机 MySQL 和工作台，不复用常驻实例，不运行测试，也不替代隔离验收。

**启动前注意**：开发服务使用正式版相同的入口、功能和网络策略，没有开发专用的联网或后台任务开关。复用的数据若已启用自动检测等任务，启动后可能按原配置访问外站并产生费用。

1. 保持终端打开。服务就绪后，标准输出分三行给出 `URL: http://127.0.0.1:<端口>`、`Data directory: <数据目录绝对路径>` 和 `Password file: <密码文件绝对路径>`。
2. 打开输出的地址。首次登录从 `Password file` 指向的 `access-password` 文件读取初始密码；在工作台改密后，以新密码为准。不要把密码贴到日志或报告中。
3. 按 `Ctrl+C` 停止工作台和 MySQL。数据库、密钥和登录凭据保留在仓库外，下次启动可继续使用。

默认按工作树的真实路径在 `${XDG_DATA_HOME:-$HOME/.local/share}/relay-gauge/dev/` 下隔离数据。用 `./scripts/dev.sh --data-dir DIR` 显式指定仓库外的目录。目录不存在时脚本会创建；已有目录须归当前用户所有、权限为 `0700`，且为空目录或本脚本此前初始化的开发数据目录。跨工作树复用时，先停止原服务，再指定原先输出的数据目录。同一目录不能并发使用。

首次启动由系统分配空闲的 HTTP 回环端口，之后优先复用。端口被占用时会提示并改用其他空闲端口。浏览器扩展授权与端口相关，地址变化后请按新地址核对授权。

仅在手动验收开发脚本本身时运行 `python3 -B scripts/smoke-dev.py`。该命令使用全新临时数据，不替代日常回归。

### 临时工作台

只做一次性隔离调试时使用 `serve`。它不预置路线或指纹场景的夹具，退出后不保留数据。

1. 运行 `./scripts/test.sh serve`，保持终端打开。启动输出提供本次**临时回环地址、workspace 目录和密码文件路径**。只从该文件读取登录密码，不在日志或报告中展示密码。
2. 用独立浏览器配置打开输出的地址。需要扩展时，从本次工作台下载并加载 ZIP，来源须与临时地址一致。可用 CDP 检查页面、请求状态和刷新结果，不复用日常登录态或固定端口。复核首页统计时，按[首页夹具说明](codex-overview-fixtures.md)使用本次 workspace 目录构造并清理数据。
3. 完成后关闭测试页面，在运行 `serve` 的终端按 `Ctrl+C`，等待工作台、临时 MySQL 和 workspace 清理完成。异常退出时复核本轮资源，不按名称前缀批量删除。

## 外部访问边界

以下规则适用于隔离测试和验收，不限制日常开发服务的网络访问。

2027-01-01 用户确认，后续工程验收以模拟飞书接收端和模拟上游 API 接收端收到的请求为准。相关场景通过即可满足这两项验收要求，无需追加真实飞书群送达或真实上游调用，也不将两者列为验收缺口。

- 模型请求一律走[模拟上游](test-upstream.md)。真实 Codex CLI 是本机客户端，不是外部模型授权；仅按[开发复验](codex-cli.md#开发复验)为单次 `cli-smoke` 或 `full` 指定可执行文件。
- 真实站点只能作为独立手动验收，事先明确授权目标、操作和清理范围。`serve` 只提供隔离工作台，不授予访问外站或创建 Key 的权限。无法隔离模型流量时停止该场景。
- 常规回归清除 `RELAYGAUGE_LIVE_PRICE_TEST`，即使父进程已设置也不得触发在线价格请求。只有单独获准核查官方价格时，才运行下面这一条命令；不要全局导出该变量，也不要传给 `test.sh`：

```bash
RELAYGAUGE_LIVE_PRICE_TEST=1 go test -count=1 -v -run '^TestFetchOfficialPricesLive$' ./internal/relaygauge
```

## 执行与收尾

记录工作区版本、命令、场景预期与实测、跳过原因和清理结果。分别标明通过、失败、跳过和未覆盖。清理失败时停止后续写入，核对本轮残留。报告不得包含真实地址、私有路径、密码、Cookie、Token、Key、完整请求响应或浏览器存储。
