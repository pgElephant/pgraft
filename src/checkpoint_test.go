package main

// Tests for the checkpoints of the raft log, which are written while raft goes
// on: what is saved meanwhile must be in the log at every moment.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

var checkpointConf = raftpb.ConfState{Voters: []uint64{1, 2, 3}}

func snapshotAt(index, term uint64, data []byte) *raftpb.Snapshot {
	return &raftpb.Snapshot{Data: data, Metadata: raftpb.SnapshotMetadata{
		Index: index, Term: term, ConfState: checkpointConf}}
}

func restoreCheckpointIO(t *testing.T) {
	saved := checkpointIO
	t.Cleanup(func() { checkpointIO = saved })
}

// replayFile returns what a node would find that started from the log file as
// it is now.
func replayFile(path string) (*raft.MemoryStorage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	records, _, err := readWAL(data)
	if err != nil {
		return nil, err
	}
	ms := raft.NewMemoryStorage()
	return ms, replayWAL(ms, records)
}

// sameState compares two storages, whose logs may begin at different places.
func sameState(a, b *raft.MemoryStorage) error {
	ha, _, _ := a.InitialState()
	hb, _, _ := b.InitialState()
	if ha != hb {
		return fmt.Errorf("HardState %v and %v", ha, hb)
	}
	lastA, _ := a.LastIndex()
	lastB, _ := b.LastIndex()
	if lastA != lastB {
		return fmt.Errorf("last index %d and %d", lastA, lastB)
	}
	firstA, _ := a.FirstIndex()
	firstB, _ := b.FirstIndex()
	for i := max(firstA, firstB); i <= lastA; i++ {
		ea, errA := a.Entries(i, i+1, 1<<40)
		eb, errB := b.Entries(i, i+1, 1<<40)
		if errA != nil || errB != nil {
			return fmt.Errorf("entry %d: %v and %v", i, errA, errB)
		}
		if ea[0].Term != eb[0].Term || !bytes.Equal(ea[0].Data, eb[0].Data) {
			return fmt.Errorf("entry %d differs", i)
		}
	}
	return nil
}

func TestWriteWALSnapshot(t *testing.T) {
	for _, data := range [][]byte{nil, {}, []byte("x"), bytes.Repeat([]byte("state"), 1000)} {
		snap := *snapshotAt(7, 3, data)
		want, err := walSnapshotRecord(nil, 5, 2, snap)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := writeWALSnapshot(&got, 5, 2, snap); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Errorf("%d bytes of data: got %x, want %x", len(data), got.Bytes(), want)
		}
	}
}

