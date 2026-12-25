#!/usr/bin/env python3
"""Ranking eval on a fixed, graded pool: order every query's candidates by several rankers and compare to the grades.

The pool is the union of all sources of a run (gold.py pool), so a ranker that re-scores the pool sees the same
candidates the graders saw. Rankers:

  qdrant     order of archive_chunks_v2 (cosine); candidates it did not return go last
  es         order of the site search
  rrf        reciprocal rank fusion of qdrant + es (k=60)
  dense      bge-m3 cosine between the query and "title + best passage" (embedding service, re-embedded)
  reranker   cross-encoder BAAI/bge-reranker-v2-m3 on (query, "title + best passage"), run locally
  rapid      rapid reasoning-search classifier labels (misc/search_gold/rapid, paid) + the backend tie-breakers
  rapid_shown  the same, but only what users see (not_relevant dropped, can_be_relevant dropped if >= 6 good)
  rapid_dense  classifier label first, dense score inside a label (instead of type/date/language tie-breakers)
  oracle     the grades themselves (upper bound)

Scores are cached in <run>/rank/<ranker>.json, so a re-run only computes what is missing. Metrics: nDCG@10 (gain
2^grade-1), share of grade-2 in the top 10 (P@10), share of grade>=1 in the top 10, MRR@10 of the first grade-2
result and success@3 (a grade-2 result in the top 3; for navigational queries), per query kind and language.

  source ~/.archive-backend.env
  KMP_DUPLICATE_LIB_OK=TRUE python3 misc/search_gold/rank.py misc/search_gold/data/runs/2026-12-16
  ... --rankers qdrant,es,rrf,dense      # skip the local reranker
"""
import argparse
import json
import math
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import gold  # noqa: E402

QDRANT = "archive_chunks_v2"
ES = "site_search"
RRF_K = 60


def candidate_text(c, chars=1200):
    passage = ""
    for s in (QDRANT, "archive_chunks_v1", ES):
        f = c["found_by"].get(s)
        if f and f.get("passage"):
            passage = f["passage"]
            break
    text = ("%s\n%s" % (c.get("title") or "", passage)).strip()[:chars]
    return text or "%s %s" % (c["result_type"], c["uid"])  # the embedding service rejects empty input


def key(c):
    return "%s:%s" % (c["result_type"], c["uid"])


def source_scores(pool, source):
    out = {}
    for e in pool:
        q = e["query"]["id"]
        out[q] = {key(c): -c["found_by"][source]["rank"] for c in e["candidates"] if source in c["found_by"]}
    return out


def rrf_scores(pool):
    out = {}
    for e in pool:
        q = e["query"]["id"]
        out[q] = {key(c): sum(1.0 / (RRF_K + c["found_by"][s]["rank"]) for s in (QDRANT, ES) if s in c["found_by"])
                  for c in e["candidates"]}
    return out


def dense_scores(pool, cache):
    emb_url, _, emb_key, _, model = gold.vector_config()
    hdr = {"Authorization": "Bearer " + emb_key}
    for e in pool:
        q = e["query"]
        if q["id"] in cache:
            continue
        texts = [q["query"]] + [candidate_text(c) for c in e["candidates"]]
        vecs = []
        for i in range(0, len(texts), 64):
            vecs += [d["embedding"] for d in gold.http(emb_url + "/embeddings", {"model": model, "input": texts[i:i + 64]},
                                                       hdr, timeout=120)["data"]]
        qv = vecs[0]
        cache[q["id"]] = {key(c): round(sum(a * b for a, b in zip(qv, v)), 5) for c, v in zip(e["candidates"], vecs[1:])}
        print("dense", q["id"], file=sys.stderr)
    return cache


