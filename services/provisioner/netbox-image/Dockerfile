# syntax=docker/dockerfile:1
# NaaS 用の NetBox イメージ。plugins/catalog.yaml の全パッケージを入れ、
# 有効にするものは実行時に NAAS_PLUGINS で選ぶ（/etc/netbox/config/plugins.py）。
#
# 組むのは build.sh（make netbox-image）。土台を digest で固定し、版とカタログのハッシュをラベルとタグに付ける。
# カタログは名前付きのビルドコンテキスト "catalog" から読む。
ARG NETBOX_BASE=docker.io/netboxcommunity/netbox:latest
FROM ${NETBOX_BASE}

COPY --chmod=0644 --from=catalog catalog.yaml /opt/netbox/naas/catalog.yaml
COPY --chmod=0644 catalog_to_requirements.py /opt/netbox/naas/catalog_to_requirements.py

# NetBox 本体が固定している依存関係を制約にして、プラグインが本体の依存を入れ替えないようにする
# （COPY --chmod は暗黙に作るディレクトリにも同じ権限を付けるので、ディレクトリは 0755 に直す）
RUN chmod 0755 /opt/netbox/naas \
    && /opt/netbox/venv/bin/python /opt/netbox/naas/catalog_to_requirements.py \
      /opt/netbox/naas/catalog.yaml \
      /opt/netbox/naas/plugin_requirements.txt \
      /opt/netbox/naas/allowed-plugins.json \
    && cat /opt/netbox/requirements.txt /opt/netbox/requirements-container.txt \
      | grep -v -e '^--' -e '^#' -e '^$' > /opt/netbox/naas/constraints.txt \
    && if [ -s /opt/netbox/naas/plugin_requirements.txt ]; then \
         /usr/local/bin/uv pip install \
           -c /opt/netbox/naas/constraints.txt \
           -r /opt/netbox/naas/plugin_requirements.txt; \
       fi

COPY --chmod=0644 plugins.py /etc/netbox/config/plugins.py
# Cookie の Secure を環境変数で切り替える（netbox-docker の configuration.py は読まない）
COPY --chmod=0644 naas_security.py /etc/netbox/config/naas_security.py

# プラグインの静的ファイルを集める。INSTALLED_APPS に入っているものだけが集まるので、全プラグインを有効にして実行する
RUN NAAS_PLUGINS="$(/opt/netbox/venv/bin/python -c 'import json; print(",".join(json.load(open("/opt/netbox/naas/allowed-plugins.json"))["plugins"]))')" \
    DEBUG="true" SECRET_KEY="dummyKeyWithMinimumLength-------------------------" \
    /opt/netbox/venv/bin/python /opt/netbox/netbox/manage.py collectstatic --no-input

LABEL org.opencontainers.image.title="NaaS NetBox" \
      org.opencontainers.image.description="NetBox with the NaaS plugin catalog preinstalled"
