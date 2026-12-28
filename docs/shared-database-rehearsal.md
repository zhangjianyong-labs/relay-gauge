# 共库升级与回退演练

演练使用独立 MySQL、测试上游、合成凭据和回环监听地址。本文保留早期采用数据库备份和恢复的历史验收过程。当前版本见[安全回滚操作手册](billing-upgrade.md)，结构变更前须备份、排空写入。

## 验证构建与数据库

- 切换前使用旧版单实例构建。该版本支持库身份只读核对，运行期间持有整库工作锁。二进制 SHA-256 为 `1dc712f8918276c0a38994060fea373a68692e98d9bc775c6eba486a65f187ca`。
- 2026-12-10 的本机双进程演练中，A、B 均使用 SHA-256 为 `2a94bd541626a648663e0081bc01d3ea4580a97750a5476386668c3cd6f2d4eb` 的拟部署构建。替换一端时，重新核对两端组合的验收记录。
- 本机演练使用 MySQL 8.4.13。数据库结构指纹按表引擎与排序规则、列类型与约束、索引列顺序计算，独立于库名和行数据。

| 检查点 | 数据库结构 SHA-256 | 备份开始时间（UTC） | SQL 备份 SHA-256 |
| --- | --- | --- | --- |
| 切换前 | `c2777686c8c3028de161f4c5dd17860161884bbef2492092e50f636f4f7a760d` | 2026-12-10 07:59:54 | `1fb981e32553a25255fc1adc7be585e42332c6745e786290cbd460b4d006bf09` |
| 切换后 | `a083ae563482ee1ba78756d852796de70b9c5cde1de5dbd6c2d47cabd37df8b9` | 2026-12-10 07:59:54 | `4226cd686a11fcec8abc31cfbd12686c7e3d2e576468d593e6c58f7484050023` |

## 升级与回退检查

| 阶段 | 核对结果 |
| --- | --- |
| 停写与排空 | 两次停写均暂停新生成、同步和渠道切换。已受理的生成完成，数据库未完成生成计数归零。已领取的同步任务通过原入口回报结果，核对批次完成、活动站点归零、浏览器任务清空。测试 New API 客户端完成已受理的渠道切换后，通过 TLS 测试接口回读渠道 7 处于启用状态，切换前后模型分别为 `gpt-5` 与 `gpt-5-mini`，测试上游核对了凭据和写入次数。 |
| 停止旧服务 | 确认进程退出、整库锁释放且旧账户零会话。旧服务由测试进程直接启动，退出后没有自动重启。 |
| 切换前备份 | 在停写后保存一致的 SQL 备份。主密钥、MySQL 配置和访问密码另存于独立的私有目录。 |
| 单入口升级与第二入口接入 | A 通过库身份核对后执行升级。B 使用错误密钥时核对失败，A 仍可预览历史作品。B 改用原密钥后接入并预览同一作品。两端可读取共享渠道设置，升级前后的库身份密文、分组凭据密文及渠道管理令牌密文一致。新生成向测试上游发送了预期分组凭据。 |
| 退役旧账户 | 保留查询权限，撤销建表、插入和更新权限。新版运行时和新版两端退出后，旧版的只读预检均通过，启动在建表权限检查处失败，直接更新站点的 SQL 也被拒绝。 |
| 新版快照 | 第二次停写排空后，先停 B，A 仍能读取新增作品，再停 A 并备份。将快照恢复至独立库，新版可预览切换前后的作品并读取切换后的默认模型设置。 |
| 完整回退 | 将升级前快照恢复至另一独立库。旧版使用恢复库的身份配置和原主密钥启动，可预览升级前作品并继续生成。回退库可用数据截止于升级前备份，切换后新增作品及配置完整保留在新版快照中。 |

MySQL 撤回库级授权后，既有连接可能继续持有该授权，直到重新选库或重新建立连接。演练在撤权前核对旧账户会话归零，再通过新连接验证失效。SQL 快照、主密钥及凭据配置存放在仓库之外的私有目录。

同一对构建通过双入口生成验收。并发提交同组共用编号，只由首次受理的入口请求上游。两端共用四个执行名额，排队项按受理顺序取得名额。正常停机、强制退出和 MySQL 工作会话中断均释放受影响实例的任务及名额，另一端继续工作。幸存入口可继续生成并重试失败任务，迟到结果无法覆盖已失败的历史。

## 隔离节点实机复验

