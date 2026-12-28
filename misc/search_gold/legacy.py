#!/usr/bin/env python3
"""Legacy human recall set (data/search/<lang>.recall.csv, 2021) as a second gold set.

The 2021 set lists, per query, up to five results people expected (site URLs or free text). This script picks a
sample of its queries, turns the expected URLs into (result_type, uid) keys of the search results and checks them
against the public API, so the queries can be collected, pooled and graded like the question set
(gold.py collect / pool / todo), and the human expectations kept next to the model grades.

  select   recall CSVs -> data/queries_legacy.json: queries with weight-ordered buckets, round robin per language,
           each with its parsed expectations (`expected`) and the raw ones.
  verify   checks every resolved expectation in the public API (units, collections, sources, tags);
           marks `missing` ones (removed, unpublished or a wrong uid).
  expected expectations -> <run>/raw/human_2021/: a pool source, so expectations no source found are graded too.
  labels   expectations -> data/labels_legacy_human.jsonl: grade 2 per resolved, existing expectation
           (grader human-2021), kept apart from data/labels.jsonl for comparison with the model grades.

  python3 misc/search_gold/legacy.py select --per-language 34,33,33
  python3 misc/search_gold/legacy.py verify
  python3 misc/search_gold/legacy.py expected misc/search_gold/data/runs/<run>   # after gold.py collect, before pool
  python3 misc/search_gold/legacy.py labels
"""
import argparse
import csv
import json
import os
import re
import sys
import urllib.parse

import gold

ROOT = gold.ROOT
CSV_DIR = os.path.join(ROOT, "data", "search")
QUERIES = os.path.join(ROOT, "misc", "search_gold", "data", "queries_legacy.json")
HUMAN_LABELS = os.path.join(ROOT, "misc", "search_gold", "data", "labels_legacy_human.jsonl")
LANGUAGES = ["he", "ru", "en"]

# Site paths of landing pages -> the landing_page value of grammar hits (search/quality_eval.go LANDING_PAGES).
LANDING_PAGES = {
    "lessons": "lessons", "lessons/daily": "lessons", "lessons/virtual": "virtual_lessons",
    "lessons/lectures": "lectures", "lessons/women": "women_lessons", "lessons/rabash": "rabash_lessons",
    "lessons/series": "lesson_series", "programs/main": "programs", "programs": "programs",
    "programs/clips": "clips", "sources": "library", "events": "conventions", "events/conventions": "conventions",
    "events/holidays": "holidays", "events/unity-days": "unity_days", "events/friends-gatherings": "friends_gatherings",
    "events/meals": "meals", "topics": "topics", "publications/blog": "blog", "publications/twitter": "twitter",
    "publications/articles": "articles", "simple-mode": "downloads", "help": "help",
}


def parse_expectation(raw):
    """One expected result -> {"raw", "result_type", "uid"} or {"raw", "unresolved": reason}."""
    e = {"raw": raw}
    u = urllib.parse.urlparse(raw.strip())
    if not u.scheme:
        e["unresolved"] = "text"
        return e
    if not u.netloc.endswith("kabbalahmedia.info"):
        e["unresolved"] = "other site"
        return e
    path = re.sub(r"^/((he|ru|en|es|de|tr|uk|it|fr)/)?", "", u.path).strip("/")
    qs = urllib.parse.parse_qs(u.query)
    m = re.match(r"^(?:[\w-]+/)*(cu|c)/([A-Za-z0-9]{8})$", path)
    if m:
        e["result_type"], e["uid"] = ("units" if m.group(1) == "cu" else "collections"), m.group(2)
    elif re.match(r"^sources/[A-Za-z0-9]{8}$", path):
        e["result_type"], e["uid"] = "sources", path.split("/")[1]
    elif "source" in qs:  # lessons?source=bs_X_Y: the source (search shows it as a source / lessons-by-source hit)
        e["result_type"], e["uid"] = "sources", qs["source"][0].split("_")[-1]
    elif "topic" in qs:  # lessons?topic=..., programs?topic=...: the tag
        e["result_type"], e["uid"] = "tags", qs["topic"][0].split("_")[-1]
    elif path in LANDING_PAGES:
        e["result_type"], e["uid"] = "landing_pages", LANDING_PAGES[path]
    else:
        e["unresolved"] = "page without a search result type"
    if qs and e.get("result_type") == "landing_pages":
        e["filters"] = u.query  # e.g. events?location=…: the landing page is the closest search result
    return e


