#!/usr/bin/env python3
"""End-to-end rapid reasoning search over the gold queries, against any backend (local branch, local master, prod).

    python3 misc/search_gold/e2e.py run   <run_dir> --name branch --base http://localhost:8080 --ids che01,che02 [--deb]
    python3 misc/search_gold/e2e.py todo  <run_dir>            # shown results without a grade -> e2e/todo.jsonl
    python3 misc/search_gold/e2e.py score <run_dir>            # nDCG@10 etc. of every e2e/<name>/ over the graded results

Each search: POST /search/reasoning/start {q, ui_language, is_rapid:true}, poll /status until done, GET /result.
Saved to <run_dir>/e2e/<name>/<qid>.json with wall time. Only the visible `results` are scored (what users see).
--deb asks for debug (usage/cost); use it only on a local server.
"""
import argparse
import json
import math
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gold  # noqa: E402

UA = "archive-search-eval/1.0"


def call(method, url, body=None, timeout=60):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method,
                                 headers={"Content-Type": "application/json", "User-Agent": UA})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except ValueError:
            return e.code, {"raw": raw.decode("utf-8", "replace")[:500]}


def run_one(base, q, deb, max_wait):
    t0 = time.time()
    body = {"q": q["query"], "ui_language": q["language"], "is_rapid": True}
    if deb:
        body["deb"] = True
    code, start = call("POST", base + "/search/reasoning/start", body)
    if code >= 300 or not (start or {}).get("session_id"):
        return {"error": "start %s: %s" % (code, start), "seconds": round(time.time() - t0, 1)}
    sid = start["session_id"]
    status = {}
    while time.time() - t0 < max_wait:
        time.sleep(2)
        code, status = call("GET", base + "/search/reasoning/status?" + urllib.parse.urlencode({"session_id": sid}))
        if code >= 300 or (status or {}).get("done"):
            break
    code, result = call("GET", base + "/search/reasoning/result?" + urllib.parse.urlencode({"session_id": sid}))
    out = {"session_id": sid, "seconds": round(time.time() - t0, 1), "state": (status or {}).get("state"),
           "result_status": code, "result": result}
    if code >= 300:
        out["error"] = "result %s" % code
    return out


QUERIES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "data", "queries.json")
QUERIES_PATH = None  # --queries, e.g. data/queries_legacy.json


def load_queries():
    d = json.load(open(QUERIES_PATH or QUERIES, encoding="utf-8"))
    return d["queries"] if isinstance(d, dict) else d


def cmd_run(a):
    queries = {q["id"]: q for q in load_queries()}
    ids = [i for i in a.ids.split(",") if i] if a.ids else list(queries)
    out_dir = os.path.join(a.run, "e2e", a.name)
    os.makedirs(out_dir, exist_ok=True)
    base = a.base.rstrip("/")
    for qid in ids:
        path = os.path.join(out_dir, qid + ".json")
        if os.path.exists(path) and not a.force:
            continue
        r = run_one(base, queries[qid], a.deb, a.max_wait)
        r.update({"query": queries[qid], "base": "local" if "localhost" in base else base, "at": time.strftime("%Y-%m-%dT%H:%M:%S")})
        json.dump(r, open(path, "w"), ensure_ascii=False, indent=1)
        res = (r.get("result") or {}).get("results") or []
        cost = ((r.get("result") or {}).get("debug") or {}).get("estimated_cost_usd")
        print("%s: %s %ss, %d results%s" % (qid, r.get("error") or r.get("state"), r["seconds"], len(res),
                                            ", $%.4f" % cost if cost else ""))


def shown(run):
    """{name: {qid: [(result_type, uid, title)]}} from every e2e/<name>/."""
    base = os.path.join(run, "e2e")
    out = {}
    for name in sorted(os.listdir(base)) if os.path.isdir(base) else []:
        d = os.path.join(base, name)
        if not os.path.isdir(d):
            continue
        for f in sorted(os.listdir(d)):
            r = json.load(open(os.path.join(d, f)))
            items = ((r.get("result") or {}).get("results") or [])
            out.setdefault(name, {})[f[:-5]] = [(x.get("result_type") or "units", x["mdb_uid"], x.get("title") or "", x) for x in items]
    return out


def grade_of(labels, qid, rt, uid):
    g = labels.get((qid, rt, uid))
    if isinstance(g, dict):
        return g.get("grade")
    return g