两台主机各运行一份上述拟部署构建，分别核对二进制 SHA-256。远端验收节点在独立数据目录启动禁用 TCP 的 MySQL 8.4.11。先启动远端验收节点测试入口，再由本机通过 SSH 转发的私有 Unix socket 核对库身份及主密钥并接入。该库的结构指纹为 `a083ae563482ee1ba78756d852796de70b9c5cde1de5dbd6c2d47cabd37df8b9`。所有账号、站点、凭据和上游都是测试数据。

| 操作 | 实测结果 |
| --- | --- |
| 两端同时提交生成 | 两端均收到任务 `3`，仅远端验收节点上游收到一次请求；两个入口均能预览作品。终态后从本地提交得到任务 `4`，仅本地上游收到一次请求。 |
| 已打开的工作台查看更新 | Chromium 145.0.7632.6 加载扩展 1.7.8，分别在隔离测试工作台的受信首页建立独立登录。测试浏览器将这两个首页的请求分别送到本机和远端验收节点的隔离后端，将官网请求送到已登录测试账号的 TLS 模拟站点。 |
| 关闭发起页并跨端接续（旧版） | 本机发起批次 `48867ee362d7492d172050e0`，远端验收节点页面自动显示 1/2。关闭本机页后，远端验收节点显示「继续更新」。点击后原批次达到 2/2，先完成的站点保留原结果。模拟官网的完整目录确认旧分组已移除，数据库将其标记为不可用。 |
| Codex 选组与客户端凭据 | 在一个入口切换分组后，两端的模型目录均从测试模型 A 变为 B；轮换后两端接受新 Key、拒绝旧 Key，撤销后两端都拒绝新请求。同一构建还在两台主机各自的隔离网络访问 TLS 模拟上游，实测新请求携带所选组对应的专用 Key，切组前后的凭据标识分别为 `A-id` 和 `B-id`。 |

