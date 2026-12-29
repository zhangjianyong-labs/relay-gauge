# 共库双节点功能验收清单（#506 / #527）

按 #506 验收标准编号，甲、乙为共用临时 MySQL 的两个服务节点。使用合成数据和模拟上游。以下是分项证据，不是整体验收结论。

- **开发选测**：`1a157c8` 的 `affected` 记录中，按包名和顶层用例名去重核对 118 项，117 项通过，跳过的 1 项是第 26 项双版本演练。临时库清单、资源和进程清理检查通过。浏览器选跑了 `workspace`、`review`、`desktop`、`route`、`fingerprint`、`quality-override`、`service-nodes`，不代表完整浏览器验收。
- **独立复验**：`b318b72` 补有真实旧版演练和附带开销样本。两提交间产品代码未变，演练夹具、测量工具和文档有变。下表列出[代表用例](../internal/relaygauge/)，不把源码核对、局部零 SQL 或短时观察当作持续窗口实测。

## 节点、选路和请求

| 项 | 子单 | 核对结果与边界 | 代表用例 |
|---|---|---|---|
| 1 | #508、#526 | 共库并启、原身份重启，另一端不接管。同一身份须单活。运行期已移除实例锁心跳、存活查询和共享任务领取；保留库身份和迁移检查。空库启动只查一次请求恢复，随后静置 1 秒未见 SQL。 | `TestSharedDatabaseStartupMySQL`、`TestCodexRecoveryMySQL`、`TestBackgroundRecoveryMySQL` |
| 2 | #517、#523 | 分别占满甲的鹈鹕、指纹、站点批次名额，乙仍可运行。本机同组检测互斥，异组可用独立名额，取消后释放。未叠加三类峰值。 | `TestDetectionNodeQueueMySQL`、`TestGenerationFingerprintIndependentSlotsMySQL`、`TestRelaySyncManagementConcurrencyMySQL` |
| 3 | #509 | 同组并发保存的两个独立字段均保留，各端只应用本次提交。同字段冲突返回 409 并提示同步，加载失败保留旧配置。对端配置变更在启动或显式同步时加载；[历史刷新不调用配置同步](../internal/relaygauge/http.go)。 | `TestNodeConfigConcurrentFieldsMySQL`、`TestNodeConfigMySQL` |
| 4 | #509、#510、#512、#521 | 用合成凭据验证本机撤权后发送前复核阻断，乙同步前可沿用旧授权，同步后停用。准备阶段可在原许可内重选，终检拒绝不重放。[同步对话框](../web/index.html)提示撤权延迟无固定上限，须逐节点核实。 | `TestCodexRouteRevalidationMySQL`、`TestJointRevokeMySQL`、`TestFingerprintBatchEndpointRevokeMySQL` |
| 5 | #512、#514 | 鉴权、目录、候选、发送前复核和完成观测分段零 SQL，未重新加载代理和路线快照。途中调价不改已取价格与倍率，计价用例仅排除价格表回读。阶段零 SQL 不含记账。 | `TestCodexRouteLocalMySQL`、`TestOfficialPriceInFlightMySQL` |
| 6 | #510 | 提前到期核对周期、分组和预算；稳定轮零 SQL，探测不发布共享目录。只换出口再复测，累计写 1→1 次；换端点、无路、重复无路、恢复为 1→2→2→3 次。非自然整小时观测。 | `TestSiteProbeCostMySQL`、`TestJointBudgetHTTPMySQL`、`TestJointChoiceCostMySQL` |
| 7 | #513、#527 | [受理写失败即拒绝](../internal/responses/proxy.go)，丢受理回执实测 503、零发送。成功、失败、断连各核请求自身一次 INSERT、一次 UPDATE，含 1500 段流后异常。终态提交未明先回查，仍活动时只重试保存，不重发上游。 | `TestCodexRequestUncertainCommitMySQL`、`TestCodexRequestSelectionStaysLocalMySQL`、`TestCodexRequestFailureWritesMySQL` |
| 8 | #508、#513、#517 | 乙手动刷新仅见活动基础行，注入成功、失败、断连后两端终态列表一致。启动一次收尾可分批，只中断本机遗留请求和检测，不重发；其他节点、无主或归属冲突记录不接管。 | `TestCodexPeerTerminalHistoryMySQL`、`TestCodexRecoveryResumeMySQL`、`TestCodexConflictingOwnersMySQL`、`TestGenerationFingerprintStoppedOwnerIsUnknownAndNotReplayedMySQL` |

