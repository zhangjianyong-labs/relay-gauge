# RelayGauge · 模型中转与降智检测

![Go 1.25.7+](https://img.shields.io/badge/Go-1.25.7%2B-007D9C) ![MySQL](https://img.shields.io/badge/数据库-MySQL-4479A1) [![MIT License](https://img.shields.io/badge/License-MIT-237A57)](LICENSE)

RelayGauge 是一个可自部署的模型中转与质量检测工作台。你可以在多个中转站之间比较同一模型的价格、速度和生成效果，挑选评审过关的分组，供 Codex CLI 和其他客户端使用。

配置好客户端后，切换上游只需在工作台调整模型路由，不用逐个修改客户端的地址和 Key。

[快速上手](#快速上手) · [部署指南](docs/deployment.md) · [客户端接入](docs/codex-cli.md) · [使用文档](#使用文档)

## 核心功能

| 功能 | 可以做什么 |
| --- | --- |
| 中转站管理 | 通过访问令牌或浏览器扩展导入站点，同步分组、模型、报价和专用 Key。 |
| 模型检测 | 用同一道「鹈鹕骑自行车」题目生成 SVG 动画，跨分组对比，或回看同一模型的历史作品。 |
| 模型指纹检测 | 用内置特征库独立检测、批量复测、查看历史，可开启自动检测与路由避让。 |
| 分组比较 | 按模型和时段对比计算倍率、缓存命中率、首字耗时、输出速度和成功率。 |
| 模型路由 | 为每个模型安排多个渠道，跳过冻结及[因质量关闭](docs/codex-cli.md#质量关闭与手动恢复)的渠道。 |
| 客户端接入 | 通过统一的 Base URL 和客户端 Key 转发 Responses 和 Chat Completions 请求。 |
| 用量与费用 | 查看实时负载、请求趋势和单笔 Token 用量，按请求时的价格和分组报价估算费用。 |
| 代理与线路 | 管理代理节点和[站点 API 端点](docs/relay-stations.md#多-api-端点与授权)，按模型覆盖和目录延迟选择直连或代理与端点的组合。 |

## 工作流程

```mermaid
flowchart LR
    A[导入中转站] --> B[比较分组]
    B -->|直接配置| E[配置模型路由]
    B -->|可选| C[生成作品]
    C --> D{人工评审}
    D -->|过关| E
    D -->|不过关| B
    E --> F[接入客户端]
    F --> G[查看用量与费用]
```

[模型指纹检测](docs/relay-stations.md#模型指纹检测)每轮三道不同题，合并评分一次。所测模型的库内概率不能证明身份或能力下降。可在[自动检测](docs/relay-stations.md#自动降智检测与路由避让)分别开启指纹检测和鹈鹕测试，新安装默认均关闭，开启后可能计费。指纹不需要作品，鹈鹕作品由你评审。分组排名用于比较成本，估算费用不等于站点实际扣款。

## 快速上手

### 1. 部署并登录

已有工作台时，直接打开工作台地址并输入访问密码。首次自部署需要 Go 1.25.7 或更高版本和 MySQL，按部署指南[构建程序](docs/deployment.md#构建)、[准备数据库](docs/deployment.md#准备数据库配置)，再[核对连接并启动](docs/deployment.md#核对连接并启动)。

共库运行时，在管理员菜单选择[同步配置](docs/db-traffic.md#节点配置与手动同步)，查看当前节点和上次同步时间。保存只在本节点立即生效。**撤权延迟没有固定上限**，紧急变更请[逐节点处理](docs/deployment.md#紧急撤权与换密)。

### 2. 导入一个中转站

打开「中转站」，按站点支持的方式选择一种接入。使用访问令牌时无需安装扩展。

| 接入方式 | 操作 |
| --- | --- |
| [New API 个人访问令牌](docs/relay-stations.md#new-api-个人访问令牌) | 在「导入中转站」选择「New API 访问令牌」，填写公开 HTTPS 官网地址和个人访问令牌，点击「验证并导入」。 |
| [NexoToken 全局访问令牌](docs/relay-stations.md#nexotoken-全局访问令牌) | 选择「NexoToken 全局访问令牌」，确认自动填入的地址，粘贴令牌后点击「验证并导入」。 |
| [浏览器扩展](docs/relay-stations.md#浏览器扩展) | 点击「下载浏览器扩展」并解压。在 `chrome://extensions` 开启「开发者模式」，点击「加载已解压的扩展程序」并选择扩展目录。回到「导入中转站」，填写官网地址，点击「识别并导入」。 |

使用扩展时，按提示授权并登录中转站官网，保持工作台和官网标签页打开。导入时，工作台会按站点能力复用或创建分组专用 Key，并用它核对可用模型。

### 3. 检测并评审（可选）

在「全部分组」比较目标模型的报价和性能，点击分组行末的「检测」，选择模型后点击「生成」。放大作品，检查鹈鹕和自行车的绘制效果、动画是否正常播放，再标记「过关」或「不过关」。[查看评审与复测流程](docs/relay-stations.md#手动检测与评审)

### 4. 配置模型路由

在「模型与接入」点击「添加路由」，选择目标模型。添加一个或多个支持该模型的可用分组，按转发顺序排序，点击「保存路由」。[管理已有路由](docs/codex-cli.md#管理已有路由)

### 5. 接入客户端并验证

展开「客户端接入配置」，首次使用点击「生成 Key」，已有 Key 时点击「查看 Key」。复制客户端 Key，按客户端类型配置：

- **[Codex CLI](docs/codex-cli.md#配置并验证-codex-cli-连接)**：点击「复制配置」，按指南设置客户端 Key 并发送测试请求。
- **[Chat Completions](docs/codex-cli.md#使用-chat-completions)**：复制 Base URL，填写客户端 Key 和已保存路由的模型名。上游分组须支持该协议。

收到回复后，在「中转概览」打开[请求明细](docs/codex-cli.md#查看单笔中转请求)，核对实际使用的站点、分组和模型。

## 使用文档

| 任务 | 指南 |
| --- | --- |
| 维护站点 | [同步分组](docs/relay-stations.md#同步已导入的站点) · [排查导入失败](docs/relay-stations.md#导入失败与日志) · [代理与线路](docs/relay-stations.md#工作台设置与上游代理) |
| 比较与检测 | [倍率口径](docs/relay-stations.md#比较分组倍率) · [模型与生成设置](docs/relay-stations.md#模型与生成设置) · [模型指纹检测（内置特征库）](docs/relay-stations.md#模型指纹检测) · [自动鹈鹕测试](docs/relay-stations.md#自动鹈鹕测试) · [评审通知](docs/relay-stations.md#站内通知) · [手动恢复](docs/relay-stations.md#手动恢复) |
| 配置 Codex | [思考强度与详细程度](docs/codex-cli.md#配置-gpt-63-astra-的推理强度) · [逐模型对照](docs/astra-capability-baseline.md#逐模型对照) · [恢复目录和退出高级模式](docs/codex-cli.md#排障恢复目录和退出高级模式) |
| 分析请求 | [实时负载](docs/codex-cli.md#查看实时负载和分钟趋势) · [缓存指标](docs/codex-cli.md#查看缓存指标) · [渠道统计](docs/codex-cli.md#查看渠道统计) |
| 核对费用 | [官方价目表](docs/request-billing.md#官方价目表) · [费用估算与排名](docs/request-billing.md) · [术语表](GLOSSARY.md) |

## 开发与部署

- **日常开发**：运行 `./scripts/dev.sh` 启动[独立工作台和 MySQL](docs/test-environment.md#日常开发服务)，不跑测试，按 `Ctrl+C` 停止并保留数据。网络策略与正式版相同，已启用的自动任务可能产生费用。
- **构建与维护**：[部署指南](docs/deployment.md) · [服务日志](docs/logging.md) · [安全回滚](docs/billing-upgrade.md) · [旧版渠道与回退](docs/new-api-channels.md) · [共库升级演练](docs/shared-database-rehearsal.md)
- **数据库流量**：查看[隔离基线](docs/db-traffic.md)、[双版本流量对照方法](docs/db-traffic-527.md)和[共库双节点验收清单](docs/shared-database-acceptance.md)。
- **单例诊断**：用 `./scripts/test.sh mysql-repeat TestDBTrafficMySQL` [在私有 MySQL 复现单个测试](docs/mysql-test-environment.md#单用例隔离诊断)，可逐轮留证，不代替正式回归。
- **开发与测试**：按[本机隔离测试说明](docs/test-environment.md)运行 `./scripts/test.sh affected`，按改动选测相关用例和浏览器场景，`--dry-run` 预览范围及缺口。各入口自动预检；加 `--preflight` [只检查依赖](docs/test-environment.md#环境预检)。同仓库关联工作树的[重型回归默认串行](docs/test-environment.md#重型回归协调)。需正式验收时用 `--formal` 和 `verify-report` [绑定与核验版本](docs/test-environment.md#正式验收与只读核验)。`./scripts/test.sh full` 不含交付专项和浏览器验收，CI 单独执行。单场景用 `./scripts/test.sh accept --scenario review`，整套用 `./scripts/test.sh accept`，手动调试用 `./scripts/test.sh serve`，结束按 `Ctrl+C` 清理。详见[测试框架](docs/test-framework.md)、[临时 MySQL](docs/mysql-test-environment.md)和[模拟上游](docs/test-upstream.md)。

## 安全说明

站点访问令牌用于管理站点，分组专用 Key 用于调用上游。客户端只需使用 RelayGauge 生成的客户端 Key。请勿将任何密钥、访问密码或数据库连接凭据提交到仓库或贴到公开日志中。贡献代码前请[安装安全钩子并检查敏感信息](docs/deployment.md#敏感信息检查)。

## 许可证

[MIT License](LICENSE)
