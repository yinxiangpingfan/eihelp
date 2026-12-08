# EiHelp · 电商售后智能客服 Agent 系统

基于 **Go + Eino + Gin + Milvus + MySQL + MCP + Langfuse** 构建的生产级电商售后智能客服系统，采用**确定性 Workflow + ReAct Agent 混合架构**，打通从知识混合检索、多轮分层记忆、外部工具治理到全链路可观测与数据飞轮的完整工程闭环。

> 订单、物流、商品、售后查询数据为确定性 mock，便于本地零外部业务依赖完整复现与评测。

- [产品目标与范围](goal-and-requirements.md) · [系统架构](architecture.md) · [知识库模块契约](internal/kb/SPEC.md)

## 核心特性与实测指标

| 模块 | 核心实现 | 300 题评估实测 |
| --- | --- | --- |
| **混合检索 RAG** | Milvus `BAAI/bge-m3` 稠密向量 + 中文 BM25 稀疏召回 + RRF 融合 + `bge-reranker-v2-m3` 精排，带 `[n]` 引用溯源 | Recall@5 **98.5%** · MRR **89.7%** · 证据覆盖度 **99.7%** · 忠实度 **97.5%** |
| **双闸幻觉治理** | 四信号加权置信度打分（零额外 LLM 调用，Youden J 阈值定标 `0.25`）+ `LLMSelfChecker` fail-closed 语义自评 | 单门控误放率 **3.3%** / 误拦率 **11.2%** · 双闸库外拒答率 **96.7%～100%** |
| **混合编排与中断续跑** | Eino `compose.Graph` 九类意图 → 五出口硬路由 + ReAct 循环，结合 MySQL Checkpoint 与原生 `StatefulInterrupt` 实现选单/建工单预览确认 | 必经步骤硬调度，支持断点续跑与防重放 |
| **分层上下文记忆** | 近期原文层 + 规则半压缩层 + 后台异步分段摘要，按 Token 预算整轮裁剪并固定静态 System Prompt 前缀保护 Prompt Caching | 异步摘要不阻塞主对话流 |
| **插件化工具与 MCP** | 官方 Go MCP SDK 自建物流/售后双独立 Streamable HTTP MCP Server，配合 Schema 校验、读写权限隔离、防 IDOR 身份注入与旁路审计 | 支持工具热扩展与高风险写操作可控 |
| **可观测与数据飞轮** | 自建 Langfuse v3 接入 Eino Callback 追踪图节点/检索/工具全链路与按意图 Token 成本；三入口缺口自动归并、审核回写向量库与定时回归告警 | 异常自动 Milvus + MySQL 双库回滚 |

## 界面预览

### 1. 智能客服聊天页（`http://127.0.0.1:8080/`）
支持多会话侧栏、混合检索问答与可点击 `[n]` 引用溯源、本地 + MCP 工具调用状态徽章（`query_order` / `query_logistics`）、退款选单/工单确认卡片及 👍/👎 反馈回流：

![智能客服聊天页](docs/screenshots/chat.png)

### 2. 数据飞轮待审队列（`http://127.0.0.1:8080/review`）
低置信度拦截、语义自检拦截与用户 👎 反馈三入口问题自动归并去重，右侧展示原始提问与 Top-3 召回快照，运营审核通过即同步写入 MySQL 与 Milvus：

![飞轮待审队列](docs/screenshots/review.png)

### 3. 可观测与评估看板（`http://127.0.0.1:8080/observability`）
汇总 Langfuse 按意图 Token 花销、300 题四信号置信度阈值校准（Youden J = `0.854`）以及 `eval_runs` 多轮自动评估趋势与下滑告警：

![可观测与评估看板](docs/screenshots/observability.png)

### 4. 自建 Langfuse v3 全链路 Trace（`http://127.0.0.1:3000/`）
基于 Eino Callback 完整记录 `resolve_reference` → `classify_intent` → `retrieve_knowledge`（含 `milvus_hybrid_rerank` 检索输入/命中片段/精排分）→ `confidence_check` → `main_agent` → `log` 全链路耗时与 Token：