### 第 7 项附带开销

[`TestCodexRequestOverheadMySQL`](../internal/relaygauge/codex_request_overhead_test.go) 的单次样本。应用侧计量，字节数含事务控制与连接核验。请求使用预热主池、固定直连候选；各行独立，额外读写已含在行内。

| 操作 | SQL 次数 | 发送 B | 接收 B | 双向 B |
|---|---:|---:|---:|---:|
| 今日普通请求 | 6 | 2208 | 569 | 2777 |
| 跨请求重试组第 1 笔 | 8 | 2717 | 751 | 3468 |
| 重复提交第 1 笔终态，不再受理或转发 | 8 | 2560 | 1277 | 3837 |
| 同组第 2 笔 | 8 | 2716 | 751 | 3467 |
| 北京昨日开始、今日完成 | 7 | 2366 | 580 | 2946 |
| 同节点重启初载 | 212 | 57857 | 43015 | 100872 |

组序号每笔多一写一读，合计多收 182 B；重复终态不推进序号，两笔落库序号分别为 1、2。跨日多一次写入，使开始日汇总失效，多收 11 B，不含重建。重启从新建主池计至存储启动返回，含一次建连，随后核得本机四笔唯一成功、RPM/TPM 为 4/48。未计后续历史读取，不代表完整进程启动或后台排空。

## 检测、质量和技术故障

| 项 | 子单 | 核对结果与边界 | 代表用例 |
|---|---|---|---|
| 9 | #518 | 两类检测按本机首用、有效期满后再用触发，闲置到期不建单。多原因合并，在途不重复，受理前按最新阈值、冷却和有效期剔除过时原因。使用模拟时钟。 | `TestPelicanRollingValidityMySQL`、`TestAutomaticDetectionRestartMySQL`、`TestAutomaticDetectionPendingMySQL` |
| 10 | #518 | 首测后越过冷却且仍在有效期内，甲乙各成功 100 次均不触发；甲到 200 仅甲触发，乙再加 100 独立达标。两类联合用例用重复终态验证去重；鹈鹕另经模拟中转核第 199、200 笔及归属。 | `TestAutomaticDetectionBothMySQL`、`TestAutomaticDetectionPelicanOwnerMySQL` |
| 11 | #518 | 两类独立累计，关闭或非成功不计，普通计数零 SQL，不含建单。鹈鹕覆盖失败、取消、超时及连续通过不降频；指纹同日首用及到期再用共 31 轮，非连续 31 次达量。 | `TestAutomaticDetectionObservationCostMySQL`、`TestPelicanCountTerminalMySQL`、`TestPelicanReviewFixedThresholdMySQL`、`TestFingerprintUnrestrictedRoundsMySQL` |
| 12 | #517、#519、#525 | 本机可看进度和取消，创建、终态可查。鹈鹕流式进度不逐秒落库，指纹题间计量池各类 SQL 为零。重试保留已知用量，中断或部分未知不把总费用记作零；核对的是记录与接口。 | `TestStreamingDetectionMetricsMySQL`、`TestGenerationFingerprintCancellationAcrossEntriesMySQL`、`TestFingerprintReleaseScoringMySQL`、`TestGenerationRetryPartialUsageMySQL` |
| 13 | #519、#520 | 两端独立评分并保留版本。同节点换版后首个合成异常仍为疑似，第二次才关闭。完整性失败、停用或撤销在本机生效后阻断使用；其他节点需同步或重启才采用停用或撤销决定。 | `TestFingerprintReleaseScoringMySQL`、`TestQualityReleaseStreakMySQL`、`TestFingerprintReleaseRevokeAndRecheckMySQL`、`TestFingerprintReleaseDisableAcrossEntriesMySQL` |
| 14 | #521 | 技术校验保留，未评审首选可保存并先于已过关备用承接业务。渠道耗尽返回 503，按原因提醒；终检撤权不等于全模型故障。 | `TestCodexRouteQualityMySQL`、`TestCodexRouteReviewAndAvailabilityMySQL`、`TestCodexRouteRejectionMySQL` |
| 15 | #520、#521 | 有效人工不过关和正式指纹异常分因持久关闭。升级、同一远端组换编号重导、复测通过均不解除，须按修订逐因手动恢复。[关闭记录](../internal/relaygauge/quality_closure.go)独立于路由，无临时放行或恢复扫描。路由删后重加未单独实测。 | `TestQualityClosureUpgradeMySQL`、`TestQualityClosureOfficialIDMySQL`、`TestQualityClosureFingerprintMySQL` |
| 16 | #518、#520 | 最新有效人工结论不被待评作品覆盖，乙同步后用于选路。运行中指纹独立，重启继承有效关闭与恢复。恢复后重复旧证据不再关闭；同一作品改为过关再改回不过关则重新关闭，旧修订不能解除。计数独立见第 10 项，未与人工同步交错验证。 | `TestQualityClosureMySQL`、`TestQualityClosureLateReviewMySQL`、`TestQualityClosureRestartRouteOrderMySQL` |
| 17 | #511 | 本机同模型、同分组滚动 60 秒内 3 次合格失败冻结 5 分钟。成功清计数但不提前解冻，乙不受影响，重启清技术状态。健康读写零 SQL 不含失败历史或告警。 | `TestCodexRouteHealthRollingWindow`、`TestCodexRouteHealthSuccessAndWindowEdge`、`TestCodexRouteHealthNodeMySQL` |

