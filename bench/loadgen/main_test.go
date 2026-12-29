package main

import (
	"strings"
	"testing"
)

func TestPercentile(t *testing.T) {
	var hundred []int64
	for i := int64(1); i <= 100; i++ {
		hundred = append(hundred, i)
	}
	for _, c := range []struct {
		values []int64
		p      int
		want   int64
	}{
		{nil, 50, 0},
		{[]int64{7}, 99, 7},
		{[]int64{1, 2}, 50, 1},
		{[]int64{1, 2, 3}, 50, 2},
		{hundred, 50, 50},
		{hundred, 95, 95},
		{hundred, 99, 99},
	} {
		if got := percentile(c.values, c.p); got != c.want {
			t.Errorf("percentile %d of %d values: got %d, want %d", c.p, len(c.values), got, c.want)
		}
	}
}

// The rate counts what was answered in the window, the latencies cover what
// was sent in it, also a request that was answered after its end.
func TestSummarizeWindow(t *testing.T) {
	const ms = int64(1e6)
	r := summarize([]sample{
		{0, 1 * ms},              // before the window
		{99 * ms, 101 * ms},      // sent before, answered in it
		{200 * ms, 210 * ms},     // in it
		{1000 * ms, 1500 * ms},   // sent in it, answered after
		{1100 * ms, 1100*ms + 1}, // sent after
	}, 100*ms, 1100*ms)
	if r.Requests != 2 || r.Rate != 2 || r.P50 != 10 || r.Max != 500 {
		t.Errorf("got %+v", r)
	}
}

func TestReadPgbenchLog(t *testing.T) {
	samples, err := readPgbenchLog(strings.NewReader("0 199 2241 0 1175850568 995598\n1 1 10 0 1175850569 608\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || samples[0].end != 1175850568995598000 || samples[0].end-samples[0].start != 2241000 {
		t.Errorf("got %+v", samples)
	}
	if _, err := readPgbenchLog(strings.NewReader("0 1 failed 0 1 2\n"), nil); err == nil {
		t.Error("a line without a latency was accepted")
	}
}
