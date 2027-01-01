# Go 原生代理协议库评估

## 当前结论

- **已确认的方向**：用户选择首期采用 Go 原生网络传输，不复用 Mihomo 核心。协议首期范围只包括经过逐项实现、许可、HTTP(S) 出站和配置映射核查的子集，其余协议后续加入。
- **2026-12-16 已确认并实现**。自用或内部部署允许进程内嵌入 Xray-core v1.260206.0（MPL-2.0，传递依赖 sing v0.5.1 为 GPL-3.0-or-later）。保留已有 HTTP、HTTPS、SOCKS5，增加 VLESS TCP、WebSocket + TLS、REALITY + Vision。纯 TCP 一并导入，首次绑定或测速前提示风险并确认。使用条件见 [代理管理](../../docs/relay-stations.md#工作台设置与上游代理)。
- **验证边界**。见 `internal/proxyprotocol/vless_test.go` 的三种本地 HTTPS 转发用例。第三方节点在线状态未逐个验证。标准 Go race 构建的 checkptr 检查在该版本 Vision 的 unsafe 指针转换中失败。

自用或内部部署的选择不覆盖对外分发许可。评估分发前须复核传递依赖及其许可。详见[候选对照与来源](archive/proxy-library-candidates.md)。