![Langfuse 全链路 Trace](docs/screenshots/langfuse-trace.png)

## 一键启动

```bash
# 一键启动主业务服务（MySQL + Milvus + 物流/售后 MCP + EiHelp 主服务，Ctrl+C 优雅停止全部 Go 进程）
make up

# 可选：按需启动自建 Langfuse v3 控制台（http://127.0.0.1:3000，admin@eihelp.local / eihelp123）
make langfuse-up

# 可选：按需启动早期章节离线工具后台（http://127.0.0.1:8081/ 与 /rag-eval）
make kb-review
```

## 快速开始：ch08 演示（即插即用工具系统 + 双 MCP Server + 建工单预览确认流）

```bash
make kb-up                   # 起 MySQL (3307) 和 Milvus v2.6.22 (19530)
make schema-ch08             # 应用 ch08 DDL（新建 tool_audit_logs，不挂外键）
make build                   # 编译 bin/eihelp、bin/mcp-logistics、bin/mcp-aftersales
# 独立进程启动物流与售后 Streamable HTTP MCP Server（默认 :8101/mcp、:8102/mcp）
make mcp-logistics &
make mcp-aftersales &
make run                     # 启动客服主服务（默认 http://127.0.0.1:8080/）
```

另开终端运行 ch08 六项端到端验收（即插即用注册、物流走 MCP 中文翻译与审计、MCP Server 热增工具不重启客服即可用、建工单缺描述追问 → 预览确认落表带单号、取消按「权限拒绝」落审计、读超时重试 & 写超时 0 重试）：

```bash
make ch08-accept             # 全自动启动独立双 MCP Server 与测试主服务，跑完 6 项验收
```

## 快速开始：ch06 演示（正式版意图分流 + 退款确定性子流程 + 订单选择器）

```bash
make kb-up                   # 起 MySQL (3307) 和 Milvus v2.6.22 (19530)
make db-init                 # ch02 表
make kb-schema               # ch03 表
make kb-schema-ch04          # ch04 表
make schema-ch05             # ch05 表（graph_checkpoints）
make schema-ch06             # ch06 幂等迁移（tickets.ticket_type 加入 '退款'）
make run                     # 启动客服服务（默认 http://127.0.0.1:8080/）
```

另开终端运行 ch06 四项端到端验收（多轮物流→指代退款→指代回物流、怪问题落「其他」零模型、指代消解进退款子流程 3 条扩写、缺单号弹订单选择器 `/api/actions/resume` 续跑并提交 `/api/actions/create-refund` 落库 `tickets` 表）：

```bash
make ch06-accept             # 对 http://127.0.0.1:8080 跑完整 4 项验收 + SSE interrupt/resume + MySQL 校验
```

## 快速开始：ch05 演示（Workflow + ReAct Agent 混合架构）

```bash
make kb-up                   # 起 MySQL (3307) 和 Milvus v2.6.22 (19530)
make db-init                 # ch02 表
make kb-schema               # ch03 表
make kb-schema-ch04          # ch04 表
make schema-ch05             # ch05 表（graph_checkpoints）
make run                     # 启动客服服务（默认 http://127.0.0.1:8080/）
```

另开终端运行 ch05 六项端到端验收（强制 RAG、单步工具、投诉双按钮与显式建单、闲聊零模型、多步 ReAct、弱证据拦截落池）：

```bash
make ch05-accept             # 对 http://127.0.0.1:8080 跑完整 6 项验收 + SSE actions + checkpoints 检查
```

## 快速开始：ch04 演示（混合检索 + 重排 + 评估体系）

```bash
make kb-up                   # 起 MySQL (3307) 和 Milvus v2.6.22 (19530)
make db-init                 # ch02 表
make kb-schema               # ch03 表
make kb-schema-ch04          # ch04 表（low_confidence_questions / faith_cases）
make kb-rebuild              # 重建带 BM25 chinese 分词的 Milvus knowledge 集合并重同步 49 块
PORT=18080 make run          # 启动客服服务（含可点引用与 👍/👎 反馈的聊天页）
```

另开终端运行验证与评估：

