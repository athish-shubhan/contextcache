package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"

	"contextcache/catalog"
	"contextcache/gateway"
	"contextcache/mcp"
	"contextcache/tokens"
)

// promptCacheBench prices the gateway's listing policies the way a provider
// bills them. A prompt is tools, then system prompt, then conversation, and
// a provider's cache matches a prefix. So a change to the tool list makes
// everything after the changed tool new again: the rest of the tools, the
// system prompt and the whole conversation.
//
// A provider also forgets an unused prefix (Anthropic: 5 minutes by default,
// renewed on use). A session starts with tools and system prompt warm, and
// idleShares is the chance that a turn starts after the cache expired, so its
// first request is all new. Those draws have their own random stream, so
// every share sees the same workload.
//
// Each policy runs the same sessions against a real gateway, and every
// message is counted from the gateway's real replies. The agent is ideal: it
// searches only for a tool it has not seen in this session, loads the right
// one if the search found it, and calls it. No model is involved.

type price struct {
	Read  float64 `json:"cache_read"`
	Write float64 `json:"cache_write"`
}

type pcRow struct {
	Workload string `json:"workload"`
	Policy   string `json:"policy"`
	Budget   int    `json:"budget_tokens"`
	Seed     uint64 `json:"seed"`
	// per turn, in tokens at the full input price; Billed* without a share are warm (no expiry)
	Billed     float64   `json:"billed_per_turn"`
	BilledLo   float64   `json:"billed_per_turn_cheaper_reads"`
	BilledLow  float64   `json:"billed_per_turn_reads_0025"`
	BilledIdle []float64 `json:"billed_per_turn_by_idle_share"`
	BilledMiss float64   `json:"billed_per_turn_every_request_misses"`
	Uncached   float64   `json:"tokens_sent_per_turn"`
	ToolToks   float64   `json:"mean_tool_list_tokens"`
	Changes    float64   `json:"list_changes_per_session"`
	NotFound   float64   `json:"tool_not_in_search_result"`
}

// memoryUpstream serves catalog tools over in-memory pipes.
type memoryUpstream struct{ tools []mcp.Tool }

func (u *memoryUpstream) Closed(*mcp.Session) {}
func (u *memoryUpstream) Handle(_ context.Context, _ *mcp.Session, method string, _ json.RawMessage) (any, *mcp.Error) {
	switch method {
	case "initialize":
		return mcp.InitializeResult{ProtocolVersion: mcp.Versions[0]}, nil
	case "tools/list":
		return mcp.ListToolsResult{Tools: u.tools}, nil
	case "tools/call":
		return mcp.TextResult("ok", false), nil
	}
	return nil, &mcp.Error{Code: mcp.MethodNotFound, Message: method}
}

func connect(name string, u *memoryUpstream) (*gateway.Upstream, error) {
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	go func() { _ = mcp.ServeStdio(context.Background(), sr, sw, u, name) }()
	c := mcp.NewClient(cr, cw)
	if err := c.Initialize(context.Background(), "bench"); err != nil {
		return nil, err
	}
	tools, err := c.ListTools(context.Background())
	return &gateway.Upstream{Name: name, Client: c, Tools: tools}, err
}

type counter map[string]int

func (c counter) of(s string) int {
	n, ok := c[s]
	if !ok {
		n = tokens.Count(s)
		c[s] = n
	}
	return n
}

// prompt is what the model was last sent, enough to find the cached prefix.
type prompt struct {
	tools []string // JSON of each listed tool
	after int      // tokens of system prompt and conversation
}

type bill struct{ cached, fresh int }

var idleShares = []float64{0, 0.2, 0.4, 0.6, 0.8, 1}

// bills holds one bill per idle share. u is the turn's draw: the turn starts
// after expiry in every share above it.
type bills []bill

