// Command ccgw is the ContextCache MCP gateway. It starts or connects to
// upstream MCP servers over stdio and serves clients over stdio or
// Streamable HTTP (JSON response mode).
//
//	ccgw -farms 10 -catalog data/catalog.json -mode meta           # stdio
//	ccgw -farms 10 -http 127.0.0.1:8090 -tenants 'tokA=acme:farm0,farm1'
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"contextcache/gateway"
	"contextcache/mcp"
	"contextcache/tokens"
)

type spec struct {
	name string
	argv []string
}

// start connects every upstream at once. One that fails, or does not answer
// within timeout, is logged and left out; it is not retried. The rest keep the
// order they were given in.
func start(specs []spec, timeout time.Duration) []*gateway.Upstream {
	all := make([]*gateway.Upstream, len(specs))
	var wg sync.WaitGroup
	for i, s := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, err := connect(s, timeout)
			if err != nil {
				log.Printf("upstream %s left out: %v", s.name, err)
				return
			}
			all[i] = u
		}()
	}
	wg.Wait()
	return slices.DeleteFunc(all, func(u *gateway.Upstream) bool { return u == nil })
}

func connect(s spec, timeout time.Duration) (*gateway.Upstream, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := mcp.StartStdio(s.argv[0], s.argv[1:]...)
	if err != nil {
		return nil, err
	}
	err = c.Initialize(ctx, "contextcache-gateway")
	var tools []mcp.Tool
	if err == nil {
		tools, err = c.ListTools(ctx)
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return &gateway.Upstream{Name: s.name, Client: c, Tools: tools}, nil
}

// checkTenants refuses flags that would give a gateway showing no tools
// without saying why.
func checkTenants(allowed map[string][]string, httpAddr string, specs []spec) error {
	if httpAddr == "" {
		return errors.New("-tenants needs -http: stdio has no bearer token")
	}
	for tenant, ups := range allowed {
		for _, u := range ups {
			if !slices.ContainsFunc(specs, func(s spec) bool { return s.name == u }) {
				return fmt.Errorf("-tenants: tenant %q names unknown upstream %q", tenant, u)
			}
		}
	}
	return nil
}

// openTrace appends, so a restart keeps the earlier lines.
func openTrace(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

func main() {
	farms := flag.Int("farms", 4, "start this many toolfarm upstreams")
	farmBin := flag.String("farm-bin", "bin/toolfarm", "toolfarm binary")
	cat := flag.String("catalog", "data/catalog.json", "catalog for the toolfarms")
	limit := flag.Int("limit", 0, "catalog tools to serve (0 = all)")
	upArg := flag.String("upstream", "", "extra upstreams: name=command arg arg;name2=...")
	mode := flag.String("mode", "meta", "all | meta")
	listing := flag.String("listing", gateway.DefaultListing, "meta mode: fixed | append | evict (which loaded tools tools/list shows)")
	origins := flag.String("origins", "", "browser origins allowed over HTTP, comma separated (default: none)")
	budget := flag.Int("budget", 4000, "tokens of loaded tools listed per session (append and evict)")
	httpAddr := flag.String("http", "", "serve Streamable HTTP here instead of stdio")
	tenants := flag.String("tenants", "", "token=tenant:up1,up2;token2=... (needs -http)")
	trace := flag.String("trace", "", "write one JSON line per tool call here")
	callTimeout := flag.Duration("call-timeout", 60*time.Second, "limit on each upstream tools/call (0 = none)")
	startTimeout := flag.Duration("start-timeout", 30*time.Second, "limit on starting each upstream; one that misses it is left out")
	flag.Parse()
	log.SetOutput(os.Stderr)

	var specs []spec
	for i := 0; i < *farms; i++ {
		specs = append(specs, spec{fmt.Sprintf("farm%d", i), []string{*farmBin, "-catalog", *cat, "-server", fmt.Sprint(i), "-of", fmt.Sprint(*farms), "-limit", fmt.Sprint(*limit)}})
	}
	for _, u := range strings.Split(*upArg, ";") {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		name, cmd, _ := strings.Cut(u, "=")
		specs = append(specs, spec{name, strings.Fields(cmd)})
	}
	taken := map[string]bool{}
	for _, s := range specs {
		if s.name == "" || len(s.argv) == 0 || taken[s.name] {
			log.Fatalf("-upstream: %q needs a name of its own and a command", s.name)
		}
		taken[s.name] = true
	}
	if *mode != "all" && *mode != "meta" {
		log.Fatalf("unknown -mode %q (want all or meta)", *mode)
	}
	if *listing != "fixed" && *listing != "append" && *listing != "evict" {
		log.Fatalf("unknown -listing %q (want fixed, append or evict)", *listing)
	}
	var toks map[string]string
	var allowed map[string][]string
	if *tenants != "" {
		var err error
		if toks, allowed, err = parseTenants(*tenants); err == nil {
			err = checkTenants(allowed, *httpAddr, specs)
		}
		if err != nil {
			log.Fatal(err)
		}
	}
	ups := start(specs, *startTimeout)
	if len(ups) == 0 {
		log.Fatal("no upstream started")
	}
	cfg := gateway.Config{Mode: *mode, Listing: *listing, Budget: *budget, Count: tokens.Count, CallTimeout: *callTimeout}
	if *trace != "" {
		f, err := openTrace(*trace)
		if err != nil {
			log.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		cfg.Trace = f
	}
	var auth func(string) (string, bool)
	if allowed != nil {
		cfg.Tenants = allowed
		auth = func(tok string) (string, bool) { t, ok := toks[tok]; return t, ok }
	}
	g := gateway.New(cfg, ups)
	log.Printf("gateway: %d upstreams, %d tools, mode %s", len(ups), g.ToolCount(), *mode)
	if *httpAddr != "" {
		o := mcp.DefaultHTTPOptions
		o.Origins = strings.FieldsFunc(*origins, func(r rune) bool { return r == ',' || r == ' ' })
		if auth == nil {
			log.Printf("no -tenants: anyone who can reach %s can call every tool", *httpAddr)
		}
		srv := &http.Server{Addr: *httpAddr, Handler: mcp.NewHTTPHandler(g, auth, o), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		log.Fatal(srv.ListenAndServe())
	}
	if err := mcp.ServeStdio(context.Background(), os.Stdin, os.Stdout, g, "stdio"); err != nil {
		log.Fatal(err)
	}
}

// parseTenants reads "token=tenant:up1,up2;token2=tenant2:up3". It returns
// token -> tenant and tenant -> allowed upstreams. Empty entries (a trailing
// ";") are skipped; an entry without a token, a tenant or an upstream is an
// error, so a typo cannot authorise requests that carry no token at all.
func parseTenants(spec string) (map[string]string, map[string][]string, error) {
	toks := map[string]string{}
	allowed := map[string][]string{}
	for i, t := range strings.Split(spec, ";") {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		tok, rest, ok1 := strings.Cut(t, "=")
		ten, us, ok2 := strings.Cut(rest, ":")
		tok, ten = strings.TrimSpace(tok), strings.TrimSpace(ten)
		if !ok1 || !ok2 || tok == "" || ten == "" {
			// the entry may hold a token, so report its position, not its text
			return nil, nil, fmt.Errorf("-tenants: entry %d is malformed (want token=tenant:up1,up2)", i+1)
		}
		if _, dup := toks[tok]; dup {
			return nil, nil, fmt.Errorf("-tenants: token for %q given twice", ten)
		}
		var ups []string
		for _, u := range strings.Split(us, ",") {
			if u = strings.TrimSpace(u); u != "" {
				ups = append(ups, u)
			}
		}
		if len(ups) == 0 {
			return nil, nil, fmt.Errorf("-tenants: tenant %q has no upstreams", ten)
		}
		toks[tok] = ten
		allowed[ten] = append(allowed[ten], ups...)
	}
	if len(toks) == 0 {
		return nil, nil, fmt.Errorf("-tenants: no entries in %q", spec)
	}
	return toks, allowed, nil
}