```bash
make kb-rerank-smoke                                              # SiliconFlow bge-reranker-v2-m3 冒烟
go run ./cmd/kb search -strategy bm25 -limit 3 "MH-LP100 适用多重的猫" # BM25 型号精确命中
EIHELP_URL=http://127.0.0.1:18080 make ch04-accept                # 型号引用 + 库外拒答落池 + SSE citations 验收
make eval-rag SKIP_GEN=1                                          # 300 题四策略检索对比（快、不调生成裁判）
make eval-rag LIMIT=4                                             # 抽样全链路（检索 + 生成 + Faithfulness + D 桶拒答）
make kb-review                                                    # 本机后台：http://127.0.0.1:8081/ 与 /rag-eval
```

## 快速开始：ch03 演示

需要 Go 1.25、Docker Compose、`curl` 和 `jq`。新环境先执行 `cp .env.example .env`，填好 `LLM_BASE_URL`、`LLM_API_KEY`、`LLM_MODEL` 和独立的 SiliconFlow `EMBED_API_KEY`；已有 `.env` 则补齐，不要覆盖。以下使用默认本机数据库端口：

```bash
make kb-up                   # 起 MySQL (3307) 和 Milvus (19530)
make db-init                 # 会话/工单等 ch02 表及历史 FAQ 种子
make kb-init                 # 应用 ch03 DDL，创建索引并加载 knowledge 集合
make kb-import               # 导入 data/kb 的六份文档；空库首次得到 49 块
make kb-import               # 同一批再跑：无其他待发布项时新增 0、发布 0
PORT=18080 make run           # 保持运行；不设 PORT 默认 8080
```

另开终端，在浏览器打开 `http://127.0.0.1:18080/` 问「邮费是多少」，或运行：

```bash
curl -fsS http://127.0.0.1:18080/api/agent -H 'Content-Type: application/json' \
  -d '{"user_id":"kb-demo","message":"邮费是多少"}' | jq '{conversation_id, answer, tool_results}'
BASE_URL=http://127.0.0.1:18080 make kb-accept
```

运费以 [`billing-shipping.md`](data/kb/billing-shipping.md) 为准：单笔实付满 99 元包邮，未满收 6 元基础运费；指定偏远地区另加 12 元，附加费不参与包邮。发布清单排除商品 FAQ 中两段冲突运费说明，采用会员权益文档中不含旧金额的规则。旧 MySQL `faq` 表和种子只作 ch02 历史保留，既不参与在线召回，也不导入 Milvus。

导入中断可重跑 `make kb-import`，也可运行 `make kb-resume` 补发已有 `pending` 块。文档只支持首次导入、原样重跑和补发，不支持修改或删除后的在线替换或下线。

### 本机审核与抽取

在另一终端运行 `make kb-review`，打开 `http://127.0.0.1:8081/`（仅回环监听）。空库可直接查看页面；要展示候选项，先在客服服务中创建合成会话，再用其 `conversation_id` 抽取。示例：从上面的 `/api/agent` 响应或后续合成对话中取实际 ID 替换 `123`。此窗口适用于今天（UTC）已完成的对话；跨日或同秒录入时，调整窗口或稍等再执行，确保覆盖完整对话。已在知识库中的问法可能被去重，不会新增待审项。

```bash
KB_MINING_APPROVED_IDS=123 make kb-mine \
  ARGS="-from $(date -u +%Y-%m-%dT00:00:00Z) -until $(date -u +%Y-%m-%dT%H:%M:%SZ)"
```

不指定窗口时读上一完整 UTC 日；不提供显式获准的会话 ID 则不抽取。也可用 `ARGS="-approved-file /path/to/approved-ids.txt"`（与环境变量二选一）。抽取仅暂存；在审核页可批量采纳或弃用，发布失败的项显示「待发布」并可重试。页面不挂在客服服务上。`deploy/kb-mine.cron` 仅是单实例调度示例，未安装。

## 接口

### `POST /api/chat`(SSE,带工具链)

请求:`{"user_id": "必填", "message": "必填", "conversation_id": 可选}`。`conversation_id` 不传或为 0 时新建会话,随首帧扩展字段和响应头 `X-Conversation-Id` 回传。

