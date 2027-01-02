# 项目知识索引

## 开发与交付

- README.md — 首次部署、站点导入与客户端接入。
- docs/agents/feature-map.md — 工作台操作与浏览器场景。
- docs/agents/issue-tracker.md — 工单范围、并行协作、审查与发布授权。
- docs/test-framework.md — 选测、专项归属、正式验收及 CI 分工。
- docs/test-environment.md — 隔离测试、后台任务、外部访问与历史资源回收边界。
- docs/web-verification.md — 复跑评审中心浏览器自检、确认弹窗多视口诊断与 API 联调，核对试点限制。
- docs/resource-management.md — 接入已有工作树、共享依赖缓存与回收测试资源。
- docs/mysql-test-environment.md — 隔离 MySQL、故障诊断与清理。
- docs/deployment.md — 安全钩子、部署脚本、撤权与共库升级。
- docs/issue-check.md — 发布基线、合并后 CI 和关单核验。
- docs/adr/0005-task-ci-upgrade.md — 任务工作流升级为何需要独立授权和切换。
- .trellis/spec/guides/delivery-assurance.md — 核对历史验收、CI 补跑授权、交付恢复与 Codex 工作树职责。
- docs/adr/0006-historical-acceptance.md — 逐项核对历史要求与后续正式决策。
- docs/delivery-benchmark.md — 复跑批量交付和历史联合检查的请求与耗时对照。

## 产品与实现

- .trellis/spec/guides/go-project-layout.md — Go 构建入口、包职责和测试归属。
- .trellis/spec/guides/relay-workspace.md — 工作台导航、统计、路线和质量关闭。
- docs/relay-stations.md — 导入、分组同步、代理测速与端点授权。
- docs/codex-cli.md — 客户端配置、渠道顺序、冻结和手动恢复。
- .trellis/spec/guides/relay-detection.md — 人工评审、指纹旁证与连续异常。
- .trellis/spec/guides/batch-generation.md — 自动鹈鹕触发、调度与评审通知。
- docs/model-fingerprint-design.md — 内置特征库、采样、评分与避让。
- docs/request-billing.md — 全渠道估算、独立核价与排名。
- docs/history-pages.md — 日汇总、明细回退、分页和下钻。
- docs/db-traffic.md — 节点配置同步、数据库计量和复跑入口。
- .trellis/research/db-traffic-baseline.md — 负载与流量归因。
- .trellis/spec/guides/logging.md — 结构化日志、关联编号和敏感字段。
- .trellis/research/poteto-agent-workflow.md — 验证试点与协作决策。

协作指南见[初始化](../docs/agents/setup.md)、[技能选择](../docs/agents/skills.md)、[知识交接](../docs/agents/knowledge.md)、[调查案例](../docs/agents/investigation-cases.md)、[协作验收](../docs/agents/agent-acceptance.md)和[工单分类](../docs/agents/triage-labels.md)。

专项研究、历史实验和旧版验收见[研究目录](research/README.md)。全部规范见[规范目录](spec/guides/index.md)。
