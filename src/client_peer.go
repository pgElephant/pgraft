package main

// What the members tell each other for their clients.
//
// These messages go over the peer connections, which are authenticated with
// the cluster token, as raft messages of a type of their own; raft never sees
// them.  There are these:
//
//   - a write for the leader to propose.  The member that has the client's
//     request has checked that the client may make it.  The message does not
//     name the client, so there is no name for the leader to trust;
//   - the leader's answer if it has not proposed such a write;
//   - a question about a lease for the leader, and its answer (client_lease.go);
//   - a snapshot in chunks, and the answers to it (snapshot_transfer.go);
//   - a member's name and client URLs, sent on every new connection, so that
//     each member can list them all.  They are kept in the data directory, or a
//     restarted node would not know those of a member that is down.
//
// Which versions a member supports is announced earlier, in the handshake; see
// features.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.etcd.io/raft/v3/raftpb"
)

// peerClientMessage is far from the types raft uses.
const peerClientMessage raftpb.MessageType = 1000

// The first byte of such a message.
const (
	peerWrite       = 1 // followed by the raft entry
	peerRefusal     = 2 // followed by a writeRefusal in JSON
	peerMember      = 3 // followed by a memberInfo in JSON
	peerLease       = 4 // followed by a leaseQuestion in JSON
	peerLeaseAnswer = 5 // followed by a leaseAnswer in JSON

	// A snapshot in chunks, and the answers to it: snapshot_transfer.go.
	peerSnapshot       = 6
	peerSnapshotAnswer = 7
)

const (
	announceInterval  = 500 * time.Millisecond
	maxMemberURLs     = 16
	clientMembersFile = "client_members.json"
)

// writeRefusal says that a write has not been proposed.  Without a code the
// sender should try again.
type writeRefusal struct {
	ID      string `json:"id"`
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func sendToPeer(to uint64, kind byte, payload []byte) error {
	return sendMessage(raftpb.Message{Type: peerClientMessage, From: raftConfig.ID, To: to,
		Context: append([]byte{kind}, payload...)})
}

// forwardToLeader sends an entry to the leader.  An error means that the
// leader does not get it: a message that does not arrive whole is dropped.
func forwardToLeader(leader uint64, entry []byte) error {
	if len(entry) > maxProposalBytes() {
		return errEntryTooLarge
	}
	if err := sendToPeer(leader, peerWrite, entry); err != nil {
		return fmt.Errorf("%w: %v", errNotProposed, err)
	}
	return nil
}

// receivePeerMessage takes a message from an authenticated peer.  It runs on
// the goroutine that reads the connection and must not wait.
func receivePeerMessage(from uint64, data []byte) {
	if len(data) == 0 {
		return
	}
	payload := data[1:]
	switch data[0] {
	case peerWrite:
		go proposeForPeer(from, payload)
	case peerRefusal:
		var r writeRefusal
		if err := json.Unmarshal(payload, &r); err != nil {
			logWarning("malformed message about a client's write from node %d: %v", from, err)
			return
		}
		result := writeResult{err: errNotProposed}
		if r.Code != 0 {
			result.err = &apiError{code: r.Code, message: r.Message}
		}
		clientWriter.finishID(r.ID, result)
	case peerLease:
		var q leaseQuestion
		if err := json.Unmarshal(payload, &q); err != nil {
			logWarning("malformed question about a lease from node %d: %v", from, err)
			return
		}
		go answerPeerLease(from, q)
	case peerLeaseAnswer:
		var a leaseAnswer
		if err := json.Unmarshal(payload, &a); err != nil {
			logWarning("malformed answer about a lease from node %d: %v", from, err)
			return
		}
		clientLeases.answered(a)
	case peerSnapshotAnswer:
		snapshotSends.answer(from, payload)
	case peerMember:
		var m memberInfo
		if err := json.Unmarshal(payload, &m); err != nil {
			logWarning("malformed member description from node %d: %v", from, err)
			return
		}
		clientMembers.describe(from, m)
	}
}

// proposeForPeer proposes an entry that another member has sent, and answers
// if it does not.  Without an answer the other member waits for the entry to
// be applied.
func proposeForPeer(from uint64, entry []byte) {
	defer func() {
		if p := recover(); p != nil {
			logError("panic proposing for node %d: %v\n%s", from, p, debug.Stack())
		}
	}()
	id, _, ok := parseClientEntry(entry)
	if !ok {
		logWarning("node %d sent a write that is not valid", from)
		return
	}
	ctx, cancel := context.WithTimeout(raftCtx, forwardedTimeout)
	defer cancel()
	err := proposeAsLeader(ctx, entry)
	if err == nil {
		return
	}
	refusal := writeRefusal{ID: id}
	var e *apiError
	if errors.As(err, &e) {
		refusal.Code, refusal.Message = e.code, e.message
	}
	answer, err := json.Marshal(refusal)
	if err == nil {
		err = sendToPeer(from, peerRefusal, answer)
	}
	if err != nil {
		debugLog("cannot tell node %d that its write was refused: %v", from, err)
	}
}

func sendLeaseQuestion(leader uint64, q leaseQuestion) error {
	data, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return sendToPeer(leader, peerLease, data)
}

func answerPeerLease(from uint64, q leaseQuestion) {
	defer func() {
		if p := recover(); p != nil {
			logError("panic answering node %d about a lease: %v\n%s", from, p, debug.Stack())
		}
	}()
	ctx, cancel := context.WithTimeout(raftCtx, forwardedTimeout)
	defer cancel()
	data, err := json.Marshal(answerLease(ctx, q))
	if err == nil {
		err = sendToPeer(from, peerLeaseAnswer, data)
	}
	if err != nil {
		debugLog("cannot answer node %d about lease %d: %v", from, q.Lease, err)
	}
}

// clientAPILevel is the latest cluster version this release knows.
const clientAPILevel = featureLatest

// memberInfo is what a member says about itself.  API and Oldest are the
// latest and the oldest cluster version it supports, as of its last handshake.
type memberInfo struct {
	API        int      `json:"api,omitempty"`
	Oldest     int      `json:"oldest,omitempty"`
	Name       string   `json:"name,omitempty"`
	ClientURLs []string `json:"client_urls,omitempty"`
	Origin     string   `json:"origin,omitempty"` // see restore.go
}

// memberDirectory holds what the members have said.
type memberDirectory struct {
	mu    sync.Mutex
	known map[uint64]memberInfo
	path  string // empty: not saved
	dirty bool   // known has something the file lacks
}

var clientMembers = &memberDirectory{known: make(map[uint64]memberInfo)}

// open reads what was known before a restart.  The file is a convenience: one
// that cannot be read is replaced as the members connect.
func (d *memberDirectory) open(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.path = path
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logWarning("cannot read the client URLs of the members: %v", err)
		}
		return
	}
	var saved map[uint64]memberInfo
	if err := json.Unmarshal(data, &saved); err != nil {
		logWarning("%s is damaged and is not used: %v", path, err)
		return
	}
	for id, info := range saved {
		if _, ok := d.known[id]; !ok { // it may have connected already
			d.known[id] = info
		}
	}
}

