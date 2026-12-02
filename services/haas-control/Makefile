# haas-control の試験とビルド
#   make test              単体試験（go vet と go test ./...）
#   make test-integration  実物の Headscale 0.29.8 と Tailscale のクライアントをコンテナで立てて結合試験を回し、終わったら片付ける
#   make docker-build      イメージを組む（PLATFORMS で複数アーキテクチャを指定できる）

HS_IMAGE   ?= ghcr.io/juanfont/headscale:0.29.8@sha256:f549a444481d7ab0ad8b506a7ee43cadb00001a20fbaec34b56f8ccb136735e0
TS_IMAGE   ?= tailscale/tailscale:v1.104.7
PREFIX     ?= haas-control-test
NETWORK    ?= $(PREFIX)-net
HS_NAME    ?= $(PREFIX)-headscale
HS_PORT    ?= 18291
IMAGE      ?= naas-haas-control:dev
PLATFORMS  ?= linux/amd64,linux/arm64

.PHONY: test test-integration headscale-up headscale-wait headscale-down build docker-build docker-buildx

test:
	gofmt -l . | (! grep .)
	go vet ./...
	go vet -tags integration ./...
	go test ./...

# 失敗しても必ずコンテナと網を消す。運営用の API キーはコンテナの中で作り、シェルの変数で渡す（ファイルにも画面にも出さない）
test-integration:
	@status=0; \
	$(MAKE) --no-print-directory headscale-up && \
	$(MAKE) --no-print-directory headscale-wait && \
	key=$$(docker exec $(HS_NAME) headscale apikeys create --expiration 2h 2>/dev/null | tail -n 1) && \
	HAAS_CONTROL_TEST_HEADSCALE_URL=http://127.0.0.1:$(HS_PORT) HAAS_CONTROL_TEST_API_KEY="$$key" \
	HAAS_CONTROL_TEST_NETWORK=$(NETWORK) HAAS_CONTROL_TEST_LOGIN_SERVER=http://$(HS_NAME):8080 \
	HAAS_CONTROL_TEST_TS_IMAGE=$(TS_IMAGE) HAAS_CONTROL_TEST_PREFIX=$(PREFIX) HAAS_CONTROL_TEST_HEADSCALE_CONTAINER=$(HS_NAME) \
	go test -tags integration -count=1 -race -v $(TESTFLAGS) ./internal/integration/ || status=$$?; \
	$(MAKE) --no-print-directory headscale-down; \
	exit $$status

# データは tmpfs に置き、ボリュームを作らない
headscale-up:
	-@$(MAKE) --no-print-directory headscale-down >/dev/null 2>&1
	docker network create $(NETWORK) >/dev/null
	docker run -d --rm --name $(HS_NAME) --network $(NETWORK) \
		-p 127.0.0.1:$(HS_PORT):8080 \
		-v $(CURDIR)/internal/integration/testdata/headscale.yaml:/etc/headscale/config.yaml:ro \
		--tmpfs /var/lib/headscale:rw --tmpfs /var/run/headscale:rw \
		$(HS_IMAGE) serve >/dev/null

headscale-wait:
	@echo "Headscale の起動を待っています…"
	@for i in $$(seq 1 60); do \
		if curl -fsS -o /dev/null http://127.0.0.1:$(HS_PORT)/health 2>/dev/null; then \
			echo "Headscale が起動しました"; exit 0; \
		fi; sleep 1; \
	done; echo "Headscale が起動しません"; docker logs $(HS_NAME) 2>&1 | tail -20; exit 1

headscale-down:
	-@docker ps -aq --filter label=io.haas-control-test=1 | xargs docker rm -f >/dev/null 2>&1; true
	-@docker rm -f -v $(HS_NAME) >/dev/null 2>&1; true
	-@docker network rm $(NETWORK) >/dev/null 2>&1; true

build:
	CGO_ENABLED=0 go build -trimpath -o bin/haas-control ./cmd/haas-control

docker-build:
	docker build -t $(IMAGE) .

# 両アーキテクチャで組めることを確かめる（結果はビルドキャッシュに残すだけ）
docker-buildx:
	docker buildx build --platform $(PLATFORMS) -t $(IMAGE) .
