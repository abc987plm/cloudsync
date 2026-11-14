"""openapi 校验与统计（临时工具，不入仓库）。

用法: python .workbuddy/api-check.py docs/openapi.yaml
输出: version / path 数 / operation 数 / schema 数 / 行数 / $ref 可解析性 / 端点清单 diff
"""
import sys
import re
import yaml

M = {"get", "post", "put", "patch", "delete", "head", "options", "trace"}


def main(path):
    raw = open(path, encoding="utf-8").read()
    doc = yaml.safe_load(raw)
    paths = doc["paths"]
    ops = sum(1 for v in paths.values() for m in v if m in M)
    refs = set(re.findall(r'\$ref:\s*"([^"]+)"', raw))
    bad = []
    for r in sorted(refs):
        cur, ok = doc, True
        if not r.startswith("#/"):
            bad.append((r, "external"))
            continue
        for part in r[2:].split("/"):
            if isinstance(cur, dict) and part in cur:
                cur = cur[part]
            else:
                ok = False
                break
        if not ok:
            bad.append((r, "unresolved"))
    print("version      :", doc["info"]["version"])
    print("paths        :", len(paths))
    print("operations   :", ops)
    print("schemas      :", len(doc["components"]["schemas"]))
    print("responses    :", len(doc["components"]["responses"]))
    print("parameters   :", len(doc["components"].get("parameters", {})))
    print("lines        :", raw.count("\n") + (0 if raw.endswith("\n") else 1))
    print("refs         :", len(refs), "unresolved:", len(bad))
    for b in bad:
        print("  BAD", b)
    if "--list" in sys.argv:
        for p, v in paths.items():
            ms = ",".join(m.upper() for m in v if m in M)
            print(f"  {p}  [{ms}]")


if __name__ == "__main__":
    main(sys.argv[1])
