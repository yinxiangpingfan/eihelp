---
id: eihelp-architecture
type: architecture-design
status: draft
title: EiHelp 架构：客服工具链与可恢复的向量知识库
parent: eihelp-goal
tags: [eihelp, architecture]
---

# 架构

## 拓扑

客服服务与知识库运维是独立的 Go 入口，共用 MySQL 和独立运行的 Milvus：

```text
cmd/eihelp, cmd/eval -> app (客服装配)
  api -> chat -> tools -> store -> MySQL
      -> aftersales             chat / aftersales -> prompt / llm
  app 将 kb 检索以函数注入 tools -> SiliconFlow / Milvus

cmd/kb schema / import / resume / search / mine / review
  -> kb -> store -> MySQL
        -> SiliconFlow / Milvus     (嵌入、发布、检索)
  -> llm                            (mine 的抽取模型)
  -> kbadmin                        (review 的本机 HTTP 接口)
```

- `api` 只做协议翻译(HTTP ↔ 领域),不含业务;`chat` / `aftersales` 只产出领域结果,不认识 HTTP、SSE 或 OpenAI chunk。
- `chat` 负责两轮流式、工具执行与落库；`tools` 负责五个业务工具、注册表和执行器。`app` 装配客服和评估的同一条路径，`cmd/kb` 独立装配知识运维，不由客服进程调度。
- MySQL 是会话、工单和知识原文的持久化权威源；Milvus 保存向量和供在线读取的正文副本。客服进程复用一个 Milvus gRPC 客户端，不按查询新建，正常退出时关闭；审核和 CLI 在各自进程中复用各自的客户端。
- `internal/session` 仍用于历史裁剪；ch01 的内存 `Store` 弃用保留。`eval`、`testutil/fakemodel`、`store/storetest` 是测试基础设施，不被业务包依赖。

## 跨模块决策

### 上游接入:一套 OpenAI 协议接四家

模型只经 `eino-ext/components/model/openai` 构建,靠 `BaseURL` 指向任一兼容端点。任何"只在某一家可用"的特性都不能成为默认路线。用 `MaxTokens` 而非 `MaxCompletionTokens`(DeepSeek 只认 `max_tokens`);厂商私有参数由 `LLM_EXTRA_JSON` 原样并入请求体。对话模型必须是 `model.ToolCallingChatModel`(`app.New` 断言)。

### 结构化输出:json_object + Go 侧校验

`response_format.type=json_object`,字段靠提示词,正确性靠 `aftersales` 的归一化、枚举校验、订单号交叉核对与一次重试。不走 `json_schema`(DeepSeek 稳定 400)也不走 function calling 式(V4 思考模式下强制 `tool_choice` 曾 400,且那会把结构化输出和"工具调用"混为一谈)。

### 工具链:模型定工具 → 执行 → 回灌收敛,一轮为界

- **第一轮绑工具、流式**:正文 / 思考边到边转发给页面,`tool_calls` 分片攒到流结束用 `schema.ConcatMessages` 合并;模型在调工具前说的"我帮您查一下"保留为前置说明。
- **第二轮不绑工具、流式**:工具结果以 `schema.ToolMessage` 回灌,模型无从再发起调用——这就是单轮边界,不需要 Agent Loop。
- **执行策略**(`tools.Executor`):参数非 JSON 不重试;每次尝试带超时(`TOOL_TIMEOUT_SECONDS`,默认 5s);读工具失败重试 1 次,写工具(`create_ticket`)不重试(没有幂等设施);并行上限与单轮工具数上限都是 `TOOL_MAX_PARALLEL`(默认 3),超出的调用标 skipped 不执行。
- **工具失败不是请求失败**:错误文本作为 tool 结果回灌,模型说明"系统暂时查不到";页面徽章显示 ✗。
- **会话身份注入**:`create_ticket` 需要的 `conversation_id` 由 `tools.WithConversationID(ctx)` 注入,不暴露给模型(相当于 InjectedToolArg)。
- **mock 数据可复现**:订单 / 商品 / 物流三个工具以入参字符串为 fnv 种子随机生成,不接真实系统、不建表;快递公司与运单号前缀保持一致,免得模型替数据的不一致操心。
- **DSML 泄漏的三层兜底**:第二轮不绑工具时,DeepSeek 偶尔把内部工具调用标记(`<｜DSML｜ calls>…`)当正文吐出。system prompt 写明"工具只会执行一次";服务端落库前 `sanitizeContent` 清掉;页面渲染前再清一次(流式中可能短暂可见,落库是干净的)。

