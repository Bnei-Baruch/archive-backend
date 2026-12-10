#!/usr/bin/env python3
"""Top-N result overlap between two backends over the recall sets.

compare_search marks any order change as "different"; this measures how many of the
same results come back (Jaccard on top-N mdb_uids), e.g. ES6 vs ES9 or ES6 vs a copy.

Usage: misc/search_overlap.py --base http://localhost:8080 --exp http://localhost:8081 \
         [--langs en,he,ru] [--per-lang 12] [--top 10]
"""
import argparse, csv, json, statistics, urllib.parse, urllib.request


def top_uids(server, q, lang, n):
    url = f"{server}/search?q={urllib.parse.quote(q)}&language={lang}&page_size={n}"
    try:
        hits = json.load(urllib.request.urlopen(url, timeout=20))['search_result']['hits']['hits']
        return [h['_source']['mdb_uid'] for h in hits if h.get('_source', {}).get('mdb_uid')]
    except Exception:
        return None


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--base', required=True)
    p.add_argument('--exp', required=True)
    p.add_argument('--langs', default='en,he,ru')
    p.add_argument('--per-lang', type=int, default=0, help='queries per language (0 = all)')
    p.add_argument('--top', type=int, default=10)
    a = p.parse_args()

    rows = []
    for lang in a.langs.split(','):
        rr = [r for r in list(csv.reader(open(f'data/search/{lang}.recall.csv')))[1:] if len(r) >= 2 and r[1].strip()]
        rows += [(r[0].strip(), r[1].strip()) for r in (rr[:a.per_lang] if a.per_lang else rr)]

    ov, same_order, empty, errors = [], 0, 0, 0
    for lang, q in rows:
        x, y = top_uids(a.base, q, lang, a.top), top_uids(a.exp, q, lang, a.top)
        if x is None or y is None:
            errors += 1
            continue
        if not x and not y:
            empty += 1
            continue
        ov.append(len(set(x) & set(y)) / max(1, len(set(x) | set(y))))
        same_order += x == y

    print(f"queries compared: {len(ov)} (both empty: {empty}, errors: {errors})")
    if ov:
        print(f"avg top-{a.top} overlap (Jaccard): {statistics.mean(ov):.2f}")
        print(f"identical order: {same_order}/{len(ov)}")
        print(f">=0.8: {sum(x >= 0.8 for x in ov)}, 0.5-0.8: {sum(0.5 <= x < 0.8 for x in ov)}, <0.5: {sum(x < 0.5 for x in ov)}")


if __name__ == '__main__':
    main()
