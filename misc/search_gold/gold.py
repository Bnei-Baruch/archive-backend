#!/usr/bin/env python3
"""Gold set for search evaluation: collect candidates per query, pool them, label them, render them readably.

Stages (each writes files into a run directory, so a run can be repeated later and compared):

  1. collect  queries.json -> <run>/raw/<source>/<query_id>.json + <run>/manifest.json
              sources: Qdrant collections (embeddings + vector search, best passage per unit) and the site
              search API (regular ES search, what users get today).
  2. pool     <run>/raw -> <run>/pool.json: union of candidates per query, deduplicated by (result_type, uid),
              with every source, rank, score and passage that found it.
  3. render   <run>/pool.json + labels -> <run>/pool.md: readable list per query; labels and "NEW" marks.
  4. todo     unlabeled candidates of a run -> <run>/todo.jsonl, for grading.
     labels   are kept in one file outside the runs (data/labels.jsonl), keyed by (query_id, result_type, uid),
              so a new run only needs grades for candidates that were not graded before.

Addresses come from config.toml [vector] (embedding-url, qdrant-url, embedding-model); keys from the
environment (VECTOR_EMBEDDING_API_KEY, VECTOR_QDRANT_API_KEY, e.g. `source ~/.archive-backend.env`) or config.toml.
The site search URL defaults to the public production backend. No LLM calls. Standard library only.

  python3 misc/search_gold/gold.py collect misc/search_gold/data/queries.json misc/search_gold/data/runs/2026-12-16
  python3 misc/search_gold/gold.py pool    misc/search_gold/data/runs/2026-12-16
  python3 misc/search_gold/gold.py render  misc/search_gold/data/runs/2026-12-16
  python3 misc/search_gold/gold.py todo    misc/search_gold/data/runs/2026-12-16
  python3 misc/search_gold/gold.py compare misc/search_gold/data/runs/<old> misc/search_gold/data/runs/<new>
"""
import argparse
import datetime as dt
import json
import os
import re
import subprocess
import sys
import time
import tomllib
import urllib.parse
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
DEFAULT_LABELS = os.path.join(ROOT, "misc", "search_gold", "data", "labels.jsonl")
DEFAULT_SITE = "https://kabbalahmedia.info/backend"
DEFAULT_COLLECTIONS = "archive_chunks_v2"  # one Qdrant source: the current collection (v1 only differs in data)
PAYLOAD = ["unit_uid", "title", "content_type", "language", "date", "text", "chunking", "words", "doc_id"]
PASSAGE_CHARS = 600


def now():
    return dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def load_json(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def save_json(path, obj):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)
    os.replace(tmp, path)


def http(url, body=None, headers=None, timeout=60, retries=2):
    data = None if body is None else json.dumps(body).encode()
    hdr = {"Content-Type": "application/json", **(headers or {})}
    for attempt in range(retries + 1):
        try:
            req = urllib.request.Request(url, data, hdr)
            with urllib.request.urlopen(req, timeout=timeout) as r:
                return json.load(r)
        except Exception:
            if attempt == retries:
                raise
            time.sleep(2 * (attempt + 1))


def vector_config():
    cfg = {}
    path = os.path.join(ROOT, "config.toml")
    if os.path.exists(path):
        with open(path, "rb") as f:
            cfg = tomllib.load(f).get("vector", {})
    emb_url = os.environ.get("VECTOR_EMBEDDING_URL") or cfg.get("embedding-url", "")
    qd_url = os.environ.get("VECTOR_QDRANT_URL") or cfg.get("qdrant-url", "")
    emb_key = os.environ.get("VECTOR_EMBEDDING_API_KEY") or cfg.get("embedding-api-key", "")
    qd_key = os.environ.get("VECTOR_QDRANT_API_KEY") or cfg.get("qdrant-api-key", "") or emb_key
    model = cfg.get("embedding-model") or "bge-m3"
    if not (emb_url and qd_url and emb_key):
        sys.exit("vector config missing: set [vector] in config.toml and keys in the environment")
    return emb_url.rstrip("/"), qd_url.rstrip("/"), emb_key, qd_key, model


def git_commit():
    try:
        return subprocess.check_output(["git", "-C", ROOT, "rev-parse", "--short", "HEAD"], text=True).strip()
    except Exception:
        return ""


