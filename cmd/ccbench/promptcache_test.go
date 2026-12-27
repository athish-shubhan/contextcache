package main

import (
	"os"
	"regexp"
	"testing"
)

func TestSendBillsTheUnchangedPrefixAsCached(t *testing.T) {
	count := counter{"a": 10, "b": 20, "c": 30}
	for _, c := range []struct {
		name          string
		prev, now     prompt
		cached, fresh int
	}{
		{"first request", prompt{}, prompt{[]string{"a", "b"}, 100}, 0, 130},
		{"conversation grew", prompt{[]string{"a", "b"}, 100}, prompt{[]string{"a", "b"}, 150}, 130, 50},
		{"tool appended", prompt{[]string{"a", "b"}, 100}, prompt{[]string{"a", "b", "c"}, 150}, 30, 180},
		{"tool inserted", prompt{[]string{"a", "b"}, 100}, prompt{[]string{"a", "c", "b"}, 150}, 10, 200},
		{"tool dropped", prompt{[]string{"a", "b"}, 100}, prompt{[]string{"a"}, 150}, 10, 150},
	} {
		var b bill
		b.send(c.prev, c.now, count)
		if b.cached != c.cached || b.fresh != c.fresh {
			t.Errorf("%s: cached %d fresh %d, want %d and %d", c.name, b.cached, b.fresh, c.cached, c.fresh)
		}
	}
}

func TestIdleShareOneMakesEveryFirstRequestAllNew(t *testing.T) {
	count := counter{"a": 10}
	p := prompt{[]string{"a"}, 100}
	bs := make(bills, len(idleShares))
	bs.send(0.999999, true, p, prompt{[]string{"a"}, 150}, count)
	if warm, cold := bs[0], bs[len(bs)-1]; warm.cached != 110 || cold.cached != 0 || cold.fresh != 160 {
		t.Fatalf("first request: warm %+v, cold %+v", warm, cold)
	}
	bs.send(0, false, p, prompt{[]string{"a"}, 150}, count)
	if got := bs[len(bs)-1].cached; got != 110 {
		t.Fatalf("a later request in the turn must hit: cached %d", got)
	}
}

func TestSDKPinMatchesTheRecordedRun(t *testing.T) {
	read := func(path, pattern string) string {
		b, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindSubmatch(b)
		if m == nil {
			t.Fatalf("%s: no match for %s", path, pattern)
		}
		return string(m[1])
	}
	ran := read("results/conformance.json", `"mcp_sdk_version": "([^"]+)"`)
	for _, path := range []string{"README.md", "bench/run_all.sh"} {
		if pin := read(path, `mcp==([0-9.]+)`); pin != ran {
			t.Errorf("%s pins %s, the recorded run used %s", path, pin, ran)
		}
	}
}
