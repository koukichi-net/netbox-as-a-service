# syntax=docker/dockerfile:1
# 送信専用の Postfix + OpenDKIM。linux/amd64 と linux/arm64 の両方で組める。
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# 土台に入っているパッケージも、組むときに最新（trixie-security を含む）にする。
# 土台の digest が新しくなるのを待たずに、修正済みのパッケージ（libzstd1 など）を取り込むため
RUN echo "postfix postfix/main_mailer_type select No configuration" | debconf-set-selections \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --no-install-recommends \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      postfix opendkim opendkim-tools openssl ca-certificates tini busybox \
 && rm -rf /var/lib/apt/lists/*

COPY common.sh /usr/local/lib/mailserver/common.sh
COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint
COPY --chmod=0755 print-dns /usr/local/bin/print-dns
COPY --chmod=0755 healthcheck /usr/local/bin/healthcheck

# DKIM の鍵と Postfix のキューはボリュームに置く
VOLUME ["/var/lib/dkim", "/var/spool/postfix"]
EXPOSE 25
HEALTHCHECK --interval=15s --timeout=10s --start-period=20s --retries=3 CMD ["/usr/local/bin/healthcheck"]
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint"]