func (bs bills) send(u float64, first bool, prev, now prompt, count counter) {
	var hit bill
	hit.send(prev, now, count)
	for i, share := range idleShares {
		if first && u < share {
			bs[i].fresh += hit.cached + hit.fresh
		} else {
			bs[i].cached += hit.cached
			bs[i].fresh += hit.fresh
		}
	}
}

// send adds one model request to the bill and returns the new prompt.
func (b *bill) send(prev, now prompt, count counter) {
	same := 0
	for same < len(prev.tools) && same < len(now.tools) && prev.tools[same] == now.tools[same] {
		same++
	}
	for i, t := range now.tools {
		if i < same {
			b.cached += count.of(t)
		} else {
			b.fresh += count.of(t)
		}
	}
	if same == len(prev.tools) && same == len(now.tools) {
		b.cached += prev.after
		b.fresh += now.after - prev.after
	} else {
		b.fresh += now.after
	}
}

func promptCacheBench(args []string) error {
	fs := flag.NewFlagSet("promptcache", flag.ExitOnError)
	catPath := fs.String("catalog", "data/catalog.json", "catalog")
	out := fs.String("out", "results/promptcache.json", "output")
	seeds := fs.Int("seeds", 10, "seeds")
	sessions := fs.Int("sessions", 20, "sessions per seed")
	turns := fs.Int("turns", 50, "turns per session")
	system := fs.Int("system", 2000, "tokens of the system prompt")
	result := fs.Int("result", 300, "tokens of one tool result")
	answer := fs.Int("answer", 150, "tokens the model writes to the user per turn")
	argTokens := fs.Int("args", 60, "tokens the model writes per tool call")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// read from platform.claude.com, "Prompt caching", 25 Dec 2026; check the current list
	hi, lo, low := price{0.10, 1.25}, price{0.05, 1.25}, price{0.025, 1.25}
	c, err := catalog.Load(*catPath)
	if err != nil {
		return err
	}
	const farms = 10
	var ups []*gateway.Upstream
	for i := 0; i < farms; i++ {
		u := &memoryUpstream{}
		for j := i; j < len(c.Tools); j += farms {
			t := &c.Tools[j]
			u.tools = append(u.tools, mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
		}
		up, err := connect(fmt.Sprintf("farm%d", i), u)
		if err != nil {
			return err
		}
		ups = append(ups, up)
	}
	count := counter{}
	names := gateway.New(gateway.Config{Mode: "all", Count: count.of}, ups)
	gwName := map[string]string{} // catalog name -> gateway name
	for i, t := range c.Tools {
		gwName[t.Name] = names.NameOf(fmt.Sprintf("farm%d", i%farms), t.Name)
	}
	byTool := map[string][]catalog.Query{}
	for _, q := range c.Queries {
		if q.Tool != "" {
			byTool[q.Tool] = append(byTool[q.Tool], q)
		}
	}
	var pool []string
	for t := range byTool {
		if gwName[t] == "" {
			return fmt.Errorf("no gateway name for %s", t)
		}
		pool = append(pool, t)
	}
	sort.Strings(pool)

	type policy struct {
		name   string
		cfg    gateway.Config
		budget int
	}
	policies := []policy{{"all tools listed", gateway.Config{Mode: "all"}, 0}, {"fixed", gateway.Config{Mode: "meta", Listing: "fixed"}, 0}}
	for _, b := range []int{1000, 4000, 8000} {
		policies = append(policies, policy{"append", gateway.Config{Mode: "meta", Listing: "append"}, b}, policy{"evict", gateway.Config{Mode: "meta", Listing: "evict"}, b})
	}
	// The first version's cache as it was: Caffeine's 1% window, which holds almost no tool.
	for _, b := range []int{1000, 4000} {
		policies = append(policies, policy{"evict, 1% window", gateway.Config{Mode: "meta", Listing: "evict", Window: 0.01}, b})
	}
	workloads := []struct {
		name string
		zipf float64
	}{{"focused", 1.5}, {"broad", 1.0}}

	searchReply := map[string]string{}
	var rows []pcRow
	for _, w := range workloads {
		for _, p := range policies {
			p.cfg.Budget, p.cfg.Count, p.cfg.PageSize = p.budget, count.of, 1<<20
			g := gateway.New(p.cfg, ups)
			for seed := uint64(1); seed <= uint64(*seeds); seed++ {
				r := rand.New(rand.NewPCG(seed, 77))
				idle := rand.New(rand.NewPCG(seed, 99))
				bs := make(bills, len(idleShares))
				changes, missed, requests, toolToks := 0, 0, 0, 0
				for s := 0; s < *sessions; s++ {
					rank := append([]string(nil), pool...)
					r.Shuffle(len(rank), func(i, j int) { rank[i], rank[j] = rank[j], rank[i] })
					pickTool := zipfPicker(len(rank), w.zipf)
					stale := false
					sess := &mcp.Session{ID: "s", Notify: func(string, any) { stale = true; changes++ }}
					if _, e := g.Handle(context.Background(), sess, "initialize", nil); e != nil {
						return e
					}
					tools, err := list(g, sess)
					if err != nil {
						return err
					}
					now := prompt{tools: jsonOf(tools), after: *system}
					prev := now // warm: an earlier session sent the same tools and system prompt
					var u float64
					first := false
					seen := map[string]bool{}
					// one model request: send the prompt, then add what the model wrote and what came back
					ask := func(wrote, back int) error {
						bs.send(u, first, prev, now, count)
						first = false
						requests++
						for _, t := range now.tools {
							toolToks += count.of(t)
						}
						prev = now
						now.after += wrote + back
						if stale {
							stale = false
							tools, err := list(g, sess)
							if err != nil {
								return err
							}
							now.tools = jsonOf(tools)
						}
						return nil
					}
					call := func(name string, args any) (string, error) {
						a, _ := json.Marshal(args)
						pj, _ := json.Marshal(mcp.CallToolParams{Name: name, Arguments: a})
						res, e := g.Handle(context.Background(), sess, "tools/call", pj)
						if e != nil {
							return "", e
						}
						// proxied results are raw JSON, the gateway's own are structs
						var r mcp.CallToolResult
						b, err := json.Marshal(res)
						if err == nil {
							err = json.Unmarshal(b, &r)
						}
						if err != nil {
							return "", err
						}
						return r.Content[0].Text, nil
					}
					for t := 0; t < *turns; t++ {
						u, first = idle.Float64(), true
						need := rank[pickTool(r)]
						qs := byTool[need]
						q := qs[r.IntN(len(qs))]
						name := gwName[need]
						now.after += count.of(q.Text)
						if p.cfg.Mode == "meta" && !seen[name] {
							reply, ok := searchReply[q.Text]
							if !ok {
								if reply, err = call("search_tools", map[string]any{"query": q.Text}); err != nil {
									return err
								}
								searchReply[q.Text] = reply
							}
							if err := ask(*argTokens, count.of(reply)); err != nil {
								return err
							}
							if !found(reply, name) {
								missed++
								if err := ask(*answer, 0); err != nil {
									return err
								}
								continue
							}
							if reply, err = call("load_tool", map[string]any{"name": name}); err != nil {
								return err
							}
							if err := ask(20, count.of(reply)); err != nil {
								return err
							}
							seen[name] = true
						}
						if _, err := call(name, map[string]any{}); err != nil {
							return err
						}
						if err := ask(*argTokens, *result); err != nil {
							return err
						}
						if err := ask(*answer, 0); err != nil {
							return err
						}
					}
					g.Closed(sess)
				}
				n := float64(*sessions * *turns)
				bl := func(b bill, x price) float64 { return (float64(b.cached)*x.Read + float64(b.fresh)*x.Write) / n }
				var byIdle []float64
				for _, b := range bs {
					byIdle = append(byIdle, bl(b, hi))
				}
				b := bs[0]
				sent := float64(b.cached+b.fresh) / n
				rows = append(rows, pcRow{Workload: w.name, Policy: p.name, Budget: p.budget, Seed: seed, Billed: bl(b, hi), BilledLo: bl(b, lo),
					BilledLow: bl(b, low), BilledIdle: byIdle, BilledMiss: sent * hi.Write, Uncached: sent, ToolToks: float64(toolToks) / float64(requests),
					Changes: float64(changes) / float64(*sessions), NotFound: float64(missed) / n})
			}
			last := rows[len(rows)-1]
			log.Printf("%-8s %-17s B=%4d billed/turn %7.0f sent/turn %7.0f list %6.0f changes/session %.1f", w.name, p.name, p.budget, last.Billed, last.Uncached, last.ToolToks, last.Changes)
		}
	}
	if err := writeJSON(*out, map[string]any{"seeds": *seeds, "sessions_per_seed": *sessions, "turns_per_session": *turns, "system_tokens": *system,
		"result_tokens": *result, "answer_tokens": *answer, "args_tokens": *argTokens, "price": hi, "price_cheaper_reads": lo, "price_reads_0025": low, "idle_shares": idleShares, "rows": rows}); err != nil {
		return err
	}
	return checkMarks(rows)
}

// checkMarks holds the marks set before the run: with a warm cache, append is
// cheaper than evict at 4,000 tokens in every seed; and the gateway's default
// listing is the cheapest meta policy in both workloads at every idle share
// and when every request misses.
func checkMarks(rows []pcRow) error {
	at := map[string]float64{}
	sum := map[string][]float64{} // workload, policy, budget -> total per regime
	for _, r := range rows {
		at[fmt.Sprint(r.Workload, r.Policy, r.Budget, r.Seed)] = r.Billed
		if r.Policy == "all tools listed" {
			continue
		}
		k := r.Workload + "|" + r.Policy + "|" + fmt.Sprint(r.Budget)
		regimes := append(slices.Clone(r.BilledIdle), r.BilledMiss)
		if sum[k] == nil {
			sum[k] = make([]float64, len(regimes))
		}
		for i, v := range regimes {
			sum[k][i] += v
		}
	}
	for _, r := range rows {
		if r.Policy == "append" && r.Budget == 4000 && r.Billed >= at[fmt.Sprint(r.Workload, "evict", 4000, r.Seed)] {
			return fmt.Errorf("mark missed: append %.0f is not cheaper than evict, %s seed %d", r.Billed, r.Workload, r.Seed)
		}
	}
	for k, totals := range sum {
		w, _, _ := strings.Cut(k, "|")
		for i, v := range totals {
			if def := sum[w+"|"+gateway.DefaultListing+"|0"]; def == nil || v < def[i] {
				return fmt.Errorf("mark missed: %s is cheaper than %s in regime %d", k, gateway.DefaultListing, i)
			}
		}
	}
	return nil
}

func zipfPicker(n int, s float64) func(*rand.Rand) int {
	cum := make([]float64, n)
	acc := 0.0
	for i := range cum {
		acc += 1 / math.Pow(float64(i+1), s)
		cum[i] = acc
	}
	return func(r *rand.Rand) int { return min(sort.SearchFloat64s(cum, r.Float64()*acc), n-1) }
}

func list(g *gateway.Gateway, s *mcp.Session) ([]mcp.Tool, error) {
	res, e := g.Handle(context.Background(), s, "tools/list", nil)
	if e != nil {
		return nil, e
	}
	l := res.(mcp.ListToolsResult)
	if l.NextCursor != "" {
		return nil, errors.New("tool list did not fit one page")
	}
	return l.Tools, nil
}

func jsonOf(tools []mcp.Tool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		b, _ := json.Marshal(t)
		out[i] = string(b)
	}
	return out
}

func found(reply, name string) bool {
	var r struct {
		Results []struct {
			Name string `json:"name"`
		} `json:"results"`
	}
	_ = json.Unmarshal([]byte(reply), &r)
	for _, h := range r.Results {
		if h.Name == name {
			return true
		}
	}
	return false
}
