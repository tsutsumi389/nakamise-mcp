.PHONY: generate check lint test secrets image

BUF := go run github.com/bufbuild/buf/cmd/buf@v1.76.0

# nakamise-contracts の版を上げたら実行し、できたファイルもコミットする。
# APIの形と、そこに書かれた日本語の説明を1つのファイルにまとめる。AIに見せる道具の説明は、ここから作る。
generate:
	$(BUF) build "$$(go list -m -f '{{.Dir}}' github.com/tsutsumi389/nakamise-contracts)" --as-file-descriptor-set -o internal/api/api.binpb

check: lint test

lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go vet ./...
	go mod tidy -diff

test:
	go test -race ./...

# 秘密情報が混ざっていないかを、履歴を含めて調べる。
secrets:
	go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --redact .

image:
	docker build -t mcp .
