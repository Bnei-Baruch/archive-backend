#!/bin/bash

# Compare two index sets: counts, sizes, a sample doc and its fields (ES6 or ES9).
# Both sets may be on one cluster or on two (e.g. old vs new host).
# Usage: [ES_URL1=..] [ES_URL2=..] [LANGS="en he ru"] misc/compare_es_indices.sh <index1_base> <index2_base> [language]

set -e

INDEX1_BASE="${1:-results}"
INDEX2_BASE="${2:-results_test}"
LANG="${3:-en}"

ES_URL1="${ES_URL1:-${ES9_URL:-http://localhost:9201}}"
ES_URL2="${ES_URL2:-$ES_URL1}"

echo "=========================================="
echo "ES INDICES COMPARISON"
echo "=========================================="
echo ""
echo "Index 1: ${INDEX1_BASE}_*"
echo "Index 2: ${INDEX2_BASE}_*"
echo "URL 1: $ES_URL1"
echo "URL 2: $ES_URL2"
echo ""

for u in "$ES_URL1" "$ES_URL2"; do
    curl -s "$u" > /dev/null 2>&1 || { echo "✗ ERROR: ES not running on $u"; exit 1; }
done
echo ""

# Function to get document count
get_doc_count() {
    local url=$1 index=$2
    curl -s "$url/$index/_count" | jq -r '.count // 0'
}

# Function to get index size
get_index_size() {
    local url=$1 index=$2
    curl -s "$url/_cat/indices/$index?bytes=b" | awk '{print $9}'
}

# Function to get sample document
get_sample_doc() {
    local url=$1 index=$2
    curl -s "$url/$index/_search?size=1" | jq '.hits.hits[0]._source'
}

# Get all languages for both indices
LANGUAGES=(${LANGS:-en he ru es de fr it pt ar ua})

echo "=========================================="
echo "1. DOCUMENT COUNTS BY LANGUAGE"
echo "=========================================="
printf "%-8s | %15s | %15s | %10s\n" "Language" "Index1 Docs" "Index2 Docs" "Difference"
echo "---------|-----------------|-----------------|------------"

TOTAL_DIFF=0
for lang in "${LANGUAGES[@]}"; do
    INDEX1="${INDEX1_BASE}_${lang}"
    INDEX2="${INDEX2_BASE}_${lang}"
    
    # Check if indices exist
    if ! curl -s -f "$ES_URL1/$INDEX1" > /dev/null 2>&1; then
        printf "%-8s | %15s | %15s | %10s\n" "$lang" "N/A" "-" "-"
        continue
    fi
    
    if ! curl -s -f "$ES_URL2/$INDEX2" > /dev/null 2>&1; then
        COUNT1=$(get_doc_count "$ES_URL1" "$INDEX1")
        printf "%-8s | %15s | %15s | %10s\n" "$lang" "$COUNT1" "N/A" "-"
        continue
    fi
    
    COUNT1=$(get_doc_count "$ES_URL1" "$INDEX1")
    COUNT2=$(get_doc_count "$ES_URL2" "$INDEX2")
    DIFF=$((COUNT2 - COUNT1))
    
    if [ $DIFF -eq 0 ]; then
        STATUS="✓"
    elif [ $DIFF -gt 0 ]; then
        STATUS="+$DIFF"
        TOTAL_DIFF=$((TOTAL_DIFF + DIFF))
    else
        STATUS="$DIFF"
        TOTAL_DIFF=$((TOTAL_DIFF + DIFF))
    fi
    
    printf "%-8s | %15s | %15s | %10s\n" "$lang" "$COUNT1" "$COUNT2" "$STATUS"
done

echo ""
echo "Total difference: $TOTAL_DIFF documents"
echo ""

echo "=========================================="
echo "2. INDEX SIZES"
echo "=========================================="
printf "%-8s | %15s | %15s\n" "Language" "Index1 Size" "Index2 Size"
echo "---------|-----------------|------------------"

for lang in "${LANGUAGES[@]}"; do
    INDEX1="${INDEX1_BASE}_${lang}"
    INDEX2="${INDEX2_BASE}_${lang}"
    
    if ! curl -s -f "$ES_URL1/$INDEX1" > /dev/null 2>&1; then
        continue
    fi
    
    if ! curl -s -f "$ES_URL2/$INDEX2" > /dev/null 2>&1; then
        SIZE1=$(get_index_size "$ES_URL1" "$INDEX1")
        SIZE1_MB=$(echo "scale=2; $SIZE1 / 1024 / 1024" | bc)
        printf "%-8s | %12s MB | %15s\n" "$lang" "$SIZE1_MB" "N/A"
        continue
    fi
    
    SIZE1=$(get_index_size "$ES_URL1" "$INDEX1")
    SIZE2=$(get_index_size "$ES_URL2" "$INDEX2")
    SIZE1_MB=$(echo "scale=2; $SIZE1 / 1024 / 1024" | bc)
    SIZE2_MB=$(echo "scale=2; $SIZE2 / 1024 / 1024" | bc)
    
    printf "%-8s | %12s MB | %12s MB\n" "$lang" "$SIZE1_MB" "$SIZE2_MB"
done

echo ""

echo "=========================================="
echo "3. SAMPLE DOCUMENT COMPARISON ($LANG)"
echo "=========================================="

INDEX1="${INDEX1_BASE}_${LANG}"
INDEX2="${INDEX2_BASE}_${LANG}"

if curl -s -f "$ES_URL1/$INDEX1" > /dev/null 2>&1 && curl -s -f "$ES_URL2/$INDEX2" > /dev/null 2>&1; then
    echo ""
    echo "Index 1 sample:"
    get_sample_doc "$ES_URL1" "$INDEX1" | jq -C '.' | head -50
    
    echo ""
    echo "Index 2 sample:"
    get_sample_doc "$ES_URL2" "$INDEX2" | jq -C '.' | head -50
else
    echo "Cannot compare - one or both indices do not exist"
fi

echo ""
echo "=========================================="
echo "4. FIELD COMPARISON"
echo "=========================================="

if curl -s -f "$ES_URL1/$INDEX1" > /dev/null 2>&1 && curl -s -f "$ES_URL2/$INDEX2" > /dev/null 2>&1; then
    echo ""
    echo "Index 1 fields:"
    get_sample_doc "$ES_URL1" "$INDEX1" | jq -r 'keys[]' | sort > /tmp/index1_fields.txt
    cat /tmp/index1_fields.txt
    
    echo ""
    echo "Index 2 fields:"
    get_sample_doc "$ES_URL2" "$INDEX2" | jq -r 'keys[]' | sort > /tmp/index2_fields.txt
    cat /tmp/index2_fields.txt
    
    echo ""
    echo "Field differences:"
    echo "In Index 1 but not Index 2:"
    comm -23 /tmp/index1_fields.txt /tmp/index2_fields.txt || echo "  (none)"
    
    echo ""
    echo "In Index 2 but not Index 1:"
    comm -13 /tmp/index1_fields.txt /tmp/index2_fields.txt || echo "  (none)"
else
    echo "Cannot compare - one or both indices do not exist"
fi

echo ""
echo "=========================================="
echo "✓ COMPARISON COMPLETE"
echo "=========================================="
