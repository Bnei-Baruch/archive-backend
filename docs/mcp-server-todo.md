# TODO: public archive MCP server

**Status:** not started.

**Goal:** a public, read-only MCP endpoint (for example `/mcp`, Streamable HTTP) that users add as a connector to
their own AI clients (Claude, ChatGPT, other MCP clients) to search the archive.

**Why:** this is the only legitimate way to use a user's chat subscription. The model runs in their client and on
their plan, our backend serves tools only, and we pay no LLM cost. Third-party apps cannot use claude.ai / ChatGPT
subscription logins, so BYO subscription inside our UI is not an option. BYOK via OpenRouter OAuth would be a
separate task.

Not the same as the internal Qdrant MCP for index exploration in
[semantic-search-tool.md](semantic-search-tool.md#later--to-think-about): that one is a developer tool on the
internal network.

### Scope

- Reuse existing tool schemas and business logic from `search/LLM/tools/`, not copies: `elasticsearch_search`,
  `get_content_unit`, `get_collections`, `get_content_units_by_collection`, `get_sources_by_author`,
  `get_sources_by_source`, `get_available_books`, and `semantic_search` when `[vector].enabled`. Keep the
  published/public access checks.
- Do not expose `query_source_ai` / `query_transcript_ai` as they are: they call our paid reader model. Add a
  reader tool that returns raw doc2text excerpts (paged by offset/limit) with the same public/published file
  checks, so the user's model reads the text itself.
- Results carry public links (kabbalahmedia URLs) so answers cite real pages.
- Works without `llm.enabled`, because no LLM runs on our side. Gate it with its own flag (for example
  `mcp.enabled`, default `false`) and document it in `config.sample.toml`.

### Safety and limits

- No auth for public content. Add a per-IP rate limit and request size and time limits, similar to `RunGuard`.
- Propagate request cancellation to SQL, ES, and doc2text.
- Same model-facing output filtering as the reasoning tools: no internal ES IDs, routing, or timings, and no DB or
  upstream error details.
- Argument mistakes return tool errors the model can correct; infrastructure failures return a generic message
  and are logged.

### Technical

- Check the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`) against our `go 1.16`. It will
  probably need a Go upgrade; otherwise implement the minimal JSON-RPC subset ourselves.
- Test with Claude Desktop / claude.ai custom connectors, ChatGPT connectors, and MCP Inspector.
- Later: a short tool-usage guide as MCP server instructions (search strategy, languages, content types), adapted
  from the reasoning prompts in `search/LLM/prompts.go`.

### Steps

1. Spike: SDK and Go version decision; expose `elasticsearch_search` and `get_content_unit` only; connect from
   Claude Desktop.
2. Add the remaining lookup tools and the raw-excerpt reader tool.
3. Rate limits, config flag, logging, tests (`go test ./api ./search/LLM/...`).
4. Server instructions and a public setup page for users.
