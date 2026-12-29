// Command loadgen is the HTTP side of the pgraft benchmark; bench/run.py
// builds and calls it.  It speaks the JSON API of etcd v3, so the same
// requests go to pgraft's client port and to etcd.
//
//	loadgen load        clients that send requests, each one after the other
//	loadgen stub        a server that answers the same requests from memory,
//	                    to find out how much load the generator can make
//	loadgen probe       writes at a fixed interval, to time a failover
//	loadgen pgbench-log the statistics of load, from the logs of pgbench
//
// It uses the standard library only.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// firstKey is added to the number of a key, so that all have equal length.
// run.py uses the same keys in its SQL.
const firstKey = 10000000

// sample is one request that was answered, in nanoseconds.
type sample struct{ start, end int64 }

// summary is what load and pgbench-log print.  Latencies are in milliseconds.
type summary struct {
	Requests   int     `json:"requests"`
	Errors     int64   `json:"errors"`
	FirstError string  `json:"first_error,omitempty"`
	Seconds    float64 `json:"seconds"`
	Rate       float64 `json:"rate"`
	Mean       float64 `json:"mean_ms"`
	P50        float64 `json:"p50_ms"`
	P95        float64 `json:"p95_ms"`
	P99        float64 `json:"p99_ms"`
	Max        float64 `json:"max_ms"`
	// CPU time of this process per second and thread it may use.
	Busy float64 `json:"busy,omitempty"`
}

// percentile returns the smallest value that at least p percent of the sorted
// values do not exceed.
func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (len(sorted)*p + 99) / 100
	return sorted[max(rank, 1)-1]
}

// summarize looks at the time from begin to end.  The rate counts the requests
// answered in it.  The latencies are those of the requests sent in it, also if
// the answer came later: leaving these out would hide a stall at the end.
func summarize(samples []sample, begin, end int64) summary {
	var latencies []int64
	var sum float64
	answered := 0
	for _, s := range samples {
		if s.end >= begin && s.end < end {
			answered++
		}
		if s.start >= begin && s.start < end {
			latencies = append(latencies, s.end-s.start)
			sum += float64(s.end - s.start)
		}
	}
	slices.Sort(latencies)
	ms := func(ns int64) float64 { return float64(ns) / 1e6 }
	r := summary{Requests: answered, Seconds: float64(end-begin) / 1e9}
	if end > begin {
		r.Rate = float64(answered) / r.Seconds
	}
	if n := len(latencies); n > 0 {
		r.Mean = sum / float64(n) / 1e6
		r.P50, r.P95, r.P99 = ms(percentile(latencies, 50)), ms(percentile(latencies, 95)), ms(percentile(latencies, 99))
		r.Max = ms(latencies[n-1])
	}
	return r
}

func cpuTime() time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func newClient(connections int, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConns:        0,
		MaxIdleConnsPerHost: connections,
		DisableCompression:  true,
	}}
}

// post sends a request and reads the whole answer into buf.
func post(ctx context.Context, client *http.Client, url string, body []byte, buf *bytes.Buffer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf.Reset()
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d: %.200s", resp.StatusCode, buf.Bytes())
	}
	return nil
}

// randomValue returns text, which needs no escaping in pgraft's raft entries.
func randomValue(size int) []byte {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	value := make([]byte, size)
	for i := range value {
		value[i] = letters[rand.IntN(len(letters))]
	}
	return value
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

type request struct {
	path, before, after string
	prefix              string
	read                bool
}

func newRequest(op, prefix string, size int) (request, error) {
	switch op {
	case "put":
		return request{"/v3/kv/put", `{"key":"`, `","value":"` + b64(randomValue(size)) + `"}`, prefix, false}, nil
	case "get":
		return request{"/v3/kv/range", `{"key":"`, `","serializable":true}`, prefix, true}, nil
	case "consistent-get":
		return request{"/v3/kv/range", `{"key":"`, `"}`, prefix, true}, nil
	}
	return request{}, fmt.Errorf("unknown operation %q", op)
}

func (r *request) body(key int) []byte {
	name := b64([]byte(r.prefix + strconv.Itoa(firstKey+key)))
	return []byte(r.before + name + r.after)
}

func load(args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	url := fs.String("url", "", "address of the server")
	op := fs.String("op", "put", "put, get or consistent-get")
	prefix := fs.String("prefix", "bench/", "prefix of the keys")
	keys := fs.Int("keys", 1000, "number of keys")
	size := fs.Int("size", 100, "size of the values in bytes")
	clients := fs.Int("clients", 1, "requests under way at a time")
	warmup := fs.Duration("warmup", 0, "time before the measurement")
	duration := fs.Duration("duration", time.Second, "time of the measurement")
	count := fs.Int64("count", 0, "write this many times, key after key, instead of for a time")
	threads := fs.Int("threads", 1, "threads this process may use")
	fs.Parse(args)

	req, err := newRequest(*op, *prefix, *size)
	if err != nil {
		return err
	}
	client := newClient(*clients, 30*time.Second)
	target := *url + req.path

	begin := time.Now()
	from := begin.Add(*warmup)
	until := from.Add(*duration)
	var next, failed atomic.Int64
	var firstError atomic.Pointer[string]
	samples := make([][]sample, *clients)
	var wg sync.WaitGroup
	for c := range *clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			for {
				var key int
				if *count > 0 {
					n := next.Add(1) - 1
					if n >= *count {
						return
					}
					key = int(n % int64(*keys))
				} else {
					key = rand.IntN(*keys)
				}
				body := req.body(key)
				start := time.Now()
				if *count == 0 && !start.Before(until) {
					return
				}
				err := post(context.Background(), client, target, body, &buf)
				if err == nil && req.read && !bytes.Contains(buf.Bytes(), []byte(`"kvs"`)) {
					err = errors.New("a key that was written is not there")
				}
				if err != nil {
					text := err.Error()
					firstError.CompareAndSwap(nil, &text)
					// A server that refuses everything ends the run.
					if failed.Add(1) >= 1000 {
						return
					}
					continue
				}
				samples[c] = append(samples[c], sample{int64(start.Sub(begin)), int64(time.Since(begin))})
			}
		}()
	}
	var cpu time.Duration
	var busy float64
	if *count == 0 {
		time.Sleep(time.Until(from))
		cpu = cpuTime()
		time.Sleep(time.Until(until))
		busy = float64(cpuTime()-cpu) / float64(time.Since(from)) / float64(*threads)
	}
	wg.Wait()
	end := int64(until.Sub(begin))
	if *count > 0 {
		end = int64(time.Since(begin)) + 1
	}
	r := summarize(slices.Concat(samples...), int64(from.Sub(begin)), end)
	r.Errors, r.Busy = failed.Load(), busy
	if text := firstError.Load(); text != nil {
		r.FirstError = *text
	}
	return json.NewEncoder(os.Stdout).Encode(r)
}