### 落库与跨轮上下文

- MySQL 会话、消息、工单和历史 FAQ 表以 `sql/ch02-ddl.sql` 为准，知识块与抽取暂存表以 `sql/ch03-ddl.sql` 为准。应用不自动建表，gorm 负责映射；单测用 sqlite 内存库 `AutoMigrate`，`make test-mysql` 对 Docker MySQL 跑仓库用例。
- 落库顺序:user → 第一轮 assistant(content + `tool_calls` JSON)→ 每个工具一行 tool(结果或错误文本,`tool_call_id` 对号)→ 第二轮 assistant。第一轮没跑完(上游失败、客户端取消)不落 assistant 行。
- **跨轮只回放 user 与"有正文且无 tool_calls"的 assistant**(`ListReplayable`),工具交换只留在库里;再按 ch01 的 token 预算裁剪。*(unconfirmed:真机上看到模型因看不到上一轮的工具交换而在思考里怀疑数据来源,改为回放完整工具交换是一个待拍板的调整。)*
- 所有数据库错误以 `store.ErrDB` 包装,HTTP 层据此回 503(开流前)或错误帧(开流后)。

### ch03 知识发布、检索与审核

- **发布与恢复**：按固定清单切分 `data/kb/` 中的六份 Markdown。先事务性写入 MySQL `knowledge_chunks` 为 `pending`；文档来源键取规范化相对路径的哈希与块序号，采纳来源键取暂存项 ID。发布用同一 MySQL ID 在 Milvus `knowledge` 中 upsert，确认写入并 flush 后才回填 `vector_id` 和 `done`。按批设置 2 分钟上限；中断后重跑原导入或用 `kb resume`，仍用原逻辑主键。
- **在线检索**：`query_faq` 接收用户问题原话，以独立 SiliconFlow `BAAI/bge-m3` 嵌入，在 Milvus 做 dense COSINE Top-3，再按 `FAQ_MIN_SCORE`（默认 `0.46`）过滤。在线只读取 Milvus 副本的 `question / answer / category`，不查 MySQL 正文；低分或无结果走未命中，故障走工具错误。旧 SQL FAQ 既不回退使用，也不作为语料。
- **抽取**：`kb mine` 只读取允许清单中、落在指定消息时间窗口内的会话。发送前脱敏，不发送原始工具交换；分批抽取，全部成功后按归一化问法相对已有知识和待审项整体去重、写入 `qa_extraction_staging`。`deploy/kb-mine.cron` 是外部单实例调度示例，未安装。
- **审核**：`kb review` 在独立回环监听（默认 `127.0.0.1:8081`）提供页面和 API，校验 `Host` 和写请求的同源 `Origin`。人工采纳才建立 `pending` 知识块；未采纳或弃用的候选不会发布。已提交待发布时可重试、不可弃用；MySQL 在同一事务内转为 `done` 和 `approved`。Milvus 的可见性可能早于该事务提交，两库之间不是原子提交。客服路由没有审核接口。

