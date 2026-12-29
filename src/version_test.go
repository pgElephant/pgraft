package main

// Tests for the cluster version: what the handshake announces, who is refused,
// that nobody on the way can change it, and when the leader raises it.

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// useVersions makes this node support versions up to latest and have the given
// one in its store, and gives it an empty member directory.
func useVersions(t *testing.T, latest, cluster int) {
	t.Helper()
	oldLatest, oldCluster, oldMembers := supportedLatest, storedVersion.Load(), clientMembers
	supportedLatest = latest
	storedVersion.Store(int64(cluster))
	clientMembers = &memberDirectory{known: make(map[uint64]memberInfo)}
	t.Cleanup(func() {
		supportedLatest, clientMembers = oldLatest, oldMembers
		storedVersion.Store(oldCluster)
	})
}

func TestCheckVersions(t *testing.T) {
	for _, c := range []struct {
		name       string
		self, peer versionRange
		want       string // empty: accepted
	}{
		{"a new cluster", versionRange{1, 4, 0}, versionRange{1, 4, 0}, ""},
		{"a new cluster of two releases", versionRange{1, 4, 0}, versionRange{1, 3, 0}, ""},
		{"during an upgrade", versionRange{1, 4, 3}, versionRange{1, 3, 3}, ""},
		{"a new member", versionRange{1, 4, 4}, versionRange{1, 4, 0}, ""},
		{"a member that lags behind", versionRange{1, 4, 4}, versionRange{1, 4, 2}, ""},
		{"an old member after the upgrade", versionRange{1, 4, 4}, versionRange{1, 3, 0},
			"node 2 is too old for this cluster, which runs at cluster version 4: its release of pgraft supports versions 1 to 3"},
		{"this node after a downgrade", versionRange{1, 3, 3}, versionRange{1, 4, 4},
			"this node is too old for the cluster of node 2, which runs at cluster version 4"},
		{"a release too far ahead", versionRange{1, 4, 4}, versionRange{6, 9, 0},
			"node 2 is too new for this cluster"},
		{"this release too far ahead", versionRange{6, 9, 0}, versionRange{1, 4, 4},
			"this node is too new for the cluster of node 2"},
		{"nothing in common", versionRange{1, 4, 0}, versionRange{5, 5, 0},
			"no cluster version in common: its release of pgraft supports only version 5"},
	} {
		err := checkVersions(c.self, c.peer, 2)
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		// The other side comes to the same result.
		if other := checkVersions(c.peer, c.self, 1); (other == nil) != (err == nil) {
			t.Errorf("%s: this side says %v, the other %v", c.name, err, other)
		}
	}
}