def reranker_scores(pool, cache, model_name):
    todo = [e for e in pool if e["query"]["id"] not in cache]
    if not todo:
        return cache
    from sentence_transformers import CrossEncoder  # local, heavy; only when needed
    import torch
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    ce = CrossEncoder(model_name, max_length=512, device=device)
    for e in todo:
        q = e["query"]
        pairs = [(q["query"], candidate_text(c)) for c in e["candidates"]]
        scores = ce.predict(pairs, batch_size=16, show_progress_bar=False)
        cache[q["id"]] = {key(c): round(float(s), 5) for c, s in zip(e["candidates"], scores)}
        print("reranker", q["id"], file=sys.stderr)
    return cache


RAPID_RANK = {"highly_relevant": 3, "relevant": 2, "can_be_relevant": 1, "not_relevant": 0}
RAPID_GOOD_THRESHOLD = 6  # api: reasoningSearchRapidGoodResultsThreshold


def rapid_tiebreak(c, ui_language, year=2026):
    """Mirror of api.rapidResultSortScore for what the pool knows (no collection / article flags)."""
    score = {"VIDEO_PROGRAM_CHAPTER": 4, "LIKUTIM": 2, "CLIP": 4}.get(c.get("content_type") or "", 0)
    if any(s in c["found_by"] for s in (QDRANT, "archive_chunks_v1")):  # semantic hits carry lookup evidence
        score += 2
    try:
        age = max(0, year - int((c.get("date") or "")[:4]))
        score += 3 if age <= 3 else 2 if age <= 8 else 1 if age <= 15 else 0
    except ValueError:
        pass
    if ui_language and (c.get("language") or "") == ui_language:
        score += 3
    return score


def rapid_scores(pool, run, shown):
    """shown=False: label then tie-breakers over the whole pool. shown=True: what users see — not_relevant dropped,
    can_be_relevant dropped when there are at least 6 relevant/highly_relevant (api.filterRapidVisibleResults)."""
    data = gold.load_json(os.path.join(run, "rank", "rapid_labels.json"))["labels"]
    out = {}
    for e in pool:
        q = e["query"]
        labels = data.get(q["id"], {})
        ranks = {key(c): RAPID_RANK.get((labels.get(key(c)) or {}).get("relevance"), 0) for c in e["candidates"]}
        good = sum(1 for r in ranks.values() if r >= 2)
        keep = lambda r: r > 0 and (r > 1 or good < RAPID_GOOD_THRESHOLD) if shown else True
        out[q["id"]] = {key(c): ranks[key(c)] * 100 + rapid_tiebreak(c, q["language"])
                        for c in e["candidates"] if keep(ranks[key(c)])}
    return out


def ndcg(gains, ideal, k=10):
    dcg = lambda gs: sum((2 ** g - 1) / math.log2(i + 2) for i, g in enumerate(gs[:k]))
    best = dcg(sorted(ideal, reverse=True))
    return dcg(gains) / best if best else 0.0


