---
id: mod-store
type: module-design
status: draft
title: internal/store：MySQL 会话、工单与知识持久化
parent: eihelp-architecture
tags: [eihelp, module, ch02, ch03]
---

# internal/store

## 职责

MySQL 连接、模型映射与数据访问。`sql/ch02-ddl.sql` 管理 `conversations / messages / faq / tickets`，`sql/ch03-ddl.sql` 管理 `knowledge_chunks / qa_extraction_staging`。应用不自动建表；`AutoMigrate` 只用于 sqlite 内存库单测。

## 契约

- `OpenMySQL(ctx, dsn)`:连接并 ping;失败时 DSN 里的密码不进错误。
- `Repo` 提供数据访问及需要事务保障的状态流转，不负责模型调用、嵌入或向量写入：
  - 会话:`CreateConversation`(状态默认「进行中」)、`GetConversation`(`ErrNotFound`)、`SetConversationStatus`。
  - 消息:`AppendMessage` / `AppendMessages`(事务)、`ListMessages`(最新 N 条,按 id 升序)、`ListReplayable`(只含 user 与"有正文且无 tool_calls"的 assistant——跨轮回放的来源,工具交换只留在库里)。
  - 历史 FAQ：`SearchFAQ(keyword, limit)` 保留 ch02 的 SQL LIKE 和长词双字切分退化查询，仅作为旧实现保留。ch03 在线查询和导入都不使用该表。
  - 工单:`CreateTicket`(主键 `ticket_no`,状态默认「待处理」)、`GetTicket`、`CountTicketsSince`(生成当日流水号用)。
- `ErrDB` 标识数据库故障，客服 HTTP 层据此处理存储错误；知识写入错误不回显原文或 SQL 参数。

### 知识块、抽取与审核

- `AddDocuments` 在事务中写入整批文档，按文档阅读顺序设置前后块 ID。同来源的原样重跑不添行；已记录的内容、元数据或邻接关系不匹配时返回 `ErrDocumentChanged`，不做在线替换或下线。
- `PendingKnowledge` 按 ID 有界筛选可发布的 `pending`；可限制 ID 范围。`FinalizeKnowledge` 在 Milvus 确认并 flush 后调用，在同一个 MySQL 事务中填十进制 `vector_id`、设 `done`，并将关联的暂存项从 `kept` 转为 `approved`。
- `ReadApprovedHistory` 只读取显式会话清单、消息时间半开窗口 `[from, until)` 内的用户与非工具助手正文。`StageMinedQA` 原子暂存完整抽取结果，按归一化问法同已有知识和待审/已采纳项去重，保留 `kept`，其余标 `discarded`；MySQL 上用命名锁串行化暂存去重。
- `StartQAApproval` 锁定暂存行后，按 `qa:<暂存 ID>` 创建或找回唯一 `pending` 知识块并建立关联。未关联的 `kept` 是待审；有关联的 `kept` 是待发布，可重试但不可弃用。`RejectQA` 只将未关联的 `kept` 转为 `rejected`；重复采纳或弃用最终状态不添行。`pending` 是审核列表的派生过滤状态，不是暂存表枚举。

## 不变量

- 表名在模型上显式写死(`TableName()`),避免 gorm 复数化在 sqlite / MySQL 两边漂移;枚举列在 Go 侧是字符串常量,MySQL 侧是 ENUM。
- `tool_calls` 列用 `*string` 映射 JSON:空值存 NULL 而不是空串(MySQL JSON 列不接受空串);MySQL 会规范化 JSON 空白,比较要按 JSON 语义。
- `SeedFAQs` 与 `sql/ch02-seed.sql` 同源，保留历史 SQL 匹配样例。知识块另有唯一 `source_key`；暂存到知识块的关联唯一。MySQL 的知识原文是权威副本，`store` 不访问 Milvus。
- repository 用例抽成 `runRepoTests(db)`:sqlite 跑单测,`-tags mysql` 对 Docker MySQL 跑同一套。

## 边界

- 允许依赖：gorm、MySQL 驱动、文本归一化库；`storetest` 依赖 glebarez/sqlite(纯 Go)。
- 禁止：知道模型、向量索引、HTTP 或工具；由调用方决定何时触发会话或知识状态流转。
