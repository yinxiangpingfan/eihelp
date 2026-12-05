---
id: mod-api
type: module-design
status: draft
title: internal/api:HTTP 契约、OpenAI 兼容 SSE(含工具帧)、非流式 agent 出口、错误体
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/api

## 职责

HTTP 层:gin 路由、请求 / 响应契约类型、OpenAI 兼容的 SSE 组帧、工具状态扩展帧、错误体、内嵌的演示聊天页。只做协议翻译,不含业务;每个 handler 都是"解析请求 → 调服务 → 翻译结果或错误"。

## 路由

- `POST /api/chat`(SSE)→ `ChatHandler.Handle` → `chat.Service`
- `POST /api/agent`(非流式)→ `ChatHandler.HandleAgent`,同一编排,一次返回 `preamble / answer / tool_calls / tool_results(result 或 error)/ usage`
- `POST /api/extract` → `ExtractHandler` → `aftersales.Service`
- `GET /healthz`;`GET /` → 内嵌聊天页(`static/index.html`,单文件、无构建步骤,同源 `fetch` + `ReadableStream` 解析 SSE,画工具徽章)
- `NewRouter` 对传 nil 的 handler 不注册对应路由(测试按需装配)。

## SSE 契约(`SSEWriter`)

- 自己组帧,不用 gin 的 `c.SSEvent`。每帧 `data: <json>\n\n`,写完立即 Flush;写失败把错误返回,调用方据此取消上游。
- 首帧:`delta.role=assistant` + 顶层扩展字段 `conversation_id`;正文 `delta.content`;推理 `delta.reasoning_content`;模型定工具 → 标准 `delta.tool_calls`(index / id / type / function{name, arguments},参数合并完整后一次给全);执行状态 → 扩展帧 `{"tool_status":{name, tool_call_id, status, elapsed_ms, message}}`,**不入库**;末帧 `choices: []` + `usage`(两轮之和)+ `conversation_id`;然后 `[DONE]`。
- 响应头:`text/event-stream; charset=utf-8`、`no-cache`、`keep-alive`、`X-Accel-Buffering: no`、`X-Conversation-Id`。

## 错误契约

统一 OpenAI 风格 `{"error":{"message","type","code"}}`。`/api/chat` 与 `/api/agent`:`user_id` / `message` 为空或 JSON 非法 → 400;`conversation_id` 不存在 → 404;DB → 503(都在开流之前);首事件之前上游失败 → 502 JSON;开流之后失败 → 错误帧 + `[DONE]`。工具执行失败不是请求失败(回灌给模型,徽章 ✗)。`/api/extract`:空 text / 坏 JSON → 400;上游问题 502,`code` 区分三种。

## 边界

- 允许依赖:gin、`chat`、`aftersales`、`store`(仅 `ErrDB` 哨兵)。
- 禁止:直接依赖 `tools` / `session` / `prompt`;这里不出现任何业务判断。
