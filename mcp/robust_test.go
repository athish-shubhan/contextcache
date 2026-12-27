package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rawServer gives the test the server's end of a client's pipes.
func rawServer(t *testing.T) (*Client, *bufio.Scanner, io.Writer) {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	c := NewClient(cr, cw)
	t.Cleanup(func() { _ = sr.Close(); _ = sw.Close(); _ = c.Close() })
	return c, bufio.NewScanner(sr), sw
}

func next(t *testing.T, sc *bufio.Scanner) (m Message) {
	t.Helper()
	if !sc.Scan() {
		t.Fatal("no message")
	}
	if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestClientAnswersPingAndCancelsOnTimeout(t *testing.T) {
	c, in, out := rawServer(t)
	_, _ = io.WriteString(out, `{"jsonrpc":"2.0","id":7,"method":"ping"}`+"\n")
	if m := next(t, in); string(m.ID) != "7" || m.Error != nil || string(m.Result) != "{}" {
		t.Fatalf("ping reply: %+v", m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- c.Call(ctx, "tools/call", map[string]string{"name": "slow"}, nil) }()
	req := next(t, in)
	if err := <-errc; err == nil {
		t.Fatal("the call should time out")
	}
	m := next(t, in)
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if m.Method != "notifications/cancelled" || string(p.RequestID) != string(req.ID) {
		t.Fatalf("after a timeout: %+v", m)
	}
}

// Nobody reads the server's stdin, so the write itself blocks.
func TestStuckServerDoesNotOutliveTheTimeout(t *testing.T) {
	c, _, _ := rawServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.Call(ctx, "tools/call", map[string]string{"name": "x"}, nil); err == nil {
		t.Fatal("expected a timeout")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestHTTPRefusesForeignOriginsAndUnknownVersions(t *testing.T) {
	srv := httptest.NewServer(NewHTTPHandler(echo{}, nil, HTTPOptions{Origins: []string{"http://localhost:3000"}}))
	defer srv.Close()
	for _, c := range []struct {
		header, value string
		want          int
	}{{"Origin", "https://evil.example", 403}, {"Origin", "null", 403}, {"Origin", "http://localhost:3000", 200},
		{"MCP-Protocol-Version", "1999-01-01", 400}, {"MCP-Protocol-Version", Versions[0], 200}} {
		req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(initMsg))
		req.Header.Set(c.header, c.value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: %s -> %d, want %d", c.header, c.value, resp.StatusCode, c.want)
		}
	}
}

func TestOneTenantCannotTakeEverySession(t *testing.T) {
	auth := func(tok string) (string, bool) { return tok, true }
	srv := httptest.NewServer(NewHTTPHandler(echo{}, auth, HTTPOptions{MaxSessions: 10, MaxPerTenant: 2}))
	defer srv.Close()
	for i, want := range []int{200, 200, 503} {
		if got := post(t, srv.URL, "greedy", "", initMsg).StatusCode; got != want {
			t.Fatalf("session %d: %d, want %d", i+1, got, want)
		}
	}
	if got := post(t, srv.URL, "other", "", initMsg).StatusCode; got != 200 {
		t.Fatalf("other tenant: %d", got)
	}
}
