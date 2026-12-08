---
id: mod-kb
type: module-design
status: draft
title: internal/kb：知识切分、发布、语义检索与问答抽取
parent: eihelp-architecture
tags: [eihelp, module, ch03, rag]
depends-on: [mod-store]
references: [eihelp-task-ch03-rag-knowledge]
---

# internal/kb

## 职责与边界

将 Markdown 和人工采纳的历史问答转成可检索证据；负责切块、嵌入、Milvus 读写、发布编排和候选抽取。`store` 负责 MySQL 事务和状态，`cmd/kb` 装配运维子命令，`kbadmin` 负责本机审核 HTTP；本模块不依赖客服 HTTP、审核路由或工具层。`app` 将在线检索适配到 `tools.Deps.SearchFAQ`。

## 文档与向量

- `LoadDocuments` 从固定发布清单加载 `data/kb/` 的六份 Markdown。保留标题路径与原 Markdown。FAQ 用实际问法和已知别名，答案不拆；政策、手册等用本节标题作 `questions`、上级标题路径作 `category`。在标题划分的节内优先保留完整段落，必要时按句界拆分、只重叠完整句子；大表格按行分组并重复表头与分隔行。标记的关键条款整节保留。不可分块允许超过目标大小，超出硬上限时报告文件与章节而不截断。
- 运费规则来自 `billing-shipping.md`，会员权益来自 `member-benefits.md`；发布清单排除 `product-faq.md` 的两段冲突运费说明，不改源文件，也不导入旧 MySQL `faq` 种子。
- 嵌入文本只拼接 `category + "\n" + questions + "\n" + answer`。章节路径、内容类型、关键条款标记和前后块指针仅为元数据，不沿指针补读。独立 SiliconFlow OpenAI 兼容嵌入端点使用 `BAAI/bge-m3`，维度 1024。

## 发布与在线检索

- MySQL 是知识原文权威源，先存 `pending`。文档来源键为规范化相对路径的哈希加块序号；人工采纳用 `qa:<暂存 ID>`。Milvus `knowledge` 以 MySQL `id` 为手动主键，保存 dense 向量和 `question / answer / category` 副本。
- `Publisher.Resume` 以批次发布（每批最长 2 分钟）：分小批嵌入与同主键 upsert，检查确认数量和 ID，flush 后才逐块回填十进制 `vector_id` 和 `done`。仅对明确的 flush 限流响应做有界重试。重跑原导入或 `kb resume` 都复用 ID，处理在 MySQL 持久化后或 Milvus upsert 后中断的待发布块；两库不是原子提交。文档仅支持原样重跑和补齐，不处理版本替换或下线。
- `Searcher` 保留 ch03 兼容接口；ch04 在线检索由 `Retriever` 与 `FAQPipeline` 接管：Milvus `knowledge` 集合启用 `text`（`chinese` analyzer）+ `sparse`（`FunctionTypeBM25`）+ `section_path / content_type`；`EnsureCollection` 检测到旧结构返回 `ErrOutdatedMilvusSchema`，需显式执行 `kb rebuild` 删建并从 MySQL 全量同步。
- `FAQPipeline` 执行：Query 理解（`LLMQueryUnderstander`，fail-open，同义词仅拼入 BM25 文本）→ `Retriever`（支持 `vector / bm25 / hybrid / hybrid_rerank`、`SUBQUERY_SPLIT` 子句拆分与轮转合并、RRF 融合 + `BAAI/bge-reranker-v2-m3` Top-10 精排）→ `category` 参数化精确过滤及空/低分自动无过滤回退 → 机械闸（`RERANK_MIN_SCORE` 默认 `0.3`）→ 语义闸（`LLMSelfChecker`，fail-closed）→ 任一闸未过即落 `low_confidence_questions` 并拒答；双闸通过则 `ArrangeHeadTail` 首尾组装并产出编号 `evidence + citations`。
- `EvalRunner` 与 `cmd/kb eval` 对 `testdata/eval/eval_ch04.jsonl`（300 题 5 桶）运行四策略对比，落盘 `data/ch04/reports/rag_eval.{txt,json}` 并将 `hybrid_rerank` 检出的编造 upsert 进 `faith_cases`（复发自动退回未解决、清空 `resolution` 并保留 `resolved_at`）。

## 抽取与审核

- `Miner` 只处理明确获准的 MySQL 会话及消息半开时间窗。请求中只发送脱敏的用户/助手正文和临时来源别名，不发送原始工具参数/结果。校验问答属于本批、可由对话佐证、有实质答案且不含可识别个案信息。全部批次成功后才提交完整暂存批，并按归一化问法同已有知识与待审/已采纳项整体去重；不是语义去重。模式脱敏不能代替授权。
- `ReviewService` 只对人工采纳项建立发布关联；未采纳、弃用或去重淘汰项不会入库供检索。已有待发布关联的项可再次采纳以补发，不可再弃用；MySQL 回填与暂存置 `approved` 在同一事务中。Milvus 可能先可检索，此时页面仍显示「待发布」。
- `kb mine` 无允许清单则不执行；默认上一完整 UTC 日，可用 `-from/-until` 补跑。`deploy/kb-mine.cron` 仅是单实例调度示例。`kb review` 默认 `127.0.0.1:8081`，其 HTTP 层校验 `Host` 和写请求的 `Origin`，客服端口不挂审核路由。

## 验证边界

- 真实嵌入 + Milvus 导入与在线检索、使用桩嵌入的真实 MySQL + Milvus 故障恢复、真实抽取模型的合成标注评估分别验证，见 [README](../../README.md)。它们不等同于实时依赖下浏览器审核、发布和恢复链路的端到端验收。
