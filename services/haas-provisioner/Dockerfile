# syntax=docker/dockerfile:1
# 土台はタグに加えて multi-arch の digest で固定する（services/provisioner と同じ値。上げるときは両方を直す）。Go は 1.27.4 以降
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/haas-provisioner ./cmd/haas-provisioner

# docker CLI と compose プラグインは公式の docker:cli イメージから取り出す（buildx などは要らない）
FROM docker:29-cli@sha256:4e60c31615e83523afbb59773b25d055c0da9edcd5f80a4c6a6eebad49de1a25 AS dockercli

# 実行用は alpine。/var/run/docker.sock を使うので root のまま動かす（docs/design.md 3 章の「非 root」の例外）。
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache ca-certificates tzdata
COPY --from=dockercli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=dockercli /usr/local/libexec/docker/cli-plugins/docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=build /out/haas-provisioner /usr/local/bin/haas-provisioner
ENV STATE_DIR=/var/lib/haas/tenants
VOLUME ["/var/lib/haas/tenants"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/haas-provisioner"]
