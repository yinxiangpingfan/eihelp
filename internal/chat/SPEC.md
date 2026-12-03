---
id: mod-chat
type: module-design
status: draft
title: internal/chat:对话服务(领域事件流)
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/chat

## 职责

编排一轮对话:取会话 → 拼"裁剪后的历史 + 本轮消息" → 渲染客服模板 → 流式调模型 → 产出领域事件 → 完整收到回复后落历史。不认识 HTTP、SSE、OpenAI chunk。

## 契约

- `Stream(ctx, sessionID, message) (id, <-chan Event, error)`:只有调用前就能发现的错误(空消息)走返回值,其余都以 `EventFailed` 出现在通道里;通道关闭即本轮结束。
- 事件:`EventReasoning`(思考增量)/ `EventContent`(正文增量)/ `EventDone`(正常结束,带 usage,历史已落库)/ `EventFailed`(失败,带 error,不落库)。
- 对模型的依赖收窄为 `Stream` 方法(`Model` 接口),测试用 `testutil/fakemodel`。
- eino-ext 的流式块形状:每个 delta 是一条 `*schema.Message`(Content / ReasoningContent / ResponseMeta{FinishReason, Usage}),usage 单独一块——服务按这个形状拆事件。

## 不变量

- **完整收到回复才把 user + assistant 写入历史**;上游失败、客户端取消、只有思考没有正文都不写。
- 消费者停止读取 → ctx 取消 → 生产者在下一次发送事件时退出并 `Close()` 上游流;不在 ctx 已取消后继续写历史。
- usage 取流里最后一块带 `ResponseMeta.Usage` 的值;`TotalTokens` 为 0 时用 prompt + completion 补。

## 边界

- 允许依赖:`session`、`prompt`、eino `schema` / `model`。
- 禁止:import `api` 或 gin;知道 OpenAI chunk 长什么样。
