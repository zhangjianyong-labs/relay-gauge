# Go 项目目录与包边界

## 当前结论

Go 服务已完成入口迁移和首批拆包。

- Go 命令入口已迁至 `cmd/relaygauge/`。日常运行和构建分别使用 `go run ./cmd/relaygauge` 和 `go build -o relaygauge ./cmd/relaygauge`。
- 目录迁移保留 Python 入口、Go 与 Python 共库、现有 HTTP API、命令行参数、部署配置及 `relaygauge` 产物路径。
- `web/` 和 `browser-extension/` 保留物理路径，并各自提供 Go 资源嵌入。迁移沿用现有网页 URL、扩展下载地址、ZIP 文件名及内部文件清单。
- `cmd/relaygauge` 负责命令启动，服务组装及仍共享 `store` 事务、锁和调度状态的代码归 `internal/relaygauge`。后续拆包按实际依赖、维护收益及可验证的边界单独评估。
- 根目录已跟踪的 `pelican-bicycle-*.html` 已移至 `examples/pelican-bicycle/`，文件名和内容保持不变。
- 在 `internal/relaygauge` 之外已按职责新增 `internal/openai`、`internal/responses`、`internal/relayprotocol` 和 `internal/validation`。`openai` 承接模型目录与 Chat Completions，`responses` 承接 Codex 模型目录和 SSE 转发，`relayprotocol` 承接中转站协议与上游探测，`validation` 提供共享输入校验。
- `internal/relaygauge` 承接 MySQL 存储、生成调度、中转站导入与同步编排、OAuth 和本节点站点互斥。
- [`internal/gptmodel`](../../../internal/gptmodel/) 负责 GPT 文本模型识别、筛选和选择。输入校验、默认模型配置及 HTTP 错误映射留给调用方。
- [`internal/relaytransport`](../../../internal/relaytransport/) 负责公共 HTTPS 地址校验、DNS 解析、公开 IP 拨号和默认 HTTP 传输。服务层保留错误映射及 `safeRelayTransport` 测试注入点。
- 单元测试跟随被测包。跨包流程和 MySQL 集成测试位于 `internal/relaygauge`。网页 Node 测试位于 `web/`，扩展测试位于 `browser-extension/`。进程测试从仓库根目录构建 `./cmd/relaygauge`。
- 目录迁移验收包括 Go 单测、竞态检测、静态检查、Linux amd64 构建、网页与扩展 Node 测试，以及仓库外启动二进制后的页面资源和扩展 ZIP 核对。独立 MySQL 上通过双进程共库、New API 渠道写入和旧版升级回退，真实 Codex CLI 通过文本、工具回传和 HTTPS 路由验收。复验命令见 [共库演练](../../../docs/shared-database-rehearsal.md)。
- 先确定完整目标目录、现有 Go 文件的归属和包依赖方向，再分步实施。每一步可独立构建、验收和回退。

早期保留根目录构建的限制已随入口迁移结束。[Go 服务端目录指南](https://go.dev/doc/modules/layout#server-project)