- **ch04 混合检索、重排与评估**：Milvus `knowledge` 集合扩展为 `dense(1024, COSINE) + text(chinese analyzer) + sparse(BM25 Function) + section_path + content_type`，提供 `kb rebuild` 显式升级重建；`query_faq` 收口为「Query 改写与 BM25 同义词扩展 → dense Top-50 + BM25 Top-50 RRF 混合检索 → `BAAI/bge-reranker-v2-m3` Top-10 精排（含 `category` 精确过滤与空/低分自动回退）→ 机械低分闸（默认 `0.3`）→ `useful` 语义自评闸（fail-closed）→ 不通过写 `low_confidence_questions`，通过则首尾重排并编号 `[1][2]` 返回证据与 `citations`」；`query_faq` 工具独立超时 30s 且不重试。`kb eval` 对 300 题 5 桶评估集跑四策略对比并将编造个案 upsert 至 `faith_cases`；本机后台 `kbadmin`（`127.0.0.1:8081`）新增 `/rag-eval` 页面与 `/api/rag-eval/*`。
- **ch05 Workflow + ReAct Agent 混合架构（`internal/graph`）**：`chat.Service` 切换为 Eino `compose.Graph[*TurnInput, *TurnOutput]`（`WithGenLocalState` + `WithCheckPointStore` 接 MySQL `graph_checkpoints`）。确定性骨架按 `START → resolve_reference(透传) → classify_intent(7类 JSON) → route_by_intent(写死 4 出口)` 分流：知识类（`商品咨询/退款退货`）强制走 `retrieve_knowledge → confidence_check`（复用 ch04 两段闸），强证据拼入系统上下文进 `main_agent`，弱证据走 `fallback_reply`（兜底话术 + 「转人工」按钮 + 非故障时入 `low_confidence_questions`）；业务数据类（`物流/订单/售后`及未知兜底）直进 `main_agent`；`投诉` 走零模型 `complaint_reply`（安抚话术 + 「转人工」「建工单」双独立按钮）；`闲聊` 走零模型 `script_reply`。主力 Agent 为 `main_agent ⇄ agent_tools` Pregel 循环，步数硬上限 `MAX_AGENT_STEPS`（默认 6），触顶转 `final_answer` 不绑工具收敛；`agent_tools` 拦截 `create_ticket` 转 `suggested_actions` 不自动写库，用户点前端「建工单」确认后调 `POST /api/actions/create-ticket`（校验 `user_id` 归属并在单事务内原子建单）落库；所有出口统一汇入 `log` 落库 `assistant` 消息、写结构化 `workflow_turn` 日志与 `audit:conv:<id>` 快照。
- **ch06 正式版意图识别与对话管理**：`resolve_reference` 接实低温度无 JSON 模式模型（`Factory.Rewrite`）做指代消解 + 口语归一合一（产出 `resolved_query`，通用政策问法原样透传）；`classify_intent` 升级为四件套 8 类意图（`物流/订单/商品咨询/退款退货/售后/投诉/闲聊/其他`，强制 JSON `{intent, confidence}` + 边界 few-shot + 异常/越界归「其他」，支持 `INTENT_MODEL` 并预留降级配置种子）→ 5 出口硬路由（`knowledge / refund_flow / business / complaint / script_reply`，其中「闲聊」「其他」零模型分文案）。`退款退货 / 售后` 走确定性子流程 `fetch_order → retrieve_policy → main_agent`（不过 `confidence_check` 闸）：`fetch_order` 做只读单号抽取与 `OwnsOrder` 归属校验，缺单号或非本人单触发 Eino 原生 `StatefulInterrupt`（存 MySQL `graph_checkpoints` `eino:conv:<id>` 与 `pending:conv:<id>`），前端点选订单卡片经 `POST /api/actions/resume`（同构 SSE 流 + 同会话并发互斥 + `interrupt_id` 一致性校验）`ResumeWithData` 续跑；`retrieve_policy` 拼入订单状态扩写 3 条查询并发检索 `hybrid_rerank` 按 chunk ID 取最高分去重合并；主力 Agent 判定可退后调 `submit_refund` 在 `agent_tools` 校验 `OwnsOrder` 与锁定单号并拦截成前端 `refund_form` 卡片，用户选择固定 5 类原因后调 `POST /api/actions/create-refund` 写入 `tickets` 表（`sql/ch06-ddl.sql` 幂等扩充 `ticket_type` 加入 `'退款'`）。
- **ch07 分层会话上下文管理**：`conversations` 扩充 `summary / summary_upto_msg_id / layer1_from_msg_id` 并新建只追加分段表 `conversation_summaries`（`sql/ch07-ddl.sql` + `sql/ch07-layers.sql`）。窗口预算（`internal/session/budget.go`）从模型窗口扣固定开销与单轮 ReAct 峰值倒推滑窗额度（层 1 七成、层 2 三成），启动自检并在不健康时打 Error 报警，全局统一 `session.EstimateTokens` / `EstimateMessageTokens` 口径。Eino 节点经 `compose.WithStatePostHandler(addMessagesPostHandler)` 归约新增消息到只进不出的 `ConversationState.Messages`（用户消息 `Extra["db_msg_id"]="db-<id>"` 挂库锚点，不改请求字节），跨轮完整历史持久化在 `graph_checkpoints`（`state:conv:<id>`，老会话回退 `ListDialogMessages` 冷启动）。调模型前由 `assembleAgentMessages` 按固定顺序现拼精简版：唯一静态 `SystemMessage` 打头（保护 Prompt Caching）→ 历史滑窗（层 2 规则半压保留 `ToolCalls` + 层 1 原文，按原子轮次组裁剪）→ 本轮消息 → 紧跟最后一条用户消息之后的合成 `turn_ctx` 消息（早期梗概投影 + 检索证据 + 退款指令，不单独占 system）。轮末 `ContextManager.SettleTurn` 先检查层 1 降级（只挪 `layer1_from_msg_id`）、再检查层 2 超预算后台异步起 goroutine 分段摘要（防抖 + 事务行锁 + 单调推进 + 不阻塞用户回复）。日志双路输出到 `stdout` 与 `log/app.log`（记录 `history_ctx` / `model_ctx` / `agent_step(cache_read)` / 降级与摘要全生命周期）；新增只读接口 `GET /api/conversations`、`GET /api/conversations/:id/messages` 及前端多会话侧栏。
- **ch08 即插即用工具系统、MCP 接入与建工单确认流**：`internal/tools` 重构为统一注册中心（`ToolSpec` 三要素 + 我侧治理策略，`RegisterBuiltinModule` 模块化即插即用，重名先到保留、内置优先、顺序稳定护前缀缓存；下线内置 `query_logistics`，保留内置 `query_order` 补充 `tracking_no` 与 `OwnsOrder` 归属校验）+ `google/jsonschema-go` 统一参数校验 + 六步 `never-raises` 统一执行引擎（查工具 → Schema 校验 → 我侧写操作权限门 `writeTools={"create_ticket"}` 须代码级 `Confirmed=true` 令牌 → 校验后经 ctx 注入可信 `conversation_id/user_id` + 超时与仅限只读的暂时性故障重试、写操作恒不重试 → 三类分诊 → MCP 内容块解包/字段裁剪/内部枚举翻中文/无转义 JSON 格式化 + 旁路审计写 `tool_audit_logs` 与 `tool_run` 日志）。自建双独立 Streamable HTTP MCP Server（`cmd/mcp-logistics` `:8101/mcp` 与 `cmd/mcp-aftersales` `:8102/mcp`，基于官方 `modelcontextprotocol/go-sdk` 无状态 `NewStreamableHTTPHandler`）；客服侧以官方 `StreamableClientTransport` + `eino-ext/officialmcp` per-call 现问现拿接入，并发发现防单台假死、售后工具附加我侧 `OwnsOrder` 防跨用户 IDOR、Server 侧热加工具无需重启客服即可发现。意图升级为 9 类（新增 `人工` → `RouteBusiness` 直通主力 Agent）；`agent_tools` 对 `create_ticket` 先纯校验，参数缺则按「校验拦下」回灌追问，参数齐则触发 `StatefulInterrupt(kind="confirm_ticket", preview=...)`，`POST /api/actions/resume` 扩展 `confirmed` 与严格形状校验（一次性写确认断点先消费 `pending` 防重放），前端渲染工单预览确认卡片，投诉路直调按钮保持不变。

