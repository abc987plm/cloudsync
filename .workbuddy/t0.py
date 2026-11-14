import re, sys, yaml

raw  = open("docs/openapi.yaml", encoding="utf-8").read()
doc  = yaml.safe_load(raw)
M    = {"get", "post", "put", "patch", "delete", "head", "options", "trace"}
P    = doc["paths"]
ops  = sum(1 for v in P.values() for m in v if m in M)
refs = set(re.findall(r'\$ref:\s*"([^"]+)"', raw))
bad  = []
for r in sorted(refs):
    cur, ok = doc, r.startswith("#/")
    for part in (r[2:].split("/") if ok else []):
        if isinstance(cur, dict) and part in cur:
            cur = cur[part]
        else:
            ok = False
            break
    if not ok:
        bad.append(r)
print("version      :", doc["info"]["version"])
print("paths        :", len(P))
print("operations   :", ops)
print("schemas      :", len(doc["components"]["schemas"]))
print("responses    :", len(doc["components"]["responses"]))
print("parameters   :", len(doc["components"].get("parameters", {})))
print("lines        :", raw.count("\n"))
print("refs         :", len(refs), "unresolved:", len(bad))
print("RESULT       :", "PASS" if not bad else "FAIL %s" % bad)
sys.exit(0 if not bad else 1)
