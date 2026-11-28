#!/usr/bin/env python3
"""plugins/catalog.yaml から pip の requirements と、イメージに焼き込む許可リストを作る。

使い方: catalog_to_requirements.py <catalog.yaml> <requirements.txt の出力先> <許可リスト JSON の出力先>
"""

import json
import re
import sys

import yaml

KEY_RE = re.compile(r'^[a-z_][a-z0-9_]*$')
# バージョンを固定した書き方（name==1.2.3）だけを受け付ける
PACKAGE_RE = re.compile(r'^[A-Za-z0-9][A-Za-z0-9._-]*(\[[A-Za-z0-9,._-]+\])?==[A-Za-z0-9.+!_-]+$')


def load(path):
    with open(path, encoding='utf-8') as f:
        doc = yaml.safe_load(f) or {}
    plugins = doc.get('plugins') or []
    if not isinstance(plugins, list):
        raise SystemExit('catalog: plugins は配列でなければなりません')

    seen = set()
    out = []
    for i, p in enumerate(plugins):
        if not isinstance(p, dict):
            raise SystemExit(f'catalog: plugins[{i}] が辞書ではありません')
        key = p.get('key', '')
        package = p.get('package', '')
        config = p.get('config') or {}
        if not KEY_RE.match(key):
            raise SystemExit(f'catalog: plugins[{i}].key が不正です: {key!r}')
        if key in seen:
            raise SystemExit(f'catalog: key が重複しています: {key}')
        if not PACKAGE_RE.match(package):
            raise SystemExit(f'catalog: {key} の package はバージョンを == で固定してください: {package!r}')
        if not isinstance(config, dict):
            raise SystemExit(f'catalog: {key} の config は辞書でなければなりません')
        seen.add(key)
        out.append({'key': key, 'package': package, 'config': config})
    return out


def main(argv):
    if len(argv) != 4:
        raise SystemExit(__doc__)
    plugins = load(argv[1])
    with open(argv[2], 'w', encoding='utf-8') as f:
        for p in plugins:
            f.write(p['package'] + '\n')
    allowed = {'plugins': {p['key']: p['config'] for p in plugins}}
    with open(argv[3], 'w', encoding='utf-8') as f:
        json.dump(allowed, f, ensure_ascii=False, indent=2)
        f.write('\n')
    print(f'catalog: {len(plugins)} plugins')


if __name__ == '__main__':
    main(sys.argv)
