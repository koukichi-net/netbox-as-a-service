NETBOX_REPO       ?= naas-netbox
NETBOX_IMAGE      ?= $(NETBOX_REPO):current
NETBOX_BASE       ?= docker.io/netboxcommunity/netbox:latest
PROVISIONER_IMAGE ?= naas-provisioner:dev
PLATFORMS         ?= linux/amd64,linux/arm64
DOCKER            ?= docker

.PHONY: netbox-image verify-catalog image image-multiarch test test-integration integration-clean fmt vet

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

# 実機の Docker で provision → reconfigure → destroy を確かめる（数分〜十数分かかる）。
# 試験は終わると（落ちても）自分で後始末するが、go test が -timeout で止まったときと、準備の途中で落ちたときは後始末が走らない。
# そのため、終わったあとに make の側でも integration-clean を流す（KEEP=1 のときは、試験と同じく残す）
INTEGRATION_TIMEOUT ?= 90m
test-integration: netbox-image image
	@status=0; \
	NETBOX_IMAGE=$(NETBOX_IMAGE) PROVISIONER_IMAGE=$(PROVISIONER_IMAGE) \
		go test -tags integration -count=1 -timeout $(INTEGRATION_TIMEOUT) -v ./integration/... || status=$$?; \
	if [ -z "$(KEEP)" ]; then $(MAKE) --no-print-directory integration-clean; fi; \
	exit $$status

# 結合試験が作ったものだけを消す。対象は integration/integration_test.go の cleanup と同じ：名前が naas-prov-test- で始まる
# コンテナ・ボリューム・網と、compose プロジェクトが naas-t-ptest- で始まるテナント。開発環境のテナントには触れない
integration-clean:
	@c=$$(docker ps -aq --filter name=^naas-prov-test-); [ -z "$$c" ] || docker rm -f -v $$c >/dev/null; \
	for id in $$(docker ps -aq --filter label=com.docker.compose.project); do \
	  case "$$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' $$id 2>/dev/null)" in \
	    naas-t-ptest-*) docker rm -f -v $$id >/dev/null ;; \
	  esac; \
	done; \
	v=$$(docker volume ls -q --filter name=^naas-t-ptest- --filter name=^naas-prov-test-); [ -z "$$v" ] || docker volume rm -f $$v >/dev/null; \
	n=$$(docker network ls -q --filter name=^naas-t-ptest- --filter name=^naas-prov-test-); [ -z "$$n" ] || docker network rm $$n >/dev/null; \
	true

fmt:
	gofmt -w cmd internal integration

vet:
	go vet ./...
	go vet -tags integration ./integration/...
