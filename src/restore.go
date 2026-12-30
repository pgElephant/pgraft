package main

// Starting a new cluster from an exported snapshot.
//
// pgraft.snapshot_export() writes the store to a file, and with
// pgraft.initial_snapshot set every member of a new cluster starts from a copy
// of that file.  The C side (pgraft_snapshot.c) reads and checks the file; here
// its store becomes the raft snapshot the member starts with.  The snapshot
// has the raft index the store had, term 1, and the members that
// pgraft.initial_cluster lists, all of them voters.  Nothing of the raft log or
// the membership of the old cluster is taken over.
//
// Every member makes that snapshot by itself, so all of them must make the
// same one: raft would take two different ones for the same and the stores
// would differ for good.  The origin of a member says how its state began, and
// members that began differently exchange no raft messages:
//
//   - A member that started from a file has as its origin a digest of the
//     file and of pgraft.initial_cluster.  It talks only to members with the
//     same origin, and to those that joined the running cluster later and have
//     no state of their own.
//   - A member that joined says so.
//   - Any other member has no origin.  Members of older releases are the same.
//
// A member tells its origin with the description it sends on every new
// connection (client_peer.go).  A member that started from a file withholds
// every other message until it knows the other side's.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

const (
	originFile     = "pgraft_origin.json"
	originJoined   = "joined"
	originRestored = "restored:" // followed by the digest
)

// restoreRequest is what the C side made of pgraft.initial_snapshot.
type restoreRequest struct {
	path   string // empty: the setting is not used
	failed string // why the file cannot be used, or empty
	digest string
	index  uint64 // raft index of the store
	image  []byte // the store, with the ID of the new cluster
}

// originRecord is kept in the data directory, next to the raft state.
type originRecord struct {
	Origin   string `json:"origin"`
	Snapshot string `json:"snapshot,omitempty"`
	Index    uint64 `json:"index,omitempty"`
	Time     string `json:"time,omitempty"`
}

// nodeOrigin is this member's own origin.  It is set before the member has any
// connection and does not change afterwards.
var nodeOrigin string

func readOrigin(dataDir string) (originRecord, error) {
	var rec originRecord
	path := filepath.Join(dataDir, originFile)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil || rec.Origin == "" {
		return rec, fmt.Errorf("%s is damaged; it records how the raft state in %s began", path, dataDir)
	}
	return rec, nil
}

func writeOrigin(dataDir string, rec originRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, originFile)
	tmp := path + ".tmp"
	if err := writeFileSync(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// existingRaftState returns the path of a file with raft state in the data
// directory, or "".  A start that failed early leaves an empty log behind,
// which is no state.
func existingRaftState(dataDir string) (string, error) {
	entries, err := os.ReadDir(dataDir)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if _, ok := stateFileOwner(e.Name()); !ok || strings.HasSuffix(e.Name(), "_members.json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return "", err
		}
		if info.Size() > 0 {
			return filepath.Join(dataDir, e.Name()), nil
		}
	}
	return "", nil
}

// checkRestore says whether this start is to begin from the snapshot file.
// storeIndex is the raft index of the key/value store found in the data
// directory.  Nothing is written before this has succeeded.
//
// The setting may stay on after the restore, as it does when a node is
// restarted before somebody has removed it.  It is then ignored, also if the
// file is gone.
func checkRestore(dataDir string, r restoreRequest, joining, force bool, storeIndex uint64) (bool, error) {
	if r.path == "" {
		return false, nil
	}
	state, err := existingRaftState(dataDir)
	if err != nil {
		return false, err
	}
	if state != "" {
		rec, err := readOrigin(dataDir)
		if err != nil {
			return false, err
		}
		if strings.HasPrefix(rec.Origin, originRestored) && rec.Snapshot == r.path {
			logWarning("pgraft.initial_snapshot is still set, but this node already started from "+
				"%s at %s, so the setting is ignored; remove it from the configuration", rec.Snapshot, rec.Time)
			return false, nil
		}
		return false, fmt.Errorf("pgraft.initial_snapshot refused: this node already has raft state, "+
			"in %s; a snapshot can only start a new cluster, on nodes whose pgraft.data_dir is empty", state)
	}
	switch {
	case storeIndex > 0:
		return false, fmt.Errorf("pgraft.initial_snapshot refused: %s already holds a key/value store, "+
			"at raft index %d; a snapshot can only start a new cluster, on nodes whose "+
			"pgraft.data_dir is empty", dataDir, storeIndex)
	case joining:
		return false, errors.New("pgraft.initial_snapshot refused: pgraft.initial_cluster_state is " +
			"'existing', but a node that joins a running cluster gets the store from its leader; " +
			"remove one of the two settings")
	case force:
		return false, errors.New("pgraft.initial_snapshot refused: pgraft.force_new_cluster is on, which " +
			"recovers a cluster from the raft state of a node; remove one of the two settings")
	case r.failed != "":
		return false, fmt.Errorf("pgraft.initial_snapshot refused: %s", r.failed)
	}
	return true, nil
}

