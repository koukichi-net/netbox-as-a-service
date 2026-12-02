# notifier のテストとビルド
COMPOSE := docker compose -f integration/compose.yaml
IMAGE   ?= naas-notifier:dev

.PHONY: test test-integration integration-up integration-down image image-multiarch vet

test: vet
	go test -count=1 ./...

vet:
	go vet ./...
	go vet -tags integration ./integration/

# 実 MySQL 8.4 と Mailpit を立てて結合テストを流し、最後に片付ける（起動に失敗したときも。消すボリュームはこの試験の
# compose プロジェクト naas-mail-test-notifier のものだけ）
test-integration:
	@status=0; \
	$(COMPOSE) up -d --wait && go test -count=1 -tags integration -v ./integration/ || status=$$?; \
	$(COMPOSE) down -v --remove-orphans; exit $$status

integration-up:
	$(COMPOSE) up -d --wait

integration-down:
	$(COMPOSE) down -v --remove-orphans

image:
	docker build -t $(IMAGE) .

# amd64 と arm64 の両方で組めることを確かめる（イメージは残さない）
image-multiarch:
	docker buildx build --platform linux/amd64,linux/arm64 -t $(IMAGE) .
