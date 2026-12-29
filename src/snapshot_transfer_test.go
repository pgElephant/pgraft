package main

// Tests for snapshots sent in chunks: over a slow connection, over one that
// breaks, across a change of leader, and with input that is not valid.  Leader
// and member run in this process, joined by a connection the test controls.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// slowConn delivers what is written at a limited rate.  Like a socket with
// large buffers it takes a write at once, so whatever is written waits behind
// all that was written before.
type slowConn struct {
	net.Conn
	queue  chan []byte
	closed chan struct{}
	once   sync.Once
}

func newSlowConn(conn net.Conn, bytesPerSecond int) *slowConn {
	c := &slowConn{Conn: conn, queue: make(chan []byte, 1<<16), closed: make(chan struct{})}
	go func() {
		due := time.Now()
		for {
			select {
			case <-c.closed:
				return
			case b := <-c.queue:
				if now := time.Now(); due.Before(now) {
					due = now
				}
				due = due.Add(time.Duration(len(b)) * time.Second / time.Duration(bytesPerSecond))
				time.Sleep(time.Until(due))
				if _, err := c.Conn.Write(b); err != nil {
					return
				}
			}
		}
	}()
	return c
}

func (c *slowConn) Write(b []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case c.queue <- bytes.Clone(b):
		return len(b), nil
	}
}

func (c *slowConn) SetWriteDeadline(time.Time) error { return nil }

func (c *slowConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// transferFixture is a leader, node 1, and a member, node 2.
type transferFixture struct {
	t         *testing.T
	ctx       context.Context
	sends     *snapshotSender
	reports   chan raft.SnapshotStatus
	delivered chan raftpb.Message
	other     func(raftpb.Message) // called by the member for other messages
}

func newTransferFixture(t *testing.T, stall time.Duration) *transferFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f := &transferFixture{
		t: t, ctx: ctx,
		reports:   make(chan raft.SnapshotStatus, 16),
		delivered: make(chan raftpb.Message, 16),
	}
	f.sends = &snapshotSender{
		running: make(map[uint64]*snapshotSend),
		report:  func(_ uint64, status raft.SnapshotStatus) { f.reports <- status },
	}

	oldConfig, oldStall := raftConfig, snapshotStallTimeout
	raftConfig, snapshotStallTimeout = &raft.Config{ID: 1}, stall
	connMutex.Lock()
	oldConns := connections
	connections = make(map[uint64]*ManagedConnection)
	connMutex.Unlock()

	t.Cleanup(func() {
		cancel()
		connMutex.Lock()
		for _, mc := range connections {
			mc.Conn.Close()
		}
		connMutex.Unlock()
		raftGoroutines.Wait()
		waitFor(t, "the member to drop its snapshot", func() bool { return !receiving() })
		connMutex.Lock()
		connections = oldConns
		connMutex.Unlock()
		raftConfig, snapshotStallTimeout = oldConfig, oldStall
	})
	return f
}

func receiving() bool {
	snapshotSlot.mu.Lock()
	defer snapshotSlot.mu.Unlock()
	return snapshotSlot.current != nil
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !f(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
	}
}

// connect joins the two nodes by a new connection, which it returns.
func (f *transferFixture) connect(bytesPerSecond int) net.Conn {
	a, b := net.Pipe()
	leaderEnd, memberEnd := newSlowConn(a, bytesPerSecond), newSlowConn(b, 1<<30)
	registerConn(2, leaderEnd)

	go func() {
		defer dropConn(2, leaderEnd)
		readTestFrames(leaderEnd, func(m raftpb.Message) {
			if m.Type == peerClientMessage && m.Context[0] == peerSnapshotAnswer {
				f.sends.answer(m.From, m.Context[1:])
			}
		})
	}()
	r := f.receiver(memberEnd)
	go func() {
		defer r.close()
		readTestFrames(memberEnd, func(m raftpb.Message) {
			if m.Type == peerClientMessage && r.take(m.Context) {
				return
			}
			if f.other != nil {
				f.other(m)
			}
		})
	}()
	return leaderEnd
}

func (f *transferFixture) receiver(conn net.Conn) *snapshotReceiver {
	return &snapshotReceiver{ctx: f.ctx, mc: &ManagedConnection{Conn: conn}, self: 2, peer: 1,
		deliver: func(m raftpb.Message) bool { f.delivered <- m; return true }}
}

func readTestFrames(conn net.Conn, handle func(raftpb.Message)) {
	defer conn.Close()
	for {
		var length uint32
		if readUint32(conn, &length) != nil {
			return
		}
		data, err := readFrame(conn, int(length))
		if err != nil {
			return
		}
		var m raftpb.Message
		if m.Unmarshal(data) != nil {
			return
		}
		handle(m)
	}
}

