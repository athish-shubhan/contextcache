package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"contextcache/mcp"
)

const richResult = `{"content":[{"type":"text","text":""},{"type":"image","data":"aGk=","mimeType":"image/png"},` +
	`{"type":"resource","resource":{"uri":"file:///a","text":"body"}},{"type":"resource_link","uri":"file:///b","name":"b"}],` +
	`"structuredContent":{"n":1},"_meta":{"trace":"x"}}`

const richTool = `{"name":"rich","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},` +
	`"annotations":{"readOnlyHint":true,"destructiveHint":false},"icons":[{"src":"https://example.com/i.png"}],"_meta":{"k":"v"}}`

type rawUpstream struct{}

func (rawUpstream) Closed(*mcp.Session) {}
func (rawUpstream) Handle(_ context.Context, _ *mcp.Session, method string, _ json.RawMessage) (any, *mcp.Error) {
	switch method {
	case "tools/list":
		return json.RawMessage(`{"tools":[` + richTool + `]}`), nil
	case "tools/call":
		return json.RawMessage(richResult), nil
	}
	return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
}

// connect serves h over pipes and returns it as an upstream.
func connect(t *testing.T, name string, h mcp.Handler) *Upstream {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	go func() { _ = mcp.ServeStdio(context.Background(), sr, sw, h, name) }()
	t.Cleanup(func() { _ = cw.Close() })
	c := mcp.NewClient(cr, cw)
	if err := c.Initialize(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &Upstream{Name: name, Client: c, Tools: tools}
}

func sameJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var g, w any
	if json.Unmarshal(got, &g) != nil || json.Unmarshal(want, &w) != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestResultsAndToolDefinitionsPassThrough(t *testing.T) {
	g := New(Config{Mode: "all"}, []*Upstream{connect(t, "u", rawUpstream{})})
	front := connect(t, "gw", g) // the client's side of the gateway
	listed, _ := json.Marshal(front.Tools[0])
	sameJSON(t, listed, []byte(strings.Replace(richTool, `"rich"`, `"u__rich"`, 1)))
	res, err := front.Client.CallTool(t.Context(), mcp.CallToolParams{Name: "u__rich"})
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, res, []byte(richResult))
}

// hangs reports when the gateway's cancel arrives.
type hangs struct{ started, cancelled chan struct{} }

func (hangs) Closed(*mcp.Session) {}
func (h hangs) Handle(ctx context.Context, _ *mcp.Session, method string, _ json.RawMessage) (any, *mcp.Error) {
	switch method {
	case "tools/list":
		return mcp.ListToolsResult{Tools: []mcp.Tool{tool("hang", "never answers")}}, nil
	case "tools/call":
		close(h.started)
		select {
		case <-ctx.Done():
			close(h.cancelled)
		case <-time.After(10 * time.Second):
		}
	}
	return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
}

func TestClientCancelReachesTheUpstream(t *testing.T) {
	h := hangs{make(chan struct{}), make(chan struct{})}
	g := New(Config{Mode: "all", CallTimeout: time.Minute}, []*Upstream{connect(t, "u", h)})
	front := connect(t, "gw", g)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-h.started; cancel() }()
	_, _ = front.Client.CallTool(ctx, mcp.CallToolParams{Name: "u__hang"})
	select {
	case <-h.cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream was not told")
	}
}

func TestListChangedIsAdvertisedOnlyWhereItCanHappen(t *testing.T) {
	for _, c := range []struct {
		mode, listing string
		notify, want  bool
	}{
		{"all", "fixed", true, true}, {"all", "fixed", false, false},
		{"meta", "fixed", true, false}, {"meta", "fixed", false, false},
		{"meta", "append", true, true}, {"meta", "append", false, false},
		{"meta", "evict", true, true}, {"meta", "evict", false, false},
	} {
		g := New(Config{Mode: c.mode, Listing: c.listing}, nil)
		s := &mcp.Session{}
		if c.notify {
			s.Notify = func(string, any) {}
		}
		res, _ := g.Handle(t.Context(), s, "initialize", nil)
		got := res.(mcp.InitializeResult).Capabilities["tools"].(map[string]any)["listChanged"]
		if got != c.want {
			t.Errorf("%+v: listChanged %v", c, got)
		}
	}
}

func TestHTTPSessionsAdvertiseNoListChanged(t *testing.T) {
	srv := httptest.NewServer(mcp.NewHTTPHandler(New(Config{Mode: "all"}, nil), nil, mcp.DefaultHTTPOptions))
	defer srv.Close()
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), `"listChanged":false`) {
		t.Fatalf("%s", b)
	}
}

func TestFixedListingSendsNothingOnUpstreamChange(t *testing.T) {
	u := &upstreamServer{tools: []mcp.Tool{tool("a", "a")}}
	up := startUpstream(t, "u", u)
	g := New(Config{Mode: "meta", Listing: "fixed"}, []*Upstream{up})
	var n notes
	if _, e := g.Handle(t.Context(), n.session("s", ""), "initialize", nil); e != nil {
		t.Fatal(e)
	}
	g.refresh(up)
	if n.count() != 0 {
		t.Fatalf("%d notifications for a list that cannot change", n.count())
	}
}

func TestToolChangeBeforeNewIsNotLost(t *testing.T) {
	u := &changing{}
	u.set("old")
	up := connect(t, "u", u)
	u.set("old", "added")
	u.peer.Load().Notify("notifications/tools/list_changed", struct{}{})
	// the reply to this follows the notification on the pipe, so the client has read it
	if _, err := up.Client.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	g := New(Config{Mode: "all"}, []*Upstream{up})
	for end := time.Now().Add(3 * time.Second); g.NameOf("u", "added") == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the new tool never appeared")
		}
	}
}

func TestRefusedCallsAreTraced(t *testing.T) {
	var trace bytes.Buffer
	g, _ := newTestGateway(t, Config{Mode: "meta", Tenants: map[string][]string{"acme": {"weather"}}, Trace: &trace})
	s := (&notes{}).session("s", "acme")
	for _, c := range []struct{ tool, via string }{{"finance__get_stock_price", "call_tool"}, {"nope", "load_tool"}} {
		trace.Reset()
		if r, e := call(t, g, s, c.via, map[string]any{"name": c.tool}); e != nil || !r.IsError {
			t.Fatalf("%s: %+v %v", c.via, r, e)
		}
		got := trace.String()
		if strings.Count(got, "\n") != 1 || !strings.Contains(got, `"ok":false`) || !strings.Contains(got, c.tool) {
			t.Errorf("%s trace: %q", c.via, got)
		}
	}
}

// initialize writes the session state that the next request reads (run with -race).
func TestInitializeFinishesBeforeTheNextRequest(t *testing.T) {
	g := New(Config{Mode: "meta", Listing: "append", Budget: 100}, nil)
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"
	for range 50 {
		if err := mcp.ServeStdio(t.Context(), strings.NewReader(in), io.Discard, g, "s"); err != nil {
			t.Fatal(err)
		}
	}
}
