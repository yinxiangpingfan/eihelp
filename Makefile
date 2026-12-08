.PHONY: up down run build build-mcp mcp-logistics mcp-aftersales test vet eval accept smoke db-up db-init db-down db-logs test-mysql kb-up kb-schema kb-schema-ch04 schema-ch05 schema-ch06 schema-ch07 schema-ch08 schema-ch09 langfuse-up langfuse-down cost-report calibrate-confidence flywheel eval-flywheel kb-embed-smoke kb-rerank-smoke kb-milvus-smoke kb-init kb-import kb-rebuild kb-resume kb-mine kb-review kb-accept ch04-accept ch05-accept ch06-accept ch07-accept ch08-accept ch09-accept eval-rag

# 一键启动主业务服务（MySQL + Milvus + 物流/售后 MCP + EiHelp 主服务；Ctrl+C 停止 Go 进程）
up:
	bash scripts/up.sh

# 停止 MySQL + Milvus Docker 容器（Langfuse 由用户自行用 make langfuse-down 或 docker 管理）
down:
	$(KB_COMPOSE) down
	$(COMPOSE) down

# 启动服务(读 .env;需要 MySQL 已起并建表:make db-up && make db-init)
run:
	go run ./cmd/eihelp

# 编译到 bin/
build:
	go build -o bin/eihelp ./cmd/eihelp
	go build -o bin/kb ./cmd/kb
	go build -o bin/mcp-logistics ./cmd/mcp-logistics
	go build -o bin/mcp-aftersales ./cmd/mcp-aftersales

build-mcp:
	go build -o bin/mcp-logistics ./cmd/mcp-logistics
	go build -o bin/mcp-aftersales ./cmd/mcp-aftersales

mcp-logistics:
	go run ./cmd/mcp-logistics

mcp-aftersales:
	go run ./cmd/mcp-aftersales

# 单元测试,假模型 + sqlite 内存库,不花钱、不需要 Docker
test:
	go test ./... -race -count=1

vet:
	go vet ./...

# 真机工具调用冒烟(go/no-go,需要 .env)
smoke:
	go run ./cmd/smoketool

# 用标注样例给 Prompt / 工具选择打分(真调模型,需要密钥;没有密钥自动跳过)
eval:
	go run ./cmd/eval

# 三条验收,对着正在运行的服务(先 make run)
accept:
	bash scripts/accept_chat.sh

# ---- ch02 数据库 ----
COMPOSE := docker compose -f deploy/docker-compose.yml
MYSQL  := docker exec -i eihelp-mysql mysql --default-character-set=utf8mb4 -uroot -peihelp eihelp

db-up:
	$(COMPOSE) up -d --wait

# 建表 + 灌 faq 种子(幂等,可重复执行)
db-init:
	$(MYSQL) < sql/ch02-ddl.sql
	$(MYSQL) < sql/ch02-seed.sql

db-down:
	$(COMPOSE) down

db-logs:
	$(COMPOSE) logs --tail=50 mysql

# 对 Docker 里的 MySQL 跑同一套 repository 用例(先 make db-up)
test-mysql:
	MYSQL_TEST_DSN='root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local' go test -tags mysql -count=1 ./internal/store/

KB_COMPOSE := docker compose -f deploy/kb-compose.yml

kb-up: db-up
	$(KB_COMPOSE) up -d --wait

kb-schema:
	$(MYSQL) < sql/ch03-ddl.sql

kb-schema-ch04:
	$(MYSQL) < sql/ch04-ddl.sql

schema-ch05:
	$(MYSQL) < sql/ch05-ddl.sql

schema-ch06:
	$(MYSQL) < sql/ch06-ddl.sql

schema-ch07:
	$(MYSQL) < sql/ch07-ddl.sql
	$(MYSQL) < sql/ch07-layers.sql

schema-ch08:
	$(MYSQL) < sql/ch08-ddl.sql

schema-ch09:
	$(MYSQL) < sql/ch09-ddl.sql

kb-init: kb-schema kb-schema-ch04 schema-ch05 schema-ch06 schema-ch07 schema-ch08 schema-ch09
	go run ./cmd/kb schema

# ---- ch09 可观测与数据飞轮 ----
LANGFUSE_COMPOSE := docker compose -f deploy/langfuse-compose.yml

langfuse-up:
	$(LANGFUSE_COMPOSE) up -d

langfuse-down:
	$(LANGFUSE_COMPOSE) down

cost-report:
	go run ./cmd/kb cost-report $(if $(DAYS),-days $(DAYS),) $(ARGS)

calibrate-confidence:
	go run ./cmd/kb calibrate-confidence $(if $(LIMIT),-limit $(LIMIT),) $(ARGS)

flywheel:
	go run ./cmd/kb flywheel $(if $(LIMIT),-limit $(LIMIT),) $(ARGS)

eval-flywheel:
	go run ./cmd/kb eval-flywheel $(if $(TRIGGER),-triggered-by $(TRIGGER),) $(if $(LIMIT),-limit $(LIMIT),) $(ARGS)

ch09-accept:
	bash scripts/accept_ch09.sh

kb-import:
	go run ./cmd/kb import $(ARGS)

kb-rebuild:
	go run ./cmd/kb rebuild $(ARGS)

kb-resume:
	go run ./cmd/kb resume $(ARGS)

kb-mine:
	go run ./cmd/kb mine $(ARGS)

kb-review:
	go run ./cmd/kb review $(ARGS)

kb-accept:
	bash scripts/accept_kb.sh

ch04-accept:
	bash scripts/accept_ch04.sh

ch05-accept:
	bash scripts/accept_ch05.sh

ch06-accept:
	bash scripts/accept_ch06.sh

ch07-accept:
	bash scripts/accept_ch07.sh

ch08-accept:
	bash scripts/accept_ch08.sh

kb-embed-smoke:
	EIHELP_LIVE_EMBED=1 go test ./internal/kb -run '^TestEmbedderLive$$' -count=1 -v

kb-rerank-smoke:
	EIHELP_LIVE_RERANK=1 go test ./internal/kb -run '^TestRerankerLive$$' -count=1 -v

kb-milvus-smoke:
	EIHELP_LIVE_MILVUS=1 go test ./internal/kb -run '^TestMilvusLive$$' -count=1 -v

eval-rag:
	go run ./cmd/kb eval $(if $(SKIP_GEN),-skip-gen,) $(if $(LIMIT),-limit $(LIMIT),) $(ARGS)
