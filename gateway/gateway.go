// Package gateway is an MCP gateway that aggregates many MCP servers. In
// "all" mode it lists every upstream tool. In "meta" mode it lists three tools
// (search_tools, load_tool, call_tool), and Config.Listing decides whether
// tools the session has loaded are listed too:
//
//	fixed   never: the list is the same for every request
//	append  in load order; nothing leaves until the token budget is full
//	evict   sorted by name, kept by a W-TinyLFU cache (the first version)
//
// Tool definitions come first in a prompt, so every change to the list makes
// the provider's prompt cache start again. `ccbench promptcache` prices that.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"contextcache/admit"
	"contextcache/mcp"
	"contextcache/retrieve"
)

type Upstream struct {
	Name   string
	Client *mcp.Client
	Tools  []mcp.Tool
}

type Config struct {
	Mode     string              // all | meta
	Listing  string              // fixed | append | evict (meta mode; empty = DefaultListing)
	Budget   int                 // tokens of loaded tools kept per session (meta)
	Window   float64             // evict: the recency window's share of the budget (0 = admit.WindowShare)
	TopK     int                 // default search_tools results
	Tenants  map[string][]string // tenant -> allowed upstreams; nil = everyone sees everything
	Trace    io.Writer           // JSON lines, one per upstream call or refused tool (nil = off)
	Count    func(string) int    // token counter
	PageSize int
	// CallTimeout bounds each upstream tools/call; 0 means no limit beyond
	// the caller's context. Over stdio that context never ends, so without
	// a limit one hung upstream tool blocks its caller forever.
	CallTimeout time.Duration
}

// DefaultListing is the cheapest policy in results/promptcache.json.
const DefaultListing = "fixed"

// maxK bounds one search_tools reply; an agent that wants more should ask better.
const maxK = 50

type entry struct {
	up     *Upstream
	tool   mcp.Tool
	orig   string
	tokens int
}

// index is one immutable view of the catalog. A refresh builds a new one.
type index struct {
	entries map[string]*entry
	names   []string
	views   map[string]*view // per tenant; "" when there are no tenants
}

// view is what one tenant may see. Ranking inside it, not in the whole
// catalog, is what makes a small tenant's own tools findable, and keeps other
// tenants' tools from influencing the order.
type view struct {
	names  []string
	ranker retrieve.Ranker
}

type Gateway struct {
	cfg Config
	idx atomic.Pointer[index]
	umu sync.Mutex // guards ups, given and rebuilding
	ups []*Upstream
	// given remembers which tool each name was given to. A name is never handed
	// to a different tool, so a session cannot call one tool and run another.
	given map[string]string
	tmu   sync.Mutex
	smu   sync.Mutex
	open  map[*mcp.Session]bool
}

type session struct {
	mu    sync.Mutex
	cache admit.Cache
}

const sep = "__"

func New(cfg Config, ups []*Upstream) *Gateway {
	if cfg.TopK == 0 {
		cfg.TopK = 5
	}
	if cfg.PageSize == 0 {
		cfg.PageSize = 100
	}
	if cfg.Listing == "" {
		cfg.Listing = DefaultListing
	}
	if cfg.Window == 0 {
		cfg.Window = admit.WindowShare
	}
	if cfg.Count == nil {
		cfg.Count = func(s string) int { return (len(s) + 3) / 4 }
	}
	g := &Gateway{cfg: cfg, ups: ups, open: map[*mcp.Session]bool{}, given: map[string]string{}}
	g.idx.Store(g.build())
	for _, u := range ups {
		if u.Client != nil {
			// One refresh runs at a time, and one more can wait: it will see
			// everything that changed before it starts.
			wake := make(chan struct{}, 1)
			var running atomic.Bool
			u.Client.OnNotification(func(m mcp.Message) {
				if m.Method != "notifications/tools/list_changed" {
					return
				}
				select {
				case wake <- struct{}{}:
				default:
				}
				if running.CompareAndSwap(false, true) {
					go g.refreshes(u, wake, &running)
				}
			})
		}
	}
	return g
}

func (g *Gateway) refreshes(u *Upstream, wake chan struct{}, running *atomic.Bool) {
	for {
		select {
		case <-wake:
			g.refresh(u)
			continue
		default:
		}
		running.Store(false)
		// a notification may have arrived between the check and the store
		if len(wake) == 0 || !running.CompareAndSwap(false, true) {
			return
		}
	}
}

