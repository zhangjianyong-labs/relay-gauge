# 父子工单验收清单与交付检查

合入 `reg` 前使用[集成基线检查](#集成基线检查)；只验收已合并 PR 的 CI，使用[独立模式](#独立验收合并后-ci)；关单前后核对工单、PR、CI 和交付评论，使用[联合检查](#prci-与交付联合检查)。只看父子工单清单时使用下方的 `issue_check.py`。`issue_check.py` 与 `delivery_check.py` 只发起 GET 请求。另有独立的[批量交付](#批量交付)脚本，默认预览，仅显式执行才写入远端。

## 发布前检查

`to-spec` 父规格用 `## Testing Decisions`，`to-tickets` 子单用 `## Acceptance criteria`，中文可统一用 `## 验收标准`。章节下每行写一条 `- [ ] 可验证的结果`，不缩进、不预勾。测试依据和编号用户故事放在其他章节。正文避免代码围栏、隐藏或嵌套清单，以便批量交付逐行勾选。

发布前对每份准备传给 `--body-file` 的 UTF-8 正文运行 `python3 -I scripts/issue_check.py --draft "$DRAFT"`。离线模式只报数量或格式问题，成功退出 `0`，读取或格式异常退出 `2`。发布后仍按 GitHub 实际渲染核对。

## 运行

需要 Python 3.9+ 和支持 `gh api --include` 的 GitHub CLI。检查清单还需要父子工单读取权限。使用已登录的 `gh`，在项目根目录运行：

```bash
gh repo view --json nameWithOwner
python3 -I scripts/issue_check.py 320
```

传入正整数编号，不带 `#`。默认使用当前 GitHub.com 仓库；如设置了 `GH_REPO`，请确认它指向目标仓库，并核对报告首行。跨仓库子工单带有 `owner/repo` 前缀。

## 解读报告

检查父工单和所有**原生直接子工单**，不按开关状态过滤，不递归，也不从正文引用推断关联。按每页最多 100 条读取全部分页，与父单 `sub_issues_summary.total` 核对，并按仓库和编号检查重复。结果取决于当前账号能看到的关联；若已知必需子单不在报告内，应人工核实权限和关联，不能据此关单。

以 GitHub 渲染的正文任务列表复选框为准，包含嵌套项，不限定章节，不计代码示例和评论。每单列出状态、总项数、已勾选数、未勾选数和未勾选项。汇总分母包含父单及所有直接子单：

- **已关闭**只看 `state=closed`，不等于已验收或以完成原因关闭。
- **清单完成**要求至少一项且全部勾选。无清单单独标记，需人工核实，仍检查其他工单。

| 退出码 | 含义 |
| --- | --- |
| `0` | 未发现已关闭工单漏勾。开放工单可有待办，也可能存在无清单工单；不代表具备关单条件。 |
| `1` | 至少一张已关闭工单有未勾选项，按报告逐项回读和核对验收证据。 |
| `2` | 参数错误或无法核实，例如读取失败、权限不足、缺页、重复、数量不符或缺少必要字段。检查账号、权限和关联后重试。 |

清单不能替代 PR、CI、交付记录或人工验收。未勾选项包含正文文字，报告仅供本地核对；对外只记录脱敏结论。

## 隔离测试与复用

```bash
python3 -I scripts/test_issue_check.py
```

测试使用临时 `gh` 和合成数据，不读取真实账号或访问网络。包括模拟 #261 已关闭但六项未勾选的历史场景，并非当前工单状态。

联合检查复用 `issue_check.check_issues(parent_number)` 和 `print_report(issues)`。前者返回父单在首位的 `list[Issue]`，无法核实时抛出 `VerificationError`。按 `repository`、`number` 关联证据；`state`、`state_reason` 是关闭依据，`checked`、`missing`、`has_checklist`、`complete`、`closed_with_gaps` 是清单依据。`body_html`、`comment_count` 用于核对人工验收和评论分页，不输出完整正文。

## 集成基线检查

已计划从 `reg` 发布到 `main` 时，先做[发布前的基线预查](#发布前的基线预查)，再冻结最后一次功能集成的提交。普通功能合入沿用下面的检查。

功能 PR 不触发完整 CI。以下核对的是**已推送到 `reg` 的基线**，不是候选的 CI。先核对当前 GitHub 仓库，同步后冻结比较基线和干净候选的完整 SHA；合并前不得重新取值覆盖记录。直接推送另走[强制保护](#直接推送-reg)。

```bash
BASE=$(git rev-parse --verify 'origin/reg^{commit}')
TARGET=$(git rev-parse --verify 'HEAD^{commit}')
python3 -I scripts/delivery_check.py --base-ci --base-sha "$BASE" --pr "$PR" --head-sha "$TARGET"
```

正式验收前允许开放的草稿 PR。尚无 PR 时可同时省略 `--pr` 和 `--head-sha`，此时只核对基线，候选须自行核实。使用同一 `BASE` 和 `TARGET` 完成[本机正式验收与报告核验](test-environment.md#正式验收与只读核验)，按[推荐分工](test-framework.md#推荐执行分工)追加必要回归。未获授权或任何必要报告不满足要求时不得合并。

```bash
python3 -I scripts/delivery_check.py --pre-merge --pr "$PR" --base-sha "$BASE" --head-sha "$TARGET" --json
```

- `--base-ci` 和 `--pre-merge` 只读核对 `reg` 顶端、冻结 SHA 及 `ci.yml` 的唯一 `push` 运行。有 PR 时还核对目标仓库、分支、开放未合并状态、base 和 head，比较提交证明候选包含基线。`--pre-merge` 不接受草稿，要求 `mergeable=true` 且状态 `clean`。冲突、版本漂移或无法核实均暂停。每轮及放行前复查 PR 和远端分支；末次复查发生网络重试则重新核验版本与 CI。
- 旧基线整体和四项任务成功时 `result=passed`；查询成功无记录、排队或运行中且未发现失败任务时 `result=pending`。两者退出 `0`，**不表示已获授权或候选 CI 通过**。默认 `decision=baseline_checked`。`--pre-merge` 可加 `--authorized --local-verified`，由执行者声明已获本次合入授权、已核验冻结版本全部必要报告；两者齐全且远端检查符合要求才报告 `decision=merge_allowed`，只给一项则阻塞。声明不产生授权、不要求用户重复确认，也不代查本机报告。
- 其余退出码及 `--json` 字段见[独立模式](#独立验收合并后-ci)，以 `base_sha`、`head_sha` 代替 `merge_sha`、`contains_merge`。默认不等；显式 `--wait` 则按原等待预算等待基线通过。明确失败、取消、跳过、查询异常均不放行。先核对运行轮次、任务和失败用例，按[环境一致性](mysql-test-environment.md#环境一致性)做最小复现，不反复重跑整仓。
- 检查不能原子锁定远端。已有授权且本机和远端核对完毕时，按冻结 head 合并；版本再变须重新评估。合并后另用 `--ci-only` 核对实际合并提交，不等于可关单，也不触发 `main` 合并或部署。
- 若当前 PR 专门修复已定位的红基线，检查仍如实阻塞。由人确认失败归属、修复范围、复现和修复后证据，明确批准单次例外后才可继续；没有自动绕过选项，不适用于 `main` 分支保护。

### 直接推送 reg

在已启用[项目钩子](deployment.md#安装安全钩子)的工作树中，确认 `origin` 指向预期 GitHub 仓库，`OUT` 是仓库外的私有目录。同步后、正式验收前，为本次候选生成独立记录。每步只在上一步成功时继续。

```bash
BASE=$(git rev-parse --verify 'origin/reg^{commit}')
TARGET=$(git rev-parse --verify 'HEAD^{commit}')
REPORT=$(mktemp "$OUT/reg-base.XXXXXXXX")
python3 -I scripts/delivery_check.py --pre-push --base-sha "$BASE" --head-sha "$TARGET" --json > "$REPORT"
```

`--pre-push` 不需要 PR，仍强制要求旧基线整体和四项任务全部成功，不接受 PR 的合并资格声明或待完成结果。它在每轮和放行前核对远端 `reg`，确认本地存在 `TARGET` 提交且包含 `BASE`。通过后按原版本完成[正式验收](test-environment.md#正式验收与只读核验)，核对全部待推提交、授权和[敏感信息](deployment.md#扫描范围)，再推送冻结的提交：

```bash
./scripts/check-sensitive.sh range "$BASE" "$TARGET" &&
  RELAYGAUGE_REG_REPORT="$REPORT" git push origin "$TARGET:refs/heads/reg"
```

`pre-push` 只对实际更新 `refs/heads/reg` 的推送要求这份通过报告。推送源必须是冻结的完整 SHA，不能传 `HEAD`、分支名或短 SHA。钩子核对 Git 提供的目标仓库、远端旧 SHA 和待推送新 SHA，再只读复查最新基线 CI，不运行本地测试。支持 github.com 标准 HTTPS、`git@github.com:` 和 `ssh://git@github.com/` 地址。缺失记录、创建或删除 `reg`、版本变化、CI 未通过或无法核实均阻止推送。

CI 仍在进行时，报告状态、运行链接和未完成步骤后停止；仅明确要求等待时在预查命令中加 `--wait`。版本变化时先同步、检查冲突和证据适用性，重新冻结并生成新记录，不自动跟随新基线。

钩子仅在当前工作树启用时生效，不是远端分支保护。复查后远端再次变化时由 Git 的引用更新检查拒绝，禁止强推。推送成功后另查实际提交的 CI；红基线修复按单次例外流程走 PR。

### 发布前的基线预查

在最后一次功能集成前核对目标仓库和远端分支，在完整克隆中依次执行。获取失败时先解决同步问题，避免用旧快照判断。

```bash
(
  test "$(git rev-parse --is-shallow-repository)" = false || exit 2
  git fetch --no-tags origin \
    refs/heads/main:refs/remotes/origin/main \
    refs/heads/reg:refs/remotes/origin/reg || exit 2
  git merge-base --is-ancestor origin/main origin/reg
)
```

- 退出 `0` 表示 `reg` 已包含本次获取的 `main`。继续正常集成。
- 退出 `1` 表示尚未包含。用 `git log --oneline origin/reg..origin/main` 核对缺少的提交。若已获授权且范围相符，可在最后一次功能集成中带入缺少的基线，重新冻结实际候选并核验。存在额外业务变化时先核对影响和授权范围。
- 其他退出码或历史不完整时，先查明原因，再判断祖先关系。

创建发布 PR 前和合并前都要复核最新两端的提交。若 `main` 再次前进，重新判断是否需要同步。即使文件树相同，新 `reg` 提交也须使用自身的 CI。按[持续集成](test-framework.md#持续集成)核对五项必需检查。预查不授予推送、合并或部署权限。

## 单次例外记录

基线修复或跨提交验收需显式批准。按下列字段在同一条脱敏记录中保留原结论，尚未取得的证据注明待核实。跨提交时检查原提交是否为修复提交的祖先并逐项审查差异；包含关系本身不能证明修复正确。不得通过改写历史失败措辞消除阻塞。

```text
原提交与失败：完整 SHA、运行链接及轮次、失败任务和复现条件
修复与包含关系：修复 SHA、祖先核对结果、差异范围与未改变的验收要求
验证：隔离复现、修复后实测、修复提交同一轮 CI 链接及四项任务与整体结论
授权：明确批准依据、适用工单与提交、例外边界、剩余事项
```

人工结论与工具退出码分开记录。例外不修改原 CI，不使后继提交自动接管验收，也不成为其他交付的授权。

## 独立验收合并后 CI

只需当前仓库、PR、分支、提交和 Actions 的读取权限。仅提供 PR 编号，不传父单、`--phase` 或 `--closing`，也不查询工单或评论。目标分支默认为 `reg`，可用 `--branch` 指定。编号仅为示例：

```bash
python3 -I scripts/delivery_check.py --ci-only --pr 335
```

先从当前仓库取得预期仓库名，核对 PR 目标和已合并状态。分支顶端须等于合并提交，或经比较证实包含它。按[合并与证据](#合并与证据)的共同标准核对唯一运行和四项任务；通知任务不计入。独立模式只查原 SHA，不枚举后续提交，即使后续 CI 成功也不能替代原提交的取消或失败。

- 默认立即检查一次。未出现、排队或运行中时，报告“已合并待验收”（`decision=merged_pending`）、状态、可用链接和 `next_step` 后退出 `1`。不轮询、不后台等待、不主动取消，保持工单开放。下次继续时重新执行上面的命令核对实际提交与最新轮次；`decision=ci_accepted` 后仍须逐项验收和联合检查，满足条件即可按原授权关单。
- 已结束的运行按运行 ID 和轮次分页读取任务，每行须有非空名称和唯一的正整数任务 ID，逐项核对分支、SHA、运行 ID、轮次。先记录任务状态，再查询同一 SHA 复核运行 ID、轮次、状态和结论。仅同一运行进入新轮次时丢弃旧任务并重新核对；同轮不能用后续成功覆盖失败、取消、跳过或异常证据，已完成的运行不能回退或改判。
- `--wait` 仅等待已合并但运行尚未出现、排队或执行中的情况。每 30 秒轮询一次，不计入[网络重试](#请求统计与恢复)。总时限默认 60 分钟，`--timeout-minutes` 接受正整数，仅与 `--wait` 合用。查询、等待、重试和换轮次共用同一时限。明确失败、取消或跳过后不再轮询，补查任务和复核运行不做网络重试。证据异常立即停止，超时保留最后状态。
- 等待进展仅在状态变化时写入标准错误。`--json` 的标准输出是一个对象：`pr`、`branch`、`merge_sha`、`contains_merge`，运行的 `run_id`、`run_attempt`、`status`、`conclusion`、`url`，四项 `jobs`，验收 `result`、原因 `reasons`、`decision` 和 `next_step`，以及 `elapsed_seconds`、`query_count`（含首次的检查轮数，不是 HTTP 请求数）、`retries`。未核实的字段为 `null`，任务 `unknown` 表示无法判断，`missing` 表示该轮未列出。不能只看运行的 `conclusion`。

| 退出码 | 验收结果 | 含义 |
| --- | --- | --- |
| `0` | `passed` | 同一轮的运行和四项任务均已完成且成功。 |
| `1` | `blocked` | 目标不符、未合并、分支不包含、未完成、未通过、快照变化未确认或等待超时。 |
| `2` | `unverified` | 权限或接口异常、分支比较状态与共同祖先矛盾、分页不完整、运行重复或消失、ID 漂移、来源或任务身份错误、已完成运行缺少必需任务或任务重复。参数错误也返回 `2`，仅输出用法提示，不回显输入。 |

## PR、CI 与交付联合检查

另需 PR、分支、提交、Actions 和工单评论的读取权限。两个位置参数依次是父工单和 PR 编号。默认以当前仓库的 `reg` 为目标；`--branch` 可指定预期目标，但不切换检查策略。以下示例依次检查子单、父单和最终交付，编号仅示意，不代表已合并：

```bash
python3 -I scripts/delivery_check.py 320 335 --phase before --closing 322
python3 -I scripts/delivery_check.py 320 335 --phase before
python3 -I scripts/delivery_check.py 320 335 --phase after
```

### 范围和阶段

- PR 渲染正文用单独一行 `Refs #编号` 明确声明父单和本次承办的子单，也识别 `Closes`、`Fixes`、`Resolves` 及 `·` 或逗号分隔的声明。背景提及、引用块、代码示例不算。超范围、跨仓库、无法识别的声明和未声明子单均列为待人工确认。只声明父单不能放行；漏报的子单应补齐声明及证据，历史交付须独立核对，工具不会默认豁免。
- `before --closing 子单编号` 允许该子单开放，仅核对其交付记录；开放的父单和兄弟单可留待后续，已关闭工单仍查漏。默认 `before` 允许父单开放，但所有原生直接子单都必须以 `completed` 关闭。当前待关工单也必须有清单且全部勾选。
- `after` 要求父子单全部 `closed/completed` 且清单完整。父单预检和最终复核都检查本次声明范围内每单的交付评论。正式承办范围由人核对，工具不按负责人或仅靠正文提及推断。

### 合并与证据

未合并时不采用试合并 SHA。合并后只认 PR 返回的 `merge_commit_sha`，按目标分支、`push`、`.github/workflows/ci.yml` 和该 SHA 查唯一运行，再核对该轮次的 `Security checks`、`Quick checks`、`Full suite with isolated MySQL`、`Browser acceptance with isolated MySQL`。运行和四项均须完成且成功。缺少、重复、等待、取消、跳过、失败及未知结果均不放行。任务名随[持续集成](test-framework.md#持续集成)维护；不是 `reg` 到 `main` 的合并门禁检查。

原提交 CI 无记录、排队或运行中时，停止查找后继证据并保持工单开放。分支前进时，要求当前顶端与合并提交的共同祖先是合并提交。常规验收另从 PR 的 `merged_at` 起分页查询目标分支同一工作流的 `push` 运行。若再次看到合并提交，其运行 ID、轮次、状态和结论须与首次查询一致；发生变化时，即使新轮次显示成功，也须重新执行交付检查，核对该轮次的四项任务。

默认报告逐项列出其他 SHA（包括中间提交）的运行状态、链接及是否包含合并提交。顶端没有运行也不漏查中间运行。不推断取消原因；即使后续提交包含合并提交且 CI 成功，也不能证明原提交通过。原提交缺结果时须复核原轮次或重新完成整套检查。仅原 CI 因新合并取消时可走下述补充验收。

#### 取消后的补充验收

仍以原 PR 检查工单声明、提交和评论。只在 `reg` 联合检查中用 `--supplement-pr` 指定同仓库、已合并的后继 PR。先按本次待关工单预查，例如：

```bash
python3 -I scripts/delivery_check.py 320 335 --phase before --closing 322 --supplement-pr 336
```

原运行必须为 `cancelled` 且复查不变，后继合并提交须包含原提交、仍在 `reg` 历史中，后继提交的同轮四项任务和整体必须成功。证据符合时打印补充验收摘要，未确认仍退出 `1`。摘要绑定仓库、父子单范围、两个 PR、合并 SHA、运行 ID、轮次与结论。失败、缺证、其他分支不能使用此路径。

核实取消确由新合并引起，审查两提交间实际差异及后继测试对原要求的覆盖，按[单次例外记录](#单次例外记录)集中列出依据、工单范围和摘要，取得用户对本批的一次性确认。仅此后由执行者将确认的摘要设为 `DIGEST` 并声明两项审查已完成：

```bash
python3 -I scripts/delivery_check.py 320 335 --phase before --closing 322 --supplement-pr 336 \
  --diff-reviewed --coverage-reviewed --confirm-supplement "$DIGEST"
```

本批其他工单、父单和 `after` 复核沿用同一组补充参数。任一声明缺失、摘要失配或证据变化都不能沿用确认。工具核实提交关系和 CI，不替人判断差异、覆盖或授权真实性。原运行仍记取消，后继只作补充，不改变 `--ci-only` 结果。

#### 交付记录

每单取 `OWNER`、`MEMBER` 或 `COLLABORATOR` 最近一条交付记录，按同仓库提交链接或交付、改动、验证等字段识别。普通致谢不覆盖已有记录；后续撤销、否定或待办仍需确认。新记录不拼接旧证据。请将改动摘要、永久链接、验证方法和实测结果放在同一条评论中，分段书写。例如：

```text
改动：新增父子工单清单核对。
合并提交：https://github.com/OWNER/REPO/commit/完整40位SHA
验证：隔离回归测试通过，覆盖已关闭工单漏勾。
```

链接须实际指向同仓库的合并提交或 PR 提交列表中的完整 SHA。代码块、短 SHA、可变分支和外部链接不能作证。改动摘要和验证结果须分行，不能用同一行同时证明两者。例如“改动：新增测试通过率统计”不算验证结果。“取消保存功能测试通过”“失败恢复流程验证通过”和覆盖列表里的“取消保存”可作为业务描述。后续“浏览器验收已取消”“测试失败”等结论仍会阻止自动交付。中文验证说明按文本信号保守筛查，不能证明结果真实；预计通过、仅部分通过、另有未执行或跳过项，以及缺少说明、否定、待办或歧义均需回读评论。

工单或交付记录提到人工/手动验收时单列，须由人据实记录“人工验收已通过”“人工验收已完成”或“人工验收：不适用”及依据。协作者身份不等同于验收授权，仍要人工复核作者、范围、原始验证结果与未决事项。

联合检查 `--phase after` 通过时报告“已验收关闭”（`--json` 的 `decision=accepted_closed`）。退出码：`0` 仅表示所选阶段的机械条件满足；`1` 表示有阻塞或待人工确认项；`2` 表示参数、权限、分页、数据来源等无法核实。均只读，不批准、不勾选、不合并、不关闭。报告只供本地回读，对外仅记录脱敏结论。

## 批量交付

仅用于同仓库、合并到 `reg` 的 PR 和完整的原生直接父子工单组。先核实当前账号、正式承办范围和回写授权。工具不领取、不合并、不重跑 CI，不从正文推断依赖。开放工单须已由当前账号领取；已完成的工单不进入新模板，但仍核对清单和交付记录。按原生阻塞关系排序，父单最后。缺少清单、依赖成环、跨仓库、未完成的外部依赖或 PR 声明不全时停止。

在仓库根目录使用私有、仓库外的计划文件，编号仅示意。需要上述读取权限和本机敏感信息检查工具，只有执行时需要工单写权限。

```bash
PLAN="$(mktemp -d)/delivery.json"
python3 -I scripts/delivery_batch.py "$PLAN" --init 320 335
```

若本轮是补修，初始化时改用 `--init 320 335 --previous-pr 330`。第二个编号始终是**本次验收的 PR**，其合并提交必须包含原合并提交，并独立通过联合检查的 CI 条件。新评论保留原提交链接和查询到的原 CI 轮次及状态，缺失标为 `missing`；补修成功不代表原红灯通过，不改写历史评论。

1. 人工逐单核验正文、讨论和证据。只编辑 `tickets` 中的 `summary`（改动摘要）、`verification`（验证方法和实测结果，如“隔离回归测试通过”）、`manual`、`commits` 和 `verified`。说明字段用单行脱敏文字。涉及人工验收时须据实填 `通过：具体依据` 或 `不适用：具体依据`，否则可留空。`commits` 可补充本次 PR 内的完整 SHA，工具自动附合并提交链接。
2. `pending` 是原正文待勾选行号（从 1 开始）。逐项确认后按原顺序填入 `verified`，未全部确认不能执行。只处理普通无序列表的 `[ ]`；有代码围栏、渲染数量不符、已有可信记录含未解决事项或后续异议时，先人工处理。不要编辑指纹或删单绕过检查。
3. 运行预览，核对仓库、依赖、勾选行内容、逐单评论和计划摘要。预览及执行均先复核远端和扫描拟发布内容。摘要用于绑定已审阅的计划，不能替代人工验收、用户授权或 GitHub 权限。

```bash
python3 -I scripts/delivery_batch.py "$PLAN"
```

**仅在获准回写且已核对预览后**，将 `DIGEST` 设为该次预览打印的计划摘要，再执行：

```bash
python3 -I scripts/delivery_batch.py "$PLAN" --apply "$DIGEST"
```

执行时逐单追加一条交付评论、仅将已核实的 `[ ]` 改为 `[x]`、运行关单前联合检查、以 `completed` 关闭并回读，最后联合复核全部工单。每步回读都复核原生阻塞依赖是否仍以完成状态关闭，不会覆盖旧评论。多次 API 写入不是原子操作，不要并行编辑工单、复制计划并发执行或在运行中修改计划。

出错即停，不撤销已成功的步骤。保留原计划，先核对远端再重新预览。仅当原评论指纹未变且最后一条评论与本次账号、全文和可信交付证据匹配时才认作已发布，已完成的步骤不重复写。账号、依赖、正文或评论出现预期外变化时先人工核对，必要时用新文件重新初始化；不要盲目重试。

## 交付检查隔离回归

基线、独立、联合与批量模式共用[交付专项](test-framework.md#测试归属声明)，通过模拟 `gh`、合成分页、模拟回写和可控时钟验证，不访问远端：

```bash
python3 -I scripts/test_delivery_check.py
```

## 请求统计与恢复

`delivery_check.py` 和 `delivery_batch.py` 默认附一行请求摘要。独立 CI、联合检查和批量命令均可加 `--json`，标准输出是一个对象。联合检查保留 `phase` 和 `result`，仅 `--phase after` 通过时给出 `decision=accepted_closed`。批量 JSON 不含计划路径、账号、正文、评论、审批摘要或原始诊断；人工审阅及取得审批摘要仍用**不加** `--json` 的预览。

- `stats` 是本次命令合计，`stats.phases` 用同一口径分阶段。批量初始化为 `init`、预览为 `preview`；执行分 `apply`、写后 `readback`、最终联合复核 `final`。汇总多次命令只加各自的顶层数值，不再叠加阶段值。
- `logical = rest + graphql`，每次 API 调用、每页各计一次（含失败），`pages` 为其中的分页请求数，`graphql_objects` 为请求的业务对象数。重试不重复计页或对象，`actual = logical + retries`。按工具发出的 API 请求计，不推断 `gh` 内部重定向；`query_count` 仍是 CI 检查轮数。
- `total_seconds` 为命令处理耗时，分为 `network_seconds`（含调用 `gh` 的开销）、`wait_seconds`（退避和显式等待）及 `local_seconds`（其余本地处理）。并发重叠按墙钟只计一次，网络优先于等待。

只读瞬时故障（如 EOF、连接重置、网关暂时不可用）最多额外重试两次，依次退避 0.25、0.5 秒。一次读取及其分页、退避和重试共用最多 60 秒，只重试失败页。独立 CI 各轮合计最多重试两次，并受显式等待的剩余时间约束。权限或限流错误立即停止。CI 排队、运行中不是网络故障，默认不轮询。

写入不自动重发。评论、勾选或关单响应丢失时先回读核对，只有目标状态和交付证据吻合才继续，`recovered` 记录这种确认次数。无法确认时停止，保留原计划，在其同目录新建私有 `delivery-pending-*.json`，只记计划指纹、工单号、待核对步骤和本次已确认写入数。`reason=write_unverified` 表示需核对；`write_unverified_hint_failed` 表示线索也未能保存。先核实远端再按原计划重新预览，不能把线索当作授权或完成凭据。

离线复现：`python3 -I -B scripts/run_python_suite.py scripts/test_delivery_transport.py`。
