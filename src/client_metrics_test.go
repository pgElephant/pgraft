package main

// Tests for GET /metrics: its format, who may request it, that it waits for
// nobody, and what is counted.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/tracker"
)

var (
	metricComment = regexp.MustCompile(`^# (HELP|TYPE) ([a-z_]+) (.+)$`)
	metricSample  = regexp.MustCompile(`^([a-z_]+)(\{[a-z_]+="[^"\\\n]*"(?:,[a-z_]+="[^"\\\n]*")*\})? (\S+)$`)
)

// parseMetrics checks the text format and returns the samples by name and
// labels, and the types by name.
func parseMetrics(t *testing.T, text string) (samples, types map[string]string) {
	t.Helper()
	samples, types = make(map[string]string), make(map[string]string)
	if !strings.HasSuffix(text, "\n") {
		t.Error("the last line has no end")
	}
	family := ""
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if m := metricComment.FindStringSubmatch(line); m != nil {
			if m[1] == "TYPE" {
				if _, dup := types[m[2]]; dup {
					t.Errorf("%s appears twice", m[2])
				}
				family, types[m[2]] = m[2], m[3]
			}
			continue
		}
		m := metricSample.FindStringSubmatch(line)
		if m == nil {
			t.Errorf("not a sample: %q", line)
			continue
		}
		name := m[1]
		if types[family] == "summary" {
			name = strings.TrimSuffix(strings.TrimSuffix(name, "_sum"), "_count")
		}
		if name != family {
			t.Errorf("%q is among the samples of %s", line, family)
		}
		if _, dup := samples[m[1]+m[2]]; dup {
			t.Errorf("%s%s appears twice", m[1], m[2])
		}
		samples[m[1]+m[2]] = m[3]
	}
	return samples, types
}

func wantSamples(t *testing.T, samples, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got, ok := samples[name]; !ok || got != value {
			t.Errorf("%s is %q, want %q", name, got, value)
		}
	}
}

func setStoreReport(t *testing.T, r *storeReport) {
	saved := lastStoreReport.Swap(r)
	t.Cleanup(func() { lastStoreReport.Store(saved) })
}

func leaderMetrics() raftMetrics {
	m := raftMetrics{running: true, lastIndex: 120, applied: 99, revision: 41, peers: []peerStat{
		{id: 2, match: 120, next: 121, state: tracker.StateReplicate, active: true, lastContactMs: 1500},
		{id: 3, match: 20, next: 21, state: tracker.StateSnapshot, learner: true, lastContactMs: -1},
	}}
	m.status.ID, m.status.Lead, m.status.Term, m.status.Commit = 1, 1, 7, 100
	m.status.RaftState = raft.StateLeader
	return m
}

func TestMetricsOfLeader(t *testing.T) {
	setStoreReport(t, &storeReport{at: time.Now().Add(-time.Minute), sizeBytes: 3 << 30, quotaBytes: 4 << 30,
		keys: 12, leases: 2, historyEvents: 30, historyBytes: 900, oldestRevision: 11,
		entriesApplied: 55, applyTimeUs: 2500000})
	f := startClientServer(t, clientSettings{}, false)
	f.server.raftMetrics = leaderMetrics
	status, body := f.call("GET", "/metrics", "", "")
	wantStatus(t, "metrics", status, body, http.StatusOK)
	samples, types := parseMetrics(t, body)
	wantSamples(t, samples, map[string]string{
		"etcd_server_has_leader":                                     "1",
		"etcd_server_is_leader":                                      "1",
		"etcd_server_is_learner":                                     "0",
		"etcd_server_proposals_committed_total":                      "100",
		"etcd_server_proposals_applied_total":                        "99",
		"etcd_server_quota_backend_bytes":                            "4294967296",
		"etcd_debugging_mvcc_current_revision":                       "41",
		`pgraft_info{member_id="1",version="` + pgraftVersion + `"}`: "1",
		"pgraft_raft_leader_id":                                      "1",
		"pgraft_raft_term":                                           "7",
		"pgraft_raft_last_index":                                     "120",
		`pgraft_raft_state{state="leader"}`:                          "1",
		`pgraft_raft_state{state="follower"}`:                        "0",
		`pgraft_peer_lag_entries{peer="2"}`:                          "0",
		`pgraft_peer_lag_entries{peer="3"}`:                          "100",
		`pgraft_peer_last_contact_seconds{peer="2"}`:                 "1.5",
		`pgraft_peer_active{peer="2"}`:                               "1",
		`pgraft_peer_active{peer="3"}`:                               "0",
		`pgraft_peer_is_learner{peer="3"}`:                           "1",
		`pgraft_peer_state{peer="3",state="snapshot"}`:               "1",
		`pgraft_peer_state{peer="3",state="replicate"}`:              "0",
		"pgraft_store_size_bytes":                                    "3221225472",
		"pgraft_store_keys":                                          "12",
		"pgraft_store_leases":                                        "2",
		"pgraft_history_oldest_revision":                             "11",
		"pgraft_entries_applied_total":                               "55",
		"pgraft_apply_seconds_total":                                 "2.5",
		"pgraft_client_caught_up":                                    "1",
		"pgraft_client_connections":                                  "1",
	})
	if _, ok := samples[`pgraft_peer_last_contact_seconds{peer="3"}`]; ok {
		t.Error("a member never heard of has a last contact")
	}
	if age := samples["pgraft_worker_report_age_seconds"]; !strings.HasPrefix(age, "6") {
		t.Errorf("the report is %s seconds old, want about 60", age)
	}
	// As in etcd, where these two are gauges.
	for name, want := range map[string]string{
		"etcd_server_proposals_committed_total":  "gauge",
		"etcd_server_proposals_applied_total":    "gauge",
		"etcd_server_leader_changes_seen_total":  "counter",
		"pgraft_raft_proposals_total":            "counter",
		"pgraft_client_request_duration_seconds": "summary",
	} {
		if types[name] != want {
			t.Errorf("%s has type %q, want %s", name, types[name], want)
		}
	}
}