// stub prints its address and serves until its standard input is closed.
func stub(args []string) error {
	fs := flag.NewFlagSet("stub", flag.ExitOnError)
	size := fs.Int("size", 100, "size of the values in bytes")
	fs.Parse(args)

	const header = `{"header":{"cluster_id":"14841639068965178418","member_id":"10276657743932975437","revision":"100000","raft_term":"2"}`
	put := []byte(header + `}`)
	get := []byte(header + `,"kvs":[{"key":"` + b64([]byte("bench/100/10000000")) +
		`","create_revision":"2","mod_revision":"2","version":"1","value":"` + b64(randomValue(*size)) + `"}],"count":"1"}`)
	answer := func(body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/v3/kv/put", answer(put))
	mux.Handle("/v3/kv/range", answer(get))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	fmt.Println("http://" + listener.Addr().String())
	go func() {
		io.Copy(io.Discard, os.Stdin)
		listener.Close()
	}()
	if err := http.Serve(listener, mux); !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// probe starts a write at every address at each interval, whether or not the
// earlier ones were answered, and prints when each successful one was sent and
// answered, in nanoseconds since 1970.  It ends when its standard input does.
func probe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	urls := fs.String("urls", "", "addresses, separated by commas")
	interval := fs.Duration("interval", 50*time.Millisecond, "time between writes")
	timeout := fs.Duration("timeout", 2*time.Second, "time after which a write is given up")
	fs.Parse(args)

	req, err := newRequest("put", "bench/probe/", 100)
	if err != nil {
		return err
	}
	client := newClient(100, *timeout)
	go func() {
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	var out sync.Mutex
	for tick := range time.Tick(*interval) {
		body := req.body(int(tick.UnixNano() % 100))
		for _, url := range strings.Split(*urls, ",") {
			go func() {
				var buf bytes.Buffer
				start := time.Now().UnixNano()
				if post(context.Background(), client, url+req.path, body, &buf) != nil {
					return
				}
				end := time.Now().UnixNano()
				out.Lock()
				defer out.Unlock()
				fmt.Println(start, end)
			}()
		}
	}
	return nil
}

// readPgbenchLog reads lines of "client number latency script seconds
// microseconds", where the latency is in microseconds and the last two are the
// time of the answer.
func readPgbenchLog(r io.Reader, samples []sample) ([]sample, error) {
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 6 {
			return nil, fmt.Errorf("not a line of pgbench's log: %q", lines.Text())
		}
		var numbers [3]int64
		for i, field := range []string{fields[2], fields[4], fields[5]} {
			n, err := strconv.ParseInt(field, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("not a line of pgbench's log: %q", lines.Text())
			}
			numbers[i] = n
		}
		end := (numbers[1]*1e6 + numbers[2]) * 1e3
		samples = append(samples, sample{end - numbers[0]*1e3, end})
	}
	return samples, lines.Err()
}

func pgbenchLog(args []string) error {
	fs := flag.NewFlagSet("pgbench-log", flag.ExitOnError)
	warmup := fs.Duration("warmup", 0, "time to leave out at the start")
	duration := fs.Duration("duration", time.Second, "time of the measurement")
	fs.Parse(args)

	var samples []sample
	for _, name := range fs.Args() {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		samples, err = readPgbenchLog(f, samples)
		f.Close()
		if err != nil {
			return err
		}
	}
	if len(samples) == 0 {
		return errors.New("pgbench has logged nothing")
	}
	begin := samples[0].start
	for _, s := range samples {
		begin = min(begin, s.start)
	}
	from := begin + int64(*warmup)
	return json.NewEncoder(os.Stdout).Encode(summarize(samples, from, from+int64(*duration)))
}

func main() {
	commands := map[string]func([]string) error{
		"load": load, "stub": stub, "probe": probe, "pgbench-log": pgbenchLog,
	}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: loadgen load|stub|probe|pgbench-log [flags]")
		os.Exit(2)
	}
	if err := commands[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}
