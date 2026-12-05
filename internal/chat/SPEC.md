---
id: mod-chat
type: module-design
status: draft
title: internal/chat:对话服务(两轮流式 + 工具执行 + 落库的编排核心)
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/chat

## 职责

编排一轮对话:取 / 建会话 → 落库 → 从 DB 读可回放历史并裁剪 → 第一轮(绑工具)流式 → 有 tool_calls 就执行、落库、回灌 → 第二轮(不绑工具)流式 → 落库。产出领域事件,不认识 HTTP、SSE、OpenAI chunk。

## 契约

- `New(Deps{Model, Templates, Repo, Tools, Executor}, Options)`:在这里把工具绑到模型上一次(`WithTools`),之后每轮复用;`Model` 必须同时支持 `Stream` 与 `WithTools`。
- `Stream(ctx, userID, conversationID, message) (id, <-chan Event, error)`:`conversationID` 为 0 时新建;只有调用前就能发现的错误走返回值(`ErrEmptyMessage` / `ErrEmptyUserID` / `ErrConversationNotFound` / `ErrDB`),其余都以 `EventFailed` 出现;通道关闭即本轮结束。
- 事件:`EventReasoning` / `EventContent`(第一轮的前置说明与第二轮的最终回答都走它)/ `EventToolCall`(参数已合并完整)/ `EventToolStatus`(running / ok / error / skipped,ok 时带 `Output`)/ `EventDone`(usage 为两轮之和)/ `EventFailed`。
- 第二轮输入 = 第一轮输入 + 合并后的 assistant(含 `ToolCalls`)+ 每个结果一条 `schema.ToolMessage(content, tool_call_id, WithToolName)`;工具失败 / 跳过也作为 tool 消息回灌。

## 不变量

- **单轮边界**:第二轮不绑工具,模型无从再发起工具调用。
- 落库顺序:user → assistant(content + tool_calls JSON)→ tool 行 → 最终 assistant;第一轮没跑完(上游失败、客户端取消)不落 assistant 行。
- 跨轮只回放 user 与无 tool_calls 的 assistant(`ListReplayable`);*(unconfirmed:改为回放完整工具交换是待拍板的调整,见 eihelp-architecture)*。
- 空内容算失败:无工具路径下第一轮正文为空 → `EventFailed`;有工具路径下前置说明与最终回答都为空 → `EventFailed`。
- 第二轮正文落库前经 `sanitizeContent` 清掉漏进来的 DSML 工具调用标记(页面端也会清一次)。
- 所有 DB 错误以 `store.ErrDB` 包装。

## 边界

- 允许依赖:`session`(裁剪)、`prompt`、`store`、`tools`、eino `schema` / `model`。
- 禁止:import `api` 或 gin;直接调用 `InvokableRun`;知道 OpenAI chunk 长什么样。
