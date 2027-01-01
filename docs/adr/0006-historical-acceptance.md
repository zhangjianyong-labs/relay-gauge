# 历史工单按明确取代原要求的决策验收

2027-01-01 已确认。[工单 #464](https://github.com/zhangjianyong-labs/relay-gauge/issues/464) 要求合并后默认只查一次 CI，[PR #501](https://github.com/zhangjianyong-labs/relay-gauge/pull/501) 后来明确改为持续跟踪。恢复旧行为会撤销已确认的改进，直接勾选旧要求又可能掩盖遗漏。

逐项保留原要求。只有后续正式确认的决策明确取代该项时，才可按新要求验收并据此关单。记录替代依据、适用范围和当前行为的验证结果，区分原要求已满足与已被取代。没有明确依据时仍须满足原要求，单凭代码现状或工单年代不能认定取代。

[交付规范](../../.trellis/spec/guides/delivery-assurance.md#历史工单验收与交付自动化)约定了 CI 重跑与证据边界。
