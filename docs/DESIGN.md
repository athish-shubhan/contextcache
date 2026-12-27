# ContextCache design

## 1. The context window as a cache, and why that was the wrong picture

An agent connected to hundreds of MCP tools pays for every schema in its context on every request, and gets worse at picking the right one as the list grows (RAG-MCP measured 13.62% selection accuracy among many distractors, 43.13% with retrieval first). The first version treated this as a caching problem: retrieval answers what this turn needs, and an admission-controlled cache of loaded tools answers what the session keeps needing.

It left out the cache that already exists. A prompt is tools, then system prompt, then conversation, and the provider caches it by prefix. A cached token costs a small fraction of a new one. So, for a client that puts the MCP list in the request's `tools` array, the cost of a tool list is not its size, it is how often it changes, multiplied by everything that comes after it. In a 50-turn session the conversation is tens of thousands of tokens, and one more listed tool makes all of it new. A schema that `load_tool` returned is already in that conversation, cached, so listing it again has almost nothing to save.

`ccbench promptcache` measures this with the gateway's own replies (section 5). The default is now `fixed`: the list never changes. The other two policies stay because they are what the measurement compares.

## 2. The gateway

`ccgw` is an MCP gateway written from the specification (`mcp/`, JSON-RPC 2.0; stdio and Streamable HTTP in JSON-response mode; protocol versions 2024-11-05, 2025-06-18 and 2025-11-25). It starts or connects to upstream MCP servers, lists their tools (following `nextCursor`), and names them `<upstream>__<tool>`, with every character that model APIs refuse replaced (660 of the 1,520 catalog tools have a dot in their name). An upstream's own `list_changed` makes the gateway read its tools again.

Two modes:

- **all**: every upstream tool appears in `tools/list` (paginated). This is today's default behaviour of MCP clients and the baseline.
- **meta**: `tools/list` returns three tools. With `-listing append` or `-listing evict` it also returns tools this session has loaded, in load order or sorted and kept by W-TinyLFU:
  - `search_tools(query, k)`: hybrid retrieval over tool names, descriptions and parameter names; returns names, one-line descriptions and each schema's token cost;
  - `load_tool(name)`: returns the full schema. If this or a call changes the set of listed tools, the gateway sends `notifications/tools/list_changed`, from one place in the code;
  - `call_tool(name, arguments)`: proxies to the upstream server. A listed tool can also be called by its own name.

Per-tenant authorisation (HTTP): a bearer token maps to a tenant, and a tenant sees, searches and calls only its upstreams. Each tenant has its own index: ranking everything and filtering afterwards left a tenant with one upstream out of ten with a fraction of the results it asked for. Every upstream call, and every refused tool, is traced as one JSON line (session, tenant, tool, upstream, upstream latency, outcome). Upstream results and tool definitions are passed on as sent, apart from the tool's name.

An upstream that fails or does not answer within `-start-timeout` is left out, and none is restarted. A client's cancel is passed on to the upstream.

## 3. Retrieval

