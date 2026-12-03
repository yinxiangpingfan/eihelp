---
id: mod-aftersales
type: module-design
status: draft
title: internal/aftersales:售后描述 → 工单字段(json_object)
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/aftersales

## 职责

把一段口语化的售后描述提取成工单字段 `Ticket{order_id, request_type, expected_solution}`。字段与枚举(`退款 / 换货 / 维修 / 投诉 / 其他`)与参考项目 MewHelp 对齐,后续章节直接复用。

## 处理链

渲染提取模板 → `Generate`(上游是 json_object 模式,只保证合法 JSON)→ 去围栏 → `json.Unmarshal`(失败则截第一个 `{` 到最后一个 `}` 再试一次,容忍模型多吐的解释文字)→ 归一化(`无 / null / none / n/a / 空` → `nil`)→ 枚举五选一 + 方案非空 → **订单号交叉核对**:原文里没出现的订单号一律置 `null`(不编造,见 eihelp-goal「提取不编造」)。

## 失败策略

- 原样重试一次(共 2 次),再失败抛 `ErrInvalidOutput`。不把枚举外 quiet 地归成"其他"——那会把格式错误伪装成正常工单。
- 网络 / 超时 / 5xx 抛 `ErrUpstream`;上游对 `response_format` 的 400 抛 `ErrUnsupportedResponseFormat` **且不重试**(配置不匹配重试没意义);调用方 ctx 已取消不重试。
- 日志只记第几次尝试、finish_reason、内容长度与解析错误,不记原文和模型原样输出。

## 边界

- 允许依赖:`prompt`、eino `schema` / `model`。
- 禁止:知道 HTTP 状态码;import `api`。
