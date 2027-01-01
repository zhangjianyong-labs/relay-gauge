<!-- TRELLIS:START -->
# mini-trellis

This project uses mini-trellis as a memory layer. Working knowledge lives under `.trellis/`:

- `.trellis/spec/` — durable contracts (short markdown; read `index.md` first)
- `.trellis/research/` — cross-task research by recurring question (`<topic>.md`; `README.md` is not a topic)
- `.trellis/workspace/` — per-developer journals

Save project knowledge with `/mini-trellis:remember` (Claude/OpenCode), `/mini-trellis-remember` (Pi/OMP/Kiro/Antigravity/Droid/Trae), `$mini-trellis-remember` (Codex/ZCode), or the `mini-trellis-remember` skill (Cursor and DeepSeek Harness). Before proposing a design, changing existing behavior, or answering how this project does something, use the relevant project knowledge. If the current context is insufficient, check `.trellis/index.md` and open the entries that apply. Use `mini-trellis mem recall` when project documents may fill the remaining gap, or `--source history` for original dialogue. If evidence is still insufficient, try one query rewrite grounded in a project term. Stop when the evidence suffices, and skip lookup for unrelated work. Promote lasting boundaries into spec with `mini-trellis-update-spec`.

When the user confirms or corrects a project rule, save it through remember even without an explicit “remember” request, unless they ask not to save. An agreed future policy is recorded as agreed, not implemented. Save findings with evidence that another task can use for a specific decision. Questions, reviews, ordinary edits and unconfirmed proposals need no new record. New installs write notes without an automatic git commit; use `mini-trellis doctor` to check host wiring and `mini-trellis refresh --dry-run` before refreshing assets.

Keep one current rule in the document that already owns it. Preserve conditions with their rules: “when X, do not Y” must not become “never Y.” Unconfirmed scope, exceptions, and implementation choices stay open or are labeled as inference, not added to the contract.

For a confirmed update, use remember to edit the existing topic, verify the saved section once and finish. A journal entry is optional, including in older installations whose stock mini-memory guide required one. For the same event and outcome, link to the original entry as written. For a separate entry requested by the user or a new milestone worth dating, record it and check the entry/index row. Keep status, tests and next steps in the existing plan or report. Complete these authorized steps in the same turn without asking again between writes. Reuse returned file contents while unchanged instead of repeating reads. Journal-only success is not topic success; report partial writes accurately. New notes follow the requested or discussion language; updates preserve the document language.

For a memory-only update, reply with one short sentence linking the actual files updated; expand for conflicts or partial writes. In a development task, include the links briefly with the requested result. Update affected README/docs/spec/research descriptions, including stale implementation status, in the same turn as the code. This maintenance needs no separate remember request or new journal entry.

When recall excerpts already answer the question with source and qualifiers, cite them and stop. Expand only missing context; do not repeat a lookup or fall back to dialogue-only `search` merely to reconfirm sufficient evidence.

Use project knowledge or supply Markdown/text exports when working with earlier ZCode, Kiro, or OMP conversations. To organize selected past sessions or supplied exports into project knowledge, use `mini-trellis-session-insight`, update existing documents, and preserve sources.

mini-trellis does not create or drive tasks.

Managed by mini-trellis. Edits outside this block are preserved.
<!-- TRELLIS:END -->

## 公开仓库与敏感信息保护

- 所有可能进入 Git 历史或协作平台的内容按公开标准处理。不得写入真实密钥、密码、认证头、会话、私钥、数据库连接凭据或未脱敏的用户与业务数据。
- 不公开个人域名和工作目录、真实主机/IP、SSH 别名、DNS 目标、实际端口、部署及凭据路径、库名、部署拓扑、内部系统地址和私有仓库引用。真实参数只从环境变量或仓库外私有配置读取；模板用占位符、回环地址或保留示例值。允许 Git 作者邮箱、支持的第三方站点和公开 API、协议适配与导入逻辑。
- 上述边界同样适用于代码、测试、提示词、README、文档、mini-trellis 的 spec/research/workspace、CI、截图、日志、验收报告、提交信息、Issue 和 PR。保密优先于自动记忆、同步文档和保留原始证据：只记录脱敏结论和变量名，不复制原始对话、终端输出或配置；必要的私有记录留在仓库外。
- 测试使用合成数据，不输出完整环境变量、请求响应或浏览器存储。新增本地文件时检查忽略规则，已跟踪的文件仍须复核。
- 每次提交前按[安全检查说明](docs/deployment.md#每次提交前独立预检)独立预检当前工作树，通过后人工核对文件、暂存差异和提交说明。由 `pre-commit` 扫描最终暂存内容，`commit-msg` 检查提交说明，手动扫描仅供诊断。推送前检查全部待推送提交并运行 `range`。检查失败或无法核实时停止，不自动修复、降级、跳过检查或用宽泛例外掩盖命中。
- 发现疑似泄露或扫描异常时停止提交和推送，先核实并脱敏。真实凭据若已进入历史，提醒立即吊销或轮换，删除当前文件不等于清理历史。未经明确授权不得公开私有仓库、改写远端历史或外传私有配置。

## Agent skills

详细规则由对应文档或规范维护。技能说明按需操作，脚本和测试核对可重复判定的行为，具体验收条件留在工单。按需查[初始化](docs/agents/setup.md)、[技能选择](docs/agents/skills.md)、[知识交接](docs/agents/knowledge.md)、[协作验收](docs/agents/agent-acceptance.md#任务走查)、[失败诊断](.agents/skills/diagnosing-bugs/SKILL.md)和[中断恢复](.agents/skills/handoff/SKILL.md)。尊重用户指定方法，调用技能不扩大授权。个人配置留在仓库外。

### Issue tracker

任务、规格和验收条件见本仓库 GitHub Issues。按需查[风险与分工](docs/agents/issue-tracker.md#按风险安排工作)和[Git、交付与关单](docs/agents/issue-tracker.md)。

### Triage labels

工单分类见[五个默认标签](docs/agents/triage-labels.md)。

### Domain docs

本项目采用单一领域上下文，见[领域术语和架构决策](docs/agents/domain.md)。

## 开发与验证

- 优先复用，解决根因，保护无关修改。扩大范围、新增运行时依赖、付费资源、外部服务、重大许可证或安全策略变化须先确认。见[审查规范](CODING_STANDARDS.md)。
- 所有分支在[本机隔离环境](docs/test-environment.md)用[私有临时 MySQL](docs/mysql-test-environment.md)验证，不为测试部署或复用常驻服务、账号及数据库。模型只走模拟上游，常规回归清除 `RELAYGAUGE_LIVE_PRICE_TEST`。外站手动验收和指定在线价格用例按[外部访问边界](docs/test-environment.md#外部访问边界)分别授权。
- 优先定向验证。按需查[选测、验证分工与正式验收](docs/test-framework.md#推荐执行分工)、[浏览器验收](docs/test-environment.md#浏览器自动验收)、[临时工作台与清理](docs/test-environment.md#临时工作台)和[重型回归协调](docs/test-environment.md#重型回归协调)。
- 见[合并门禁](docs/test-framework.md#持续集成)和[关单前后核验](docs/issue-check.md)。
