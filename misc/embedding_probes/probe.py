#!/usr/bin/env python3
"""Chunking probes: cut one sub-corpus in several ways, embed each into its own Qdrant collection, score each on
the search gold set's 40 questions.

  probe.py build VARIANT [--docs data/docs.jsonl] [--chunks data/chunks.jsonl]
  probe.py eval VARIANT...
  probe.py report

Input (made on a server that sees MDB, archive-stt and the assets, see README.md):
  docs.jsonl    `archive-backend vector-index --dry-run --dump-docs`: documents uncut (paragraphs, segments)
  chunks.jsonl  `archive-backend vector-index --dry-run --dump`: the production chunks of the same documents

Environment: EMBED_URL (OpenAI-compatible /embeddings of bge-m3), EMBED_KEY, QDRANT_URL, QDRANT_KEY.
Standard library only.
"""
import argparse
import base64
import json
import math
import os
import re
import struct
import sys
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
GOLD = os.path.join(HERE, "..", "search_gold", "data")
TAIL_WORDS = 60          # vectorindex.TailWords
MAX_REPLAY_SHARE = 0.8   # vector-index --max-replay-share
DIM = 1024


# ---- the production chunker (vectorindex/chunk.go), so variants differ only in what they change ----

def paragraphs(text):
    return [l.strip() for l in text.split("\n") if l.strip()]


