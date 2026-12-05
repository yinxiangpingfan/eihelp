---
id: mod-prompt
type: module-design
status: draft
title: internal/prompt:eino ChatTemplate 与 System Prompt 模板
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/prompt

## 职责

System Prompt 的唯一住所。模板是 `templates/*.md` 文件(`go:embed` 打进二进制),渲染用 eino `prompt.FromMessages(schema.FString, …)`;变量名集中在本包常量。改文案只改文件,不碰代码。

## 三套模板

- **客服对话(ch01,弃用保留)**:`Chat` 模板 = `SystemMessage(人设 + 职责范围 + 行为约束)` + `MessagesPlaceholder("history")`,`/api/chat` 已不再引用。人设文案*(unconfirmed)* 套自参考项目 MewHelp,正式文案由用户提供后替换。
- **客服 + 工具(ch02,`/api/chat` 在用)**:`Agent` 模板,同样结构,多了「工具使用原则」——订单 / 物流 / 商品问题必须先调工具、没给单号先向用户要;政策问题先 `query_faq`,查不到如实说;只在用户明确要求转人工 / 投诉时才 `create_ticket`;工具结果是唯一事实来源;**工具只会执行一次,拿到结果直接作答、不要再调**(防第二轮的 DSML 标记泄漏);调用工具前的说明也用中文。与 `Chat` 共用变量。
- **售后提取**:`SystemMessage(字段定义 + JSON 示例)` + `UserMessage("{text}")`。用户原文是变量的值,不会被当成模板语法解析。

## 不变量

- 模板语法是 eino FString(底层 pyfmt,PEP 3101):`{var}` 是变量,`{{` `}}` 是字面花括号,单个 `{x}` 缺 key 直接报错。所以 JSON 示例必须写成 `{{ "order_id": … }}`;测试锁定"渲染后含 `{"order_id"` 且不含 `{{`"。
- 提取模板必须包含 "json" 一词:DeepSeek 的 json_object 模式硬要求,否则直接拒绝请求;有测试锁定。
- 缺变量时渲染报错而不是留空——人设缺了店铺名比报错更糟。
- 单测只锁"能渲染、变量在场、约束关键词在场、转义正确";效果验证走 `cmd/eval` 的标注样例。
