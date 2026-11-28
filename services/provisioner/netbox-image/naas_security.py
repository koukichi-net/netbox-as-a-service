# NaaS: netbox-docker の configuration.py が環境変数から読まない、セキュリティの設定を補う。
#   SESSION_COOKIE_SECURE  sessionid の Cookie に Secure を付ける（true / false。既定 false）
#   CSRF_COOKIE_SECURE     csrftoken の Cookie に Secure を付ける（true / false。既定 false）
# provisioner は公開 URL が https のときだけ true を渡す（開発の http では付けない。付けるとログインできなくなる）。
# NetBox の settings.py は getattr(configuration, 'SESSION_COOKIE_SECURE', False) で読むので、ここで定義すれば効く。

from os import environ


def _bool(name):
    return environ.get(name, 'false').strip().lower() in ('true', '1', 'yes', 'on')


SESSION_COOKIE_SECURE = _bool('SESSION_COOKIE_SECURE')
CSRF_COOKIE_SECURE = _bool('CSRF_COOKIE_SECURE')