一轮的流程:**第一轮**(模型绑工具、流式)→ 正文 / 思考边到边推给页面;模型若定了工具,推标准 `delta.tool_calls` 帧 → 后端执行(并行、超时 5s、读工具失败重试 1 次)并推 `tool_status` 扩展帧 → 结果回灌 → **第二轮**(不绑工具,单轮收敛)流式出最终回答。聊天记录(含 tool_calls 与结果)落 `conversations / messages` 表;跨轮上下文只回放用户消息和最终回答。

响应是 OpenAI 兼容的 `chat.completion.chunk`,外加一种扩展帧:

```
data: {"id":"chatcmpl-…","object":"chat.completion.chunk","model":"…","conversation_id":12,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}
data: {"…","choices":[{"index":0,"delta":{"content":"我帮您查一下"},"finish_reason":null}]}
data: {"…","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"query_logistics","arguments":"{\"order_id\":\"1001\"}"}}]},"finish_reason":null}]}
data: {"tool_status":{"name":"query_logistics","tool_call_id":"call_x","status":"running"}}
data: {"tool_status":{"name":"query_logistics","tool_call_id":"call_x","status":"ok","elapsed_ms":0}}
data: {"…","choices":[{"index":0,"delta":{"content":"您的订单…"},"finish_reason":null}]}
…（推理模型的思考内容走同一帧的 delta.reasoning_content,不混进 content）
data: {"…","conversation_id":12,"choices":[],"usage":{"prompt_tokens":…,"completion_tokens":…,"total_tokens":…}}
data: [DONE]
```

- 五个工具:`query_order`(订单号或手机号二选一 → 订单列表,查无给空列表 + 说明)、`query_product`(名称关键词或分类二选一 → 最多 10 条,超出截断并注明)、`query_logistics`(订单号 → 物流)——这三个是演示用 mock(以入参为随机种子、可复现,不接真实系统、不建表);`query_faq`(传用户问题原话，Milvus dense COSINE 检索最多 3 条达到 `FAQ_MIN_SCORE` 的结果，无命中返回 `found:false` 和「未找到相关问题」；故障走工具错误，不退回 SQL LIKE);`create_ticket`(写 `tickets` 表,会话置「已转人工」,出参带一句可念的确认话术,写操作不重试)。单轮内最多执行 `TOOL_MAX_PARALLEL`(默认 3)个工具调用,超出标 skipped。
- 历史按 token 预算(默认 2000,`HISTORY_TOKEN_BUDGET`)从新到旧保留**完整轮次**;第一轮没跑完(上游失败、客户端断开)不落 assistant 行。
- 错误:`user_id` / `message` 为空或 JSON 非法 → 400;`conversation_id` 不存在 → 404;DB 不可用 → 503(都在开流之前);首 token 之前上游失败 → 502 JSON;流中途失败 → `data: {"error":…}` 后 `[DONE]`。工具执行失败**不**算请求失败:错误文本回灌给模型,徽章显示 ✗。错误体统一是 OpenAI 风格 `{"error":{"message","type","code"}}`。

### `POST /api/agent`(非流式,程序化 / 评估出口)

同一套编排,一次返回完整轨迹:`{"conversation_id":12,"preamble":"我帮您查一下","answer":"…","tool_calls":[{"id","name","arguments"}],"tool_results":[{"tool_call_id","name","status","result","error","elapsed_ms"}],"usage":{…}}`。

```bash
curl -s -X POST localhost:8080/api/agent -H 'Content-Type: application/json' \
  -d '{"user_id":"u1","message":"订单 1001 的物流到哪了"}' | python3 -m json.tool
```

### `POST /api/extract`

请求:`{"text": "买家的售后描述"}`。响应:

```json
{"order_id": "MH20260701123 或 null", "request_type": "退款|换货|维修|投诉|其他", "expected_solution": "一句话"}
```

