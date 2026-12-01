# auth サービスの開発用コマンド
IMAGE ?= naas-auth:dev
PLATFORMS ?= linux/amd64,linux/arm64

.PHONY: all build vet test test-integration docker docker-buildx clean

all: vet test

# no_otel：zitadel/oidc の内部の span を作らせない（Dockerfile と同じタグで組み、試す）
TAGS := no_otel

build:
	CGO_ENABLED=0 go build -tags $(TAGS) -trimpath -o bin/auth .

vet:
	go vet -tags $(TAGS) ./...
	go vet -tags "integration $(TAGS)" ./...

# 単体テスト（DB を使わない）
test:
	go test -tags $(TAGS) -count=1 ./...

# 実 MySQL 8.4 を Docker で立てて結合テストを行う。ARGS で go test に引数を渡せる（例 ARGS="-run Lockout -v"）
test-integration:
	./scripts/integration.sh $(ARGS)

docker:
	docker build -t $(IMAGE) .

# 両方のアーキテクチャで組めることを確かめる（イメージは読み込まない）
docker-buildx:
	docker buildx build --platform $(PLATFORMS) -t $(IMAGE) .

clean:
	rm -rf bin
