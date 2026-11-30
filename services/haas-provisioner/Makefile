PROVISIONER_IMAGE ?= naas-haas-provisioner:dev
# テナントの Headscale のイメージ（タグと digest）。正本は internal/stack/headscale-image.txt（provisioner が埋め込む）
HEADSCALE_IMAGE   ?= $(shell cat internal/stack/headscale-image.txt)
PLATFORMS         ?= linux/amd64,linux/arm64
DOCKER            ?= docker

.PHONY: headscale-image image image-multiarch test test-integration fmt vet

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
# tailscale/tailscale のイメージを先に取っておく（無ければその部分を飛ばす）
test-integration: headscale-image image
	HEADSCALE_IMAGE=$(HEADSCALE_IMAGE) PROVISIONER_IMAGE=$(PROVISIONER_IMAGE) \
		go test -tags integration -count=1 -timeout 30m -v ./integration/...

fmt:
	gofmt -w cmd internal integration

vet:
	go vet ./...
	go vet -tags integration ./integration/...
