---
id: mod-api
type: module-design
status: draft
title: internal/api:HTTP 契约、OpenAI 兼容 SSE、错误体
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/api

## 职责

HTTP 层:gin 路由、请求 / 响应契约类型、OpenAI 兼容的 SSE 组帧、错误体。只做协议翻译,不含业务;每个 handler 都是"解析请求 → 调服务 → 翻译结果或错误"。

## 路由

- `POST /api/chat`(SSE)→ `ChatHandler` → `chat.Service`
- `POST /api/extract` → `ExtractHandler` → `aftersales.Service`
- `GET /healthz`
- `GET /` → 内嵌的演示聊天页(`static/index.html`,单文件、无构建步骤,同源 `fetch` + `ReadableStream` 解析 `/api/chat` 的 SSE)
- `NewRouter` 对传 nil 的 handler 不注册对应路由(测试按需装配)。

## SSE 契约(`SSEWriter`)

- 自己组帧,不用 gin 的 `c.SSEvent`(它写 `event:` 命名事件)。每帧 `data: <json>\n\n`,写完立即 Flush;写失败把错误返回,调用方据此取消上游。
- 首帧:`delta.role=assistant` + 顶层扩展字段 `session_id`;正文帧 `delta.content`;推理帧 `delta.reasoning_content`;末帧 `choices: []` + `usage` + `session_id`;然后 `data: [DONE]`。`finish_reason` 恒为显式 `null`,与 OpenAI 中间帧一致。
- 响应头:`text/event-stream; charset=utf-8`、`no-cache`、`keep-alive`、`X-Accel-Buffering: no`、`X-Session-Id`。

## 错误契约

统一 OpenAI 风格 `{"error":{"message","type","code"}}`,`type` ∈ {`invalid_request_error`, `upstream_error`}。`/api/chat` 三段式:请求非法 → 400 JSON;首个事件之前上游失败 → 502 JSON(还没开流,可以回普通响应);开流之后失败 → 错误帧 + `[DONE]`。`/api/extract`:空 text / 坏 JSON → 400;上游问题一律 502,`code` 区分 `invalid_structured_output` / `upstream_unavailable` / `response_format_unsupported`。

## 边界

- 允许依赖:gin、`chat`、`aftersales`。
- 禁止:直接依赖 `llm` / `session` / `prompt`;这里不出现任何业务判断(例如"什么算失败"由服务层决定)。
