#!/usr/bin/env python3
"""Run the public MCP tools over the gold queries and save what they return in the e2e format, so that
`e2e.py todo` / `e2e.py score` grade and score them like the reasoning search.

    python3 misc/search_gold/mcp_eval.py <run> --base http://127.0.0.1:8091/mcp [--variants ...] [--ids ...]

Variants (the e2e/<name> directories):
  mcp-search          search: the query alone, as a first call of an agent
  mcp-gather          gather: the query alone (search + semantic_search, similarity order)
  mcp-gather-alt      gather with the alternative wordings of data/mcp_alternatives.json
  mcp-gather-alt-lex  the same without semantic_search
The local MCP server needs high limits for this ([mcp] gather-per-minute, requests-per-minute).
"""
import argparse
import json
import os
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
TYPES = {"content_unit": "units", "source": "sources", "tag": "tags", "collection": "collections",
         "blog_post": "posts", "tweet": "tweets"}


def call_tool(base, name, arguments, timeout=180):
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                       "params": {"name": name, "arguments": arguments}}).encode()
    req = urllib.request.Request(base, data=body, headers={"Content-Type": "application/json",
                                                          "User-Agent": "search-gold-eval"})  # CDN blocks Python-urllib
    with urllib.request.urlopen(req, timeout=timeout) as r:
        result = json.load(r)["result"]
    text = result["content"][0]["text"]
    if result.get("isError"):
        raise RuntimeError("%s: %s" % (name, text[:300]))
    return json.loads(text)


def variant_call(variant, q, alternatives):
    args = {"query": q["query"], "language": q["language"]}
    if variant == "mcp-search":
        return "search", dict(args, size=15)
    args["size"] = 15
    if variant in ("mcp-gather-alt", "mcp-gather-alt-lex"):
        args["alternative_queries"] = alternatives.get(q["id"], [])
    if variant == "mcp-gather-alt-lex":
        args["semantic"] = False
    return "gather", args


def as_e2e(out):
    results = []
    for r in out.get("results") or []:
        uid = r["uid"].split(":", 1)[1] if ":" in r["uid"] else r["uid"]
        highlights = [{"text": h} for h in r.get("highlights") or []]
        if r.get("passage"):
            highlights.insert(0, {"text": r["passage"].get("text", "")})
        results.append({"result_type": TYPES.get(r["type"], r["type"]), "mdb_uid": uid, "title": r.get("title"),
                        "content_type": r.get("content_type"), "date": r.get("date"),
                        "description": r.get("text") or "", "highlights": highlights,
                        "found_by": r.get("found_by"), "similarity": r.get("similarity")})
    return {"result": {"results": results}}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("run")
    p.add_argument("--base", default="http://127.0.0.1:8091/mcp")
    p.add_argument("--variants", default="mcp-search,mcp-gather,mcp-gather-alt,mcp-gather-alt-lex")
    p.add_argument("--ids", default="")
    p.add_argument("--force", action="store_true")
    p.add_argument("--queries", default=os.path.join(HERE, "data", "queries.json"))
    p.add_argument("--pause", type=float, default=0, help="seconds between calls (staging: gather-per-minute=10)")
    a = p.parse_args()
    queries = json.load(open(a.queries))
    if a.ids:
        ids = set(a.ids.split(","))
        queries = [q for q in queries if q["id"] in ids]
    alternatives = json.load(open(os.path.join(HERE, "data", "mcp_alternatives.json")))
    for variant in a.variants.split(","):
        d = os.path.join(a.run, "e2e", variant)
        os.makedirs(d, exist_ok=True)
        for q in queries:
            path = os.path.join(d, q["id"] + ".json")
            if os.path.exists(path) and not a.force:
                continue
            tool, args = variant_call(variant, q, alternatives)
            start = time.time()
            out = call_tool(a.base, tool, args)
            record = as_e2e(out)
            record.update({"seconds": round(time.time() - start, 2), "tool": tool, "arguments": args,
                           "ranking": out.get("ranking"), "notes": out.get("notes"),
                           "total_candidates": out.get("total_candidates")})
            json.dump(record, open(path, "w"), ensure_ascii=False, indent=1)
            print(variant, q["id"], len(record["result"]["results"]), record["seconds"], out.get("notes") or "", flush=True)
            time.sleep(a.pause)


if __name__ == "__main__":
    main()