// learn records what a member says about itself.  It must not wait, as it runs
// on the goroutine that reads the connection; save does the writing.
func (d *memberDirectory) learn(id uint64, info memberInfo) {
	d.record(id, info, false)
}

// describe is learn for what a member says once it is connected.  The versions
// it supports are those of the handshake, whatever the message says.
func (d *memberDirectory) describe(id uint64, info memberInfo) {
	d.record(id, info, true)
}

func (d *memberDirectory) record(id uint64, info memberInfo, keepVersions bool) {
	urls, err := parseClientURLs("client URLs", strings.Join(info.ClientURLs, ","))
	if err != nil || len(urls) > maxMemberURLs {
		logWarning("node %d announced client URLs that are not valid", id)
		info.ClientURLs = nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	old, ok := d.known[id]
	if keepVersions {
		info.API, info.Oldest = old.API, old.Oldest
	}
	if ok && reflect.DeepEqual(old, info) {
		return
	}
	d.known[id] = info
	d.dirty = true
}

// announced records the versions a member has announced in the handshake.
func (d *memberDirectory) announced(id uint64, v versionRange) {
	d.mu.Lock()
	defer d.mu.Unlock()
	info := d.known[id]
	if info.API == v.latest && info.Oldest == v.oldest {
		return
	}
	info.API, info.Oldest = v.latest, v.oldest
	d.known[id] = info
	d.dirty = true
}

// heard notes a raft message from a member.  One that takes part without
// having said anything about itself counts as an older build until it does.
func (d *memberDirectory) heard(id uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.known[id]; !ok {
		d.known[id] = memberInfo{}
	}
}

// save writes what has changed since the last call.  Only one goroutine calls
// it, and nobody waits for the disk meanwhile.
func (d *memberDirectory) save() {
	d.mu.Lock()
	if !d.dirty || d.path == "" {
		d.mu.Unlock()
		return
	}
	d.dirty = false
	data, err := json.Marshal(d.known)
	d.mu.Unlock()

	if err == nil {
		tmp := d.path + ".tmp"
		if err = writeFileSync(tmp, data, 0600); err == nil {
			err = os.Rename(tmp, d.path)
		}
	}
	if err != nil {
		logWarning("cannot save the client URLs of the members: %v", err)
	}
}

func (d *memberDirectory) get(id uint64) memberInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.known[id]
}

