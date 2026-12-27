package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"contextcache/mcp"
)

// metaEcho answers a call with the _meta it received.
type metaEcho struct{}

func (metaEcho) Closed(*mcp.Session) {}
func (metaEcho) Handle(_ context.Context, _ *mcp.Session, method string, params json.RawMessage) (any, *mcp.Error) {
	switch method {
	case "tools/list":
		return mcp.ListToolsResult{Tools: []mcp.Tool{tool("echo", "echo")}}, nil
	case "tools/call":
		var p mcp.CallToolParams
		_ = json.Unmarshal(params, &p)
		return mcp.TextResult(string(p.Meta), false), nil
	}
	return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
}

func TestClientMetaReachesTheUpstream(t *testing.T) {
	g := New(Config{Mode: "meta"}, []*Upstream{connect(t, "u", metaEcho{})})
	front := connect(t, "gw", g)
	meta := json.RawMessage(`{"progressToken":1,"traceparent":"00-abc-01"}`)
	for _, p := range []mcp.CallToolParams{
		{Name: "u__echo", Meta: meta},
		{Name: "call_tool", Arguments: json.RawMessage(`{"name":"u__echo"}`), Meta: meta},
	} {
		raw, err := front.Client.CallTool(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		var r mcp.CallToolResult
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		if got := r.Content[0].Text; got != `{"traceparent":"00-abc-01"}` {
			t.Errorf("%s: upstream got _meta %q", p.Name, got)
		}
	}
}

// Many HTTP sessions search, load and call while the upstream's list changes
// (run with -race).
func TestManyHTTPSessionsWhileToolsChange(t *testing.T) {
	u := &changing{}
	u.set("a", "b")
	g := New(Config{Mode: "meta", Listing: "append", Budget: 10000}, []*Upstream{connect(t, "u", u)})
	srv := httptest.NewServer(mcp.NewHTTPHandler(g, nil, mcp.DefaultHTTPOptions))
	defer srv.Close()
	post := func(sid, method, params string) (string, string) {
		req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		req.Header.Set("Mcp-Session-Id", sid)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return "", ""
		}
		defer func() { _ = resp.Body.Close() }()
		var m mcp.Message
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil || m.Error != nil {
			t.Error(method, err, m.Error)
		}
		return resp.Header.Get("Mcp-Session-Id"), string(m.Result)
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sid, _ := post("", "initialize", `{}`)
			u.peer.Load().Notify("notifications/tools/list_changed", struct{}{})
			post(sid, "tools/call", `{"name":"search_tools","arguments":{"query":"a"}}`)
			post(sid, "tools/call", `{"name":"load_tool","arguments":{"name":"u__a"}}`)
			if _, got := post(sid, "tools/call", `{"name":"u__a"}`); !strings.Contains(got, "ran a") {
				t.Error("call:", got)
			}
			if _, got := post(sid, "tools/list", `{}`); !strings.Contains(got, "u__a") {
				t.Error("list:", got)
			}
		}()
	}
	wg.Wait()
}
