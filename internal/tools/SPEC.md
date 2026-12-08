---
id: mod-tools
type: module-design
status: draft
title: internal/tools:五个业务工具、注册表与执行器
parent: eihelp-architecture
tags: [eihelp, module, ch02, ch03]
references: [mod-kb]
---

# internal/tools

## 职责

工具层:五个业务工具(eino `InvokableTool`)、按名字管理的注册表、带超时 / 重试 / 并行 / 上限的执行器。工具只做"拿到参数 → 查库 / 算一下 / 写一行 → 返回一段 JSON 文本",不知道模型、HTTP 和会话编排。

## 五个工具

| 工具 | 对模型暴露的参数 | 行为 | 数据源 |
|---|---|---|---|
| `query_order` | `order_id` 或 `phone`(都可选,至少一个) | **订单列表**:按单号恒一条;按手机号挂 1~3 单,模型看到多条自己追问"哪一单";手机号格式不对 → 空列表 + "未查询到相关订单" | mock,以入参为 fnv 种子,可复现;`buyer_phone` 脱敏 |
| `query_product` | `name`(关键词)或 `category`(分类)(都可选,至少一个) | **商品列表**,最多 10 条;超出截断并标 `has_more:true` + "还有更多商品,建议引导用户缩小范围" | mock,可复现;分类查时商品名落在分类里 |
| `query_logistics` | `order_id` | 快递 / 运单号 / 状态 / 位置 / 预计送达 / 时间线 | mock,可复现;快递公司与运单号前缀一致 |
| `query_faq` | `question`(用户的问题原话) | 去除首尾空白，拒绝空值，其余不改写；调用注入的 `Deps.SearchFAQ`，限 3 条 | ch03 Milvus 知识库 |
| `create_ticket` | `description`, `ticket_type`(售后 / 投诉 / 咨询) | 当日流水号 `TKyyyymmddNNN` 写 `tickets`,会话置「已转人工」;出参带一句可念给用户听的 `message` | 真实写 `tickets` |

参数 struct 上的 tag 决定模型看到的 Schema:字段是否必选取决于 json tag 有没有 `omitempty`(eino 的推导把没有 omitempty 的字段一律标 required),`enum=…` / `jsonschema_description` 补充枚举与说明;工具描述写清"什么时候调我、两个入口怎么选、结果多条 / 为空时怎么办"。`create_ticket` 的 `conversation_id` 由 `WithConversationID(ctx)` 注入,不暴露给模型。所有工具自己校验"至少一个"与枚举。列表工具查无数据返回明确说明。`query_faq` 保持 `found / results / message` 契约：有命中时 `found:true`，`results` 每条只含 `question / answer / category`；无命中时 `found:false`、`message:"未找到相关问题"`，空 `results` 按 `omitempty` 省略。未配置检索或嵌入/Milvus 失败是工具错误，不当作未命中，不退回 SQL。

## 注册表与执行器

- `Registry`:名字 → 工具 + `Policy{Retry, Write}`;重名报错;`Infos()` 给 `WithTools`,`Names()` 按字母序。
- `Executor.Run(ctx, toolCalls)`:结果顺序与调用一致;参数非 JSON 不重试;每次尝试带超时;读工具失败重试 1 次、写工具不重试(无幂等设施);并行上限与单轮工具数上限相同,超出标 `Skipped` 不执行;错误文本为 `工具 X 执行失败:…`,超时归为错误;整体 ctx 取消时未完成的标"调用已取消"。
- `Result{OK, Output, Err, Elapsed, Attempts, Skipped}` 既用于回灌,也用于落库与页面徽章。

## 边界

- 允许依赖:eino `tool` / `utils`、`store`(仅 `create_ticket`)。`app` 将知识检索映射为 `Deps.SearchFAQ`；工具层不直接依赖 `kb`、嵌入服务、Milvus 或历史 `faq`。
- 禁止:被 `api` 直接依赖;知道 SSE 帧长什么样;工具里出现任何厂商专有逻辑。