// refresh re-reads one upstream's tools after it said they changed.
func (g *Gateway) refresh(u *Upstream) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tools, err := u.Client.ListTools(ctx) // not under the lock: other upstreams need not wait for this one
	if err != nil {
		return // keep the last good list; calls to a dead upstream fail with its error
	}
	g.umu.Lock()
	u.Tools = tools
	g.idx.Store(g.build())
	g.umu.Unlock()
	if g.listNeverChanges() {
		return
	}
	g.smu.Lock()
	defer g.smu.Unlock()
	for s := range g.open {
		if s.Notify != nil {
			s.Notify("notifications/tools/list_changed", struct{}{})
		}
	}
}

func (g *Gateway) build() *index {
	ix := &index{entries: map[string]*entry{}, views: map[string]*view{}}
	texts := map[string]string{}
	for _, u := range g.ups {
		for _, t := range u.Tools {
			name := g.apiName(u.Name, t.Name)
			if ix.entries[name] != nil {
				continue // the upstream listed one tool twice
			}
			et := t
			et.Name = name
			b, _ := json.Marshal(et)
			ix.entries[name] = &entry{up: u, tool: et, orig: t.Name, tokens: g.cfg.Count(string(b))}
			ix.names = append(ix.names, name)
			texts[name] = t.Name + " " + t.Description + " " + paramText(t.InputSchema)
		}
	}
	sort.Strings(ix.names)
	tenants := map[string]map[string]bool{"": nil}
	for tenant, ups := range g.cfg.Tenants {
		tenants[tenant] = map[string]bool{}
		for _, u := range ups {
			tenants[tenant][u] = true
		}
	}
	for tenant, may := range tenants {
		if tenant == "" && g.cfg.Tenants != nil && may == nil {
			continue // with tenants configured, no tenant means no tools
		}
		v := &view{}
		var docs []retrieve.Doc
		for _, n := range ix.names {
			if may == nil || may[ix.entries[n].up.Name] {
				v.names = append(v.names, n)
				docs = append(docs, retrieve.Doc{ID: n, Text: texts[n]})
			}
		}
		v.ranker = retrieve.Hybrid(docs)
		ix.views[tenant] = v
	}
	return ix
}

func (ix *index) view(tenant string) *view {
	if v := ix.views[tenant]; v != nil {
		return v
	}
	return &view{ranker: retrieve.Hybrid(nil)}
}

var notAPI = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// apiName makes a name model APIs accept (^[a-zA-Z0-9_-]{1,128}$). MCP allows
// dots, and 660 of the 1,520 catalog tools have one. Two tools that end up
// with the same name get a number, and both keep their names if one goes away.
func (g *Gateway) apiName(upstream, tool string) string {
	owner := upstream + "\x00" + tool
	name := notAPI.ReplaceAllString(upstream+sep+tool, "_")
	if len(name) > 120 {
		name = name[:120]
	}
	out := name
	for i := 2; g.given[out] != "" && g.given[out] != owner; i++ {
		out = name + "_" + strconv.Itoa(i)
	}
	g.given[out] = owner
	return out
}

func paramText(schema json.RawMessage) string {
	var s struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return ""
	}
	keys := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + " " + s.Properties[k].Description + " ")
	}
	return b.String()
}

// find returns a tool the tenant may use, or nil.
func (g *Gateway) find(tenant, name string) *entry {
	e := g.idx.Load().entries[name]
	if e == nil || g.cfg.Tenants == nil || slices.Contains(g.cfg.Tenants[tenant], e.up.Name) {
		return e
	}
	return nil
}

