# EiHelp · 电商智能客服( Go + eino + gin)

面向 C 端买家的售后智能客服。按章节演进,**第一章只做纯对话**:SSE 流式多轮对话、eino 模板化的 System Prompt、售后描述结构化提取、按 token 预算裁剪历史。不调工具、不接真实订单系统。

- 产品目标与范围:[`goal-and-requirements.md`](goal-and-requirements.md)
- 第一章设计与决策:`.thinkrail/context/TASK-ch01-pure-chat.md`(本地)
- 开发过程留痕:[`dev-notes/ch01.md`](dev-notes/ch01.md)

## 快速开始

```bash
cp .env.example .env      # 填 LLM_BASE_URL / LLM_API_KEY / LLM_MODEL
make db-up && make db-init   # Docker 起 MySQL(宿主 3307)并建表灌 faq 种子
make run                  # http://localhost:8080
```

浏览器打开 **http://localhost:8080/** 就是聊天页:消息气泡、回复逐字流式显示、思考过程可折叠、自动记住用户与会话连续多轮聊;客服会自己决定要不要调工具——订单 / 物流 / 商品 / 平台政策先查再答,气泡里有 🔧 工具徽章(执行中 → ✓ 耗时 / ✗ 失败)。换上游只改 `.env` 三行,代码不动:GPT `https://api.openai.com/v1` · Claude `https://api.anthropic.com/v1/` · DeepSeek `https://api.deepseek.com/v1` · Ollama `http://localhost:11434/v1`。

## 三条验收(curl)

**① 流式回复**——逐帧 `data: {...}`,末尾 `data: [DONE]`,响应头带 `X-Session-Id`:

```bash
curl -sNi -X POST localhost:8080/api/chat \
  -H 'Content-Type: application/json' \
  -d '{"message":"退换货政策是什么"}'
```

**② 两轮接上下文**——第二轮带第一轮返回的 `session_id`,能答出第一轮给的订单号:

```bash
curl -sN -X POST localhost:8080/api/chat -H 'Content-Type: application/json' \
  -d '{"session_id":"<上一轮的 X-Session-Id>","message":"我刚才说的订单号是多少?"}'
```

**③ 售后描述 → 结构化 JSON**:

```bash
curl -s -X POST localhost:8080/api/extract -H 'Content-Type: application/json' \
  -d '{"text":"我上周买的蓝牙耳机,订单号 20261203123456,到货就一只没声音,我要退款"}'
# {"order_id":"20261203123456","request_type":"退款","expected_solution":"商品到货损坏,要求退款"}
```

三条一次跑完(服务已启动时):`make accept`。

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

- 五个工具:`query_order`(订单号或手机号二选一 → 订单列表,查无给空列表 + 说明)、`query_product`(名称关键词或分类二选一 → 最多 10 条,超出截断并注明)、`query_logistics`(订单号 → 物流)——这三个是演示用 mock(以入参为随机种子、可复现,不接真实系统、不建表);`query_faq`(传用户问题原话,SQL LIKE 整句 → 词段 → 两字切分逐级放宽查 `faq` 表,查无返回「未找到」);`create_ticket`(写 `tickets` 表,会话置「已转人工」,出参带一句可念的确认话术,写操作不重试)。单轮内最多执行 `TOOL_MAX_PARALLEL`(默认 3)个工具调用,超出标 skipped。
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

### 第二章验收(2026-12-05,DeepSeek `deepseek-flash`)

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

### 最近一次结果(2026-12-05,DeepSeek `deepseek-flash` @ api.deepseek.com,思考模式默认开)

| 检查 | 结果 |
|---|---|
| `go test ./... -race` | 12 个包全绿(假模型 + sqlite 内存库) |
| `make test-mysql` | repository 用例对 Docker MySQL 全绿 |
| `make eval` | **通过 32/32**(提取 12/12,对话场景 6/6,工具选择 14/14);过程中两次修正:评估规则「期望工具须被调用,多调不算错」、prompt + 清理 DSML 标记;工具按课程设计更新后 FAQ 参数改为问题原话,「邮费」漏召回端到端复现 |
| `make accept`(ch01 三条) | 通过(`scripts/accept_chat.sh` 已切到 `user_id + conversation_id` 契约) |
| 聊天页三条验收 | 见上「第二章验收」 |

### 第一时间看到的现象

- DeepSeek V4 默认思考模式:同一轮里先来 100 多帧 `reasoning_content`,再来正文帧;思考 token 计入 `max_tokens`,`MAX_TOKENS=1024` 对客服回复够用,若换成更长回答的场景可以调大或用 `LLM_EXTRA_JSON={"thinking":{"type":"disabled"}}` 关掉。
- 订单号这类长数字会被切成多帧(如 `**20261203` + `123456**`),验收脚本必须拼完正文再核对,不能对着原始帧 grep。

## 目录

```
cmd/eihelp          服务入口            cmd/eval            评估脚本         cmd/smoketool  工具调用冒烟
deploy/             docker-compose(MySQL 3307)   sql/         四表 DDL + faq seed
internal/store      gorm 四表模型 + repository(单测 sqlite,集成 MySQL)
internal/tools      五个业务工具 + 注册表 + 执行器(超时/重试/错误回灌)
internal/app        装配                internal/api        路由、OpenAI 兼容 SSE、错误契约
internal/chat       对话服务(领域事件)  internal/aftersales  提取服务
internal/session    会话存储 + 裁剪      internal/prompt     eino ChatTemplate + 模板文件
internal/llm        eino-ext openai 工厂 internal/config     .env
internal/eval       打分规则            internal/testutil/fakemodel  可脚本化的假模型
```

## 配置

见 `.env.example`。厂商私有参数走 `LLM_EXTRA_JSON`(JSON 对象,原样并入请求体),例如 DeepSeek V4 想关思考模式填 `{"thinking":{"type":"disabled"}}`。