// lacking returns the members of a configuration, other than self, that take
// part but have not said that they can apply the entries of the client port.
// A member never heard of does not count: a node that was added but has not
// started must not stop the clients' writes.
func (d *memberDirectory) lacking(conf raftpb.ConfState, self uint64) []uint64 {
	return d.lackingFeature(conf, self, featureClientAPI)
}

// lackingFeature is lacking for any of the features.
func (d *memberDirectory) lackingFeature(conf raftpb.ConfState, self uint64, feature int) []uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []uint64
	for _, id := range sortedMembers(conf) {
		if info, ok := d.known[id]; ok && id != self && info.API < feature {
			ids = append(ids, id)
		}
	}
	return ids
}

// refusedForMembers logs writes refused because of such members.
var refusedForMembers logLimiter

// checkMembersSupport refuses a client's write while some member could not
// apply it.  A member that skips an entry no longer has the same store as the
// others.  Releases 2.x would, but the peer handshake keeps them out; this is
// for members that connect and lack a kind of entry added since.
func checkMembersSupport(d *memberDirectory, conf raftpb.ConfState, self uint64) error {
	ids := d.lacking(conf, self)
	if len(ids) == 0 {
		return nil
	}
	refusedForMembers.log("refused a write of the client port: nodes %v have not announced that they "+
		"support it; start them, upgrade them, or remove them from the cluster", ids)
	return errMembersLack
}

// selfDescription is what this node tells the others.  A node without a client
// port says so, which replaces what they knew before.
func selfDescription(cfg *clientConfig) memberInfo {
	nodesMutex.RLock()
	addr := nodes[raftConfig.ID]
	nodesMutex.RUnlock()

	initialClusterMutex.RLock()
	defer initialClusterMutex.RUnlock()
	info := memberInfo{API: supportedLatest, Oldest: featureOldest,
		Name: memberName(initialClusterMembers, raftConfig.ID, addr), Origin: nodeOrigin}
	if cfg != nil {
		info.ClientURLs = cfg.advertise
	}
	return info
}

// announceMember sends this node's description over every new peer connection
// until raft stops.
func announceMember(info memberInfo, ctx context.Context, stop <-chan struct{}) {
	clientMembers.open(filepath.Join(raftStorage.dataDir, clientMembersFile))
	clientMembers.learn(raftConfig.ID, info)
	message, err := json.Marshal(info)
	if err != nil {
		logError("cannot encode the description of this member: %v", err)
		return
	}

	told := make(map[uint64]net.Conn)
	ticker := time.NewTicker(announceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
		}
		clientMembers.save()
		current := make(map[uint64]net.Conn)
		connMutex.RLock()
		for id, c := range connections {
			current[id] = c.Conn
		}
		connMutex.RUnlock()
		for id, conn := range current {
			if conn != nil && told[id] != conn && sendToPeer(id, peerMember, message) == nil {
				told[id] = conn
			}
		}
	}
}

// clusterMemberView is a member as the member list shows it.
type clusterMemberView struct {
	id         uint64
	name       string
	peerURL    string
	clientURLs []string
	learner    bool
}

// currentMembers returns the members of the configuration raft holds, or
// those of pgraft.initial_cluster while it holds none, in ID order.
func currentMembers() []clusterMemberView {
	initialClusterMutex.RLock()
	initial := append([]clusterMember(nil), initialClusterMembers...)
	initialClusterMutex.RUnlock()

	conf := getConfState()
	ids := sortedMembers(conf)
	if len(ids) == 0 {
		for _, m := range initial {
			conf.Voters = append(conf.Voters, m.id)
		}
		ids = sortedMembers(conf)
	}

	scheme := "http://"
	if peerTLSConfig != nil {
		scheme = "https://"
	}
	members := make([]clusterMemberView, 0, len(ids))
	nodesMutex.RLock()
	defer nodesMutex.RUnlock()
	for _, id := range ids {
		addr := nodes[id]
		info := clientMembers.get(id)
		m := clusterMemberView{id: id, name: memberName(initial, id, addr),
			clientURLs: info.ClientURLs, learner: confStateRole(conf, id) == roleLearner}
		if m.name == "" {
			m.name = info.Name
		}
		if m.name == "" {
			m.name = strconv.FormatUint(id, 10)
		}
		if addr != "" {
			m.peerURL = scheme + addr
		}
		members = append(members, m)
	}
	return members
}
