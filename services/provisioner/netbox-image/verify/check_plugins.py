# NetBox の画面をテストクライアントで叩く（verify.sh が manage.py shell に流し込む）
import re
from collections import Counter

from django.conf import settings
from django.test import Client
from django.urls import URLPattern, URLResolver, get_resolver

from dcim.models import Device, DeviceRole, DeviceType, Interface, Manufacturer, Rack, Site
from users.models import User

settings.ALLOWED_HOSTS = ['*']
c = Client()
u, _ = User.objects.get_or_create(username='checker', defaults={'is_superuser': True})
u.is_superuser = True
u.save()
c.force_login(u)

bad = []
ok = Counter()


def get(path, tag):
    try:
        r = c.get(path, follow=True)
        code = r.status_code
    except Exception as e:  # noqa
        code = f'EXC {type(e).__name__}: {e}'
    if code == 200:
        ok[tag] += 1
    else:
        bad.append((code, path))
    return code


def walk(patterns, prefix='', ns=''):
    for p in patterns:
        if isinstance(p, URLResolver):
            yield from walk(p.url_patterns, prefix + str(p.pattern), ns)
        elif isinstance(p, URLPattern):
            yield prefix + str(p.pattern), p.name or ''


# 1. プラグインの一覧画面（引数のない *_list）とトップ
for route, name in walk(get_resolver().url_patterns):
    if not route.startswith('plugins/') or '<' in route or '(?P' in route or route.startswith('plugins/api') or '/api/' in route:
        continue
    # floorplan の floorplans/racks/ と floorplans/devices/ は floorplan_id を要求する部分描画用の画面なので除く
    if (name.endswith('_list') or name in ('home', 'index')) and not re.search(r'floorplans/(racks|devices)/$', route):
        plugin = route.split('/')[1]
        get('/' + route, plugin)

# 2. 本体の詳細画面（プラグインがパネルやタブを差し込む）と、そこからのタブのリンク
site, _ = Site.objects.get_or_create(name='chk-site', slug='chk-site')
mf, _ = Manufacturer.objects.get_or_create(name='chk-mf', slug='chk-mf')
dt, _ = DeviceType.objects.get_or_create(manufacturer=mf, model='chk-dt', slug='chk-dt')
role, _ = DeviceRole.objects.get_or_create(name='chk-role', slug='chk-role')
rack, _ = Rack.objects.get_or_create(name='chk-rack', site=site)
dev, _ = Device.objects.get_or_create(name='chk-dev', device_type=dt, role=role, site=site, defaults={'rack': rack})
iface, _ = Interface.objects.get_or_create(device=dev, name='eth0', defaults={'type': '1000base-t'})
tabs = []
for obj in (site, rack, dev, dt, iface):
    base = obj.get_absolute_url()
    if get(base, 'core-detail') != 200:
        continue
    html = c.get(base).content.decode()
    for href in sorted(set(re.findall(r'href="(' + re.escape(base) + r'[a-z0-9_-]+/)"', html))):
        get(href, 'core-tab')
        tabs.append(href)

# 2b. 機器の ID を受け取るプラグインの画面
for route, name in walk(get_resolver().url_patterns):
    if route.startswith('plugins/') and '/api/' not in route and route.count('<') == 1 and '<int:device_id>' in route:
        get('/' + route.replace('<int:device_id>', str(dev.pk)), route.split('/')[1])

# 3. 本体の主な画面と API
for path in ['/', '/dcim/devices/', '/dcim/sites/', '/api/', '/api/status/', '/api/plugins/']:
    get(path, 'core')
r = c.post('/graphql/', data='{"query":"{ site_list { id name } }"}', content_type='application/json')
if r.status_code == 200 and b'chk-site' in r.content:
    ok['graphql'] += 1
else:
    bad.append((r.status_code, '/graphql/ ' + r.content[:200].decode(errors='replace')))
print('TABS', ' '.join(t.split('/')[-2] for t in tabs))

for code, path in bad:
    print('BAD', code, path)
print('OK', dict(ok))
print(f'BADCOUNT {len(bad)} PLUGINS {settings.PLUGINS}')
