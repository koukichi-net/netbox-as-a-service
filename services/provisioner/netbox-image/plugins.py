# NaaS: 有効にするプラグインを環境変数から決める。
#   NAAS_PLUGINS  有効にするプラグインの key（カンマ区切り）
# プラグインの設定（PLUGINS_CONFIG）の正本は、イメージに焼き込んだカタログ（plugins/catalog.yaml から作る許可リスト）。
# 許可リストにない key は無視する（provisioner は起動後に PLUGINS を読み、要求と食い違えばジョブを失敗にする）。
# 起動を止めないことを優先し、問題は stderr に警告として出す（stdout は manage.py の出力を汚さないよう使わない）。

import json
import sys
from os import environ

_ALLOWED_FILE = '/opt/netbox/naas/allowed-plugins.json'


def _warn(msg):
    print(f'NaaS: {msg}', file=sys.stderr)


def _load_allowed():
    try:
        with open(_ALLOWED_FILE, encoding='utf-8') as f:
            return json.load(f).get('plugins', {})
    except (OSError, ValueError) as e:
        _warn(f'cannot read {_ALLOWED_FILE}: {e}')
        return {}


_allowed = _load_allowed()
_requested = {p.strip() for p in environ.get('NAAS_PLUGINS', '').split(',') if p.strip()}

for _name in sorted(_requested - set(_allowed)):
    _warn(f'plugin {_name!r} is not in this image, ignored')

# 並び順は許可リスト（カタログ）の順にそろえる
PLUGINS = [k for k in _allowed if k in _requested]

PLUGINS_CONFIG = {k: dict(_allowed[k]) for k in PLUGINS if _allowed.get(k)}

_warn(f'plugins: {", ".join(PLUGINS) or "(none)"}')