def clean(text, n=PASSAGE_CHARS):
    text = re.sub(r"\s+", " ", text or "").strip()
    return text[:n]


def strip_em(text):
    return re.sub(r"</?em>", "", text or "")


# ---------- stage 1: collect ----------

def collect_qdrant(queries, collections, size, run):
    emb_url, qd_url, emb_key, qd_key, model = vector_config()
    vecs = http(emb_url + "/embeddings", {"model": model, "input": [q["query"] for q in queries]},
                {"Authorization": "Bearer " + emb_key}, timeout=120)["data"]
    info = {}
    for c in collections:
        r = http(qd_url + "/collections/" + c, headers={"api-key": qd_key})["result"]
        info[c] = {"status": r.get("status"), "points_count": r.get("points_count"),
                   "indexed_vectors_count": r.get("indexed_vectors_count")}
        for q, v in zip(queries, vecs):
            body = {"query": v["embedding"], "group_by": "unit_uid", "limit": size, "group_size": 1,
                    "with_payload": PAYLOAD}
            t = time.time()
            groups = http(qd_url + "/collections/%s/points/query/groups" % c, body,
                          {"api-key": qd_key})["result"]["groups"]
            hits = []
            for rank, g in enumerate(groups, 1):
                h = g["hits"][0]
                p = h.get("payload") or {}
                hits.append({"rank": rank, "result_type": "units", "uid": p.get("unit_uid") or g["id"],
                             "score": round(h["score"], 4), "title": p.get("title"),
                             "content_type": p.get("content_type"), "language": p.get("language"),
                             "date": (p.get("date") or "")[:10], "chunking": p.get("chunking"),
                             "words": p.get("words"), "passage": clean(p.get("text"))})
            save_json(os.path.join(run, "raw", c, q["id"] + ".json"),
                      {"query": q, "source": c, "seconds": round(time.time() - t, 2), "hits": hits})
        print("collected", c, info[c]["points_count"], "points", file=sys.stderr)
    return {"embedding_model": model,
            "collections": info, "size": size, "group_by": "unit_uid"}


def collect_site(queries, site, size, run):
    for q in queries:
        params = {"q": q["query"], "language": q["language"], "page_no": 1, "page_size": size}
        t = time.time()
        d = http(site.rstrip("/") + "/search?" + urllib.parse.urlencode(params), timeout=60)
        sr = (d.get("search_result") or {}).get("hits") or {}
        hits = []
        for rank, slot in enumerate(sr.get("hits") or [], 1):
            # A slot is one hit, or a group (e.g. "tweets_many") whose _source is a list of hits.
            inner = slot["_source"] if isinstance(slot.get("_source"), list) else [slot]
            for h in inner:
                s = h.get("_source") or {}
                hl = h.get("highlight") or {}
                frags = []
                for v in hl.values():
                    for f in v or []:
                        f = clean(strip_em(f), 300)
                        if f and f not in frags:
                            frags.append(f)
                title = s.get("title") or s.get("full_title") or clean(s.get("content"), 120)
                rt, uid = s.get("result_type"), s.get("mdb_uid")
                if s.get("landing_page"):  # grammar hit: a section of the site (e.g. meals, virtual_lessons)
                    rt, uid = "landing_pages", s["landing_page"]
                    title = title or "landing page: " + s["landing_page"]
                hits.append({"rank": rank, "result_type": rt, "uid": uid,
                             "score": round(h.get("_score") or 0, 3), "title": title,
                             "date": s.get("effective_date"), "group": slot.get("_type") if len(inner) > 1 or inner[0] is not slot else None,
                             "passage": clean(" … ".join(frags[:3]))})
        save_json(os.path.join(run, "raw", "site_search", q["id"] + ".json"),
                  {"query": q, "source": "site_search", "seconds": round(time.time() - t, 2),
                   "total": sr.get("total"), "hits": hits})
    print("collected site_search", file=sys.stderr)
    return {"url": site, "size": size, "params": "q, language=<query language>, page_no=1"}


