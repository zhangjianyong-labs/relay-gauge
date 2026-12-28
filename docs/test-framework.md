# 测试框架设计与运行模型

## 目标

测试框架要让开发者用一个稳定入口完成分层验证，测试数据与目标环境保持隔离，失败能给出可复核的场景与清理结果。测试范围可以随改动缩小，但无法证明安全的缩小必须退回到更完整的验证。

以下分层按[本机隔离测试迁移约定](test-environment.md#当前结论)说明。常用命令见[测试环境](test-environment.md)，数据库生命周期见[MySQL 集成测试](mysql-test-environment.md)。

## 跨工作树编译复用

常规 Go 测试、浏览器模拟上游和集成测试构建的当前工作台显式使用 `-trimpath`，不改全局 Go 设置。相同工具链、源码、依赖和构建条件下可以共享编译产物；切换开关会冷构建，不能据此保证容量上限。栈中 `relaygauge/internal/...` 去掉模块前缀后按仓库相对路径和行号定位。仅开发态 `quick` 保留原结果缓存策略；正式验收和其他常规回归仍使用 `-count=1`，按实际执行事件核验。

## 测试矩阵与覆盖审计

本表区分每个入口的必要覆盖、按条件纳入的覆盖和与其他入口的重叠。测试入口相似不代表可以互相替代：应按风险选入口，而不是把所有命令串行跑一遍。

| 入口 | 必要覆盖与主要风险 | MySQL / 浏览器 / 外部条件 | 与其他入口重叠及适用边界 |
| --- | --- | --- | --- |
| `db-traffic` | [数据库流量基线](db-traffic.md)，独占实例核对应用收发、语句计数、工作量与排空 | 临时 MySQL、双节点 Go handler 与模拟上游，不启动浏览器 | 计量校准随 `full` 执行；长窗配对独立运行，不用功能回归推算降幅 |
| `mysql-repeat` | [单用例隔离诊断](mysql-test-environment.md#单用例隔离诊断)，只选一个顶层测试 | 同一批独占临时 MySQL，一次编译，每轮独立进程、随机库和账号 | 非重型，仅诊断；不用重复运行数百次作为普通回归门槛 |
| `cli-smoke` | [真实 CLI 窄测](codex-cli.md#开发复验)，核对离线开关、模拟请求和后代回收 | 不启动 MySQL 或浏览器；要求显式指定已审核的客户端 | 非重型，仅诊断；不替代 `full` 的完整 CLI 用例 |
| `quick` | 编排器安全/选测自测、全部 Node 用例、全部 Go 包的快速测试；用于尽早发现语法、单元逻辑和常规回归 | 不启动 MySQL；不启动浏览器；Go 测试允许缓存，未配置的 DB/外部条件用例会跳过 | Node 与普通 Go 测试和 `full` 重叠，但不覆盖真实 MySQL 集成，不可代替 `full`；不属于推荐日常主入口，适合需要快速全局反馈时补跑 |
| `affected` | 按改动合并静态检查、Node、Go、定向竞态、浏览器场景、模拟部署、脚本语法、Python 专项和编排器自测。[普通文档](#普通文档范围)单独检查 | 按需启动临时 MySQL、Chromium，不继承 `full` 专用变量，不访问真实站点或模型 | 本机默认入口，先用 `--dry-run` 确认选测理由和缺口，不自动扩大到全仓 |
| `delivery` | 编排器自测和全部 Python 交付保障专项 | 不需要 MySQL 或浏览器；[工具要求与报告](test-environment.md#python-交付保障专项) | CI 的 `Python delivery` 使用；`quick`、`full`、`accept` 不重复跑这些专项 |
| `full` | 全部 Node 和全部 Go 包；保持全量数据库集成、迁移和跨包边界测试，用于 CI、全量故障复现或明确要求的验证 | 每轮独占私有临时 MySQL；不含浏览器；历史二进制、真实 CLI、基准和在线价格等有明确条件的测试按类别跳过，在线价格不得由常规回归触发 | 包含 `quick` 的 Node 和普通 Go 覆盖，并增加 MySQL/全包边界；此重复是必要的覆盖扩展。它不替代独立的浏览器验收 |
| `disk` | 与 `full` 相同的全量 Node/Go 回归，验证磁盘临时 MySQL 上的持久化语义并可作介质对照 | 独占私有磁盘临时 MySQL；不含浏览器；条件跳过与 `full` 相同 | 测试集合与 `full` 重复，变化的是存储介质。只在需验证落盘或做可比介质测量时运行，不作为每次合并前的额外必跑项 |
| `race` | `internal/relaygauge` 整包 Go 测试启用 Race Detector，另挂载[页面回放](db-traffic.md#页面专项)夹具的回归用例 | 独占临时 MySQL（优先 tmpfs，必要时回退私有磁盘）；不启动浏览器；页面采样入口按基准跳过 | 与 `full` 中的 relaygauge 用例重叠，但 Race Detector 提供不同信号；不能替代其他 Go 包、Node、浏览器或完整 `full` |
| `accept` | 默认运行完整浏览器验收，支持 [单场景](test-environment.md#浏览器自动验收)。覆盖临时工作台、正式扩展包、模拟接口、页面/导入/分组/限流/共享出口及持久化流程 | 需要 Playwright/Chromium 和独占临时 MySQL；真实官网由本地模拟响应，不访问真实站点、在线价格或模型 | 与 `affected` 的浏览器范围以及 CI `browser_accept` 有意重复；它是浏览器核心验收边界，不能因 `full` 通过而删除或拆成只跑 Node |
| `serve` | 启动隔离临时工作台供人手动检查和调试，不构成自动用例通过 | 独占临时 MySQL及本地模拟上游；需人工浏览器操作；不授权外网/真实站点访问 | 是调试入口而非测试套件，不能替代 `accept`；必须按 `Ctrl+C` 正常结束并确认清理 |

### 不应削减的边界覆盖

- **隔离与清理**：数据库测试必须只连接本轮通过身份核验的 Unix socket 实例；每个集成用例使用随机库和账号；启动/结束核对实例、库和账号清单。未启动数据库用例、非预期跳过、失败或清理异常都不能报通过。
- **覆盖缺口** 按整组改动取并集，优先选择直接相关用例，再按同文件、同功能、模块或包扩大范围。检查 `selection.reasons` 和 `selection.gaps`。没有实际检查时失败。存在缺口时，只能确认已选项目的结果，按[风险](agents/issue-tracker.md#按风险安排工作)决定补测。
- **Go 分包选测** `go_filters` 按包保留正则，空串只扩大该包。优先选同名测试文件的顶层用例，按 `MySQL` 后缀及例外清单判断数据库需求。纯计算不建库，读写、迁移、事务和锁按相关用例验证。无法细分的 `internal/relaygauge` 改动仍用隔离 MySQL 跑整包。`internal/responses/catalog/` 的 `models.json` 和 `astra.json` 选模型目录、能力和展示用例。Go 依赖变化选入口编译和相关包冒烟，完整回归交给 CI。
- **前端** HTML 检查标签和重复 ID，CSS 检查分隔符、字符串及注释闭合，删除或改名检查同目录直接引用。静态检查无法证明布局和交互正确。脚本优先选同名或直接引用它的 Node 测试，无法定位时扩大到相关模块并提示缺口。
- **并发信号** 本机根据路径、代码和相关用例识别并发风险。`race_filters` 指定按包加 `-race` 的范围，普通 Go 执行跳过同一批用例。`affected --shuffle` 给同包的普通和竞态测试进程指定同一随机种子，逐个核对回显。核验 `race_started` 中实际使用竞态检测的顶层用例，普通回归无法替代。CI 按[累计风险](#持续集成)决定是否运行完整竞态专项。
- **浏览器核心验收**：`accept` 保持完整套件和独立 CI job；`affected` 按需选取真实浏览器场景。页面与扩展 Node 测试不能替代正式包导入、接口故障注入、限流和浏览器持久化场景。
- **外部条件**：历史二进制、真实 CLI、基准等条件跳过必须分类并与通过数区分。模型请求使用模拟上游；真实站点和在线价格不进入日常回归或 CI，后者仅能按独立授权流程执行。

### 推荐执行分工

普通开发、日常提交和普通 PR 只做覆盖改动风险的最小定向验证，无需正式 JSON 报告。相关代码、测试和运行条件均未改变时，开发、审查和整合环节直接复用定向结果。发生变化时重判影响，补测受影响部分。独立审查和草稿 PR 的适用条件见[工单交付约定](agents/issue-tracker.md#按风险安排工作)。

仅专项正式验收、明确要求留存证据或用户指定时，由主代理在整合、必要审查和修复后冻结版本，在干净提交上按[正式验收](test-environment.md#正式验收与只读核验)统一安排一次 `affected --formal` 并核验报告。复用正式报告须核实候选提交、比较基线、范围、配置和相关环境一致，策略适用、报告完整且核验通过、无新增风险。开发结果和预览不能转为正式证据。

按[轻量研发流程规划](https://github.com/zhangjianyong66/relay-gauge/issues/479)和[按改动轻量验收](https://github.com/zhangjianyong66/relay-gauge/issues/478)分工。中途新增独立需求时，原任务继续，保留未提交改动，在独立工作树开发并分别交付。补充或部分依赖的处理见[工单交付约定](agents/issue-tracker.md#按风险安排工作)。

- **日常本机** 默认 `./scripts/test.sh affected`。先用 `--dry-run` 预览，范围异常先查原因。只需调试一个浏览器行为时，用 `./scripts/test.sh accept --scenario review` 等单场景命令。
- **扩大验证** `quick` 用于全局排查，`full` 用于全量故障复现或明确要求的验证。按需选择 `disk` 验证落盘、`race` 排查并发、完整 `accept` 排查跨场景问题。说明重型任务的原因和预期覆盖，不重复已委派的任务。
- **CI**：推送到 `reg` 后，扫描通过后并行运行交付自测、快速检查、全量回归、数据库流量检查、竞态专项和浏览器验收。`quick` 与 `full` 的 Node/普通 Go 用例重叠，但保留为较早给出快速结果的独立 job；`full` 保证全 Node/Go 与隔离 MySQL，`browser_accept` 保证浏览器关键路径。合并条件见[持续集成](#持续集成)。

临时 MySQL 优先使用 tmpfs，不可用时自动选择本轮私有磁盘临时目录；`disk` 强制私有磁盘。所有模型请求使用模拟上游。真实站点只允许独立授权的手动验收，不进入选测或 CI。

### 业务回归与性能实验

制定优化规格时，先写清业务结果、不能破坏的行为和可通过调用路径核对的变化。按[个人使用规模](../.trellis/research/db-traffic-baseline.md#当前结论)选择场景。默认按上面的分工做相关业务回归，数据库优化再按[数据库交互](../CODING_STANDARDS.md#数据库交互)对照读写。结果正确、路径变化有证据且相关风险已覆盖，就结束该项验证。需求收缩时同步[调整后台任务](test-environment.md#需求变化时调整任务)。

性能实验单列。用户明确要求量化，或有具体问题需要定位时，先写明要回答的问题和停止条件，再选能回答它的最小实验。原规格中的数字不会自动成为新任务的验收条件。

| 需要回答的问题 | 按需选择 |
| --- | --- |
| 历史数据增多后哪条查询变慢 | 复现相关分页或统计，按需扩大数据量 |
| 负载增长或尾延迟异常出现在哪个环节 | 对相关路径做并发或 P95 对照 |
| 是否调整连接池、压缩配置 | 只对照准备改变的策略，核对收益和故障回退 |
| 需要量化 SQL 频率或流量降幅 | 用[隔离流量对照](db-traffic.md)核对等价工作量与采样覆盖 |

保留 `full` 中的计量校准和 [CI](#持续集成) 按改动触发的流量短窗。短窗核对采集与报告流程，业务通过或短窗成功都不能证明性能达标。线上采集需另行授权。

## 单一入口的职责

`scripts/test.sh` 是统一入口，`scripts/run_tests.py` 负责范围选择、隔离环境、子进程编排、结果汇总和退出状态。Node 测试由 `node --test` 执行，Go 测试以 JSON 流读取状态和耗时。Go 测试通过 `newTestDatabase` 管理随机库、账号和清理。

入口按以下顺序工作。

1. `affected` 根据 Git 基线、暂存、未暂存和未跟踪文件确定范围；`--dry-run` 打印目标文件、Go 用例筛选器及回退理由后退出。按实际计划[协调重型回归](test-environment.md#重型回归协调)，取得名额后复核版本和选测。
2. 按选中内容[预检依赖](test-environment.md#环境预检)。失败或指定 `--preflight` 时止于此。普通文档走下述独立检查；其余按范围执行编排器自测、模拟部署、脚本语法检查、Python 专项、前端静态检查和 Node 测试。常规回归环境（包括脚本语法和 Gitleaks 版本检查）不继承数据库连接、部署配置、代理或 `RELAYGAUGE_LIVE_PRICE_TEST`。
3. 按需创建并核验私有临时 MySQL。`full` 和 `disk` 先执行[真实实例故障回归](mysql-test-environment.md#真实实例故障回归)，阶段名为 `mysql_fault_tests`；`quick` 不启动真实实例。浏览器验收及手动调试另起本地模拟上游。
4. 执行选中的 Go 测试。`TestLocalWorkspaceMySQL` 在普通回归中只检查临时工作台与夹具；`accept` 或命中浏览器范围的 `affected` 由该用例启动选中的浏览器场景。
5. 检查非预期跳过、数据库用例是否实际启动、临时库和账号是否清理。
6. 任一检查失败时返回非零状态。

`mysql-repeat` 是独立诊断分支：共用预检、版本观察、MySQL 看护、编译命令、Go 事件解析和报告定稿；预检后直接进入 `go_build`，不重复运行编排器回归。`scripts/mysql_repeat.py` 和 `scripts/test_mysql_repeat.py` 都属于 `FULL_RUNNER_PATHS`，后者由编排器自测通过临时仓库和合成进程验证命令、逐轮证据、退出状态、超时与清理，不连接真实数据库。诊断不占重型名额（`coordination.status` 为 `not_required`），不接受 `--wait-seconds` 或 `--parallel-verification`。诊断报告的 `evidence.valid` 恒为假，不能用 `verify-report` 升格为正式验收。

编排器必需自测包括[失败断言定位](mysql-test-environment.md#单用例隔离诊断)和[限时等待进度](test-environment.md#重型回归协调)：前者核对子用例归属、首个匹配位置和脱敏回退，后者以受控时钟和关联工作树核对周期提示、持有者切换与原始等待预算。

### 普通文档范围

`affected` 只对非空且全部在 [普通文档清单](../scripts/runner_docs.py) 中的非可执行普通文件启用 `selection.documentation_only`。清单逐项核对根目录说明、开发规范、`docs/` 中的说明和代理约定、项目知识正文。会话钩子解析的 `AGENTS.md`、知识索引、技能、生成或嵌入输入不按普通说明处理。新增程序消费者时须同步移出清单。未登记文件、混合改动、符号链接及用途不明的路径保留原选测；改名计入旧、新两端。

- [文档验收命令](test-environment.md#纯文档验收)沿用版本检查点、预检和清理。`documentation_only` 阶段检查 `git diff --check`、非空 UTF-8 正文、末尾换行、代码围栏、Markdown 本地链接（含跨行目标）和清单内的标题锚点（重名依次加 `-1`、`-2` 等后缀；包括其他清单文档指向改动文件的链接）。不访问外部链接。敏感信息检查开发时扫工作区，正式时扫基线至目标的提交范围。
- 正式报告仍属 `affected`，单列 `documentation_only` 凭证记录基线、提交和四项检查。核验从 Git 对象复算选测，要求阶段、凭证及版本一致，不接受附加业务结果。未运行编排器自测或业务测试，不替代其他回归，不改变远端检查。

**#465 耗时复现**：Linux，Python 3.14.4、Git 2.53.0、Gitleaks 8.30.1。将项目文件复制到无远端的隔离临时 Git 仓库，以公开扫描规则建立基线；只在 `README.md` 末尾添加指向 `docs/test-environment.md#当前结论` 的链接并提交。预览后按上面两条验收命令串行执行三轮，每轮用新报告，外层单调时钟计入进程启动和读写。正式运行分别为 2.383、2.231、2.211 秒，连同核验为 2.609、2.446、2.441 秒，均无网络请求。10 秒是本机对照目标，不是超时限制。

### 跨工作树协调与专项证据

`scripts/test_manifest.py` 的 `heavy_run` 同时供调度和正式核验使用。`scripts/runner_coordination.py` 在 Git 公共目录使用 `relaygauge-heavy.slot` 的 POSIX 进程锁（普通独占、并行验证共享），不传给预检子进程。`relaygauge-heavy` 目录锁只串行化登记；每轮另锁 `<运行编号>.lock` 描述，区分活跃和遗留记录。只清除本轮可确认归属的描述。已解锁的旧描述触发警告，不证明资源已清理。显式等待用单调时钟计时，轮询提交；获准后复核版本、改动文件状态、基线和选测，执行环境只在获准后探测。不能保证捕捉两次检查之间已恢复的瞬时变化。

报告的 `coordination.status` 区分 `not_required`、`acquired`、`busy`、`timeout`、`changed`、`interrupted`（等待中断）和 `error`。`wait_seconds` 是协调耗时；`previous_cleanup_unverified` 是前轮清理警告，与本轮 `cleanup` 分开。`parallel_verification` 标记隔离验证，不是 Go 并行度。正式核验要求与复算范围一致的正常协调证据，缺失不放行。

**#375 专项**：`python3 -B scripts/test_run_tests.py CoordinationTests` 经统一入口在临时 Git 仓库创建五个真实关联工作树，以受控进程和合成工具验证。五轮混合 `full`、`disk` 竞争，仅一轮进入负载，另四轮在预检前拒绝。另测跨模式冲突、局部 MySQL 和独立仓库放行、等待超时与中断、同树换提交、改动与依赖变化；模拟实例停机期间仍拒绝其他重型任务，中断返回 130，目录已清除，后续两轮各自执行。强杀后下一轮能进入且警告，原子进程由测试方回收；异常锁、丢失描述均拒绝，遗留描述不致死锁。两轮显式并行验证单独运行，与普通任务互斥。协调器及独立自测均属 `FULL_RUNNER_PATHS`，编排器校验必需用例。以上不代表真实重型回归、MySQL 或浏览器验收通过。

### 正式证据契约

[运行和核验命令](test-environment.md#正式验收与只读核验)。`scripts/runner_evidence.py` 同时用于正式运行定稿和独立核验，自身改动属于 `FULL_RUNNER_PATHS`。JSON 保留原有字段及 CI 的开发模式，增加以下信息：

- `format_version: 2`、`policy_version: affected-2`、`run_id`、UTC 起止时间、`formal`、`mode`、`parallel`、`shuffle`、`shuffle_seeds`（按 Go 包）、`host_os`、`python_version`、`optional_inputs`（仅已启用的选项名称）及 `preflight` 的实际依赖版本。未选 MySQL 不传入或声明数据库选项。插值和排名写入开关仅值为 `1` 时启用；`ranking_rows` 单列合法规模整数（1000–1000000），不记录任意输入值。`commit` 和 `tree` 为完整对象 ID，`base` 是解析后的 affected 比较提交，`baseline` 是跨版本流量对照提交；不适用时为 `null`。
- `actual_dependencies` 记录 MySQL 与浏览器的实际启动情况，分别以 `true`、`false`、`null` 表示已启动、未启动或无法核实。Chromium 空白页预检也属于启动。正式报告另存相关环境的 `environment_digest` 摘要。[复用和追溯](test-environment.md#复用或追溯报告)保留原件，v1 只能按历史规则核验。
- `timing` 分列等待、扣除等待后的执行耗时、目标和偏差。`affected` 开发目标 10 秒，正式普通 30 秒、数据库 60 秒，多 Go 包或 Go 与 Node、浏览器、Python 专项、前端静态检查混合时优先按 120 秒比较。超目标仅提示，失败仍按实际结果处理。
- `worktree` 为初始状态。`checkpoints` 在选测前、取得执行权后、预检和各主要阶段、测试和清理结束及定稿前记录版本、状态与策略。开发为 `observe`，正式为 `enforce`。检查点之间短暂变化又恢复的情况不保证检出。`status` 是运行结果，`evidence.valid` 和 `evidence.reasons` 单列正式证据有效性和失效原因。开发结果不能事后升级。
- `selection` 保留 affected 路径、理由和精确范围或 delivery 专项清单；`planned_stages` 给出阶段顺序，`stages` 记实际结果、边界和耗时，`not_run` 列出中途失败未启动的计划及原因。核验从原提交与基线的差异、原树中的同名文件和当前清单重新推导选测；不认可缺项、重复、额外阶段或仅有顶层通过状态。规则或源码布局改变导致不能重建旧计划时，不自动放行。
- `affected` 命中 `deploy/` 时，`selection.deploy_local` 指定 `deploy/test-deploy-local.sh`。预检 `deploy_tools` 核对 `flock`、支持 `-k` 的 `timeout` 等本机工具，不要求真实服务或数据库客户端。只执行一次 `deploy_local` 阶段，脚本退出成功且输出「本机部署回归通过」才记录顶层 `deploy_local` 路径。核验要求原提交含该脚本、路径一致、阶段唯一且成功；仅部署回归也算实际选测。
- `orchestrator_passed`、`checked_scripts`、`python_counts`、`node_files` 区分自测、语法检查和实际运行。Node 逐文件执行，`node_results` 记录退出码、非文件占位的 TAP 成功记录数及各项计数；每份文件须非空、无跳过且全部成功，逐文件合计须匹配 `node_counts`。不保存原始 TAP。
- 正式 Go 禁用结果缓存；按原提交中项目约定的 `func Test…(` 顶层声明、包与过滤器核对 `go_started`、`go_packages`、`go_exit`、`go_parallel` 和 `tests`。开发和正式模式均检查异常跳过；按启用条件双向核对 CLI、历史程序、排名、流量窗口及在线价格用例。`quick_mysql` 仅限快速模式中有隔离库缺失提示的数据库测试（`MySQL` 后缀或清单列明，含子项）。正式数据库回归必须核对[实例和清理证据](mysql-test-environment.md)。
- `process_cleanup` 单独记录本轮子进程与后代的回收结果，不能由数据库的 `cleanup` 代替。已退出待收割的后代正常收割；发现活残留时即使已成功回收，本轮仍失败。正式核验要求 `process_cleanup` 为 `pass` 且执行阶段成功。启用[真实 CLI 夹具](codex-cli.md#开发复验)时同样适用，不能仅凭 `go_exit` 为零判定通过。
- `browser.selected`、`browser.status`、`browser.scenarios` 区分未选、选中未执行、失败和成功。命中时除 Chromium 预检外，还核对 `accept`、工作台 Go 用例、各选中场景的完成信号、必需子用例及其 Chromium、Playwright 版本。`full` 本身不证明浏览器通过。

用合并后的目标提交核验时自动比较文件树。原提交且其他条件一致才直接对应。不同提交同树仍返回 `1`，只证明受版本管理的内容相同；另核对历史、基线、配置和依赖后可作补充依据，不因产生合并提交就一律重跑。树不同不能证明目标版本通过。核验不会改写归属、自动复用或代替合并提交的 CI。普通 JSON 不是签名，不能证明报告未被人为重写。

### 预检结果

[`scripts/runner_preflight.py`](../scripts/runner_preflight.py) 与执行器共用选测和过滤后的环境。该模块改动选中相关编排器自测。`requirements.txt` 变更触发浏览器验收。普通探测限时 5 秒，Chromium 15 秒。`full` 显式指定 CLI 时，版本检查后另跑一次[离线窄测](codex-cli.md#开发复验)（含构建限时 3 分钟）；正式核验要求 `preflight.codex.smoke` 为 `pass`，不能只提供版本。探测收割后代进程，失败不回显工具原文。重试不读取上次结果。

`--report` 的 `stages` 包含 `preflight` 阶段，顶层 `preflight` 以探测项为键，记录 `status`、`reason`、`hint`、`duration_seconds` 及适用的版本等信息。未选中的依赖不出现。`preflight_only` 标识独立预检；成功时退出码 0、顶层 `status: preflight_only`，不生成 `orchestrator_passed`；失败时 `status: fail`。`cleanup: not_started` 表示未启动数据库，`preflight.chromium.cleanup` 仅描述探测清理，不能替代实际验收的 `accept`。

**#373 专项实测**：固定 Linux 环境（Python 3.14.4、Git 2.53.0、Node 24.23.0、Go 1.26.4、MySQL 8.4.13、Playwright 1.66.1、Chromium 161.0.8219.4），不指定可选程序，依次执行 `./scripts/test.sh <模式> --preflight --report <新文件>` 各 5 次。外层单调时钟计量从启动到退出，含报告写入。每轮仅有编排器和预检阶段，数据库未启动，临时目录复查无残留。下表目标仅用于对照，不是运行时超时限制。

| 模式 | 中位秒 | 最慢秒 | 目标秒 |
| --- | ---: | ---: | ---: |
| `quick` 普通工具 | 0.493 | 0.526 | ≤3 |
| `full` 含 MySQL 静态检查 | 0.694 | 0.924 | ≤5 |
| `accept` 含真实 Chromium 启动 | 2.074 | 2.306 | ≤10 |

编排器自测以临时仓库和替身验证多项缺失、错误版本、配置组合、浏览器可导入但启动失败、超时后脱离会话的子进程回收和中断清理。以上专项不是 `affected`、`full` 或 `accept` 的实际执行凭证。

## 已完成的框架加固

- 编排器回归覆盖范围选择、归属声明、条件跳过、环境过滤、socket 对端身份和失败时的清理报告。
- `affected` 的 `framework_tests` 只列出相关编排器自测。修改编排器、统一入口或清单时包含临时仓库选测与真实入口冒烟，普通业务改动只按需预检并执行选中检查。直接运行单个浏览器场景、`mysql-repeat` 和 `cli-smoke` 也不运行完整自测。CI 的 `delivery`、`quick`、`full` 和完整 `accept` 保留编排器回归。
- 2026-12-24 的历史样本中编排器自测为 0.071 秒，`affected` 完整入口为 222.229 秒，约占 0.032%；单独连续五次执行分别为 0.06、0.07、0.07、0.06、0.06 秒。此样本早于进程故障与预检回归，不能推算当前开销。
- 普通源码改动优先映射到同名测试文件；Go 测试文件中没有顶层测试或没有同名文件时回退到原领域规则，不因猜测关联关系而缩小范围。
- 未分类的 `internal/relaygauge` 改动选择完整 relaygauge 包和临时 MySQL，避免数据库用例在 quick 环境里被跳过。
- 对 `scripts/` 下受影响的 Python 和 shell 文件执行解释器编译或 shell 语法检查。
- 将 Go 测试域、专项过滤器和允许的条件跳过项集中到 [`scripts/test_manifest.py`](../scripts/test_manifest.py)，选测编排器从同一份声明读取。
- 新增 `.github/workflows/ci.yml`，在 GitHub Actions 中并行运行快速检查和隔离 MySQL 全量回归，并上传 JSON 测试报告。
- JSON 报告通过 `skip_category` 区分条件跳过原因。`status` 表示整轮结果，`cleanup` 记录临时数据库清理情况；已运行的浏览器验收单列 `accept`。例如手动中断 `serve` 可同时得到 `status: interrupted` 和 `cleanup: pass`，不算验收通过。

数据库报告还记录[环境一致性](mysql-test-environment.md#环境一致性)字段 `mysql_environment`；真实故障注入子进程异常退出时，按[故障阶段和错误码](mysql-test-environment.md#真实实例故障回归)核对 `mysql_fault_failure`，不把重跑成功当作原轮次通过。

## 验证基线

### 2026-12-28 轻量选测对照

[#491](https://github.com/zhangjianyong66/relay-gauge/issues/491) 在改造前固定样本。旧版 `b01815d` 与新版 `3ebdad5` 共用本机热构建缓存，Python 3.13.5、Go 1.25.7、并行度 8。独立工作树先预热相关包编译，再按表中顺序逐组在目标文件末尾追加空行，单独预览后运行一次 `./scripts/test.sh affected --base HEAD --report <新文件>` 并还原改动。计时从启动命令到退出，含报告写入，不含预览。均为开发模式，交付分类只作模拟，不含正式版本核验开销。

| 样本 | 对照目标（秒） | 旧版（秒） | 新版（秒） | 排队（旧 / 新，秒） | 必要覆盖及可比性 |
| --- | ---: | ---: | ---: | --- | --- |
| 开发 · `display_preferences.go` | 10 | 211.265 | 0.512 | 0 / 0 | 两侧均通过展示偏好接口用例 |
| 普通 · `web/login.css` | 30 | 353.585 | 0.263 | 0 / 0 | 新版结构检查通过，旧版 Node 和浏览器通过但无同等静态检查，单列 |
| 数据库 · `cache_estimate.go` | 60 | 231.971 | 11.820 | 0 / 0 | 估算和历史查询两项通过，均回退私有磁盘，实例身份、资源清单和清理通过 |
| 跨模块 · `openai/endpoint.go` 与 `responses/catalog/models.json` | 120 | 213.719 | 0.935 | 0 / 0 | 对话、模型端点与目录快照均通过，新版保留各包筛选 |
| 普通 · `official_price_store.go` | 30 | 227.238 | 5.012 | 0 / 0 | 两项纯计算通过，旧版误要求数据库且缺建库证据，整轮失败，单列 |

三组可比样本的中位数由 213.719 秒降至 0.935 秒，按 1 减去新旧中位数之比计算，降幅 **99.56%**，超过 70% 目标。旧版每组约 209 至 213 秒用于完整编排器自测。两版均无空跑或报告复用，首次准备环境时的工具预检失败单列，不参与计时。样本只改变文件信号，每项只测一轮，不能外推其他工作负载、冷构建或 CI。

新版各组达到表中分类目标，但以开发模式统一比较 10 秒时，数据库样本超过目标，报告扣除等待后用时 11.718 秒，其中数据库生命周期 11.448 秒。另一次含脚本改动的混合验证用时 15.081 秒，其中 16 项定向自测用时 13.671 秒。可继续定位磁盘初始化和临时仓库夹具成本，保留隔离、清理和故障检查。

历史回放单独取 `git rev-list --max-count=100 --no-merges b01815d` 各提交相对父提交的路径，拆开改名。只比较选测，不执行业务。54 组含预先列出的必要项，按同名工作台 Go 测试、页面 Node 测试及上述代表路径累计 1,323 项，两版均无漏选。全仓选择从 33 组降为 0 组，涉及浏览器从 53 组降为 18 组（含部分场景）。其余组未列出必要项，不能据此推定所有行为已覆盖。另合成登录样式、纯计算和模型目录并集，旧版缺样式静态检查，新版四项均命中。

### 2026-12-24 阶段耗时基线

本机执行 `./scripts/test.sh full --parallel 4 --report <新 JSON 文件>`：端到端 191.975 秒，编排器自测 22 项、Node 314 项、Go 869 项通过。Go 有 11 项条件跳过：历史版本二进制 3 项、真实 CLI 5 项、性能基准 2 项、在线价格 1 项。MySQL 清理通过。

| 阶段 | 耗时（秒） | 说明 |
| --- | ---: | --- |
| 编排器（`orchestrator`） | 191.975 | 编排执行的总墙钟跨度，包含下面各子阶段 |
| 编排器自测（`orchestrator_tests`） | 0.072 | 运行测试选择与安全逻辑回归 |
| Node（`node_tests`） | 0.732 | 314 项 |
| MySQL 启动（`mysql_startup`） | 3.572 | 初始化并启动本轮实例 |
| Go（`go_tests`） | 185.922 | 含 Go 子用例 |
| MySQL 清理（`mysql_cleanup`） | 1.582 | 资源回收阶段 |
| 临时 MySQL 生命周期（`mysql_lifecycle`） | 191.171 | 含启动、Go 和清理；与这些子阶段重叠 |
| 端到端（`end_to_end`） | 191.975 | 命令总时长，包含报告收尾 |

Issue #281 的最终实测：`./scripts/test.sh affected --parallel 4 --report <新 JSON 文件>` 在当时的规则下因编排器改动执行全量 Node 与 Go 回归，并追加 `accept`。端到端 222.229 秒，编排器自测 24 项、Node 315 项、Go 872 项通过，11 项按既有类别条件跳过；`accept` 通过，MySQL 实例、库和账号清理复核通过。此前直接 `full` 的本机实测为 190.032 秒；两者差异来自 `affected` 自动追加浏览器验收，不能直接作为编排器成本差异。

本机 tmpfs 无法初始化 mysqld，实际回退到私有磁盘实例；并行度为 4。每个阶段都记录 UTC 开始、结束、墙钟秒数和状态。父子阶段有意重叠，比较时不要把阶段秒数相加。JSON 还保留每个 Go 用例状态与耗时、跳过类别、MySQL 清理结果和既有建库/账号/存储计时。CI 的 `full` job 继续上传同一 JSON 格式的 artifact，可直接跨运行比较；artifact 保留 14 天。

本次 `affected` 选中全仓回归并通过整套浏览器验收。`affected` 与 `disk --shuffle` 的 Go 用例名、结果和跳过类别均与 `full` 一致；`race` 的 456 项通过、8 项跳过与 `full` 中的工作台包一致。三轮并发运行，临时实例各自清理通过。

`accept` 单独运行及两轮并行运行均通过，临时环境各自清理完成。`serve` 在 `Ctrl+C` 后记录为中断，清理通过，不计入自动验收。

### 2026-12-24 Issue #282 并行度优化验收

`full` 基线中 Go 阶段占端到端耗时约 97%。工作台构建已复用，`CREATE TABLE` 累计计时包含并行重叠，不能直接当成墙钟耗时。因此只提高 Go 并行测试上限，不合并数据库或删减用例。统一入口默认 `--parallel 8`，可显式指定 1、2、4、8；CI 的 `full` 仍显式指定 4。

在同一主机、同一工作区（基线 `e381df0`）逐轮执行 `full`，每轮使用独占的私有磁盘临时 MySQL。单位为秒，各组分别取三轮中位数。

| 组别 | Go 并行度 | 三轮端到端耗时 | 端到端中位数 | Go 阶段中位数 |
| --- | ---: | --- | ---: | ---: |
| 修改前 | 4 | 196.994、205.992、192.986 | 196.994 | 191.331 |
| 修改后，显式指定原值 | 4 | 184.922、183.081、184.944 | 184.922 | 179.050 |
| 修改后，新并行度 | 8 | 189.097、177.090、177.043 | 177.090 | 171.021 |

从 4 调至 8 后，端到端中位数较原基线减少 19.904 秒（10.1%）。与修改后显式指定 4 的对照组相比，8 的中位数低 4.2%。固定为 4 时调度方式不变，两组 4 的耗时差异不计作优化收益。另三轮并行度 8 的探索结果为 177.058、175.999、222.981 秒，保留慢轮次，未与正式结果混算。

各轮 Node 315 项、Go 872 项通过，Go 用例名、状态和 11 项条件跳过类别一致（真实 CLI 5、历史版本二进制 3、基准 2、在线价格 1），MySQL 清理均通过。独立 `accept` 通过；并行度 8 下 `full --shuffle` 和 `race --shuffle` 分别通过 872 和 462 项 Go 测试，各有 11 项条件跳过。当时的 `affected` 对编排器修改执行全仓回归并追加浏览器验收，`full` 不启动浏览器。

### 迁移前记录

以下为本机验收迁移前的历史结果，旧环境变量和跳过项不作为当前运行要求。

2026-12-23 在改动框架之前运行 `./scripts/test.sh full --parallel 4`。Node 310 项通过。Go 814 项通过，11 项因 ECS2、真实 CLI、迁移版本、性能基准或在线价格等额外条件跳过。临时 MySQL 的数据库和账号清理复核通过，总用时约 188 秒。跳过项没有计入通过。

本轮新增的编排器测试有 13 项。修改完成后通过 `RELAYGAUGE_TEST_ALLOW_NON_TMPFS=1 ./scripts/test.sh full --parallel 4 --shuffle` 完成全量回归，编排器 13 项、Node 310 项和 Go 814 项通过，Go 有 11 项按外部条件跳过，数据库和账号清理复核通过，总用时约 153 秒。Python 编译、受影响 shell 语法和 `git diff --check` 检查通过。

## 后续设计方向

### 测试归属声明

`affected`（含预览）和 `delivery` 在选测前独立枚举 `scripts/` 下的 `test_*.py`，排除明确归类的编排器自测、清单、生命周期脚本和非交付辅助模块。将其余文件与 [`scripts/test_manifest.py`](../scripts/test_manifest.py) 的 `PYTHON_SUITES` 双向核对；未登记、删除或改名后登记失效都会列出文件并阻塞。新增专项要登记测试路径、源文件、共享夹具和间接依赖；需要 Gitleaks 的专项写入 `GITLEAKS_SUITES`，由总清单统一收录。

- 本机按改动取并集，每个专项只执行一次。改名同时考虑旧、新路径。改测试会选中自身以及依赖它的专项，例如钩子诊断测试提供的夹具也供修复测试和[开工预检](agents/issue-tracker.md#代理开工与交付预检)测试使用。
- 工单读取、请求统计和共享 `gh` 夹具影响工单、交付检查、批量恢复、传输统计和开工预检；扫描器、公共规则、例外清单和三个 Git 钩子影响扫描、诊断、修复和开工预检。`pre-push` 和 `scripts/reg_push.py` 也由联合交付专项覆盖。CI 工作流选中交付检查专项。未登记的脚本尝试同名或同模块专项，未确认的行为列为缺口，不自动追加全部专项。

Go 测试域、包和专项过滤器集中在[测试清单](../scripts/test_manifest.py)。价格决策在 `official_price_store.go`，只改这些计算时无需数据库。`official_price_sql.go` 的初始化、保存与读取走隔离 MySQL。分组入队改动会选中双实例并发测试 `TestGroupGenerationConcurrencyMySQL` 并启用竞态检测。

[前端规则](../scripts/runner_frontend.py)维护浏览器场景归属。扩展打包入口、`worker.js` 和限流脚本选 `workspace`，桌面授权页选 `desktop`，站点出口选 `route`。站点授权页选 `workspace`，该场景没有操作授权与取消按钮，选测会列出这个缺口。共享夹具按调用方取并集，场景分派入口 `local_workspace_test.go` 和 `requirements.txt` 选全部七个场景。路径与用例改名时同步核对规则和编排器回归。

### 跳过项契约

现有 Go 测试通过环境变量决定是否跳过，框架对少数可选测试维护带类别的清单。性能基准、外部服务、真实 CLI 和历史版本等跳过项分开报告。数据库集成用例不得因缺配置而算作成功。[真实 CLI](codex-cli.md#开发复验)通过 `RELAYGAUGE_TEST_CODEX` 指定本机程序运行 `full`；[在线价格](test-environment.md#外部访问边界)只能单独运行指定的 Go 用例。

### 持续集成

`reg` 先集成、后验证，`main` 合并前必须通过验证。区分 GitHub 实际触发条件与本机交付检查：

- **功能 PR → `reg`**：完整 CI 在更新 `reg` 后触发，连续推送可能取消旧运行。正式验收前和合并前按[集成基线检查](issue-check.md#集成基线检查)核对冻结版本。已有授权、目标及版本相符、PR 可合并且本机验收满足时，旧基线 CI 成功、排队、运行中或成功查询无记录均可合入；明确失败或无法核实则暂停。合并资格不等于 CI 成功，红基线修复须单次人工确认。
- **直接推送 `reg`**：按[直接推送保护](issue-check.md#直接推送-reg)核对快进关系和敏感信息，无需上一轮 CI 通过。
- **合并后验收**：Codex 默认[跟踪实际合并提交的 CI](issue-check.md#独立验收合并后-ci)，通过后继续验收和关单。原 CI 被新合并取消时，只有[补充验收](issue-check.md#取消后的补充验收)条件全部满足才能采纳后继证据。关单还须工单验收和联合检查通过，不以发布或部署为前提。
- **`reg` → `main`**：发布已排定时，在最后一次功能集成前[预查发布基线](issue-check.md#发布前的基线预查)。PR 不重复运行完整测试，沿用当前 `reg` 提交上的 `Security checks`、`Quick checks`、`Full suite with isolated MySQL` 和 `Browser acceptance with isolated MySQL`。这四项与 `PR source branch is reg` 均为 `main` 的必需检查。严格分支保护要求包含最新 `main`；基线落后时先同步到 `reg` 并推送，等待新提交的检查通过。不能用旧提交的结果替代，合入 `main` 后也不重复跑。

`Security checks` 先判定累计变更范围并扫描敏感信息。通过后，交付自测、快速检查、浏览器验收和 MySQL 矩阵并行执行。矩阵的 `full`、`traffic`、`race` 使用各自的执行机和隔离实例，每项限时 75 分钟。需运行时在任务摘要记录可用 CPU 数和可读取的配额，明确免测时不安装依赖。单项出错时保留其他项的诊断结果。各入口仍独立生成并核对所需证据。全量与竞态报告分别上传到 `relaygauge-full-<运行编号>`、`relaygauge-race-<运行编号>`。

`Full suite with isolated MySQL` 汇总扫描、交付自测和 MySQL 矩阵结果。逐项核对交付自测、全量及真实故障检查、流量执行结果和竞态核验结果。缺少任一分项凭证，或依赖失败、取消或跳过时不放行。快速检查和浏览器验收保留独立的必需状态。并行执行降低墙钟时间，实际耗时取决于可用执行机和最慢任务。

`Python delivery` 限时 30 分钟。该任务准备固定版本的 Gitleaks 后，运行 `./scripts/test.sh delivery` 核对[同一份清单](#测试归属声明)。与 `affected` 一样，用 `python3 -I -B scripts/run_python_suite.py` 逐个加载登记模块的 `unittest` 用例；导入模块或调用 `load_tests` 时抛出 `SystemExit`、空跑、任一跳过或失败都将该专项记为失败并停止。工单与联合交付检查共用模拟 `gh`，[敏感信息扫描、钩子诊断和修复](deployment.md#敏感信息检查)使用临时 Git 仓库。专项无需联网或登录，也不修改检出仓库的 Git 配置。

`Security checks` 检查 `origin/main..本次推送的提交` 的全部提交信息和变更版本，以及当前文件，避免旧运行取消后漏扫中间提交；不加载本机私有规则。若配置 `FEISHU_WEBHOOK_URL`，推送 CI 结束后向飞书发送各项结果和运行链接；取消不发失败通知，通知发送失败不改变 CI 结果。独立的 [PR 合入提醒](agents/issue-tracker.md#从规格到交付)只提示可手动重新部署验收，不表示已经部署或 CI 成功。

`Quick checks` 在 `./scripts/test.sh quick` 之外单独运行一次 `bash deploy/test-deploy-local.sh`，使用临时目录和模拟命令。其他 CI 任务及编排器自测不重复跑该脚本。本机 `affected` 对所有 `deploy/` 改动合并选测一次，排名或 SQL 改动仍追加原有 `billing` 专项。

`MySQL / full` 和 `browser_accept` 在 runner 上创建各自的私有 mysqld，使用随机库、随机账号、Unix socket、`--skip-networking` 和前后资源清单复核。`MySQL / full` 完成常规回归后用 `python3 -I scripts/check_mysql_faults.py <报告文件>` 复核自测及真实故障阶段、`mysql_faults` 三项清单、收割器生成的 `mysql_fault_evidence` 和清理结果。只返回零退出码、只写场景名、缺项、顺序或介质不符、退出状态异常、超时或清理未确认均不能通过。前两项由看护回收实例，`server_exit` 必须为 `null`；看护强杀时由收割器直接核对实例的强杀退出码。

`Security checks` 用 `python3 -I scripts/test_manifest.py --race-scope` 检查自 `origin/main` 共同祖先以来的累计净变更，改名视为删除和新增。Go、SQL 或 Go 依赖变更为 `required`。仅清单内普通文档及可识别的 `web/` 顶层普通 CSS 可判为 `exempt`，在步骤摘要说明免测依据。其他、无变更或比较异常均为 `unknown`。除明确免测外，`MySQL / race` 运行 `race --parallel 4 --formal`，核验同一提交的正式报告及隔离 MySQL。范围为 `internal/relaygauge` 和挂载的页面回放用例。交付检查核对执行和核验步骤，缺失或异常跳过均不放行。

CI 失败先核对任务、日志与用例，定向复现和验证修复。无法定位或怀疑测试相互影响时再扩大范围，保留原失败和修复结果。

`Security checks` 调用 `python3 -I scripts/test_manifest.py --traffic-scope`，从 `origin/main` 与当前提交的共同祖先检查累计变更，避免连续推送取消旧运行后漏测。命中数据库计量、回放夹具、相关存储与启动逻辑、Go 依赖、测试编排或 CI 工作流（路径见 `TRAFFIC_PATHS`，与本机选测共用 `FULL_RUNNER_PATHS`），或无法比较时，`MySQL / traffic` 运行[数据库流量短窗](db-traffic.md#中断恢复与核验)。单独改动 `internal/relaygauge/` 下的 `store.go`、`http.go` 或 `codex_billing.go` 也会触发，分别覆盖连接与租约、HTTP 入口及查账路径。

`--baseline HEAD` 分别从同一提交的归档和检出目录构建，覆盖双构建路径。`check_db_traffic.py --smoke` 要求从头完成 10 个有效窗口，缺少执行、计量、业务或清理证据即失败。仅将核验通过的 Markdown 摘要写入任务汇总，不跑正式长窗或本机混合专项，不按降幅设门槛。

[批量交付](issue-check.md#批量交付)与只读联合检查由 `scripts/test_delivery_check.py` 覆盖；`scripts/test_delivery_transport.py` 模拟分页、网络重试和写后回读。`scripts/test_delivery_batch.py` 覆盖十单请求预算、证据变化和中断恢复。所有专项都只使用模拟上游。

**#468 十单验证** 运行 `python3 -I -B scripts/run_python_suite.py scripts/test_delivery_batch.py`，查看 `test_ten_issues_request_budget` 的输出。隔离 Git 仓库内的模拟 `gh` 实测从生成计划到最终复核共 100 次逻辑请求，无重试。初始化 8 次（0.387 秒）、预览 6 次（0.344 秒）、执行 86 次（3.114 秒），执行包含 30 次回读和 8 次最终复核；执行阶段 33 次 GraphQL 共请求 396 个业务对象。墙钟合计 3.845 秒，含命令启动和夹具准备。原实现仅初始化和预览已用 98 次。模拟结果低于 1–3 分钟的对照目标，不能用于推算真实网络耗时。

编排器自测不允许跳过。运行自测时按选中清单核对 `orchestrator_passed`，它只收录 unittest 实际成功的用例。关键自测缺失即失败；变更这些用例名称时，同步核对 `scripts/check_mysql_faults.py` 中的 `REQUIRED_SELF_TESTS`，保留对应行为覆盖。

`browser_accept` 另建 Python 虚拟环境，安装固定版本的 Playwright 和 Chromium，然后运行完整 `accept`；工作台页面、正式扩展包、模拟分组读取与限流、站点共享出口及配置持久化均由该 job 覆盖。两个全量任务的 JSON 报告作为短期 artifact 保存；浏览器报告必须生成，否则 job 失败。CI 不访问真实站点、在线价格或真实模型，Chromium 的外部域名请求会被验收脚本阻断。

`PR source branch is reg` 独立使用 `pull_request_target`，校验来源为同仓库 `reg` 后，按 PR 的基线和源提交查询共同祖先，确认源提交包含基线。不检出或执行 PR 代码。公开仓库的 Actions 策略仅为 `.github/workflows/main-source-branch.yml` 放行此事件。若来源检查一直显示 `Expected`，先查看 `Main source branch policy` 的启动错误；若因策略限制出现 `startup_failure`，核对放行路径并修复策略，再编辑 PR 描述触发来源复查，无需重新推送或重跑完整回归。

### 测试成本与信号

全量回归已有每用例耗时及数据库准备、清理计时，可用报告识别慢测试。优化并行度前需先用 shuffle 和 race 检查隔离性，随后在相同环境多轮比较中位数。覆盖率可以辅助发现未覆盖逻辑，但不能代替边界条件、故障注入和持久化断言。

测试矩阵审计结论已落实在上文“测试矩阵与覆盖审计”。后续如要减少重复或调整入口执行频率，应结合阶段耗时并先执行[编排器自测策略](https://github.com/zhangjianyong66/relay-gauge/issues/281)和[全量流程提速](https://github.com/zhangjianyong66/relay-gauge/issues/282)的验收要求；不得用覆盖范围相似作为删减隔离、并发或浏览器关键边界的唯一依据。

## 验收标准

- 所有日常测试经统一入口运行，实际结果与选测理由可追踪。
- 数据库用例只能连接身份核验通过的隔离实例，数据库和账号清理有前后清单复核。
- 任何非预期跳过、未执行数据库用例、子进程失败或清理失败都会导致失败状态。
- 修改范围规则时有针对性回归用例，未知范围采用保守策略。
- 快速测试、全量测试、磁盘测试和浏览器验收的能力差异清楚标示，不把跳过或手动启动服务当作通过。