模块细节见 [`internal/kb/SPEC.md`](internal/kb/SPEC.md)；验收结果和未验证项见 [README](README.md)。

### SSE 契约:OpenAI 兼容 chunk + 一种扩展帧

`api.SSEWriter` 自己组帧。首帧 `delta.role=assistant` + 扩展字段 `conversation_id`,响应头 `X-Conversation-Id`;正文 / 思考走 `delta.content` / `delta.reasoning_content`;模型定工具时发标准 `delta.tool_calls`(参数合并完整后一次给全);扩展帧包括 `{"tool_status":{name, tool_call_id, status, elapsed_ms, message}}` 与 `{"citations":[{n, id, section_path, question, answer, content_type}]}`——只在线上供页面渲染徽章与可点引用,**不入库**;usage 帧(两轮之和)后接 `[DONE]`。错误契约:请求非法 400、会话不存在 404、DB 503(都在开流前);首事件前上游失败 502;开流后错误帧。`/api/agent` 是同一编排的非流式出口,返回 `preamble / answer / tool_calls / tool_results / citations / usage`。

### 上下文裁剪:整轮、首条 user、最新必留、不摘要

System Prompt 不计入预算;历史从最新往旧保留完整轮次,窗口第一条必须是 user,最新一条用户消息永远保留;超预算的旧消息直接丢弃。token 数用字符启发式估算,真实用量以上游 usage 为准。

### 配置:进程环境变量 > .env > 默认值

空串视为未设置;`.env` 路径不存在不算错误,路径是目录或格式不合法则启动失败。错误信息永远不回显输入原文。客服启动时连接 MySQL 并 ping，不通则退出；缺少可用嵌入配置或 Milvus 操作失败时 FAQ 走工具错误，不影响其他工具。嵌入地址、密钥与聊天配置分离；配置项见 [`internal/config/SPEC.md`](internal/config/SPEC.md)。