def evaluate(pool, labels, scores, partial=False):
    rows = {}
    for e in pool:
        q = e["query"]
        grades = {key(c): labels[gold.label_key(q["id"], c)]["grade"] for c in e["candidates"]}
        s = scores.get(q["id"], {})
        # known results no source found (legacy.py expected: human_2021) count in the ideal only, no ranker gets them
        found = {key(c) for c in e["candidates"] if set(c["found_by"]) - {"human_2021"}}
        ranked = sorted((k for k in grades if k in found and (k in s or not partial)),
                        key=lambda k: (-(s[k]) if k in s else float("inf"), k))
        top = [grades[k] for k in ranked[:10]]  # partial: a source that returned fewer than 10 gets no filler
        first = next((i for i, g in enumerate(top) if g == 2), None)  # first result that answers the query
        rows[q["id"]] = {"ndcg": ndcg(top, list(grades.values())), "p2": sum(g == 2 for g in top) / 10,
                         "p1": sum(g >= 1 for g in top) / 10, "rr": 1.0 / (first + 1) if first is not None else 0.0,
                         "s3": 1.0 if first is not None and first < 3 else 0.0}
    return rows


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("run")
    p.add_argument("--labels", default=gold.DEFAULT_LABELS)
    p.add_argument("--rankers", default="qdrant,rrf,dense,reranker,rapid,rapid_dense,oracle")
    p.add_argument("--reranker-model", default="BAAI/bge-reranker-v2-m3")
    a = p.parse_args()

    pool = gold.load_json(os.path.join(a.run, "pool.json"))["queries"]
    labels = gold.load_labels(a.labels)
    missing = sum(1 for e in pool for c in e["candidates"] if gold.label_key(e["query"]["id"], c) not in labels)
    if missing:
        sys.exit("%d candidates have no grade: run gold.py todo and grade them first" % missing)

    rank_dir = os.path.join(a.run, "rank")
    results = {}
    for r in a.rankers.split(","):
        if r == "qdrant":
            scores = source_scores(pool, QDRANT)
        elif r == "es":
            scores = source_scores(pool, ES)
        elif r == "rrf":
            scores = rrf_scores(pool)
        elif r in ("dense", "reranker"):
            path = os.path.join(rank_dir, r + ".json")
            cache = gold.load_json(path) if os.path.exists(path) else {}
            scores = dense_scores(pool, cache) if r == "dense" else reranker_scores(pool, cache, a.reranker_model)
            gold.save_json(path, scores)
        elif r == "rapid_dense":
            # classifier label first, then the dense score instead of the backend tie-breakers
            labels_r = gold.load_json(os.path.join(a.run, "rank", "rapid_labels.json"))["labels"]
            dense = gold.load_json(os.path.join(rank_dir, "dense.json"))
            scores = {e["query"]["id"]: {key(c): RAPID_RANK.get((labels_r[e["query"]["id"]].get(key(c)) or {}).get("relevance"), 0) * 100
                                         + dense[e["query"]["id"]][key(c)] for c in e["candidates"]} for e in pool}
        elif r in ("rapid", "rapid_shown"):
            scores = rapid_scores(pool, a.run, shown=r == "rapid_shown")
        elif r == "oracle":
            scores = {e["query"]["id"]: {key(c): labels[gold.label_key(e["query"]["id"], c)]["grade"]
                                         for c in e["candidates"]} for e in pool}
        else:
            sys.exit("unknown ranker " + r)
        results[r] = evaluate(pool, labels, scores, partial=r in ("qdrant", "es", "rapid_shown"))

    groups = [("all", lambda q: True), ("idea", lambda q: q["kind"] == "idea"), ("exact", lambda q: q["kind"] == "exact")]
    groups += [("idea " + l, lambda q, l=l: q["kind"] == "idea" and q["language"] == l) for l in ("he", "ru", "en", "es")]
    groups += [("legacy", lambda q: q["kind"] == "legacy")]
    groups += [("legacy " + l, lambda q, l=l: q["kind"] == "legacy" and q["language"] == l) for l in ("he", "ru", "en")]
    qs = {e["query"]["id"]: e["query"] for e in pool}
    tables = [("nDCG@10 / grade-2 in top 10 / grade>=1 in top 10", ("ndcg", "p2", "p1")),
              ("MRR@10 (first grade 2) / success@3", ("rr", "s3"))]
    for title, metrics in tables:
        print(title)
        print("%-12s" % "" + "".join("%-20s" % r for r in results))
        for name, f in groups:
            ids = [q for q in qs if f(qs[q])]
            if not ids:
                continue
            cells = [" / ".join("%.2f" % (sum(rows[i][m] for i in ids) / len(ids)) for m in metrics)
                     for rows in results.values()]
            print("%-12s" % ("%s(%d)" % (name, len(ids))) + "".join("%-20s" % c for c in cells))
        print()
    gold.save_json(os.path.join(rank_dir, "metrics.json"), {"at": gold.now(), "per_query": results})


if __name__ == "__main__":
    main()
