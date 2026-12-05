---
id: eihelp-architecture
type: architecture-design
status: draft
title: EiHelp 架构:单进程 HTTP 服务、OpenAI 协议接入、SSE 对话与结构化提取、Function Calling 工具链
parent: eihelp-goal
tags: [eihelp, architecture]
---

# 架构

## 拓扑

一个 Go 进程、一棵单向依赖树:

```
cmd/eihelp, cmd/eval, cmd/smoketool ─► internal/app(装配)
                                           │
                  ┌────────────────────────┼──────────────────────┐
            internal/api ──► internal/chat ──► internal/tools ──► internal/store(gorm)
                  │               │                                   │
                  │               └──────► internal/prompt ◄── internal/llm ──► internal/config
                  └──────► internal/aftersales
```

- `api` 只做协议翻译(HTTP ↔ 领域),不含业务;`chat` / `aftersales` 只产出领域结果,不认识 HTTP、SSE 或 OpenAI chunk。
- `chat` 是编排核心:两轮流式 + 工具执行 + 落库;`tools` 是工具层(五个业务工具、注册表、执行器);`store` 是唯一有状态的部分(MySQL);`prompt` / `llm` / `config` 无状态。
- `app` 是唯一的装配点:服务入口和评估脚本共用同一棵树。`internal/session`(ch01 的内存会话存储与裁剪算法)仍被 `chat` 用来裁剪历史,但内存 `Store` 已不再被引用,弃用保留。
- `eval` 与 `testutil/fakemodel`、`store/storetest` 是测试基础设施,不被业务包依赖。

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

- 四张表以 `sql/ch02-ddl.sql` 为准(应用不建表),gorm 只做映射;单测用 sqlite 内存库 `AutoMigrate`,`make test-mysql` 对 Docker MySQL 跑同一套用例。
- 落库顺序:user → 第一轮 assistant(content + `tool_calls` JSON)→ 每个工具一行 tool(结果或错误文本,`tool_call_id` 对号)→ 第二轮 assistant。第一轮没跑完(上游失败、客户端取消)不落 assistant 行。
- **跨轮只回放 user 与"有正文且无 tool_calls"的 assistant**(`ListReplayable`),工具交换只留在库里;再按 ch01 的 token 预算裁剪。*(unconfirmed:真机上看到模型因看不到上一轮的工具交换而在思考里怀疑数据来源,改为回放完整工具交换是一个待拍板的调整。)*
- 所有数据库错误以 `store.ErrDB` 包装,HTTP 层据此回 503(开流前)或错误帧(开流后)。

### SSE 契约:OpenAI 兼容 chunk + 一种扩展帧

`api.SSEWriter` 自己组帧。首帧 `delta.role=assistant` + 扩展字段 `conversation_id`,响应头 `X-Conversation-Id`;正文 / 思考走 `delta.content` / `delta.reasoning_content`;模型定工具时发标准 `delta.tool_calls`(参数合并完整后一次给全);执行状态发扩展帧 `{"tool_status":{name, tool_call_id, status, elapsed_ms, message}}`——只在线上给页面画徽章,**不入库**;usage 帧(两轮之和)后接 `[DONE]`。错误契约:请求非法 400、会话不存在 404、DB 503(都在开流前);首事件前上游失败 502;开流后错误帧。`/api/agent` 是同一编排的非流式出口,返回 `preamble / answer / tool_calls / tool_results / usage`。

### 上下文裁剪:整轮、首条 user、最新必留、不摘要

System Prompt 不计入预算;历史从最新往旧保留完整轮次,窗口第一条必须是 user,最新一条用户消息永远保留;超预算的旧消息直接丢弃。token 数用字符启发式估算,真实用量以上游 usage 为准。

### 配置:进程环境变量 > .env > 默认值

空串视为未设置;`.env` 路径不存在不算错误,路径是目录或格式不合法则启动失败。错误信息永远不回显输入原文。ch02 新增 `MYSQL_DSN`、`TOOL_TIMEOUT_SECONDS`、`TOOL_MAX_PARALLEL`;启动时连 MySQL 并 ping 一次,不通直接退出并提示 `make db-up && make db-init`。

### 日志

`log/slog` 到 stdout;记会话 id、工具名、耗时、ok / error、usage;**不记密钥、不记用户消息正文、不记工具结果正文**(可能含订单信息)。

## 不变量

- 依赖方向只能从上到下:`api → chat / aftersales → tools / store / prompt / llm → config`;业务包不得 import `api` 或 gin。
- 工具只能经 `tools.Registry` 注册、经 `tools.Executor` 执行;编排层不直接调用 `InvokableRun`。
- 工具参数 Schema 来自 Go struct 的 tag(`utils.InferTool`),不在代码里手写 JSON;需要会话身份的工具从 ctx 取,不得让模型传入 `conversation_id`。
- OpenAI chunk、HTTP 状态码、SSE 帧只住在 `api`;扩展帧不入库。
- Prompt 文案只住在 `internal/prompt/templates/*.md`;变量名集中在 `prompt` 包的常量。
- 任何厂商专有行为不得进入代码,只能通过配置表达。
- 可单测的代码用假模型 + sqlite 内存库做 TDD;Prompt 效果只能靠 `cmd/eval` 跑标注样例验证。

## 已知限制

- 会话只在 MySQL 单库;没有鉴权、限流、CORS。
- 跨轮回放不含工具交换(见上,待拍板);历史裁剪不生成摘要。
- 工单没有幂等设施,所以写操作不重试;并发同一会话的两轮可能交错落库。
- `query_faq` 是 SQL LIKE(整词没命中时按两字切分退化),同义改写的漏召回仍在——这是向量检索那一章的入口;真机上 function calling 的隐式查询改写会掩盖一部分漏召回("邮费"→"运费")。
- 对话评估是规则检查 + 人工目检,工具选择评估是"期望工具被调用"的集合检查,不是模型打分。
