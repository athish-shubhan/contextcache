package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
)

func saved(t *testing.T) (readme string, rows []pcRow) {
	t.Helper()
	md, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../results/promptcache.json")
	if err != nil {
		t.Fatal(err)
	}
	var r struct{ Rows []pcRow }
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return string(md), r.Rows
}

// means averages one figure over the seeds, per workload and policy.
func means(rows []pcRow, f func(pcRow) float64) map[[2]string]float64 {
	sum, n := map[[2]string]float64{}, map[[2]string]float64{}
	for _, r := range rows {
		k := [2]string{r.Workload, fmt.Sprint(r.Policy, " ", r.Budget)}
		sum[k] += f(r)
		n[k]++
	}
	for k := range sum {
		sum[k] /= n[k]
	}
	return sum
}

func TestREADMELeadRangesMatchTheResults(t *testing.T) {
	readme, rows := saved(t)
	for price, f := range map[string]func(pcRow) float64{
		"0.10":  func(r pcRow) float64 { return r.Billed },
		"0.05":  func(r pcRow) float64 { return r.BilledLo },
		"0.025": func(r pcRow) float64 { return r.BilledLow },
	} {
		m := means(rows, f)
		lo, hi := math.Inf(1), 0.0
		for k, v := range m {
			if k[1] != "fixed 0" && k[1] != "all tools listed 0" {
				x := v / m[[2]string{k[0], "fixed 0"}]
				lo, hi = min(lo, x), max(hi, x)
			}
		}
		if want := fmt.Sprintf("| %s | %.2f to %.2f times |", price, lo, hi); !strings.Contains(readme, want) {
			t.Errorf("README lacks %q", want)
		}
	}
}

// When every request misses, the listing policies differ from fixed only by
// the schemas they send twice: the extra tokens sent per extra listed tool
// token is the number of requests per turn, the same for every policy.
func TestExtraTokensAreTheListSentAgain(t *testing.T) {
	_, rows := saved(t)
	sent := means(rows, func(r pcRow) float64 { return r.Uncached })
	list := means(rows, func(r pcRow) float64 { return r.ToolToks })
	per := map[string][]float64{}
	for k := range sent {
		if f := [2]string{k[0], "fixed 0"}; k != f && k[1] != "all tools listed 0" {
			per[k[0]] = append(per[k[0]], (sent[k]-sent[f])/(list[k]-list[f]))
		}
	}
	for w, x := range per {
		for _, v := range x {
			if math.Abs(v/x[0]-1) > 0.02 {
				t.Errorf("%s: requests per turn %v", w, x)
				break
			}
		}
	}
}
