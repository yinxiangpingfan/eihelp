---
id: mod-config
type: module-design
status: draft
title: internal/config:.env 与进程环境变量 → 运行时配置
parent: eihelp-architecture
tags: [eihelp, module]
---

# internal/config

## 职责

把 `.env` 文件和进程环境变量装成一份校验过的 `Config`,是整棵依赖树的叶子。唯一的职责是"配置从哪来、怎么校验、出错时怎么报"。

## 契约

- `Load(envPath) (*Config, error)`:`envPath` 为空或文件不存在时只读进程环境变量;取值顺序进程环境变量 > `.env` > 默认值;空串视为未设置。进程环境优先是为了容器 / CI 直接注入密钥不改文件。
- 必填 `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL`,缺哪个报哪个、一次报全;可选项都有默认值。
- `LLM_EXTRA_JSON` 必须是 JSON 对象,解析成 `ExtraFields` 原样并入上游请求体(见 eihelp-architecture「上游接入」)。
- 数值字段有范围:温度 [0, 2] 且拒绝 NaN/Inf;超时秒数上限取 `MaxInt64 / time.Second`(再大会让 `time.Duration` 溢出成负数);`MAX_TOKENS` / `HISTORY_TOKEN_BUDGET` ≥ 1。
- ch02 新增:`MYSQL_DSN`(默认指向 Docker 的 3307 库,空串视为未设置)、`TOOL_TIMEOUT_SECONDS`(默认 5,1~3600)、`TOOL_MAX_PARALLEL`(默认 3,1~16)。

## 不变量

- `Load` 不修改进程环境(用 `godotenv.Read`,不用 `Load`),单测之间不串味。
- 错误信息不回显任何输入原文:`.env` 解析失败只报"格式不合法",数值字段只报变量名与合法范围——原文里可能有密钥。
- `APIKey` 只存在于 `Config`;调用方不得把它写进日志。

## 边界

- 允许依赖:godotenv。
- 禁止:知道任何厂商名字、知道 HTTP、知道 eino。
