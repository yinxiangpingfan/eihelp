---
id: mod-store
type: module-design
status: draft
title: internal/store:MySQL 持久化(gorm 四表模型与 repository)
parent: eihelp-architecture
tags: [eihelp, module, ch02]
---

# internal/store

## 职责

四张表(`conversations / messages / faq / tickets`)的连接、模型映射与数据访问。MySQL 的表结构以 `sql/ch02-ddl.sql` 为准,这里只做映射;`AutoMigrate` 只给单测的 sqlite 内存库用。

## 契约

- `OpenMySQL(ctx, dsn)`:连接并 ping;失败时 DSN 里的密码不进错误。
- `Repo` 只做 CRUD,不含业务判断(状态流转规则在 `tools` / `chat` 里):
  - 会话:`CreateConversation`(状态默认「进行中」)、`GetConversation`(`ErrNotFound`)、`SetConversationStatus`。
  - 消息:`AppendMessage` / `AppendMessages`(事务)、`ListMessages`(最新 N 条,按 id 升序)、`ListReplayable`(只含 user 与"有正文且无 tool_calls"的 assistant——跨轮回放的来源,工具交换只留在库里)。
  - FAQ:`SearchFAQ(keyword, limit)` 用 SQL LIKE 查 question / answer;整词没命中且关键词较长时按两字切分 OR 退化匹配(仍是 LIKE),让"发票开具"能碰到"发票如何开具",而两字词如"邮费"不退化、保留课程要的漏召回。
  - 工单:`CreateTicket`(主键 `ticket_no`,状态默认「待处理」)、`GetTicket`、`CountTicketsSince`(生成当日流水号用)。
- `ErrDB` 是所有数据库错误的哨兵,上层据此回 503。

## 不变量

- 表名在模型上显式写死(`TableName()`),避免 gorm 复数化在 sqlite / MySQL 两边漂移;枚举列在 Go 侧是字符串常量,MySQL 侧是 ENUM。
- `tool_calls` 列用 `*string` 映射 JSON:空值存 NULL 而不是空串(MySQL JSON 列不接受空串);MySQL 会规范化 JSON 空白,比较要按 JSON 语义。
- `SeedFAQs` 与 `sql/ch02-seed.sql` 同源:书面语、问题里不含品类词,让"退货政策"能命中、"邮费"对不上"运费怎么算"。
- repository 用例抽成 `runRepoTests(db)`:sqlite 跑单测,`-tags mysql` 对 Docker MySQL 跑同一套。

## 边界

- 允许依赖:gorm、mysql 驱动;`storetest` 依赖 glebarez/sqlite(纯 Go)。
- 禁止:知道模型、HTTP、工具;知道会话状态该在什么时候流转。