def cmd_collect(a):
    queries = load_json(a.queries)
    if a.only:
        ids = set(a.only.split(","))
        queries = [q for q in queries if q["id"] in ids]
    os.makedirs(a.run, exist_ok=True)
    manifest_path = os.path.join(a.run, "manifest.json")
    manifest = load_json(manifest_path) if os.path.exists(manifest_path) else {"sources": {}}
    manifest.update({"collected_at": now(), "git_commit": git_commit(), "queries_file": os.path.relpath(a.queries, ROOT),
                     "queries": len(queries)})
    sources = [s for s in a.sources.split(",") if s]
    collections = [s for s in sources if s != "site_search"]
    if collections:
        manifest["sources"]["qdrant"] = collect_qdrant(queries, collections, a.size, a.run)
        manifest["sources"]["qdrant"]["collected_at"] = now()
    if "site_search" in sources:
        manifest["sources"]["site_search"] = collect_site(queries, a.site, a.size, a.run)
        manifest["sources"]["site_search"]["collected_at"] = now()
    if a.note:
        manifest.setdefault("notes", []).append({"at": now(), "note": a.note})
    save_json(manifest_path, manifest)
    print("manifest:", manifest_path)


# ---------- stage 2: pool ----------

def cmd_pool(a):
    raw = os.path.join(a.run, "raw")
    pool = {}
    for source in sorted(os.listdir(raw)):
        for fn in sorted(os.listdir(os.path.join(raw, source))):
            d = load_json(os.path.join(raw, source, fn))
            q = d["query"]
            entry = pool.setdefault(q["id"], {"query": q, "candidates": {}})
            for h in d["hits"]:
                key = "%s:%s" % (h["result_type"], h["uid"])
                c = entry["candidates"].setdefault(key, {"result_type": h["result_type"], "uid": h["uid"],
                                                         "title": None, "content_type": None, "language": None,
                                                         "date": None, "found_by": {}})
                for k in ("title", "content_type", "language", "date"):
                    if not c.get(k) and h.get(k):
                        c[k] = h[k]
                c["found_by"][source] = {"rank": h["rank"], "score": h["score"], "passage": h.get("passage")}
    out = []
    for qid in sorted(pool):
        e = pool[qid]
        cands = sorted(e["candidates"].values(), key=lambda c: min(f["rank"] for f in c["found_by"].values()))
        out.append({"query": e["query"], "candidates": cands})
    save_json(os.path.join(a.run, "pool.json"), {"built_at": now(), "queries": out})
    n = sum(len(e["candidates"]) for e in out)
    print("pool: %d queries, %d candidates" % (len(out), n))


# ---------- labels ----------

def load_labels(path):
    labels = {}
    if os.path.exists(path):
        with open(path, encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if line:
                    r = json.loads(line)
                    labels[(r["query_id"], r["result_type"], r["uid"])] = r  # last line wins
    return labels


def label_key(qid, c):
    return (qid, c["result_type"], c["uid"])


# ---------- stage 3: render ----------

SHORT = {"archive_chunks_v1": "qdrant-v1", "archive_chunks_v2": "qdrant", "site_search": "es"}


def cmd_render(a):
    pool = load_json(os.path.join(a.run, "pool.json"))["queries"]
    labels = load_labels(a.labels)
    manifest = load_json(os.path.join(a.run, "manifest.json"))
    lines = ["# Candidates — %s" % os.path.basename(os.path.abspath(a.run)), ""]
    lines.append("Collected %s, commit %s." % (manifest.get("collected_at"), manifest.get("git_commit")))
    for name, info in (manifest.get("sources", {}).get("qdrant", {}).get("collections") or {}).items():
        lines.append("- %s: %s points" % (name, info.get("points_count")))
    lines.append("- Grades: 2 = answers the question, 1 = on topic, partial, 0 = off topic; NEW = not graded yet.")
    lines.append("- Sources: v1 / v2 = Qdrant collections (rank, cosine), es = site search (rank).")
    lines.append("")
    for e in pool:
        q = e["query"]
        cands = e["candidates"]
        graded = [labels.get(label_key(q["id"], c)) for c in cands]
        g2 = sum(1 for g in graded if g and g["grade"] == 2)
        lines.append("## %s · %s · %s — %s" % (q["id"], q["language"], q["kind"], q["query"]))
        lines.append("%d candidates, graded %d, answers %d" % (len(cands), sum(1 for g in graded if g), g2))
        lines.append("")
        for c, g in zip(cands, graded):
            src = " ".join("%s#%d" % (SHORT.get(s, s), f["rank"]) + ("(%.2f)" % f["score"] if s != "site_search" else "")
                           for s, f in sorted(c["found_by"].items()))
            mark = "**%d**" % g["grade"] if g else "NEW"
            meta = " · ".join(x for x in (c.get("content_type") or c["result_type"], c.get("language") or "",
                                          (c.get("date") or "")[:10]) if x)
            lines.append("- [%s] %s — %s `%s` · %s" % (mark, c.get("title") or "(no title)", meta, c["uid"], src))
            passage = next((f["passage"] for s, f in sorted(c["found_by"].items()) if f.get("passage")), "")
            if passage and not a.no_text:
                lines.append("  > " + passage[:a.chars])
            if g and g.get("note"):
                lines.append("  _%s_" % g["note"])
        lines.append("")
    path = os.path.join(a.run, "pool.md")
    with open(path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines))
    print(path)


