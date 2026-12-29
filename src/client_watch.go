package main

// The watch endpoint.
//
// A stream has any number of watches, each at a position: the last revision
// it has been told about.  The changes after it come from the history the
// store keeps.  Watches that are up to date all need the same ones, so the
// hub reads each new change once for all of them and keeps the last few.  A
// watch that is further behind, because it starts in the past or its client
// is slow, reads the history itself, a limited amount at a time, and so holds
// up neither the others nor the worker.

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// watchPollInterval is how often the hub looks whether the store revision
	// has changed, which takes no lock.
	watchPollInterval = 10 * time.Millisecond

	// watchReadBytes is about how much one read of the history returns.
	watchReadBytes = 1 << 20

	// watchKeepBytes is about how much the hub keeps.
	watchKeepBytes = 4 << 20

	// watchProgressInterval is how long a watch with progress_notify is left
	// without an answer, as in etcd.
	watchProgressInterval = 10 * time.Minute
)

// watchBatch has every change of the revisions after "after" up to "upto".
type watchBatch struct {
	after, upto int64
	events      []storeEvent
	size        int
}

// watchHub follows the end of the history while there are watches.
type watchHub struct {
	mu       sync.Mutex
	watches  int
	position int64        // up to which the batches go, or -1
	batches  []watchBatch // without gaps
	size     int
	moved    chan struct{} // closed when position changes
}

// clientsWatching has the worker woken for every entry, so that watches learn
// of changes at once.
var clientsWatching atomic.Bool

func newWatchHub() *watchHub {
	return &watchHub{position: -1, moved: make(chan struct{})}
}

// add changes the number of watches.  Without any, nothing is kept.
func (h *watchHub) add(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watches += n
	clientsWatching.Store(h.watches > 0)
	if h.watches == 0 {
		h.position, h.batches, h.size = -1, nil, 0
	}
}

// state returns the position and a channel that is closed when it changes.
func (h *watchHub) state() (int64, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.position, h.moved
}

// after returns the batch that continues at a position, if it is kept.
func (h *watchHub) after(position int64) (watchBatch, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range h.batches {
		if b.after <= position && position < b.upto {
			return b, true
		}
	}
	return watchBatch{}, false
}

// moveTo sets the position, with the batch that leads there or, with nil,
// without one: whoever is behind then has to read for itself.
func (h *watchHub) moveTo(position int64, b *watchBatch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watches == 0 {
		return
	}
	if b == nil {
		h.batches, h.size = nil, 0
	} else {
		h.batches = append(h.batches, *b)
		h.size += b.size
		for len(h.batches) > 1 && h.size > watchKeepBytes {
			h.size -= h.batches[0].size
			h.batches = append([]watchBatch(nil), h.batches[1:]...)
		}
	}
	h.position = position
	close(h.moved)
	h.moved = make(chan struct{})
}

// run follows the store until the server stops.
func (h *watchHub) run(s *clientServer) {
	ticker := time.NewTicker(watchPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		h.mu.Lock()
		watches, position := h.watches, h.position
		h.mu.Unlock()
		revision := s.raft.revision()
		if watches == 0 || revision == position {
			continue
		}
		if position < 0 || revision < position {
			h.moveTo(revision, nil)
			continue
		}
		b, compacted, err := s.readEvents(s.ctx, allKeys, position, true, false)
		switch {
		case err != nil:
			// Every watch reports it if it lasts.
			h.moveTo(revision, nil)
		case compacted != 0:
			h.moveTo(revision, nil)
		case b.upto > position:
			h.moveTo(b.upto, &b)
		}
	}
}

var allKeys = keySpan{key: []byte{}, end: []byte{0}}