func TestVersionAnnouncement(t *testing.T) {
	v := versionRange{oldest: 2, latest: 300, cluster: 70000}
	sent := v.encode()
	if n := binary.BigEndian.Uint16(sent); int(n) != len(sent)-2 {
		t.Errorf("length %d of %d bytes", n, len(sent)-2)
	}
	// A later release may say more.
	got, err := decodeVersions(append(sent[2:], "more"...))
	if err != nil || got != v {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, bad := range [][]byte{nil, sent[2:6], make([]byte, announcementSize), {0, 3, 0, 2, 0, 0, 0, 0}} {
		if _, err := decodeVersions(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

// dialAsPeer is the dialer's side of the handshake for a node that is not
// this process's.  change alters the announcements on the way to the acceptor
// and back; what the dialer computes with is what it sent and what it got.
func dialAsPeer(conn net.Conn, id, acceptor uint64, v versionRange, change func([]byte) []byte) error {
	announced := v.encode()
	nonce := make([]byte, peerNonceSize)
	hello := append([]byte(peerMagic), peerProtoVer)
	hello = binary.BigEndian.AppendUint64(hello, id)
	hello = append(hello, nonce...)
	if _, err := conn.Write(append(hello, change(announced)...)); err != nil {
		return err
	}
	reply := make([]byte, peerNonceSize+2+announcementSize+32)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	theirNonce, rest := reply[:peerNonceSize], reply[peerNonceSize:]
	theirs, mac := rest[:2+announcementSize], rest[2+announcementSize:]
	if string(mac) != string(peerMAC("accept", id, acceptor, nonce, theirNonce, announced, theirs)) {
		return errors.New("wrong MAC")
	}
	_, err := conn.Write(peerMAC("dial", id, acceptor, nonce, theirNonce, announced, theirs))
	return err
}

func TestHandshakeChecksVersions(t *testing.T) {
	useNodeID(t, 1)
	unchanged := func(b []byte) []byte { return b }
	older := func(b []byte) []byte {
		return versionRange{oldest: 1, latest: 1}.encode()
	}

	for _, c := range []struct {
		name    string
		cluster int
		peer    versionRange
		change  func([]byte) []byte
		want    string
		known   int // what the acceptor then knows of the peer
	}{
		{"the previous release during an upgrade", 3, versionRange{1, 3, 3}, unchanged, "", 3},
		{"the previous release after it", 4, versionRange{1, 3, 3}, unchanged, "node 2 is too old for this cluster", 3},
		{"somebody makes the peer look older", 3, versionRange{1, 4, 3}, older, "", 0},
	} {
		useVersions(t, 4, c.cluster)
		acceptErr, dialErr := peerPair(t,
			func(conn net.Conn, _ string) error {
				_, err := acceptHandshake(conn)
				return err
			},
			func(conn net.Conn, _ string) error { return dialAsPeer(conn, 2, 1, c.peer, c.change) })
		if c.known == 0 {
			wantErr(t, c.name, dialErr, "wrong MAC")
			if acceptErr == nil {
				t.Errorf("%s: the acceptor took the connection", c.name)
			}
		} else if c.want == "" {
			if acceptErr != nil || dialErr != nil {
				t.Errorf("%s: %v, %v", c.name, acceptErr, dialErr)
			}
		} else {
			wantErr(t, c.name, acceptErr, c.want)
		}
		if got := clientMembers.get(2).API; got != c.known {
			t.Errorf("%s: the peer is known to support version %d, want %d", c.name, got, c.known)
		}
	}
}

func TestVersionToRaise(t *testing.T) {
	useVersions(t, 4, 0)
	announced := map[uint64]versionRange{
		2: {oldest: 1, latest: 4}, 3: {oldest: 1, latest: 3}, 4: {oldest: 1, latest: 9}}
	versions := func(id uint64) (versionRange, bool) {
		v, ok := announced[id]
		return v, ok
	}

	for _, c := range []struct {
		name    string
		conf    raftpb.ConfState
		current int
		want    int
		lacking []uint64 // for version 4
	}{
		{"alone", raftpb.ConfState{Voters: []uint64{1}}, 0, 4, nil},
		{"all support it", raftpb.ConfState{Voters: []uint64{1, 2}}, 3, 4, nil},
		{"already there", raftpb.ConfState{Voters: []uint64{1, 2}}, 4, 0, nil},
		{"an older voter", raftpb.ConfState{Voters: []uint64{1, 2, 3}}, 3, 0, []uint64{3}},
		{"part of the way", raftpb.ConfState{Voters: []uint64{1, 2, 3}}, 1, 3, []uint64{3}},
		{"an older learner", raftpb.ConfState{Voters: []uint64{1, 2}, Learners: []uint64{3}}, 3, 0, []uint64{3}},
		{"a newer member", raftpb.ConfState{Voters: []uint64{1, 4}}, 0, 4, nil},
		{"one that never started", raftpb.ConfState{Voters: []uint64{1, 2, 5}}, 0, 0, []uint64{5}},
		{"a voter on its way out", raftpb.ConfState{Voters: []uint64{1, 2}, VotersOutgoing: []uint64{1, 3}}, 3, 0, []uint64{3}},
	} {
		if got := versionToRaise(c.conf, 1, c.current, versions); got != c.want {
			t.Errorf("%s: raise to %d, want %d", c.name, got, c.want)
		}
		if got := lackingVersion(c.conf, 1, 4, versions); !reflect.DeepEqual(got, c.lacking) {
			t.Errorf("%s: nodes %v lack version 4, want %v", c.name, got, c.lacking)
		}
	}
}

// A feature may be used once the version is in the store, not when the others
// merely support it, and one that goes away cannot take it back.
func TestFeaturesFollowTheClusterVersion(t *testing.T) {
	useVersions(t, 4, 0)
	oldConfig, oldConf, oldConnections := raftConfig, getConfState(), connections
	connections = make(map[uint64]*ManagedConnection)
	raftConfig = &raft.Config{ID: 1}
	setConfState(raftpb.ConfState{Voters: []uint64{1, 2}})
	a, b := net.Pipe()
	defer b.Close()
	defer func() {
		a.Close()
		raftConfig, connections = oldConfig, oldConnections
		setConfState(oldConf)
	}()

	want := func(what string, feature int, ids ...uint64) {
		t.Helper()
		if got := membersLacking(feature); !reflect.DeepEqual(got, ids) {
			t.Errorf("%s: nodes %v lack version %d, want %v", what, got, feature, ids)
		}
	}
	want("at the start", featureClientAPI)
	want("node 2 not connected", 4, 2)

	clientMembers.announced(2, versionRange{oldest: 1, latest: 4})
	want("known from an earlier connection", 4, 2)
	registerConn(2, a)
	want("not raised yet", 4, 1)
	if !memberSupports(2, 4) || !memberSupports(1, 4) || memberSupports(2, 5) {
		t.Error("memberSupports does not go by the announcement")
	}
	clientMembers.describe(2, memberInfo{API: 1, Name: "two"})
	if got := clientMembers.get(2); got.API != 4 || got.Name != "two" {
		t.Errorf("a description changed the versions: %+v", got)
	}

	storedVersion.Store(4)
	want("raised", 4)
	clientMembers.announced(2, versionRange{oldest: 1, latest: 3})
	want("raised, with an older member", 4)

	captureLog(t, logLevelWarn, func() { dropOlderPeers(4) })
	if _, err := a.Write([]byte("x")); err != io.ErrClosedPipe {
		t.Errorf("the connection to an older member is still open: %v", err)
	}
}

func TestLatestOfBuild(t *testing.T) {
	for option, want := range map[string]int{"": featureLatest, "x": featureLatest,
		"-1": max(featureLatest-1, featureOldest), "-1000": featureOldest,
		"1": featureOldest, "2": 2, "1000": featureLatest} {
		if got := latestOfBuild(option); got != want {
			t.Errorf("%q: version %d, want %d", option, got, want)
		}
	}
}