func testSnapshotMessage(term, index uint64, image []byte) raftpb.Message {
	return raftpb.Message{Type: raftpb.MsgSnap, From: 1, To: 2, Term: term,
		Snapshot: &raftpb.Snapshot{Data: image, Metadata: raftpb.SnapshotMetadata{
			Index: index, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2}},
		}}}
}

func testImage(size int) []byte {
	image := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(image)
	return image
}

func (f *transferFixture) start(m raftpb.Message) {
	f.t.Helper()
	if err := f.sends.start(f.ctx, m); err != nil {
		f.t.Fatal(err)
	}
}

func (f *transferFixture) wantReport(want raft.SnapshotStatus) {
	f.t.Helper()
	select {
	case got := <-f.reports:
		if got != want {
			f.t.Fatalf("raft was told %v, want %v", got, want)
		}
	case <-time.After(30 * time.Second):
		f.t.Fatal("raft was not told how the transfer ended")
	}
}

// wantNoMore checks that raft hears nothing further, and that the member has
// handed over n snapshots.
func (f *transferFixture) wantNoMore(n int) {
	f.t.Helper()
	raftGoroutines.Wait()
	if len(f.reports) != 0 {
		f.t.Errorf("raft was told %d more outcomes", len(f.reports))
	}
	if len(f.delivered) != n {
		f.t.Errorf("the member handed over %d snapshots, want %d", len(f.delivered), n)
	}
}

func (f *transferFixture) wantSnapshot(want raftpb.Message) {
	f.t.Helper()
	select {
	case got := <-f.delivered:
		if !bytes.Equal(got.Snapshot.Data, want.Snapshot.Data) {
			f.t.Error("the member received another image")
		}
		if got.Term != want.Term || got.Snapshot.Metadata.Index != want.Snapshot.Metadata.Index ||
			len(got.Snapshot.Metadata.ConfState.Voters) != 2 {
			f.t.Errorf("the member received %+v", got.Snapshot.Metadata)
		}
	default:
		f.t.Error("the member received no snapshot")
	}
}

// partlyReceived waits until the member has confirmed some of the snapshot.
func (f *transferFixture) partlyReceived() {
	f.t.Helper()
	waitFor(f.t, "a part of the snapshot to arrive", func() bool {
		f.sends.mu.Lock()
		s := f.sends.running[2]
		f.sends.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.got > 0
	})
}

// A transfer may take longer than the limit on its progress, and heartbeats
// get through meanwhile.
func TestLargeSnapshotOverSlowConnection(t *testing.T) {
	f := newTransferFixture(t, time.Second)
	var mu sync.Mutex
	var beats int
	var worst time.Duration
	epoch := time.Now()
	f.other = func(m raftpb.Message) {
		mu.Lock()
		defer mu.Unlock()
		beats++
		worst = max(worst, time.Since(epoch)-time.Duration(m.Commit))
	}
	f.connect(4 << 20)
	mc := peerConnection(2)

	began := time.Now()
	m := testSnapshotMessage(3, 100, testImage(10<<20))
	f.start(m)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for done := false; !done; {
		select {
		case got := <-f.reports:
			if got != raft.SnapshotFinish {
				t.Fatal("the transfer failed")
			}
			done = true
		case <-ticker.C:
			sendOnConnection(mc, raftpb.Message{Type: raftpb.MsgHeartbeat, From: 1, To: 2,
				Commit: uint64(time.Since(epoch))})
		}
	}
	if took := time.Since(began); took < 2*snapshotStallTimeout {
		t.Errorf("the transfer took only %v, too short for this test", took)
	}
	f.wantSnapshot(m)
	f.wantNoMore(0)

	// Behind the whole snapshot they would wait for more than two seconds.
	mu.Lock()
	defer mu.Unlock()
	if beats < 10 || worst > 700*time.Millisecond {
		t.Errorf("%d heartbeats arrived, the slowest after %v", beats, worst)
	}
}

func TestSnapshotSizes(t *testing.T) {
	f := newTransferFixture(t, 10*time.Second)
	f.connect(1 << 30)
	for _, size := range []int{0, 1, snapshotChunkSize, snapshotChunkSize + 1, 3*firstFrameBuffer + 7} {
		m := testSnapshotMessage(3, 100, testImage(size))
		f.start(m)
		f.wantReport(raft.SnapshotFinish)
		f.wantSnapshot(m)
	}
	f.wantNoMore(0)
}

