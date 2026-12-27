package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextcache/mcp"
)

// many returns a gateway over upstreams that only have tool lists; its
// tools can be loaded and searched, not called.
func many(t *testing.T, cfg Config, ups, tools int) *Gateway {
	t.Helper()
	var us []*Upstream
	for u := 0; u < ups; u++ {
		up := &Upstream{Name: fmt.Sprintf("up%d", u)}
		for i := 0; i < tools; i++ {
			up.Tools = append(up.Tools, mcp.Tool{Name: fmt.Sprintf("report.make%d", i), Description: "make a quarterly report " + strings.Repeat("x", 40+i*7%90),
				InputSchema: json.RawMessage(`{"type":"object"}`)})
		}
		us = append(us, up)
	}
	return New(cfg, us)
}

// For every policy: list_changed is sent if and only if the listed set
// changed. For "append": while nothing was dropped, the earlier list is an
// exact prefix of the later one, which is what a prompt cache needs.
func TestListChangesAreAnnouncedAndAppendKeepsThePrefix(t *testing.T) {
	for _, policy := range []string{"fixed", "append", "evict"} {
		for seed := uint64(1); seed <= 5; seed++ {
			g := many(t, Config{Mode: "meta", Listing: policy, Budget: 400}, 1, 30)
			var n notes
			s := n.session("s", "")
			if _, e := g.Handle(t.Context(), s, "initialize", nil); e != nil {
				t.Fatal(e)
			}
			r := rand.New(rand.NewPCG(seed, 1))
			prev, _, _ := listNames(t, g, s, "")
			dropped := 0
			for i := 0; i < 300; i++ {
				e := g.find("", g.idx.Load().names[int(r.ExpFloat64()*6)%30])
				before := n.count()
				g.use(s, e, r.IntN(2) == 0)
				now, _, _ := listNames(t, g, s, "")
				if told := n.count() - before; told > 1 || (told == 1) == sameSet(prev, now) {
					t.Fatalf("%s: list %v -> %v, %d notifications", policy, prev, now, told)
				}
				lost := slices.ContainsFunc(prev, func(x string) bool { return !slices.Contains(now, x) })
				if lost {
					dropped++
				} else if policy == "append" && !slices.Equal(now[:len(prev)], prev) {
					t.Fatalf("append reordered the list: %v -> %v", prev, now)
				}
				prev = now
			}
			if policy == "fixed" && len(prev) != 3 || policy != "fixed" && dropped == 0 {
				t.Fatalf("%s: %d tools listed, %d drops; the test did not exercise the budget", policy, len(prev), dropped)
			}
		}
	}
}

// call_tool can change the set too.
func TestCallToolAnnouncesAChange(t *testing.T) {
	g, _ := newTestGateway(t, Config{Mode: "meta", Listing: "evict", Budget: 10000})
	var n notes
	s := n.session("s", "")
	if _, e := g.Handle(t.Context(), s, "initialize", nil); e != nil {
		t.Fatal(e)
	}
	if r, e := call(t, g, s, "call_tool", map[string]any{"name": "weather__get_weather"}); e != nil || r.IsError {
		t.Fatalf("%+v %v", r, e)
	}
	if names, _, _ := listNames(t, g, s, ""); len(names) != 4 || n.count() != 1 {
		t.Fatalf("listed %v, %d notifications", names, n.count())
	}
}

// Ten upstreams with the same tools: ranking everything and filtering after
// leaves a one-upstream tenant with a fraction of what it asked for.
func TestSmallTenantFindsItsOwnTools(t *testing.T) {
	g := many(t, Config{Mode: "meta", Tenants: map[string][]string{"acme": {"up9"}}}, 10, 30)
	r, _ := call(t, g, (&notes{}).session("s", "acme"), "search_tools", map[string]any{"query": "quarterly report", "k": 20})
	var hits struct{ Results []searchHit }
	if err := json.Unmarshal(r.StructuredContent, &hits); err != nil || len(hits.Results) != 20 {
		t.Fatalf("%d results, %v", len(hits.Results), err)
	}
	for _, h := range hits.Results {
		if !strings.HasPrefix(h.Name, "up9__") {
			t.Fatalf("leaked %s", h.Name)
		}
	}
	if s := g.instructions("acme"); !strings.Contains(s, "30") || strings.Contains(s, "300") {
		t.Fatalf("instructions tell a tenant about others' tools: %s", s)
	}
	big := many(t, Config{Mode: "meta"}, 1, 100)
	r, _ = call(t, big, (&notes{}).session("s", ""), "search_tools", map[string]any{"query": "quarterly report", "k": 1 << 30})
	if err := json.Unmarshal(r.StructuredContent, &hits); err != nil || len(hits.Results) != maxK {
		t.Fatalf("k is not capped: %d", len(hits.Results))
	}
}

