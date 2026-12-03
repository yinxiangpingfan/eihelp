---
id: eihelp-architecture
type: architecture-design
status: draft
title: EiHelp 架构:单进程 HTTP 服务、OpenAI 协议接入、SSE 对话与结构化提取
parent: eihelp-goal
tags: [eihelp, architecture]
---

# 架构

## 拓扑

一个 Go 进程、一棵单向依赖树:

```
cmd/eihelp, cmd/eval ─► internal/app(装配)
                              │
              ┌───────────────┼────────────────┐
        internal/api ──► internal/chat   internal/aftersales
              │               │                 │
              └──────► internal/session ◄──────┘
                              │
                 internal/prompt ◄── internal/llm ──► internal/config
```

- `api` 只做协议翻译(HTTP ↔ 领域),不含业务;`chat` / `aftersales` 只产出领域结果,不认识 HTTP、SSE 或 OpenAI chunk。
- `session` 是唯一有状态的部分(进程内);`prompt` / `llm` / `config` 无状态。
- `app` 是唯一的装配点:服务入口和评估脚本共用同一棵树,避免"服务里能跑、评估走的是另一套"。
- `eval` 与 `testutil/fakemodel` 是测试基础设施,不被业务包依赖。

## 跨模块决策

### 上游接入:一套 OpenAI 协议接四家

模型只经 `eino-ext/components/model/openai` 的 `ChatModelConfig{APIKey, BaseURL, Model, …}` 构建,靠 `BaseURL` 指向 GPT / Claude / DeepSeek / Ollama 任一兼容端点。任何"只在某一家可用"的特性都不能成为默认路线。两条具体取舍:

- 用 `MaxTokens` 而非标 deprecated 的 `MaxCompletionTokens`:DeepSeek 只认 `max_tokens`。
- 厂商私有参数(如 DeepSeek 的 `thinking`)不写进代码,由 `LLM_EXTRA_JSON` 原样并入请求体。

### 结构化输出:json_object + Go 侧校验

`response_format.type=json_object`,字段靠提示词约束,正确性靠 `aftersales` 的归一化、枚举校验、订单号交叉核对与一次重试。为什么不走另外两条:`json_schema` 在 DeepSeek Chat Completions 上稳定 400(2026-08~10 多个独立实测);function calling 式结构化在 DeepSeek V4 默认思考模式下强制 `tool_choice` 会 400,且第一章定了不碰 tools。不做配置开关。

### SSE 契约:OpenAI 兼容 chunk

`api.SSEWriter` 自己组帧(不用 gin 的 `c.SSEvent`,它写的是命名事件)。`session_id` 作为扩展字段只出现在首帧与末帧,响应头同时带 `X-Session-Id`;推理内容走 `delta.reasoning_content`,与正文分离;usage 帧后接 `[DONE]`。错误契约三段式:请求非法 → 400 JSON;首 token 之前上游失败 → 502 JSON(此时还没开流);开流后失败 → 错误帧 + `[DONE]`。

### 历史落库:完整回复才写

一轮对话只有在**完整收到回复**后才把 user + assistant 一起写入会话;上游失败、客户端中途断开、只有思考没有正文,都不写。这样失败的那一轮可以原样重试,不会被半截历史污染。消费者停止读取 → ctx 取消 → 生产者在下一次发送事件时退出并关闭上游流,不泄漏 goroutine。

### 上下文裁剪:整轮、首条 user、最新必留、不摘要

System Prompt 不计入预算;历史从最新往旧保留完整轮次,窗口第一条必须是 user,最新一条用户消息永远保留(哪怕它自己超预算);超预算的旧消息直接丢弃。token 数用字符启发式估算(中日韩 1 字 1 token,其余 4 字符 1 token,每条 +4 开销),不引 tiktoken——预算够用,真实用量以上游 usage 为准。

### 配置:进程环境变量 > .env > 默认值

空串视为未设置;`.env` 路径不存在不算错误,路径是目录或格式不合法则启动失败。错误信息永远不回显输入原文——`.env` 里躺着密钥,数值字段的非法值也可能是误贴的密钥。

### 日志

`log/slog` 到 stdout;记会话 id、历史条数、usage、耗时、错误原因;**不记密钥、不记用户消息正文、不记模型原样输出**(解析失败只记长度与 finish_reason)。

## 不变量

- 依赖方向只能从上到下:`api → chat / aftersales → session / prompt / llm → config`;业务包不得 import `api` 或 gin。
- OpenAI chunk、HTTP 状态码、SSE 帧只住在 `api`;换下游契约不动服务层。
- Prompt 文案只住在 `internal/prompt/templates/*.md`;变量名集中在 `prompt` 包的常量。
- 任何厂商专有行为不得进入代码,只能通过配置(`LLM_EXTRA_JSON` / `LLM_BASE_URL`)表达。
- 可单测的代码用假模型(`testutil/fakemodel`)做 TDD;Prompt 效果只能靠 `cmd/eval` 跑标注样例验证。

## 已知限制(第一章)

- 会话只在进程内存,重启清空;上限 1000 个、空闲 2 小时淘汰,没有持久化。
- 没有鉴权、限流、CORS(聊天页后置)。
- 历史裁剪不生成摘要,超预算的上下文直接丢失。
- 同一会话并发请求按到达顺序串行写入,模型调用期间不持锁;两个请求交错写历史的可能性接受。
- 对话评估是规则检查 + 人工目检,不是模型打分。
