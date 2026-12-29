package main

// Snapshots sent in chunks.
//
// A snapshot carries the whole store, so sending it as one raft message keeps
// everything else for that member waiting, heartbeats included.  The leader
// instead sends it as many small messages over the same peer connection, from
// a goroutine of its own, and other messages go out between them.  raft sees
// one MsgSnap on either side.
//
// The messages are of the kinds peerSnapshot, from the leader, and
// peerSnapshotAnswer, from the member.  Each starts with a step and the number
// of the transfer, which is drawn at random.  Integers are big-endian.
//
//	begin   length of the store's image (8 bytes), the MsgSnap without it
//	chunk   offset (8 bytes), at most snapshotChunkSize bytes of the image
//	end     SHA-256 of the MsgSnap without the image, and of the image
//	abort   nothing; the leader has given up
//
//	got     number of bytes received so far (8 bytes)
//	done    nothing; the checksum was right, and raft has the message
//	refused the reason, as text
//
// What was written to the connection but has not reached the member lies in
// the buffers of the network, and a heartbeat has to wait behind it.  So the
// leader sends only a window ahead of what the member has confirmed, and
// adapts the window to the time the confirmations take (sendWindow).
//
// A transfer has no time limit as a whole.  It fails when nothing has been
// confirmed for snapshotStallTimeout, or with the connection it began on.
// raft is told of every transfer once how it ended, and starts another after
// a failure.  Only a transfer that a later MsgSnap for the same member has
// replaced is not reported, since raft now waits for the later one.
//
// Memory: the leader sends from the image that the raft storage holds, and
// copies one chunk at a time.  A transfer keeps its image alive after a newer
// snapshot has replaced it, so there may be one older image for each member
// being sent one.  A member receives one snapshot at a time, whoever sends
// it.  Its buffer grows with the data that has arrived, whatever length was
// announced, and the old and the new buffer are together at most one and a
// half times the image.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"runtime/debug"
	"sync"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// The first byte after the kind of a peerSnapshot message.
const (
	snapshotBegin = 1
	snapshotChunk = 2
	snapshotEnd   = 3
	snapshotAbort = 4
)

// The first byte after the kind of a peerSnapshotAnswer message.
const (
	snapshotGot     = 1
	snapshotDone    = 2
	snapshotRefused = 3
)

const (
	// snapshotChunkSize is part of the protocol: a member refuses larger ones.
	snapshotChunkSize = 16 * 1024

	// maxSnapshotWindow limits what is sent but not confirmed.
	maxSnapshotWindow = 4 * 1024 * 1024

	// snapshotQueueTarget is how long a chunk may wait in the network behind
	// earlier ones before the window shrinks.
	snapshotQueueTarget = 50 * time.Millisecond

	// snapshotAnswerEvery is how many chunks are confirmed at once if they
	// arrive faster than they are handled.
	snapshotAnswerEvery = 16

	// firstFrameBuffer is the most that is allocated for a frame or an image
	// because of its announced length alone.
	firstFrameBuffer = 1024 * 1024

	// snapshotHeaderSize is the step and the number of the transfer.
	snapshotHeaderSize = 1 + 8

	// A member says which features it has just after it has connected.  Until
	// this much time has passed a snapshot waits for that.
	announceGrace = 4 * announceInterval
)

// snapshotStallTimeout is how long a transfer may go without progress.  Tests
// shorten it.
var snapshotStallTimeout = 10 * time.Second

// snapshotPollInterval is how often a transfer looks at its connection and at
// the time while it waits.
const snapshotPollInterval = 100 * time.Millisecond

// stagedCapacity returns how large to make the buffer for total bytes when
// need of them must fit.  The sizes are total halved some number of times, so
// that the last step ends at total exactly.
func stagedCapacity(total, need int) int {
	c := total
	for c > firstFrameBuffer && (c+1)/2 >= need {
		c = (c + 1) / 2
	}
	return c
}

// growStaged makes room for need bytes in buf, which will hold total.
func growStaged(buf []byte, total, need int) []byte {
	if need <= cap(buf) {
		return buf
	}
	grown := make([]byte, len(buf), stagedCapacity(total, need))
	copy(grown, buf)
	return grown
}

