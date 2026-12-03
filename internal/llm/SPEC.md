---
id: mod-llm
type: module-design
status: draft
title: internal/llm:eino-ext openai 模型工厂
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/llm

## 职责

从 `config.Config` 构建 eino 的 ChatModel,是代码里唯一知道 eino-ext openai 配置结构的地方。两份配置:

- `Chat()`:对话模型,不带 `response_format`,采样温度 `CHAT_TEMPERATURE`。
- `Extract()`:提取模型,强制 `ResponseFormat{Type: json_object}`,采样温度 `EXTRACT_TEMPERATURE`。

## 决策

- 用 `MaxTokens` 而不是标 deprecated 的 `MaxCompletionTokens`:后者发的是 `max_completion_tokens`,DeepSeek 不认。
- `ExtraFields` 非空才传,空 map 不传——避免给上游送一个无意义的字段。
- 返回类型是 `model.BaseChatModel`(不是 `ToolCallingChatModel`):上层对话服务不该依赖工具调用能力。
- 不提供 `json_schema` 开关,理由见 eihelp-architecture「结构化输出」。

## 契约

- 构造不触网;密钥是否有效要到第一次调用才知道。
- `Factory` 无状态、并发安全;`chatConfig` / `extractConfig` 是纯函数,便于单测映射。