var metaTools = []mcp.Tool{
	{Name: "search_tools", Description: "Search the tool catalog. Returns tool names with one-line descriptions; load a tool before calling it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"what you need to do"},"k":{"type":"integer","description":"number of results (default 5, at most 50)"}},"required":["query"]}`)},
	{Name: "load_tool", Description: "Return a tool's full schema, so you can call it with call_tool.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)},
	{Name: "call_tool", Description: "Call any catalog tool by name with its arguments.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object"}},"required":["name"]}`)},
}

func (g *Gateway) newCache() admit.Cache {
	switch g.cfg.Listing {
	case "append":
		return admit.NewAppend(g.cfg.Budget)
	case "evict":
		// the sketch is sized by what a session can hold, not by the catalog:
		// every session has its own
		return admit.NewTinyLFUWindow(max(g.cfg.Budget, 1), min(len(g.idx.Load().entries), max(g.cfg.Budget/20, 64))+1, g.cfg.Window, 1)
	}
	return nil
}

func (g *Gateway) register(s *mcp.Session) {
	s.State = &session{}
	g.smu.Lock()
	g.open[s] = true
	g.smu.Unlock()
}

// use records that a tool was loaded or called, and tells the client if that
// changed what tools/list returns. It is the only place the set can change.
func (g *Gateway) use(s *mcp.Session, e *entry, load bool) (listed bool) {
	st, ok := s.State.(*session)
	if !ok || g.cfg.Mode != "meta" || g.listNeverChanges() {
		return false
	}
	st.mu.Lock()
	if st.cache == nil {
		st.cache = g.newCache()
	}
	name := e.tool.Name
	before := st.cache.Items()
	if load || g.cfg.Listing == "evict" || st.cache.Contains(name) {
		st.cache.Access(name, e.tokens)
	}
	listed = st.cache.Contains(name)
	changed := !sameSet(before, st.cache.Items())
	st.mu.Unlock()
	if changed && s.Notify != nil {
		s.Notify("notifications/tools/list_changed", struct{}{})
	}
	return listed
}

func bad(msg string) *mcp.Error { return &mcp.Error{Code: mcp.InvalidParams, Message: msg} }

func (g *Gateway) Closed(s *mcp.Session) {
	g.smu.Lock()
	delete(g.open, s)
	g.smu.Unlock()
}

func (g *Gateway) Handle(ctx context.Context, s *mcp.Session, method string, params json.RawMessage) (any, *mcp.Error) {
	switch method {
	case "initialize":
		var p mcp.InitializeParams
		_ = json.Unmarshal(params, &p) // a missing version negotiates the newest
		g.register(s)
		return mcp.InitializeResult{ProtocolVersion: mcp.Negotiate(p.ProtocolVersion),
			Capabilities: map[string]any{"tools": map[string]any{"listChanged": s.Notify != nil && !g.listNeverChanges()}},
			ServerInfo:   mcp.Implementation{Name: "contextcache-gateway", Version: "0.2"},
			Instructions: g.instructions(s.Tenant)}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		var p mcp.ListToolsParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, bad(err.Error())
			}
		}
		return g.list(s, p.Cursor)
	case "tools/call":
		var p mcp.CallToolParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, bad(err.Error())
		}
		return g.call(ctx, s, p)
	}
	return nil, &mcp.Error{Code: mcp.MethodNotFound, Message: "method not found: " + method}
}

// listNeverChanges: the three meta-tools are the whole list, whatever the
// session loads and whatever the upstreams change.
func (g *Gateway) listNeverChanges() bool { return g.cfg.Mode == "meta" && g.cfg.Listing == "fixed" }

func (g *Gateway) instructions(tenant string) string {
	if g.cfg.Mode == "meta" {
		return fmt.Sprintf("This gateway fronts %d tools. Use search_tools to find one, load_tool to see its schema, then call_tool.", len(g.idx.Load().view(tenant).names))
	}
	return ""
}

func (g *Gateway) list(s *mcp.Session, cursor string) (any, *mcp.Error) {
	var tools []mcp.Tool
	if g.cfg.Mode == "meta" {
		tools = append(tools, metaTools...)
		if st, ok := s.State.(*session); ok {
			st.mu.Lock()
			var items []string
			if st.cache != nil {
				items = st.cache.Items()
			}
			st.mu.Unlock()
			if g.cfg.Listing == "evict" {
				sort.Strings(items)
			}
			for _, n := range items {
				if e := g.find(s.Tenant, n); e != nil {
					tools = append(tools, e.tool)
				}
			}
		}
	} else {
		ix := g.idx.Load()
		for _, n := range ix.view(s.Tenant).names {
			tools = append(tools, ix.entries[n].tool)
		}
	}
	start := 0
	if cursor != "" {
		v, err := strconv.Atoi(cursor)
		if err != nil || v < 0 || v > len(tools) {
			return nil, bad("invalid cursor")
		}
		start = v
	}
	end := min(len(tools), start+g.cfg.PageSize)
	res := mcp.ListToolsResult{Tools: tools[start:end]}
	if end < len(tools) {
		res.NextCursor = strconv.Itoa(end)
	}
	return res, nil
}

type searchHit struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Tokens      int    `json:"schema_tokens"`
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func jsonResult(v any) mcp.CallToolResult {
	b, _ := json.Marshal(v)
	return mcp.CallToolResult{Content: []mcp.Content{{Type: "text", Text: string(b)}}, StructuredContent: b}
}

func (g *Gateway) call(ctx context.Context, s *mcp.Session, p mcp.CallToolParams) (any, *mcp.Error) {
	if g.cfg.Mode == "meta" {
		switch p.Name {
		case "search_tools":
			var a struct {
				Query string `json:"query"`
				K     int    `json:"k"`
			}
			if json.Unmarshal(p.Arguments, &a) != nil || a.Query == "" {
				return mcp.TextResult("search_tools needs a query", true), nil
			}
			if a.K <= 0 {
				a.K = g.cfg.TopK
			}
			ix := g.idx.Load()
			hits := []searchHit{}
			for _, h := range ix.view(s.Tenant).ranker.Rank(a.Query, min(a.K, maxK)) {
				e := ix.entries[h.ID]
				hits = append(hits, searchHit{h.ID, short(e.tool.Description, 160), e.tokens})
			}
			return jsonResult(map[string]any{"results": hits}), nil
		case "load_tool":
			var a struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(p.Arguments, &a) != nil || a.Name == "" {
				return mcp.TextResult("load_tool needs a name", true), nil
			}
			e := g.find(s.Tenant, a.Name)
			if e == nil {
				return g.refuse(s, a.Name), nil
			}
			return jsonResult(map[string]any{"tool": e.tool, "listed": g.use(s, e, true)}), nil
		case "call_tool":
			var a struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(p.Arguments, &a) != nil || a.Name == "" {
				return mcp.TextResult("call_tool needs name and arguments", true), nil
			}
			return g.proxy(ctx, s, mcp.CallToolParams{Name: a.Name, Arguments: a.Arguments, Meta: p.Meta})
		}
	}
	// MCP 2025-11-25, server/tools, "Error Handling": an unknown tool is a
	// protocol error, bad input to a tool is a result with isError.
	if g.find(s.Tenant, p.Name) == nil {
		g.refuse(s, p.Name)
		return nil, bad("Unknown tool: " + p.Name)
	}
	return g.proxy(ctx, s, p)
}

// forwardMeta is a client's _meta without progressToken: the gateway does not
// pass progress back, so it must not ask the upstream for it.
func forwardMeta(meta json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(meta, &m) != nil {
		return nil
	}
	delete(m, "progressToken")
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m)
	return b
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, x := range a {
		m[x] = true
	}
	for _, x := range b {
		if !m[x] {
			return false
		}
	}
	return true
}

// refuse answers for a tool that does not exist or belongs to another tenant,
// and leaves a trace line: that attempt is what an auditor looks for.
func (g *Gateway) refuse(s *mcp.Session, name string) mcp.CallToolResult {
	g.trace(s, name, "", 0, false)
	return mcp.TextResult("unknown tool "+name, true)
}

func (g *Gateway) proxy(ctx context.Context, s *mcp.Session, p mcp.CallToolParams) (any, *mcp.Error) {
	name, args := p.Name, p.Arguments
	e := g.find(s.Tenant, name)
	if e == nil {
		return g.refuse(s, name), nil
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if g.cfg.CallTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.cfg.CallTimeout)
		defer cancel()
	}
	t := time.Now()
	res, err := e.up.Client.CallTool(ctx, mcp.CallToolParams{Name: e.orig, Arguments: args, Meta: forwardMeta(p.Meta)})
	dur := time.Since(t)
	g.use(s, e, false)
	var status struct {
		IsError bool `json:"isError"`
	}
	ok := err == nil && json.Unmarshal(res, &status) == nil && !status.IsError
	g.trace(s, name, e.up.Name, dur, ok)
	if err != nil {
		return mcp.TextResult("upstream error: "+err.Error(), true), nil
	}
	return res, nil
}

func (g *Gateway) trace(s *mcp.Session, tool, up string, d time.Duration, ok bool) {
	if g.cfg.Trace == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "session": s.ID, "tenant": s.Tenant,
		"tool": tool, "upstream": up, "upstream_us": d.Microseconds(), "ok": ok})
	g.tmu.Lock()
	_, _ = g.cfg.Trace.Write(append(b, '\n')) // tracing must not fail a call
	g.tmu.Unlock()
}

// NameOf is the name the gateway gives an upstream's tool, or "".
func (g *Gateway) NameOf(upstream, tool string) string {
	for n, e := range g.idx.Load().entries {
		if e.up.Name == upstream && e.orig == tool {
			return n
		}
	}
	return ""
}

// ToolCount is the number of aggregated tools.
func (g *Gateway) ToolCount() int { return len(g.idx.Load().entries) }
