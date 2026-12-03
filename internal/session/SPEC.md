---
id: mod-session
type: module-design
status: draft
title: internal/session:进程内会话存储与 token 预算裁剪
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/session

## 职责

两件事:会话历史住在哪(`Store`),发给模型的历史窗口有多长(`TrimHistory` + token 估算)。它是系统里唯一有状态的包。

## Store

- `map[id]*Session` + RWMutex 只保护 map;每个 `Session` 自带锁保护自己的消息与活动时间。这样模型调用期间不持任何锁,写入按到达顺序串行。
- `GetOrCreate("")` 生成 32 位十六进制 id;`Append` 对未知 id 不建会话(防止悄悄创建幽灵会话)。
- 淘汰:每次 `GetOrCreate` 顺手清理空闲 ≥ ttl 的会话;新建时若到了上限,淘汰最久没活动的。当前默认 1000 个 / 2 小时。
- 历史里**不含 System Prompt**——那由 `prompt` 层每轮现拼,不进存储。

## TrimHistory

- 从最新往旧保留**完整轮次**,累计估算 token 不超过预算;窗口第一条必须是 user(不能以半轮开头);最新一条永远保留,哪怕它自己超预算——它是本轮要回答的消息。不生成摘要,超预算的旧消息直接丢弃。
- 估算:中日韩字符(汉字、假名、谚文、CJK 标点、全角形)1 字 1 token,其余 4 字符 1 token 向上取整,每条消息另加 4 token 开销。不引 tiktoken:零依赖、无首次下载,精度足够做预算;真实用量以上游 usage 为准。

## 边界

- 允许依赖:eino `schema`(消息类型)。
- 禁止:知道模型、HTTP、配置来源;调用方传预算,不自己读 `.env`。
