# haas-tenant サービスの試験とビルド
#   make test              単体試験（go vet と go test ./...）
#   make test-integration  mysql:8.4 をコンテナで立てて結合試験を回し、終わったら片付ける
#   make docker-build      イメージを組む（PLATFORMS で複数アーキテクチャを指定できる）

MYSQL_IMAGE     ?= mysql:8.4
MYSQL_CONTAINER ?= haas-tenant-test-mysql
MYSQL_PORT      ?= 18221
MYSQL_PASSWORD  ?= haas-tenant-test-pw
IMAGE           ?= haas-tenant:dev
PLATFORMS       ?= linux/amd64,linux/arm64

TEST_DSN = root:$(MYSQL_PASSWORD)@tcp(127.0.0.1:$(MYSQL_PORT))/

.PHONY: test test-integration mysql-up mysql-wait mysql-down build docker-build docker-buildx

test:
	go vet ./...
	go vet -tags integration ./...
	go test ./...

# 失敗しても（MySQL の起動に失敗したときも）必ずコンテナを消す
test-integration:
	@status=0; \
	$(MAKE) --no-print-directory mysql-up && \
	$(MAKE) --no-print-directory mysql-wait && \
	HAAS_TENANT_TEST_DSN='$(TEST_DSN)' go test -tags integration -count=1 -race $(TESTFLAGS) ./internal/integration/ ./internal/db/ || status=$$?; \
	$(MAKE) --no-print-directory mysql-down; \
	exit $$status

# データは tmpfs に置き、ボリュームを作らない（--rm で匿名ボリュームも残さない）
mysql-up:
	-@docker rm -f $(MYSQL_CONTAINER) >/dev/null 2>&1
	docker run -d --rm --name $(MYSQL_CONTAINER) \
		-e MYSQL_ROOT_PASSWORD=$(MYSQL_PASSWORD) \
		-p 127.0.0.1:$(MYSQL_PORT):3306 \
		--tmpfs /var/lib/mysql:rw \
		$(MYSQL_IMAGE) >/dev/null

mysql-wait:
	@echo "MySQL の起動を待っています…"
	@for i in $$(seq 1 90); do \
		if docker exec $(MYSQL_CONTAINER) mysql -uroot -p$(MYSQL_PASSWORD) -h127.0.0.1 -e 'SELECT 1' >/dev/null 2>&1; then \
			echo "MySQL が起動しました"; exit 0; \
		fi; sleep 1; \
	done; echo "MySQL が起動しません"; docker logs $(MYSQL_CONTAINER) | tail -20; exit 1

mysql-down:
	-@docker rm -f -v $(MYSQL_CONTAINER) >/dev/null 2>&1; true

build:
	CGO_ENABLED=0 go build -trimpath -o bin/haas-tenant ./cmd/haas-tenant

docker-build:
	docker build -t $(IMAGE) .

# 両アーキテクチャで組めることを確かめる（結果はビルドキャッシュに残すだけ）
docker-buildx:
	docker buildx build --platform $(PLATFORMS) -t $(IMAGE) .
