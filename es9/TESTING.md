# ES9 Testing Guide - Creating and Comparing Test Indices

## Overview

The ES9 indexer supports custom index names, allowing you to:
1. Create test indices alongside production indices
2. Compare results before switching
3. Test changes safely without affecting production

## Creating a Test Index

### Method 1: Use Different Index Name

```bash

# Create test index (results_test_en, results_test_he, etc.)
./archive-backend es9index --type content-units --index results_test

# Or with reset (delete and reindex)
./archive-backend es9index --type content-units --index results_test --reset
```

### Method 2: Use Version Suffix

```bash
# Create versioned index
./archive-backend es9index --type content-units --index results_v2

# Create dated index
./archive-backend es9index --type content-units --index results_20260303
```

## Comparing Two ES9 Indices

### Basic Comparison

```bash

# Compare default 'results' with 'results_test'
misc/compare_es_indices.sh results results_test

# Compare with specific language sample
misc/compare_es_indices.sh results results_v2 he
```

### What the Comparison Shows

1. **Document Counts by Language**
   - Shows count for each language index
   - Highlights differences
   - Total difference across all languages

2. **Index Sizes**
   - Disk space used per language
   - Helps identify bloat or compression issues

3. **Sample Document Comparison**
   - Shows actual documents from both indices
   - Easy to spot field differences

4. **Field Comparison**
   - Lists all fields in each index
   - Shows fields that exist in one but not the other

## Testing Workflow

### Scenario 1: Test Code Changes

```bash
# 1. Make code changes to indexing logic
vim archive-backend/es9/indexing/types/content_units.go

# 2. Rebuild
cd archive-backend && make build

# 3. Create test index with new code
./archive-backend es9index --index results_test --reset

# 4. Compare with production
misc/compare_es_indices.sh results results_test

# 5. If looks good, reindex production
./archive-backend es9index --index results --reset

# 6. Clean up test index
curl -X DELETE 'http://localhost:9300/results_test_*'
```

### Scenario 2: Test Different Configurations

```bash
# Index with different pipeline config
# (modify code to use different PipelineConfig settings)

./archive-backend es9index --index results_fast
./archive-backend es9index --index results_thorough

# Compare performance and results
misc/compare_es_indices.sh results_fast results_thorough
```

### Scenario 3: Incremental vs Reset Mode

```bash
# Test incremental indexing
./archive-backend es9index --index results_incremental

# Test full reset
./archive-backend es9index --index results_full --reset

# Compare to ensure they match
misc/compare_es_indices.sh results_incremental results_full
```

## Comparing Search Quality (any two backends: ES6 vs ES6, ES6 vs ES9, ES9 vs ES9)

Run two backends (e.g. `use-es9=false` and `use-es9=true`, or one per cluster) on different ports, then:

```bash
# Full response diff per query -> HTML report (any order change counts as "different")
./archive-backend compare_search --base_server=http://localhost:8080 --server=http://localhost:8081 \
  --eval_sets=data/search/he.recall.csv,data/search/en.recall.csv,data/search/ru.recall.csv \
  --ignore_scores --out=compare_search.html

# Same results regardless of order: top-10 overlap (Jaccard) over the recall sets
misc/search_overlap.py --base http://localhost:8080 --exp http://localhost:8081

# Grammar / intent detection (45 queries)
./archive-backend compare_search --base_server=... --server=... \
  --eval_sets=data/search/grammar.compare.csv --ignore_scores --top_hits 3 --out=grammar_compare.html

# Raw documents ES6 vs ES9 (needs both [elasticsearch] and [elasticsearch9] urls)
./archive-backend compare-indices -t all -l he -s 20
```

Index-level check on one or two clusters (counts, sizes, sample doc fields; ES6 or ES9):

```bash
ES_URL1=http://old:9200 ES_URL2=http://new:9200 misc/compare_es_indices.sh prod_results prod_results he
```

Reference (Sep 2026, ES6 vs ES9, 35 recall queries): avg top-10 overlap 0.90, identical order 13/35,
>=0.8: 28/35; grammar intents 39/45. Same data on both sides (e.g. a copy) should be identical.

## ES9 Port Configuration

Make sure your `config.toml` has ES9 configured:

```toml
[elasticsearch9]
url = "http://localhost:9300"
```

Default ES9 port: **9300** (vs ES6 on 9200)

## Switching Production Index

Once you're satisfied with a test index, you can switch production to use it:

### Option 1: Use Aliases (Recommended)

```bash
# Create aliases pointing to test index
for lang in en he ru es de fr it pt ar ua; do
  curl -X POST "http://localhost:9300/_aliases" -H 'Content-Type: application/json' -d "{
    \"actions\": [
      { \"remove\": { \"index\": \"results_${lang}\", \"alias\": \"prod_results_${lang}\" }},
      { \"add\": { \"index\": \"results_test_${lang}\", \"alias\": \"prod_results_${lang}\" }}
    ]
  }"
done

# Update application to use prod_results_* aliases
```

### Option 2: Reindex Production

```bash
# Simply reindex with the production name
./archive-backend es9index --index results --reset

# Old data is replaced
```

## Cleanup Commands

```bash
# Delete all test indices
curl -X DELETE 'http://localhost:9300/results_test_*'

# Delete specific language
curl -X DELETE 'http://localhost:9300/results_test_en'

# List all indices to see what exists
curl 'http://localhost:9300/_cat/indices?v' | grep results
```

## Performance Testing

```bash
# Time the indexing
time ./archive-backend es9index --index results_perf --reset

# Check index sizes
curl 'http://localhost:9300/_cat/indices/results_perf_*?v&h=index,docs.count,store.size'

# Test search performance
for i in {1..100}; do
  curl -s "http://localhost:9300/results_perf_en/_search?q=lesson" > /dev/null
done
```

## Troubleshooting

### Test index has fewer documents

```bash
# Check if incremental mode skipped existing
./archive-backend es9index --index results_test --reset

# Check logs for errors
tail -f archive-backend/logs/archive-backend.log
```

### Comparison shows field differences

```bash
# Get full sample documents
curl 'http://localhost:9300/results_en/_search?size=1&pretty'
curl 'http://localhost:9300/results_test_en/_search?size=1&pretty'

# Compare mappings
curl 'http://localhost:9300/results_en/_mapping?pretty'
curl 'http://localhost:9300/results_test_en/_mapping?pretty'
```

### Can't connect to ES9

```bash
# Check if ES9 is running
curl http://localhost:9300

# Check config
grep -A2 '\[elasticsearch9\]' archive-backend/config.toml

# Start ES9 if needed
# (command depends on your setup)
```

## Best Practices

1. **Always use --reset for test indices** to ensure clean comparison
2. **Compare at least 2-3 languages** (en, he, ru) to catch language-specific issues
3. **Check document counts first** - big differences indicate a problem
4. **Review sample documents** - spot check actual content
5. **Test search queries** - ensure results are searchable
6. **Clean up test indices** after validation to save space

## Example Complete Test Cycle

```bash
# 1. Create test index
./archive-backend es9index --index results_test --reset

# 2. Compare with production
misc/compare_es_indices.sh results results_test

# 3. Review differences
# (if acceptable, proceed)

# 4. Update production
./archive-backend es9index --index results --reset

# 5. Clean up test
curl -X DELETE 'http://localhost:9300/results_test_*'

# 6. Verify production
curl 'http://localhost:9300/results_en/_count'
```

**Ready to test!** 🚀