// readEvents reads changes from the history.  If those after "after" are no
// longer kept, compacted is the oldest revision whose changes are.  With
// atStart, a history that begins only after the store's revision will do for a
// watch from that revision: the store still has what was put in it.
func (s *clientServer) readEvents(ctx context.Context, span keySpan, after int64, prev, atStart bool) (b watchBatch, compacted int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.requestTimeout)
	defer cancel()

	payload := appendInt(appendInt(nil, after), watchReadBytes)
	data, err := s.queue.do(ctx, workerReqEvents, appendSpan(appendBool(appendBool(payload, prev), atStart), span), 0)
	if e, ok := err.(*workerError); ok && e.status == workerCompacted {
		r := answerReader{data: []byte(e.message)}
		return b, r.int(), r.err
	}
	if err != nil {
		return b, 0, err
	}
	r := answerReader{data: data}
	b = watchBatch{after: after, upto: r.int(), size: len(data)}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		b.events = append(b.events, r.event())
	}
	return b, 0, r.err
}

// The messages of a stream.  Those to the client are wrapped in "result", as
// the gateway does with every stream.

type watchEvent struct {
	Type   string    `json:"type,omitempty"` // PUT is the default
	KV     *keyValue `json:"kv,omitempty"`
	PrevKV *keyValue `json:"prev_kv,omitempty"`
}

type watchResponse struct {
	Header          *responseHeader `json:"header"`
	WatchID         int64           `json:"watch_id,string,omitempty"`
	Created         bool            `json:"created,omitempty"`
	Canceled        bool            `json:"canceled,omitempty"`
	CompactRevision int64           `json:"compact_revision,string,omitempty"`
	CancelReason    string          `json:"cancel_reason,omitempty"`
	Events          []watchEvent    `json:"events,omitempty"`
}

// watchDenied is why a watch is refused, or ended later.
var watchDenied = "rpc error: code = PermissionDenied desc = " + errPermissionDenied.message

// noWatchID is the ID in answers that belong to no watch.
const noWatchID = -1

// watch is one watch of a stream.
type watch struct {
	id           int64
	span         keySpan
	position     int64 // the last revision it has been told about
	prevKV       bool
	noPut        bool
	noDelete     bool
	progress     bool
	lastAnswered time.Time
}

// watchCreate asks for a watch.
type watchCreate struct {
	span            keySpan
	id              int64
	start           int64 // the first revision wanted, or 0
	prevKV          bool
	progress        bool
	noPut, noDelete bool
}

// watchMessage is a message of the client, which has one of these or none.
type watchMessage struct {
	create   *watchCreate
	cancel   bool
	id       int64 // of the watch to cancel
	progress bool
}

// watchStream is the state of a stream.  Only its handler's goroutine uses it.
type watchStream struct {
	s       *clientServer
	user    string
	reply   func(*watchResponse) error
	watches []*watch // in the order they were created
	nextID  int64
	asked   bool  // a progress request has not been answered
	checked int64 // revision of the users and roles the watches were checked with
}

func (s *clientServer) serveWatch(ctx context.Context, st *clientStream) error {
	return serveWatches(ctx, s, st.user, st.messages, decodeWatch, func(r *watchResponse) error {
		return st.send(struct {
			Result *watchResponse `json:"result"`
		}{r})
	})
}