- **BM25** over words, with camelCase and snake_case split (tool names are identifiers);
- **TF-IDF over character trigrams** with cosine similarity, robust to word forms ("factorials", "forecasted") and partial identifiers;
- **reciprocal rank fusion** of the two (k = 60);
- **dense** (`retrieve/dense.go`): a text is embedded with static 100-d GloVe vectors and smooth inverse frequency weighting (Arora et al., ICLR 2017: the weighted mean of word vectors, weight a / (a + p(w)), with the corpus' first principal component removed), compared by cosine. The same vectors are stored in Postgres with pgvector (HNSW, m = 16, ef_construction = 64) to measure an index against exact search (`retrieve/pgvector.go`);
- **hybrid + dense**: reciprocal rank fusion of BM25, trigrams and dense.

Result: dense alone loses to BM25 at every N, and adding it to the hybrid changes recall@5 by under a point. Tool names and descriptions are identifier-heavy and queries usually share exact terms with the right tool, which favours lexical matching over an averaged word vector. A modern sentence encoder plugs into the same `Ranker` interface and pgvector store; this result is about static vectors only.

## 4. Admission (the `evict` policy, no longer the default)

W-TinyLFU (Einziger et al. 2017), with the capacity in tokens: a small LRU window in front of a main segment, which admits a tool only if a count-min sketch, halved periodically, says it is used more often than every tool it would evict. The window is 10% of the budget, because Caffeine's 1% is 40 tokens at 4,000 and holds 2 of the 1,520 tools. For the bill the wider window is worse (section 5).

## 5. Benchmarks

### The catalog

The first catalog had 2,681 tools, but BFCL repeats many APIs across questions with small wording or schema changes (47 variants of `get_current_weather`): 1,566 tools shared a name with another, and 72% of queries had same-name twins (counted once; the script is not in the repo). Retrieving the "wrong" twin counted as a miss, which no real deployment would have. The catalog now keeps one tool per name.

### Tool overload (needle)

Tools and queries come from the Berkeley Function Calling Leaderboard (BFCL; categories simple, multiple, live_simple and live_multiple): every function definition is a tool, every question whose single ground-truth call names one of its functions is a query with a known correct tool. For each query and each N in 10 ... all, the correct tool plus N-1 random distractors are indexed and ranked. Reported: recall@k and MRR per ranker, prompt tokens with all N schemas versus the top-k schemas versus the meta-tool overhead (cl100k tokens of the tool JSON as sent to a model).

This measures the retrieval stage. It does not measure an LLM's final selection accuracy, which needs a model; recall@k is an upper bound on selection accuracy for an agent that only sees the top k.

### Prompt cache

Two workloads (tool popularity inside a session is Zipf with exponent 1.5 or 1.0 over 728 tools), 10 seeds, 20 sessions of 50 turns. Each turn is a real BFCL query. The agent searches if it has not used the right tool in this session, loads it if the top 5 contain it, calls it and answers: two to four model requests per turn. The tool list and the search and load replies are counted from what the gateway returns. For each request, the longest unchanged prefix of the previous prompt is billed as a cache read and the rest as a cache write. A session starts with tools and system prompt warm. Expiry is a parameter: the share of turns whose first request finds nothing cached (0 to 1, drawn from its own random stream so the workload does not change). The output also prices the case where every request misses. Simplifications: no output price, no minimum cacheable length or breakpoints, and fixed lengths for system prompt, results and answers (flags).

Marks, checked by `ccbench`, which exits non-zero if one is missed: with a warm cache, append-only is cheaper than evicting at 4,000 tokens for every seed; the default is the cheapest meta policy in both workloads at every expiry share and when every request misses. The second part was added with the expiry model. All hold, the first only against the cache with the 10% window. Against the first version's 1% window, append-only is cheaper in focused sessions and dearer in broad ones, so as a fix for the first version it failed.

### Simulated session

The gateway does not do this: it models a client that fills the context by itself before each turn. A 30,000-turn session (10 seeds): each turn needs one tool, drawn with Zipf(1.0) popularity over the tools that have queries, and comes with one of that tool's real BFCL queries; every 5,000 turns ten of the 50 most popular tools swap with random ones (trends change). For a token budget B, a strategy puts schemas in context before the turn; a hit means the needed tool was there. Strategies: retrieval only (fill B with top hits), cache only (LRU, LFU, W-TinyLFU), and retrieval plus a cache, half the budget each.

### Gateway overhead

The same `tools/call` straight to one upstream server and through the gateway in front of 10 upstreams (all over stdio, one process each), sequential and with 8 concurrent callers; `search_tools` over the whole catalog; `load_tool`. Also the tokens of `tools/list` in all mode versus meta mode.

### Conformance

`bench/conformance.py` drives the gateway with the official MCP Python SDK as the client, over stdio (meta and all modes) and Streamable HTTP with two tenants.

### MemRevise

See `memory/memrevise.go`. Per user: a year of 3,000 events (55% chatter that shares vocabulary with the facts, the rest sets, retroactive corrections and deletions over 30 attributes such as "optimisation goal for eu-fra during auctions"), then 100 queries of four kinds:

| kind | question | correct answer |
|---|---|---|
| current | what is X now | the latest valid value |
| deleted | what is X now, after X was deleted | NONE |
| as_of | what was X on date D | the value valid at D, given everything known now (including later corrections) |
| as_recorded | on date D, what did we have on record for X | the value valid at D according to what had been recorded by D |

Answers come from an independent reference replay (per-attribute valid-time timelines rebuilt for each transaction time), which shares no code with the stores. Stores get structured payloads, so no extraction or reading by a model is involved: the benchmark isolates storage and retrieval semantics.

Stores: bi-temporal (in memory and in Postgres), latest-value key-value, a timestamped log that treats record time as valid time, and similarity retrieval over memory texts (top 1, or most recent of the top 5) without temporal fields, with BM25 (`-glove` adds the same with static word vectors). The similarity stores answer with the value of the retrieved event if it sets or corrects a value, and NONE otherwise.

## 6. Bi-temporal model

Every version of a fact is a row with a valid-time interval `[valid_from, valid_to)` (when it was true in the world) and a transaction-time interval `[recorded_at, superseded_at)` (when the system believed it). A change at valid time `c` (a set, a correction dated in the past, or a delete) closes every current row still valid at or after `c` by setting `superseded_at`, re-inserts the part before `c` as a new version, and (unless it is a delete) inserts the new value valid from `c`. Nothing else is ever updated. Queries pick the row whose two intervals contain the asked valid time and transaction time. In Postgres the change is one transaction with a data-modifying CTE (`UPDATE ... RETURNING` feeding `INSERT ... SELECT`).

Why bi-temporal: "what was true on March 1" and "what did we believe on March 1" are different questions once corrections exist, and an agent that explains a past decision needs the second. Deletions are honoured because a deleted fact simply has no row valid now; old text that is still similar to the query cannot resurrect it, unlike similarity retrieval over memory texts.