- 机制:OpenAI 协议 `response_format=json_object`(DeepSeek 只支持这个,`json_schema` 会 400)+ 提示词定字段 + Go 侧解析/归一化/枚举校验/订单号交叉核对(原文没有的订单号一律 `null`)。
- 失败原样重试一次,再失败回 502(`invalid_structured_output` / `upstream_unavailable` / `response_format_unsupported`),不静默降级。

### `GET /healthz`

`{"status":"ok"}`。

## ch09 验收记录（2026-12-08，Langfuse 可观测性、Cost Control 与数据飞轮闭环）

- **启动与常用命令**：
  ```bash
  make langfuse-up             # 起自部署 Langfuse v3（http://127.0.0.1:3000，headless 默认账号 admin@eihelp.local / eihelp123）
  make schema-ch09             # 建 review_queue、eval_runs 并给 low_confidence_questions 加 retrieved_chunks / matched_review_id
  make calibrate-confidence    # 拿 300 题 eval_ch04.jsonl 扫 Youden J 校准四信号置信度阈值
  make flywheel                # 串行标准化 + 语义查重归并进 review_queue（定时见 deploy/flywheel.cron）
  make cost-report             # 直查 Langfuse v3 Metrics API 按意图汇总 token 花销
  make eval-flywheel           # 跑线上 hybrid_rerank 全量评估并落 eval_runs 表输出趋势（定时见 deploy/eval-flywheel.cron）
  make ch09-accept             # 一键跑 ch09 验收 1 ~ 5
  ```
- **实测结果（全部 6 条验收通过）**：
  1. **Langfuse 完整 trace 树（验收 1）**：使用 `eino-ext/callbacks/langfuse v0.1.3` 挂载 Eino 图回调 + 旁路异步补打 `intent:<意图>` tag/metadata；实测商品咨询请求在 Langfuse 记录完整 14 条 observation（节点 + LLM 生成 + token + 耗时）与 `tags=['intent:商品咨询']`。
  2. **四信号置信度校准与库外入待审队列（验收 2）**：300 题校准得出最优阈值 `EVIDENCE_CONFIDENCE_THRESHOLD=0.25`（Youden J = `0.854`，可答通过 `88.8%`、应拒放行 `3.3%`）；问库外问题拿到兜底话术，飞轮归并后进入 `/review` 待审队列且详情完整展示用户原话与 Top3 召回快照。
  3. **审核通过闭合飞轮（验收 3）**：在 `/review` 填好核准答案点「通过」→ 同步写 `knowledge_chunks` 并调用 ch03 `kb.Publisher` 向量化入 Milvus（失败自动回滚 Milvus 幽灵向量 + MySQL pending 行）→ 同问题再问直接命中并带 `[1]` 引用答对。
  4. **聊天页点 👎 入飞轮（验收 4）**：`POST /api/feedback` 将 👎 写入 `low_confidence_questions(source=user_feedback)` 并按原话严格比对回捞当轮召回快照（`has_snapshot=true`），归并后出现在 `/review`。
  5. **按意图汇总 token 花销（验收 5）**：`make cost-report` 直查自部署 Langfuse Metrics API 落盘 `data/ch09/reports/cost_by_intent.{txt,json}`，清晰列出各意图请求数、总 tokens、单均 tokens、占比及最烧钱意图，并在 `/observability` 展示。
  6. **两轮全量 300 题评估趋势（验收 6）**：
     - `#1（定时，300 题，0 报错）`：`Recall@5 = 0.985` · `MRR = 0.897` · `Faithfulness = 0.971` · `Refusal = 1.000`
     - `#2（手动，300 题，0 报错）`：`Recall@5 = 0.985 →` · `MRR = 0.897 →` · `Faithfulness = 0.975 →` · `Refusal = 0.967 ⚠↓`（自动标出下滑指标，并在 `/observability` 画出趋势线）
  7. **单测、Prompt 实测与 Code Review**：`go test ./... -race -count=1`（17/17 包全绿）、`go vet ./...`、`make test-mysql` 全绿；`EIHELP_LIVE_PROMPT=1` 飞轮标准化查重样例 **6/6** 全中；独立后端 Code Review 检出的 5 High / 4 Medium / 7 Low 全部修复复验。

## ch07 验收记录（2026-12-07，分层会话上下文管理）