// The file is read after every save, as if the node crashed there, while
// checkpoints replace it.  Some saves overwrite entries that were not
// committed, as after a change of leader.
func TestCheckpointDuringSaves(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	model := raft.NewMemoryStorage() // what has been acknowledged
	save := func(entries []raftpb.Entry, hs raftpb.HardState) {
		if err := ps.SaveReady(raftpb.Snapshot{}, entries, hs); err != nil {
			t.Fatal(err)
		}
		model.Append(entries)
		model.SetHardState(hs)
	}
	save(testEntries(1, 20, 1), raftpb.HardState{Term: 1, Commit: 20})

	var commit atomic.Uint64
	commit.Store(20)
	stop := make(chan struct{})
	var taken int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var last uint64
		for {
			select {
			case <-stop:
				return
			default:
			}
			index := commit.Load()
			if index <= last {
				continue
			}
			last = index
			image := bytes.Repeat([]byte{byte(index)}, 200000)
			if _, err := ps.checkpoint(context.Background(), snapshotAt(index, 0, image), index-10); err != nil {
				t.Errorf("checkpoint at %d: %v", index, err)
				return
			}
			taken++
		}
	}()

	rnd := rand.New(rand.NewSource(1))
	term, last := uint64(1), uint64(20)
	for i := 0; i < 400 && !t.Failed(); i++ {
		from := last + 1
		if rnd.Intn(5) == 0 {
			term++
			from = commit.Load() + 1 + uint64(rnd.Intn(int(last-commit.Load())+1))
		}
		to := from + uint64(rnd.Intn(6))
		entries := testEntries(from, to, term)
		for j := range entries {
			entries[j].Data = bytes.Repeat([]byte{byte(i)}, rnd.Intn(30000))
		}
		last = to
		c := commit.Load() + uint64(rnd.Intn(int(last-commit.Load())+1))
		save(entries, raftpb.HardState{Term: term, Vote: uint64(rnd.Intn(3)), Commit: c})
		commit.Store(c)

		onDisk, err := replayFile(ps.walPath())
		if err == nil {
			err = sameState(onDisk, model)
		}
		if err != nil {
			t.Fatalf("after save %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if taken < 5 {
		t.Errorf("only %d checkpoints were taken", taken)
	}
	if err := sameState(ps.MemoryStorage, model); err != nil {
		t.Errorf("in memory: %v", err)
	}

	// The storage has just what its file says.
	onDisk, err := replayFile(ps.walPath())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := onDisk.Snapshot()
	want, _ := ps.Snapshot()
	first, _ := onDisk.FirstIndex()
	wantFirst, _ := ps.FirstIndex()
	if got.Metadata.Index != want.Metadata.Index || got.Metadata.Term != want.Metadata.Term ||
		!bytes.Equal(got.Data, want.Data) || first != wantFirst {
		t.Errorf("on disk snapshot %d and first entry %d, in memory %d and %d",
			got.Metadata.Index, first, want.Metadata.Index, wantFirst)
	}
	ps.Close()
}

// heldCheckpoint starts a checkpoint at index 15 of a log of 20 entries, and
// returns when it has begun to write.  It goes on when release is closed.
func heldCheckpoint(t *testing.T, ctx context.Context) (ps *PersistentStorage, dir string, release chan struct{}, result chan error) {
	t.Helper()
	restoreCheckpointIO(t)
	dir = t.TempDir()
	ps = mustOpen(t, dir)
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, 20, 2),
		raftpb.HardState{Term: 2, Commit: 20}); err != nil {
		t.Fatal(err)
	}

	release, result = make(chan struct{}), make(chan error, 1)
	begun := make(chan struct{})
	var once sync.Once
	checkpointIO.write = func(f *os.File, p []byte) (int, error) {
		once.Do(func() { close(begun) })
		<-release
		return f.Write(p)
	}
	go func() {
		_, err := ps.checkpoint(ctx, snapshotAt(15, 0, []byte("state")), 10)
		result <- err
	}()
	<-begun
	return ps, dir, release, result
}

func checkNoTemporaryFile(t *testing.T, ps *PersistentStorage) {
	t.Helper()
	if _, err := os.Stat(ps.walPath() + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("the temporary file is still there (%v)", err)
	}
}

func snapshotIndex(ps *PersistentStorage) uint64 {
	snap, _ := ps.Snapshot()
	return snap.Metadata.Index
}

func TestSaveDoesNotWaitForCheckpoint(t *testing.T) {
	ps, dir, release, result := heldCheckpoint(t, context.Background())
	hs := raftpb.HardState{Term: 3, Vote: 2, Commit: 24}
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(21, 25, 3), hs); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		t.Fatalf("the checkpoint has ended: %v", err)
	default:
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	checkLog(t, ps, 11, 25)
	if err := ps.Append(testEntries(26, 26, 3)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 11, 26)
	if got, _, _ := ps.InitialState(); got != hs || snapshotIndex(ps) != 15 {
		t.Errorf("HardState %v, snapshot at %d", got, snapshotIndex(ps))
	}
}

// A snapshot from the leader replaces the log while an older one is written.
func TestSnapshotReceivedDuringCheckpoint(t *testing.T) {
	ps, dir, release, result := heldCheckpoint(t, context.Background())
	hs := raftpb.HardState{Term: 4, Commit: 100}
	if err := ps.SaveReady(*snapshotAt(100, 4, []byte("newer")), nil, hs); err != nil {
		t.Fatal(err)
	}
	if err := ps.Append(testEntries(101, 103, 4)); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-result; err != raft.ErrSnapOutOfDate {
		t.Fatalf("the checkpoint ended with %v", err)
	}
	checkNoTemporaryFile(t, ps)
	if err := ps.Append(testEntries(104, 104, 4)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 101, 104)
	if got, _, _ := ps.InitialState(); got != hs || snapshotIndex(ps) != 100 {
		t.Errorf("HardState %v, snapshot at %d", got, snapshotIndex(ps))
	}
}

func TestStopDuringCheckpoint(t *testing.T) {
	for _, closed := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		ps, dir, release, result := heldCheckpoint(t, ctx)
		want := errLogClosed
		if closed {
			ps.Close()
		} else {
			want = context.Canceled
			cancel()
		}
		close(release)
		if err := <-result; !errors.Is(err, want) {
			t.Errorf("closed=%v: the checkpoint ended with %v", closed, err)
		}
		cancel()
		checkNoTemporaryFile(t, ps)
		ps.Close()

		ps = mustOpen(t, dir)
		checkLog(t, ps, 1, 20)
		ps.Close()
	}
}