def cmd_todo(a):
    labels = gold.load_labels(gold.DEFAULT_LABELS)
    queries = {q["id"]: q for q in load_queries()}
    seen = set()
    rows = []
    for name, per in shown(a.run).items():
        for qid, items in per.items():
            for rt, uid, title, x in items[:a.depth]:
                if (qid, rt, uid) in seen or grade_of(labels, qid, rt, uid) is not None:
                    continue
                seen.add((qid, rt, uid))
                rows.append({"query_id": qid, "query": queries[qid]["query"], "result_type": rt, "uid": uid,
                             "title": title, "content_type": x.get("content_type"), "date": x.get("date"),
                             "description": (x.get("description") or "")[:500],
                             "highlights": " … ".join(h.get("text", "") for h in x.get("highlights") or [])[:1500],
                             "shown_by": name})
    add_passages(rows)
    path = os.path.join(a.run, "e2e", "todo.jsonl")
    with open(path, "w") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    print("%d ungraded shown results -> %s" % (len(rows), path))


def add_passages(rows, collection="archive_chunks_v2"):
    """Best Qdrant passage of each unit for its query (what pool candidates were graded on), when the unit is indexed."""
    if not rows:
        return
    emb_url, qd_url, emb_key, qd_key, model = gold.vector_config()
    qtexts = sorted({r["query"] for r in rows})
    vecs = gold.http(emb_url + "/embeddings", {"model": model, "input": qtexts},
                     {"Authorization": "Bearer " + emb_key}, timeout=120)["data"]
    qv = {t: v["embedding"] for t, v in zip(qtexts, vecs)}
    for r in rows:
        body = {"query": qv[r["query"]], "limit": 1, "with_payload": ["text"],
                "filter": {"must": [{"key": "unit_uid", "match": {"value": r["uid"]}}]}}
        pts = gold.http(qd_url + "/collections/%s/points/query" % collection, body, {"api-key": qd_key})["result"]["points"]
        if pts:
            r["passage"] = gold.clean((pts[0].get("payload") or {}).get("text"))[:1500]


def cmd_score(a):
    labels = gold.load_labels(gold.DEFAULT_LABELS)
    per_name = shown(a.run)
    if a.names:
        per_name = {k: v for k, v in per_name.items() if k in a.names.split(",")}
    qids = sorted(set.intersection(*[set(v) for v in per_name.values()])) if per_name else []
    print("queries in every run: %s" % ",".join(qids))
    print("%-12s %7s %6s %6s %6s %8s %8s" % ("run", "nDCG10", "P2@10", "P1@10", "shown", "ungraded", "seconds"))
    for name, per in per_name.items():
        nd = p2 = p1 = n = ung = secs = 0
        for qid in qids:
            items = per[qid][:10]
            grades = [grade_of(labels, qid, rt, uid) for rt, uid, _, _ in items]
            ung += sum(1 for g in grades if g is None)
            g = [x or 0 for x in grades]
            # ideal over every graded candidate of the query (gold pool + e2e grades)
            ideal = sorted([v.get("grade", 0) if isinstance(v, dict) else v for k, v in labels.items() if k[0] == qid], reverse=True)[:10]
            dcg = lambda xs: sum(x / math.log2(i + 2) for i, x in enumerate(xs))
            nd += dcg(g) / (dcg(ideal) or 1)
            p2 += sum(1 for x in g if x == 2) / 10
            p1 += sum(1 for x in g if x >= 1) / 10
            n += len(items)
            secs += json.load(open(os.path.join(a.run, "e2e", name, qid + ".json"))).get("seconds") or 0
        k = len(qids) or 1
        print("%-12s %7.2f %6.2f %6.2f %6.1f %8d %8.0f" % (name, nd / k, p2 / k, p1 / k, n / k, ung, secs / k))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("run")
    r.add_argument("run")
    r.add_argument("--name", required=True)
    r.add_argument("--base", required=True, help="backend base URL, e.g. http://localhost:8080 or https://kabbalahmedia.info/backend")
    r.add_argument("--ids", default="")
    r.add_argument("--deb", action="store_true")
    r.add_argument("--force", action="store_true")
    r.add_argument("--max-wait", type=int, default=300)
    t = sub.add_parser("todo")
    t.add_argument("run")
    t.add_argument("--depth", type=int, default=10)
    s = sub.add_parser("score")
    s.add_argument("run")
    s.add_argument("--names", default="", help="comma-separated e2e/<name> runs to compare (default: all)")
    for sp in (r, t, s):
        sp.add_argument("--queries", help="query file (default data/queries.json)")
    a = p.parse_args()
    global QUERIES_PATH
    QUERIES_PATH = a.queries
    {"run": cmd_run, "todo": cmd_todo, "score": cmd_score}[a.cmd](a)


if __name__ == "__main__":
    main()
