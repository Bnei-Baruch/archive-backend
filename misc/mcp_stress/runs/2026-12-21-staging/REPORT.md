# MCP stress test — staging, 2026-12-21

Server: `archive-docker-archive_mcp-1` on staging (`bneibaruch/archive_backend:gh_54`, commit 56363caa, branch
`mcp-server`). Host: 8 CPU, 15 GB RAM. It also runs Elasticsearch, the MDB Postgres replica, the staging site and
`archive_stt`. Embeddings: `bge-m3` on stt (`ai-trns-embeddings.service`, kept loaded since
`EMBEDDINGS_IDLE_UNLOAD_S=0` the same day).

Tool: `misc/mcp_stress` (Go, stdlib only).

## How it was run

- The load generator ran on the staging host, straight to the container (`http://172.20.0.13:8090/mcp`). The host is
  in the trusted proxy network, so `-xff` gave every session its own client IP. **This measures the server, not the
  per-IP limits.**
- A virtual user (VU) loops over research sessions modelled on today's real sessions, with no think time:
  1. `gather` (12 ru/he/en queries, some with `alternative_queries`);
  2. for the first 2 lessons found: `get_lesson_outline`, then `read_text` (by chapter when there is markup) and
     `find_in_text`;
  3. `get_units`, `search`, `semantic_search`.

  That is about 10 calls per session.
- Stages of 1, 2, 4, 8 and 16 VUs, 60 s each, with 10 s pauses. The run stops on more than 20 % errors or a p95 over
  30 s; neither was reached.
- Monitors: `docker stats` and loadavg every 4 s on staging, `nvidia-smi` every 4 s on stt.

## Results

| VUs | calls/s | sessions/min | errors | gather p50 / p95 | search p50 / p95 | semantic p50 / p95 | ES CPU | load1 max |
|---|---|---|---|---|---|---|---|---|
| 1  | 4.9  | 30  | 0 %   | 1.1 / 1.5 s  | 0.52 / 0.74 s | 0.27 / 0.33 s | 1.9 cores | 4.0  |
| 2  | 10.0 | 62  | 0 %   | 1.1 / 1.9 s  | 0.50 / 0.82 s | 0.28 / 0.39 s | 3.9 cores | 4.3  |
| 4  | 14.4 | 88  | 0 %   | 1.4 / 2.5 s  | 0.71 / 1.46 s | 0.30 / 0.56 s | 4.7 cores | 8.9  |
| 8  | 18.4 | 117 | 0 %   | 2.1 / 4.0 s  | 1.26 / 2.47 s | 0.38 / 0.59 s | 6.1 cores | 13.4 |
| 16 | 14.9 | 115 | 2 %   | 5.7 / 8.5 s  | 2.19 / 3.93 s | 0.42 / 0.60 s | 5.7 cores | 28.6 |

- **Errors.** The only errors were 20 `gather` calls at 16 VUs that got `rate_limited` "gather is busy": the limit
  of 4 concurrent `gather` calls refused them, as designed. There were no `tool_failed`, timeouts, 5xx or degraded
  (semantic unavailable) answers. `usage_error` (12–17 % of calls) is `no_text` / `language_unavailable` from
  `read_text` and `find_in_text` on clips without text. It is expected, and a real agent hits it too.
- **Fast calls.** `get_lesson_outline`, `read_text`, `find_in_text` and `get_units` take 2–5 ms at 1 VU and stay
  under 130 ms at 16 VUs (they wait for CPU).
- **GPU (stt).** Average 2–23 %, short peaks up to 92 %. `semantic.embed` stays 80–140 ms at every stage, so the
  embeddings are not a bottleneck.
- **Postgres.** 0.1–0.3 cores; the SQL stages stay 1–21 ms.
- **Memory.** `archive_mcp` uses 149 MiB of its 1 GiB limit; Elasticsearch 5.2 GiB.

### Where the time goes (median per call, from the `stages=[...]` log)

| VUs | `search.es` (one DoSearch) | `gather.searches_wall` | `gather.embed_N` (~30 texts) | `semantic.qdrant` | `semantic.embed` |
|---|---|---|---|---|---|
| 1  | 540–640 ms | 673 ms  | 410–710 ms | 106–148 ms | 82 ms |
| 4  | 690–860 ms | 922 ms  | 425–770 ms | 145–157 ms | 80 ms |
| 8  | 1246 ms    | 1285 ms | 380–740 ms | 160–203 ms | 83–139 ms |
| 16 | 1860–2170 ms | 1943 ms | 470–780 ms | 161–207 ms | 84–107 ms |

## Conclusions

