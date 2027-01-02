# 构建与部署 RelayGauge

开发验收使用[本机隔离测试环境](test-environment.md)：`./scripts/test.sh accept` 自动运行浏览器验收，`./scripts/test.sh serve` 启动临时工作台供手动调试。下文的本机和远端部署脚本操作常驻服务，不是测试入口。

## 公开仓库中的部署配置边界

个人域名、远端主机名、DNS 目标、部署目录、服务端口、证书目录、数据库名称和凭据目录属于私有部署配置，不写入仓库，统一通过 `deploy/config.example.env` 中的环境变量或私有配置文件提供。浏览器扩展下载时按当前工作台来源生成精确的 `externally_connectable` 和后台来源白名单，也可通过 `RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS` 显式指定多个来源。

## 敏感信息检查

### 每次提交前独立预检

每次准备提交（包括合并提交），先在**本次提交的工作树根目录**、与提交相同的环境中运行：

```bash
python3 -I scripts/commit_preflight.py
```

预检核对当前目录、项目入口和 Git 工作树归属（含关联工作树的反向引用），再复用[只读诊断](#只读诊断当前工作树)检查实际生效的钩子、工具和规则。它不依赖钩子触发，不安装、修复或改写配置。开发初期可以主动运行；阅读和日常测试不要求当前工作树已安装钩子。

- **退出 0**：只证明当前工作树此刻的检查通过。不保存结果，不跨提交或工作树复用。人工核对待提交文件、暂存差异和提交说明。正常提交由 `pre-commit` 扫描最终暂存内容，`commit-msg` 检查提交说明。排查问题时可手动执行 `./scripts/check-sensitive.sh staged`。推送前仍须核对全部待推送提交并执行[范围扫描](#扫描范围)。预检不拦截任意直接执行的 `git commit`。
- **非零或未完成**：暂停提交。退出 1 按下方诊断状态核对配置、组件和规则；退出 2 先核对工作树根目录、Git 登记、配置和诊断入口，排除 `GIT_DIR`、`GIT_COMMON_DIR`、`GIT_WORK_TREE`、`GIT_CONFIG` 临时覆盖。不要自动安装、修复或降级。核实原模式并经授权处理后，重新运行预检；不要公开私有配置、路径或原始日志。

### 任务分支推送检查

推送到 `task/*` 或 `integration/*` 时，项目的 `pre-push` 钩子先在当前树[只读诊断](#只读诊断当前工作树)生效的配置、钩子、工具和规则。配置冲突、规则异常或诊断未完成时停止推送。

按每条**目标引用**确定扫描范围。新建 `task/*` 取目标仓库公布的 `main`，新建 `integration/*` 取该仓库公布的 `reg`，均不使用本地跟踪引用。已有分支用 Git 提供的远端原提交。删除分支没有新增提交，不做范围扫描。混合推送逐条检查，覆盖中间版本、随后删除的内容和提交说明。无法核实基线、历史不完整或扫描失败时，整次推送停止。直接更新 `reg` 另按[紧急授权](issue-check.md#直接推送-reg)处理。

[任务推送登记](issue-check.md#本机验收与回执核对)会独立检查钩子是否生效。未安装或未生效的钩子无法拦截直接执行的 Git 命令。仍须在每次提交前独立预检，推送前人工核对全部待推送提交并主动[扫描范围](#扫描范围)。

### 安装安全钩子

用 [`task adopt` 原地建立任务分支](resource-management.md#复用已有独立工作树)时，协调树须有健康的标准钩子。目标树已安装时核对模式，未安装时按原模式安装并预检。开工检查不能替代每次提交前的独立预检。

仓库已启用 `extensions.worktreeConfig` 时，`task adopt` 新安装的钩子引用写入该树的 `config.worktree`，随树移除。未启用该扩展或手动安装时，沿用共享配置中的 `includeIf` 条件引用。项目不自动更改扩展开关。卸载命令兼容两种引用。共享引用可能在工作树移除后残留，重建同名工作树时会阻止接入。若旧引用指向的文件缺失或配置冲突，先[诊断](#只读诊断当前工作树)并核实配置归属和原模式，不自动覆盖或降级。

本地钩子按工作树独立生效，不修改全局配置。使用 Git、Bash、Python 3.9+ 和 Gitleaks 8.30.1。安装脚本在缺少 CLI 时使用 curl 和 tar 下载官方发布包，核对固定 SHA-256 后安装到 `~/.local/bin`，支持 Linux 和 macOS 的 x64/arm64。已有不同版本、钩子或配置冲突时停止，不覆盖。

```bash
# 在项目根目录选择一种安装方式
./scripts/install-security-hooks.sh             # 公共规则，启用 pre-commit、commit-msg 和 pre-push
# ./scripts/install-security-hooks.sh --private  # 公共规则 + 必需的本机私有规则
# ./scripts/install-security-hooks.sh --tool-only  # 仅安装扫描工具（不修改 Git）
```

如需私有检查，先在仓库外创建 `${XDG_CONFIG_HOME:-$HOME/.config}/relaygauge/sensitive-patterns.json`，仅本人可读写（0600）。格式为非空 JSON 字符串数组，例如 `["private-host.example.invalid"]`。只填需要拦截的非凭据标识，**不要将真实密钥或密码存成匹配规则**。按字面值检查路径、内容和提交说明；配置后缺失、损坏或权限不符都会阻止检查通过。仅在确认配置由本工具安装、没有用户改动时，才用 `./scripts/install-security-hooks.sh --uninstall` 移除当前工作树设置，保留私有文件和工具；切换模式时先卸载再安装。

#### 内置检测器数值误报

私有字面值可能与原版 Dubias 检测器 JSON 头中的数值片段重合。先核对[原版文件摘要](../.trellis/research/dubias-model-detection.md)和命中字段，确认误报并获授权后，可在私有规则文件旁创建可选的 `reviewed-detector-match.json`，沿用同样的仓库外位置、所有者和 0600 权限要求。文件内容为仅含一个小写十六进制摘要的 JSON 数组。摘要按 `SHA256(原文件 SHA256 的 32 字节原值 + 规范化后的匹配字节)` 计算。规则、位置细节和复核摘要均不得提交。

例外仅适用于 `internal/dubiaspackage/builtin/shared_detector.bin` 固定版本头中唯一出现的该段冒号及数字。改动文件、换路径或命中其他规则仍会拦截。缺少复核文件时检查所有命中，复核文件格式或权限错误时停止检查。公共规则和文件名检查始终执行。

### Codex 普通工作树自动初始化

[换机和客户端设置](agents/setup.md#codex-工作树初始化)完成后，桌面端创建工作树、CLI 启动或恢复会话共用主克隆的 `scripts/setup-worktree.py`。只处理标准非裸克隆的普通关联工作树，支持从子目录启动。主克隆、受管任务目录和已登记任务树返回 `skipped`。在普通关联工作树卸载后，后续启动仍会尝试初始化。需要保留未安装状态时，先停用对应入口。

1. 以本地 `origin/main` 为基准核对主克隆和目标树的钩子、安装器、扫描器、预检及公共规则。初始化不拉取代码。主克隆须保留可信版本的脚本和依赖。
2. 主克隆已有标准配置时沿用其模式，包括已明确使用公共模式的情形。仅当主克隆未安装时才探测本机私有规则，有有效规则就启用私有模式，没有就使用公共模式。发现私有规则异常、仅余旧版规则或孤立复核文件、已有模式冲突、自定义配置时停止，不覆盖或降级。
3. 缺少 Gitleaks 时调用上述安装器的 `--tool-only`，需要允许访问官方发布包。已有其他版本、下载受限或摘要不符时停止。首次安装前执行 `working` 扫描，通过后只在共享 Git 配置中追加当前工作树专属的 `includeIf` 引用，独立配置保存在该树的 Git 管理目录。独立预检通过才返回 `initialized`。已配置的树复核后返回 `ready`，不重复扫描整个工作区或写配置。

桌面脚本失败返回非零。会话钩子正常时静默，失败时向会话提供脱敏的 `blocked` 提示。此时可以继续开发，暂停提交和推送。未生效的 Git 钩子无法强制拦截直接执行的命令。开工检查不能替代[每次提交前独立预检](#每次提交前独立预检)。

先在目标树运行[只读诊断](#只读诊断当前工作树)。若主克隆缺少入口、版本不匹配或工具不可用，核实可信来源和原模式，处理原因后重新启动会话。若提示写入未确认，核对锁归属与共享配置中对应的条件引用。中断后的 `missing-reference` 表示独立文件未登记，删除后同名重建也可能留下 `missing-file`。保留现场，核实原配置、文件归属和其他工作树引用后人工恢复，禁止盲删锁、覆盖配置或直接重装。处理后再次预检。

### 只读诊断当前工作树

在**每个工作树根目录**、与提交相同的环境中运行 `python3 -I scripts/security_hooks.py`。它核对 Git 实际解析的钩子位置、配置来源与安装脚本格式，逐一检查 `pre-commit`（暂存内容）、`commit-msg`（提交说明）、`pre-push`（[任务与集成分支推送检查](#任务分支推送检查)和[直接推送 reg](issue-check.md#直接推送-reg)）、执行权限和扫描入口。启动钩子需要原始 `PATH` 能找到 Bash 和 Python 3，且 `HOME` 非空。仅扫描入口启动后才追加 `$HOME/.local/bin` 查找工具。不执行钩子、不改配置、不安装工具、不扫描工作区内容。仅在临时目录用合成样本验证公共规则，按扫描器原有要求校验已启用的私有规则。输出不含路径和规则原文。

- 退出 **0**：`owner=managed config=active` 且各项检查通过。`mode=public` 对应 `private=disabled`；需要私有检查时必须看到 `mode=private` 和 `private=ok`。
- 退出 **1**：未安装、异常或无法确认。`not-installed` 表示未发现安装记录，确认无既有配置后按需安装。`missing-reference`、`missing-file`、`missing-hookspath` 分别表示缺少登记、目标文件或生效路径；`broken-reference` 表示引用不匹配。`legacy` 或 `legacy-*` 提示改名前的引用或键。先核对原设置和备份，模式不明时不要按公共模式重装。
- `owner=custom` 表示自定义配置，`owner=unknown` 表示归属未证实。即使实际目录恰好是 `.githooks`，也不能据此覆盖。`overridden` 时核对配置优先级。`missing`、`not-executable`、`unexpected`、`unsafe` 分别提示缺失、无执行权限、内容不符或符号链接；`invalid` 时检查对应规则和权限。暂停提交，解决后重新诊断。
- 退出 **2**：诊断未完成，先核对 Git 工作树、配置可读性和语法。任何非零结果都不是修复授权，不要公开原始配置或工具日志。

诊断是当前环境的快照，不替代实际提交拦截测试。公共检查分别验证默认规则样本和项目七类规则（令牌、认证头、连接串、私钥头、个人目录、数据库口令、部署标识），任一探针未命中对应规则即异常。变更钩子、扫描器或规则时同步复核入口模板、`SCANNER_SHA256` 和 `PUBLIC_PROBES`。使用已安装的指定版本 Gitleaks，运行 `python3 -I scripts/test_security_hooks.py` 在临时仓库验证多工作树隔离、历史配置、异常分类和只读性。

### 预览与修复旧安全钩子

仅处理改名前安装脚本留下的完整配置：当前工作树的精确 `includeIf` 条件、旧文件和字段均符合安装格式，诊断为 `owner=legacy config=legacy`，模式可证实。**仅剩失效引用或同名文件不能证明原模式**；文件缺失、来源不明、自定义钩子、目标已存在、其他工作树引用同一目标或组件异常时停止。先从可信备份核实并恢复原记录，不要猜测模式或直接重装。

1. 暂停相关工作树的提交和配置编辑。用普通用户在目标工作树根目录运行 `python3 -I scripts/security_hooks.py`。私有模式须在仓库外保留旧规则，并由本人先将副本放在新配置目录：`${XDG_CONFIG_HOME:-$HOME/.config}` 下的 `modelcheck` 和 `relaygauge` 子目录中各有一份 `sensitive-patterns.json`。两份都须满足上述安全要求，解析后的 JSON 数组逐项相同，顺序或大小写变化均拒绝迁移。修复不复制、改写或删除规则，不改变日常扫描的大小写处理。
2. 运行 `python3 -I scripts/repair_security_hooks.py preview`。只读核对原模式、影响范围和 `plan=` 后的摘要。若模式不符，请停止。不要公开摘要、配置或备份。
3. **只有明确授权本次变更后**，在同一环境运行 `python3 -I scripts/repair_security_hooks.py apply <预览摘要>`（用摘要替换整个占位符）。持有共享配置和新旧文件的 Git 锁后再次检查。只新建本工作树的 `relaygauge-security.config`，替换对应条件引用、移除旧文件并复诊；不修改全局配置、其他工作树的登记或钩子脚本。遇到锁冲突或预览失效时不要删锁，核实原因后重新预览。
4. 退出 **0** 表示预览成功、修复并通过复诊，或已健康无需操作；**1** 表示拒绝，**2** 表示用法或执行失败。修复后再次诊断，确认 `config=active` 且原模式不变，私有模式须有 `private=ok`。重复执行不会再写入。

变更前在仓库外的个人主目录新建 `.relaygauge-hooks-*` 私有目录（0700），保留 `config` 和 `modelcheck-security.config` 原文（0600）。共享配置可能包含其他私有设置，禁止上传。备份后、切换引用前、删除旧文件前和复诊时均复核跨工作树配置及引用归属；锁不能阻止其他工作树独立编辑配置。

持锁复诊通过是迁移提交点。在此之前失败会尝试仅撤销本次写入；锁丢失、配置被并发修改或新文件已被其他工作树引用时，不强行覆盖或删除。提交点之后才释放各锁，全部释放后才报告成功。解锁异常返回 **2**，列出异常锁及恢复状态；已提交的迁移保留，不在失锁后回滚。若提示未恢复、残留锁、临时文件残留或进程意外中断，停止提交，核对锁归属、最近备份和现场。先确认旧文件及其原权限，再逐项核对当前工作树的条件引用和新文件，**不要用整份旧 `config` 覆盖并发改动**。确认无冲突后人工恢复并重新诊断。

复验提交流程时在项目根目录运行 `python3 -I -B scripts/test_security_hooks.py`。缺少安装、配置异常或诊断无法完成时，预检要求代理停止并保留原配置。另在临时仓库预检通过后换入违规内容，核对两项提交钩子各自的拦截和合法对照。用 `python3 -I -B scripts/test_check_sensitive.py -k test_range_includes_root_removed_files_and_messages` 核对中间提交的违规文件即使随后删除仍被检出。无需真实推送。

验证迁移后的实际提交拦截用 `python3 -I -B scripts/test_security_hooks_repair.py`，仅在临时仓库用合成数据测试两项提交钩子、正常提交、并发冲突与失败回滚；不要在日常仓库试提交违规样本。

### 扫描范围

| 命令 | 范围 |
| --- | --- |
| `./scripts/check-sensitive.sh staged` | 直接读取暂存区新增和变更的完整文件，不读取未暂存版本 |
| `./scripts/check-sensitive.sh message <说明文件>` | 由 `commit-msg` 检查本次提交说明 |
| `./scripts/check-sensitive.sh working` | 检查当前受控文件及未忽略的新文件，含已跟踪的个人记录 |
| `./scripts/check-sensitive.sh range <base> <head>` | 扫描 `base..head` 每次提交涉及的新文件版本和说明，包括后来删除的内容；首次提交用 40 个零作为 base，要求完整历史 |
| `./scripts/check-sensitive.sh snapshot <目录>` | 检查目录中所有普通文件，含隐藏文件；拒绝 Git 元数据和符号链接 |

发布前从已启用私有规则的工作树运行 `snapshot` 检查候选目录，不把私有规则复制进候选。新增个人日志及索引默认忽略，既有跟踪状态不变；公开快照只保留公共工作区索引模板。单独复核图片、二进制、临时包、Issue 和 PR；扫描不能保证识别未知格式或替代人工复核。CI 只执行公共规则，不能撤回已推送的数据。

检查返回 0 表示通过、1 表示命中、2 表示工具或输入异常。输出包含规则和定位信息，不输出命中原文。异常或命中时停止提交，核实、脱敏并重新检查。真实凭据曾公开时先吊销或轮换，再单独评估历史处理。仅对已验证的公开扩展公钥、模拟请求编号及合成测试夹具使用 `scripts/reviewed-lines.json` 中的文件、规则和去除首尾空白后的单行 SHA-256 精确例外。不要对整个目录放行。可运行 `python3 -I scripts/test_check_sensitive.py` 在临时仓库验证拦截逻辑。

## 检测并发

每个服务节点启动时独立读取以下环境变量。设置后须重启该节点，非法值会阻止启动。

| 环境变量 | 范围 | 未设置时 |
| --- | --- | --- |
| `RELAYGAUGE_PELICAN_CONCURRENCY` | 整数 1–32 | 同时执行 4 个鹈鹕任务 |
| `RELAYGAUGE_FINGERPRINT_CONCURRENCY` | 整数 1–32 | 使用本节点的指纹策略并发值，初始为 2 |

同组互斥仅在本节点内生效。排队、执行进度和取消仅在受理节点可用，终态历史共库可查。重启前宜排空两类任务。异常退出后须保留原节点身份，重启时才能识别并收尾本节点的未完成记录。无法确定归属的记录保留原样。

## 构建

浏览器扩展修复须先提交并合入 `reg`，再从 `reg` 的对应提交打包测试。开发阶段的隔离验证不能替代合入后的打包测试。

在项目根目录用 Go 1.25.7 或更高版本构建 Linux amd64 可执行文件。构建前的 `full` 需要[本机回归依赖](mysql-test-environment.md#运行条件和隔离)，不含浏览器验收。仅构建时执行第二条命令。

```bash
./scripts/test.sh full
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o relaygauge ./cmd/relaygauge
```

可执行文件内置 Dubias 特征库。移除旧变量 `RELAYGAUGE_FINGERPRINT_RELEASES`，无需另装特征库；更新或回退时更换应用版本，保留各节点身份。各节点独立校验，允许不同版本并行使用。紧急停用或撤销后，其他节点可能继续使用旧版，须暂停相关检测并逐节点同步配置或重启，核对生效后再恢复接入。见[内置库构建与迁移](model-fingerprint-design.md#6-特征库准入更新和回退)。

## 质量关闭升级与回退

1. 备份旧库并在隔离库演练还原，记录作品、评审、指纹进度、操作历史和路由的数量及关联。用旧版完整表结构执行[只读影响清单](../internal/relaygauge/quality_closure_preview.sql)，核对站点、分组、身份摘要、模型、原因和证据编号。`all_configured_closed=1` 表示该模型所有已配置渠道均命中关闭。与启动加载一致，模型集合和所有首选均与旧路由 JSON 相符时才计入渠道表中的备用渠道；任一不符则所有模型只看旧路由 JSON。其余模型也须逐节点检查剩余渠道的凭据、冻结、出口和模型支持。
2. 按[首次切换要求](#多端点自动升级)停写、排空并隔离旧实例，准备部署确认，再次核对清单。首个新版节点在同一事务中写入 `quality_closures` 和一次性标记 `quality_closure_upgrade`。核对清单与有效关闭一致后再启动其余节点并开放业务。旧版仅提醒、兜底和临时放行均不豁免。未评审、疑似、已失效或明确解除的证据不回填。保留旧记录，禁止删除标记重跑或让旧实例继续写入。
3. 回退前停写、排空并隔离所有节点，做含增量的全备并验证还原。保留关闭与恢复、远端分组别名 `quality_group_aliases`、作品改判修订 `run_judgment_revisions` 和一次性标记。[请求反向转换](#服务节点与请求恢复)只撤销节点切换标记，不转换这些质量记录。旧版不能执行新版的持久关闭。先查 `SELECT COUNT(*) FROM quality_closures WHERE active=1;`，非零或无法确认就禁止启用旧版，不得为回退而解除限制。无新增业务且原备份适合旧版时，才可还原原库和原程序。

### 原地回退的质量核对

即使没有有效关闭，也要隔离旧版的业务入口，禁止评审、分组导入、检测、自动复核和恢复等后台写入。无法证明已阻断就不要启动旧程序，只在隔离副本演练。以下检查不能代替隔离，也不证明其他业务可逆。

在**本轮请求反向转换完成后、任何旧进程启动前**运行下列 Bash，`PHASE=before`。所有旧进程停止且不能重连后、**签发再升级确认前**用 `PHASE=after` 再运行一次。两次使用同一已核验目标库、客户端和时区；`QUALITY_CLIENT` 指向库外私有 MySQL 客户端配置（含目标库，不启用忽略错误），`QUALITY_AUDIT` 为本轮专用、仓库外尚不存在的私有目录路径。清单不得提交或外传。

```bash
set -eu
umask 077
: "${QUALITY_CLIENT:?}" "${QUALITY_AUDIT:?}"
case "${PHASE:?}" in
  before) mkdir -- "$QUALITY_AUDIT" ;;
  after)  test -s "$QUALITY_AUDIT/before" ;;
  *) exit 1 ;;
esac
out="$QUALITY_AUDIT/$PHASE"
test ! -e "$out"
mysql --defaults-extra-file="$QUALITY_CLIENT" --batch --raw --skip-column-names \
  < deploy/quality-rollback-check.sql > "$out.tmp"
test -s "$out.tmp"
grep -Eq '^epoch:[0-9a-f]{64}$' "$out.tmp"
mv -- "$out.tmp" "$out"
if [ "$PHASE" = after ]; then cmp -s "$QUALITY_AUDIT/before" "$out"; fi
```

[只读清单](../deploy/quality-rollback-check.sql)逐行比较库与回退轮次、分组身份和别名、路由、作品、评审与修订、指纹证据与操作、关闭与恢复。旧版在已恢复的同一作品上改为过关再改回不过关，可能只改变评审计数 `workbench_versions.reviews`，不更新改判修订。再升级时若缺失回填标记，或最近有效不过关、未解除的正式指纹异常缺少对应的关闭历史，新版会拒绝启动。它不会重放已恢复的旧证据，也不能从相同终值推断改判顺序。首次升级预览和成功启动都不能代替两次核对。

命令失败、清单为空、缺失或不同，均禁止放行旧版或签发再升级确认。保留转换前后全备和增量，在隔离库按站点、稳定身份、模型、原因、证据编号与修订核对，逐项验证恢复顺序和停转模型。只能用能保留约束的兼容版本恢复经验证的全备并回放已核实增量；无法无损转换则保持停写。不要补造基线、删除标记重跑或用旧备份覆盖新写入。

## 命名变更的升级边界

RelayGauge 的部署服务名、程序名、默认配置目录、环境变量和私有扫描规则设置均使用新名称，程序不会读取旧名称配置，也不会自动把既有服务切换到新单元。不要把新版本的 `--check`、`--deploy` 或 `--rollback` 当作旧安装的原地升级入口。已有部署需由维护者单独规划并审核服务单元、二进制路径、私有部署配置和回滚方案；本仓库没有自动迁移旧服务的入口。

复用既有数据库前，应先停止旧入口并备份数据库及私有凭据。用新程序和原 `mysql.json`、原主密钥运行 `-init-db-identity`，该操作会验证可读取的历史密文后登记新身份表；不得清除旧表或更换主密钥来绕过验证。新入口通过 `-check-db` 后再单独安排服务切换。

当前扫描器不会加载旧 `modelcheck.sensitivePatterns` 键。使用本机私有规则的维护者应先保留旧文件，按[预览与修复旧安全钩子](#预览与修复旧安全钩子)核实归属和原模式，再迁移至 `relaygauge.sensitivePatterns`。重新诊断并确认 `./scripts/check-sensitive.sh working` 的输出显示私有规则已加载。

## 使用部署脚本

本机、远端服务收到停止信号后，最多等待 3 秒让进行中的 HTTP 请求结束，随后标记服务停止并强制关闭剩余连接。服务额外等待最多 20 秒让中转请求保存结束状态，再执行数据库清理。首次升级仍按旧程序的期限停机。后台清理和启动健康检查另计，systemd 的外层停止期限保持不变。

`deploy-local.sh` 和 `deploy-ecs2.sh` 的 `--check`、`--deploy`、`--rollback` 都向标准错误输出当前阶段、各阶段耗时和总耗时（毫秒，使用 GNU date）。失败时可查看失败阶段和自动回滚耗时。ECS2 本地总耗时已包含上传和远端执行，远端另列接收解包耗时与升级脚本明细，排查时无需相加。

已配置好 Linux amd64 本地入口后，本机服务的停服、重启及版本切换统一由[本地部署脚本](../deploy/deploy-local.sh)管理。不要直接用 `systemctl` 停止或重启服务。按下表区分开发发布、主线发布、结构升级和回滚，各自的前置检查与授权仍适用。`--check` 要求当前用户的 `relaygauge.service` 和 `${RELAYGAUGE_LOCAL_TUNNEL_SERVICE}` 正在运行。部署和回滚期间保持数据库隧道运行。脚本需要 Go、Bash、curl、flock、systemctl、ss、pgrep、sha256sum 和 install，无需 sudo。

脚本从服务单元配置定位程序，并核对配置指定的数据库。程序可以安装在 `~/.local/bin/relaygauge` 等位置。部署锁、临时构建目录和旧程序留存副本放在程序所在目录。

先复制 `deploy/config.example.env` 到私有配置文件（例如 `$XDG_CONFIG_HOME/relaygauge/deploy.env`）并填写远端主机、域名、目录、端口、证书目录和凭据目录。脚本以 Bash 加载该文件，请仅使用自己控制的文件并限制读取权限。无配置文件时也可直接导出同名环境变量；两者同时存在时以文件中的赋值为准。配置文件不应提交到仓库。可用 `RELAYGAUGE_DEPLOY_CONFIG` 指定其他路径。手动执行下文引用变量的命令前，先运行 `source deploy/load-config.sh`。

远端打包使用 `RELAYGAUGE_REMOTE_WORK_ROOT` 指定已存在的绝对目录，路径各段仅用英文字母、数字、点、下划线、加号或短横线，不含 `.` 或 `..` 相对路径段。

本机脚本使用 `RELAYGAUGE_LOCAL_PORT` 和 `RELAYGAUGE_LOCAL_TUNNEL_SERVICE` 核对端口及依赖服务。在项目根目录运行 `./deploy/deploy-local.sh --help`（或 `-h`）可查看说明，无需部署配置。每次只选一项，不要按表格顺序全部执行。

| 选项 | 什么时候用 | 对服务的影响 |
| --- | --- | --- |
| `--check` | 发布前检查环境、数据库身份、服务健康和回滚来源 | 不替换程序，不重启 |
| `--deploy` | 发布当前工作区版本 | 直接重启，有安全回滚版本时才尝试自动回滚 |
| `--deploy-main SHA` | 从指定的 `main` 合并 SHA 发布 | 先拒绝 `reg`、任务分支、游离 HEAD、脏工作区或 SHA 不一致，再按 `--deploy` 发布 |
| `--upgrade` | 执行本机数据库结构升级并安装新版 | 需确认全库旧写入者已隔离、排空且备份已验证；失败时保持服务停止 |
| `--rollback` | 新版有问题，需要切回已校验的安全版本 | 换回程序并重启，不还原数据库 |

日常发布只需执行：

```bash
./deploy/deploy-local.sh --check && ./deploy/deploy-local.sh --deploy
```

### 本机部署确认

`--deploy` 构建当前工作区，包含未提交的改动。本机部署和手动回滚通过校验后直接重启服务，不检查或等待在途中转请求。正在处理的请求可能中断。旧配置 `RELAYGAUGE_LOCAL_DRAIN_SECONDS` 不再生效。脚本仍会确认旧进程和端口已释放，并检查启动后的服务和登录页。服务收到停止信号后的 HTTP 收尾和请求状态保存期限不变。涉及数据库迁移时仍须另行安排备份、隔离和任务排空。

任务独立合入 `main` 后，父工单发布使用实际合并 SHA 的干净 `main` 工作树。先检出该 SHA 所在的 `main` 分支并确认无改动，再执行 `./deploy/deploy-local.sh --deploy-main <完整合并SHA>`。该入口会直接获取远端 `origin/main` 并确认指定 SHA 位于其历史中；还需通过已登录的 `gh` 只读核对同仓库 `reg` 或 `task/<issue>` 到 `main` 的唯一已合并 PR，其实际合并 SHA 必须完全一致。仅为历史祖先、记录不唯一或远端不可核实时拒绝部署。它也不会接受 `reg` 检出、`task/<issue>` 工作树、游离 HEAD、脏工作区或不同提交；部署后仍需按本节的健康检查核实实际运行版本。普通 `--deploy` 保留给本机开发发布，不构成父工单的 main 部署证据。

`--deploy-main` 另需 Python 3、Git 和已登录的 GitHub CLI。核验远端主线、查询仓库和查询关联 PR 分别使用一次只读网络预算。每次读取及其全部分页合计最多 60 秒，包含退避时间。仅明确的瞬时网络故障（例如连接重置、EOF 或网关暂时不可用）可额外重试两次，依次等待 0.25 秒和 0.5 秒。分页失败只重读失败页。网络读取结束后及构建和交互确认结束后，脚本都会重新核对本地工作树与指定提交。

脚本核对 Git 地址重写后唯一的 `origin` 拉取地址所指的仓库名与 `gh` 返回的仓库名，支持 github.com 标准 HTTPS 和 Git SSH 地址。自定义主机、不能识别的地址或仓库不一致均停止。

来源核验失败时，脚本在停服前退出，仅报告失败阶段、原因类别和建议操作。权限不足、限流、版本变化、证据缺失或不唯一、数据异常和未知错误直接阻断。按提示核对后再发起发布，不要改用 `--deploy` 绕过检查。网络恢复不会重复构建、部署、停服或重启。候选失败后仍按原有条件执行安全回滚和健康检查。

没有安全回滚版本时，`--check` 会提示风险，仅本机 `--deploy` 允许交互确认后继续。按回车、输入非 `y`/`Y` 或没有交互终端都会在停服前退出。若确认继续后新版启动或健康检查失败，脚本会尝试停服并报错，须人工修复后重新部署。手动 `--rollback` 始终要求安全版本。要保留自动回滚能力，先按[回滚手册](billing-upgrade.md)准备安全版本。

### 本机数据库升级

使用 MySQL 8.0 或 8.4 的 `mysql` 客户端。首次升级和续跑均先离线核验客户端，预检查询、各阶段 DDL 和复核共用同一客户端及私有配置。脚本通过 `env -i` 清除继承的连接设置，将主目录和 `MYSQL_TEST_LOGIN_FILE` 指向无法加载登录文件的位置，8.4 还会核验并使用 `--no-login-paths`。请在迁移配置中写全连接参数，文件路径使用绝对路径。迁移配置须为独立文件，不能通过 `!include` 或 `!includedir` 引入其他配置。升级在私有构建目录中保存本轮使用的 0600 副本，退出时随目录清理。期间轮换原文件会在下次运行时生效。

若提示无法确认登录文件隔离，检查 `PATH` 中的客户端版本、安装完整性及系统的 `/dev/null` 设备。脚本在停服和 DDL 前拒绝继续，不回退到用户登录配置。若续跑时隔离、目标身份或授权核验失败，保留原升级标记和停服状态，核对原目标和已提交的结构变更，修复原因后重新执行同一命令。不要删除标记或直接启动旧版。

将私有配置中的 `RELAYGAUGE_DB_MIGRATION_CNF` 指向仓库外权限为 `0600` 的独立迁移账号 MySQL 客户端配置（`[client]`，包含连接方式、用户及凭据）。不要复制应用账号或给它追加 `ALTER`。脚本在确认和停服前只读核对当前账号的直接库级授权。预检需要 `SELECT`，扩表或改列需要 `ALTER, CREATE, INSERT`，旧排名退役或旧日统计升级另需 `UPDATE`，旧排名退役还需 `TRIGGER`。此检查不能保证执行时权限、锁或磁盘条件不变。

先在目标服务器执行 `SELECT @@GLOBAL.partial_revokes;`。以只需升级请求表的合成库 `example_database` 为例，由管理员按结果选用一行，替换示例库名和迁移账号。脚本不会修改服务器设置或自动授权。

```sql
-- 0 (OFF) 时分别用 \_ 和 \% 匹配字面下划线和百分号
GRANT SELECT, ALTER, CREATE, INSERT ON `example\_database`.* TO 'example_migrator'@'localhost';
-- 1 (ON) 时直接写字面库名
GRANT SELECT, ALTER, CREATE, INSERT ON `example_database`.* TO 'example_migrator'@'localhost';
```

若提示缺少直接库级权限，在私有连接中用 `SELECT CURRENT_USER(), DATABASE();` 和 `SHOW GRANTS;` 核对实际账号、库名和转义，按本轮步骤补齐缺项。覆盖多库的通配授权、相似库或其他库的授权、全局、表级或角色授权均不能替代。首次预检失败时脚本不会停服或执行 DDL。续跑也会重新核验身份和权限，拒绝时保留原标记，保持服务停止。若首次切换确认已过期，先核实原文件来源并移至私有备份，重新确认备份、隔离和排空，不直接修改有效期。然后执行：

```bash
./deploy/deploy-local.sh --upgrade
```

脚本会构建并核验候选程序、核对迁移账号连接的 MySQL 服务器和数据库身份、预检三项旧结构，要求交互确认已验证备份且**全部旧版本写入节点已阻断并排空**，然后受控停止本机服务，按需执行请求表、旧排名和日统计 DDL，复核结构后安装并健康检查新版。首次切换时，私有配置目录必须已有权限严格为 `0600` 且与数据库身份相符的 `endpoint-upgrade.json`；脚本只校验外部准备的短期确认，不代替控制方签发或伪造隔离、停写、排空证明。已完成切换的数据库则核对现有标记。

迁移账号凭据只从 `RELAYGAUGE_DB_MIGRATION_CNF` 读取，不进入仓库或命令输出。普通 `--deploy` 不使用此账号。DDL 失败时本机服务保持停止；脚本会留下仅含目标数据库 ID 的本地升级状态标记，后续再次执行 `--upgrade` 可核对现场并续做未完成的结构步骤。健康检查失败也不会自动启动旧版。由于 DDL 已提交，不能只换回旧二进制；必须先恢复经验证的兼容数据库备份，再考虑旧版。此入口不自动创建数据库备份。

### 多端点自动升级

新库只有库身份表时免确认。只要还存在其他表或视图（包括空的站点表、节点断点或防重表），首次切换到独立节点版本就须提供部署确认，**即使多端点已激活或冻结**。`-init-db-identity`、`-check-db` 不执行切换。仅凭库内没有活动行，不能证明内存队列已排空。排空检测任务须包括各节点尚未入队的自动检测和待复核需求。

1. 核对节点清单，阻断所有入口及后台的新写，逐节点排空中转、检测、同步、探测和其他在途工作。停齐旧进程，禁用旧调度、自动拉起和重新接入，保持隔离。备份全库及私有配置并演练恢复，完成[请求扩列](#服务节点与请求恢复)和[旧排名退役](#分组排名可选迁移)。不要混跑新旧程序。
2. 只在指定迁移节点的私有配置目录原子放置短期 `endpoint-upgrade.json`（普通文件，权限 `0600`，不覆盖已有文件）。JSON 字段：`database_id` 与已核实的 `expected_target.database_id` 一致；`nodes` 为全部预期的持久 `node-id` 字符串数组，不重复，须包含本机和配置的全部节点；`old_fenced`、`writes_blocked`、`drained` 均为 `true`；`expires` 为一小时内的 RFC 3339 到期时间。使用只读凭据目录时须临时映射该文件。通用部署脚本不签发确认。
   - 首次升级省略 `rollback_epoch`。执行过请求反向转换的库，须从目标库执行 `SELECT epoch FROM independent_cutover_epoch WHERE id=1`，将返回的 32 位小写十六进制字符串写入 `rollback_epoch`。
   - 每次回退都会更换轮次，不接受旧文件；同轮启动失败后，仅当隔离、停写和排空仍成立且文件未过期时可重试。整库恢复也会还原轮次，必须撤销旧文件及映射，重新核对目标、备份完整性和隔离条件。
3. 先启动迁移节点，其他节点不必上线。程序串行核对切换条件，缺少确认或仍有明确归属的未排空记录时拒绝首次切换。完成后在 `independent_node_cutover` 记录库身份，后续启动不再需要文件。不要伪造标记、修改归属或删除活动行来绕过检查。
4. 端点激活是独立步骤。已激活或冻结的库保持原状；旧单端点库按原地址准备并在确认仍有效、数据和地址核对通过时统一激活。若仍为旧模式，查看 `endpoint.upgrade_pending` 和[迁移预览](relay-stations.md#端点迁移与程序回滚)，按提示人工处理，不后台轮询。移除确认文件及临时映射，再依次启动其他节点，核对状态、历史与配置后才恢复接入。

激活后回退至单端点程序前必须先[冻结写入并检查程序回滚](relay-stations.md#端点迁移与程序回滚)。检查有冲突时不得启用旧版，包括自动回滚目标。普通 `--deploy` 不备份、不签发确认。任何部署命令都不自动恢复数据库。

## 部署 ECS2 的 MC 入口

[部署脚本](../deploy/deploy-ecs2.sh) 通过 SSH 只管理 ECS2 主机。脚本使用 `RELAYGAUGE_REMOTE_HOST` 和 `RELAYGAUGE_REMOTE_USER` 连接远端，远端需要 root 权限。本地需要 Go、Bash、tar、sha256sum、awk 和 SSH。进入项目根目录执行以下命令。

远端部署停止应用后仅检查配置指定的应用端口与旧端口。

```bash
./deploy/deploy-ecs2.sh --check
./deploy/deploy-ecs2.sh --deploy
./deploy/deploy-ecs2.sh --rollback
```

远端可独立部署。`--deploy` 会在一次操作中停用并归档旧服务、切换至 MC 服务，并在候选检查失败时只恢复已核验的仅估算和多端点 MC 版本，不重启归档服务。`--rollback` 回退 MC 程序，同时保持当前 MC 站点布局。

如需迁移旧站点，应先核实私有配置中的服务、站点与证书，再执行升级。

候选启动失败时只尝试恢复 MC 健康版本。无法确认候选停止则拒绝替换；恢复版本未通过健康检查会尝试停止服务，停服失败须人工核实。用 `ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" journalctl -u "$RELAYGAUGE_MC_SERVICE" -n 100 --no-pager` 查看日志。

## 准备数据库配置

自部署工作台需准备独立的 MySQL 数据库，在私有配置目录中创建以下文件。临时测试工作台不复用这些配置。

| 文件 | 内容 |
| --- | --- |
| `mysql.json` | 含连接参数和预期目标 `expected_target` 的 JSON 对象，见下文。应用账户需要目标库的库级 `CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES` 权限。 |
| `access-password` | 初始化共享工作台密码时读取。首次升级时，先从持有正确初始密码的入口启动。后续在工作台修改密码。 |
| `master-key` | 32 字节随机数的十六进制编码。仅为全新数据库生成，例如使用 `openssl rand -hex 32`。 |
| `node-id` | 正常启动时自动生成的节点标识。可写的 `config-dir` 直接保存该文件；systemd 部署通过 `LoadCredential` 传入持久源文件。重启和升级时保留。 |

每个 RelayGauge 节点的 `config-dir` 应单独保存。本机部署脚本从 `relaygauge.service` 的 `-config-dir` 参数读取配置目录，并在该目录中核对数据库配置、主密钥和节点 ID。首次单独安装服务时，在启动前于 `$RELAYGAUGE_CONFIG_DIR` 创建该文件；可运行以下命令生成 16 字节随机 ID。

工作台设置中的上游代理地址和站点开关保存在共享 MySQL，并按此节点 ID 隔离。部署服务无需新增代理配置文件或 systemd 凭据。每个运行节点必须能连接自己工作台设置中填写的代理地址；升级创建的代理配置表由服务启动时初始化，数据库账户需保留上文列出的库级权限。

```bash
openssl rand -hex 16 > $RELAYGAUGE_CONFIG_DIR/node-id
chmod 600 $RELAYGAUGE_CONFIG_DIR/node-id
```

若将可写的本机配置目录复制到新节点，先从新节点的副本中删除旧 `node-id`，再启动服务以生成新标识。

```bash
rm /path/to/copied-private-config/node-id
```

systemd 服务从 `LoadCredential` 源文件读取节点 ID，不能在只读凭据目录里生成新 ID。复制 systemd 配置目录后，应先在新节点的持久源文件中生成新 ID，再启动服务。

```bash
set -euo pipefail
node_id_tmp=$(mktemp $RELAYGAUGE_CONFIG_DIR/node-id.XXXXXXXX)
openssl rand -hex 16 > "$node_id_tmp"
chmod 600 "$node_id_tmp"
mv -T "$node_id_tmp" $RELAYGAUGE_CONFIG_DIR/node-id
```

### 登记数据库身份

首次登记数据库身份时，在可信的数据库主机上用**工作台的 MySQL 账户**连到指定库，执行只读查询 `SELECT @@server_uuid, DATABASE(), CURRENT_USER();`。把这三项结果填入 `expected_target`。在该库首次登记时，用 `openssl rand -hex 16` 生成一个独立的 `database_id`。接入已有库的其他入口从原配置取得这四项预期值和原 `master-key`。保留这些值作为核对依据，修改 socket 或连接参数时沿用。

```json
{
  "unix_socket": "/path/to/db/mysql.sock",
  "database": "example_database",
  "user": "example_user",
  "password": "<数据库密码>",
  "expected_target": {
    "server_uuid": "<查询返回的服务器 UUID>",
    "database": "example_database",
    "account": "example_user@localhost",
    "database_id": "<首次登记时生成的 32 位小写十六进制值>"
  }
}
```

在独立测试库首次登记，或升级已有库并已停止旧服务时，从可信入口运行以下命令。

```bash
./relaygauge -config-dir /path/to/private-config -init-db-identity
```

登记会核对服务器、库名和授权账户，取得数据库初始化锁，用主密钥逐条核验旧库的站点 Key、分组 Key、中转站会话、待确认的 Key 及 New API 管理令牌，再写入单行数据库身份和校验密文。空库和仅含旧版明文的库以本次登记的密钥建立校验依据。重复执行会核对已有记录。备份时保留身份表、私有配置和原主密钥。

### 通过 SSH 接入已有数据库

本地通过 SSH 连接配置的远端主机时，先在可信端核实 MySQL socket 路径（可查询 `SELECT @@socket;`）。以下示例在当前用户的私有目录创建转发 socket。完成后保持此 SSH 会话运行。

```bash
install -d -m 700 "$XDG_RUNTIME_DIR/relaygauge"
ssh -NT -o ExitOnForwardFailure=yes -o StreamLocalBindMask=0177 \
  -L "$XDG_RUNTIME_DIR/relaygauge/mysql.sock:$RELAYGAUGE_REMOTE_MYSQL_SOCKET" "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}"
```

将本地 `mysql.json` 的 `unix_socket` 填为上述本地 socket 展开后的绝对路径。已有库继续使用首次登记时的 `expected_target` 和原 `master-key`。

## 核对连接并启动

在终端执行以下只读核对。已有工作台运行时也可执行。

```bash
./relaygauge -config-dir /path/to/private-config -check-db
```

Go 服务默认以 `INFO` 级别输出 JSON 结构化日志到标准错误，由 systemd 收集到 journald。可在手动启动时添加 `-log-level debug|info|warn|error` 调整级别。服务日志查询方式和字段约定见[结构化日志](logging.md)。

普通启动在同一条 MySQL 连接上执行相同核对，通过后才监听并初始化数据库。多个后端通过短时初始化锁串行执行建表、[本节点收尾](#服务节点与请求恢复)和首次切换。端点迁移另用短时独占锁，不登记节点在线状态。缺少身份记录、目标不符或无法解密校验密文时，启动日志会指明失败的核对项。

```bash
./relaygauge -listen 127.0.0.1:8769 -config-dir /path/to/private-config
```

默认从哪个工作台入口下载，扩展就只允许该入口连接。启用 `-secure-cookie` 后，从本机 HTTP 回环 IP（如 `127.0.0.1` 或 `[::1]`）下载时仍保留 HTTP 和当前端口；直接使用 TLS 或通过公网 HTTPS 反向代理下载时仍使用 HTTPS。若旧包把本机 HTTP 入口误写为 HTTPS，更新后端后请从该入口重新下载并解压覆盖原扩展目录，在浏览器扩展管理页重新加载，再刷新工作台。无需关闭 `-secure-cookie`。

如需一个扩展包支持多个工作台，在**运行工作台的进程**中设置 `RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS`（逗号分隔，包含协议和必要的端口，不允许通配符）。显式列表替代自动判断，不会自动追加下载入口。使用 systemd 时应在私有服务配置中设置，部署客户端的环境不会自动传给服务。变更后需重新下载并加载扩展，生成的 ZIP 包含配置的工作台地址，不应作为公开发布附件。

在 HTTPS 反向代理后运行时添加 `-secure-cookie`，并让反向代理保留 `Host`、覆盖 `X-Real-IP`。同一服务也通过本机 HTTP 回环入口访问时，服务会额外接受与请求 Host 完全一致的 HTTP 回环来源，并为该入口发放不带 `Secure` 的会话 Cookie；公网 HTTPS 来源仍按 `-secure-cookie` 和 `Host` 校验，并继续发放带 `Secure` 的 Cookie。其他 HTTP 来源不会因此获准。无 `Origin` 的请求沿用现有 Cookie 安全设置。分别从公网域名和本机回环地址登录，并确认各自会话可用；检查任意非回环 HTTP 来源仍被拒绝。ECS Nginx 站点应保留 `proxy_set_header Host $host;`。

## 部署配置与权限

生产部署的主机、域名、反向代理、systemd 单元、应用目录、监听端口、证书目录和数据库端点均属于私有部署配置。公开仓库只保留模板和变量名，实际值由私有 `deploy.env` 或环境变量提供；公开文档不记录实例数量、网络拓扑、真实域名、主机名、目录或端口。

部署脚本使用以下配置项渲染服务和反向代理模板，并执行健康检查、升级与回滚：

| 配置项 | 用途 |
| --- | --- |
| `RELAYGAUGE_REMOTE_HOST`、`RELAYGAUGE_REMOTE_USER` | 远端连接身份 |
| `RELAYGAUGE_MC_DOMAIN`、`RELAYGAUGE_LEGACY_DOMAIN`、`RELAYGAUGE_DNS_TARGET` | 工作台域名和 DNS 核验目标 |
| `RELAYGAUGE_MC_APP_DIR`、`RELAYGAUGE_LEGACY_APP_DIR`、`RELAYGAUGE_CONFIG_DIR` | 应用和凭据目录 |
| `RELAYGAUGE_NGINX_CONF`、`RELAYGAUGE_NGINX_SITE_DIR`、`RELAYGAUGE_CERT_DIR` | 反向代理和证书位置 |
| `RELAYGAUGE_MC_PORT`、`RELAYGAUGE_LEGACY_PORT`、`RELAYGAUGE_REMOTE_MYSQL_SOCKET` | 监听端口和数据库连接端点 |

`${RELAYGAUGE_DB_USER}@localhost` 对 `${RELAYGAUGE_DATABASE}` 使用库级 `CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES` 权限。按[本机数据库升级](#本机数据库升级)中的服务器设置精确指定库名。当前服务运行时只使用这些权限，不授予 `GRANT OPTION`、管理级权限或 `DROP`。启动和 `-check-db` 会核对所需库级权限，缺少时会在监听 HTTP 端口前给出具体缺项。

新环境或权限修复时，由管理员通过私有数据库连接执行以下授权。下面仅为示例，请替换库名和账号。示例适用于 `partial_revokes=OFF`，若为 `ON`，将库名写为 `example_database`。

```sql
GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES
ON `example\_database`.*
TO 'example_user'@'localhost';
```

核对授权范围可运行 `SHOW GRANTS FOR 'example_user'@'localhost';`。不要将数据库权限改为公网账户授权。MySQL 配置应只将 ${RELAYGAUGE_MYSQL_PORT} 和 ${RELAYGAUGE_MYSQL_X_PORT} 绑定到 `127.0.0.1`，并在云安全组中禁止公网访问这两个端口。可用 `ss -ltnp | grep -E ":(${RELAYGAUGE_MYSQL_PORT}|${RELAYGAUGE_MYSQL_X_PORT})\b"` 核对监听地址，并从外部网络探测远端公网地址。

- `stations` 保存站点配置，`station_groups` 保存分组配置，`station_group_secrets` 保存每组 API Key 的 AES-256-GCM 密文，`station_group_models` 保存分组最近一次成功查询的模型列表。
- `codex_relay_settings` 保存客户端 Key 的鉴权摘要。新版启动时自动创建 `codex_client_secret`，使用原主密钥以 AES-256-GCM 加密保存新生成、轮换或首次从旧配置导入的客户端 Key。两表应一起备份和恢复。只在新版入口生成或轮换的 Key 才会同时写入密文。 [查看客户端 Key](codex-cli.md#保存模型路由并获取-key)
- `model_settings` 保存工作台的全局默认 GPT 模型。
- `runs` 保存请求时的配置快照、时间、状态和错误信息，`run_groups` 保存分组名和倍率快照，`runs.html` 保存成功生成的完整 HTML。`run_detection` 按作品编号保存人工判断和超时标记，与作品一同备份。新版启动时自动新建 `run_generation_metrics`，按任务编号保存流式进度、耗时、正文字数、输出 Token 和失败分类，备份时一并保留。旧版可继续读写原有表，旧版受理的任务没有流式指标。
- `$RELAYGAUGE_CONFIG_DIR/` 存放 MySQL 连接配置、初始访问密码、加密主密钥和节点 ID。systemd 以只读凭据将配置文件交给服务。节点 ID 用于区分共享数据库的节点设置，与每次启动生成的运行编号分开保存。复制该目录部署新节点前，需从副本删除 `node-id`。数据库备份需要安全保存此目录，以便恢复中转站 API Key 和 New API 管理令牌。
- 各运行入口使用同一套访问控制策略，访问密码摘要和同一来源的连续失败记录保存在共享数据库。五分钟内连续输错十次后，所有入口都会限制后续尝试。通过工作台「修改访问密码」保存后，各入口的新登录均使用新密码。会话保存在各进程内，有效期 12 小时，重启的入口需要重新登录。
- 每次启动会生成独立的运行编号，`run_owners` 记录每个新任务由哪次运行受理。正常停机时，该次运行的未完成任务显示「执行实例已停止」，其他入口继续执行自己的任务。
- 不持有实例运行锁，不定时查询工作会话或其他节点的存活状态。实际操作发现工作会话丢失或数据库身份不符时安全退出，由 systemd 重新拉起，不重放结果未知的写入。下次启动只收尾持久归属为本节点的请求和检测，其他节点不等待、不接管。

### 查看服务状态与日志

在有远端 SSH 访问权限的终端运行以下命令。如需迁移，须核对旧服务是否已停用。

```bash
ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" systemctl status "$RELAYGAUGE_MC_SERVICE" --no-pager
ssh "${RELAYGAUGE_REMOTE_USER:-root}@${RELAYGAUGE_REMOTE_HOST}" journalctl -u "$RELAYGAUGE_MC_SERVICE" -n 50 --no-pager
```

### 中转趋势查询索引

新库自动在 `codex_relay_requests` 上创建 `(status, finished_at)` 索引，供实时指标和分钟明细按结束时间读取。升级已有库时，管理员可用 `SHOW INDEX FROM codex_relay_requests` 核对现有索引。如果缺少以这两列为前缀的索引，可在维护时段运行以下 SQL。

```sql
CREATE INDEX codex_relay_requests_finished ON codex_relay_requests (status, finished_at);
```

<a id="双入口升级与回退"></a>

## 共库升级与回退

保留历史账单及表结构。切换到独立节点版本时不支持新旧版本混跑，须同时核对[质量关闭升级与回退](#质量关闭升级与回退)和[首次切换要求](#多端点自动升级)。任何旧版回退说明均以[双标记安全回滚](billing-upgrade.md)为前提。

历史数据库备份恢复验证见[共库升级与回退演练](shared-database-rehearsal.md)。

### 服务节点与请求恢复

默认只显示本机活动。需要切换时，在各节点私有配置目录放置 `service-nodes.json`（普通文件，仅所有者可读，建议权限 `0600`）。填写本机和其他节点各自持久 `node-id`、显示名称及固定到该节点的 HTTPS 根地址。示例只含合成值：

```json
[
  {"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"节点 A","url":"https://a.example"},
  {"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"节点 B","url":"https://b.example"}
]
```

入口必须使用不同主机名，不能只换端口或随机分流。systemd 的只读凭据目录须在私有服务覆盖配置中另用 `LoadCredential=service-nodes.json:__RELAYGAUGE_CONFIG_DIR__/service-nodes.json` 映射该文件（替换占位符）；未启用多节点时无需配置。更新后在空闲窗口重启。缺少文件时隐藏选择器，格式不合法、缺本机或标识重复则拒绝启动。保留节点 ID，不随主机名或展示名变化而重建。

**同一持久 ID 同时只能运行一个进程。** 原节点重启前先排空并停止旧进程；复制节点时不要复制 `node-id`。此约束由部署控制方保证，数据库不会检测重复运行。丢失文件后新生成的 ID 不接管旧请求；如需保留归属，应在停机时从可信备份恢复原文件。配置了节点列表时还须核对本机条目。

新请求受理时一次插入 `codex_relay_requests`，用 `node_id` 记录持久归属；终态在同一行补齐详情、费用和估算依据。旧行的 `node_id` 为空，继续读取 `codex_relay_request_nodes` 和旧明细表，不按主机名或时间回填。若主行和旧关联的归属冲突，两端都不收尾，只在全部节点显示且不标归属；冲突活动阻止切换，应保持停写，核对原始备份和恢复批次。无可靠归属的终态仅参与全部节点历史。

首次切换或激活时，只有在确认旧版隔离、禁止新写、实际排空后，才将无可靠归属的旧活动请求、检测和旧同步断点按类型和原编号记入 `independent_legacy_activity`。保留原行和状态，不补归属、结束时间或费用。新请求的 `active`、有归属的活动行或损坏的检测快照不能据此放行。全部节点的运行中列表可能包含这些历史行，不能据此判断是否真有在途工作。保留旧进度表，新版不续作、不发布、不清理。节点间不转发凭据、不探测。

**切换写入方式前**，停止新写入、排空请求及后台任务，逐一确认所有旧入口和后台进程均已停止并隔离，不能自动重启或重新连接共享库。不能仅凭登记表或队列为空判断旧版已停。新版不持有单请求锁；新活动状态用 `active` 避开旧版的 `running` 扫描，但**不支持混跑**。按[双标记回退约束](billing-upgrade.md)准备安全版本。

1. 备份全库并在隔离库演练恢复、迁移和回退。记录请求总数、节点归属、分日统计、重试组序号和费用，抽查历史详情、排名与下钻。预留扩表和反向转换的存储、事务日志及停机时间。
2. 新库由应用建表。已有旧库由迁移账户一次执行[请求扩列](../deploy/codex-requests-upgrade.sql)，不向应用授予 ALTER。未扩列会拒绝启动。按[首次切换](#多端点自动升级)提供短期确认，保留全部旧关联表，复核上述数据后再开放新写入。
3. 回退前再次停写、排空。由原节点收尾明确归属的未完成请求，按[端点回滚检查](relay-stations.md#端点迁移与程序回滚)预检，已激活的库须先冻结。旧版不识别遗留标记，可能改写历史、发出中断通知或重新派发。只要存在 `running` / `active` 请求、运行中作品、排队或运行中指纹、待处理的旧浏览器进度，或旧共享批次非空且不能确认 `Status` 为 `completed`，即使已标记也禁止原地回退。新版节点暂停断点不属于旧共享批次，原样保留，旧版不续作。
4. 按[版本回退](#手动重算与回退)停用汇总读写，隔离并停止全部进程，备份含增量的全库。通过预检后，用严格 SQL 模式、单会话按顺序执行[请求反向转换](../deploy/codex-requests-rollback.sql)，遇错立即回滚，禁止忽略错误继续。脚本先独立检查遗留风险，再还原旧关联行、清空主行归属（保留扩展列）；同事务内将**全部节点日**置为未完成并递增版本，更新回退轮次并撤销切换标记。无需另跑日失效脚本。核对每个日版本加一、无完整日、新旧明细、归属、统计和其他模块的回退条件后方可启动安全旧版。再次升级无需重复扩列，但须重新隔离、排空并[签发当轮确认](#多端点自动升级)，按[分组排名迁移](#分组排名可选迁移)先读明细再重建和比对；离线节点的未完成日继续走明细。
5. **不能无损回退时**，保持停写和隔离，不改终态、不补归属、不删记录，不把含上述风险的原库或备份交给旧版。将含增量的转换前全备和配置恢复到独立隔离环境，用识别遗留标记的兼容独立节点版本及原节点身份核对明细、断点和未决操作；确认原进程不能重连且核验通过后，取消冻结并恢复接入。只有没有待保留的增量且原备份也经验证可安全交给旧版时，才可改用原备份和原程序。否则继续停写。

本节点检测由业务使用、任务变更、名额释放、排队期限或疑似异常复核期限唤醒。调度器不轮询其他节点或回收其任务，普通检测不会因闲置到期空测。排名改为[按原归属每日汇总](#分组排名可选迁移)，不再轮询或维护逐请求队列。官方价格由各节点按本地计划定时核查，等待时不查库。价格和缓存估算只在启动、首次收录、确认调价或手动补算时处理历史，每批最多 200 笔，满批间隔 250 毫秒。

中转请求仅在启动时收尾。开放受理和调度前，按请求 ID 顺序分批处理本节点仍为 `active`（旧行 `running`）且无结束时间的记录，每批最多 500 笔，写入时复核归属和状态并[标记服务中断](codex-cli.md#查看渠道统计)。不依据请求锁或进度推断，不重发上游。失败或超时则启动失败；排查后再次启动只处理剩余活动记录。运行期间不再按分钟扫描，终态未能保存的请求留待本节点下次启动处理。

服务中断沿用 `disconnected`，同事务标记主行 `interrupted`（旧行用 `codex_relay_interruptions`）。旧版节点会把服务中断显示为客户端断开并计入取消，升级后按新口径显示。回滚时保留标记表。

### 紧急撤权与换密

其他节点的撤权延迟没有固定上限，可能继续接受已撤销的 Key，或向旧端点发送业务内容和旧凭据。刷新历史、重新登录和看到其他节点的记录都不能确认配置已生效。

1. 暂停受影响的流量，必要时先在上游撤销旧凭据。在一个节点完成撤权、换密或停用端点，核对保存结果。
2. 逐个进入每个服务节点，在管理员菜单打开「同步配置」，核对节点标识，执行同步并确认成功时间和变更后的设置。也可逐节点重启并确认初载成功。
3. 对加载失败、提交待核实或暂时无法访问的节点保持隔离。按[节点配置与手动同步](db-traffic.md#节点配置与手动同步)排查，核实生效后再恢复流量。

### 代理配置升级检查

官方价目表启动时按需创建 `official_price_proxy_bindings` 和 `official_price_schedules`，按服务节点 ID 保存代理绑定和核查计划。`codex_daily_state` 保存受补算影响的原节点和北京时间开始日版本。保留旧 `official_price_sync_runs` 初始化标记，不再读取其中的租约或计划。共库中所有运行官方核查的服务都需升级，旧版调度器仍可能直连领取任务。升级后至少在一台在线服务上[配置核查代理](request-billing.md#官方价目表)。回退前先解除价目表绑定，避免旧版删除代理节点时触发外键限制。

节点测速会在启动时新建 `proxy_speed_results` 表，按部署入口、代理节点和测试类型保存最近结果。该表使用应用账户已有的库级建表、读写和删除权限。删除订阅或清理节点时，同一事务会清理关联测速记录。回退到旧程序时可保留该表。

VLESS 使用进程内 Xray-core v1.260206.0（MPL-2.0），无需部署额外服务或监听端口。当前仅供自用或内部部署。依赖中包括 sing v0.5.1（GPL-3.0-or-later），对外分发前需核对许可证义务。VLESS 配置沿用节点密文字段，无需新增数据库迁移。升级后刷新已有订阅即可。回退到不支持 VLESS 的版本前先解除相关绑定。

代理管理迁移保留旧版表 `station_proxy_bindings`、`station_proxy_probe_targets`、`proxy_probe_results`、`upstream_proxy_settings` 与 `station_upstream_proxy_settings`，并新增站点出站表 `station_egress_settings`。新版启动时仍会把当前节点已有的旧 HTTP 地址登记为外部代理候选。新配置只读写 `station_egress_settings`，不将旧站点绑定、开关或默认代理映射到新配置；没有出站配置行的站点按直连且探测关闭处理。此表按运行节点 ID、站点 ID 保存固定/自动模式、当前路线、配置版本、截止时间及健康快照。旧绑定表保留给旧程序回滚读取。

升级完成后，在代理管理页面核对以下项目。

- 有效的旧外部 MM/Mihomo HTTP 地址以未绑定节点显示。无法登记的旧地址需要管理员在代理管理中重新添加。
- 所有原有站点都显示为直连，旧绑定没有映射到 `station_egress_settings`；模型路由相同站点只显示一份可编辑出口，无模型路由站点仍可在折叠列表设置。
- 线路探测选中外部节点后，新 Responses、Chat Completions、指定模型检测与 `/api/models` 请求通过该节点；站点同步仍直连。自动模式另核对探测结果与同站点跨分组共享。
- 关闭探测后，当前订阅路线失效会停止新模型请求并提示不可用；开启探测时按探测结果切换或返回 503，不回退直连。
- 关闭探测后，新请求继续使用关闭前的最后实际路线；设置改变前已开始的请求继续使用开始时捕获的设置。

回退到旧版本前，解除所有新绑定并停止使用订阅节点。旧版本只能读取旧代理表和旧站点开关，不能继承 `proxy_nodes` 中的订阅节点。回退后按原版本的工作台设置核对旧代理地址和站点开关，再通过旧 MM/Mihomo HTTP 端口发起一次模型列表请求。

站点出站升级后的共库滚动兼容和旧程序读取旧绑定表的回滚演练仍需在专用隔离库执行；旧版不读取 `station_egress_settings`，因此回退会丢失新路线语义，恢复新版本前应保持旧绑定表与旧配置快照。路线事件和测速快照可随新表留存。

代理升级回退演练按 [MySQL 集成测试](mysql-test-environment.md) 使用私有临时实例，核对迁移前后的旧代理表、节点 ID、站点开关、绑定表和经受控代理访问模拟上游的请求，只记录脱敏结果。自动化测试不替代完整回退演练。涉及真实订阅或外部站点的操作须独立授权并手动执行，模型请求仍走模拟上游。

### 历史流程：回退到原 Python 版

原 Python 源码保留在项目中。Go 版首次启动会在事务内把旧版明文 API Key 加密，历史作品保持原格式。Python 版需要原明文配置。此历史流程不适用于 Go 版服务的版本回滚。

## 分组排名可选迁移

日统计表随服务初始化创建，不再安装小时汇总、逐请求队列、触发器或自动标记列。可选的是排名是否使用汇总读取，以及各节点是否自动调度。连接池、插值、压缩及独立开关见[服务连接策略](db-connections.md)。旧小时排名须离线退役，旧日统计须离线升级。

服务启动时自动创建 `codex_daily_scan_boundary`，用一行 UTC 时间记录已完成扫描的北京时间日界。旧表 `codex_daily_scan_state` 只有完成标记，无法区分扫描日期。新版保留旧表，首次启动后台任务时重新发现一次历史节点日，复用未变化的完整汇总。无需改写请求或手工迁移标记。回退时保留新表，旧版会忽略它。回退期间应关闭汇总读取，避免旧版把跨日的部分汇总当作完整日。

### 备份与升级

1. 先在独立临时 MySQL 演练。核对授权、实例和数据库身份、空间及对象归属。排空请求、后台和长事务，停止并隔离**所有**旧节点，禁止混跑或并发 DDL。做可恢复的一致备份（含请求及归属、历史费用、价格版本、旧排名表、表定义及触发器），核对行数、校验值并试恢复，留存明细排名对照。升级已有日统计时也一起备份状态、数据和时间配置。
2. 管理员核对旧版 `group_ranking_meta`、`ranking_` 前缀触发器、六张来源表的 `ranking_changed` 列及索引。若做过独立索引实验，先用原版本脚本撤销实验索引。确认完整旧安装和 INSTANT 删列支持后执行 [ranking-retire.sql](../deploy/ranking-retire.sql)。该脚本停用旧汇总、删除旧排名删除及价格触发器、移除六个标记列，保留旧辅助表供核查，不再读取。旧账单列不参与排名。部分安装按实际对象逐项核实，不要盲跑。DDL 隐式提交且需要元数据锁；会话锁等待超时设为 3 秒，遇错即停并核查已生效步骤。
3. 用有权限的管理员确认旧排名触发器和六个来源标记列均已清除。应用不需 TRIGGER 权限，启动会拒绝仍带旧来源标记的库，但不能代替管理员检查残留触发器。新库无需退役，可提前执行 [ranking-install.sql](../deploy/ranking-install.sql) 创建三张日统计表。
4. 若已有旧日表（`codex_daily_stats.model` 为 `VARBINARY(1024)`，无 `data_crc`），由管理员在停写、排空和备份后执行一次 [ranking-daily-upgrade.sql](../deploy/ranking-daily-upgrade.sql)。脚本先全量失效，再扩列为 BLOB 并增加校验列；旧片没有待补价分档，不能直接复用。普通建表脚本不升级已有表，结构不符时启动会拒绝。部分升级先核实实际结构，不要重复加列。
5. 核对结构后，保持业务入口隔离，用 `RELAYGAUGE_DB_SUMMARY_READ=0`、`RELAYGAUGE_DB_SUMMARY_WORKER=1` 启动新版各节点。任一节点的后台任务均可按原归属补齐历史日，包括其他节点和无归属终态。完整且未变化的日期会跳过，已处理的空日有一片零笔记录。无归属记录仅计入全部节点。检查任务错误和下列历史日积压。

```sql
SELECT v.start_day, COUNT(*) AS pending FROM codex_daily_state v
 LEFT JOIN codex_daily_coverage c USING(node_id,start_day)
 WHERE v.start_day < DATE(UTC_TIMESTAMP() + INTERVAL 8 HOUR)
 AND (NOT v.complete OR v.revision<>v.published_revision OR c.node_id IS NOT NULL)
 GROUP BY v.start_day;
```

积压为零不能证明有汇总。执行管理命令参数 `-check-rankings`：在同一只读快照，按全部历史终态反查完整日，核对版本、连续分片、内容校验和解码后的请求数。检查 `ranking.coverage`：至少命中一个有样本的节点日，差异为零，无归属请求单列。如无历史终态样本，命令不判通过，应在隔离库另做有样本演练。再核对 7 天、30 天、全部历史、热门模型过关路由四项 `ranking.compare` 均相等；空路由不代表覆盖有样本场景。确认后再开启排名汇总读取并重启，核对历史下钻、正常写入和性能。

### 手动重算与回退

- 登录后 GET `/api/daily-stats` 查看本节点每日时间，POST `/api/daily-stats/schedule`，JSON 如 `{"time":"00:30"}`（北京时间，默认 00:30）。到时处理昨天和待补日期，跳过未变化的完整日。时间变更仅重排本节点定时器。
- POST `/api/daily-stats/rebuild`，JSON 如 `{"from":"2026-01-01","to":"2026-01-03"}`。只允许本节点已经结束的北京时间日期，两端含，最多 366 天，按日同步提交。366 天仅为输入上限，不保证在 HTTP 写超时内完成。大批量按单日提交（`from`、`to` 相同）。超时不代表回滚；逐日查询下面的状态，缺行、未完成、版本不同、仍有部分覆盖游标（`closed_day=0`）或分片损坏时从该日重试。若当日仍有未完成的活动请求，需等其终态写入或由原节点启动收尾后重算。强制重算若无法确认是否执行过，可安全重复提交，已提交日期不受影响。

```sql
SELECT v.start_day, v.complete, v.revision=v.published_revision AS current_revision,
       c.node_id IS NULL AS closed_day,
       COUNT(p.part)>0 AND MIN(p.part)=0 AND MAX(p.part)=COUNT(p.part)-1
       AND MIN(p.parts)=COUNT(p.part) AND MAX(p.parts)=COUNT(p.part)
       AND MIN(p.data_crc=CRC32(p.data))=1 AS intact
 FROM codex_daily_state v LEFT JOIN codex_daily_stats p USING(node_id,start_day)
 LEFT JOIN codex_daily_coverage c USING(node_id,start_day)
 WHERE v.node_id='<节点编号>' AND v.start_day BETWEEN '2026-01-01' AND '2026-01-03'
 GROUP BY v.start_day,v.complete,v.revision,v.published_revision,c.node_id;
```

- **同版回退**：所有节点设置 `RELAYGAUGE_DB_SUMMARY_READ=0` 和 `RELAYGAUGE_DB_SUMMARY_WORKER=0`，重启使排名切回明细并停自动汇总，禁止手动重算。读取开关只控制排名，不禁止首页和渠道使用完整日。要让所有读者回明细，须先停写、排空、隔离全部进程并备份，核对目标后执行 [ranking-rollback.sql](../deploy/ranking-rollback.sql)，确认无完成状态，明细、配置和旧片均保留。
- **版本回退或离线改写**：切换到不维护日版本的旧写者前，必须全量失效，直到重新升级都不得重建。执行请求反向转换时脚本在同一事务内完成失效，无须另跑上项 SQL；其他离线改写按上项单独执行。若无法证明已失效且未重建，或曾手工改动历史、转移旧数据、从不完整备份恢复，必须在任何新版读写进程启动前离线全量失效。两个回退脚本均在同一会话、同一事务中失效已有状态，并在扫描界线表存在时清除其记录。若旧版曾重建汇总、旧脚本未清除界线或恢复后仍有界线，重新执行新版全量失效脚本，确认 `codex_daily_scan_boundary` 不存在或没有 `id=1` 的记录。否则无状态且无分片的历史节点日可能被跳过。保留回退期间增量，按升级流程关闭汇总读、重新发现历史并重建，待 `-check-rankings` 覆盖和对照通过后再开启汇总读。不得混跑、复用旧队列或用旧备份覆盖新增明细。另遵守[请求反向转换](#服务节点与请求恢复)及[仅估算约束](billing-upgrade.md)。隔离库合成数据的结构恢复和增量测试不替代完整备份试恢复和安全旧版演练。
