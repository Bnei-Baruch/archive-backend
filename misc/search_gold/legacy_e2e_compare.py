"""Pool rankers (es, dense, oracle) and e2e runs on the queries every e2e run answered, one ideal: every graded
result of the query (pool + e2e grades). Run from misc/search_gold: python3 legacy_e2e_compare.py"""
import sys, os, json
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gold, rank, e2e
RUN = "data/runs/2026-12-23-legacy"
pool = gold.load_json(RUN + "/pool.json")["queries"]
labels = gold.load_labels(gold.DEFAULT_LABELS)
sh = e2e.shown(RUN)
common = set.intersection(*(set(v) for v in sh.values()))
ideal = {}
for (q, rt, uid), v in labels.items():
    ideal.setdefault(q, []).append(v["grade"])
def metr(qid, top):
    top = top[:10]
    first = next((i for i, g in enumerate(top) if g == 2), None)
    return {"ndcg": rank.ndcg(top, ideal[qid]), "p2": sum(g == 2 for g in top) / 10, "p1": sum(g >= 1 for g in top) / 10,
            "rr": 1 / (first + 1) if first is not None else 0, "s3": 1.0 if first is not None and first < 3 else 0}
res = {}
dense = gold.load_json(RUN + "/rank/dense.json")
for r in ("es", "dense", "oracle"):
    sc = rank.source_scores(pool, rank.ES) if r == "es" else dense if r == "dense" else \
        {e["query"]["id"]: {rank.key(c): labels[gold.label_key(e["query"]["id"], c)]["grade"] for c in e["candidates"]} for e in pool}
    rows = {}
    for e in pool:
        q = e["query"]["id"]
        if q not in common: continue
        g = {rank.key(c): labels[gold.label_key(q, c)]["grade"] for c in e["candidates"] if set(c["found_by"]) - {"human_2021"}}
        s = sc.get(q, {})
        ks = sorted((k for k in g if k in s or r != "es"), key=lambda k: (-(s[k]) if k in s else 1e9, k))
        rows[q] = metr(q, [g[k] for k in ks])
    res[r] = rows
for n in ("prod", "mcp-search", "mcp-gather"):
    res[n] = {q: metr(q, [(labels.get((q, rt, uid)) or {}).get("grade", 0) for rt, uid, _, _ in items])
              for q, items in sh[n].items() if q in common}
langs = {e["query"]["id"]: e["query"]["language"] for e in pool}
print("%-12s" % "" + "".join("%-12s" % r for r in res))
for grp in ("all", "he", "ru", "en"):
    ids = [q for q in common if grp == "all" or langs[q] == grp]
    for m in ("ndcg", "p2", "rr", "s3"):
        print("%-12s" % ("%s %s(%d)" % (grp, m, len(ids))) + "".join("%-12.2f" % (sum(res[r][q][m] for q in ids) / len(ids)) for r in res))