def read_csv(lang):
    rows = []
    with open(os.path.join(CSV_DIR, "%s.recall.csv" % lang), encoding="utf-8") as f:
        for r in list(csv.reader(f))[1:]:
            if len(r) < 9 or not r[1].strip() or r[1].strip().startswith("http"):
                continue
            try:
                weight = float(r[2] or 0)
            except ValueError:
                weight = 0.0
            raw = [x.strip() for x in r[4:9] if x.strip()]
            rows.append({"language": lang, "query": r[1].strip(), "weight": weight, "bucket": r[3].strip(),
                         "comment": (r[9].strip() if len(r) > 9 else ""), "raw": raw})
    return rows


def cmd_select(a):
    counts = [int(x) for x in a.per_language.split(",")]
    out = []
    for lang, n in zip(LANGUAGES, counts):
        rows, seen = [], set()
        for r in read_csv(lang):
            k = r["query"].lower()
            if k not in seen:
                seen.add(k)
                rows.append(r)
        buckets = {}
        for r in rows:
            buckets.setdefault(r["bucket"], []).append(r)
        for b in buckets.values():
            b.sort(key=lambda r: -r["weight"])
        order = sorted(buckets, key=lambda b: -buckets[b][0]["weight"])
        picked, depth = [], 0
        while len(picked) < n and any(len(buckets[b]) > depth for b in order):
            for b in order:
                if len(picked) < n and len(buckets[b]) > depth:
                    picked.append(buckets[b][depth])
            depth += 1
        for i, r in enumerate(picked, 1):
            out.append({"id": "l%s%02d" % (lang, i), "kind": "legacy", "language": lang, "query": r["query"],
                        "source": "data/search/%s.recall.csv (human expectations, 2021)" % lang,
                        "bucket": r["bucket"], "weight": r["weight"], "comment": r["comment"],
                        "expected": [parse_expectation(x) for x in r["raw"]]})
    gold.save_json(a.out, out)
    exp = [e for q in out for e in q["expected"]]
    print("%d queries, %d expectations, %d resolved -> %s" % (len(out), len(exp),
                                                              sum(1 for e in exp if "uid" in e), a.out))


def api(path):
    return gold.http(gold.DEFAULT_SITE + path, timeout=60)


def flatten(nodes, out):
    for n in nodes or []:
        out.add(n["id"])
        flatten(n.get("children"), out)


def cmd_verify(a):
    queries = gold.load_json(a.queries)
    exp = [e for q in queries for e in q["expected"] if "uid" in e]
    sources, tags = set(), set()
    flatten(api("/sources?language=en"), sources)
    flatten(api("/tags?language=en"), tags)
    units = sorted({e["uid"] for e in exp if e["result_type"] == "units"})
    found_units = set()
    for i in range(0, len(units), 50):
        qs = "&".join("id=" + u for u in units[i:i + 50])
        d = api("/content_units?%s&page_size=50&language=en" % qs)
        found_units |= {c["id"] for c in d.get("content_units") or []}
    found_collections = set()
    for c in sorted({e["uid"] for e in exp if e["result_type"] == "collections"}):
        try:
            if api("/collections/%s?language=en" % c).get("id") == c:
                found_collections.add(c)
        except Exception:
            pass
    known = {"units": found_units, "collections": found_collections, "sources": sources, "tags": tags,
             "landing_pages": set(LANDING_PAGES.values())}
    missing = 0
    for e in exp:
        e["missing"] = e["uid"] not in known[e["result_type"]]
        missing += e["missing"]
        if e["missing"]:
            print("missing", e["result_type"], e["uid"], e["raw"], file=sys.stderr)
    gold.save_json(a.queries, queries)
    print("%d resolved expectations, %d missing" % (len(exp), missing))


