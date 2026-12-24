package main

import (
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

// statSnapshot is the value of every counter the Ready observer moves.
type statSnapshot struct {
	committed, leaderChanges, elections, snapshots, timed, timeUs uint64
}

func readStats() statSnapshot {
	return statSnapshot{
		committed:     statEntriesCommitted.Load(),
		leaderChanges: statLeaderChanges.Load(),
		elections:     statElections.Load(),
		snapshots:     statSnapshotsReceived.Load(),
		timed:         statCommitsTimed.Load(),
		timeUs:        statCommitTimeUs.Load(),
	}
}

func (s statSnapshot) since(base statSnapshot) statSnapshot {
	return statSnapshot{
		committed:     s.committed - base.committed,
		leaderChanges: s.leaderChanges - base.leaderChanges,
		elections:     s.elections - base.elections,
		snapshots:     s.snapshots - base.snapshots,
		timed:         s.timed - base.timed,
		timeUs:        s.timeUs - base.timeUs,
	}
}

func entries(indexes ...uint64) []raftpb.Entry {
	out := make([]raftpb.Entry, 0, len(indexes))
	for _, i := range indexes {
		out = append(out, raftpb.Entry{Index: i, Term: 1})
	}
	return out
}

// An election this node starts is counted once, however often raft reports
// the same HardState, and a leader is counted when it becomes known.
func TestObserverElectionAndLeader(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{})
	base := readStats()
	now := time.Now()

	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 0, RaftState: raft.StateCandidate},
		HardState: raftpb.HardState{Term: 1, Vote: 1},
	}, 1, now)
	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 1, RaftState: raft.StateLeader},
	}, 1, now)
	// Only the commit index moved.
	o.observe(raft.Ready{HardState: raftpb.HardState{Term: 1, Vote: 1, Commit: 1}}, 1, now)

	got := readStats().since(base)
	if got.elections != 1 || got.leaderChanges != 1 {
		t.Fatalf("elections=%d leaderChanges=%d, want 1 and 1", got.elections, got.leaderChanges)
	}

	// Leadership is lost and another node wins; a vote for it is no election
	// of ours.
	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 0, RaftState: raft.StateFollower},
		HardState: raftpb.HardState{Term: 2, Vote: 2, Commit: 1},
	}, 1, now)
	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 2, RaftState: raft.StateFollower},
	}, 1, now)

	got = readStats().since(base)
	if got.elections != 1 || got.leaderChanges != 2 {
		t.Fatalf("elections=%d leaderChanges=%d, want 1 and 2", got.elections, got.leaderChanges)
	}
}

// A vote for itself that was already on disk belongs to an earlier run.
func TestObserverRestartDoesNotRecountElection(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{Term: 7, Vote: 1, Commit: 10})
	base := readStats()
	now := time.Now()

	o.observe(raft.Ready{HardState: raftpb.HardState{Term: 7, Vote: 1, Commit: 11}}, 1, now)
	if got := readStats().since(base); got.elections != 0 {
		t.Fatalf("elections=%d after a restart, want 0", got.elections)
	}

	o.observe(raft.Ready{HardState: raftpb.HardState{Term: 8, Vote: 1, Commit: 11}}, 1, now)
	if got := readStats().since(base); got.elections != 1 {
		t.Fatalf("elections=%d after a new election, want 1", got.elections)
	}
}

// The leader times an entry from its append to its commit.
func TestObserverCommitTime(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{})
	base := readStats()
	t0 := time.Now()

	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 1, RaftState: raft.StateLeader},
		Entries:   entries(5, 6),
	}, 1, t0)
	o.observe(raft.Ready{CommittedEntries: entries(5)}, 1, t0.Add(2*time.Millisecond))
	o.observe(raft.Ready{CommittedEntries: entries(6)}, 1, t0.Add(5*time.Millisecond))

	got := readStats().since(base)
	if got.committed != 2 || got.timed != 2 || got.timeUs != 7000 {
		t.Fatalf("committed=%d timed=%d timeUs=%d, want 2, 2 and 7000",
			got.committed, got.timed, got.timeUs)
	}
	if len(o.appended) != 0 {
		t.Fatalf("%d entries still being timed", len(o.appended))
	}
}