// serveWatches serves a stream whose messages have any form that decode reads.
func serveWatches[T any](ctx context.Context, s *clientServer, user string, messages <-chan T,
	decode func(T) (watchMessage, error), reply func(*watchResponse) error) error {
	w := &watchStream{s: s, user: user, reply: reply}
	defer func() { s.hub.add(-len(w.watches)) }()

	progress := time.NewTicker(watchProgressInterval / 10)
	defer progress.Stop()
	for {
		// The users and roles first: a change of them ends what is no
		// longer allowed also while there is nothing to tell.
		authChanged := s.cfg.auth.store.watch()
		if err := w.checkAccess(ctx); err != nil {
			return err
		}
		if messages == nil && len(w.watches) == 0 {
			return nil
		}
		// Look at the hub first, so that no change after it is missed.
		position, moved := s.hub.state()
		busy, err := w.advance(ctx, position)
		if err != nil {
			return err
		}
		if w.asked && !busy {
			w.asked = false
			if err := w.send(&watchResponse{WatchID: noWatchID}, w.lowest()); err != nil {
				return err
			}
		}

		// With more to read, only look whether there is a message.
		var more chan struct{}
		if busy {
			more = make(chan struct{})
			close(more)
		}
		select {
		case msg, open := <-messages:
			if !open {
				// The client only listens from now on.
				messages = nil
				continue
			}
			m, err := decode(msg)
			if err == nil {
				err = w.receive(ctx, m)
			}
			if err != nil {
				return err
			}
		case <-moved:
		case <-authChanged:
		case <-more:
		case <-progress.C:
			if err := w.notifyProgress(); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// checkAccess ends the watches the client may not have any more, and returns an
// error if its login has ended.  It costs little while nothing has changed.
func (w *watchStream) checkAccess(ctx context.Context) error {
	access := w.s.cfg.auth.accessOf(w.user)
	if access.revision == w.checked {
		return nil
	}
	if err := checkLogin(ctx, access); err != nil {
		return err
	}
	w.checked = access.revision
	for _, v := range slices.Clone(w.watches) {
		if access.checkRead(v.span) != nil {
			if err := w.end(v, &watchResponse{WatchID: v.id, Canceled: true, CancelReason: watchDenied}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *watchStream) send(r *watchResponse, revision int64) error {
	r.Header = w.s.header(&revision)
	return w.reply(r)
}

// lowest returns the revision all watches have reached.
func (w *watchStream) lowest() int64 {
	revision := w.s.raft.revision()
	for _, v := range w.watches {
		revision = min(revision, v.position)
	}
	return revision
}

func (w *watchStream) notifyProgress() error {
	for _, v := range w.watches {
		if v.progress && time.Since(v.lastAnswered) >= watchProgressInterval {
			v.lastAnswered = time.Now()
			if err := w.send(&watchResponse{WatchID: v.id}, v.position); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodeWatch reads a message in JSON.
func decodeWatch(msg json.RawMessage) (watchMessage, error) {
	var out watchMessage
	m, err := decodeMessage(msg)
	if err != nil {
		return out, err
	}
	if create, ok := m.message("create_request"); ok {
		out.create = &watchCreate{span: create.span(), id: create.int("watch_id"), prevKV: create.bool("prev_kv"),
			progress: create.bool("progress_notify"), start: create.int("start_revision")}
		for _, filter := range create.enums("filters", "NOPUT", "NODELETE") {
			if filter == 0 {
				out.create.noPut = true
			} else {
				out.create.noDelete = true
			}
		}
		// "fragment" needs nothing: an answer over HTTP may be of any size.
		create.bool("fragment")
	} else if cancel, ok := m.message("cancel_request"); ok {
		out.cancel, out.id = true, cancel.int("watch_id")
	} else {
		_, out.progress = m.message("progress_request")
	}
	return out, *m.err
}

func (w *watchStream) receive(ctx context.Context, m watchMessage) error {
	if m.create != nil {
		return w.create(ctx, m.create)
	}
	if m.cancel {
		for _, v := range w.watches {
			if v.id == m.id {
				return w.end(v, &watchResponse{WatchID: m.id, Canceled: true})
			}
		}
	}
	w.asked = w.asked || m.progress
	return nil
}

// end ends a watch and tells the client.
func (w *watchStream) end(v *watch, r *watchResponse) error {
	for i := range w.watches {
		if w.watches[i] == v {
			w.watches = append(w.watches[:i], w.watches[i+1:]...)
			w.s.hub.add(-1)
			break
		}
	}
	return w.send(r, max(v.position, 0))
}

func (w *watchStream) create(ctx context.Context, m *watchCreate) error {
	v := &watch{span: m.span, id: m.id, prevKV: m.prevKV, noPut: m.noPut, noDelete: m.noDelete,
		progress: m.progress, lastAnswered: time.Now()}
	start := m.start
	if len(v.span.key) == 0 {
		v.span.key = []byte{0}
	}

	// etcd confirms and ends a watch it refuses in one answer.
	refuse := func(reason string) error {
		return w.send(&watchResponse{WatchID: noWatchID, Created: true, Canceled: true,
			CancelReason: reason}, w.s.raft.revision())
	}
	if w.s.cfg.auth.accessOf(w.user).checkRead(v.span) != nil {
		return refuse(watchDenied)
	}
	if !v.span.single() && !v.span.fromKey() && string(v.span.key) >= string(v.span.end) {
		return refuse("mvcc: watcher range is empty")
	}
	used := func(id int64) bool {
		for _, other := range w.watches {
			if other.id == id {
				return true
			}
		}
		return false
	}
	if v.id == 0 {
		for used(w.nextID) {
			w.nextID++
		}
		v.id = w.nextID
		w.nextID++
	} else if used(v.id) {
		return refuse("mvcc: duplicate watch ID provided on the WatchStream")
	}

	// The first changes are read here, in one look at the store, and the
	// watch goes on after them.  So a write that comes now is neither missed
	// nor sent twice.
	var first watchBatch
	var compacted int64
	revision := w.s.raft.revision()
	if start > 0 {
		var err error
		v.position = start - 1
		first, compacted, err = w.s.readEvents(ctx, v.span, v.position, v.prevKV, true)
		if err != nil {
			return storeError(err)
		}
	} else {
		status, err := w.s.storeStatus(ctx, 0)
		if err != nil {
			return err
		}
		revision = status.revision
		v.position = revision
	}
	w.watches = append(w.watches, v)
	w.s.hub.add(1)
	if err := w.send(&watchResponse{WatchID: v.id, Created: true}, revision); err != nil {
		return err
	}
	if compacted != 0 {
		return w.end(v, &watchResponse{WatchID: v.id, Canceled: true, CompactRevision: compacted})
	}
	return w.tell(ctx, v, first)
}

// tell sends a watch those changes of a batch that it is to be told about.
func (w *watchStream) tell(ctx context.Context, v *watch, b watchBatch) error {
	events := v.pick(b.events)
	v.position = max(v.position, b.upto)
	if len(events) == 0 {
		return nil
	}
	// They may have been written after a change of the users and roles.
	if err := w.checkAccess(ctx); err != nil {
		return err
	}
	if !slices.Contains(w.watches, v) {
		return nil
	}
	v.lastAnswered = time.Now()
	return w.send(&watchResponse{WatchID: v.id, Events: events}, v.position)
}

// advance tells each watch that is behind the hub about more changes.  It
// returns whether any of them is still behind.
func (w *watchStream) advance(ctx context.Context, position int64) (bool, error) {
	busy := false
	// A watch may end in the course of this.
	for _, v := range append([]*watch(nil), w.watches...) {
		if v.position >= position || !slices.Contains(w.watches, v) {
			continue
		}
		b, kept := w.s.hub.after(v.position)
		if !kept {
			var compacted int64
			var err error
			b, compacted, err = w.s.readEvents(ctx, v.span, v.position, v.prevKV, false)
			if err != nil {
				return false, storeError(err)
			}
			if compacted != 0 {
				err = w.end(v, &watchResponse{WatchID: v.id, Canceled: true, CompactRevision: compacted})
				if err != nil {
					return false, err
				}
				continue
			}
		}
		if err := w.tell(ctx, v, b); err != nil {
			return false, err
		}
		if v.position < position {
			busy = true
		}
	}
	return busy, nil
}

// pick returns the changes a watch is to be told about, in their JSON form.
func (v *watch) pick(events []storeEvent) []watchEvent {
	var out []watchEvent
	for i := range events {
		e := &events[i]
		if e.kv.ModRevision <= v.position || !v.span.contains(string(e.kv.Key)) ||
			(e.put && v.noPut) || (!e.put && v.noDelete) {
			continue
		}
		we := watchEvent{KV: &e.kv}
		if !e.put {
			we.Type = "DELETE"
		}
		if v.prevKV {
			we.PrevKV = e.prev
		}
		out = append(out, we)
	}
	return out
}