def paths(nodes, out, prefix=""):
    for n in nodes or []:
        title = (prefix + " > " if prefix else "") + (n.get("name") or n.get("label") or n["id"])
        out[n["id"]] = title
        paths(n.get("children"), out, title)


def cmd_expected(a):
    """Every resolved expectation -> <run>/raw/human_2021/<query_id>.json, so `gold.py pool` puts expectations the
    sources missed into the pool too: graded blind like the rest, part of the nDCG ideal, last for source rankers."""
    queries = gold.load_json(a.queries)
    titles = {}
    for lang in sorted({q["language"] for q in queries}):
        s, t = {}, {}
        paths(api("/sources?language=" + lang), s)
        paths(api("/tags?language=" + lang), t)
        titles[lang] = {"sources": s, "tags": t}
    for q in queries:
        lang = q["language"]
        exp = [e for e in q["expected"] if "uid" in e and not e.get("missing")]
        units = [e["uid"] for e in exp if e["result_type"] == "units"]
        info = {}
        if units:
            d = api("/content_units?%s&page_size=50&language=%s" % ("&".join("id=" + u for u in units), lang))
            info = {c["id"]: c for c in d.get("content_units") or []}
        hits = []
        for rank, e in enumerate(exp, 1):
            h = {"rank": rank, "result_type": e["result_type"], "uid": e["uid"], "score": 0, "title": None,
                 "content_type": None, "date": None, "passage": None}
            if e["result_type"] == "units" and e["uid"] in info:
                c = info[e["uid"]]
                h.update(title=c.get("name"), content_type=c.get("content_type"), date=(c.get("film_date") or "")[:10],
                         passage=gold.clean(c.get("description"), 300) or None)
            elif e["result_type"] == "collections":
                c = api("/collections/%s?language=%s" % (e["uid"], lang))
                h.update(title=c.get("name"), content_type=c.get("content_type"),
                         date=(c.get("film_date") or c.get("start_date") or "")[:10] or None,
                         passage=gold.clean(c.get("description"), 300) or None)
            elif e["result_type"] in ("sources", "tags"):
                h["title"] = titles[lang][e["result_type"]].get(e["uid"])
            elif e["result_type"] == "landing_pages":
                h["title"] = "landing page: " + e["uid"]
            hits.append(h)
        gold.save_json(os.path.join(a.run, "raw", "human_2021", q["id"] + ".json"),
                       {"query": {k: q[k] for k in ("id", "kind", "language", "query", "source")},
                        "source": "human_2021", "hits": hits})
    print("expectations -> %s" % os.path.join(a.run, "raw", "human_2021"))


def cmd_labels(a):
    queries = gold.load_json(a.queries)
    n = 0
    with open(a.out, "w", encoding="utf-8") as f:
        for q in queries:
            for e in q["expected"]:
                if "uid" in e and not e.get("missing"):
                    f.write(json.dumps({"query_id": q["id"], "result_type": e["result_type"], "uid": e["uid"],
                                        "grade": 2, "grader": e.get("grader", "human-2021"), "at": a.at,
                                        "note": e["raw"][:200]}, ensure_ascii=False) + "\n")
                    n += 1
    print("%d human labels -> %s" % (n, a.out))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("select")
    s.add_argument("--per-language", default="34,33,33", help="queries for he,ru,en")
    s.add_argument("--out", default=QUERIES)
    s = sub.add_parser("verify")
    s.add_argument("--queries", default=QUERIES)
    s = sub.add_parser("expected")
    s.add_argument("run")
    s.add_argument("--queries", default=QUERIES)
    s = sub.add_parser("labels")
    s.add_argument("--queries", default=QUERIES)
    s.add_argument("--out", default=HUMAN_LABELS)
    s.add_argument("--at", default=gold.now()[:10])
    a = p.parse_args()
    {"select": cmd_select, "verify": cmd_verify, "expected": cmd_expected, "labels": cmd_labels}[a.cmd](a)


if __name__ == "__main__":
    main()