func TestNamesAreValidForModelAPIsAndUnique(t *testing.T) {
	up := &Upstream{Name: "u", Tools: []mcp.Tool{{Name: "a.b"}, {Name: "a_b"}, {Name: "a/b"}, {Name: "é"}, {Name: strings.Repeat("x", 300)}, {Name: strings.Repeat("x", 300) + "y"}}}
	g := New(Config{Mode: "all"}, []*Upstream{up})
	ok := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	names := g.idx.Load().names
	if len(names) != len(up.Tools) {
		t.Fatalf("%d names for %d tools: %v", len(names), len(up.Tools), names)
	}
	for _, n := range names {
		if !ok.MatchString(n) {
			t.Fatalf("invalid name %q", n)
		}
	}
	if g.NameOf("u", "a.b") == "" || g.NameOf("u", "a.b") == g.NameOf("u", "a_b") {
		t.Fatal("two tools share a name")
	}
}

func TestShortKeepsWholeCharacters(t *testing.T) {
	if got := short("aé", 2); got != "a..." {
		t.Fatalf("%q", got)
	}
}

// changing is an upstream whose tool list can change, and is slow to read.
type changing struct {
	tools atomic.Pointer[[]mcp.Tool]
	delay atomic.Int64
	lists atomic.Int64
	peer  atomic.Pointer[mcp.Session]
}

func (u *changing) Closed(*mcp.Session) {}
func (u *changing) Handle(_ context.Context, s *mcp.Session, method string, params json.RawMessage) (any, *mcp.Error) {
	u.peer.Store(s)
	switch method {
	case "initialize":
		return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
	case "tools/list":
		u.lists.Add(1)
		tools := *u.tools.Load()
		time.Sleep(time.Duration(u.delay.Load()))
		return mcp.ListToolsResult{Tools: tools}, nil
	case "tools/call":
		var p mcp.CallToolParams
		_ = json.Unmarshal(params, &p)
		return mcp.TextResult("ran "+p.Name, false), nil
	}
	return nil, &mcp.Error{Code: mcp.MethodNotFound, Message: method}
}

func (u *changing) set(names ...string) {
	var ts []mcp.Tool
	for _, n := range names {
		ts = append(ts, tool(n, n))
	}
	u.tools.Store(&ts)
}

func TestUpstreamChanges(t *testing.T) {
	u := &changing{}
	u.set("a.b", "a_b")
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	go func() { _ = mcp.ServeStdio(t.Context(), sr, sw, u, "u") }()
	c := mcp.NewClient(cr, cw)
	if err := c.Initialize(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	g := New(Config{Mode: "all"}, []*Upstream{{Name: "u", Client: c, Tools: tools}})
	var n notes
	s := n.session("s", "")
	if _, e := g.Handle(t.Context(), s, "initialize", nil); e != nil {
		t.Fatal(e)
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out: " + what)
			}
		}
	}
	changed := func() { u.peer.Load().Notify("notifications/tools/list_changed", struct{}{}) }
	ran := func(name string) string {
		r, e := call(t, g, s, name, map[string]any{})
		if e != nil {
			t.Fatal(e)
		}
		return r.Content[0].Text
	}
	if ran("u__a_b") != "ran a.b" || ran("u__a_b_2") != "ran a_b" {
		t.Fatal("two tools with one clean name are not told apart")
	}

	// The first tool goes. Its name must not start to mean the second one.
	u.set("a_b", "new")
	changed()
	wait("the new tool", func() bool { return g.NameOf("u", "new") != "" })
	if _, e := call(t, g, s, "u__a_b", map[string]any{}); e == nil || e.Message != "Unknown tool: u__a_b" {
		t.Fatalf("the name of a removed tool still runs: %v", e)
	}
	if ran("u__a_b_2") != "ran a_b" {
		t.Fatal("the other tool lost its name")
	}
	wait("the client is told", func() bool { return n.count() > 0 })

	// Many notifications while a refresh runs: one more refresh, and it sees the last list.
	before := u.lists.Load()
	u.delay.Store(int64(50 * time.Millisecond))
	for i := 0; i < 500; i++ {
		if i == 499 {
			u.set("last")
		}
		changed()
	}
	wait("the last list", func() bool { return g.NameOf("u", "last") != "" })
	time.Sleep(150 * time.Millisecond)
	if n := u.lists.Load() - before; n > 5 {
		t.Fatalf("500 notifications caused %d refreshes", n)
	}
}
