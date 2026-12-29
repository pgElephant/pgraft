package main

import (
	"net/http"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

func TestLongestKey(t *testing.T) {
	short, long := []byte("k"), []byte(strings.Repeat("k", shortKeyLen+1))
	put := func(key []byte) txnOperation { return txnOperation{put: &putRequest{key: key, value: long}} }
	for what, r := range map[string]*txnRequest{
		"a put":                 {success: []txnOperation{put(short), put(long)}},
		"the failure branch":    {failure: []txnOperation{put(long)}},
		"a compare":             {compare: []compareRequest{{keySpan: keySpan{key: long}}}},
		"the end of a compare":  {compare: []compareRequest{{keySpan: keySpan{key: short, end: long}}}},
		"the end of a read":     {success: []txnOperation{{read: &rangeRequest{keySpan: keySpan{key: short, end: long}}}}},
		"a delete":              {success: []txnOperation{{delete: &deleteRequest{keySpan: keySpan{key: long}}}}},
		"a nested transaction":  {failure: []txnOperation{{txn: &txnRequest{success: []txnOperation{put(long)}}}}},
		"all but the last byte": {success: []txnOperation{put(long[1:]), put(long)}},
	} {
		if n := r.longestKey(); n != len(long) {
			t.Errorf("%s: the longest key has %d bytes, want %d", what, n, len(long))
		}
	}
	// A value may be as long as it likes.
	if n := (&txnRequest{success: []txnOperation{put(short)}}).longestKey(); n != len(short) {
		t.Errorf("a short key with a long value: %d bytes", n)
	}
}

// A long key is refused while a member that takes part lacks support for it,
// and only then.
func TestLongKeysNeedEveryMembersSupport(t *testing.T) {
	d := &memberDirectory{known: make(map[uint64]memberInfo)}
	d.learn(2, memberInfo{API: featureLatest})
	d.learn(3, memberInfo{API: featureLongKeys - 1})
	conf := raftpb.ConfState{Voters: []uint64{1, 2}, Learners: []uint64{3}}
	lacking := func(feature int) []uint64 { return d.lackingFeature(conf, 1, feature) }
	longPrefix := clientAccess{prefix: []byte(strings.Repeat("p", shortKeyLen+1))}

	captureLog(t, logLevelWarn, func() {
		if err := checkLongKeys(shortKeyLen, clientAccess{}, lacking); err != nil {
			t.Errorf("a key of %d bytes: %v", shortKeyLen, err)
		}
		if err := checkLongKeys(shortKeyLen+1, clientAccess{}, lacking); err != errLongKeyLack {
			t.Errorf("a longer key: %v", err)
		}
		if err := checkLongKeys(0, longPrefix, lacking); err != errLongKeyLack {
			t.Errorf("a client with a long prefix: %v", err)
		}
		d.learn(3, memberInfo{API: featureLongKeys})
		if err := checkLongKeys(maxAPIKeyLen, longPrefix, lacking); err != nil {
			t.Errorf("once every member supports them: %v", err)
		}
	})
}

func TestLongKeyLimit(t *testing.T) {
	saved, version := raftConfig, storedVersion.Load()
	raftConfig = &raft.Config{ID: 1}
	storedVersion.Store(featureLongKeys - 1)
	t.Cleanup(func() {
		raftConfig = saved
		storedVersion.Store(version)
	})

	f := startEtcd(t, clientSettings{}, noStore)
	f.server.maxBody = func() int64 { return 1 << 20 } // before the first request
	f.raft.outcome = outcome(6, true, response(storePut, 0, false, 0, 0))
	key := strings.Repeat("k", maxAPIKeyLen)

	status, body := f.call("POST", "/v3/kv/put", `{"key":"`+b64(key)+`"}`, "")
	wantStatus(t, "a long key at an older cluster version", status, body, http.StatusServiceUnavailable)
	storedVersion.Store(featureLongKeys)
	status, body = f.call("POST", "/v3/kv/put", `{"key":"`+b64(key)+`"}`, "")
	wantStatus(t, "the longest key", status, body, http.StatusOK)
	if !strings.Contains(f.raft.lastEntry(), `"key":"`+key+`"`) {
		t.Error("the entry does not have the whole key")
	}
	for path, request := range map[string]string{
		"/v3/kv/put":         `{"key":"` + b64(key+"k") + `"}`,
		"/v3/kv/deleterange": `{"key":"aw==","range_end":"` + b64(key+"k") + `"}`,
	} {
		status, body := f.call("POST", path, request, "")
		wantStatus(t, path+" with one byte more", status, body, http.StatusBadRequest)
		if !strings.Contains(body, errKeyTooLong.message) {
			t.Errorf("%s with one byte more: %s", path, body)
		}
	}
}

func TestAccessFileLongPrefix(t *testing.T) {
	prefix := strings.Repeat("p", maxAPIKeyLen)
	limits, err := loadAccessFile(writePasswords(t, "a:full:"+prefix+"\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(limits["a"].prefix); got != prefix {
		t.Errorf("the prefix has %d bytes, want %d", len(got), len(prefix))
	}
}
