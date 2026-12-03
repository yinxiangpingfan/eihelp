.PHONY: run build test vet eval accept

# 启动服务(读 .env)
run:
	go run ./cmd/eihelp

# 编译到 bin/
build:
	go build -o bin/eihelp ./cmd/eihelp

# 单元测试,全部用假模型,不花钱
test:
	go test ./... -race -count=1

vet:
	go vet ./...

# 用标注样例给 Prompt 产出打分(真调模型,需要 .env 里有密钥;没有密钥会自动跳过)
eval:
	go run ./cmd/eval

# 三条验收,对着正在运行的服务(先 make run)
accept:
	bash scripts/accept_chat.sh
