#!/usr/bin/env python3
# 用途：断言 SDD §12.2 端点清单与 docs/openapi.yaml 的 operations 集合 diff=0
# 依赖：pyyaml（`python -m pip install pyyaml`）。退出码 0 = 一致，1 = 有差异。
import re, sys, yaml

spec = yaml.safe_load(open('docs/openapi.yaml', encoding='utf-8'))
api = {(m.upper(), p) for p, ops in spec['paths'].items()
       for m in ops if m in ('get', 'post', 'patch', 'delete', 'put')}

doc = open('docs/开发规格文档.md', encoding='utf-8').read()
sec = doc.split('### 12.2 端点清单')[1].split('### 12.3')[0]
sdd = {(m, p) for m, p in
       re.findall(r'^\|\s*\d+\s*\|\s*(GET|POST|PATCH|DELETE|PUT)\s*\|\s*`([^`]+)`', sec, re.M)}

print(f'openapi: paths={len(spec["paths"])} operations={len(api)}')
print(f'sdd§12.2: operations={len(sdd)}')
missing = sorted(api - sdd)   # 契约有、文档漏
extra   = sorted(sdd - api)   # 文档有、契约无
print('missing(契约有文档无):', missing or 'none')
print('extra  (文档有契约无):', extra or 'none')
ok = (not missing) and (not extra) and len(api) == 88 and len(spec['paths']) == 77
print('RESULT:', 'PASS diff=0' if ok else 'FAIL')
sys.exit(0 if ok else 1)