# ---------- stage 4: todo ----------

def cmd_todo(a):
    pool = load_json(os.path.join(a.run, "pool.json"))["queries"]
    labels = load_labels(a.labels)
    path = os.path.join(a.run, "todo.jsonl")
    n = 0
    with open(path, "w", encoding="utf-8") as f:
        for e in pool:
            q = e["query"]
            for c in e["candidates"]:
                if label_key(q["id"], c) in labels:
                    continue
                if a.depth and min(fb["rank"] for fb in c["found_by"].values()) > a.depth:
                    continue
                passages = [fb["passage"] for fb in c["found_by"].values() if fb.get("passage")]
                f.write(json.dumps({"query_id": q["id"], "query": q["query"], "result_type": c["result_type"],
                                    "uid": c["uid"], "title": c.get("title"), "content_type": c.get("content_type"),
                                    "language": c.get("language"), "date": c.get("date"),
                                    "passages": passages}, ensure_ascii=False) + "\n")
                n += 1
    print("%s: %d ungraded candidates" % (path, n))


# ---------- compare two runs ----------

def cmd_compare(a):
    old = {e["query"]["id"]: e for e in load_json(os.path.join(a.old, "pool.json"))["queries"]}
    new = {e["query"]["id"]: e for e in load_json(os.path.join(a.new, "pool.json"))["queries"]}
    labels = load_labels(a.labels)
    print("query  old new  added removed  added_graded2")
    for qid in sorted(set(old) | set(new)):
        o = {"%s:%s" % (c["result_type"], c["uid"]) for c in (old.get(qid) or {"candidates": []})["candidates"]}
        nn = (new.get(qid) or {"candidates": []})["candidates"]
        n = {"%s:%s" % (c["result_type"], c["uid"]) for c in nn}
        added = n - o
        g2 = sum(1 for c in nn if "%s:%s" % (c["result_type"], c["uid"]) in added
                 and (labels.get(label_key(qid, c)) or {}).get("grade") == 2)
        print("%-6s %3d %3d  %5d %7d  %d" % (qid, len(o), len(n), len(added), len(o - n), g2))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    c = sub.add_parser("collect")
    c.add_argument("queries")
    c.add_argument("run")
    c.add_argument("--sources", default=DEFAULT_COLLECTIONS + ",site_search",
                   help="comma list: Qdrant collection names and/or site_search")
    c.add_argument("--size", type=int, default=15, help="results per source and query")
    c.add_argument("--site", default=DEFAULT_SITE)
    c.add_argument("--only", help="comma list of query ids")
    c.add_argument("--note", help="free text stored in the manifest (e.g. what changed in the index)")
    for name in ("pool", "render", "todo"):
        s = sub.add_parser(name)
        s.add_argument("run")
        s.add_argument("--labels", default=DEFAULT_LABELS)
        if name == "todo":
            s.add_argument("--depth", type=int, default=0, help="only candidates within this rank in some source")
        if name == "render":
            s.add_argument("--chars", type=int, default=300)
            s.add_argument("--no-text", action="store_true")
    s = sub.add_parser("compare")
    s.add_argument("old")
    s.add_argument("new")
    s.add_argument("--labels", default=DEFAULT_LABELS)
    a = p.parse_args()
    {"collect": cmd_collect, "pool": cmd_pool, "render": cmd_render, "todo": cmd_todo,
     "compare": cmd_compare}[a.cmd](a)


if __name__ == "__main__":
    main()