// readFrame reads a frame of a peer connection.  It allocates memory as the
// data arrives, and not for whatever length was announced.
func readFrame(r io.Reader, length int) ([]byte, error) {
	var buf []byte
	for len(buf) < length {
		buf = growStaged(buf, length, len(buf)+1)
		n, err := io.ReadFull(r, buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// peerConnection returns the connection to a member, or nil.
func peerConnection(id uint64) *ManagedConnection {
	connMutex.RLock()
	defer connMutex.RUnlock()
	mc := connections[id]
	if mc == nil || mc.Conn == nil {
		return nil
	}
	return mc
}

// sendSnapshotMessage sends one message of a transfer over the connection the
// transfer began on, never over a later one.
func sendSnapshotMessage(mc *ManagedConnection, from, to uint64, kind, step byte, id uint64, parts ...[]byte) error {
	size := 1 + snapshotHeaderSize
	for _, p := range parts {
		size += len(p)
	}
	payload := make([]byte, 0, size)
	payload = append(payload, kind, step)
	payload = binary.BigEndian.AppendUint64(payload, id)
	for _, p := range parts {
		payload = append(payload, p...)
	}
	return sendOnConnection(mc, raftpb.Message{Type: peerClientMessage, From: from, To: to, Context: payload})
}

// ----------------------------------------------------------------------------
// The leader's side
// ----------------------------------------------------------------------------

// sentChunk is a chunk that has not been confirmed.
type sentChunk struct {
	end   uint64 // offset after it
	at    time.Time
	alone bool // nothing else was unconfirmed when it was sent
}

// sendWindow decides how far to send ahead.
//
// The time from sending a chunk to its confirmation is that of the way there
// and back, plus the time it waited behind earlier chunks.  The former is the
// shortest time seen, measured anew whenever a chunk was sent alone.  While
// the latter is short the window grows by what is confirmed, so it doubles
// with every round trip; otherwise it is halved, at most once for the chunks
// that were under way.  It never falls below one chunk.
type sendWindow struct {
	size     uint64
	base     time.Duration
	inFlight []sentChunk
	shrunkAt time.Time
	sent     uint64
	acked    uint64
}

func newSendWindow() sendWindow {
	return sendWindow{size: snapshotChunkSize}
}

func (w *sendWindow) open(chunk uint64) bool {
	unconfirmed := w.sent - w.acked
	return unconfirmed == 0 || unconfirmed+chunk <= w.size
}

func (w *sendWindow) add(chunk uint64, now time.Time) {
	alone := w.sent == w.acked
	w.sent += chunk
	w.inFlight = append(w.inFlight, sentChunk{end: w.sent, at: now, alone: alone})
}

// confirm takes the number of bytes the member has.  It returns false if that
// is no progress.
func (w *sendWindow) confirm(offset uint64, now time.Time) bool {
	if offset <= w.acked || offset > w.sent {
		return false
	}
	gained := offset - w.acked
	w.acked = offset

	var last sentChunk
	n := 0
	for n < len(w.inFlight) && w.inFlight[n].end <= offset {
		last = w.inFlight[n]
		n++
	}
	w.inFlight = w.inFlight[n:]
	if n == 0 {
		return true
	}

	took := now.Sub(last.at)
	if last.alone || w.base == 0 || took < w.base {
		w.base = took
	}
	if took-w.base <= snapshotQueueTarget {
		w.size = min(w.size+gained, maxSnapshotWindow)
	} else if last.at.After(w.shrunkAt) {
		w.size = max(w.size/2, snapshotChunkSize)
		w.shrunkAt = now
	}
	return true
}

// snapshotSend is one transfer to a member.
type snapshotSend struct {
	id     uint64
	mc     *ManagedConnection
	from   uint64
	to     uint64
	term   uint64 // of the leader
	meta   raftpb.SnapshotMetadata
	header []byte // the MsgSnap without the image
	image  []byte

	stop     chan struct{} // closed when the transfer is no longer wanted
	answered chan struct{} // signalled when one of the following has changed

	mu      sync.Mutex
	got     uint64
	done    bool
	refusal error
}

// snapshotSender holds the transfers under way, at most one for each member.
type snapshotSender struct {
	mu      sync.Mutex
	running map[uint64]*snapshotSend

	// report tells raft how a transfer ended.
	report func(to uint64, status raft.SnapshotStatus)
}

var snapshotSends = &snapshotSender{
	running: make(map[uint64]*snapshotSend),
	report: func(to uint64, status raft.SnapshotStatus) {
		raftNode.ReportSnapshot(to, status)
	},
}

var (
	errTransferStopped   = errors.New("the transfer is no longer wanted")
	errConnectionChanged = errors.New("the connection was lost")
)

// awaitsAnnouncement says whether a member has connected so recently that it
// may not have said yet which features it has.
func awaitsAnnouncement(id uint64, now time.Time) bool {
	if clientMembers.get(id).API != 0 {
		return false
	}
	mc := peerConnection(id)
	return mc != nil && now.Sub(mc.Since) < announceGrace
}

// start begins to send the snapshot of a MsgSnap, and returns.  An error means
// that no transfer was started, and that the caller has to tell raft.
//
// If raft asks again for the snapshot that is being sent, the transfer goes on
// and its outcome answers both.  Any other transfer to the member is dropped.
func (s *snapshotSender) start(ctx context.Context, msg raftpb.Message) error {
	mc := peerConnection(msg.To)
	if mc == nil {
		if shouldDial(msg.To) {
			requestReconnect(msg.To)
		}
		return fmt.Errorf("not connected to node %d", msg.To)
	}

	snap := *msg.Snapshot
	t := &snapshotSend{
		mc: mc, from: msg.From, to: msg.To, term: msg.Term, meta: snap.Metadata, image: snap.Data,
		stop: make(chan struct{}), answered: make(chan struct{}, 1),
	}
	snap.Data = nil
	msg.Snapshot = &snap
	var err error
	if t.header, err = msg.Marshal(); err != nil {
		return err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	t.id = binary.BigEndian.Uint64(id[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.running[t.to]; old != nil {
		if old.mc == t.mc && old.term == t.term &&
			old.meta.Index == t.meta.Index && old.meta.Term == t.meta.Term {
			return nil
		}
		close(old.stop)
	}
	s.running[t.to] = t
	runGoroutine(func() { s.run(ctx, t) })
	return nil
}

// end takes a transfer off the list.  Whoever gets true reports it to raft.
func (s *snapshotSender) end(t *snapshotSend) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[t.to] != t {
		return false
	}
	delete(s.running, t.to)
	return true
}

// observe is told the term in which this node leads, or 0 if it does not, and
// stops the transfers of any other term.  The Ready loop calls it.
func (s *snapshotSender) observe(term uint64) {
	var stopped []*snapshotSend
	s.mu.Lock()
	for to, t := range s.running {
		if t.term != term {
			close(t.stop)
			delete(s.running, to)
			stopped = append(stopped, t)
		}
	}
	s.mu.Unlock()

	for _, t := range stopped {
		logInfo("stopped sending the snapshot at index %d to node %d: this node no longer leads in term %d",
			t.meta.Index, t.to, t.term)
		s.report(t.to, raft.SnapshotFailure)
	}
}

// answer takes a peerSnapshotAnswer.  It does not wait.
func (s *snapshotSender) answer(from uint64, payload []byte) {
	if len(payload) < snapshotHeaderSize {
		return
	}
	step, id, rest := payload[0], binary.BigEndian.Uint64(payload[1:]), payload[snapshotHeaderSize:]

	s.mu.Lock()
	t := s.running[from]
	s.mu.Unlock()
	if t == nil || t.id != id {
		return
	}

	t.mu.Lock()
	switch step {
	case snapshotGot:
		if len(rest) == 8 {
			t.got = max(t.got, binary.BigEndian.Uint64(rest))
		}
	case snapshotDone:
		t.done = true
	case snapshotRefused:
		t.refusal = fmt.Errorf("the node refused it: %.200q", rest)
	}
	t.mu.Unlock()

	select {
	case t.answered <- struct{}{}:
	default:
	}
}

// run sends a snapshot and tells raft how it went.
func (s *snapshotSender) run(ctx context.Context, t *snapshotSend) {
	logInfo("sending snapshot at index %d to node %d (%d bytes)", t.meta.Index, t.to, len(t.image))
	began := time.Now()
	err := t.transfer(ctx)

	if err != nil && peerConnection(t.to) == t.mc {
		// So that the member need not keep what it has until it gives up.
		t.send(snapshotAbort)
	}
	if !s.end(t) {
		return
	}
	if err != nil {
		statPeerSendFailures.Add(1)
		logWarning("snapshot at index %d could not be sent to node %d: %v", t.meta.Index, t.to, err)
		s.report(t.to, raft.SnapshotFailure)
		return
	}
	statSnapshotsSent.Add(1)
	logInfo("sent snapshot at index %d to node %d in %v",
		t.meta.Index, t.to, time.Since(began).Round(time.Millisecond))
	s.report(t.to, raft.SnapshotFinish)
}

func (t *snapshotSend) send(step byte, parts ...[]byte) error {
	return sendSnapshotMessage(t.mc, t.from, t.to, peerSnapshot, step, t.id, parts...)
}

// transfer returns nil once the member has confirmed that it has it all.
func (t *snapshotSend) transfer(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			logError("panic sending a snapshot to node %d: %v\n%s", t.to, p, debug.Stack())
			err = fmt.Errorf("panic: %v", p)
		}
	}()

	total := uint64(len(t.image))
	sum := sha256.New()
	sum.Write(t.header)
	if err := t.send(snapshotBegin, binary.BigEndian.AppendUint64(nil, total), t.header); err != nil {
		return err
	}

	window := newSendWindow()
	ended := false
	progress := time.Now()
	ticker := time.NewTicker(snapshotPollInterval)
	defer ticker.Stop()
	for {
		t.mu.Lock()
		got, done, refusal := t.got, t.done, t.refusal
		t.mu.Unlock()
		now := time.Now()
		if refusal != nil {
			return refusal
		}
		if done && ended {
			return nil
		}
		if window.confirm(got, now) {
			progress = now
		}
		if now.Sub(progress) > snapshotStallTimeout {
			return fmt.Errorf("no progress for %v, with %d of %d bytes confirmed",
				snapshotStallTimeout, window.acked, total)
		}

		// Send if the window allows it, and look again for answers.
		var sendable <-chan struct{}
		size := min(total-window.sent, snapshotChunkSize)
		if !ended && (size == 0 || window.open(size)) {
			sendable = closedChan
		}
		select {
		case <-ctx.Done():
			return errTransferStopped
		case <-t.stop:
			return errTransferStopped
		default:
		}
		select {
		case <-ctx.Done():
			return errTransferStopped
		case <-t.stop:
			return errTransferStopped
		case <-t.answered:
		case <-ticker.C:
			if peerConnection(t.to) != t.mc {
				return errConnectionChanged
			}
		case <-sendable:
			if size == 0 {
				if err := t.send(snapshotEnd, sum.Sum(nil)); err != nil {
					return err
				}
				ended = true
				break
			}
			chunk := t.image[window.sent : window.sent+size]
			sum.Write(chunk)
			offset := binary.BigEndian.AppendUint64(nil, window.sent)
			window.add(size, time.Now())
			if err := t.send(snapshotChunk, offset, chunk); err != nil {
				return err
			}
		}
	}
}

var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// ----------------------------------------------------------------------------
// The member's side
// ----------------------------------------------------------------------------

// snapshotPart is a chunk, or the checksum at the end.
type snapshotPart struct {
	step byte
	data []byte
}

// incomingSnapshot is a snapshot being received.
type incomingSnapshot struct {
	id     uint64
	from   uint64
	msg    raftpb.Message // without the image
	header []byte
	total  uint64
	parts  chan snapshotPart

	stopOnce sync.Once
	stopped  chan struct{}
}

func (in *incomingSnapshot) stop() {
	in.stopOnce.Do(func() { close(in.stopped) })
}

// incomingSlot admits one incoming snapshot at a time, so that several members
// cannot make this one hold a store each.
type incomingSlot struct {
	mu      sync.Mutex
	current *incomingSnapshot
}

var snapshotSlot incomingSlot

// claim makes in the snapshot being received.  It takes the place of an
// earlier one from the same member or of an earlier term.
func (s *incomingSlot) claim(in *incomingSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.current; cur != nil {
		if cur.msg.Term > in.msg.Term || (cur.msg.Term == in.msg.Term && cur.from != in.from) {
			return fmt.Errorf("receiving a snapshot from node %d in term %d", cur.from, cur.msg.Term)
		}
		cur.stop()
	}
	s.current = in
	return nil
}

// release returns false if another snapshot has taken the place of in.
func (s *incomingSlot) release(in *incomingSnapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != in {
		return false
	}
	s.current = nil
	return true
}

// snapshotReceiver takes the snapshots that arrive on one connection.  Only
// the goroutine that reads the connection uses it.
type snapshotReceiver struct {
	ctx     context.Context
	mc      *ManagedConnection
	self    uint64
	peer    uint64
	deliver func(raftpb.Message) bool // hands a message to raft, without waiting
	current *incomingSnapshot
}

func newSnapshotReceiver(peer uint64, conn net.Conn) *snapshotReceiver {
	r := &snapshotReceiver{ctx: raftCtx, self: raftConfig.ID, peer: peer, deliver: deliverSnapshot}
	if mc := peerConnection(peer); mc != nil && mc.Conn == conn {
		r.mc = mc
	}
	return r
}

// deliverSnapshot hands a received snapshot to raft like any other message.
func deliverSnapshot(msg raftpb.Message) bool {
	notePeerHeard(msg.From)
	clientMembers.heard(msg.From)
	select {
	case messageChan <- msg:
		return true
	default:
		return false
	}
}

func (r *snapshotReceiver) answer(step byte, id uint64, rest []byte) error {
	return sendSnapshotMessage(r.mc, r.self, r.peer, peerSnapshotAnswer, step, id, rest)
}

// refuse tells the leader, without making the reader of the connection wait.
func (r *snapshotReceiver) refuse(id uint64, reason error) {
	logWarning("refused a snapshot from node %d: %v", r.peer, reason)
	go r.answer(snapshotRefused, id, []byte(reason.Error()))
}

// take handles a message if it is a peerSnapshot, and returns false if not.
func (r *snapshotReceiver) take(message []byte) bool {
	if len(message) == 0 || message[0] != peerSnapshot {
		return false
	}
	if len(message) < 1+snapshotHeaderSize || r.mc == nil {
		return true
	}
	step, id, rest := message[1], binary.BigEndian.Uint64(message[2:]), message[1+snapshotHeaderSize:]

	if step == snapshotBegin {
		r.close()
		in, err := r.begin(id, rest)
		if err == nil {
			err = snapshotSlot.claim(in)
		}
		if err != nil {
			r.refuse(id, err)
			return true
		}
		r.current = in
		go r.receive(in)
		return true
	}

	// What is left of a transfer that has already failed is passed over.
	in := r.current
	if in == nil || in.id != id {
		return true
	}
	switch step {
	case snapshotAbort:
		r.close()
	case snapshotChunk, snapshotEnd:
		if len(rest) > 8+snapshotChunkSize {
			r.close()
			r.refuse(id, fmt.Errorf("a chunk of %d bytes", len(rest)))
			return true
		}
		select {
		case in.parts <- snapshotPart{step, rest}:
		default:
			r.close()
			r.refuse(id, errors.New("more was sent than the window allows"))
		}
	}
	return true
}

// close drops the snapshot being received, if any.
func (r *snapshotReceiver) close() {
	if r.current != nil {
		r.current.stop()
		r.current = nil
	}
}

// begin checks the announcement of a snapshot.
func (r *snapshotReceiver) begin(id uint64, rest []byte) (*incomingSnapshot, error) {
	if len(rest) < 8 {
		return nil, errors.New("malformed announcement")
	}
	in := &incomingSnapshot{
		id: id, from: r.peer, total: binary.BigEndian.Uint64(rest), header: rest[8:],
		parts:   make(chan snapshotPart, maxSnapshotWindow/snapshotChunkSize+snapshotAnswerEvery),
		stopped: make(chan struct{}),
	}
	if in.total > maxRaftMessageBytes {
		return nil, fmt.Errorf("%d bytes are more than a snapshot can have (%d)", in.total, maxRaftMessageBytes)
	}
	if err := in.msg.Unmarshal(in.header); err != nil {
		return nil, fmt.Errorf("malformed message: %v", err)
	}
	m := &in.msg
	if m.Type != raftpb.MsgSnap || m.From != r.peer || m.To != r.self ||
		m.Snapshot == nil || len(m.Snapshot.Data) != 0 {
		return nil, errors.New("not the message of a snapshot for this node")
	}
	return in, nil
}

// receive puts a snapshot together and hands it to raft if it is complete.
func (r *snapshotReceiver) receive(in *incomingSnapshot) {
	defer func() {
		if p := recover(); p != nil {
			snapshotSlot.release(in)
			logError("panic receiving a snapshot from node %d: %v\n%s", in.from, p, debug.Stack())
		}
	}()

	image, err := r.collect(in)
	in.stop()
	current := snapshotSlot.release(in)
	if err == errTransferStopped || (err == nil && !current) {
		debugLog("dropped a partly received snapshot from node %d", in.from)
		return
	}
	if err == nil {
		msg := in.msg
		msg.Snapshot.Data = image
		if r.deliver(msg) {
			logInfo("received snapshot at index %d from node %d (%d bytes)",
				msg.Snapshot.Metadata.Index, in.from, len(image))
			r.answer(snapshotDone, in.id, nil)
			return
		}
		err = errors.New("too many messages are waiting for raft")
	}
	logWarning("dropped a snapshot from node %d: %v", in.from, err)
	r.answer(snapshotRefused, in.id, []byte(err.Error()))
}

// collect returns the image once all of it has arrived and the checksum is
// right.
func (r *snapshotReceiver) collect(in *incomingSnapshot) ([]byte, error) {
	var image []byte
	var sum hash.Hash = sha256.New()
	sum.Write(in.header)
	unanswered := 0
	stall := time.NewTimer(snapshotStallTimeout)
	defer stall.Stop()

	for {
		var part snapshotPart
		select {
		case <-r.ctx.Done():
			return nil, errTransferStopped
		case <-in.stopped:
			return nil, errTransferStopped
		case <-stall.C:
			return nil, fmt.Errorf("nothing has arrived for %v, after %d of %d bytes",
				snapshotStallTimeout, len(image), in.total)
		case part = <-in.parts:
		}
		stall.Reset(snapshotStallTimeout)

		if part.step == snapshotEnd {
			if uint64(len(image)) != in.total {
				return nil, fmt.Errorf("it ended after %d of %d bytes", len(image), in.total)
			}
			if !bytes.Equal(part.data, sum.Sum(nil)) {
				return nil, errors.New("the checksum is wrong")
			}
			return image, nil
		}

		if len(part.data) <= 8 {
			return nil, errors.New("malformed chunk")
		}
		offset, chunk := binary.BigEndian.Uint64(part.data), part.data[8:]
		if offset != uint64(len(image)) || uint64(len(chunk)) > in.total-offset {
			return nil, fmt.Errorf("%d bytes at offset %d do not follow the %d of %d received",
				len(chunk), offset, len(image), in.total)
		}
		image = append(growStaged(image, int(in.total), len(image)+len(chunk)), chunk...)
		sum.Write(chunk)

		unanswered++
		if unanswered >= snapshotAnswerEvery || len(in.parts) == 0 {
			unanswered = 0
			if err := r.answer(snapshotGot, in.id,
				binary.BigEndian.AppendUint64(nil, uint64(len(image)))); err != nil {
				return nil, err
			}
		}
	}
}