// No leader, a store that has not caught up, and a worker that takes no
// requests and has reported nothing.
func TestMetricsWaitForNobody(t *testing.T) {
	setStoreReport(t, nil)
	f := startClientServer(t, clientSettings{}, false)
	f.server.caughtUp.Store(false)
	m := raftMetrics{running: true}
	m.status.ID, m.status.RaftState = 1, raft.StatePreCandidate
	for _, state := range []raftMetrics{m, {}} {
		f.server.raftMetrics = func() raftMetrics { return state }
		start := time.Now()
		status, body := f.call("GET", "/metrics", "", "")
		wantStatus(t, "metrics", status, body, http.StatusOK)
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("the answer took %v", took)
		}
		samples, _ := parseMetrics(t, body)
		wantSamples(t, samples, map[string]string{"etcd_server_has_leader": "0", "pgraft_client_caught_up": "0"})
		if state.running {
			wantSamples(t, samples, map[string]string{`pgraft_raft_state{state="pre_candidate"}`: "1"})
		}
		if _, ok := samples["pgraft_store_size_bytes"]; ok {
			t.Error("there is a size of the store without a report")
		}
	}
	if f.queue.next(0) != nil {
		t.Error("the worker was asked")
	}
}

func TestMetricsAccess(t *testing.T) {
	setStoreReport(t, nil)
	for _, c := range []struct {
		access         metricsAccess
		without, valid int
	}{
		{metricsAuthenticated, http.StatusUnauthorized, http.StatusOK},
		{metricsPublic, http.StatusOK, http.StatusOK},
		{metricsOff, http.StatusNotFound, http.StatusNotFound},
	} {
		f := startClientServer(t, clientSettings{passwordFile: writePasswords(t, "monitoring:hunter2\n"),
			metrics: c.access}, true)
		token, _ := f.server.cfg.auth.login(context.Background(), "monitoring", "hunter2", time.Now())
		status, body := f.call("GET", "/metrics", "", "")
		wantStatus(t, fmt.Sprintf("access %d without a password", c.access), status, body, c.without)
		status, body = f.call("GET", "/metrics", "", token)
		wantStatus(t, fmt.Sprintf("access %d with a token", c.access), status, body, c.valid)
		status, body = f.call("GET", "/health", "", "")
		wantStatus(t, "other requests", status, body, http.StatusUnauthorized)
	}
}

// Every request is counted once, and nothing a client sends becomes a label.
func TestMetricsOfRequests(t *testing.T) {
	setStoreReport(t, nil)
	f := startClientServer(t, clientSettings{passwordFile: writePasswords(t, "monitoring:hunter2\n")}, true,
		clientRoute{method: "POST", path: "/panic", public: true,
			handle: func(context.Context, *clientRequest) (any, error) { panic("test") }},
		clientRoute{method: "POST", path: "/v3/echo", public: true,
			stream: func(_ context.Context, st *clientStream) error { return st.send("done") }})
	token, _ := f.server.cfg.auth.login(context.Background(), "monitoring", "hunter2", time.Now())
	captureLog(t, logLevelInfo, func() {
		f.call("GET", "/health", "", token)
		f.call("GET", "/health", "", token)
		f.call("GET", "/health", "", "secret-token")
		f.call("DELETE", "/health", "", token)
		f.call("GET", "/secret-path", "", token)
		f.call("GET", "/secret-path/2?key=secret-key", "", token)
		f.call("POST", "/panic", "", "")
		f.call("POST", "/v3/echo", "", "")
		f.call("POST", "/v3beta/kv/put", `{"key":"secret-key"`, token)
	})
	_, body := f.call("GET", "/metrics", "", token)
	samples, _ := parseMetrics(t, body)
	wantSamples(t, samples, map[string]string{
		`pgraft_client_requests_total{endpoint="/health",code="200"}`:      "2",
		`pgraft_client_requests_total{endpoint="/health",code="401"}`:      "1",
		`pgraft_client_requests_total{endpoint="/health",code="405"}`:      "1",
		`pgraft_client_requests_total{endpoint="other",code="404"}`:        "2",
		`pgraft_client_requests_total{endpoint="/panic",code="500"}`:       "1",
		`pgraft_client_requests_total{endpoint="/echo",code="200"}`:        "1",
		`pgraft_client_requests_total{endpoint="/kv/put",code="400"}`:      "1",
		`pgraft_client_request_duration_seconds_count{endpoint="/health"}`: "4",
		"pgraft_client_streams": "0",
	})
	if _, ok := samples[`pgraft_client_request_duration_seconds_count{endpoint="/echo"}`]; ok {
		t.Error("the duration of a stream is counted")
	}
	for _, secret := range []string{"secret", "hunter2", "monitoring", token} {
		if strings.Contains(body, secret) {
			t.Errorf("the metrics contain %q", secret)
		}
	}
}

func TestMetricsRefusedConnections(t *testing.T) {
	setStoreReport(t, nil)
	f := startClientServer(t, clientSettings{maxConnections: 1}, false)
	idle, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	for deadline := time.Now().Add(5 * time.Second); f.server.conns.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if resp, err := httpClient(t, nil).Get(f.url + "/metrics"); err == nil {
		resp.Body.Close()
		t.Error("a connection beyond the limit was served")
	}
	if f.server.requests.refused.Load() == 0 {
		t.Error("the refused connection was not counted")
	}
}