// A follower counts commits but times none, and a leader that steps down
// forgets what it was timing.
func TestObserverFollowerTimesNothing(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{})
	base := readStats()
	now := time.Now()

	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 2, RaftState: raft.StateFollower},
		Entries:   entries(1, 2),
	}, 1, now)
	o.observe(raft.Ready{CommittedEntries: entries(1, 2)}, 1, now.Add(time.Millisecond))

	got := readStats().since(base)
	if got.committed != 2 || got.timed != 0 {
		t.Fatalf("committed=%d timed=%d, want 2 and 0", got.committed, got.timed)
	}

	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 1, RaftState: raft.StateLeader},
		Entries:   entries(3),
	}, 1, now)
	o.observe(raft.Ready{
		SoftState: &raft.SoftState{Lead: 2, RaftState: raft.StateFollower},
	}, 1, now)
	o.observe(raft.Ready{CommittedEntries: entries(3)}, 1, now.Add(time.Millisecond))

	if got := readStats().since(base); got.timed != 0 {
		t.Fatalf("timed=%d after stepping down, want 0", got.timed)
	}
}

func TestObserverSnapshotReceived(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{})
	base := readStats()

	o.observe(raft.Ready{
		Snapshot: raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 9, Term: 1}},
	}, 1, time.Now())

	if got := readStats().since(base); got.snapshots != 1 {
		t.Fatalf("snapshots=%d, want 1", got.snapshots)
	}
}

func TestCountProposal(t *testing.T) {
	proposals, failed := statProposals.Load(), statProposalsFailed.Load()

	countProposal(nil)
	countProposal(raft.ErrProposalDropped)

	if n := statProposals.Load() - proposals; n != 2 {
		t.Fatalf("proposals=%d, want 2", n)
	}
	if n := statProposalsFailed.Load() - failed; n != 1 {
		t.Fatalf("failed proposals=%d, want 1", n)
	}
}

// Only a leader reports peers, and it leaves itself out.
func TestCollectPeerStats(t *testing.T) {
	now := time.Now()

	peerLastHeardMutex.Lock()
	savedHeard, savedWindow := peerLastHeard, peerActivityWindow
	peerLastHeard = map[uint64]time.Time{
		2: now.Add(-40 * time.Millisecond),
		3: now.Add(-10 * time.Second),
	}
	peerActivityWindow = time.Second
	peerLastHeardMutex.Unlock()
	defer func() {
		peerLastHeardMutex.Lock()
		peerLastHeard, peerActivityWindow = savedHeard, savedWindow
		peerLastHeardMutex.Unlock()
	}()

	var status raft.Status
	status.ID = 1
	status.RaftState = raft.StateLeader
	status.Progress = map[uint64]tracker.Progress{
		1: {Match: 20, Next: 21, State: tracker.StateReplicate},
		4: {Match: 0, Next: 1, State: tracker.StateProbe, IsLearner: true},
		3: {Match: 12, Next: 13, State: tracker.StateSnapshot},
		2: {Match: 20, Next: 21, State: tracker.StateReplicate},
	}

	peers := collectPeerStats(status, now)
	if len(peers) != 3 {
		t.Fatalf("%d peers, want 3", len(peers))
	}
	if peers[0].id != 2 || peers[1].id != 3 || peers[2].id != 4 {
		t.Fatalf("peers not in ID order: %+v", peers)
	}
	if !peers[0].active || peers[0].lastContactMs != 40 || peers[0].match != 20 {
		t.Fatalf("peer 2: %+v", peers[0])
	}
	if peers[1].active || peers[1].lastContactMs != 10000 || peers[1].state != tracker.StateSnapshot {
		t.Fatalf("peer 3: %+v", peers[1])
	}
	if peers[2].active || peers[2].lastContactMs != -1 || !peers[2].learner {
		t.Fatalf("peer 4: %+v", peers[2])
	}

	status.RaftState = raft.StateFollower
	if peers := collectPeerStats(status, now); len(peers) != 0 {
		t.Fatalf("a follower reported %d peers", len(peers))
	}
}

// Entries raft delivers again after a restart were counted when they were
// first committed.
func TestObserverReplayNotCounted(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{Term: 1, Commit: 7})
	o.counted = 5
	base := readStats()
	now := time.Now()

	o.observe(raft.Ready{CommittedEntries: entries(3, 4)}, 1, now)
	o.observe(raft.Ready{CommittedEntries: entries(5, 6, 7)}, 1, now)
	o.observe(raft.Ready{CommittedEntries: entries(8)}, 1, now)
	if got := readStats().since(base); got.committed != 3 {
		t.Fatalf("committed=%d, want 3", got.committed)
	}
}
