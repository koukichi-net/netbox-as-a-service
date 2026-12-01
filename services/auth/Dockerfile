# syntax=docker/dockerfile:1
# go.mod の toolchain と同じ版に固定する（GO-2026-6859 の修正を含む 1.27.4 以上）
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
# no_otel：zitadel/oidc の内部の span を作らせない（DB の遅延とエラーのイベントを、自前の受け口の span に付けるため）
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -tags no_otel -trimpath -ldflags="-s -w" -o /out/auth .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/auth /auth
USER nonroot:nonroot
# 8080 は公開側（画面と OIDC）、8081 は内部網向け（管理 API と /readyz。公開しない）
EXPOSE 8080 8081
HEALTHCHECK --interval=10s --timeout=3s --start-period=20s --retries=3 CMD ["/auth", "healthcheck"]
ENTRYPOINT ["/auth"]