- **建表与验收命令**：
  ```bash
  make schema-ch07 && make build && make ch07-accept
  ```
- **验收结果（全 5 条通过）**：
  1. **启动自检**：仅将窗口压至 `MODEL_CONTEXT_WINDOW=20000`（其余默认），启动立即打 Error 报警 `上下文预算不足`。
  2. **默认大窗口 20 轮（验收 #1 & #3）**：`conv=173` 连续 20 轮全部成功、**零降级、零摘要**。
  3. **演示预算级联与跨摘要回忆（验收 #2 & #4）**：`MODEL_CONTEXT_WINDOW=18000 MAX_OUTPUT_TOKENS=2000 MAX_USER_INPUT_TOKENS=2000 MAX_AGENT_STEPS=3 TOOL_RESULT_MAX_TOKENS=1200 RERANK_TOP_K=5` 启动精确算出 `history=5650 / layer1=3954 / layer2=1695`；`conv=174` 聊至第 17 轮完整触发 `层1 降级` → `summary trigger` → `summary start` → `summary done 第1段`（后台异步不阻塞回复）；随后追问「最开始那个订单后来怎么说」成功靠摘要回忆出订单号 `1001`、手机号 `13800138000` 与退货/物流诉求；`log/app.log` 可直接 `grep model_ctx` 与 `grep history_ctx`。
  4. **多会话侧栏与只读接口（验收 #5）**：`GET /api/conversations` 返回 `has_summary: true` 与首问预览，`GET /api/conversations/:id/messages` 完整回载 35 条原文；浏览器实测新建多会话、切回旧会话完整回载、续聊自动置顶，零控制台/网络错误。
  5. **单测与 Prompt 实测**：`go test ./... -race -count=1`（15/15 包全绿）、`make test-mysql` 全绿、`EIHELP_LIVE_PROMPT=1` 摘要标注样例 3/3 通过。

## ch04 验收记录（2026-12-06，全量 300 题）

- **全量 300 题（可答 240 + 库外 60）四策略评估报告**（[data/ch04/reports/rag_eval.txt](data/ch04/reports/rag_eval.txt)）：

| 策略 | A_policy (R@5 / MRR) | B_model (R@5 / MRR) | C_colloquial (R@5 / MRR) | E_multi (R@5 / MRR) | **overall (R@5 / MRR)** | 答案覆盖度 |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `vector` | 1.000 / 0.931 | 1.000 / 0.903 | 1.000 / 0.882 | 0.900 / 0.643 | 0.975 / 0.840 | 0.964 |
| `bm25` | 1.000 / 0.912 | **1.000 / 0.992** | 0.800 / 0.608 | 0.839 / 0.593 | 0.910 / 0.776 | 0.924 |
| `hybrid` | 1.000 / 0.922 | 1.000 / 0.975 | 0.933 / 0.769 | 0.872 / 0.643 | 0.951 / 0.827 | 0.969 |
| `hybrid_rerank` | **1.000 / 0.956** | **1.000 / 1.000** | **1.000 / 0.958** | **0.942 / 0.674** | **0.985 / 0.897** | **0.971** |

- **生成段忠实度与库外拒答（全量 300 题）**：
  - `hybrid_rerank` Faithfulness：**0.983（233/237）**，检出 4 条编造个案（`A14 / A51 / C18 / C58`）已自动落库 MySQL `faith_cases`（`make kb-review` 后在 `/rag-eval` 可查看与处置）。
  - `D_absent` 库外应拒答率：**0.983（59/60）**（低分闸拦下 59 条；唯一未拦 `D3`「发票邮寄到公司另一个地址」在 `billing-shipping.md` 中确有「纸质发票需在申请时备注邮寄地址，不接受面单改寄」条款）。