def split_words(text, target):
    ws = text.split()
    parts = (len(ws) + target - 1) // target
    return [" ".join(ws[i * len(ws) // parts:(i + 1) * len(ws) // parts]) for i in range(parts)]


def paragraph_chunks(paras, target, mx, overlap="para"):
    """overlap: "para" (production: the next window starts with the last paragraph of the one before when the two fit
    in target), "none" (windows end to end), "half" (the next window starts at the paragraph where the first half of
    the one before ends)."""
    ps = []
    for t in paras:
        n = len(t.split())
        if n == 0:
            continue
        if n > mx:
            ps += [(s, len(s.split())) for s in split_words(t, target)]
        else:
            ps.append((t, n))
    if not ps:
        return []
    if sum(n for _, n in ps) <= mx:
        return ["\n".join(t for t, _ in ps)]
    ranges, a = [], 0
    while a < len(ps):
        b, s = a, 0
        while b < len(ps) and (b == a or s + ps[b][1] <= target):
            s += ps[b][1]
            b += 1
        ranges.append((a, b))
        if b >= len(ps):
            break
        if overlap == "none":
            a = b
        elif overlap == "half":
            half, s, n = sum(w for _, w in ps[a:b]) / 2, 0, a
            while n < b - 1 and s + ps[n][1] <= half:
                s += ps[n][1]
                n += 1
            a = max(n, a + 1)
        else:
            a = b - 1 if b - 1 > a and ps[b - 1][1] + ps[b][1] <= target else b
    if len(ranges) >= 2:
        (p0, _), (l0, l1) = ranges[-2], ranges[-1]
        if sum(n for _, n in ps[l0:l1]) < TAIL_WORDS and sum(n for _, n in ps[p0:l1]) <= mx:
            ranges[-2:] = [(p0, l1)]
    return ["\n".join(t for t, _ in ps[a:b]) for a, b in ranges]


def usable_segments(doc):
    for s in doc.get("segments") or []:
        if not (s.get("text") or "").strip():
            continue
        if sum(r.get("share", 0) for r in s.get("replay") or []) >= MAX_REPLAY_SHARE:
            continue
        yield s


def header(p, s=None):
    """What a reader sees above the passage: the unit's title, the chapter's title and what it answers or reads."""
    lines = [p.get("title") or ""]
    if s:
        if s.get("title"):
            lines.append(s["title"])
        ctx = s.get("context") or ""
        if ctx:
            ws = ctx.split()
            lines.append(" ".join(ws[:60]) + (" …" if len(ws) > 60 else ""))
    return "\n".join(l for l in lines if l.strip())


# ---- variants: each yields (doc, text to embed, extra payload) ----

def cut(doc, target, mx, whole_segments=False, with_header=False, overlap="para"):
    p = doc["payload"]
    segs = list(usable_segments(doc)) if doc.get("segments") is not None else None
    if segs is not None:
        for s in segs:
            pieces = [s["text"]] if whole_segments else paragraph_chunks(paragraphs(s["text"]), target, mx, overlap)
            for t in pieces:
                yield (header(p, s) + "\n\n" + t if with_header else t), {"chapter_type": s.get("type")}
    else:
        for t in paragraph_chunks(doc.get("paragraphs") or [], target, mx, overlap):
            yield (header(p) + "\n\n" + t if with_header else t), {}


VARIANTS = {
    # name: (description, function of a doc) — "base" reads the production chunks instead
    "base": ("production chunks (vector-index --dump), as indexed now", None),
    "base_py": ("this script's port of the production cut, 300/450 inside segments: checks the port against base",
                lambda d: cut(d, 300, 450)),
    "header": ("production cut, the unit title + chapter title + context above each chunk",
               lambda d: cut(d, 300, 450, with_header=True)),
    "seg_whole": ("each archive-stt segment whole (cut only by the token limit), paragraph documents 300/450",
                  lambda d: cut(d, 300, 450, whole_segments=True)),
    "small": ("small windows, 100/150 words, inside segments", lambda d: cut(d, 100, 150)),
    "w700": ("larger windows, 500/700 words, inside segments", lambda d: cut(d, 500, 700)),
    "w1000": ("larger windows, 700/1000 words, inside segments", lambda d: cut(d, 700, 1000)),
    "ov_none": ("production sizes 300/450, windows end to end (no overlap)", lambda d: cut(d, 300, 450, overlap="none")),
    "ov_half": ("production sizes 300/450, each window overlapping half of the one before",
                lambda d: cut(d, 300, 450, overlap="half")),
}


# ---- services ----

def http(url, body=None, headers=None, method=None, timeout=600):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method or ("POST" if data else "GET"),
                                 headers={"Content-Type": "application/json", **(headers or {})})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return json.loads(r.read() or b"{}")


TOO_LONG = re.compile(r"input\[(\d+)\] has \d+ tokens")


def embed(texts):
    """Vectors for texts; an input over the service's token limit is cut in halves and their vectors averaged,
    so every text keeps one point (the indexer instead makes two chunks)."""
    url, key = os.environ["EMBED_URL"], os.environ.get("EMBED_KEY", "")
    try:
        r = http(url, {"model": os.environ.get("EMBED_MODEL", "bge-m3"), "input": texts, "encoding_format": "base64"},
                 {"Authorization": "Bearer " + key})
    except urllib.error.HTTPError as e:
        body = e.read().decode(errors="replace")
        m = TOO_LONG.search(body) if e.code == 400 else None
        if not m:
            raise RuntimeError("embeddings: HTTP %d: %s" % (e.code, body[:300]))
        i = int(m.group(1))
        ws = texts[i].split()
        h = len(ws) // 2
        a, b = embed([" ".join(ws[:h]), " ".join(ws[h:])])
        v = normalize([x + y for x, y in zip(a, b)])
        rest = texts[:i] + texts[i + 1:]
        out = embed(rest) if rest else []
        return out[:i] + [v] + out[i:]
    out = [None] * len(texts)
    for d in r["data"]:
        raw = base64.b64decode(d["embedding"])
        out[d["index"]] = list(struct.unpack("<%df" % (len(raw) // 4), raw))
    return out


def normalize(v):
    n = math.sqrt(sum(x * x for x in v)) or 1.0
    return [x / n for x in v]


def qdrant(path, body=None, method=None):
    return http(os.environ["QDRANT_URL"].rstrip("/") + path, body, {"api-key": os.environ["QDRANT_KEY"]}, method)


def collection(variant):
    return "probe_" + variant


# ---- build ----

def read_jsonl(path):
    with open(path, encoding="utf-8") as f:
        for line in f:
            if line.strip():
                yield json.loads(line)


def read_docs(path):
    """The documents, without PDFs: the chunk dump is made with --no-pdf (slow OCR PDFs time out behind nginx)."""
    for d in read_jsonl(path):
        if d["payload"].get("format") != "pdf":
            yield d


def items_of(variant, docs_path, chunks_path, limit=0):
    """(text, payload, extra) of each point; limit: only the first documents (a smoke test)."""
    if variant == "base":
        seen = set()
        for c in read_jsonl(chunks_path):
            seen.add(c["doc_id"])
            if limit and len(seen) > limit:
                return
            p = c["payload"]
            yield c["text"], p, {"chapter_type": p.get("chapter_type")}
        return
    fn = VARIANTS[variant][1]
    for i, d in enumerate(read_docs(docs_path)):
        if limit and i >= limit:
            return
        for text, extra in fn(d):
            yield text, d["payload"], extra


def build(a):
    name = collection(a.variant)
    try:
        qdrant("/collections/" + name, method="DELETE")
    except urllib.error.HTTPError:
        pass
    # as the production collection: vectors on disk, int8 copies in RAM (the probe Qdrant shares a 6 GB limit)
    qdrant("/collections/" + name, {"vectors": {"size": DIM, "distance": "Cosine", "on_disk": True},
                                    "quantization_config": {"scalar": {"type": "int8", "always_ram": True}},
                                    "optimizers_config": {"indexing_threshold": 0}}, "PUT")
    qdrant("/collections/%s/index" % name, {"field_name": "unit_uid", "field_schema": "keyword"}, "PUT")
    t0, n, words, batch = time.time(), 0, 0, []

    def flush():
        nonlocal n
        vs = embed([t for t, _, _ in batch])
        pts = []
        for (t, p, extra), v in zip(batch, vs):
            pts.append({"id": n + len(pts), "vector": v, "payload": {
                "unit_uid": p.get("unit_uid"), "doc_id": p.get("file_uid") or p.get("doc_id"),
                "language": p.get("language"), "content_type": p.get("content_type"),
                "words": len(t.split()), **extra}})
        qdrant("/collections/%s/points?wait=true" % name, {"points": pts}, "PUT")
        n += len(pts)
        batch.clear()

    for t, p, extra in items_of(a.variant, a.docs, a.chunks, a.limit):
        words += len(t.split())
        batch.append((t, p, extra))
        if len(batch) >= a.batch:
            flush()
            if n % (a.batch * 50) == 0:
                print("%s: %d points, %.1f/s" % (name, n, n / (time.time() - t0)), file=sys.stderr)
    if batch:
        flush()
    qdrant("/collections/" + name, {"optimizers_config": {"indexing_threshold": 10000}}, "PATCH")
    stats = {"variant": a.variant, "description": VARIANTS[a.variant][0], "points": n, "limit": a.limit,
             "mean_words": round(words / max(n, 1), 1), "seconds": round(time.time() - t0),
             "built_at": time.strftime("%Y-%m-%dT%H:%M:%S")}
    save(os.path.join(HERE, "results", a.variant + ".build.json"), stats)
    print(json.dumps(stats, ensure_ascii=False))


# ---- eval ----

def ndcg(gains, ideal, k=10):  # as search_gold/rank.py
    dcg = lambda gs: sum((2 ** g - 1) / math.log2(i + 2) for i, g in enumerate(gs[:k]))
    best = dcg(sorted(ideal, reverse=True))
    return dcg(gains) / best if best else 0.0


def corpus_units(docs_path):
    return {d["payload"]["unit_uid"] for d in read_docs(docs_path)}


def evaluate(a):
    queries = json.load(open(os.path.join(GOLD, "queries.json"), encoding="utf-8"))
    labels = {}
    for l in read_jsonl(os.path.join(GOLD, "labels.jsonl")):
        if l["result_type"] == "units":
            labels[(l["query_id"], l["uid"])] = l["grade"]
    units = corpus_units(a.docs)
    vecs = embed([q["query"] for q in queries])
    for variant in a.variants:
        rows = []
        for q, v in zip(queries, vecs):
            groups = qdrant("/collections/%s/points/query/groups" % collection(variant),
                            {"query": v, "group_by": "unit_uid", "limit": 50, "group_size": 1})["result"]["groups"]
            ranked = [g["id"] for g in groups]
            known = {u: g for (qid, u), g in labels.items() if qid == q["id"] and u in units}
            gains = [known.get(u, 0) for u in ranked]
            rel = {u for u, g in known.items() if g >= 1}
            best = [i for i, g in enumerate(gains) if g == 2]
            rows.append({"query_id": q["id"], "language": q["language"], "kind": q.get("kind"),
                         "ndcg10": round(ndcg(gains, list(known.values())), 4),
                         "recall10": round(len(rel & set(ranked[:10])) / len(rel), 4) if rel else None,
                         "recall50": round(len(rel & set(ranked)) / len(rel), 4) if rel else None,
                         "mrr2": round(1 / (best[0] + 1), 4) if best else 0.0,
                         "ungraded10": sum(1 for u in ranked[:10] if u not in known),
                         "top10": ranked[:10]})
        out = {"variant": variant, "evaluated_at": time.strftime("%Y-%m-%dT%H:%M:%S"),
               "summary": summarize(rows), "by_language": {}, "queries": rows}
        for lang in sorted({r["language"] for r in rows}):
            out["by_language"][lang] = summarize([r for r in rows if r["language"] == lang])
        save(os.path.join(HERE, "results", variant + ".eval.json"), out)
        print(variant, json.dumps(out["summary"]))


def summarize(rows):
    def mean(k):
        vs = [r[k] for r in rows if r[k] is not None]
        return round(sum(vs) / len(vs), 3) if vs else None
    return {"queries": len(rows), "ndcg10": mean("ndcg10"), "recall10": mean("recall10"),
            "recall50": mean("recall50"), "mrr2": mean("mrr2"), "ungraded10": mean("ungraded10")}


def report(a):
    d = os.path.join(HERE, "results")
    print("%-10s %8s %6s %7s %6s %6s %6s %6s  %s" % ("variant", "points", "words", "nDCG10", "R@10", "R@50", "MRR2",
                                                    "ungr", "nDCG10 he/en/ru/es"))
    for f in sorted(os.listdir(d)):
        if not f.endswith(".eval.json"):
            continue
        e = json.load(open(os.path.join(d, f)))
        b = {}
        bf = os.path.join(d, e["variant"] + ".build.json")
        if os.path.exists(bf):
            b = json.load(open(bf))
        s, bl = e["summary"], e["by_language"]
        langs = "/".join(str(bl.get(l, {}).get("ndcg10", "-")) for l in ("he", "en", "ru", "es"))
        print("%-10s %8s %6s %7s %6s %6s %6s %6s  %s" % (e["variant"], b.get("points", "?"), b.get("mean_words", "?"),
                                                        s["ndcg10"], s["recall10"], s["recall50"], s["mrr2"],
                                                        s["ungraded10"], langs))


def save(path, obj):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    b = sub.add_parser("build")
    b.add_argument("variant", choices=sorted(VARIANTS))
    b.add_argument("--batch", type=int, default=32)
    b.add_argument("--limit", type=int, default=0, help="only the first documents (a smoke test)")
    e = sub.add_parser("eval")
    e.add_argument("variants", nargs="+")
    sub.add_parser("report")
    for p in (b, e):
        p.add_argument("--docs", default=os.path.join(HERE, "data", "docs.jsonl"))
        p.add_argument("--chunks", default=os.path.join(HERE, "data", "chunks.jsonl"))
    a = ap.parse_args()
    {"build": build, "eval": evaluate, "report": report}[a.cmd](a)


if __name__ == "__main__":
    main()
