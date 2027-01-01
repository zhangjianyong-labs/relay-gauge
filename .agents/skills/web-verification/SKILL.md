---
name: web-verification
description: 验证 RelayGauge 评审中心、确认弹窗的页面改动，排查点击超时、窄屏布局和关联 API 异常。限本机隔离试点。
---

从仓库根目录运行。按[本机测试环境](../../../docs/test-environment.md)核对授权和清理，清除 RELAYGAUGE_LIVE_PRICE_TEST。仅用临时工作台和模拟上游。无需连接个人 Chrome。

1. 先看已有选测证据，确认对应当前改动。展开集成范围前运行 `./scripts/test.sh affected --dry-run`。已覆盖的操作无需重复。核对当前提交、测试入口和运行器预检的 Chromium 与 Playwright 版本。缺少依赖时按[工作树内离线准备](../../../docs/test-environment.md#当前-python-无法加载-playwright)处理，新设备见[接入与对照](../../../docs/web-verification.md)。
2. 对浏览器故障先运行下方自检，检查输入、真实点击、截图及故障对照。若交互式 Chrome 找到按钮却一直等待稳定，比较动画帧与计时器，使用独立 Chromium 重放。保留首次失败。不用强制点击、脚本触发或放宽断言代替用户操作。
3. 评审中心和确认弹窗运行 `review`，其中已包含自检。根据运行器的失败阶段和脚本行号区分自检与工作台失败。改动 `web/detection.js`、`web/app.js` 或共享样式涉及本试点时，若选测未包含 `review`，单独运行该场景。关注登录返回、跨会话待评移除、保存反馈、重新打开后的状态和长内容弹窗。需要视觉证据时按文档设置私有目录，查看实际截图，检查遮挡、文字、操作可达性、间距和滚动。失败时检查合成弹窗的 `-failed.png` 现场图（如有）。检查报告中的异常及 HTTP 状态，按触发动作判断是否预期。对无法解释的失败用 `./scripts/test.sh serve` 在全新隔离配置中复现，先核对本轮临时地址、工作区和版本。实例身份不明或清理异常时停止写入。用完关闭本轮页面，按 Ctrl+C 退出，确认工作台、浏览器子进程和临时库已清理。手动结果只用于诊断。禁止将登录过程写入 Trace。
4. 涉及 API 时结合变更选择现有隔离用例，按请求编号核对模拟上游、持久化和刷新结果。不要用浏览器截图推断数据库行为。修复新增问题后复验，报告历史问题。正式验收沿用项目原流程。

```bash
unset RELAYGAUGE_LIVE_PRICE_TEST
python -B scripts/review_probe.py
./scripts/test.sh accept --scenario review
```

核对退出码、预检、场景通过信号、临时 MySQL 与工作台清理。预检阻断时标明业务未运行。汇报范围、结果、未验证项和清理状态。按[试点记录](../../../docs/web-verification.md#真实任务记录)汇报适用的真实 UI 任务。
