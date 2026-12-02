PROVISIONER_IMAGE ?= naas-haas-provisioner:dev
# テナントの Headscale のイメージ（タグと digest）。正本は internal/stack/headscale-image.txt（provisioner が埋め込む）
HEADSCALE_IMAGE   ?= $(shell cat internal/stack/headscale-image.txt)
PLATFORMS         ?= linux/amd64,linux/arm64
DOCKER            ?= docker

.PHONY: headscale-image image image-multiarch test test-integration integration-clean fmt vet

# provisioner は記録したイメージ ID で compose を書き、取得しない（pull_policy: never）ので先に取っておく
headscale-image:
	$(DOCKER) image pull --quiet $(HEADSCALE_IMAGE)

image:
	$(DOCKER) build -t $(PROVISIONER_IMAGE) .

# linux/amd64 と linux/arm64 の両方で組めることの確認
image-multiarch:
	$(DOCKER) buildx build --platform $(PLATFORMS) -t $(PROVISIONER_IMAGE) .

test:
	go vet ./...
	go vet -tags integration ./integration/...
	go test ./...

# 実機の Docker で provision → reconfigure → destroy を確かめる（数分かかる）。Tailscale のクライアントも試すなら
# tailscale/tailscale のイメージを先に取っておく（無ければその部分を飛ばす）。
# 試験は終わると（落ちても）自分で後始末するが、go test が -timeout で止まったときと、準備の途中で落ちたときは後始末が走らない。
# そのため、終わったあとに make の側でも integration-clean を流す（KEEP=1 のときは、試験と同じく残す）
INTEGRATION_TIMEOUT ?= 30m
test-integration: headscale-image image
	@status=0; \
	HEADSCALE_IMAGE=$(HEADSCALE_IMAGE) PROVISIONER_IMAGE=$(PROVISIONER_IMAGE) \
		go test -tags integration -count=1 -timeout $(INTEGRATION_TIMEOUT) -v ./integration/... || status=$$?; \
	if [ -z "$(KEEP)" ]; then $(MAKE) --no-print-directory integration-clean; fi; \
	exit $$status

# 結合試験が作ったものだけを消す。対象は integration/integration_test.go の cleanup と同じ：名前が haas-prov-test- で始まる
# コンテナ・ボリューム・網、compose プロジェクトが haas-t-htest- で始まるテナントと、NaaS のテナントの偽物（naas-t-htest-）。
# 開発環境のテナントには触れない
integration-clean:
	@c=$$(docker ps -aq --filter name=^haas-prov-test-); [ -z "$$c" ] || docker rm -f -v $$c >/dev/null; \
	for id in $$(docker ps -aq --filter label=com.docker.compose.project); do \
	  case "$$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' $$id 2>/dev/null)" in \
	    haas-t-htest-*|naas-t-htest-*) docker rm -f -v $$id >/dev/null ;; \
	  esac; \
	done; \
	v=$$(docker volume ls -q --filter name=^haas-t-htest- --filter name=^naas-t-htest- --filter name=^haas-prov-test-); \
	[ -z "$$v" ] || docker volume rm -f $$v >/dev/null; \
	n=$$(docker network ls -q --filter name=^haas-t-htest- --filter name=^naas-t-htest- --filter name=^haas-prov-test-); \
	[ -z "$$n" ] || docker network rm $$n >/dev/null; \
	true

fmt:
	gofmt -w cmd internal integration

vet:
	go vet ./...
	go vet -tags integration ./integration/...
