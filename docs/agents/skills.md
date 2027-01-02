# 项目技能选择与维护

目标明确的小改动可直接做并定向验证。用户指定方法时遵从指定方法。只需建议时用 `$ask-matt`，说明预期结果、可用输入和限制。按[工单与交付规则](issue-tracker.md)核对权限，技能名、示例和建议都不提供写入或发布授权。

## 发现与选择

项目中的 [技能目录](../../.agents/skills/) 随仓库检出，无需全局复制。[换机指南](setup.md)说明初始化。Codex 可用 `$技能名` 主动选择。下表“显式”对应 `agents/openai.yaml` 的 `policy.allow_implicit_invocation: false`，“按需”表示同时可作为相关任务的候选。每个技能的具体说明见 `.agents/skills/<名称>/SKILL.md`。客户端没有相应入口时，可按用户要求读取该文件并说明适用限制。表中衔接表示可复用的方法或可推荐的入口，不要求自动调用。

| 名称 | 发现 | 目标与衔接 | 决定与理由 |
| --- | --- | --- | --- |
| `ask-matt` | 显式 | 选择下列方法或直接完成 | 改造，按结果推荐，避免默认流水线 |
| `grilling` | 按需 | 深入挑战关键假设，供两种访谈复用 | 改造，事实先查，集中问决策 |
| `grill-me` | 显式 | 无状态访谈，复用 `grilling` | 保留独立入口，仓库内也能选择不保存 |
| `grill-with-docs` | 显式 | 访谈并维护术语与决策，结合 `grilling`、`domain-modeling` | 改造，遵守指定保存范围 |
| `domain-modeling` | 按需 | 澄清术语与 ADR，服务领域讨论 | 改造，区分讨论和确认记录 |
| `research` | 按需 | 调查一手资料，交付可核实来源 | 改造，独立选择是否并行、落盘 |
| `web-verification` | 按需 | [评审中心与确认弹窗隔离验收](../web-verification.md) | 项目试点，含浏览器自检、故障对照和清理复核 |
| `diagnosing-bugs` | 按需 | 难复现故障、性能回归，给实施提供证据 | 改造，缺少复现仍能分析 |
| `to-questionnaire` | 显式 | 为其他决策者拟问卷 | 改造，保留起草与发送边界 |
| `wayfinder` | 显式 | 梳理大型未知决策，按需用 `research`、`grilling`，再考虑 `to-spec` | 改造，独立保留探索阶段 |
| `to-spec` | 显式 | 将已有讨论整理成规格，可供 `to-tickets` 使用 | 改造，区分整理与发布 |
| `to-tickets` | 显式 | 拆出可独立验收的任务和依赖，供 `implement-spec` 使用 | 改造，保留草稿和发布核对 |
| `triage` | 显式 | 分类和完善外部需求，可用 `diagnosing-bugs` | 改造，分流无需默认访谈 |
| `implement` | 显式 | 单项实施，按需用 `tdd`、`diagnosing-bugs`、`code-review` | 改造，小改动直接定向验证，高风险保留独立审查 |
| `implement-spec` | 显式 | 依赖图协作，参考 `implement`、`handoff`、`code-review` | 改造，按冲突和接口安排协作 |
| `tdd` | 按需 | 逐行为红绿重构，可参考 `codebase-design` | 改造，保留专门实践 |
| `code-review` | 按需 | 按规范和需求复核实现或指定版本 | 改造，覆盖提交前工作树与缺口 |
| `issue-delivery` | 按需 | 用户明确委托时按[默认范围](issue-tracker.md#issue-delivery)交付，参考 `implement`、`implement-spec`、`code-review`、`pr` | 改造，按授权和证据推进，使用[交付登记与恢复](../issue-check.md#本机验收与回执核对)和[批量核验](../issue-check.md#批量交付) |
| `pr` | 按需 | 准备可审核的 PR 正文 | 保留，撰写和发布权限独立 |
| `codebase-design` | 按需 | 比较模块接口、依赖和可测性 | 改造，替代方案无需固定代理数 |
| `improve-codebase-architecture` | 显式 | 架构勘查与可视报告，结合 `codebase-design`、`grilling`、`domain-modeling` | 改造，报告可离线，遵守写入偏好 |
| `prototype` | 按需 | 用隔离原型验证逻辑或界面假设 | 改造，使用合成数据，实施与归档各按授权 |
| `handoff` | 显式 | 交接上下文与有效证据 | 改造，允许跨会话核对恢复 |
| `retro` | 显式 | 回顾指定会话，可参考 `writing-for-agents` | 改造，先评估再建议固化 |
| `report-for-me` | 按需 | 按用户目的和实现方式汇报现有讨论 | 保留，独立只读解释 |
| `wait-what` | 显式 | 换一种说法解释上一条答复 | 保留，针对即时理解困难 |
| `mini-trellis-remember` | 按需 | 保存确认决定与可复用发现 | 保留，按托管规则维护当前知识 |
| `mini-trellis-session-insight` | 按需 | 查找历史依据，可接记忆与契约维护 | 保留，限定来源和会话范围 |
| `mini-trellis-update-spec` | 按需 | 提炼长期契约，与记忆入口共用已有主题 | 保留，区分现状与决定 |
| `writing-for-agents` | 按需 | 设计技能发现、指令和知识导航 | 改造，说明本项目客户端配置 |
| `setup-matt-pocock-skills` | 显式 | 初始化工单、分类和领域文档模板 | 改造，本仓库换机直接读已有规则 |
| `git-guardrails-claude-code` | 按需 | 用户要求配置 Claude Code 的 Git 操作限制 | 保留，客户端专用，不替代仓库检查 |
| `setup-pre-commit` | 按需 | 在兼容项目配置 Husky | 改造，保护本项目既有安全钩子 |
| `migrate-to-shoehorn` | 按需 | 在 TypeScript 测试中迁移类型断言 | 改造，限定采用该测试工具的场景 |
| `wizard` | 按需 | 为必须人工完成的操作生成交互指引 | 改造，默认不存密钥，仅用于 CI 的值不落盘 |
| `teach` | 显式 | 多次课程与学习记录 | 改造，限指定教学空间，只读时在对话中练习 |
| `scaffold-exercises` | 按需 | 在课程项目生成并检查练习结构 | 改造，脚手架不自动提交 |

## 复核方法

- 在仓库根目录运行 `python3 -I docs/agents/check-skills.py`。用标准库核对本仓库采用的单行头字段、表内名称与策略、技能入口相对文件链接和显式引用。只识别形如 `$name` 和行内代码中的斜杠调用，文件检查不判定锚点、任意 YAML 或自然语言中的调用关系。删除临时副本中的一个技能、把引用换成不存在的名称或改动触发策略，检查均应失败。
- 有 Codex CLI 时另用 `python3 -I docs/agents/check-skills.py --client codex`。指定可信的可执行文件，避免依赖个人包装脚本。临时主目录和项目副本中仅请求本机 app-server 的初始化和 `skills/list`，核对仓库来源、启用状态和位置。未运行此项时只能确认文件。Codex CLI 0.180.0 的列表没有隐式策略字段，须结合文件检查。没有发起模型请求，实际选择效果未评估。
- 语义走查从 `ask-matt` 和对应正文核对。请求“改一下含发布二字的提示”可直接定向验证；“只汇报需求”应选 `report-for-me`，不执行工单；“访谈，不落盘”选 `grill-me`；“审查暂存区”选 `code-review`，保留同文件未暂存内容；“只写 PR 草稿”选 `pr`，不推送。不同选择按预期结果核对，推荐关系不反向启动调用者。`implement-spec` 只在明确委托交付时参考 `issue-delivery`，后者复用多任务方法时不重新启动交付。检查隐式候选时还要阅读描述，避免只凭单词触发。

## 来源和维护

`issue-delivery`、`web-verification` 和 `report-for-me` 按本项目需求维护。三项 `mini-trellis-*` 由 [mini-trellis](https://github.com/Tiger-zzZ/mini-trellis) 管理，工具 0.5.0 声明 [AGPL-3.0-only](https://github.com/Tiger-zzZ/mini-trellis/blob/main/LICENSE)，更新遵循托管流程。其余入口沿用或改编自 [Matt Pocock 的技能集](https://github.com/mattpocock/skills/tree/dc4eb4d7e5e8c7a6720fb10d7823984ad11b49bf/skills)，保留 [MIT 声明](../../.agents/skills/LICENSE.mattpocock) 与 [PR 素材归属](../../.agents/skills/pr/CREDITS.md)。链接指向可对照同名技能与许可的快照，原始导入的精确上游版本未记录。上游变动按具体收益选择性吸收，核对来源、许可、触发、引用和授权差异，保留仓库内适配。重大许可变化先确认。
