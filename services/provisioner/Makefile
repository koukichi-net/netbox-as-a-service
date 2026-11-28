NETBOX_REPO       ?= naas-netbox
NETBOX_IMAGE      ?= $(NETBOX_REPO):current
NETBOX_BASE       ?= docker.io/netboxcommunity/netbox:latest
PROVISIONER_IMAGE ?= naas-provisioner:dev
PLATFORMS         ?= linux/amd64,linux/arm64
DOCKER            ?= docker

.PHONY: netbox-image verify-catalog image image-multiarch test test-integration fmt vet

# プラグインを全部入れた NetBox イメージ。変わらないタグ（$(NETBOX_REPO):<版>-<カタログのハッシュ>）と
# $(NETBOX_REPO):current の両方を付ける。既存のテナントは記録したイメージのまま動く（docs/design.md 6 章）
netbox-image:
	DOCKER=$(DOCKER) netbox-image/build.sh $(NETBOX_BASE) $(NETBOX_REPO) $(CURDIR)/../../plugins

# カタログのプラグインを 0 個・1 つずつ・全部同時で起動して画面を確かめる（十数分かかる）
verify-catalog: netbox-image
	NETBOX_IMAGE=$(NETBOX_IMAGE) netbox-image/verify/verify.sh

image:
	$(DOCKER) build -t $(PROVISIONER_IMAGE) .

# linux/amd64 と linux/arm64 の両方で組めることの確認
image-multiarch:
	$(DOCKER) buildx build --platform $(PLATFORMS) -t $(PROVISIONER_IMAGE) .

test:
	go vet ./...
	go vet -tags integration ./integration/...
	go test ./...

# 実機の Docker で provision → reconfigure → destroy を確かめる（数分〜十数分かかる）
test-integration: netbox-image image
	NETBOX_IMAGE=$(NETBOX_IMAGE) PROVISIONER_IMAGE=$(PROVISIONER_IMAGE) \
		go test -tags integration -count=1 -timeout 90m -v ./integration/...

fmt:
	gofmt -w cmd internal integration

vet:
	go vet ./...
	go vet -tags integration ./integration/...