以上跨端接续记录来自旧版。现行[站点同步](relay-stations.md#本节点批次并发与手动续作)仅使用本节点名额和[本地互斥](../internal/relaygauge/relay_station_lock.go)，通过共享的专用 Key 操作记录避免重复创建。

渠道切换用两个上述候选进程、同一 TLS 模拟 New API 和独立 MySQL 8.4.13 实测。后台先写时，另一入口的手动切换在 2 毫秒内收到 HTTP 409，两端回读都是分组 A。手动先切到 B 时，后台恢复后重新检查归属，两个入口都读到 B，测试上游没有收到迟到的 A 配置。

## 站点同步切换与回退

1. 停止所有旧版同步写入，备份数据库，在隔离库验证备份可还原。保留各节点稳定且互不重复的标识。
2. 启动新版时增建 `relay_node_sync_batch` 和 `relay_node_sync_progress`。核对原 `relay_sync_batch`、`relay_browser_progress` 与 `relay_key_operations` 数据仍在。旧批次仅按可靠站点编号补齐缺失历史。用[双节点回归](../internal/relaygauge/relay_sync_shared_test.go)核对无主任务不会启动、原节点重启后等待手动继续及创建结果不明时只回查。
3. 回退前停止新版写入，另存最新备份，逐项核实官网已执行的操作及未决记录，避免用旧备份覆盖新建 Key 的关联。旧版无法续作新版批次。保留新增表，确认旧版不会重放历史任务或重建未决 Key 后再开放同步。

## 2026-12-10 逐模型路由复验

本机与远端验收节点使用同一个独立 MySQL 8.4.11，各运行一份 SHA-256 为 `87761f404a10bc2eaca9c7f6733e16ddbaddad4a5c101a17112f3cc2381880c4` 的候选程序。三个 TLS 测试上游分别核对请求模型、目标地址和分组凭据标识。两个入口共用一把测试客户端 Key。

| 检查 | 两个入口的实测结果 |
| --- | --- |
| 独立路由 | 两端请求 `gpt-5.4` 均抵达 A 组，请求 `gpt-5-mini` 均抵达 B 组。从远端验收节点只将前者改到 C 组后，两端分别命中 C、B，并携带对应分组的凭据。 |
| 轮换 | 从远端验收节点轮换后，新 Key 在两端沿用 C、B 路由。旧 Key 查询目录及请求两个模型均收到 HTTP 401，上游新增请求数为零。 |
| 撤销 | 本机和远端验收节点各自收到在途流的首个文本增量，再从本机撤销 Key。随后向两端发起的新请求均返回 HTTP 401；两个测试上游各自的请求数保持 7。放行在途流后，两端都收到了 `response.completed` 并正常结束。 |

原版仅支持一个全局选组。迁移测试分别从已有数据库配置和旧版配置文件启动，验证原客户端 Key、模型映射和之后的显式选组在重启后仍可用。另用部署候选完成独立库升级与回退演练，升级后的数据库结构指纹为 `3728592bdb0f639f92bcd0e9caa7daad2d11f90f947fe892307f5194b7147c42`。

## 复验

### 节点请求快照升级与回退

从仓库根目录运行以下 Bash 命令。需要本地已有旧版提交、两版的 Go 构建依赖及[隔离 MySQL 工具](mysql-test-environment.md)，包括 `mysql` 和 `mysqldump`。临时目录须允许执行。若要保留三份 SQL 全备，事先将 `PELICAN_TEST_BACKUP_DIR` 导出为仓库外的私有目录。测试配置和密钥仅在本次测试中使用。

```bash
(
  set -euo pipefail
  work=$(mktemp -d)
  trap 'rm -rf -- "$work"' EXIT
  mkdir "$work/src"
  git archive d2e78e82d214286ccf395d2c2b28139b5eca57b6 | tar -x -C "$work/src"
  go build -C "$work/src" -trimpath -buildvcs=false -o "$work/legacy" ./cmd/relaygauge
  go build -trimpath -buildvcs=false -o "$work/candidate" ./cmd/relaygauge
  export PELICAN_TEST_WORKBENCH_LEGACY="$work/legacy"
  export PELICAN_TEST_WORKBENCH_A="$work/candidate" PELICAN_TEST_WORKBENCH_B="$work/candidate"
  python3 -I -B - <<'PY'
import os, subprocess, sys
sys.path.insert(0, "scripts")
import run_tests as runner

env = runner.test_environment(os.environ, "quick")
for name in ("PELICAN_TEST_WORKBENCH_LEGACY", "PELICAN_TEST_WORKBENCH_A",
             "PELICAN_TEST_WORKBENCH_B", "PELICAN_TEST_BACKUP_DIR"):
    if name in os.environ:
        env[name] = os.environ[name]
with runner.temporary_mysql(env, False):
    subprocess.run(["go", "test", "-count=1", "-v", "-run",
                    "^TestSharedDatabaseUpgradeAndRollbackMySQL$", "./internal/relaygauge"],
                   env=env, check=True)
PY
)
```

核对旧版、A、B 的构建摘要和日志中的 `scenario: node request snapshots`。旧程序真实建库后，夹具按表结构选择场景。缺少旧版导致的跳过、用候选替代旧版或跑到早期渠道场景均不能作为本轮证据。

旧程序建表后，夹具在旧表中写入合成作品、路由及三笔已完成的指纹检测。由旧程序判一份作品不过关、解除一笔指纹异常并领取桌面通知。较新的作品保留未评审状态。复演须看到以下三次独立恢复、质量核对日志和最终用例通过，不能只凭结构摘要验收。

| 全备与恢复点 | 应核对的结果 |
| --- | --- |
| `before-upgrade.sql` | 停写原库和恢复库均执行[升级预览](../internal/relaygauge/quality_closure_preview.sql)。旧策略仅提醒，仍须列出三条关闭原因：`gpt-5` 人工与指纹均命中，只有它可能停转；`gpt-5-mini` 有指纹异常但无配置渠道；`gpt-5.4` 已解除，不回填。旧程序在恢复库读回作品、指纹判定和解除操作，已领取通知不重发，读三笔请求并可独立追加。 |
| `after-upgrade.sql` | 原库执行请求扩列脚本，A 首升核对三条关闭和一次性标记。候选包内同步用同账号、同 Key 的合成快照升级分组编号，B 仍读到同一关闭修订。原作品改判过关再改回不过关，修订从 1 到 3；恢复人工原因后仍受指纹限制，再分别恢复两笔指纹并领取两条新通知。重启及恢复后核对四条关闭历史（一条被替代、三条已恢复）、远端别名、指纹操作、桌面游标、六笔请求和 B 的暂停批次。 |
| `before-reupgrade.sql` | 仅在下述回退核对通过后，旧程序追加第七笔请求。从全备恢复后核对同轮清单，保留 A、B 的身份再升级。两端均不得重放关闭或桌面通知，旧修订改判返回 409。核对全部及本端请求、无主历史、重试序号、补算费用、排名、价格计划、配置提交和历史日修订。B 可继续原批次，A 不接管；专用 Key 绑定保留，未决操作只允许回查。 |

**回退分两条路径，不能为回退而解除关闭。** 第二份全备完成后：

- 仅在独立恢复库，由候选把待评作品判为不过关。停机后执行请求反向脚本，确认有效关闭仍在、[回退清单](../deploy/quality-rollback-check.sql)为空，记录 `quality rollback blocked`。该副本不启动旧程序。
- 原库须无有效关闭。反向转换后核对切换标记已清除、日汇总全部失效且修订各增加一次。检查自动检测和恢复已禁用、任务已排空、清单非空且有本轮标识，才可启动隔离旧程序。测试客户端只读指定历史和状态，只允许未配置模型的本地请求写入；明确验证评审与桌面领取入口被拒绝。旧程序全部停止后、第三份还原后分别逐行比对原清单，另核桌面游标。任一不符即停止，不签发再升级确认。核对 `quality rollback allowed` 和再升后的 `quality re-upgrade`。

本场景不执行真实指纹采样、远端同步或桌面扩展，也不允许回退期间产生质量增量。配置渠道全关闭是风险提示，不代表已验证上游可达。请求转换不保证整库可逆；实际部署按[原地回退的质量核对](deployment.md#原地回退的质量核对)隔离和复核，无法证明隔离时保持停写。

每次全备前，测试入口拒绝新写，核对进程退出、测试账号会话归零和生成、中转、指纹任务排空。每份全备恢复到独立库并比对结构指纹。首次升级和回退再升级均在核验备份后，向 A 的配置目录写入有效期 15 分钟、权限 `0600` 的 `endpoint-upgrade.json`，包含目标库身份、两端持久节点 ID 和隔离、停写、排空确认。`-check-db` 后正常启动 A，成功后删除确认文件。回退后再升级时，先验证缺少确认文件和沿用首轮格式的确认均被拒绝，再从恢复库的 `independent_cutover_epoch` 读取本轮 `epoch` 填入 `rollback_epoch`，核对切换完成标记已恢复。切换完成后 B 和重启不再出具。

真实进程用未配置的合成模型验证 HTTP 503 和失败终态持久化。成功重试由候选包内代理、内存模拟上游和真实数据库记录器在 B 启动前写入。隔离依靠测试进程直接起停、无自动拉起和私有临时库，实际部署仍需独立落实旧入口隔离和停写。

### 早期渠道场景

历史演练的旧版不包含在此代码快照中。须另行提供符合相应迁移前条件的可信旧版二进制。早期共库演练应看到 `scenario: legacy channel management`，渠道下线专项使用单独的 `PELICAN_TEST_WORKBENCH_PRE_RETIREMENT`。三个场景分别核验。

早期候选二进制使用 Go 1.25.0（linux/amd64）构建。

```sh
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o relaygauge ./cmd/relaygauge
sha256sum relaygauge
```

按[MySQL 集成测试环境](mysql-test-environment.md)运行 `full`，由编排器建立本轮私有临时 MySQL、Unix socket、随机库和授权账号。无需预设数据库连接。共库仅指本轮多个测试进程连接同一个临时库，模型请求使用模拟上游。演练还需要 `mysql` 和 `mysqldump`。如需保留两份备份和分开保存的旧配置，将 `PELICAN_TEST_BACKUP_DIR` 指向仓库之外的私有目录；否则省略该变量。运行日志记录备份时间、校验值和结构指纹。

```sh
PELICAN_TEST_WORKBENCH_LEGACY=/path/to/legacy-relaygauge \
PELICAN_TEST_WORKBENCH_A=/path/to/candidate-a \
PELICAN_TEST_WORKBENCH_B=/path/to/candidate-b \
PELICAN_TEST_BACKUP_DIR=/path/to/private-backups \
./scripts/test.sh full
```

渠道管理下线的专项演练从仍支持渠道管理的双入口版本启动，使用同一测试库依次运行旧版、候选版和旧版。演练核对分组、模型清单、凭据密文、生成记录及作品预览，并验证旧版回退后能读取原目标配置。上面的共库升级演练继续检查生成与浏览器同步排空；历史版本的渠道切换实测记录见本页「升级与回退检查」。

```sh
PELICAN_TEST_WORKBENCH_PRE_RETIREMENT=/path/to/relaygauge-before-retirement \
./scripts/test.sh full
```

分别核对 `TestSharedDatabaseUpgradeAndRollbackMySQL` 和 `TestNewAPIChannelRetirementUpgradeAndRollbackMySQL` 是否实际执行，不能将缺少旧版时的跳过计为通过。并发检查另用 `./scripts/test.sh race`。如需验证[真实 Codex CLI](codex-cli.md#开发复验)，为一次 `full` 指定本机可执行文件：

```sh
RELAYGAUGE_TEST_CODEX=/path/to/codex ./scripts/test.sh full
```

`full` 不含浏览器。另用 `./scripts/test.sh accept` 运行本机浏览器套件；它不代表上文双机历史场景已经重演。
