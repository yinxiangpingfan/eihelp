---
id: mod-config
type: module-design
status: draft
title: internal/config:.env 与进程环境变量 → 运行时配置
parent: eihelp-architecture
tags: [eihelp, module, ch03]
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

### ch03 配置

| 配置 | 默认值与用途 |
|---|---|
| `EMBED_BASE_URL` | `https://api.siliconflow.cn/v1`，独立于 `LLM_BASE_URL`，嵌入客户端追加 `/embeddings`。 |
| `EMBED_API_KEY` | 默认无，不借用 `LLM_API_KEY`。仅嵌入操作需要，不是 `config.Load` 的全局必填项；缺失时客服的 FAQ 返回工具错误。 |
| `MILVUS_ADDRESS` | `127.0.0.1:19530`，本机 Milvus gRPC 地址。 |
| `FAQ_MIN_SCORE` | `0.46`；只接受 `[-1, 1]` 内有限数，含边界。ch03 遗留 dense 检索阈值。 |

### ch04 配置

| 配置 | 默认值与用途 |
|---|---|
| `RERANK_BASE_URL` | `https://api.siliconflow.cn/v1`，重排客户端追加 `/rerank`。 |
| `RERANK_API_KEY` | 留空时自动回退复用 `EMBED_API_KEY`。 |
| `RERANK_MODEL` | `BAAI/bge-reranker-v2-m3`。 |
| `RECALL_TOP_K` | `50`（1~200），dense 与 BM25 各路召回深度。 |
| `RERANK_TOP_K` | `10`（1~50），精排输出条数。 |
| `RERANK_MIN_SCORE` | `0.3`（0~1），机械证据闸与 `category` 过滤回退阈值。 |
| `SUBQUERY_SPLIT` | `true`，是否对多句问题按标点拆分子句并轮转去重合并。 |
| `FAQ_TOOL_TIMEOUT_SECONDS` | `30`（1~3600），`query_faq` 工具单独超时覆盖（且不重试）。 |

`cmd/kb` 的 `schema / import / resume / review / search` 读取独立的知识连接配置（`-env` 默认 `.env`），不要求聊天模型配置；例外是 `search -use-threshold` 通过 `config.Load` 取阈值，因此需要 `LLM_*` 三项。`mine` 有明确允许清单时使用完整 `config.Load` 和抽取模型；`KB_MINING_APPROVED_IDS` 只读进程环境，不从 `.env` 取值。

## 不变量

- `Load` 不修改进程环境(用 `godotenv.Read`,不用 `Load`),单测之间不串味。
- 错误信息不回显任何输入原文:`.env` 解析失败只报"格式不合法",数值字段只报变量名与合法范围——原文里可能有密钥。
- 聊天和嵌入密钥不得写入日志；配置错误不回显其原值。

## 边界

- 允许依赖:godotenv。
- 禁止：调用模型、嵌入服务或 Milvus，知道 HTTP 或 eino 的运行细节；提供默认地址不代表实现厂商协议。
