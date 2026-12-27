package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// waits blocks every tools/call until its context ends.
type waits struct{ started, cancelled chan struct{} }

func (waits) Closed(*Session) {}
func (w waits) Handle(ctx context.Context, _ *Session, method string, _ json.RawMessage) (any, *Error) {
	if method == "tools/call" {
		w.started <- struct{}{}
		select {
		case <-ctx.Done():
			w.cancelled <- struct{}{}
		case <-time.After(5 * time.Second):
		}
	}
	return nil, nil
}

func newWaits() waits { return waits{make(chan struct{}, 1), make(chan struct{}, 1)} }

func await(t *testing.T, what string, c chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out: " + what)
	}
}

const (
	callMsg   = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"x"}}`
	cancelMsg = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`
)

func TestStdioCancelStopsTheRequestAndSendsNoResponse(t *testing.T) {
	w := newWaits()
	r, in := io.Pipe()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() { _ = ServeStdio(context.Background(), r, &out, w, "s"); close(done) }()
	_, _ = io.WriteString(in, callMsg+"\n")
	await(t, "start", w.started)
	_, _ = io.WriteString(in, cancelMsg+"\n")
	await(t, "cancel", w.cancelled)
	_ = in.Close()
	<-done
	if out.Len() != 0 {
		t.Fatalf("a cancelled request was answered: %s", out.String())
	}
}

func TestHTTPCancelStopsTheRequest(t *testing.T) {
	w := newWaits()
	srv := httptest.NewServer(HTTPHandler(w, nil))
	defer srv.Close()
	sid := post(t, srv.URL, "", "", initMsg).Header.Get("Mcp-Session-Id")
	done := make(chan struct{})
	go func() { post(t, srv.URL, "", sid, callMsg); close(done) }()
	await(t, "start", w.started)
	post(t, srv.URL, "", sid, cancelMsg)
	await(t, "cancel", w.cancelled)
	await(t, "response", done)
}

// A server that exits right after replying must not turn the reply into an error.
func TestReplyWinsOverClosedConnection(t *testing.T) {
	c := NewClient(strings.NewReader(""), discard{})
	<-c.done
	for i := 0; i < 1000; i++ {
		ch := make(chan Message, 1)
		ch <- Message{Result: json.RawMessage(`{}`)}
		if _, err := c.wait(context.Background(), ch); err != nil {
			t.Fatalf("try %d: %v", i, err)
		}
	}
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) Close() error                { return nil }

func TestCloseKillsAChildThatIgnoresStdin(t *testing.T) {
	c, err := StartStdio("sleep", "60")
	if err != nil {
		t.Skip(err)
	}
	start := time.Now()
	_ = c.Close()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Close took %v", d)
	}
}

func TestNoVersionThatRequiresBatches(t *testing.T) {
	if v := Negotiate("2025-03-26"); v != Versions[0] {
		t.Fatalf("negotiated %s", v)
	}
}