- **端到端验收（`make ch04-accept`）**：
  1. 问「`MH-LP100 适用多重的猫？`」：BM25 精准命中 `商品规格手册 / 智能猫砂盆 Pro(型号 MH-LP100)`，回答带 `[1]` 引用编号且 `/api/agent` 返回 10 条 `citations`。
  2. 问「`你们平台跨境保税仓直邮的进口关税怎么算，退货时关税能退吗？`」：两道闸拦截（`top=0.002 < 0.30`），显式拒答并落库 `low_confidence_questions`（`source=retrieval_low_conf`）。
  3. `/api/chat` SSE 流成功推送 `{"citations": [...]}` 扩展帧，聊天页支持点击 `[n]` 查看章节路径与原文，左下角挂一次性 👍/👎 反馈；本机后台 `127.0.0.1:8081/rag-eval` 可展示报告与处置 `faith_cases`。

## ch03 验收记录

| 验收 | 已验证的结果 |
|---|---|
| 文档导入与重跑 | 真实 SiliconFlow `BAAI/bge-m3` + Milvus 导入 49 块，原样重跑无重复。 |
| `BASE_URL=http://127.0.0.1:18080 make kb-accept` | 5/5：「邮费是多少」及同义改写均召回正确运费条款，客服回答含 99 / 6 / 12 元；小提琴问题虽查到通用资料，客服明确没有专属保障；低分探针直查检索器无命中；客服端口 `/api/qa` 返回 404。 |
| `TestKBImportRecoveryLive` | 隔离 MySQL + Milvus，使用合成向量。两个中断点各恢复 49 块，主键不变且无 `pending`；同一测试通过审核 API 验证采纳前不可检索、失败可重试、重复采纳不增行、弃用不发布。 |
| `TestMiningPromptLiveAnnotated` | `KB_MINING_LIVE_EVAL=1 go test ./internal/kb -run '^TestMiningPromptLiveAnnotated$' -count=1 -v`：真实模型在合成标注集上 3/3；这不是审核发布的端到端验证。 |

目前仅用 dense 召回和分数阈值，没有关键词召回、混合检索或重排。相似度衡量文本接近程度，不保证资料覆盖所问对象；不能把通用条款当专属保障。独立评审发现的地址逗号脱敏、gRPC 连接复用、发布批次超时和验收断言问题均已修正。浏览器另验证了本机审核页与状态切换，采纳和失败重试的页面交互用替身服务验证。抽取、浏览器和真实存储验收分开执行，未用真实客户会话串跑全流程。

### ch02 历史验收(2026-12-05,DeepSeek `deepseek-flash`)

以下是当时 SQL FAQ 与工具链的结果，不代表当前向量检索行为。

| 验收 | 结果 |
|---|---|
| ① 聊天页问「订单 1001 的物流到哪了」 | 气泡出现 🔧 `query_logistics` ✓ 徽章,基于 mock 物流数据逐字作答(1.7s) |
| ② 问「退货政策是什么」 | 🔧 `query_faq` ✓,答出「7 天无理由」 |
| ③ 问「邮费是多少」 | 🔧 `query_faq` ✓ 但 **found:false**,客服如实答"暂时没查到"并建议人工 —— 漏召回如预期复现。中间有一段弯路:工具参数原来叫 `keyword`,模型会把「邮费」改写成「运费」再查,漏召回被 function calling 的隐式查询改写掩盖了;按课程设计把参数改成"用户的问题原话 `question`"、关键词由工具内部抽取后,模型老老实实传原话,LIKE 对「邮费」三层都碰不到「运费怎么算」。同义的「发票怎么开」则靠两字切分碰到了「发票如何开具」。这就是 ch03 向量检索要解决的那道语义鸿沟 |

**两条真机才发现的事**:
- 第二轮不绑工具时,DeepSeek 偶尔会把工具调用标记(`<｜DSML｜ calls>…`)当正文吐出来——模型在回灌后仍想再查一次。已做三层兜底:system prompt 写明「工具只会执行一次,拿到结果直接作答」、服务端落库前清掉标记、页面渲染前再清一次。
- 跨轮只回放最终回答(不带工具交换)是参考项目的做法;真机上看到模型在思考里困惑「上一轮助手说的物流数据是哪来的」。改成回放完整工具交换(仍在预算内)是一个待拍板的调整,见 dev-notes。

## 测试与评估