## 统计、工作台、通知和迁移

| 项 | 子单 | 核对结果与边界 | 代表用例 |
|---|---|---|---|
| 18 | #515 | 启动补本机缺日，默认北京时间 00:30，可改时和手动按范围重算。未变完整日跳过；[日调度](../internal/relaygauge/ranking_worker.go)取代逐笔入队和周期扫描，启动、到点仍查候选日。 | `TestBackgroundRankingMySQL`、`TestGroupRankingsDailyScheduleMySQL`、`TestGroupRankingsDailyRebuildMySQL`、`TestGroupRankingsDailySkipCompleteMySQL` |
| 19 | #515、#516 | 按节点和开始日核对汇总与明细混读。午夜未发布、缺日、失效或发布失败时回退明细；跨日完成、中断、补算后核对失效及重建，样本未见重计或漏计。日切用模拟时刻和未决提交注入。 | `TestGroupRankingsDailyMixedMySQL`、`TestGroupRankingsDailyPendingCommitMySQL`、`TestGroupRankingsConcurrentBackfillMySQL`、`TestCodexPeriodDailySourcesMySQL` |
| 20 | #515、#516 | 按北京时间，近 7 天和近 30 天均含今天，最近 24 小时与自定义区间按精确边界。核对样本排名、费用、Token、首页、渠道、日趋势和明细下钻。分页与下钻只计终态，非分页排名可含已归组在途。 | `TestGroupRankingsCutoffMySQL`、`TestCodexPeriodCalendarBounds`、`TestCodexPeriodPartialMonthMySQL`、`TestCodexChannelDailyMySQL` |
| 21 | #516、#525 | 工作台与已授权桌面增量接口连续两轮无变化零 SQL；另核本机消息、检测进度及手动刷新对端历史。重启只取本机近 60 秒成功完成记录，RPM/TPM 从 1/23 到 3/28，重复终态不重计。双标签、重连和两轮心跳另见下方。持续开页与扩展增量轮询见第 27–30 项，首载和旧授权初始化另计。 | `TestWorkbenchNotificationTrafficMySQL`、`TestCodexRatesRestartMySQL`、`TestCodexPeerTerminalHistoryMySQL` |
| 22 | #514、#522 | 官方价按开关、时间和代理可用性核查，变价待确认。补算入口为启动、首次收录、确认调价或手动触发。已登录工作台按本机每站 6 小时自动核价，倍率变化不追改历史；手动、重试与可信差异另计。 | `TestOfficialPriceScheduleMySQL`、`TestOfficialPriceChangesMySQL`、`TestQuoteWorkspaceNodesMySQL`、`TestQuoteResponseEvidenceMySQL` |
| 23 | #522、#523 | 订阅等待零 SQL，未变只留必要刷新记录，代理按增改删保存。站点批次按组留断点，重启后仅原节点手动续作；模拟创建结果不明先核实，不重复创建专用 Key。 | `TestQuoteAndSubscriptionIdleMySQL`、`TestProxySubscriptionDeltaMySQL`、`TestRelaySyncManagedCheckpointMySQL`、`TestRelaySyncCreateFenceMySQL` |
| 24 | #524 | 仅来源节点触发模拟飞书，另一端可查站内历史但不接管，重启不补发。禁用无发送 SQL，站内通知仍写入；不证明外部送达。 | `TestFeishuSourceOnlyMySQL`、`TestFeishuDisabledTrafficMySQL`、`TestFeishuFailureAndRestartMySQL` |
| 25 | #524 | 保留首次通知。二次须启用、间隔内本机同组合有成功 Codex CLI 业务、到期仍最新未评，最多一次。无活跃不查库，重启不补发；明确回滚至多重试一次，提交未明不盲写。 | `TestReviewReminderRelayMySQL`、`TestReviewReminderLocalOnlyMySQL`、`TestReviewReminderLatestActiveWorkMySQL`、`TestReviewReminderReceiptMySQL` |
| 26 | #508、#513、#515、#520、#523、#525、#526、#527 | 真实旧版建库，停写排空后升级、反向转换、再升级。三份全备分别独立恢复，核对结构及 3→6→7 笔历史。无主记录不猜归属，乙的暂停批次不被甲接管。 | `TestSharedDatabaseUpgradeAndRollbackMySQL`、`TestCodexConflictingOwnersMySQL`、`TestIndependentRollbackDailyMySQL` |

