# Codex CLI 自定义服务协议核实

## 当前结论

- **2026-12-27 已实现，隔离验证**：对精确的 `client_version=0.180.0`，默认 `stable` 和显式 `experimental` 按固定目录为 14 个已登记 GPT 文本模型提供各自的思考强度（Reasoning Effort）、默认值、代理配置、指令与配套工具、原图精度和详细程度。只补充已有可见路由。`gpt-6.3-astra` 七档、`gpt-6.2-sol` 六档，均默认 `low`。客户端决定如何解释显式配置；中转不替用户调整强度，也不在上游明确拒绝能力字段时降档或重放。见[开发规格](https://github.com/zhangjianyong66/relay-gauge/issues/449)、[决策依据](https://github.com/zhangjianyong66/relay-gauge/issues/446#issuecomment-8122190419)和[目录实现](../../internal/responses/model_capabilities.go)。
- **版本和回退**：以上版本的试验档只把 Astra 工具输出限制从 10000 提高到 20000 tokens。`compatible` 保留旧精简目录；旧版、缺失或未审核版本不继承这次新增能力，`0.179.0` 的 Astra 试验档仍只有两档强度，保留原试验组合中的 20000-token 限额等字段，但不再发送未列出的 Persistent 专属指令和预算。本轮只对照了旧版 HTTP 目录，没有复跑旧版 CLI。两个官方目录的字节相同不能证明运行时相同。见[接入说明](../../docs/codex-cli.md)、[目录与工具验收](../../docs/astra-capability-baseline.md)及[规划与早期证据](https://github.com/zhangjianyong66/relay-gauge/issues/443)。
- **2026-12-22 已确认**：RelayGauge 的 Responses 模型目录按 Codex CLI `rust-v0.179.0` 内置目录为精确 slug 提供 `context_window` 与 `max_context_window`。未登记模型或自定义别名不得保存为 Codex 路由；历史路由遇到缺少元数据的模型时，`GET /v1/models` 返回明确错误，不推断窗口值。
- **2026-12-22 已实现**：`gpt-6.3-astra` 返回 Codex CLI 目录值 `272000`/`872000`。目录不提供 `auto_compact_token_limit`，Codex CLI 按工作上下文窗口的 90% 推导自动压缩阈值。`0.180.0` 的本地覆盖键是 `model_auto_compact_token_limit`，服务端的诊断值不包含这项覆盖。
- **2026-12-24 已核实**：Codex CLI `rust-v0.179.0` 将 `request_max_retries` 与 `stream_max_retries` 分别定义为 HTTP 请求重试和断流后的流重连。Responses 请求中的 `turn_id` 可供 RelayGauge 关联相同轮次的相同输入，但源码没有把它定义为服务端幂等键。端到端用例中恢复后只启动一个子代理的结论仅适用于已测版本、任务和断线时序，不构成通用的仅执行一次保证。

## 思考强度（Reasoning Effort）对照依据

2026-12-27，Codex CLI `0.180.0` 隔离模拟对照：按变更前两档目录构造的 Astra 只列 `medium`、`high`，选择 `xhigh`、`max` 时请求均为 `high`；Sol 空列表仍可发送显式 `xhigh`、`max`。两者仅补齐列表与官方默认值时，Ultra 请求为 `max`，再补 `multi_agent_reasoning_effort=xhigh` 后为 `xhigh`。Astra 补齐后 Persistent 请求为 `disabled`。这验证的是请求字段，不是实际推理预算或多代理执行结果。依据：[固定目录](https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/models-manager/models.json)、[会话强度调整](https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/core/src/session/model_catalog_settings.rs)、[发送前映射](https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/protocol/src/openai_models/reasoning_effort.rs)。

已定位旧用例差异：临时夹具改写默认值却沿用旧响应长度时，目录正文未送达。修复后的夹具核对本轮 CLI 缓存，并分别检查中转入站与模拟上游。不能以目录 GET 次数或模型请求成功证明客户端采用了预期档位。见[能力基线更正](../../docs/astra-capability-baseline.md#基线范围)及[复核 Codex 默认强度与高级档位的实际请求差异](https://github.com/zhangjianyong66/relay-gauge/issues/444#issuecomment-8121648202)。

### 高级模式与回退（2026-12-27，真实 CLI 与模拟上游）

Codex CLI `0.180.0` 读取服务实际目录后，[11 个声明 Ultra 的已登记模型](../../internal/relaygauge/ultra_catalog_test.go)在各自的 V2 配置下都出现主动委派提示，其中 6 个发 `xhigh`、5 个发 `max`。早期拆字段对照中，Astra/Sol 只补强度与映射即可发 `xhigh`，但默认 V1 没有该提示；启用 V2 也会改变非 Ultra 轮次的工具与委派提示。Astra 的 Persistent 请求值 `disabled` 不反映是否携带专属指令和预算，两者能独立于代码工具模式提供。见[字段、执行和副作用对照](https://github.com/zhangjianyong66/relay-gauge/issues/445#issuecomment-8122009960)。

[Persistent 对照](../../internal/relaygauge/persistent_catalog_test.go)中，Astra 使用专属持续指令、时钟与预算提示（86400 秒，刷新间隔 43200 秒），不构成实际运行时长或费用承诺。`compatible` 是目录回退，不是客户端功能禁用。两模型在空列表下显式选 Persistent 仍出现内置持续指令和时钟；Sol 改为官方非空列表后，同一显式值因不受支持而由 CLI 调整为 `low`。检查新会话的生效配置和实际请求，不能仅检查目录或将客户端归一化误判为网关降档。

[工具对照](../../internal/relaygauge/tool_catalog_test.go)中，除 `gpt-5.5` 外的 13 个模型使用 `code_mode_only`，分别验证 `exec` 内的命令与独立文件编辑。不能用隐藏工具仍能直接执行来证明已向模型声明。核对[截断](../../internal/relaygauge/astra_truncation_test.go)时，应区分外层 `exec` 限额、嵌套命令自己的限额和历史裁剪；只调整目录可能看不到差异。上述检查不代表已部署或已验证真实上游能力。

## 早期协议核实的范围

协议核实对象是 Codex CLI 稳定版 `0.175.0`，发布于 2026-12-09。固定源码 tag `rust-v0.175.0`，提交 `e238de1bcd1053af0d24da373a37391f5dd4df63`。结论针对通过自定义 `model_provider` 使用 HTTP Responses API 的普通对话和本地工具调用。

关于 Astra 重试和多代理的补充核对使用 Codex CLI `rust-v0.179.0`，tag 对应源码提交 `def35dcf1e9d26e96d542cbe87d9db15d088cb6b`。配置定义见 [`config.schema.json`](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/core/config.schema.json)，流重连实现见 [`responses_retry.rs`](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/core/src/responses_retry.rs)，多代理子任务创建见 [`spawn.rs`](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/core/src/agent/control/spawn.rs)。

2026-12-13 在 Codex `0.177.4` 复现了常驻 `app-server` 切换地址后返回 401 的情况。同一 provider 使用 `requires_openai_auth = true` 和 `auth.json` 时，在进程运行中同时替换 `base_url` 和 `OPENAI_API_KEY`，新会话可能访问新地址却沿用旧 Key。切换前应等在途任务结束，保存两处配置后重启使用该配置的后台进程。受管进程可用 `codex app-server daemon restart`。本次未测试 `env_key` 的热更新行为。

最低可用闭环是为自定义 provider 设置 `base_url`、`wire_api = "responses"`，并通过 `env_key` 指定客户端 API Key 环境变量。CLI 对 `{base_url}/responses` 发送带 `Authorization: Bearer <key>` 的 JSON POST 请求，要求流式 HTTP 响应。普通对话以 `response.completed` 结束。工具调用还需要返回 function call 项，CLI 本地执行工具后，再发起请求并在 `input` 中带回同一 `call_id` 对应的 `function_call_output`，最终响应仍以 `response.completed` 结束。

这里的 Codex CLI 客户端 Key 是本服务的下游认证凭据。请求被接受后，服务端另行选择上游分组并用该分组凭据访问上游。New API 的实现展示了兼容入口如何认证客户端、选择渠道并转发 Responses 流。

## 固定版本的请求配置和触发条件

官方配置参考定义了自定义 provider 的 `name`、`base_url`、`env_key`、`wire_api`、`http_headers`、`query_params`、`request_max_retries`、`stream_max_retries`、`stream_idle_timeout_ms`、`model_catalog_url`、`supports_websockets`、`supports_standalone_web_search` 等配置项。基础验收配置示例：

```toml
model = "<可用模型名>"
model_provider = "relaygauge"

[model_providers.relaygauge]
name = "RelayGauge"
base_url = "https://relaygauge.example/v1"
env_key = "RELAYGAUGE_API_KEY"
wire_api = "responses"
supports_websockets = false
```

运行前在进程环境设置 `RELAYGAUGE_API_KEY`。禁用 WebSocket 使首次验收固定走 `POST /v1/responses`，不要求 Responses WebSocket 路径。HTTP API 客户端会在 `base_url` 后附加 `/responses`，并发送 `Accept: text/event-stream`。请求体 `stream` 为 `true`，含 `model`、`input`、`tools`、`tool_choice`、`parallel_tool_calls`、`reasoning`、`store`、`include`、`text` 等字段；可选项随模型和配置不同而变化。验收不应要求可选字段具有固定值。

普通的后续对话请求每轮仍向 Responses 端点发 POST，请求输入包含 CLI 维护的对话内容。若模型返回 function call，CLI 完成本地工具执行后会再提交一次 Responses 请求。可检查 `input` 中存在 `type: "function_call_output"`，`call_id` 与前次 function call 一致，并包含工具输出。服务端应依据请求的当前 `input` 和自身状态处理对话，不应假设必须依赖服务端保留的 `previous_response_id`。

模型目录请求不是普通对话的协议闭环必需项，但 CLI 的实际启动行为需区分配置：显式设置 `model_catalog_url` 时会使用该地址；对有效 HTTPS 的自定义 provider，0.175.0 默认也会将 provider 的 `/models` 作为模型目录进行刷新，并发送 `client_version` 查询参数和 provider 鉴权。HTTP 本地 fixture 不会自动启用这个 HTTPS 网关目录探测。本次本地验收使用 loopback HTTP，因而只观察到 Responses 请求。部署到 HTTPS 后，应预期可能有额外的 `GET /models?client_version=<版本>`，其 JSON 响应形如 `{ "models": [...] }`。即使显式设置 `model`，HTTPS 自定义 provider 目录刷新仍可能发生。真实 CLI 的 HTTPS 目录验收见下文。

2026-12-21 用 Codex CLI 0.179.0、独立 `CODEX_HOME` 和模拟上游对照了 `gpt-6.3-astra`。本机 HTTP 未指定目录时未观察到目录 GET，未配置强度时 CLI 发送 `low`。显式使用无默认强度的 RelayGauge 目录时，省略配置不会发送 `reasoning.effort`。无论目录档位为空还是列出 `medium`、`high`，显式配置这两档均能原样到达模拟上游。不能从空档位推断客户端丢弃参数，也不能由此判断真实模型的推理预算。见 [CLI 回归测试](../../internal/relaygauge/responses_catalog_test.go) 和 [接入说明](../../docs/codex-cli.md#配置-gpt-63-astra-的推理强度)。

### 上下文窗口目录字段

RelayGauge 固定依据 Codex CLI `rust-v0.179.0` 的 [models.json](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/models-manager/models.json) 登记当前可识别的精确 GPT 文本模型 slug 及上下文窗口。该版本 `gpt-6.3-astra` 的 `context_window` 为 272000，`max_context_window` 为 872000。Codex CLI 的 [ModelInfo 实现](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/protocol/src/openai_models.rs) 先用 `context_window` 作为解析后的工作窗口，缺省时才退回 `max_context_window`；`auto_compact_token_limit` 缺省时按解析窗口的 90% 推导。项目的 `truncation_policy.limit = 10000` 是另一项工具输出限制。

2026-12-22 确认：未知 slug 和自定义别名不继承相似模型的元数据。新路由在保存时拒绝未登记模型；历史路由若仍进入 `/v1/models` 则返回 `model_catalog_metadata_missing`，提示更新目录映射。Codex 官方目录增加模型后，需先核对固定版本源码并更新 RelayGauge 映射与验收用例。

远端压缩仅在 provider 能力配置为 `responses_compaction_v2` 时启用，手动或自动上下文压缩才会触发相应请求。独立网页搜索仅在启用该 provider 能力、模型声明支持，并且搜索工具进入当前运行计划时触发 `/alpha/search`。二者都不属于普通对话和本地 function tool 闭环的最低要求。Codex CLI 也支持可选的 Responses WebSocket，需显式启用 provider 的 `supports_websockets`；本次 HTTP 验收将其关闭。

## SSE 事件和完成语义

HTTP 响应应返回成功状态和 `Content-Type: text/event-stream`。事件按 SSE 帧传送，以空行分隔，每个帧的 `data` 是 JSON，JSON 的 `type` 是事件类型。CLI 使用这些事件：

- `response.created` 可提供响应标识，但基础文本闭环不依赖固定事件顺序。
- `response.output_text.delta` 提供逐步文本。完成的 assistant message 也可由 `response.output_item.done` 中的 `message` 项携带。
- `response.output_item.done` 中 `item.type = "function_call"` 的项包含 `name`、JSON 字符串 `arguments` 和 `call_id`。CLI 根据 `call_id` 把执行结果放入后续请求的 `function_call_output`。
- `response.completed` 是成功终态，通常包含最终 `response`。CLI 遇到 `response.failed` 会将其视为 API 失败。`response.incomplete` 按不完整结果处理，不得伪装成成功。
- 如果流在终态之前关闭，CLI 报告“stream closed before response.completed”。因此连接正常关闭不能替代成功终态事件。

具体 `sequence_number`、响应 ID 格式、usage 数值、delta 分块大小，以及 created、item 和 delta 事件的顺序不应成为验收约束。验收应断言信息完整、function call 标识一致、成功或失败终态明确。

## New API 源码对照

## 请求透传与鹈鹕检测仿真

2026-12-17 使用本机 Codex CLI 0.178.0 对本地 HTTP fixture 抓取请求。CLI 常见请求包含消息数组形式的 `input`、`tools`、`tool_choice`、`parallel_tool_calls`、`reasoning`、`store`、`include`、`prompt_cache_key`、`client_metadata`，并携带 `x-codex-*`、`session-id`、`thread-id`、`x-client-request-id`、`originator` 等头。具体字段与值随 CLI 版本及配置变化。

RelayGauge 的 Responses 中转保留原始请求体、查询参数和安全的非鉴权请求头，仍由服务端覆盖上游 Authorization、Content-Type 和 Accept，并排除 Cookie、Host、转发身份头及逐跳头。鹈鹕检测使用 Responses 消息数组、流式配置及动态请求 ID，模拟 CLI 请求形态；它不伪造 CLI 安装元数据、会话环境或本地工具能力。该仿真不代表 Codex CLI 完整协议兼容，也不覆盖 WebSocket、远端压缩或独立搜索端点。

2026-12-28 复核。用本机 CLI 0.180.0 在 `TestAstraCLI/high` 临时比对入口和模拟上游，业务请求的 `User-Agent` 与 `Originator` 均原样保留。此前 `df7d5ac` 验证检测消息结构时仍要求独立的来源标识。截至 `a141271`，鹈鹕生成和[模型指纹采样](../../internal/relaygauge/fingerprint_sampling.go)共用的[检测客户端](../../internal/openai/completion.go)当时都发送 `relaygauge-pelican/1`。现行标识见[流式生成与超时](../../docs/relay-stations.md#流式生成与超时)。

本次按[流式检测约定](../spec/guides/relay-detection.md#responses-流式检测2026-12-13-用户确认)对齐本地 `codex exec` 实测的 UA 产品及版本、来源和两项排除头。单次请求的客户端、会话和线程编号共用新 UUIDv7，窗口编号追加 `:0`。不复制平台后缀、轮次元数据或实验能力。模拟上游回归见 `TestDetectionRequestsUseCodexExecHeaders`。

启用自动检测后，同一站点、分组和模型的业务请求与检测可能并行发出（`TestPelicanFirstUseParallelMySQL`）。排查时按同一来源的编号比对上游日志、中转详情的「上游请求编号」和鹈鹕作品详情的「上游请求 ID」。只凭时间和模型无法判定业务请求头被改写。

本地 CLI 动态字段快照仅作兼容性参照，不应成为固定验收值。对应透传和请求结构由 `internal/responses/proxy_test.go` 与 `internal/openai/client_test.go` 覆盖。

本次对照固定 New API tag `v1.0.0-rc.52`，提交 `04dfcbb7128982d78b63a2ecb15f6d20c7305f44`。New API 在 `/v1` 路由对请求应用 `TokenAuth`，将 `POST /responses` 注册到通用 relay；Responses 的流式处理器扫描并传递 SSE 内容，在 `response.completed` 或 `response.done` 后完成流状态，并要求终态。其适配器在没有 Authorization override 时用 `Bearer <上游渠道 API Key>` 构造上游 Authorization。RelayGauge 可参考这条认证、模型路由、上游转发与流式终止路径。

New API 的该版本在标准 `/v1` 路由中注册 `POST /responses/compact` 和 Responses WebSocket 路由。它在这里对普通 `POST /responses` 流处理传递上游事件，不负责生成 Codex 客户端所需事件。此对照用于现有代理的接入点和流式处理，不等价于 Codex CLI 的完整兼容性证明。

## 本地真实 CLI 验收

以本机 `codex-cli 0.175.0` 对一次性本地 HTTP 模拟服务运行 `codex exec --ephemeral --json`。模拟服务使用独立临时 `CODEX_HOME` 和配置文件、显式模型、自定义 `env_key`、`wire_api = "responses"`、禁用 WebSocket，并把两个重试上限设为零以使请求次数可复核。测试没有访问外部模型服务。

| 场景 | 观察结果 |
|---|---|
| 普通对话 | CLI 发出 1 次 `POST /v1/responses`，接收文本 delta 和 `response.completed`，退出码为 0。 |
| 本地工具调用 | CLI 发出 2 次 `POST /v1/responses`。第一次收到 `exec_command` function call，CLI 在本机执行 `printf relaygauge-tool-ok`。第二次请求带回相同 `call_id` 的工具结果，CLI 收到最终答案并以 0 退出。 |
| 错误客户端 Key | `Authorization` 错误时 CLI 以非零退出。模拟服务统计未接受任何业务请求。 |
| 上游失败终态 | 服务返回 `response.failed` 后 CLI 以非零退出。 |
| 提前断流 | 服务在 `response.completed` 前关闭流后 CLI 以非零退出。 |

重跑条件：安装 Codex CLI 0.175.0 和 Python 3，将本文对应的配置和事件序列实现为本地 HTTP SSE fixture，设置临时 `CODEX_HOME` 与 fixture Key，按上表逐项运行两条命令。工具场景须检查第二个请求中 `function_call_output.call_id` 与第一次响应的 `function_call.call_id` 一致。由于本轮 fixture 脚本存放在临时目录而未加入仓库，重跑步骤需要根据上列场景重建 fixture，不能视为仓库内的一键脚本。

## RelayGauge 代理验收

首版接入文本模型，包含识图。验收时用真实 Codex CLI 发送截图和问题，核对支持图像输入的文本模型能根据截图内容给出正确的文字回答。该端到端场景待验证。生图模型路由、文生图、按参考图局部编辑、同一对话连续改图，以及独立客户端的 `POST /v1/images/generations` 和 `POST /v1/images/edits` 均安排在后续版本。届时按真实客户端能取得可打开的图片验收。

仓库已提供独立的 OpenAI 兼容测试上游 `cmd/test-upstream`，支持 Responses 和 Chat Completions、启动时 JSON 场景映射、`X-Test-Scenario` 单请求覆盖以及脱敏请求摘要。RelayGauge 集成测试通过注入的 loopback transport 将虚拟 HTTPS 请求映射到本机服务，不放宽生产网络限制。场景只使用合成提示词和回复，摘要不保留请求或响应正文、密钥与工具参数。启动与配置说明见 [测试上游服务](../../docs/test-upstream.md)。

仓库已通过真实 Codex CLI 0.175.0 验证以下场景。验收使用临时 MySQL 保存的导入分组和本地模拟上游，客户端实际经过 RelayGauge 的 HTTP 入口。[配置和复验命令](../../docs/codex-cli.md) · [可执行用例](../../internal/relaygauge/responses_test.go)

1. 在真实 Codex CLI 0.175.0 中设置 RelayGauge 自定义 provider 和客户端 Key，不配置目标 New API。
2. 用普通对话验证请求抵达 RelayGauge、选择预期上游分组、上游使用该组 Key，CLI 收到流式文本和成功终态。
3. 启用一个本地 `exec_command` 工具，验证两次 Responses 请求关联相同的 `call_id`，第二次请求提交执行结果，CLI 收到工具后的最终回答。
4. 用错误客户端 Key 验证请求在到达上游之前被拒绝。用 `response.failed`、`response.incomplete` 和完成终态前断流验证 CLI 看到失败。
5. 显式设置 `model_catalog_url`，验证 CLI 从 RelayGauge 的 HTTP 入口读取模型目录。

在 HTTPS 模型目录验收中，真实 Codex CLI 0.175.0 使用临时可信 CA 和客户端 Key 读取目录。CLI 首次读到两个不同分组中各自已保存路由的模型，其中一个支持图像输入。为第三个模型保存路由后，用独立 CLI 缓存再次读取，返回三个模型。测试使用隔离 MySQL 和模拟上游。模拟上游还验证了图像输入转发，以及改绑后旧流和新请求分别使用各自的分组。[HTTPS 目录和路由用例](../../internal/relaygauge/responses_catalog_test.go)

**共库配置同步更正。** 旧版双入口即时生效的结论已失效。客户端 Key 和模型路由保存后只在本节点立即生效，其他节点在手动同步成功或重启加载后采用。撤权延迟没有固定上限，详见[节点配置与手动同步](../../docs/db-traffic.md#节点配置与手动同步)及[双入口集成用例](../../internal/relaygauge/shared_credentials_integration_test.go)。

独立 API 的 `POST /v1/responses` 和 `POST /v1/chat/completions` 为每次通过入口客户端 Key 鉴权的模型调用写入独立的 `codex_relay_requests` 记录。单笔明细关联协议、处理节点、请求时的站点及分组、首字时间和上游回报的用量与费用。两种协议的流式与非流式请求共用受保护的 `/api/codex/requests`，「请求记录」展示最近 100 笔。凭据、请求体和上游回复正文均不入账。`GET /v1/models` 目录查询和鹈鹕检测不计入中转请求。 [查看单笔中转请求](../../docs/codex-cli.md#查看单笔中转请求)

首版协议定稿还约定了独立客户端的 `POST /v1/chat/completions` 流式和非流式文本对话。未知 API 路径和明确不支持参数的错误格式仍按首版协议验收。Responses WebSocket、远端上下文压缩和独立服务端网页搜索接口安排在首版之后。 [Chat Completions 接入](../../docs/codex-cli.md#使用-chat-completions)

## 常驻进程切换地址后的 401 复验

在独立 `CODEX_HOME` 下使用两个本地模拟入口，各自只接受对应的测试凭据。通过同一个 `app-server` 创建会话，首次请求成功。改写两个文件后，两个新会话的 8 次请求均到达新入口并携带旧测试凭据，全部返回 401。保持文件不变，重新启动测试进程后，新入口收到新测试凭据并返回 200。另用独立的 `codex exec` 读取工作台客户端 Key，通过本地 Responses 入口成功调用真实模型。历史 401 日志只能确认目标地址和状态码，不能确认当时发送的具体凭据。

## 来源

- OpenAI Codex 稳定版发布页，版本和发布时间 <https://github.com/openai/codex/releases/tag/rust-v0.175.0>
- OpenAI Codex 固定源码：Responses 请求结构 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/codex-api/src/common.rs>；HTTP `/responses` 和 `Accept: text/event-stream` <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/codex-api/src/endpoint/responses.rs>；SSE 解析、失败终态和缺少 completed 时的错误 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/codex-api/src/sse/responses.rs>；工具调用两次请求的模拟测试 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/core/tests/common/responses.rs>；自定义目录请求 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/model-provider/src/models_endpoint.rs>；远端压缩条件 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/core/src/tasks/compact.rs>；独立搜索端点 <https://github.com/openai/codex/blob/e238de1bcd1053af0d24da373a37391f5dd4df63/codex-rs/codex-api/src/endpoint/search.rs>。
- Codex CLI 官方配置参考 <https://developers.openai.com/codex/config-reference/>；Responses 流式指南 <https://developers.openai.com/api/docs/guides/streaming-responses>；函数调用指南 <https://developers.openai.com/api/docs/guides/function-calling/>
- New API 固定版本发布页 <https://github.com/QuantumNous/new-api/releases/tag/v1.0.0-rc.52>；`/v1` 认证、Responses 和 compact 路由 <https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/router/relay-router.go>；Responses 事件转发与终态处理 <https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/relay/channel/openai/relay_responses.go>；上游 Authorization 组装 <https://github.com/QuantumNous/new-api/blob/04dfcbb7128982d78b63a2ecb15f6d20c7305f44/relay/channel/openai/adaptor.go>