```bash
make test     # 单元测试,全部用假模型,不花钱
make eval     # 用 testdata/eval 下的标注样例给 Prompt 打分(真调模型,需要密钥;没有密钥自动跳过)
```

- 可单测的代码走 TDD:`internal/{config,api,session,prompt,llm,chat,aftersales,eval}`。
- Prompt 产出不写单测,改跑评估集:`testdata/eval/extract_samples.json`(12 条售后描述,核对订单号与诉求类型)、`chat_scenarios.json`(6 个客服场景的规则检查 + 原文目检)、`tool_samples.json`(14 条「问法 → 期望工具」,含手机号查单、按品类逛商品;核对模型选没选对工具,query_faq 的漏召回记在明细里不算选择错误)。
- MySQL 侧:`make test-mysql` 对 Docker 里的 MySQL 跑同一套 repository 用例。

### ch02 历史测试与评估(2026-12-05,DeepSeek `deepseek-flash` @ api.deepseek.com,思考模式默认开)

| 检查 | 结果 |
|---|---|
| `go test ./... -race` | 12 个包全绿(假模型 + sqlite 内存库) |
| `make test-mysql` | repository 用例对 Docker MySQL 全绿 |
| `make eval` | **通过 32/32**(提取 12/12,对话场景 6/6,工具选择 14/14);过程中两次修正:评估规则「期望工具须被调用,多调不算错」、prompt + 清理 DSML 标记;工具按课程设计更新后 FAQ 参数改为问题原话,「邮费」漏召回端到端复现 |
| `make accept`(ch01 三条) | 通过(`scripts/accept_chat.sh` 已切到 `user_id + conversation_id` 契约) |
| 聊天页三条验收 | 见上「ch02 历史验收」 |

当前 `make accept` 仍可用：对运行中的客服服务检查 SSE、多轮上下文、结构化提取和物流工具。ch03 验收另跑 `make kb-accept`。

### ch02 历史观察

- DeepSeek V4 默认思考模式:同一轮里先来 100 多帧 `reasoning_content`,再来正文帧;思考 token 计入 `max_tokens`,`MAX_TOKENS=1024` 对客服回复够用,若换成更长回答的场景可以调大或用 `LLM_EXTRA_JSON={"thinking":{"type":"disabled"}}` 关掉。
- 订单号这类长数字会被切成多帧(如 `**20261203` + `123456**`),验收脚本必须拼完正文再核对,不能对着原始帧 grep。

## 目录

```
cmd/eihelp          客服入口            cmd/eval            评估脚本         cmd/smoketool  工具调用冒烟
cmd/kb              知识库命令与本机审核  data/kb             六份 Markdown 语料
deploy/             MySQL / Milvus Compose、cron 示例       sql/          ch02 / ch03 DDL + 历史 FAQ seed
internal/store      MySQL 模型与 repository(单测 sqlite,集成 MySQL)
internal/kb         切块、嵌入、检索、抽取与发布   internal/kbadmin  本机审核页与 API
internal/observability Langfuse Eino 回调与按意图成本统计
internal/flywheel   飞轮标准化查重流水线与审核写回服务
internal/tools      业务工具 + 注册中心 + 执行引擎 + MCP Client
internal/app        装配                internal/api        路由、OpenAI 兼容 SSE、错误契约
internal/chat       对话服务(领域事件)  internal/aftersales  提取服务
internal/session    会话存储 + 裁剪      internal/prompt     eino ChatTemplate + 模板文件
internal/llm        eino-ext openai 工厂 internal/config     .env
internal/eval       打分规则            internal/testutil/fakemodel  可脚本化的假模型
```

## 配置

见 [`.env.example`](.env.example) 与 [配置契约](internal/config/SPEC.md)。`EMBED_BASE_URL`、`EMBED_API_KEY` 与聊天模型分开配置；`MILVUS_ADDRESS` 默认 `127.0.0.1:19530`，`FAQ_MIN_SCORE` 默认 `0.46`。厂商私有参数走 `LLM_EXTRA_JSON`(JSON 对象,原样并入请求体),例如 DeepSeek V4 想关思考模式填 `{"thinking":{"type":"disabled"}}`。
