---
id: mod-tools
type: module-design
status: draft
title: internal/tools:五个业务工具、注册表与执行器
parent: eihelp-architecture
tags: [eihelp, module, ch02]
---

# internal/tools

## 职责

工具层:五个业务工具(eino `InvokableTool`)、按名字管理的注册表、带超时 / 重试 / 并行 / 上限的执行器。工具只做"拿到参数 → 查库 / 算一下 / 写一行 → 返回一段 JSON 文本",不知道模型、HTTP 和会话编排。

## 五个工具

| 工具 | 对模型暴露的参数 | 行为 | 数据源 |
|---|---|---|---|
| `query_order` | `order_id` | 订单状态 / 金额 / 商品 / 下单时间 | mock,以入参为 fnv 种子,可复现 |
| `query_product` | `product_name` | 价格 / 库存 / 规格 / 评分 | mock,可复现 |
| `query_logistics` | `order_id` | 快递 / 运单号 / 状态 / 位置 / 预计送达 / 时间线 | mock,可复现;快递公司与运单号前缀一致 |
| `query_faq` | `keyword` | `SearchFAQ` 最多 3 条;命中空返回 `found:false + 未找到` | 真实查 `faq` |
| `create_ticket` | `description`, `ticket_type`(售后 / 投诉 / 咨询) | 当日流水号 `TKyyyymmddNNN` 写 `tickets`,会话置「已转人工」 | 真实写 `tickets` |

参数 struct 上的 tag(`jsonschema:"required"` / `enum=…` / `jsonschema_description`)就是模型看到的 Schema;工具描述写清"什么时候调我"。`create_ticket` 的 `conversation_id` 由 `WithConversationID(ctx)` 注入,不暴露给模型。所有工具自己校验空参数与枚举。

## 注册表与执行器

- `Registry`:名字 → 工具 + `Policy{Retry, Write}`;重名报错;`Infos()` 给 `WithTools`,`Names()` 按字母序。
- `Executor.Run(ctx, toolCalls)`:结果顺序与调用一致;参数非 JSON 不重试;每次尝试带超时;读工具失败重试 1 次、写工具不重试(无幂等设施);并行上限与单轮工具数上限相同,超出标 `Skipped` 不执行;错误文本为 `工具 X 执行失败:…`,超时归为错误;整体 ctx 取消时未完成的标"调用已取消"。
- `Result{OK, Output, Err, Elapsed, Attempts, Skipped}` 既用于回灌,也用于落库与页面徽章。

## 边界

- 允许依赖:eino `tool` / `utils`、`store`(仅 `query_faq` 与 `create_ticket`)。
- 禁止:被 `api` 直接依赖;知道 SSE 帧长什么样;工具里出现任何厂商专有逻辑。
