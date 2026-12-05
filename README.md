# EiHelp · 电商智能客服( Go + eino + gin)

面向 C 端买家的售后智能客服。按章节演进,**第一章只做纯对话**:SSE 流式多轮对话、eino 模板化的 System Prompt、售后描述结构化提取、按 token 预算裁剪历史。不调工具、不接真实订单系统。

- 产品目标与范围:[`goal-and-requirements.md`](goal-and-requirements.md)
- 第一章设计与决策:`.thinkrail/context/TASK-ch01-pure-chat.md`(本地)
- 开发过程留痕:[`dev-notes/ch01.md`](dev-notes/ch01.md)

## 快速开始

```bash
cp .env.example .env      # 填 LLM_BASE_URL / LLM_API_KEY / LLM_MODEL
make run                  # http://localhost:8080
```

浏览器打开 **http://localhost:8080/** 就是聊天页:消息气泡、回复逐字流式显示、思考过程可折叠、自动记住会话 id 连续多轮聊。换上游只改 `.env` 三行,代码不动:GPT `https://api.openai.com/v1` · Claude `https://api.anthropic.com/v1/` · DeepSeek `https://api.deepseek.com/v1` · Ollama `http://localhost:11434/v1`。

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

### `POST /api/chat`(SSE)

请求:`{"session_id": "可选", "message": "必填"}`。`session_id` 不传则服务端生成,随首帧顶层 `session_id` 字段和响应头 `X-Session-Id` 回传。

响应是 OpenAI 兼容的 `chat.completion.chunk`:

```
data: {"id":"chatcmpl-…","object":"chat.completion.chunk","model":"…","session_id":"…","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"id":"chatcmpl-…",…,"choices":[{"index":0,"delta":{"content":"您"},"finish_reason":null}]}
…（推理模型的思考内容走同一帧的 delta.reasoning_content,不混进 content）
data: {"id":"chatcmpl-…",…,"session_id":"…","choices":[],"usage":{"prompt_tokens":132,"completion_tokens":48,"total_tokens":180}}

data: [DONE]
```

- 会话历史存进程内存,重启清空;同一会话第二轮起带上历史。历史按 token 预算(默认 2000,`HISTORY_TOKEN_BUDGET`)从新到旧保留**完整轮次**,System Prompt 不计入预算,超预算的旧消息直接丢弃。
- 每轮只有**完整收到回复**才写入历史;上游失败、客户端中途断开的那一轮不写。
- 错误:请求非法 → 400;首 token 之前上游失败 → 502 JSON;流中途失败 → `data: {"error":{"message":…,"type":"upstream_error"}}` 后 `[DONE]`。错误体统一是 OpenAI 风格 `{"error":{"message","type","code"}}`。

### `POST /api/extract`

请求:`{"text": "买家的售后描述"}`。响应:

```json
{"order_id": "MH20260701123 或 null", "request_type": "退款|换货|维修|投诉|其他", "expected_solution": "一句话"}
```

- 机制:OpenAI 协议 `response_format=json_object`(DeepSeek 只支持这个,`json_schema` 会 400)+ 提示词定字段 + Go 侧解析/归一化/枚举校验/订单号交叉核对(原文没有的订单号一律 `null`)。
- 失败原样重试一次,再失败回 502(`invalid_structured_output` / `upstream_unavailable` / `response_format_unsupported`),不静默降级。

### `GET /healthz`

`{"status":"ok"}`。

## 测试与评估

```bash
make test     # 单元测试,全部用假模型,不花钱
make eval     # 用 testdata/eval 下的标注样例给 Prompt 打分(真调模型,需要密钥;没有密钥自动跳过)
```

- 可单测的代码走 TDD:`internal/{config,api,session,prompt,llm,chat,aftersales,eval}`。
- Prompt 产出不写单测,改跑评估集:`testdata/eval/extract_samples.json`(12 条售后描述,核对订单号与诉求类型)、`testdata/eval/chat_scenarios.json`(6 个客服场景的规则检查 + 原文目检)。

### 最近一次结果(2026-12-04,DeepSeek `deepseek-flash` @ api.deepseek.com,思考模式默认开)

| 检查 | 结果 |
|---|---|
| `go test ./... -race` | 9 个包全绿(假模型) |
| `make eval` | **通过 18/18**(提取 12/12,对话场景 6/6),耗时 25s |
| `make accept` | **三条全部通过**:流式 378 帧 + `[DONE]` + 响应头 session_id;第二轮复述订单号 `20261203123456`;提取 `{"order_id":"20261203123456","request_type":"退款","expected_solution":"蓝牙耳机到货后一只没有声音,要求退款"}` |

### 第一时间看到的现象

- DeepSeek V4 默认思考模式:同一轮里先来 100 多帧 `reasoning_content`,再来正文帧;思考 token 计入 `max_tokens`,`MAX_TOKENS=1024` 对客服回复够用,若换成更长回答的场景可以调大或用 `LLM_EXTRA_JSON={"thinking":{"type":"disabled"}}` 关掉。
- 订单号这类长数字会被切成多帧(如 `**20261203` + `123456**`),验收脚本必须拼完正文再核对,不能对着原始帧 grep。

## 目录

```
cmd/eihelp          服务入口            cmd/eval            评估脚本
internal/app        装配                internal/api        路由、OpenAI 兼容 SSE、错误契约
internal/chat       对话服务(领域事件)  internal/aftersales  提取服务
internal/session    会话存储 + 裁剪      internal/prompt     eino ChatTemplate + 模板文件
internal/llm        eino-ext openai 工厂 internal/config     .env
internal/eval       打分规则            internal/testutil/fakemodel  可脚本化的假模型
```

## 配置

见 `.env.example`。厂商私有参数走 `LLM_EXTRA_JSON`(JSON 对象,原样并入请求体),例如 DeepSeek V4 想关思考模式填 `{"thinking":{"type":"disabled"}}`。