// seedSnapshot makes a snapshot the whole state of an empty storage: every
// entry up to its index is committed, and its configuration is conf.
func seedSnapshot(st *PersistentStorage, conf raftpb.ConfState, index uint64, image []byte) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if hs, cs, err := st.MemoryStorage.InitialState(); err != nil {
		return err
	} else if last, err := st.MemoryStorage.LastIndex(); err != nil {
		return err
	} else if !raft.IsEmptyHardState(hs) || len(cs.Voters) > 0 || last > 0 {
		return errors.New("the node already has raft state")
	}

	const term = 1
	snap := raftpb.Snapshot{Data: image, Metadata: raftpb.SnapshotMetadata{
		Index: index, Term: term, ConfState: conf}}
	if err := checkWALSnapshotSize(snap); err != nil {
		return fmt.Errorf("the store in it, %d bytes, is too large: %w", len(image), err)
	}
	if err := st.MemoryStorage.ApplySnapshot(snap); err != nil {
		return err
	}
	if err := st.MemoryStorage.SetHardState(raftpb.HardState{Term: term, Commit: index}); err != nil {
		return err
	}
	// The file is renamed into place, so after a crash there is either all of
	// this or nothing, and then the next start does it again.
	return st.checkpointLocked()
}

// startOrigin settles the origin of this member and, with restore set, gives
// its empty storage the state of the snapshot file.  The origin is on disk
// before there is any raft state.
func startOrigin(st *PersistentStorage, members []clusterMember, r restoreRequest, restore, joining bool) error {
	state, err := existingRaftState(st.dataDir)
	if err != nil {
		return err
	}
	if state != "" {
		rec, err := readOrigin(st.dataDir)
		nodeOrigin = rec.Origin
		return err
	}

	switch {
	case restore:
		rec := originRecord{Origin: originRestored + r.digest, Snapshot: r.path, Index: r.index,
			Time: time.Now().UTC().Format(time.RFC3339)}
		if err := writeOrigin(st.dataDir, rec); err != nil {
			return err
		}
		nodeOrigin = rec.Origin

		var conf raftpb.ConfState
		for _, peer := range bootstrapPeers(members) {
			conf.Voters = append(conf.Voters, peer.ID)
		}
		if err := seedSnapshot(st, conf, r.index, r.image); err != nil {
			return fmt.Errorf("cannot start from the snapshot %s: %v", r.path, err)
		}
		logInfo("starting a new cluster of %d members from the snapshot %s, at raft index %d",
			len(conf.Voters), r.path, r.index)

	case joining:
		nodeOrigin = originJoined
		return writeOrigin(st.dataDir, originRecord{Origin: originJoined})

	default:
		// One can be left over from a restore that was given up.
		nodeOrigin = ""
		if err := os.Remove(filepath.Join(st.dataDir, originFile)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// sameOrigin says whether members with these origins can be in one cluster.
func sameOrigin(a, b string) bool {
	return a == b || a == originJoined || b == originJoined
}

// originGate keeps members of different origins apart.  What it knows of a
// member belongs to one connection: the member may be started anew with other
// state.
type originGate struct {
	mu     sync.Mutex
	judged map[uint64]originVerdict
}

type originVerdict struct {
	conn net.Conn
	ok   bool
}

var peerOrigins = &originGate{judged: make(map[uint64]originVerdict)}

// admits says whether raft and client messages may pass on a connection.
func (g *originGate) admits(id uint64, conn net.Conn) bool {
	g.mu.Lock()
	v, ok := g.judged[id]
	g.mu.Unlock()
	if ok && v.conn == conn {
		return v.ok
	}
	return !strings.HasPrefix(nodeOrigin, originRestored)
}

// judge takes note of what a member has said on a connection.
func (g *originGate) judge(id uint64, conn net.Conn, origin string) {
	ok := sameOrigin(nodeOrigin, origin)
	g.mu.Lock()
	g.judged[id] = originVerdict{conn: conn, ok: ok}
	g.mu.Unlock()
	if ok {
		return
	}
	if strings.HasPrefix(nodeOrigin, originRestored) && strings.HasPrefix(origin, originRestored) {
		logError("node %d did not start from the same snapshot file as this node, or its "+
			"pgraft.initial_cluster lists other members, names or addresses; the two exchange no "+
			"raft messages.  Empty the pgraft.data_dir of the one that is wrong and start it again "+
			"with the same file and list as the others", id)
		return
	}
	logError("this node and node %d cannot be in one cluster: only one of them started from the "+
		"snapshot file that pgraft.initial_snapshot names; the two exchange no raft messages.  "+
		"Every member of the new cluster has to start from that file, with an empty pgraft.data_dir", id)
}

// receive looks at a message before anything else does, and says whether it
// may pass.
func (g *originGate) receive(id uint64, conn net.Conn, msg raftpb.Message) bool {
	if isMemberDescription(msg) {
		var m memberInfo
		if err := json.Unmarshal(msg.Context[1:], &m); err == nil {
			g.judge(id, conn, m.Origin)
		}
	}
	return g.admits(id, conn)
}

func isMemberDescription(msg raftpb.Message) bool {
	return msg.Type == peerClientMessage && len(msg.Context) > 0 && msg.Context[0] == peerMember
}
