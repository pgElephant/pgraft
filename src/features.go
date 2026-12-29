package main

// The cluster version.
//
// Everything the members share, which is the kinds of raft entries, the
// messages between them and the contents of snapshots and kv_store.dat, is
// numbered by one version.  A build supports a range of versions and says so
// in the handshake of every peer connection.  The version the cluster runs at
// is part of the replicated store: the leader raises it with a raft entry,
// {"type": "cluster_version"}, to the highest version that every member
// supports, once it is connected to all of them.  It never goes down.
//
// What a version adds may be used only when the cluster runs at that version.
// An entry that uses it is then behind the one that raised the version in
// every log, so no member can come across it without knowing that it needs
// the version, and one that does not support the version stops there.
//
// The background worker applies the entries and owns the version in the
// store.  It tells the Go layer, which keeps a copy, so that code on any
// goroutine can ask without calling C.

/*
#include "../include/pgraft_stats_go.h"
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"

	"go.etcd.io/raft/v3/raftpb"
)

// The cluster versions, each named after what it added.  Add new ones at the
// end, and describe them in docs/operations/best-practices.md.
const (
	featureClientAPI      = 1 // entries of the client port
	featureLongKeys       = 2 // keys longer than 255 bytes
	featureAuthStore      = 3 // users and roles in the replicated store
	featureSnapshotChunks = 4 // snapshots sent in chunks

	featureLatest = featureSnapshotChunks

	// featureOldest is the lowest version this build can run at, and what a
	// cluster runs at before a version has been agreed.  Raising it ends the
	// support for upgrades from releases that know nothing newer.  It matches
	// PGRAFT_CLUSTER_VERSION_OLDEST in pgraft_kv.h.
	featureOldest = featureClientAPI
)

// testLatestVersion makes a build for tests that supports only versions up to
// this one, like a release from before the later ones were added.  A number
// below zero counts back from featureLatest.  It is set when the library is
// linked; see OLDER_GO_LIBS in the Makefile.
var testLatestVersion string

var supportedLatest = latestOfBuild(testLatestVersion)

func latestOfBuild(option string) int {
	n, err := strconv.Atoi(option)
	if err != nil {
		return featureLatest
	}
	if n < 0 {
		n += featureLatest
	}
	return min(max(n, featureOldest), featureLatest)
}

// storedVersion is the version in the store as far as this node has applied
// the log, or 0 if there is none yet.
var storedVersion atomic.Int64

// clusterVersion returns the version the cluster runs at.
func clusterVersion() int {
	return max(int(storedVersion.Load()), featureOldest)
}

// membersLacking returns the members on whose account the cluster does not
// have a feature: those that do not support it, and those that are not
// connected, so that it is not known.  It returns nil if and only if the
// feature may be used.  When all the others support it, but the leader has not
// raised the version yet or this node has not applied that, it returns this
// node.
func membersLacking(feature int) []uint64 {
	if clusterVersion() >= feature {
		return nil
	}
	var self uint64
	if raftConfig != nil {
		self = raftConfig.ID
	}
	if ids := lackingVersion(getConfState(), self, feature, connectedVersions); len(ids) > 0 {
		return ids
	}
	return []uint64{self}
}

// memberSupports tells whether one member supports a feature, going by the
// last connection to it.  That is enough for a message to that member; what
// goes into the raft log needs the cluster's version.
func memberSupports(id uint64, feature int) bool {
	if raftConfig != nil && id == raftConfig.ID {
		return supportedLatest >= feature
	}
	return clientMembers.get(id).API >= feature
}

// pgraft_go_cluster_supports returns 1 if the cluster runs at a version that
// has the feature, and 0 otherwise.  Only the background worker has raft: a
// session asks pgraft_kv_get_cluster_version().
//
//export pgraft_go_cluster_supports
func pgraft_go_cluster_supports(feature C.int) C.int {
	if clusterVersion() >= int(feature) {
		return 1
	}
	return 0
}

// versionRange is what a member announces in the handshake: the versions it
// supports, and the one in its store, or 0.
type versionRange struct {
	oldest  int
	latest  int
	cluster int
}

func ownVersions() versionRange {
	return versionRange{oldest: featureOldest, latest: supportedLatest, cluster: int(storedVersion.Load())}
}

// The announcement is a length and that many bytes.  A later release may add
// to them, so what follows the known ones is ignored.
const (
	announcementSize    = 8
	maxAnnouncementSize = 1024
)

func (v versionRange) encode() []byte {
	out := binary.BigEndian.AppendUint16(nil, announcementSize)
	out = binary.BigEndian.AppendUint16(out, uint16(v.oldest))
	out = binary.BigEndian.AppendUint16(out, uint16(v.latest))
	return binary.BigEndian.AppendUint32(out, uint32(v.cluster))
}

// decodeVersions reads what follows the length.
func decodeVersions(b []byte) (versionRange, error) {
	if len(b) < announcementSize {
		return versionRange{}, errors.New("malformed announcement of versions")
	}
	v := versionRange{
		oldest:  int(binary.BigEndian.Uint16(b)),
		latest:  int(binary.BigEndian.Uint16(b[2:])),
		cluster: int(binary.BigEndian.Uint32(b[4:])),
	}
	if v.oldest < 1 || v.latest < v.oldest {
		return versionRange{}, fmt.Errorf("malformed announcement of versions: %d to %d", v.oldest, v.latest)
	}
	return v, nil
}

func (v versionRange) String() string {
	if v.oldest == v.latest {
		return fmt.Sprintf("only version %d", v.latest)
	}
	return fmt.Sprintf("versions %d to %d", v.oldest, v.latest)
}

// checkVersions says why this node and a peer cannot be in one cluster, or
// returns nil.  Both sides come to the same result, because each knows what
// both have announced.
//
// One of them may lag behind the cluster, so its version is the higher one of
// the two.
func checkVersions(self, peer versionRange, peerID uint64) error {
	cluster := max(self.cluster, peer.cluster)
	switch {
	case cluster > 0 && peer.latest < cluster:
		return fmt.Errorf("node %d is too old for this cluster, which runs at cluster version %d: "+
			"its release of pgraft supports %v. Install a newer release there", peerID, cluster, peer)
	case cluster > 0 && self.latest < cluster:
		return fmt.Errorf("this node is too old for the cluster of node %d, which runs at cluster version %d: "+
			"this release of pgraft supports %v. Install a newer release here", peerID, cluster, self)
	case cluster > 0 && peer.oldest > cluster:
		return fmt.Errorf("node %d is too new for this cluster, which runs at cluster version %d: "+
			"its release of pgraft supports %v. Upgrade every node to a release in between first",
			peerID, cluster, peer)
	case cluster > 0 && self.oldest > cluster:
		return fmt.Errorf("this node is too new for the cluster of node %d, which runs at cluster version %d: "+
			"this release of pgraft supports %v. Upgrade every node to a release in between first",
			peerID, cluster, self)
	case peer.latest < self.oldest || self.latest < peer.oldest:
		return fmt.Errorf("node %d and this node have no cluster version in common: "+
			"its release of pgraft supports %v, this one %v", peerID, peer, self)
	}
	return nil
}

// connectedVersions returns what a member has announced on the connection
// there is to it, and false if there is none.  What was announced on an
// earlier one does not count: the member may have another release by now.
func connectedVersions(id uint64) (versionRange, bool) {
	connMutex.RLock()
	mc := connections[id]
	connMutex.RUnlock()
	if mc == nil || mc.Conn == nil {
		return versionRange{}, false
	}
	info := clientMembers.get(id)
	return versionRange{oldest: info.Oldest, latest: info.API}, info.API > 0
}

// lackingVersion returns the members of a configuration, learners included,
// that are not known to support a version.  versions tells what a member
// other than self has announced.
func lackingVersion(conf raftpb.ConfState, self uint64, version int,
	versions func(uint64) (versionRange, bool)) []uint64 {
	var ids []uint64
	for _, id := range sortedMembers(conf) {
		latest := supportedLatest
		if id != self {
			v, ok := versions(id)
			if !ok {
				v.latest = 0
			}
			latest = v.latest
		}
		if latest < version {
			ids = append(ids, id)
		}
	}
	return ids
}

// versionToRaise returns the version the leader should raise the cluster to,
// or 0 if it has to stay where it is.
//
// A member that is not connected holds the version back, also one that has
// never started: nobody knows which release it will come with.  It can be
// removed from the cluster if it is not coming.
func versionToRaise(conf raftpb.ConfState, self uint64, current int,
	versions func(uint64) (versionRange, bool)) int {
	for target := supportedLatest; target > current; target-- {
		if len(lackingVersion(conf, self, target, versions)) == 0 {
			return target
		}
	}
	return 0
}

// versionProposal receives the outcome of the entry last proposed by
// pgraft_go_raise_cluster_version, and is nil when none is under way.  Only
// the background worker uses these two.
var (
	versionProposal chan C.int
	versionProposed struct {
		term    uint64
		version int
	}
)

// pgraft_go_raise_cluster_version proposes to raise the cluster version if
// this node leads and every member supports a higher one.  The worker calls it
// all the time, once the cluster has its ID; it does not wait.
//
// Only a leader that has applied everything from before its term does this, so
// it knows the version.  The entry names the term and has no effect if it ends
// up in the log under another leader, which decides for itself.
//
//export pgraft_go_raise_cluster_version
func pgraft_go_raise_cluster_version() {
	if int(storedVersion.Load()) >= supportedLatest {
		return
	}
	if versionProposal != nil {
		select {
		case rc := <-versionProposal:
			versionProposal = nil
			if rc != 0 {
				versionProposed.version = 0 // try again
			}
		default:
			return
		}
	}

	term := uint64(pgraft_go_settled_term())
	node, ok := liveNode()
	if term == 0 || !ok {
		return
	}
	current := int(storedVersion.Load())
	target := versionToRaise(getConfState(), raftConfig.ID, current, connectedVersions)
	if target == 0 || (versionProposed.term == term && versionProposed.version == target) {
		return // nothing to do, or on its way through the apply queue
	}

	logInfo("every member supports cluster version %d, raising it from %d", target, clusterVersion())
	versionProposed.term, versionProposed.version = term, target
	entry := fmt.Sprintf(`{"type": "cluster_version", "version": %d, "term": %d}`, target, term)
	versionProposal = runProposal(func() error {
		err := proposeAndWait(node, []byte(entry))
		if err != nil {
			debugLog("raising the cluster version was not confirmed: %v", err)
		}
		return err
	})
}

// pgraft_go_set_cluster_version is told the version of the store before raft
// starts, and later before the store takes over a new one.  It returns 0, or
// -1 if this build does not support the version and must not go on.  Either
// way it gives the versions that this build supports.
//
// A peer that is connected and too old for the new version is cut off.  It
// tries to connect again, and the handshake says why it cannot.
//
//export pgraft_go_set_cluster_version
func pgraft_go_set_cluster_version(version C.int, oldest, latest *C.int) C.int {
	*oldest, *latest = featureOldest, C.int(supportedLatest)
	v := int(version)
	if v != 0 && (v < featureOldest || v > supportedLatest) {
		return -1
	}
	if int64(v) <= storedVersion.Load() {
		return 0
	}
	storedVersion.Store(int64(v))
	dropOlderPeers(v)
	return 0
}

// dropOlderPeers closes the connections to peers that do not support a version.
func dropOlderPeers(version int) {
	connMutex.RLock()
	defer connMutex.RUnlock()
	for id, mc := range connections {
		if mc == nil || mc.Conn == nil {
			continue
		}
		if latest := clientMembers.get(id).API; latest < version {
			logWarning("closing the connection to node %d: the cluster now runs at cluster version %d, "+
				"and its release of pgraft supports versions up to %d", id, version, latest)
			mc.Conn.Close()
		}
	}
}

// announceTestBuild says in the log that this library was built for tests.
func announceTestBuild() {
	if supportedLatest != featureLatest {
		logWarning("this Go library was built for tests: it supports cluster versions up to %d, not %d",
			supportedLatest, featureLatest)
	}
}
