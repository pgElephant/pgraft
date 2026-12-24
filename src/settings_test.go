package main

// Tests for the settings the Go layer acts on: pgraft.log_level, which
// filters its messages, and pgraft.max_log_entries, the tail of the log kept
// behind a snapshot.

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

// captureLog runs f with the level installed and returns what was logged.
func captureLog(t *testing.T, level int32, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := logLevel.Load()
	log.SetOutput(&buf)
	setLogLevel(level)
	defer func() {
		setLogLevel(old)
		log.SetOutput(os.Stderr)
	}()
	f()
	return buf.String()
}

func TestLogLevelFiltersMessages(t *testing.T) {
	emit := func() {
		debugLog("a debug message")
		logInfo("an info message")
		logWarning("a warning message")
		logError("an error message")
	}
	cases := []struct {
		name  string
		level int32
		want  []string
	}{
		{"debug", logLevelDebug, []string{"DEBUG:  a debug", "INFO:  an info", "WARNING:  a warning", "ERROR:  an error"}},
		{"info", logLevelInfo, []string{"INFO:  an info", "WARNING:  a warning", "ERROR:  an error"}},
		{"warn", logLevelWarn, []string{"WARNING:  a warning", "ERROR:  an error"}},
		{"error", logLevelError, []string{"ERROR:  an error"}},
	}
	all := cases[0].want
	for _, c := range cases {
		out := captureLog(t, c.level, emit)
		for _, msg := range all {
			wanted := false
			for _, w := range c.want {
				if w == msg {
					wanted = true
				}
			}
			if got := strings.Contains(out, msg); got != wanted {
				t.Errorf("level %s: %q logged = %v, want %v\n%s", c.name, msg, got, wanted, out)
			}
		}
	}
}

// pgraft.set_debug(true) shows debug messages whatever the level is.
func TestSetDebugOverridesLogLevel(t *testing.T) {
	debugEnabled.Store(true)
	defer debugEnabled.Store(false)
	out := captureLog(t, logLevelError, func() {
		debugLog("a debug message")
		logInfo("an info message")
	})
	if !strings.Contains(out, "a debug message") {
		t.Errorf("debug message not logged with debugging on:\n%s", out)
	}
	if strings.Contains(out, "an info message") {
		t.Errorf("info message logged at level error:\n%s", out)
	}
}

// A level the C side should never send does not silence the log.
func TestLogLevelOutOfRangeIsInfo(t *testing.T) {
	old := logLevel.Load()
	defer setLogLevel(old)
	for _, level := range []int32{-1, logLevelError + 1} {
		setLogLevel(level)
		if got := logLevel.Load(); got != logLevelInfo {
			t.Errorf("level %d installed as %d, want info", level, got)
		}
	}
}

// The raft library logs through the same filter, and its Panic still panics:
// startRaftNode depends on that to report a configuration raft refuses.
func TestRaftLoggerFollowsLogLevel(t *testing.T) {
	var l raftLogger
	emit := func() {
		l.Debugf("debug %d", 1)
		l.Infof("info %d", 2)
		l.Info("plain info")
		l.Warningf("warning %d", 3)
		l.Errorf("error %d", 4)
	}
	out := captureLog(t, logLevelWarn, emit)
	for msg, want := range map[string]bool{
		"raft: debug 1":   false,
		"raft: info 2":    false,
		"raft: plain":     false,
		"raft: warning 3": true,
		"raft: error 4":   true,
	} {
		if got := strings.Contains(out, msg); got != want {
			t.Errorf("level warn: %q logged = %v, want %v\n%s", msg, got, want, out)
		}
	}
	out = captureLog(t, logLevelDebug, emit)
	for _, msg := range []string{"raft: debug 1", "raft: info 2", "raft: plain info"} {
		if !strings.Contains(out, msg) {
			t.Errorf("level debug: %q not logged\n%s", msg, out)
		}
	}

	captureLog(t, logLevelError, func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("Panicf did not panic")
			}
		}()
		l.Panicf("refused %d", 5)
	})
}

func TestCompactionIndex(t *testing.T) {
	cases := []struct {
		snap, keep, want uint64
		ok               bool
	}{
		{5000, 1000, 4000, true},
		{5000, 0, 5000, true},
		{1001, 1000, 1, true},
		{1000, 1000, 0, false},
		{10, 1000, 0, false},
		{0, 0, 0, false},
	}
	for _, c := range cases {
		got, ok := compactionIndex(c.snap, c.keep)
		if got != c.want || ok != c.ok {
			t.Errorf("compactionIndex(%d, %d) = %d, %v; want %d, %v",
				c.snap, c.keep, got, ok, c.want, c.ok)
		}
	}
}

// Compacting to the index compactionIndex gives leaves exactly the asked
// number of entries behind the snapshot, and they survive a restart.
func TestCompactionKeepsLogTail(t *testing.T) {
	for _, keep := range []uint64{0, 3, 10} {
		dir := t.TempDir()
		ps := mustOpen(t, dir)
		if err := ps.Append(testEntries(1, 30, 1)); err != nil {
			t.Fatal(err)
		}
		cs := raftpb.ConfState{Voters: []uint64{1}}
		if _, err := ps.CreateSnapshot(20, &cs, []byte("state")); err != nil {
			t.Fatal(err)
		}
		index, ok := compactionIndex(20, keep)
		if !ok {
			t.Fatalf("keep %d: nothing to compact", keep)
		}
		if err := ps.Compact(index); err != nil {
			t.Fatalf("keep %d: %v", keep, err)
		}
		// Entries after the compaction index are held: the kept tail up
		// to the snapshot, and what was appended since.
		checkLog(t, ps, 20-keep+1, 30)
		ps.Close()

		ps = mustOpen(t, dir)
		checkLog(t, ps, 20-keep+1, 30)
		ps.Close()
	}
}
