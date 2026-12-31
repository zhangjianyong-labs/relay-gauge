# 本机开发资源管理

在项目根目录用普通用户执行。需要 Git、Python 3.9+ 和本机 Linux 环境，不需要管理员权限或常驻服务。**只想查看时用 `resources list` 或 `preview`，不要用实跑测试代替盘点**：本机实跑会先复核并回收可再生成的受管遗留。

## 开工和收尾

```sh
./scripts/test.sh affected --dry-run
./scripts/test.sh affected --preflight
./scripts/test.sh resources list
```

- 先核对选测范围，再看预检。资源快照中的可用内存、可用交换空间和各存储余量按字节列出。多个目录可能共用同一文件系统；不要把它们的余量相加，也不要把 tmpfs 算成额外内存。轻量检查未验证写入时，`writable: null` 不代表可写。
- 重型预检还要实际写入并同步探测文件。即使磁盘看起来有空间，也可能受配额、文件节点或权限限制。实跑准入不足时会尝试回收合格遗留、降低新增并发、延后再检查；仍不足就暂停。恢复相应目录的写权限或配额、等待在途任务释放预算后，重跑原命令。不要终止其他任务、删全局缓存或减少验收范围。原有[重型回归协调](test-environment.md#重型回归协调)仍生效。
- 范围正确后运行 `./scripts/test.sh affected`。本机实跑在 Git 公共管理目录的私有子目录 `relay-gauge-runs` 下登记独占资源，例如本轮脚本编译缓存。退出时仅处理本任务本轮的资源。CI、选测预览、只读核验和单独预检不触发自动回收。历史目录和工作树须另选范围、人工确认。
- 工作树按任务分开；每轮的[临时数据库](mysql-test-environment.md)、浏览器用户数据和报告不共享。用 `--report` 指向仓库外私有目录中的新文件，不要把成果放入受管临时目录。开发报告不能替代[正式验收](test-environment.md#正式验收与只读核验)。

## 查看、预览、确认

```sh
./scripts/test.sh resources list
./scripts/test.sh resources preview
# 逐项核实所有 eligible 对象都已获准回收，再将占位值换成本次 digest
./scripts/test.sh resources apply --confirm '<DIGEST>'
./scripts/test.sh resources list
```

默认范围是本仓库关联工作树共同的登记区，不仅是当前任务。预览 JSON 的 `items` 按资源列出依据；`resource_id` 区分实例，`task_id`、`run_id` 区分任务和轮次。共享依赖可能关联多个 `run_ids`。关联记录不授予删除权限；清单为空只说明本次范围没有记录。

| 预览状态 | 如何处理 |
| --- | --- |
| `eligible` | 候选，执行时仍需重新核实身份、内容、占用和保护条件 |
| `busy` | 正在使用或锁冲突，等使用者正常结束 |
| `protected` | 共享、指定保留、含成果或其他保护条件，查看 `reason` |
| `unknown` | 无法证明归属、状态或可再生成性，保留并向原任务核实 |

`apply` 针对**整个所选范围**，不能按路径指定单项删除。保持同一工作树和参数；缺少确认、预览后发生变化或摘要不匹配时，停止并重新预览。不要自动把新摘要传给执行命令。即使摘要匹配，复核时发生竞争也可能保留对象。

逐项看 `removed`（已回收）、`retained`（保留）、`partial`（仅完成部分）或 `failed`（失败）。退出码为零不等于所有项目都已删除。只对合格独占对象参考 `estimated_bytes`；实际值看 `actual_bytes` 或工作树的 `released_bytes`。值为 `null` 表示无法可靠计量，查看 `actual_reason` 或 `reason`，不要用估算或其他任务同时写入时的磁盘差额代替实测。

## 保留与异常恢复

- 在核实过的受管实例目录放置 `.keep` 可阻止回收；在登记区根目录放置 `.keep` 可保护整个登记区。先与使用者协调，避免在清理过程中改动。不要改写登记文件，或将用户数据、备份、正式证据移入临时目录。
- 正常结束、测试失败或可处理中断时都会尝试收尾。回收期间被强制中断时，留在暂存阶段的实例也须重新核验。先用 `list` 和 `preview` 查看遗留；仍有进程使用时等待退出。下次本机实跑会重新核实，也可按上述流程手动确认。清理失败或部分完成不算成功：先核实剩余内容与权限，修复原因后重新预览。身份缺失、链接异常或状态不明时保留，不要补造登记或强删。
- 执行后再盘点，核对既有报告、保留对象和其他任务仍可用。无合格对象就结束，不为达到固定释放量扩大范围。对外只记录脱敏状态、数量、原因和可确认的计量结果，不粘贴本机路径、配置、进程原文或原始日志。

## 显式范围：历史资源与工作树

以下两组参数互斥。`list`、`preview`、`apply` 均使用相同的范围参数。只从不会被移除的工作树运行。

```sh
./scripts/test.sh resources preview --legacy-root '<PRIVATE_PARENT>'
./scripts/test.sh resources preview --worktrees '<BASE>'
# 只执行已授权且刚刚逐项核实的那一组
./scripts/test.sh resources apply --legacy-root '<PRIVATE_PARENT>' --confirm '<LEGACY_DIGEST>'
./scripts/test.sh resources apply --worktrees '<BASE>' --confirm '<WORKTREE_DIGEST>'
```

**历史资源**：指定本人独占、权限为 0700 的项目私有父目录绝对路径，不传家目录或全局缓存。只检查有限候选，包括直接关联工作树里的旧 Go 编译缓存、虚拟环境和构建产物。环境和产物不能证明独占且可再生成时仅报告。缓存名称、年龄和进程编号均不能证明可删除；根目录、工作树或缓存上的 `.keep` 可阻止历史缓存回收。

仅原任务确认已停用、独占、可再生成且无需保留的关联树资源才可移交。先在目标树用 `git rev-parse --absolute-git-dir` 核实该树独立的 Git 管理目录。对应的移交文件须是本人所有、权限 0600、只有一个链接的普通文件。内容为资源目录当前的十进制 `st_dev:st_ino:st_ctime_ns`、一个空格、目录名和换行。工具不代为移交，没有独立依据不要创建或刷新移交文件。

| 移交文件 | 仅允许的历史副本 |
| --- | --- |
| `exclusive-disposable-gocache` | 结构与内容可核实的 Go 编译缓存，排除默认缓存及当前配置使用的缓存 |
| `exclusive-disposable-venv` | 同版本 CPython 引导环境，解释器为完整副本，无链接、激活脚本、已安装依赖或其他额外内容 |
| `exclusive-disposable-build` | 文件集合与该树 HEAD 的浏览器扩展运行文件白名单匹配、内容逐字节相同的平铺暂存副本 |

所有使用者都须遵守移交约定。移交后不得再使用或写入目标。工具会复核内容、锁和可见占用，但锁无法阻止不遵守约定的进程并发写入。无法保证时保留该资源，工作树移交同样适用。回收部分完成或失败时停止处理余项，核实后重新预览。

**工作树**：先用 `git worktree list` 在本机核对目标。需要保留时用 `git worktree lock` 锁定关联树，或在树根放置 `.relay-gauge-keep`。主工作树、当前树、活动或锁定的树、含未保存内容（包括未跟踪或忽略文件）的树都不应移除。分支只盘点，不自动删除本地或远端分支。

- `BASE` 是已包含成果的本地目标分支，不是待删分支。实施树 `task/<编号>` 可对照 `integration/<编号>`、`reg` 或 `main`，集成树只能对照 `reg` 或 `main`，且必须已结束交付。
- 仅在原任务核实无遗漏、完成移交并能唯一对应预览条目后，在目标树独立 Git 管理目录提供权限 0600 的 `relay-gauge-release.json`。实施树格式为 `{"resource_id":"<目标树的资源标识>","state":"integrated"}`，集成树的状态为 `delivered`。不要用预览摘要代替实例标识。无法对应时保留，不按顺序猜测。
- 退出目标树并重新预览。移交声明不替代 Git 祖先关系、内容和占用核验；工单关闭或工作区干净都不够。执行后用 `git worktree list` 核对，不强制移除。

## 共享工具

保留兼容的 Go 构建与模块缓存设置，不借用其他任务的私有目录。受控 Python 环境按解释器和 `requirements.txt` 区分，浏览器程序按 Playwright 版本匹配。用 `python3 -I -B scripts/resource_dependencies.py path` 或将末尾参数改为 `browser-path` 查看本机位置。首次准备见 [依赖入口说明](../scripts/resource_dependencies.py)，仅在没有使用者时操作，不覆盖现有目录。未配置受控环境时只使用系统环境或当前工作树的虚拟环境；受控环境不匹配时先核对依赖和 Chromium，不绕过预检。共享工具不等于复用测试结果。