1. **The bottleneck is Elasticsearch CPU.** Throughput stops growing at about 8 VUs (117 sessions per minute, about
   18 calls/s). At 16 VUs throughput does not grow, `gather` p50 rises to 5.7 s and the host load reaches 28.6 on 8
   cores. Everything else on the host (staging site, `archive_stt`) suffers then.
2. **One `DoSearch` is expensive: about 0.25 CPU-seconds of ES at no load.** One VU alone keeps about 2 ES cores busy.
   The MCP search runs the full site pipeline: grammars and intents, highlights, and a tweets search
   (`searchTweets=true` in `elasticsearch_search_tool.go`). `gather` multiplies that by the number of wordings
   (1–7).
3. **Embeddings and Qdrant are fine** since the idle unload was turned off: 80 ms and about 150 ms, flat under load.
4. **The limits protect `gather` and `semantic_search`, but not ES as a whole.** `gather` has 4 slots and
   `semantic_search` has 4, but `search` has no concurrency limit, and the `gather` wordings all go to ES as well.
   Per-IP limits do not help against many clients.
5. **Real capacity.** A synthetic VU makes a session every ~2 s; a real agent session (model thinking between calls)
   takes about 1–5 minutes for the same ~10 calls, so it is about 30–150 times slower. Saturation at ~117 synthetic
   sessions per minute is therefore roughly several hundred simultaneously active real agents on this staging host
   before ES saturates. Production hardware will differ; to be measured there before opening the server widely.
6. **Answers are large.** `gather` averages about 31 KB and `semantic_search` about 21 KB per call; a third of the
   bytes are URLs. That is client tokens, not server load (see the URL item in the improvements list of the
   conversation).

## Recommendations

1. **Global limit on Elasticsearch work in MCP.** For example a shared semaphore for every `DoSearch` that MCP runs
   (`search` plus each `gather` wording), sized at about half the ES cores, with a short queue and `rate_limited`
   ("busy") after it. This keeps the site responsive under MCP load.
2. **Lighter `DoSearch` for MCP.** Try `searchTweets=false` and measure the saving. Possibly skip the
   grammar/intents round in `gather` for alternative wordings. Recheck quality on the gold set
   (`misc/search_gold`) before shipping.
3. **Fewer ES calls in `gather`.** Run alternative wordings only when the main query finds few results, or cap them
   at 3 at once.
4. **Log HTTP 429 refusals.** The HTTP per-IP limiter refuses without any log line, so abuse cannot be seen. Log one
   summarised line per IP per minute.
5. Rerun this test on production hardware, and again after items 1–2.

## Limits through the public URL (one real IP)

1 VU for 60 s to `https://staging-archive.kabbalahmedia.info/mcp`, from a developer machine, with the generator
backing off as a client should (`public_limits/`):

- 103 calls, 11 sessions, 1.6 calls/s. The network overhead is about 85–90 ms per call: fast tools take about 90 ms
  instead of 3–5 ms.
- The 11th `gather` within a minute was refused: `Too many gather calls; try again in 32 seconds, or use another tool
  meanwhile.` This is the per-IP limit of 10 `gather` per minute, working as designed and with an actionable
  message. The client waited and went on.
- The HTTP limit of 120 requests per minute per IP was not reached: once the `gather` limit stops a well-behaved
  client, it stays below the HTTP limit. The HTTP limit only stops a client that ignores refusals, as the failed
  first run showed.

## Incident during the test

The first run (`mcp_stress_run_failed1/console.log`) had a bug in the generator: one VU without `-xff` per session
hit the per-IP limit of 120 requests per minute. It then looped without backoff after HTTP 429: about 506,000
refused requests in about 60 s, about 8,400/s. The server refused them in 0 ms with almost no CPU, and nothing was
logged (see recommendation 4). The generator now waits `Retry-After` after 429 / `rate_limited`, 1 s after any other
failure, and rotates the client IP per session in `-xff` mode.

## Files

- `mcp_stress_run/console.log`: run output per stage and tool.
- `mcp_stress_run/summary.json`: per-stage summary (outcomes, p50/p95/max, sizes).
- `mcp_stress_run/calls.jsonl`: every call (time, stage, VU, tool, HTTP, ms, bytes, outcome, detail, client IP).
- `mcp_stress_run/archive_mcp.log`: server log for the run, with `stages=[...]` per call.
- `mcp_stress_run/docker_stats.tsv`, `mcp_stress_run/loadavg.tsv`: CPU and memory of the containers, host load.
- `mcp_stress_gpu.tsv`: GPU utilisation and memory on stt.
- `mcp_stress_run/elastic.log`: Elasticsearch log for the run (no warnings).
- `mcp_stress_smoke2/`: 20 s smoke run of the fixed generator.
- `public_limits/`: 1 VU for 60 s through the public URL (nginx, one real IP): checks the per-IP limits.
