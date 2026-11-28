# mailserver のビルドとテスト
IMAGE ?= naas-mailserver:dev

.PHONY: image image-multiarch test test-keep clean

image:
	docker build -t $(IMAGE) .

# amd64 と arm64 の両方で組めることを確かめる（イメージは残さない）
image-multiarch:
	docker buildx build --platform linux/amd64,linux/arm64 -t $(IMAGE) .

# notifier → mailserver → Mailpit の結合テスト（DKIM の検証、中継の拒否、バウンスの受け取りを含む）
test:
	./test/run.sh

test-keep:
	KEEP=1 ./test/run.sh

# テストで作ったコンテナ・ボリューム・イメージを消す
clean:
	docker compose -f test/compose.yaml --profile tools down -v --remove-orphans
	-docker rmi naas-mail-test-mailserver:dev naas-mail-test-notifier:dev naas-mail-test-tester:dev
	rm -rf test/out
