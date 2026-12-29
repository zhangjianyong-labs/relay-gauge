# GPT-6.3-Astra 能力基线与诊断

## 基线范围

新版客户端模型目录按[目录能力档位与发布门槛](https://github.com/zhangjianyong66/relay-gauge/issues/446#issuecomment-8122190419)区分模型、版本和能力组合。下文简称 Astra、Sol 时分别指 `gpt-6.3-astra`、`gpt-6.2-sol`，不是按名称后缀匹配。先看[逐模型对照](#逐模型对照)和[本轮联合验收](#本轮联合验收)，旧目录实验及夹具误通过更正另列。操作见[接入与回退](codex-cli.md#配置-gpt-63-astra-的推理强度)。

[重建脚本](../scripts/codex-catalog.py)核对 Codex CLI `rust-v0.179.0`、`rust-v0.180.0` 两份固定目录的 SHA-256。两者字节相同，不代表运行时相同。`models.json` 从 `0.180.0` 按精确 slug 和已审核字段提取；`astra.json` 单独保留原 Astra 实验。运行时使用内嵌快照，不在线取目录。来源及 Apache-2.0 许可见 [NOTICE](../internal/responses/catalog/NOTICE) 与 [LICENSE](../internal/responses/catalog/LICENSE)。升级时先审查源文件、登记项、字段及依赖差异；哈希漂移、重复或缺失模型、默认值或映射与列表不符时停止更新，不以更新版本号代替运行时验收。

Astra CLI 目录基线中，`context_window` 为 272000，`max_context_window` 为 872000。默认自动压缩阈值为工作窗口的 90%，即 244800 tokens；客户端 `config.toml` 的 `model_auto_compact_token_limit` 可覆盖此默认值（目录不下发 `auto_compact_token_limit`），RelayGauge 无法读取该本地配置。CLI 目录将稳定档和兼容档工具输出截断上限设为 10000 tokens，实验档仅对已审核 Astra CLI 版本提高为 20000 tokens。目录只在请求带有已审核的 `client_version` 时提供版本专属能力。

RelayGauge 在模型目录请求时输出 `responses.context_capabilities` 结构化诊断，分别记录工作窗口、最大窗口、客户端默认压缩阈值及工具输出上限，并标注压缩阈值属于客户端侧默认推导值。它不代表实际生效阈值，因为 CLI 本地配置可能覆盖。`.codex/hooks/session-start.py` 的 4000 字符上限只约束项目启动上下文注入；超限会在运行诊断中标记，并保留 guidelines 与 ready 段。运行中的 MCP/工具输出裁剪及自动压缩仍由 CLI 执行，服务端不能改写已经执行的裁剪过程。

Codex CLI 对未完整结束的 Responses 流会主动重连。包含顶层工具定义的 Responses 流由 RelayGauge 缓冲至 `response.completed` 再交给客户端，因此失败流中的半截工具调用不会被客户端执行。超时、断流和上游失败被转换为明确失败终态。客户端仍可能重连，但缓冲保证失败响应里的工具调用不会被执行。非工具流仍按原行为转发。代理每个入站请求只向所选上游发送一次请求，不会在状态不明时自行重放模型或工具请求。

每笔记录保存独立请求编号、RelayGauge 上游尝试数、工具调用数、工具结果数、连续性状态和失败类别。传入 `Idempotency-Key` 时，记录只保存其带客户端 Key 的 SHA-256 摘要，不记录原文。Codex CLI 没有在 Responses 请求上发送该头，但会在 `client_metadata.x-codex-turn-metadata.turn_id` 提供轮次编号。对同一轮中模型和输入完全相同的请求，RelayGauge 使用带客户端 Key 的 SHA-256 摘要作为关联组，相同组的终态请求通过事务递增尝试序号。`turn_id` 是 RelayGauge 的请求关联依据，不是 Codex 或上游定义的幂等键，也不保证请求或工具副作用只执行一次。后续请求若已包含工具调用结果，输入摘要会变化，工具历史中的调用与结果计数用于检查连续性。该关联方式覆盖相同请求输入的流重试，不把同一轮的不同模型步骤误算为重试。失败类别区分客户端取消、服务停止、上游业务错误、上游 HTTP 错误、可重试网络错误、超时、代理故障、流中断、格式错误及路由/配置错误。工具历史可能重复携带相同调用 ID，记录为恢复上下文状态，不据此拒绝请求。

### 逐模型对照

下表仅适用于**单个 `client_version=0.180.0`** 的 `stable` 和 `experimental`。按 `low → medium → high → xhigh → max → ultra → persistent` 取前 N 档，候选顺序和说明在 HTTP 与 CLI 缓存核对。最后一列是普通 Responses 请求的 `reasoning.effort`；“未声明”表示不补写映射，“—”表示没有 Ultra 选项。

| 精确 slug | N | 默认强度 | 多代理版本 | 目录映射 | Ultra 实发 |
| --- | ---: | --- | --- | --- | --- |
| `gpt-6.3-astra` | 7 | low | V2 | xhigh | xhigh |
| `gpt-6.2-sol`、`gpt-6.2-astra`、`gpt-6-astra`、`gpt-6.1-sol`、`gpt-6.1-terra` | 6 | low | V2 | xhigh | xhigh |
| `gpt-5.6-sol`、`gpt-daybreak-blue-latest` | 6 | low | V2 | 未声明 | max |
| `gpt-6-sol`、`gpt-5.6-terra`、`gpt-daybreak-red-latest` | 6 | medium | V2 | 未声明 | max |
| `gpt-6-luna` | 5 | medium | V2 | 未声明 | — |
| `gpt-5.6-luna` | 5 | medium | V1 | 未声明 | — |
| `gpt-5.5` | 4 | medium | 未声明 | 未声明 | — |

两档唯一差异是 Astra 的工具输出限额（10000 / 20000 tokens）。14 个模型均声明原图精度和详细程度，后者除 `gpt-daybreak-red-latest` 默认 `high` 外均为 `low`。13 个用 `code_mode_only`，经 `exec` 调用命令与补丁，另有 `wait`；`gpt-5.5` 直接声明 `exec_command` 和 `apply_patch`。生成器只从该模型模板删除强制使用 `multi_tool_use.parallel` 的一句；并行调用选项不等于声明了这个工具。保留相邻的并行读取和命令分隔提示。HTTP 中 `model_messages.instructions_template` 与 `base_instructions` 一致，CLI 缓存按规范模板核对。前两行的 6 个模型及 `gpt-6-sol` 保留 `node_repl_auto_review_required=true` 保护。新版只合入审核过的消息子项，不照搬整棵消息树或插件、自动审核模型、音频和实验工具能力。

| 其他条件 | 实际目录与验收边界 |
| --- | --- |
| `compatible`，任意版本 | 原精简目录、空强度列表、原窗口、限额 10000；不声明新版工具和高级模式。实测空列表不能关闭显式模式。 |
| `0.179.0` | `stable` 保留 Astra 两档（`medium`、`high`），默认强度 `high`、详细程度 `medium`，其余模型强度列表为空；`experimental` 仍为两档，不下发 `model_messages` 下的 `persistent_instructions` 和 `persistent_turn_budget`；保留其余原 Astra 实验字段和 20000 限额，原快照不变。本轮核对目录，**未复跑此 CLI**。 |
| 缺失、重复、无法识别或未审核的版本 | `stable` 和 `experimental` 均只用旧基础字段，不继承新版或旧实验。HTTP 负例通过，不是这些版本的运行时验收。 |
| 空值、未知服务档位 | 按对应客户端版本的 `stable` 处理，不绕过版本门槛。 |

### 本轮联合验收

2026-12-27 至 2026-12-28，[#449](https://github.com/zhangjianyong66/relay-gauge/issues/449) 的隔离专项证据如下。客户端用真实 `0.180.0`、新 `exec` 会话及本机模拟上游；HTTP、存储和故障注入另列。以下只覆盖列出的组合。集成前预查的 4 项 CI 成功属于原基线，不代替候选构建的全仓回归、CI 或部署验收。

1. **夹具（#450）**：写入错误、短写和截断目录负例通过。对话即使成功也可能没有可用目录；旧两档只作合成对照，不冒充新版稳定档。见下方误通过更正。
2. **来源和可见性（#451）**：离线重建的两个文件均与各自的仓库快照一致。2026-12-28 修正后复核 20 组全量 HTTP 新旧目录，仅 `0.180.0` 的稳定、实验和未知档配置以及 `0.179.0` 的实验档有差异；后者补回两个持续字段即与旧响应摘要一致。14 模型同时可见时，稳定档 `0.180.0` 未压缩正文从 5913 字节增至 590509 字节（含模板和旧指令字段），不是延迟或吞吐结论。审查修正前另做过一次同时列出 14 模型的 CLI 缓存及 5 种实发抽查，该抽查早于 5.5 模板修正。可见性、顺序、窗口、别名与缺元数据负例按目录测试核对；鉴权、路由改绑另由 `TestResponsesCodexHTTPSCatalogAndRouting` 验证，不能从缓存推断。
3. **强度（#452）**：`basic_efforts`、`ultra_efforts` 稳定档 14 ×（未设置 + 7 种显式值）共 112 组通过，逐项比对入口与模拟上游。默认 8 个 low、6 个 medium；11 个 Ultra 中 6 个 xhigh、5 个 max。`gpt-5.5` 显式 max 发 xhigh；Sol 显式 Persistent 发 low。不是 TUI 点击验收。
4. **委派与持续模式（#452、#453）**：4 个开关对照、4 个 `ultra_concurrent_agents` 组合及 `persistent_mode` 11 例通过。Astra/Sol 的 High 与 Ultra 在明确要求且模拟上游发起委派时均有两次创建、两次等待、5 笔父请求和 2 笔同时活动的子请求，结果正确归属。纯文本终态不额外创建子请求。只有 Astra 列出 Persistent；仅保留持续消息的对照和完整基础模板均命中专属指令、时钟、86400 秒预算及 43200 秒刷新配置，实发 `disabled`；没有实跑长任务或验证续期。
5. **工具与显示（#455、#456）**：`catalog_tools` 三档 42 组声明、稳定与实验 28 组独立补丁和命令闭环通过。`gpt-5.5` 渲染时省略一条任务列表提示。修正后复验确认直接及命名空间工具均未声明 `multi_tool_use.parallel`，开发者消息不再引用它；稳定与实验档其余模板完整命中。`display_preferences` 45 例通过：14 模型稳定档同图 `original`、默认和显式详细程度，兼容档 `high` 图片且不发详细程度，另有 Sol 拆字段和未审核目录对照。不验证真实视觉效果。
6. **截断、压缩与恢复（#455、#457）**：14 个稳定档补丁断流后未提前写入，恢复后只改一次。实验档 `tools` 指定断流时序通过，6 笔父请求、1 笔子请求，不能推定普遍幂等。Astra 稳定档 6 强度 × 3 详细程度的 MCP 18 例均为 2 笔请求、1 次执行。另测 `tool_truncation`（每轮含命令共 3 笔请求、1 次 MCP）：10000 → 20000 → 10000 时，同一 30000 重复词结果回传 5323 → 10655 → 5323 词，兼容档直接调用为 5323；独立内层限额下命令均回传 869 个标记词，首尾保留。词数不是 token 数。`context_compaction` 默认和本地覆盖 100000 两组分别在第 32、14 笔请求观察到缩短，未同时保留原始首尾。
7. **拒绝与审计（#454）**：`TestResponsesCodexCLI` 和 `TestResponsesCapabilityAuditMySQL` 的合成 400/422 拒绝与审计对照通过。能力拒绝保留状态和 `upstream_capability_rejected`，每笔入站只尝试所选渠道一次，未降档或重放。`reject_400`、`reject_422` 逐例核对了本次缓存、Astra 实发 `max`、中转返回的状态与错误码和 CLI 非成功退出。HTTP 反例确认：即使请求带默认强度和详细程度，普通 `input` 参数错误仍为 `upstream_error`。独立的代理恢复审计为 4 父 + 1 子（含一次断流及客户端重连），分别核对失败类别、用量与估算费用，无用量不估算。沿用原选路和计费口径，未取在线价格。
8. **双向回退（#458）**：[`profile_round_trip`](../internal/relaygauge/profile_round_trip_test.go) 在同一 Astra 客户端目录和 URL、不删缓存的 16 个新会话中通过 `experimental → stable → compatible → stable → experimental`。每轮重新取目录，核对候选、模板、持续字段、窗口和限额，并在入口与上游核对工具、委派提示、强度和详细程度，各只有 1 笔模型请求。High 跨档不变；精简档显式 Persistent 仍有内置提示、时钟和 `disabled`，清除后强度省略。Ultra 发 `medium`，强制 V2 仍有主动委派提示；改 High 只退出主动委派提示，去掉强制 V2 后 `--no-subagents` 才移除协作工具。恢复新版后复核默认 low、Ultra 与专属 Persistent。未验证旧会话热更新。
9. **发布门槛（#458）**：以上专项不等于发布通过。另核对[全仓及分阶段门槛](#质量矩阵与发布门槛)。不承诺 WebSocket、Responses Lite、远程压缩或真实供应商行为；未覆盖、跳过和失败的组合不作放行依据。

**2026-12-28 集成工作树开发回归**（非干净提交的正式验收）：审查修正后在同一份代码上串行执行，两个入口各通过编排器自测 207 项、Node 458 项、临时 MySQL 故障注入及实例、库、账号与子进程清理检查。Go 数量按报告中的测试及子测试计，不跨入口相加。

| 入口 | 实际执行结果 | 条件跳过与边界 |
| --- | --- | --- |
| `affected` | 编排器改动触发全仓选测；6 组 Python 专项共 150 项、Go 1591 项和整套浏览器验收通过 | Go 跳过 14 项：真实 CLI 5 项及下行的 9 项 |
| `full`，指定真实 CLI `0.180.0` | 离线预检及 Go 1930 项通过，含全部 5 个真实 CLI 顶层用例；未发现上述阻止推广的异常 | Go 跳过 9 项：性能基准 5、未提供历史二进制 3、未启用在线价格 1。此入口不含浏览器 |

两轮均使用模拟上游，未部署或验证线上服务。正式交付仍需针对干净候选提交重新核验。

### 历史验收与夹具更正

合成 CLI 用例使用流重连默认设置，分别让 `exec` 和 `spawn_agent` 工具调用事件后上游流中断，并要求 CLI 成功结束、请求上下文未收到半截调用、子代理只实际启动一次且父代理最终收到子代理结果。多代理用例另在 RelayGauge 已向 CLI 发出完整 `spawn_agent` 工具项后主动断开客户端连接，验证 CLI 自动重连后已启动子代理没有重复创建，且父代理随后收到子代理结果。该“只启动一次”结论仅适用于 Codex CLI `0.179.0`、合成任务和此断线时序，不构成所有重试场景的通用保证。该用例关闭请求阶段重试（`request_max_retries = 0`），没有关闭流重连。`exec` 文件副作用恰好执行一次。请求阶段合成 HTTP 503 与无工具流中断的旧用例使用显式零重试，结论只适用于对应的临时 Codex CLI 配置。审计存储的 MySQL 合成测试覆盖同一关联组中的重复终态写入去重和并发尝试编号。Astra CLI 测试确认 Codex 在该实测重试中复用同一轮次编号和请求输入，并验证失败请求与成功重试被归入同一哈希关联组；这是请求关联测试，不是客户端幂等保证。工具与多代理恢复闭环测试分别计数编辑调用、读取调用、`spawn_agent` 响应、子代理请求和父代理最终结果。

新增 `concurrent_agents` 场景连续创建两个子代理，并让合成上游在屏障处等待，确认两个子代理的模型请求同时处于活动状态。父代理分别等待两个子任务，后续请求中必须同时包含各自匹配的结果，最终才会返回合并确认。该场景覆盖多个活动子代理的并发与结果归属，不表示 CLI 会并行执行同一响应中的多个 `spawn_agent` 调用。

**2026-12-27 复核更正（Codex CLI `0.180.0`）**：`TestAstraCLI` 的 unset 和 `persistent` 子例把目录默认值从 `high` 改为 `medium`，但复制了原 `Content-Length`。正文多出 2 字节，写入失败被忽略，CLI 并未读到预期目录。旧用例观察到的字段省略和 `disabled` 不能证明有效目录下的行为。问题出在测试夹具，不是正式目录响应的长度错误。[修复后的夹具](../internal/relaygauge/cli_catalog_fixture_test.go)会移除过期长度，检查写入字节数和错误，并从本轮 CLI 缓存独立核对模型、候选顺序、说明、默认值及映射。截断负例保留了对话成功但目录未生效的情形。

在变更前有效的 Astra 两档目录下，未设置强度和显式 `persistent` 均实发 `high`；仅将默认值改为列表内的 `medium` 并正确发送目录时，两者均为 `medium`。临时补齐官方档位、默认值与多代理映射后，分别为 `low` 和 `disabled`。验收须检查写入长度、错误及客户端实际读取的目录，再比较客户端请求与模拟上游字段。`0.179.0` 本轮未复测。完整对照见[复核 Codex 默认强度与高级档位的实际请求差异](https://github.com/zhangjianyong66/relay-gauge/issues/444#issuecomment-8121648202)。

超时测试分别覆盖首字前网络等待、流式空闲、总时限和客户端断开。Codex 合成 provider 配置将流空闲容忍设为 4 分钟，高于 RelayGauge 的 3 分钟空闲时限；HTTP 集成测试通过短暂 Go `WriteTimeout` 后延迟发送 Responses 终态，确认动态写截止时间不会截断该流。

变更前，能力档位由 `RELAYGAUGE_CODEX_CAPABILITY_PROFILE` 选择：未设置及未知值回退 `stable`，`experimental` 只对已审核目录版本（0.179.0、0.180.0）补充版本专属字段，`compatible` 不声明 Astra reasoning/verbosity 能力。稳定档 HTTP 回归验证默认 high reasoning、medium verbosity；代理 HTTP 回归实际检查合成上游收到的 `reasoning.effort=high` 和 `text.verbosity=medium` 未被改写。此项证明 RelayGauge 的目录和透传行为，不证明真实 CLI 在所有设置下均发送这些字段。

实际请求以观察到的上游请求为准。客户端 `reasoning.effort`、`text.verbosity`、模型 slug、图像 detail、工具定义和工具结果回传均在合成测试上检查。RelayGauge 不替客户端补写推理强度，也不根据目录值推断上游实际使用的推理预算。

### 字段对照与回退限制（2026-12-27）

以下是变更前的临时实验，不是[当前目录](#逐模型对照)。CLI `0.180.0` 新建本地 `exec` 会话时，Astra 稳定档与兼容档都能看到 V1 代理工具，上传合成图片的 `detail` 为 `high`；实验档命中专属基础指令，使用 `exec`、`wait` 和 V2 协作工具，图片为 `original`。实验档的 V2 声明本身不代表会创建子代理。工具恢复用例显式启用了客户端 V2，文件写入走 `exec` 内命令，不是独立的 `apply_patch` 验收。

临时对照只把截断限额从 10000 改为 20000 再改回 10000。稳定档同一份 MCP 输出（30000 个重复词）回传约 5323、10657、5323 词；实验档同一份嵌套命令输出（40000 个重复词）三次均约 4411 词。词数不等于 token 数，不能把目录限额当成所有工具的实际回传量。原 `tools` 夹具生成 16000 个重复词，却仅断言少于 40000；该断言本身不能证明发生了截断。

重取旧目录后，新会话的工具、图片和默认字段可以恢复；兼容档空列表仍允许显式配置触发客户端高级模式。回退时同时核对客户端强度、强制 V2 开关与实际请求，不把恢复目录当作撤销已发请求或工具副作用。完整结果见[核对 Codex 模型指令、工具和多代理能力的生效条件与副作用](https://github.com/zhangjianyong66/relay-gauge/issues/445#issuecomment-8122009960)。以上拆字段和限额对照使用临时夹具，不包含在以下常规命令中。

## 复现命令

用已取得的固定源文件 `0.179.0.json` 和 `0.180.0.json` 离线验证快照来源和转换结果（目录路径为占位符）。不加 `--source-dir` 会联网获取源文件，不用于隔离回归：

```bash
python3 scripts/codex-catalog.py --source-dir /path/to/catalog-sources
```

运行目录与代理单元测试：

```bash
unset RELAYGAUGE_LIVE_PRICE_TEST
go test -trimpath -count=1 ./internal/responses
```

使用已安装的 Codex CLI 对 loopback 合成上游运行纯文本、推理强度、图像、工具调用、多代理及 MCP 用例：

```bash
unset RELAYGAUGE_LIVE_PRICE_TEST
RELAYGAUGE_TEST_CODEX=/path/to/codex ./scripts/test.sh full
```

使用[隔离编排入口](codex-cli.md#开发复验)做离线开关预检和后代进程清理。`cli-smoke` 仅供诊断，不能替代 `full`。核对 `TestAstraCLI/profile_round_trip`、`TestAstraCLI/catalog_tools` 和 `TestResponsesCodexCLI` 的拒绝子例。新版专项只在真实 `0.180.0` 下注册，须看见对应子例执行并通过；其他版本可能不匹配，不能只看命令退出码。将变量指向 Codex CLI 可执行文件。若 `command -v codex` 返回依赖用户环境的启动脚本，应改用它启动的实际二进制。测试使用临时 `CODEX_HOME`、合成 Key、合成图像和临时工作目录。上游 fixture 只在内存检查请求字段，不保存完整请求或响应正文。测试失败信息不打印认证值、完整请求体或工具参数。

### 历史复现记录

2026-12-23 使用 Codex CLI `0.179.0` 运行合成端到端验收。`exec` 工具事件后断流时，CLI 发起流重连，RelayGauge 缓冲失败响应，没有把工具调用暴露给 CLI；恢复完成后 CLI 成功返回预期文本，文件副作用恰好执行一次。`spawn_agent` 工具事件后断流时也观察到 CLI 重连；RelayGauge 没有暴露半截调用，恢复后的完整调用只启动一个子代理，父代理收到子代理结果并成功完成。这里关闭了请求阶段重试，流重连使用默认配置。该一次性结果仅描述此版本、任务和断线时序。Responses 包测试验证成功工具结果在完整终态后转发，重放历史状态和失败分类也单独覆盖。独立的纯文本和请求/流重试场景通过，其中请求阶段合成 HTTP 503、以及 `response.created` 后提前断流，在关闭重试时各只产生一次 Responses 请求。`TestAstraCLI/tools` 使用实验档目录，验证 `multi_agent_version=v2` 与 20000-token 截断策略被 CLI 读取；合成 16000 词工具结果回到后续请求时，开头和结尾标记均保留，并完成文件读取、图像输入和子代理闭环。新增 `context_compaction` 场景按 244800-token 默认阈值附近的合成 usage 推进会话，观察到请求上下文从约 515 KB 降至约 49 KB，说明 CLI 发生了可观测压缩。该场景也记录压缩后原始工具头尾标记未保留，提醒调用方不能把压缩视为无损证据存储。当时完整 `TestAstraCLI` 通过，曾观察到 unset 省略强度、`persistent` 发送 `disabled`；这两项没有验证目录成功送达，不作有效目录的验收依据。文档只记录本机 CLI 与合成上游观察结果，不代表其他客户端、真实模型服务商的推理预算或子代理后端表现。

2026-12-24 使用 Codex CLI `0.180.0` 重跑完整 `TestAstraCLI`。初始失败发生在版本守卫只接受 `0.179.0`，放开至已审核的 `0.179.0`/`0.180.0` 后发现工具场景还将目录请求的 `client_version` 固定断言为 `0.179.0`；改为要求目录请求版本与运行 CLI 的 `--version` 一致，并将版本门槛改为 CLI `0.179.0` 或更新版本后，完整测试通过。`0.180.0` 的合成上游分别观察到组合场景中的用户指令和图像输入、工具调用与工具结果回传、文件写入/读取副作用、子代理结果及最终 `parent-ok`；目录声明 `multi_agent_version=v2` 且工具截断上限为 20000。此记录只表示本机 CLI 与合成上游的端到端结果，不外推到真实上游。测试接受 `0.179.0` 及以上的 CLI，但更高版本仍须实际通过目录能力、请求闭环和副作用断言；版本号本身不代表已具备多代理能力。

## 质量矩阵与发布门槛

本次按[联合验收](#本轮联合验收)核对实际执行项，再在隔离环境清除 `RELAYGAUGE_LIVE_PRICE_TEST`，运行 `./scripts/test.sh affected` 和显式指定真实 CLI `0.180.0` 的 `RELAYGAUGE_TEST_CODEX=/path/to/codex-binary ./scripts/test.sh full`。逐项记录跳过原因；`full` 不含浏览器。意外能力拒绝、重复副作用、结果错配、无法解释的额外请求或审计缺失都阻止相关组合推广。变更前的 CI 或历史回归不能替代本次结果。

**以下为变更前的历史质量矩阵和耗时记录。** 矩阵按客户端/服务端责任拆分为可复现的正交场景，而不是对所有参数做无意义的笛卡尔积。CLI 实测使用合成 Key、临时 `CODEX_HOME`、loopback RelayGauge 与内存模拟上游；HTTP/存储回归使用合成请求及私有临时数据库。ECS2 环境不再属于项目验收范围；普通 CI 和本机验收不依赖真实上游凭据或部署服务。

| 维度 | 覆盖与观察点 | 验收结果/边界 |
| --- | --- | --- |
| reasoning | `low`、`medium`、`high`、`xhigh`、`max`、`ultra`、`persistent`、unset；在上游捕获字段 | CLI `0.180.0` 配合原始稳定目录：显式 `low`、`medium`、`high` 原样发送，其余五项均发送 `high`。旧夹具两项误通过见上文复核更正。 |
| verbosity/profile | stable 的 high/medium 默认值、compatibility 元数据和 experimental 版本专属字段；检查请求透传 | stable 为默认值；实验档不是目录默认值，必须由运维显式设置。CLI 稳定档 MCP 组合覆盖三档显式 verbosity；兼容档在本轮对照中即使显式配置 high 也不发送该字段。 |
| 上下文/工具输出 | 272k 工作窗口、872k 最大窗口、244.8k 默认压缩阈值；240k/248k 使用量边界；稳定/实验档工具输出截断 | CLI 实际读取并断言目录窗口为 272000/872000。合成 usage 从 240000 跨至 248000 后在下一次请求观察到压缩，Request body 从 1,245,151 bytes 降至 48,657 bytes。稳定档 MCP 30,000 个重复词被截断至约 5,323 个并保留首尾标记；实验档长期用例验证首尾标记；40,000 个重复词的截断验证见上方临时对照。未实际生成接近 872k-token 的请求体，因此最大窗口仅验收目录声明，不外推容量边界。压缩可能丢弃原始工具证据。 |
| 空闲/总时限 | 延迟首字、超过空闲时限、达到总时限、客户端取消、正常长流 | RelayGauge 默认 3 分钟空闲、30 分钟总时限；CLI provider 示例设置 4 分钟空闲容忍；覆盖 HTTP 写截止动态重置。每类异常保留不同错误类别。 |
| 重试/副作用 | 请求阶段 503、流中断、工具和多代理断线恢复；检查请求次数、工具调用及文件写入 | 请求阶段重试按场景设零；工具流在完整成功终态前缓冲。已测指定断线时序下文件副作用和子代理仅执行一次，不外推为普遍幂等保证。 |
| MCP | 本地 stdio MCP fixture 被目录发现、工具调用及返回结果回到后续 Responses 请求 | CLI `0.180.0` 下 6 种显式 reasoning × 3 种 verbosity（low/medium/high）共 18 组组合全部通过；每组 Responses 请求 2 次，MCP fixture 执行计数文件验证恰好调用 1 次，结果仅回传一次并闭环。`persistent` 另由独立 reasoning 子用例覆盖。MCP fixture 每次产生 30,000 个重复词，稳定档实测将其截短至约 5,323 个并回传首尾标记。仅证明该本地 fixture 和调用时序。 |
| 失败归因 | 上游业务失败/HTTP 错误、网络中断、空闲/总时限、客户端取消、格式/路由配置错误 | 日志/记录提供失败类别；不记录完整请求、认证头或真实业务数据。 |

MCP 场景的计时从临时 CLI 子进程启动开始，到模拟上游首个 SSE 事件完成写入并 Flush 为“上游首事件延迟”；它不是 CLI 可见文本的 TTFT。“完整耗时”到 CLI 子进程退出；“最大空闲间隔”是 fixture 首个工具事件 Flush 后到完成事件写入前的间隔。2026-12-24 在 CLI `0.180.0` 的 18 组 MCP 组合全部通过。并发本机运行中，上游首事件 Flush 延迟约 208–360 ms、上游首文本事件 Flush 延迟约 288–394 ms、完整 CLI 耗时约 282–412 ms、最大事件间隔约 25.0–25.7 ms；每组 2 次 Responses 请求，fixture 执行计数均为 1。首文本时间是上游合成 SSE 首个 assistant 文本事件的 Flush 时间，不是客户端可见 TTFT；这些均为本机合成 fixture 的诊断值，不是生产 SLA。长流时限按独立延迟测试场景验收，不通过缩短到毫秒级推断分钟级行为。 同日完整 `TestAstraCLI`（含 reasoning 档位、组合工具、多代理、压缩和 MCP）通过；全仓 `RELAYGAUGE_TEST_CODEX="/path/to/codex-binary" ./scripts/test.sh full --parallel 4 --shuffle` 在 Node.js 24 运行 Codex CLI `0.180.0` 的环境中通过，Node 314 项、Go 912 项通过，6 项按需跳过；全量测试 195.99 秒。tmpfs 无法启动 MySQL，测试脚本回退至私有磁盘临时实例并确认清理。该全仓回归不含浏览器；真实 CLI 验收使用合成上游，不依赖外部部署环境。

分阶段发布与快速回退：

1. **基线/开发**：保留 stable 默认；在本机隔离环境跑目录、代理、CLI 合成矩阵及 `./scripts/test.sh full`。任一关键工具副作用、结果连续性、鉴权隔离、成本记录或错误分类断言失败，不进入下一阶段。
2. **限定观察**：在明确授权且隔离的真实部署范围内，先只启用 stable；按请求编号汇总成功率、首事件/首字、完整耗时、最大空闲间隔、截断/压缩、重复副作用及失败分类。以同一环境的既有基线比较，不将本机合成毫秒数作为生产阈值。实际部署观察属于独立工作，须另行明确授权和隔离范围。
3. **扩大 stable**：只有关键场景通过且无安全、隔离、重复副作用或账单可追踪性回归时，继续扩大 stable 使用范围。experimental 始终显式启用，不随目录声明或版本号自动推广。
4. **回退**：按[恢复目录和退出高级模式](codex-cli.md#排障恢复目录和退出高级模式)分别操作。实验档退稳定档，稳定档退精简档；精确恢复旧稳定行为需恢复已知稳定构建。重新取目录并开新会话，另查显式强度和强制 V2。不重放状态不明的工具请求。失败请求按请求编号检查分类，勿导出凭据、Cookie、完整请求体或用户数据。

## 失败归因

| 观察点 | 诊断结论 |
| --- | --- |
| Codex 发给 RelayGauge 的模型或能力字段与配置预期不同 | 先核对实际版本、目录响应和本轮缓存，再看显式配置、强度映射与客户端归一化。内置目录只是对照。 |
| RelayGauge 收到字段正确，但合成上游收到字段缺失或改变 | RelayGauge 转发问题。对照入口与上游 fixture 观察到的脱敏字段。 |
| 合成上游返回 `response.failed` 或 HTTP 错误 | 上游拒绝。记录终态类别与状态码，不保存错误正文。 |
| 响应流在成功终态前关闭 | 网络/流中断或上游未完成。结合服务端请求状态区分客户端断开与上游提前结束。 |
| 无响应数据达到配置的空闲时限，或请求达到总时限 | RelayGauge 超时。请求记录分别标记空闲超时或总时限超时；已经开始的 SSE 响应会追加相应的 `event: error`，客户端取消不伪装为超时。 |

合成验收可以验证客户端与 RelayGauge 的协议行为，无法证明真实供应商最终采用的模型版本、推理预算、工具执行策略或服务端上下文窗口。若真实上游拒绝或返回不同能力，使用同一请求编号核对 RelayGauge 请求记录中的模型、推理强度、状态、终态和错误类别；不要导出凭据、Cookie、完整认证头、请求正文或真实业务数据。