### 第 21 项双标签与事件重连

在 `5d0e20f` 用模拟时钟和共用同一会话的两个事件流，核对断开期间完成一笔请求、重新连接、无关事件和两轮心跳。60 秒滚动窗口的 RPM/TPM 依次为 1/23、2/28、1/5。两个空连接池均无连接尝试。`TestWorkbenchTabsReconnectWithoutDatabaseReads` 在竞态检查下连续通过 10 次。

[首页双标签测试](../web/generation_ui.test.cjs)模拟两个独立页面。请求变化后各补一轮当期和历史摘要，其他事件和心跳只读变化版本与速率。该文件 161 项通过。这两项检查分别覆盖处理器与前端逻辑，实际数据库收发量由隔离窗口核对。

### 第 26 项独立演练

按[节点请求快照升级与回退](shared-database-rehearsal.md#节点请求快照升级与回退)，旧版 `d2e78e8` 与候选 `b318b72` 实际执行 `node request snapshots` 分支，用例通过（17.50 秒）。

- 升级前预览与首升核对三条关闭原因。合成路由中，`gpt-5` 同时命中人工和指纹，仅它可能停转；`gpt-5-mini` 有指纹异常但未配置渠道，`gpt-5.4` 已解除，不回填。重导后保留稳定身份，改判修订从 1 到 3，人工与指纹分别恢复。
- 独立副本仍有有效关闭，反向转换后清单为空，未启动旧版。原库无有效关闭，隔离旧版写入，旧版停机后及第三份还原后逐项核对同轮清单，含轮次共 27 项一致。再升级保留别名、四条关闭历史、指纹记录和桌面游标，未重复投递。
- 真实进程核对未配置模型的拒绝终态，成功重试使用包内代理与模拟上游。此演练不证明整库无损可逆，不能替代[实际回退前的隔离和质量核对](deployment.md#原地回退的质量核对)。

## 第 27–30 项

正式隔离流量结果与审计边界见[数据库流量复跑说明](db-traffic-527.md#实际结果-506--527)。18 个正式窗口均通过单窗审计，`audit527.py` 已重跑，原件未改写；这不等于跨窗比较器通过。

| 项 | 实际结果与边界 |
|---|---|
| 27 纯静置 | 不从 `quiet` 窗口签名推导独立场景结论。正式 A 未归因行有匹配身份查询的节点级签名（quiet/workspace 类签名：2 SQL、106 发送、484 接收字节）；诊断为 `formal=false`，不证明正式零 SQL或场景 R/T 总量。 |
| 28 页面持续打开 | 不从 `workspace` 窗口签名推导独立场景结论。正式 A 未归因行有匹配身份查询的节点级签名（quiet/workspace 类签名：2 SQL、106 发送、484 接收字节）；诊断为 `formal=false`，不替代页面场景正式总量对照。 |
| 29 正常空闲 | 三组配对 R/T 数值均下降 100%，但 A 小时 SQL 清理与 B 内存站点裁剪非等价，不判等价工作负载的 80% 目标通过。 |
| 30 正常中转 | 三组配对 R/T 降幅分别为 99.993097% / 99.988782%，均达到 80% 目标且无 P95 复查项；A 未归因身份查询与逐语句诊断签名一致，但原比较器仍标“待复查”。 |

以上仅为合成隔离场景结果，不外推生产负载或云费用；逐语句侧证不改写原始比较器结论。