// Whatever fails, nothing that was saved is lost, and the storage goes on
// unless it cannot know what is on disk.
func TestCheckpointFailures(t *testing.T) {
	failure := errors.New("no luck")
	var ps *PersistentStorage
	count := 0
	for _, c := range []struct {
		name   string
		broken bool
		fail   func()
	}{
		{"write", false, func() {
			checkpointIO.write = func(f *os.File, p []byte) (int, error) {
				n, _ := f.Write(p[:len(p)/2])
				return n, failure
			}
		}},
		{"write of what was saved meanwhile", false, func() {
			checkpointIO.write = func(f *os.File, p []byte) (int, error) {
				if count++; count == 5 { // saved after the snapshot was written
					ps.Append(testEntries(21, 21, 2))
				} else if count > 6 {
					return 0, failure
				}
				return f.Write(p)
			}
		}},
		{"sync", false, func() {
			checkpointIO.sync = func(*os.File) error { return failure }
		}},
		{"rename", false, func() {
			checkpointIO.rename = func(string, string) error { return failure }
		}},
		{"rename that was carried out", true, func() {
			checkpointIO.rename = func(from, to string) error {
				os.Rename(from, to)
				return failure
			}
		}},
		{"sync of the directory", true, func() {
			checkpointIO.syncDir = func(string) error { return failure }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			restoreCheckpointIO(t)
			good := checkpointIO
			dir := t.TempDir()
			ps = mustOpen(t, dir)
			hs := raftpb.HardState{Term: 2, Vote: 3, Commit: 20}
			if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, 20, 2), hs); err != nil {
				t.Fatal(err)
			}
			count = 0
			c.fail()
			if _, err := ps.checkpoint(context.Background(), snapshotAt(15, 0, []byte("state")), 10); err == nil {
				t.Fatal("no error")
			}
			checkpointIO = good
			checkNoTemporaryFile(t, ps)
			if first, _ := ps.FirstIndex(); first != 1 || snapshotIndex(ps) != 0 {
				t.Errorf("in memory the log begins at %d and the snapshot is at %d", first, snapshotIndex(ps))
			}

			last, _ := ps.LastIndex()
			err := ps.Append(testEntries(last+1, last+1, 2))
			if (err != nil) != c.broken {
				t.Errorf("saving after the failure: %v", err)
			}
			if err == nil {
				last++
				if _, err := ps.checkpoint(context.Background(), snapshotAt(16, 0, []byte("state")), 10); err != nil {
					t.Errorf("the next checkpoint: %v", err)
				}
			}
			ps.Close()

			ps = mustOpen(t, dir)
			defer ps.Close()
			if got, _ := ps.LastIndex(); got != last {
				t.Errorf("the log ends at %d, not %d", got, last)
			}
			if got, _, _ := ps.InitialState(); got != hs {
				t.Errorf("HardState %v", got)
			}
		})
	}
}

func TestUnfinishedCheckpointIsRemoved(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	ps.Append(testEntries(1, 3, 1))
	ps.Close()
	if err := os.WriteFile(ps.walPath()+".tmp", []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 1, 3)
	checkNoTemporaryFile(t, ps)
}

// memoryPeer is a member that keeps its log in memory.
type memoryPeer struct {
	node    raft.Node
	storage *raft.MemoryStorage
}

