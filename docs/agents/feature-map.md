# 工作台功能地图

| 用户说法 | 从这里开始 | 相关浏览器场景 |
| --- | --- | --- |
| 重新导入后找不到原分组 | [找回原分组](#找回原分组) | 先只读核对，`workspace` 不验证重新绑定 |
| 首次导入、扩展没读到分组、刷新站点 | [中转站导入与同步](#中转站导入与同步) | `workspace` 只验扩展消息，端点审核见前端用例 |
| 降智检测、画鹈鹕、点检测没反应、超时重试 | [全部分组与鹈鹕生成](#全部分组与鹈鹕生成) | `workspace` 仅覆盖下游预览与评审 |
| 通知直达、铃铛、已读还在、评完没跳下一张 | [连续评审](#连续评审) | `review` 验通知跨组，`workspace` 验同组历史 |
| 给模型加渠道、跨节点同步配置、复测过了还没恢复 | [模型路由与恢复](#模型路由与恢复) | `quality-override`、`fingerprint` 覆盖恢复 |
| 只查指纹历史、避免新检测费用 | [只查指纹历史](#只查指纹历史) | 下文有只读前端用例 |
| 测模型身份、批量复测、查作品旁证 | [模型指纹检测](#模型指纹检测) | `fingerprint` |

## 复现准备

- **已有场景**用 `./scripts/test.sh accept --scenario review`，将 `review` 换成表中单个场景名。脚本创建并清理隔离环境。若[当前 Python 无法加载 Playwright](../test-environment.md#当前-python-无法加载-playwright)，有缓存时可用文中的离线命令。
- **手动走页面**按[临时工作台](../test-environment.md#临时工作台)运行 `./scripts/test.sh serve`，用独立浏览器打开本轮回环地址，用本轮密码文件登录。看到铃铛 `#notification-bell` 后从侧栏进入，窄屏先点 `#menu`。结束时关闭测试页，按 `Ctrl+C` 等待清理。
- `serve` 不预置各验收场景的数据。使用合成数据和[模拟上游](../test-upstream.md)，确认请求已隔离再触发导入、同步、生成或检测。真实官网操作可能创建 Key，需[另行授权](../test-environment.md#外部访问边界)。复现记录只写脱敏的入口、前置状态、操作、预期和实测差异。

## 找回原分组

1. 在「中转站」找到原站点，点[最近更新](../relay-stations.md#读取更新结果)列的结果按钮 `button.station-result-badge`，查看 `.station-result-detail` 中的组名、状态和原因。同步进度文字不可点击。没有记录时先检查下面的筛选。
2. 在「全部分组」将 `#history-ranking-model` 设为「全部模型」，取消勾选 `#history-passed-only`，检查其他页。展开匹配行，核对原作品和判断。
3. 若完整目录已确认分组下架，「不可用」分组会退出排名。有相关通知时，可从铃铛「全部」打开关联旧作品核对历史。单次同步失败或跳过时，先看[同步原因](../relay-stations.md#同步已导入的站点)。

「最近更新」没有专门的账号和远端编号字段。需要确认[原绑定](../relay-stations.md#浏览器扩展)时，用已有且获准查看的导入记录核对官网账号与远端分组编号。两者匹配时应沿用原历史。信息不足或冲突时保留现场，不凭同名合并。

## 中转站导入与同步

1. 从「中转站」`[data-page="stations"]` 开始。扩展路径先加载本轮工作台下载的扩展，核对 `#relay-extension-version` 显示扩展版本或「扩展已连接」。按[扩展导入验收方案](../browser-extension-import-acceptance.md)准备模拟站点及授权、登录和分组响应。
2. 点「导入中转站」`#relay-browser-connect`，在 `#relay-import-method` 选「浏览器扩展」，填入模拟站点地址 `#browser-relay-address`，点「识别并导入」`#relay-browser-submit`。令牌路径在同一表单选择对应类型。选「New API 访问令牌」时填模拟官网 HTTPS 地址和合成令牌 `#relay-access-token`，点「验证并导入」`#relay-access-submit`。这一步已向模拟官网发送令牌核验账号。
3. 扩展识别通用面板时，若官网与尚未确认的网关跨域，先在「确认跨域模型网关」`#browser-relay-gateway-dialog` 核对官网域名 `#browser-relay-official-host` 和网关地址 `#browser-relay-gateway-host`。两者都与本轮模拟配置一致才点「确认网关」，存疑点「取消」。这一步不会代替端点授权。
4. 两种路径都可能弹出「审核首次导入的 API 端点」`#relay-endpoint-review`，令牌导入可能在表单收起前等待。核对 `#relay-endpoint-address` 的完整地址与本轮模拟网关一致，确认允许所有共库实例向该地址发送本站分组专用 Key 读取模型目录，才勾选 `#relay-endpoint-agree` 并点「授权并验证」。地址或授权范围不确定时点「取消」，导入暂停。
5. 留在本页，看「最近更新」列。等待授权或登录时先处理提示。离开页面会清除未保存的临时行。等正式站点行接替临时行。点开结果按钮 `button.station-result-badge` 核对各组状态和组名。首次新增可能显示「有变化」，展开后看「新增」。刷新后回到「中转站」，在 `#station-rows` 核对站点和可用分组数。
6. 已有站点直接点该行「同步」，展开更新结果核对变化与异常。同账号同远端分组再次同步后应保留原有历史和判断。页首「立即更新」会批量同步。

[扩展导入](../relay-stations.md#浏览器扩展) · [同步规则](../relay-stations.md#同步已导入的站点) · [workspace](../../scripts/accept-browser.py) 通过扩展消息核对模拟读取与限流，表单提交和站点行替换另见[前端用例](../../web/browser_relay_ui.test.cjs)。

## 全部分组与鹈鹕生成

1. 准备支持流式 Responses 的模拟分组，成功响应需包含可预览的内联 SVG。进入「全部分组」`[data-page="groups"]`，按站点和组名定位唯一的 `#history .history-group-entry`。找不到时检查排名模型筛选和默认勾选的「隐藏最新判定不过关的分组」`#history-passed-only`。
2. 点行尾「检测」`.history-group-detect`，确认该组展开并定位到「生成模型」`.history-model`，此时没有提交。可用 ↑ / ↓ 高亮候选，Enter 选中，Esc 收起候选。页顶模型筛选与这里的生成模型分开。
3. 点「生成」`.history-generate` 才提交。若本节点同组已有任务排队或生成中，等它结束后再提交。核对目标组和模型，等待作品卡片出现最终状态。成功时点缩略图，确认预览能播放，再[评审](#连续评审)。失败或超时可在原卡片点「重试」`.history-detection-retry`，按原模型新建任务。生成和重试各自可能计费。

用 `node --test --test-name-pattern='group detection expands' web/generation_ui.test.cjs` 核对「检测」聚焦模型且提交数为零。`workspace` 用模拟记录打开预览，生成链路须另验。

[手动检测](../relay-stations.md#手动检测与评审) · [生成与重试用例](../../web/generation_ui.test.cjs) · [分组交互实现](../../web/app.js)

## 连续评审

先确认从哪里打开 `#single-preview`。各入口都看保存前后的 `src` 中的作品编号和 `#preview-review-message`，手动点「上一个」「下一个」不会写入判断。

| 入口与准备 | 操作与判据 |
| --- | --- |
| 通知直达或铃铛列表。每个站点、分组、模型组合只取最新成功作品。每次验证前准备两个分组，各一份待评，共两条。 | 直达用未登录窗口打开 `/#notification=<首条待评通知编号>`，登录后核对目标作品。列表从铃铛 →「待评审」`#notification-pending` 点 `#notification-list .notification-item` 第一条。两种入口均在原预览继续，用同节点第二个窗口观察，已读后仍有两条待评审。点「过关」`#preview-pass` 后切到另一组，剩一条。再保存时留在末张，提示「没有更多待评审作品」，待评审归零。 |
| 「全部分组」→ 成功作品缩略图。同站同组准备两份未评成功作品，模型可以不同。 | 从较新一份保存应跳到较早一份。重置数据，从较早一份先保存，仍留在原图并提示「当前历史中没有更多待判断作品」。只向更早的记录找，不回到更新的未评作品。 |

用 `node --test --test-name-pattern='评审保存成功后|没有更多待判断作品时|铃铛分类' web/generation_ui.test.cjs` 对照通知与同组历史的保存分支和反向起点。`review` 分别验证登录直达与铃铛列表。

若提示「已保存判断」但读取下一份失败，先从原入口重开核对。保存冲突时先查最新判断。「不过关」`#preview-fail` 可能[关闭对应渠道](#模型路由与恢复)。被新作品替代的旧记录可从铃铛「全部」`#notification-all` 查看。

[通知规则](../relay-stations.md#站内通知) · [review 通知直达与铃铛列表](../../scripts/accept-review.py) · [workspace 同组跨模型](../../scripts/accept-browser.py) · [保存后的分支](../../web/detection.js) · [同组查找顺序与边界用例](../../internal/relaygauge/workbench_test.go)

## 模型路由与恢复

从「模型与接入」`[data-page="models"]` 进入。操作已有路由时，按请求模型定位 `#codex-relay-models tr`，再按站点和分组限定 `.route-channel-line`。

- **新增或调整**。准备支持目标模型、具备可用专用 Key 和目录元数据的分组。点可见的「添加路由」，在 `#route-model` 搜索并选择未配置模型。已有模型点该行「修改」。在 `#route-candidates` 选分组，点「添加所选渠道」，核对 `#route-draft-list` 顺序后点「保存路由」`#route-save`。若预检弹出「保存包含已关闭渠道的路由？」，核对清单后在弹窗内再点「保存路由」才写入。重新打开核对顺序，已关闭渠道仍关闭，变更只影响新请求。
- **复测**。模型行「复测」会定位到「全部分组」。多渠道时用目标渠道的「作品与复测」，核对分组和预选模型后再点「生成」。复测过关或指纹匹配后，原质量关闭仍保留。
- **恢复**。准备因质量关闭的渠道，也可从铃铛「异常」中的质量暂停通知直达。核对关闭原因和证据，点「手动恢复人工评审」或「手动恢复指纹异常」并确认。对应恢复按钮消失，历史判断保留。两项都关闭时分别处理。恢复后仍须满足技术可用条件。
- **跨节点**。其他节点上的人工恢复要等转发节点同步配置或重启才加载。在转发节点打开「管理员菜单」`#sidebar-admin-toggle` →「同步配置」`#config-sync-open`，核对 `#config-sync-status` 的当前节点，点「同步到当前节点」`#config-sync`。等 `#config-sync-result` 显示「当前节点已同步」后复核渠道。指纹恢复依赖重启时加载共享历史，同步配置或查历史不会合并运行中的指纹状态。勿自行重启服务。
- **验证实际选路**。向转发节点发一笔新的模拟请求。完成后在侧栏「请求统计」`[data-page="requests"]` 找到该笔请求，点[查看详情](../codex-cli.md#查看单笔中转请求) `#relay-requests button[data-request-id]`，核对处理节点、请求时的站点和分组。

[路由规则](../codex-cli.md#管理已有路由) · [手动恢复](../relay-stations.md#手动恢复) · [路由编辑与复测用例](../../web/codex_routes_ui.test.cjs) · [quality-override 人工恢复](../../scripts/accept-quality-override.py) · [跨节点同步用例](../../internal/relaygauge/quality_closure_test.go) · [fingerprint 指纹恢复](../../scripts/accept-fingerprint.py)

## 只查指纹历史

从「模型指纹检测」`[data-page="fingerprint"]` 点「检测历史」`#fp-records`。已有筛选时点「全部历史」`#fp-all` 清空。按需在 `#fp-history-model` 输入完整模型 ID 后按 Enter。旧分组可能只显示编号，先保留全部分组和来源。

展开「本轮明细」核对采样和评分，点「组合历史」查同组同模型的其他轮次。只读查询不会提交检测。不要点「开始检测」「确认执行」或「发起旁证」。已提交任务和自动检测仍可独立运行。库内概率不能证明模型身份。

用合成历史验证查询与展开期间零提交，运行 `node --test --test-name-pattern='指纹历史：按模型查询' web/generation_ui.test.cjs`。完整 `fingerprint` 场景还会向模拟上游提交检测。

## 模型指纹检测

新检测需要本节点内置库就绪、目标分组已启用且凭据和出口可用。每轮最多三次额外请求，可能计费。开启自动指纹检测时，有效结果可能影响选路。

1. **独立检测**从「模型指纹检测」`[data-page="fingerprint"]` →「发起检测」进入。搜索并勾选分组，选择请求模型。也可从「全部分组」点行尾「指纹」`.history-group-fingerprint` 预选目标。两条路径均无需作品或已保存路由。
2. 核对 `#fp-plan` 的勾选组合、每目标轮数 `#fp-rounds` 和费用提示 `#fp-cost`。目录外组合须逐项勾选。单目标单轮点「开始检测」`#fp-submit` 直接提交。批量或多轮先点「核对费用并确认」`#fp-submit`，在 `#fp-confirm` 核对清单与费用风险，勾选 `#fp-risk` 后点「确认执行」`#fp-execute`。
3. 在 `#fp-history-title` 核对新批次编号，看 `#fp-progress` 的已结束、失败与已取消轮数。已结束数达到总轮数时仍可能有失败或取消。在 `#fp-runs` 按分组、模型和轮次标签展开「本轮明细」核对结果。
4. **作品旁证**从成功作品预览展开「模型指纹旁证」。查看历史不会提交，点「发起旁证」`#preview-fingerprint-start` 才采样。预览只列这份作品的旁证，「查看组合历史」可查同组合其他来源。核对新增轮次的来源及关联作品，人工判断保持不变。

[检测规则](../relay-stations.md#模型指纹检测) · [fingerprint 两目标各一轮、跨入口历史与选路](../../scripts/accept-fingerprint.py) · [指纹页面实现](../../web/model-fingerprint.js)

## 维护

入口、快捷键、提交条件或结果变化时，同次更新对应路径。用[页面结构](../../web/index.html)和交互实现核对定位，按[浏览器验收说明](../test-environment.md#浏览器自动验收)复跑受影响的场景。脚本未走到的步骤标出验证范围，业务规则沿用链接中的原文。

在仓库根目录运行 `python3 -I -B scripts/check_feature_map.py`，离线核对本地文件与 Markdown 标题锚点、行内选择器开头的静态 ID、导航按钮的 `data-page`、表中场景名和示例命令的场景参数。动态生成的控件和交互结果仍需按上文验证。
