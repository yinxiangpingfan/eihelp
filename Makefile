.PHONY: run build test vet eval accept smoke db-up db-init db-down db-logs test-mysql

# 启动服务(读 .env;需要 MySQL 已起并建表:make db-up && make db-init)
run:
	go run ./cmd/eihelp

# 编译到 bin/
build:
	go build -o bin/eihelp ./cmd/eihelp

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