// A connection that breaks ends the transfer, the member applies nothing, and
// the next attempt succeeds.
func TestSnapshotConnectionBreaks(t *testing.T) {
	f := newTransferFixture(t, 10*time.Second)
	conn := f.connect(1 << 20)
	m := testSnapshotMessage(3, 100, testImage(4<<20))
	f.start(m)
	f.partlyReceived()
	conn.Close()
	f.wantReport(raft.SnapshotFailure)
	f.wantNoMore(0)
	waitFor(t, "the member to drop its part", func() bool { return !receiving() })

	f.connect(1 << 30)
	f.start(m)
	f.wantReport(raft.SnapshotFinish)
	f.wantSnapshot(m)
	f.wantNoMore(0)
}

// A leader that loses its term stops, and the member drops what it has.
func TestLeaderChangesDuringSnapshot(t *testing.T) {
	f := newTransferFixture(t, 10*time.Second)
	f.connect(1 << 20)
	f.start(testSnapshotMessage(3, 100, testImage(4<<20)))
	f.partlyReceived()
	f.sends.observe(3) // still the leader
	if len(f.reports) != 0 {
		t.Fatal("the transfer was stopped in its own term")
	}
	f.sends.observe(0)
	f.wantReport(raft.SnapshotFailure)
	f.wantNoMore(0)
	waitFor(t, "the member to drop its part", func() bool { return !receiving() })

	m := testSnapshotMessage(5, 120, testImage(1<<16))
	f.start(m)
	f.wantReport(raft.SnapshotFinish)
	f.wantSnapshot(m)
	f.wantNoMore(0)
}

// raft is told one outcome if it asks for another snapshot, or for the same
// one again, while one is being sent.
func TestSnapshotReplacedDuringTransfer(t *testing.T) {
	f := newTransferFixture(t, 10*time.Second)
	f.connect(4 << 20)
	old := testSnapshotMessage(3, 100, testImage(4<<20))
	f.start(old)
	f.partlyReceived()
	current := func() *snapshotSend {
		f.sends.mu.Lock()
		defer f.sends.mu.Unlock()
		return f.sends.running[2]
	}
	running := current()
	f.start(old)
	if current() != running {
		t.Error("the same snapshot was started again")
	}
	m := testSnapshotMessage(3, 200, testImage(1<<20))
	f.start(m)
	f.wantReport(raft.SnapshotFinish)
	f.wantSnapshot(m)
	f.wantNoMore(0)
}

// A member that says nothing does not keep raft waiting for ever.
func TestSnapshotStalls(t *testing.T) {
	f := newTransferFixture(t, 300*time.Millisecond)
	a, b := net.Pipe()
	registerConn(2, newSlowConn(a, 1<<30))
	go readTestFrames(b, func(raftpb.Message) {})
	f.start(testSnapshotMessage(3, 100, testImage(1<<20)))
	f.wantReport(raft.SnapshotFailure)
	f.wantNoMore(0)
}

