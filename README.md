# ContextCache

An MCP gateway in Go that puts many MCP servers behind three tools, and a measurement of what that does to the bill.
The protocol is written from the spec, without an SDK.

**I built it around the wrong idea, and then measured it.** The first version kept the tools a session had loaded in `tools/list`,
under a token budget, with a W-TinyLFU cache (hence the name). But the provider caches a prompt by prefix, and the tool list comes first ([Anthropic](https://platform.claude.com/docs/en/build-with-claude/prompt-caching), read 25 December 2026):
for a client that puts the MCP list in the request's `tools` array, every change to it makes the whole conversation new again.

**Under the assumptions below, never listing loaded tools (`fixed`, now the default) bills 1.48 to 3.02 times fewer input tokens than the policies that list them,** as a mean over 10 seeds, at a cache-read price of 0.10 and with a cache that never expires. If every turn starts after expiry the lead is 1.13 to 1.56 times.

![input tokens billed per turn against the share of turns that start after the cache expired](results/promptcache.png)

| what `tools/list` returns | focused session | broad session |
|---|---|---|
| **three meta-tools, always** | **5,403** | **7,597** |
| + loaded tools, first version's cache, 1,000-token budget | 7,983 | 11,520 |
| + loaded tools, first version's cache, 4,000 | 11,308 | 21,710 |
| + loaded tools, append-only, 4,000 | 11,142 | 22,187 |
| all 1,520 tools, never changing | 42,067 | 42,068 |

Assumed: a 2,000-token system prompt; per tool result 300 tokens, per answer 150, per tool call written by the model 60. Input tokens (cl100k) billed per user turn at the full input price; a cache write counts 1.25, a read 0.10. Mean of 10 seeds x 20 sessions x 50 turns. A simulation: an ideal agent against the real gateway, no model. `go run ./cmd/ccbench promptcache`, under 2 minutes; all rows in [`results/SUMMARY.md`](results/SUMMARY.md).

The lead depends on the read price, so treat it as a parameter:

| cache read, x input price | `fixed` against every policy that lists loaded tools, both sessions |
|---|---|
| 0.10 | 1.48 to 3.02 times |
| 0.05 | 1.83 to 4.66 times |
| 0.025 | 2.33 to 7.07 times |

(The 3.02 is a variant not in the first table: W-TinyLFU with a 10% window.) As read on 25 December 2026 on [Anthropic's prompt caching page](https://platform.claude.com/docs/en/build-with-claude/prompt-caching): a 5-minute write costs 1.25 times the input price (1-hour: 2), a read 0.1, or 0.05 or 0.025 on some newer models. Check the current price list.

- If every request misses the cache there is no real difference: what is left is each loaded schema sent twice (in the `load_tool` reply and in the list).
- **My fix did not work either.** Append-only at 4,000 tokens is 1% cheaper than the first version in focused sessions and 2% dearer in broad ones: an append still makes the system prompt and conversation new.
- At a read price of 0.025, listing all tools (11,014, broad) beats both loaded-tool policies at 4,000 (17,104 and 17,627). The default still wins (2,603).
- A gateway helps with several providers, tenants that may see different servers, and one trace of every upstream call and refusal.

## Run

Needs Go 1.26+. No model, key or database.

```
go test ./...
go build -o bin/toolfarm ./cmd/toolfarm && go build -o bin/ccgw ./cmd/ccgw
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"demo","version":"0"}}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_tools","arguments":{"query":"current weather in a city","k":3}}}' \
  | bin/ccgw -farms 2 -mode meta
```

Over HTTP with two tenants: `bin/ccgw -farms 2 -http 127.0.0.1:8090 -tenants 'tokA=acme:farm0;tokB=beta:farm1'`. Without `-tenants` there is no authentication, so keep it on localhost.
Everything else: `bench/run_all.sh` (about 16 minutes; Postgres with pgvector, a GloVe download and `pip install mcp==2.3.0 matplotlib`).

## Limits

- **No model has used this gateway.** The simulated agent always picks the right tool from the top 5; in 13% of turns it is not there and the turn ends. A real agent would search again and pay more.
- The cost model prices input only. Expiry is a share of turns, not a clock. Breakpoints and the minimum cacheable prompt are ignored (the page above: 512 to 4,096 tokens by model; the opening prompt here is 2,169).
- Editing `tools` is not the only way to add a tool: the same page describes a beta (`inline-tools-2026-09-15`) that adds one in an appended message without editing the array. A client that does this may avoid the loss; not measured.
- `fixed` calls tools through `call_tool`, so the model API does not check arguments against the tool's own schema.
- No progress, resources or prompts: a `resource_link` passes through, but the client cannot read it here.
- An upstream that fails or hangs at start (`-start-timeout`, 30 s) is left out; one that exits later keeps failing its calls. **Neither is retried.** A reply line over 64 MB ends that upstream.
- MCP versions 2024-11-05, 2025-06-18 and 2025-11-25 (2025-03-26 needs JSON-RPC batches). The current version, [2026-07-28](https://modelcontextprotocol.io/specification/versioning) (read 25 December 2026), drops `initialize` and sessions and is **not supported**. Its `tools/list` no longer varies per connection, which `fixed` fits and `append` and `evict` do not.
- HTTP is JSON-response mode only, so no `list_changed` there. Static bearer tokens, sessions in memory.
- The official MCP Python SDK 2.3.0 passed 16 of 16 checks against the **first version**; not rerun since. Gateway timings in the summary are from that version too.

Also in the repo: retrieval, skill-trigger and cache benchmarks, and **MemRevise**, a benchmark for agent memory under corrections and deletions ([summary](results/SUMMARY.md), [design](docs/DESIGN.md)).
