package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"contextcache/mcp"
)

// TestMain lets the test binary play an upstream: "good" speaks MCP, "silent"
// reads and never answers.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "good":
			_ = mcp.ServeStdio(context.Background(), os.Stdin, os.Stdout, oneTool{}, "good")
			return
		case "silent":
			_, _ = io.Copy(io.Discard, os.Stdin)
			return
		}
	}
	os.Exit(m.Run())
}

type oneTool struct{}

func (oneTool) Closed(*mcp.Session) {}
func (oneTool) Handle(_ context.Context, _ *mcp.Session, method string, _ json.RawMessage) (any, *mcp.Error) {
	if method == "tools/list" {
		return mcp.ListToolsResult{Tools: []mcp.Tool{{Name: "t", InputSchema: json.RawMessage(`{}`)}}}, nil
	}
	return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
}

func TestStartLeavesOutDeadUpstreams(t *testing.T) {
	self := os.Args[0]
	began := time.Now()
	ups := start([]spec{{"silent", []string{self, "silent"}}, {"missing", []string{"/no/such/binary"}},
		{"good", []string{self, "good"}}}, 2*time.Second)
	if len(ups) != 1 || ups[0].Name != "good" || len(ups[0].Tools) != 1 {
		t.Fatalf("started %+v", ups)
	}
	_ = ups[0].Client.Close()
	if d := time.Since(began); d > 10*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestCheckTenants(t *testing.T) {
	specs := []spec{{name: "farm0"}}
	ok := map[string][]string{"acme": {"farm0"}}
	if err := checkTenants(ok, ":8090", specs); err != nil {
		t.Fatal(err)
	}
	if checkTenants(ok, "", specs) == nil {
		t.Error("-tenants without -http accepted")
	}
	if checkTenants(map[string][]string{"acme": {"farm9"}}, ":8090", specs) == nil {
		t.Error("unknown upstream accepted")
	}
}

func TestTraceSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	for _, line := range []string{"first\n", "second\n"} {
		f, err := openTrace(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(line)
		_ = f.Close()
	}
	if b, _ := os.ReadFile(path); string(b) != "first\nsecond\n" {
		t.Fatalf("%q", b)
	}
}
