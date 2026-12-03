.PHONY: run build test vet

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