// What a leader sends is checked before raft sees it.
func TestSnapshotReceiverRefuses(t *testing.T) {
	header := func(change func(*raftpb.Message)) []byte {
		m := testSnapshotMessage(3, 100, nil)
		if change != nil {
			change(&m)
		}
		data, err := m.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	u64 := func(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	good := header(nil)
	sum := sha256.Sum256(append(bytes.Clone(good), "store"...))
	wrong := sha256.Sum256([]byte("stone"))

	type part struct {
		step byte
		data []byte
	}
	for _, c := range []struct {
		name   string
		parts  []part
		answer byte
	}{
		{"complete", []part{{snapshotBegin, join(u64(5), good)}, {snapshotChunk, join(u64(0), []byte("store"))},
			{snapshotEnd, sum[:]}}, snapshotDone},
		{"wrong checksum", []part{{snapshotBegin, join(u64(5), good)}, {snapshotChunk, join(u64(0), []byte("store"))},
			{snapshotEnd, wrong[:]}}, snapshotRefused},
		{"too short", []part{{snapshotBegin, join(u64(6), good)}, {snapshotChunk, join(u64(0), []byte("store"))},
			{snapshotEnd, sum[:]}}, snapshotRefused},
		{"too long", []part{{snapshotBegin, join(u64(4), good)},
			{snapshotChunk, join(u64(0), []byte("store"))}}, snapshotRefused},
		{"gap", []part{{snapshotBegin, join(u64(9), good)},
			{snapshotChunk, join(u64(1), []byte("store"))}}, snapshotRefused},
		{"empty chunk", []part{{snapshotBegin, join(u64(9), good)}, {snapshotChunk, u64(0)}}, snapshotRefused},
		{"oversized chunk", []part{{snapshotBegin, join(u64(1<<20), good)},
			{snapshotChunk, make([]byte, 9+snapshotChunkSize)}}, snapshotRefused},
		{"length beyond the limit", []part{{snapshotBegin, join(u64(1<<63), good)}}, snapshotRefused},
		{"no length", []part{{snapshotBegin, []byte{1}}}, snapshotRefused},
		{"another type", []part{{snapshotBegin, join(u64(5),
			header(func(m *raftpb.Message) { m.Type = raftpb.MsgApp }))}}, snapshotRefused},
		{"another sender", []part{{snapshotBegin, join(u64(5),
			header(func(m *raftpb.Message) { m.From = 3 }))}}, snapshotRefused},
		{"nothing follows", []part{{snapshotBegin, join(u64(5), good)}}, snapshotRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTransferFixture(t, 200*time.Millisecond)
			a, b := net.Pipe()
			defer a.Close()
			answers := make(chan byte, 16)
			go readTestFrames(b, func(m raftpb.Message) {
				if m.Context[1] != snapshotGot {
					answers <- m.Context[1]
				}
			})
			r := f.receiver(a)
			for _, p := range c.parts {
				r.take(join([]byte{peerSnapshot, p.step}, u64(7), p.data))
			}
			select {
			case got := <-answers:
				if got != c.answer {
					t.Errorf("answer %d, want %d", got, c.answer)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no answer")
			}
			want := 0
			if c.answer == snapshotDone {
				want = 1
			}
			f.wantNoMore(want)
		})
	}
}

// Only one snapshot is received at a time, and a later leader's goes first.
func TestIncomingSnapshotSlot(t *testing.T) {
	incoming := func(from, term uint64) *incomingSnapshot {
		return &incomingSnapshot{from: from, msg: raftpb.Message{Term: term}, stopped: make(chan struct{})}
	}
	var slot incomingSlot
	first, again, later := incoming(1, 3), incoming(1, 3), incoming(3, 4)
	if slot.claim(first) != nil || slot.claim(again) != nil || slot.claim(later) != nil {
		t.Fatal("a snapshot was refused")
	}
	for _, in := range []*incomingSnapshot{first, again} {
		select {
		case <-in.stopped:
		default:
			t.Error("a replaced snapshot was not stopped")
		}
		if slot.release(in) {
			t.Error("a replaced snapshot still counts as the one received")
		}
	}
	if slot.claim(incoming(1, 3)) == nil || slot.claim(incoming(1, 4)) == nil {
		t.Error("the snapshot of the latest leader was replaced")
	}
	if !slot.release(later) {
		t.Error("the snapshot of the latest leader does not count")
	}
}

// Memory follows the data that arrives, not the length announced.
func TestStagedCapacity(t *testing.T) {
	for _, total := range []int{1, firstFrameBuffer, firstFrameBuffer + 1, 100_000_001, maxRaftMessageBytes} {
		if c := stagedCapacity(total, 1); c > firstFrameBuffer {
			t.Errorf("%d bytes allocated for the first of %d", c, total)
		}
		held := 0
		for held < total {
			next := stagedCapacity(total, held+1)
			if next <= held || next > total || (held > 0 && next > 2*held) {
				t.Fatalf("total %d: the buffer grows from %d to %d", total, held, next)
			}
			held = next
		}
	}
}

func TestSendWindow(t *testing.T) {
	const roundTrip = 10 * time.Millisecond
	now := time.Now()
	w := newSendWindow()
	fill := func() {
		for w.open(snapshotChunkSize) {
			w.add(snapshotChunkSize, now)
		}
	}
	for range 20 {
		fill()
		now = now.Add(roundTrip)
		w.confirm(w.sent, now)
	}
	if w.size != maxSnapshotWindow {
		t.Errorf("the window is %d after quick confirmations, want %d", w.size, maxSnapshotWindow)
	}

	// At 1 MB/s it settles at what takes about snapshotQueueTarget to send.
	for i := range 60 {
		fill()
		now = now.Add(roundTrip + time.Duration(w.sent-w.acked)*time.Second/1_000_000)
		w.confirm(w.sent, now)
		if i >= 40 && (w.size < 2*snapshotChunkSize || w.size > 16*snapshotChunkSize) {
			t.Errorf("the window is %d on a slow connection", w.size)
		}
	}
	if w.confirm(w.sent+1, now) || w.confirm(w.acked, now) {
		t.Error("a confirmation without progress counts")
	}
}

// A member that has just connected gets no snapshot before it could say what
// it supports.
func TestSnapshotAwaitsAnnouncement(t *testing.T) {
	f := newTransferFixture(t, time.Second)
	f.connect(1 << 30)
	const id = 2
	if clientMembers.get(id).API != 0 {
		t.Skip("another test has announced node 2")
	}
	now := time.Now()
	if !awaitsAnnouncement(id, now) || awaitsAnnouncement(id, now.Add(2*announceGrace)) || awaitsAnnouncement(77, now) {
		t.Error("wrong members are waited for")
	}
}