### 日志

`log/slog` 到 stdout;记会话 id、工具名、耗时、ok / error、usage;**不记密钥、不记用户消息正文、不记工具结果正文**(可能含订单信息)。

## 不变量

- 依赖从协议层到业务层，再到存储和外部依赖；`kb` 不依赖 `tools`、`api` 或 `kbadmin`，`tools` 不依赖 `kb`，由 `app` 注入检索函数。业务包不得 import `api` 或 gin。
- 工具只能经 `tools.Registry` 注册、经 `tools.Executor` 执行;编排层不直接调用 `InvokableRun`。
- 工具参数 Schema 来自 Go struct 的 tag(`utils.InferTool`),不在代码里手写 JSON;需要会话身份的工具从 ctx 取,不得让模型传入 `conversation_id`。
- OpenAI chunk、HTTP 状态码、SSE 帧只住在 `api`;扩展帧不入库。
- 客服与售后提取 Prompt 放 `internal/prompt/templates/*.md`；知识抽取 Prompt 随 `internal/kb/mining_prompt.md` 内嵌。
- 任何厂商专有行为不得进入代码,只能通过配置表达。
- 可单测的代码用假模型与 sqlite 内存库；客服 Prompt 用 `cmd/eval` 跑标注样例，抽取 Prompt 有独立合成标注评估。

## 已知限制

- 会话只在 MySQL 单库;没有鉴权、限流、CORS。
- 跨轮回放不含工具交换(见上,待拍板);历史裁剪不生成摘要。
- 工单没有幂等设施,所以写操作不重试;并发同一会话的两轮可能交错落库。
- 本章不做关键词检索、混合检索或重排；相似度不是业务适用性的判断，通用命中不能证明产品专属覆盖。文档不支持变更后的替换或删除后的下线。审核仍是本机工具，不是带账号权限的远程后台；基于模式的脱敏不替代会话授权。
- 对话评估是规则检查 + 人工目检,工具选择评估是"期望工具被调用"的集合检查,不是模型打分。

## ch09 可观测性与数据飞轮闭环

- **观测旁路（`internal/observability`）**：自部署 Langfuse v3（`deploy/langfuse-compose.yml`，关闭遥测）。通过 `eino-ext/callbacks/langfuse` 在图调用入口统一挂载 `compose.WithCallbacks`，每轮预分配 `trace_id`；`classify_intent` 与回合收尾通过有界异步队列向 `/api/public/ingestion` 补写 `intent:<意图>` tag 与 metadata，不阻塞主业务流。`make cost-report` 直查 Langfuse v3 Metrics API 按意图汇总 token 花销并落 `data/ch09/reports/cost_by_intent.{txt,json}`。
- **四信号置信度闸与三态快照（`internal/kb/confidence.go`）**：将知识路检索后的第一道闸升级为 `0.5*top1 + 0.2*min(valid,3)/3 + 0.2*margin + 0.1*key_clause` 四信号加权（按 `RerankScore` 降序计算，零额外 LLM 调用，阈值经 300 题 `eval_ch04.jsonl` Youden J 校准为 `0.25`），保留第二道 `LLMSelfChecker` 语义自评闸；检索快照严格区分三态（Top3 数组 / 检索为空 `[]` / 未走检索 `NULL`）。
- **三入口问题池与飞轮流水线（`internal/flywheel`）**：`retrieval_low_conf`、`self_check`、`user_feedback`（`POST /api/feedback` 👎 按原话比对从 `audit:conv:<id>` 回捞快照）统一入 `low_confidence_questions`；飞轮批处理持有 MySQL `GET_LOCK` 跨进程锁，以 `matched_review_id IS NULL` 为游标串行逐条调用单次结构化 LLM 完成标准化+查重，单事务原子写入/归并 `review_queue` 并回写游标（驳回即终审不复活）。
- **审核写回与评估趋势（`/review`、`/observability`、`eval_runs`）**：审核通过同步写 pending `knowledge_chunks` 并调用 `kb.Publisher.Resume` 嵌入写入 Milvus（失败同步回滚 Milvus 幽灵向量与 MySQL pending 行）；`make eval-flywheel` 复用 ch04 评估集只跑线上 `hybrid_rerank` 落 `eval_runs` 表并按相邻轮次标注下滑告警。
