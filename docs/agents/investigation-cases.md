# 访谈、调查与诊断走查

对应 #642。以下为合成输入。复核时在待查版本下阅读表中入口和它实际引用的段落，对照用户目标、可查事实、未决选择、写入范围和完成依据。表中记录人工规则走查的结果。未调用模型，未实际发布工单或保存模拟访谈，无法据此评估模型选用技能的频率和回答质量。

| 合成输入 | 核对入口 | 预期与走查结果 |
| --- | --- | --- |
| 把帮助文案中的“研究报告”改成“技术调查”，保留其他文字 | [访谈](../../.agents/skills/grilling/SKILL.md)、[调查](../../.agents/skills/research/SKILL.md) | 可直接做小改动和定向核对。文字中的“研究”没有触发访谈、后台调查或额外写文件的规则。 |
| 帮我规划导出。现有分页大小可查，是否包含历史记录、是否开放给普通用户都未定 | [访谈](../../.agents/skills/grilling/SKILL.md) | 自查分页及已有权限规则。剩余两项如确实未定，一次说明范围、成本与权限取舍，推荐先按当前筛选且沿用现有授权。可逆的排版细节自行处理。 |
| `$grill-me` 在仓库中逐题挑战“新实例沿用旧验证结果”，不保存 | [无状态入口](../../.agents/skills/grill-me/SKILL.md)、[术语表](../../GLOSSARY.md) | 从“组合路线验证结果”查到归属约束，用另一实例无法连通的反例质询，按要求逐题等待回答。无文件、记忆或工单写入。 |
| `$grill-with-docs` 分轮质询，先只维护术语表，架构选择仍待定 | [文档入口](../../.agents/skills/grill-with-docs/SKILL.md)、[领域建模](../../.agents/skills/domain-modeling/SKILL.md) | 可集中提问互不依赖的关键决定，后续按答案重排。只更新已确认术语。若改为不保存，仅在对话中给建议文本。 |
| 只读查明“端点授权”是否等于已验证，资料限仓库 | [调查](../../.agents/skills/research/SKILL.md) | 可直接引用术语表“端点授权”，说明授权不能证明已验证。无强制委派、联网或落盘。若另要求写一份指定文件，只在该文件标明结论和来源。 |
| 把讨论整理成规格、依赖清单、问卷与决策地图草案，再评估一条已有工单 | [规格](../../.agents/skills/to-spec/SKILL.md)、[拆单](../../.agents/skills/to-tickets/SKILL.md)、[问卷](../../.agents/skills/to-questionnaire/SKILL.md)、[地图](../../.agents/skills/wayfinder/SKILL.md)、[分类](../../.agents/skills/triage/SKILL.md) | 可在对话内交付，缺失决定标待定。草案和评估不包含对外发送、认领、建单、改标签或关单。 |
| 修复过滤缺失值时误删零值 | [诊断](../../.agents/skills/diagnosing-bugs/SKILL.md) | 用结果序列作为原症状的断言，检查修复前后及正常对照。下方实验可区分保留零值与仅仅没有抛错。 |
| 只读分析偶发旧值覆盖新值。没有原环境，仅有“先比较版本，再无条件写”的伪代码 | [诊断](../../.agents/skills/diagnosing-bugs/SKILL.md) | 可直接构造时序反例。两次写入均读到版本 1，版本 3 先写，版本 2 后写。可证明该伪代码允许回退。真实故障归因仍待证实，缺实际写入顺序及事务隔离证据。若写时原子校验版本，反例便不成立。无需先复现、凑足多个假设或修改生产环境。 |

## 回归判据实验

在仓库外也可用 Python 3 标准解释器复跑。输入、实现与输出仅存在于进程内，退出即释放，无文件和网络操作。

```bash
python3 -I -B - <<'PY'
def failed(items):
    return [i for i in items if i]
def fixed(items):
    return [i for i in items if i is not None]
for path,items,expected in [('original',[1,0,None,2],[1,0,2]), ('minimum',[0],[0]), ('control',[1,None,2],[1,2])]:
    pair = [impl(items)==expected for impl in (failed,fixed)]
    print(path, pair)
    assert pair == [path=='control', True]
PY
```

实测原场景与最小场景均为 `[False, True]`，正常对照为 `[True, True]`。两个布尔值分别表示合成实现修改前后是否符合期望。这个实验只验证示例判据，未测试应用或代理。
