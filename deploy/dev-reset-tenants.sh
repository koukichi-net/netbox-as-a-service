#!/bin/sh
# 開発環境（naas-dev）のテナントを消す。make dev-reset が使う。NaaS のテナント（NetBox）と HaaS のテナント（Headscale）の両方。
# 開発のテナントの見分け方と消し方は deploy/dev-tenants.sh にまとめてある（make dev-down の停止と make dev-up の起動し直しも
# 同じ見分け方を使う）。同じホストで別の試験（provisioner の結合試験など）が作ったテナントには触れない。
set -eu
exec sh "$(dirname "$0")/dev-tenants.sh" reset
