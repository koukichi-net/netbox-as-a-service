# 組むマシンのアーキテクチャで Go を動かし、TARGETOS/TARGETARCH 向けにクロスコンパイルする
# Go 1.27.4（GO-2026-6859 の修正）以降。タグに加えて multi-arch の digest で固定する
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/haas-control ./cmd/haas-control

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/haas-control /usr/local/bin/haas-control
USER nonroot:nonroot
# compose の mem_limit（128m）に近づいたら GC を早めに回す（応答を読む領域は Headscale を同時に呼ぶ数に比例する）
ENV GOMEMLIMIT=96MiB
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=5s --start-period=10s --retries=3 CMD ["/usr/local/bin/haas-control", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/haas-control"]