// The leader stores a snapshot of a large store, on a disk so slow that it
// takes several election timeouts.  It must go on leading and committing, and
// write the store only once.
func TestLeaderStaysDuringSnapshot(t *testing.T) {
	restoreCheckpointIO(t)
	const (
		imageSize = 32 << 20
		tick      = 10 * time.Millisecond
		election  = 50 // ticks
	)
	var written atomic.Int64
	checkpointIO.write = func(f *os.File, p []byte) (int, error) {
		time.Sleep(time.Duration(len(p)) * (6 * election * tick) / imageSize)
		written.Add(int64(len(p)))
		return f.Write(p)
	}

	savedStorage, savedLast, savedRetry := raftStorage, snapshotLastIndex, checkpointRetryAt
	savedCtx, savedCancel, savedStop := raftCtx, raftCancel, stopChan
	raftStorage = mustOpen(t, t.TempDir())
	raftCtx, raftCancel = context.WithCancel(context.Background())
	stopChan = make(chan struct{})
	var wg sync.WaitGroup
	t.Cleanup(func() {
		raftCancel()
		wg.Wait()
		raftGoroutines.Wait()
		raftStorage.Close()
		raftStorage, snapshotLastIndex, checkpointRetryAt = savedStorage, savedLast, savedRetry
		raftCtx, raftCancel, stopChan = savedCtx, savedCancel, savedStop
	})

	start := *snapshotAt(1, 1, nil)
	if err := raftStorage.SaveReady(start, nil, raftpb.HardState{Term: 1, Commit: 1}); err != nil {
		t.Fatal(err)
	}
	config := func(id uint64, st raft.Storage) *raft.Config {
		return &raft.Config{ID: id, ElectionTick: election, HeartbeatTick: 1, Storage: st, Applied: 1,
			MaxInflightMsgs: 256, MaxSizePerMsg: 1 << 20, PreVote: true, CheckQuorum: true}
	}
	nodes := map[uint64]raft.Node{1: raft.RestartNode(config(1, raftStorage))}
	peers := make(map[uint64]memoryPeer)
	for id := uint64(2); id <= 3; id++ {
		st := raft.NewMemoryStorage()
		st.ApplySnapshot(start)
		st.SetHardState(raftpb.HardState{Term: 1, Commit: 1})
		peers[id] = memoryPeer{raft.RestartNode(config(id, st)), st}
		nodes[id] = peers[id].node
	}

	// Each member has a loop like the Ready loop.
	begin, finished := make(chan struct{}), make(chan checkpointResult, 1)
	var committed atomic.Uint64
	for id := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			node := nodes[id]
			defer node.Stop()
			ticker := time.NewTicker(tick)
			defer ticker.Stop()
			var start, done = begin, checkpointDone
			if id != 1 {
				start, done = nil, nil
			}
			for {
				select {
				case <-raftCtx.Done():
					return
				case <-ticker.C:
					node.Tick()
				case <-start:
					start = nil
					startCheckpoint(raftCtx, committed.Load(), checkpointConf, 5,
						func() []byte { return make([]byte, imageSize) })
				case r := <-done:
					finishCheckpoint(r)
					finished <- r
				case rd := <-node.Ready():
					if id == 1 {
						if err := raftStorage.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
							t.Errorf("save: %v", err)
						}
					} else {
						st := peers[id].storage
						st.Append(rd.Entries)
						if !raft.IsEmptyHardState(rd.HardState) {
							st.SetHardState(rd.HardState)
						}
					}
					for _, m := range rd.Messages {
						if to := nodes[m.To]; to != nil {
							go to.Step(raftCtx, m)
						}
					}
					if n := len(rd.CommittedEntries); n > 0 && id == 1 {
						committed.Store(rd.CommittedEntries[n-1].Index)
					}
					node.Advance()
				}
			}
		}()
	}

	leader := nodes[1]
	propose := func() {
		ctx, cancel := context.WithTimeout(raftCtx, 5*time.Second)
		defer cancel()
		if err := leader.Propose(ctx, []byte("entry")); err != nil {
			t.Fatalf("propose: %v", err)
		}
	}
	leader.Campaign(raftCtx)
	propose()
	for i := 0; i < 20; i++ {
		propose()
	}
	deadline := time.Now().Add(10 * time.Second)
	for committed.Load() < 20 {
		if time.Now().After(deadline) {
			t.Fatal("nothing is committed")
		}
		time.Sleep(tick)
	}
	term, before := leader.Status().Term, committed.Load()

	close(begin)
	began := time.Now()
	for {
		select {
		case r := <-finished:
			took := time.Since(began)
			if r.err != nil {
				t.Fatal(r.err)
			}
			if took < 3*election*tick {
				t.Errorf("the snapshot took only %v, which shows nothing", took)
			}
			if st := leader.Status(); st.RaftState != raft.StateLeader || st.Term != term {
				t.Errorf("after the snapshot the node is %v in term %d, not the leader in term %d",
					st.RaftState, st.Term, term)
			}
			if n := committed.Load() - before; n < 20 {
				t.Errorf("only %d entries were committed in %v", n, took)
			}
			if n := written.Load(); n > imageSize*3/2 {
				t.Errorf("%d bytes were written for a store of %d", n, imageSize)
			}
			if first, _ := raftStorage.FirstIndex(); first != r.index-5+1 || snapshotLastIndex != r.index {
				t.Errorf("the log begins at %d, and the snapshot is at %d", first, snapshotLastIndex)
			}
			return
		case <-time.After(tick):
			propose()
		}
	}
}
