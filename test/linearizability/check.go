package main

// The checker: is there an order of the operations, each at some moment
// between its call and its return, in which the model gives every answer that
// the clients got?
//
// The search is that of Wing and Gong, with Lowe's memory of the
// configurations it has already seen: put next any operation that was called
// before the first return among those still to come, and go back when none
// fits.
//
// # Why the history is not split by key
//
// Checkers often split a history by key and check each part alone, which is
// much cheaper.  That is right only if every operation touches one key.  Here
// a transaction compares and writes several, a read or a delete of a prefix
// covers many, and they must be atomic: a read that sees one of two keys of a
// transaction with its new value and the other with its old one is wrong
// although the history of each key by itself is fine.  The store revision
// joins the keys too, since every write moves it.  So there is one model of
// the whole store and one order of all operations.
//
// What makes that affordable is what the clients are told besides values:
//
//   - A value is written once, so a read of it names the write that made it,
//     and the mod_revision next to it is the place of that write among all
//     writes.  Results of writes have a revision as well.  At a revision whose
//     write is known only that write is tried.  And a read at one revision of a
//     value written at an earlier one says that nothing changed the key in
//     between.  This takes nothing away: it is so in any order that explains
//     the answers.
//   - A read that fits now is taken at once and not tried again elsewhere.  If
//     there is an order with it further on, moving it here leaves everything in
//     between as it was.  The same goes for a write that changes nothing now
//     and has reported the revision, as it cannot have changed anything later.
//
// # Operations with an unknown outcome
//
// A write whose client got no answer may take effect at any later time, or
// never.  It has no return, so it may be put anywhere after its call, and the
// search may end with it left out.  If somebody has read what it wrote, it did
// take effect, and before that read returned: it is then an operation with
// that return time and an answer that is not known.  A write that was reported
// as failed must have no effect, so it is left out, and reading its value is
// an error.  Reads without an answer say nothing and are dropped.
//
// # Reads that may be old
//
// A read of what a node has applied need not see the latest state, but it has
// to be a state that the whole store had, at the revision it reports, no
// later than when it returned.  It is compared with the state at that revision
// when the search gets there.  Within a session, that is on one node, the
// revision must not go back.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// errUndecided says that the search was given up.
var errUndecided = errors.New("undecided")

// violation is an error that says why a history is not linearizable.
type violation struct{ message string }

func (v *violation) Error() string { return v.message }

func violationf(format string, args ...any) error {
	return &violation{fmt.Sprintf(format, args...)}
}

// noOp is the index of no operation.
const noOp = -1

// item is an operation in the search.
type item struct {
	op     *Op
	result *Result // nil if it is not known
	ret    int64   // when it had taken effect at the latest
	place  int64   // the revision it must make, 0 if that is not known
	must   bool    // it has to be in the order
	hash   hash128

	// The list of the operations that must be in the order and are not yet.
	prev, next int
	placed     bool
}

// interval is a range of revisions, both ends included.
type interval struct{ from, to int64 }

type checker struct {
	items  []item
	maybes []int // operations that may be left out, by call
	first  int   // of the list, or noOp
	left   int   // the length of the list

	placeOf  map[int64]int   // the write that made a revision, if known
	local    map[int64][]*Op // reads that may be old, by the revision they saw
	topLocal int64           // the highest of these
	quiet    map[string][]interval

	seen     map[hash128]struct{}
	steps    int
	maxSteps int

	// How far the search got, for the report.
	bestLeft  int
	bestState *store
	bestOps   []string
	badLocal  string
}

// Check returns nil if the history is linearizable, a *violation if it is not,
// and errUndecided if that did not become clear in maxSteps steps.  It also
// returns the number of steps.
func Check(ops []*Op, maxSteps int) (int, error) {
	sorted := append([]*Op(nil), ops...)
	sortByCall(sorted)
	c := &checker{first: noOp, placeOf: make(map[int64]int), local: make(map[int64][]*Op),
		quiet: make(map[string][]interval), seen: make(map[hash128]struct{}), maxSteps: maxSteps, bestLeft: math.MaxInt}
	if err := checkSessions(sorted); err != nil {
		return 0, err
	}
	if err := c.load(sorted); err != nil {
		return 0, err
	}
	err := c.search()
	return c.steps, err
}

// checkSessions checks that within a session a read that may be old is not
// older than what the session has been told before.
func checkSessions(ops []*Op) error {
	newest := make(map[string]*Op)
	for _, o := range ops {
		if o.Outcome != outcomeOK || o.Session == "" || o.Result.Revision == 0 {
			continue
		}
		before := newest[o.Session]
		if before != nil && o.Read == readLocal && o.Result.Revision < before.Result.Revision {
			return violationf("a node went back to an older state within a session:\n  %s\n  %s", before, o)
		}
		if before == nil || o.Result.Revision > before.Result.Revision {
			newest[o.Session] = o
		}
	}
	return nil
}

// load fills the checker and works out what the answers say about the places
// of the writes.
func (c *checker) load(ops []*Op) error {
	type written struct{ key, value string }
	writers := make(map[written]int)
	refused := make(map[written]*Op)

	for _, o := range ops {
		if o.Read != "" && o.Outcome != outcomeOK {
			continue
		}
		if o.Read == readLocal {
			r := int64(o.Result.Revision)
			if r == 0 {
				return fmt.Errorf("a local read without a revision: %s", o)
			}
			c.local[r] = append(c.local[r], o)
			c.topLocal = max(c.topLocal, r)
			continue
		}
		index := len(c.items)
		for _, branch := range [][]Action{o.Success, o.Failure} {
			for _, a := range branch {
				if a.Op != "put" {
					continue
				}
				w := written{a.Key, a.Value}
				if _, twice := writers[w]; twice || refused[w] != nil {
					return fmt.Errorf("the value %s of key %s is written twice", a.Value, a.Key)
				}
				if o.Outcome == outcomeFailed {
					refused[w] = o
				} else {
					writers[w] = index
				}
			}
		}
		if o.Outcome == outcomeFailed {
			continue
		}
		it := item{op: o, ret: o.Return, hash: hashBytes(binary.AppendUvarint([]byte("op"), uint64(index)))}
		if o.Outcome == outcomeOK {
			it.result, it.must = &o.Result, true
		}
		c.items = append(c.items, it)
	}

	// What is known of the place of a write from its own answer.
	for i := range c.items {
		it := &c.items[i]
		if it.result != nil && it.result.Revision != 0 && changesStore(it.op) {
			if err := c.setPlace(i, int64(it.result.Revision), it.op); err != nil {
				return err
			}
		}
	}
	// And from reads of what it wrote.
	for _, o := range ops {
		if o.Outcome != outcomeOK {
			continue
		}
		for _, response := range o.Result.Responses {
			for _, kv := range response.KVs {
				w := written{kv.Key, kv.Value}
				writer, known := writers[w]
				if !known {
					if r := refused[w]; r != nil {
						return violationf("a write that was reported as failed took effect:\n  %s\n  %s", r, o)
					}
					return violationf("a value was read that nobody wrote, %s of key %s:\n  %s", kv.Value, kv.Key, o)
				}
				it := &c.items[writer]
				if o.Return < it.op.Call {
					return violationf("a value was read before it was written:\n  %s\n  %s", o, it.op)
				}
				it.ret, it.must = min(it.ret, o.Return), true
				if kv.ModRevision != 0 {
					if err := c.setPlace(writer, int64(kv.ModRevision), o); err != nil {
						return err
					}
				}
			}
		}
	}

	c.findQuiet(ops)

	last := noOp
	for i := range c.items {
		it := &c.items[i]
		if !it.must {
			c.maybes = append(c.maybes, i)
			continue
		}
		it.prev, it.next = last, noOp
		if last == noOp {
			c.first = i
		} else {
			c.items[last].next = i
		}
		last = i
		c.left++
	}
	return nil
}

// findQuiet works out from the reads at which revisions a key did not change.
func (c *checker) findQuiet(ops []*Op) {
	for _, o := range ops {
		revision := int64(o.Result.Revision)
		if o.Outcome != outcomeOK || revision == 0 || !o.readOnly() {
			continue
		}
		for _, response := range o.Result.Responses {
			for _, kv := range response.KVs {
				if mod := int64(kv.ModRevision); mod != 0 && mod < revision {
					c.quiet[kv.Key] = append(c.quiet[kv.Key], interval{mod + 1, revision})
				}
			}
		}
	}
	for key, all := range c.quiet {
		sort.Slice(all, func(i, j int) bool { return all[i].from < all[j].from })
		merged := all[:1]
		for _, next := range all[1:] {
			if last := &merged[len(merged)-1]; next.from <= last.to+1 {
				last.to = max(last.to, next.to)
			} else {
				merged = append(merged, next)
			}
		}
		c.quiet[key] = merged
	}
}

// isQuiet says whether a key is known not to have changed at a revision.
func (c *checker) isQuiet(key string, revision int64) bool {
	all := c.quiet[key]
	i := sort.Search(len(all), func(i int) bool { return all[i].to >= revision })
	return i < len(all) && all[i].from <= revision
}

// changesStore says whether an operation that was answered certainly changed
// the store.
func changesStore(o *Op) bool {
	for _, r := range o.Result.Responses {
		if r.Deleted != nil && *r.Deleted > 0 {
			return true
		}
	}
	branch := o.Success
	if len(o.Compare) > 0 {
		if o.Result.Succeeded == nil {
			return false
		}
		if !*o.Result.Succeeded {
			branch = o.Failure
		}
	}
	for _, a := range branch {
		if a.Op == "put" {
			return true
		}
	}
	return false
}

// setPlace notes that a write made a revision, as the answer of from says.
func (c *checker) setPlace(index int, revision int64, from *Op) error {
	it := &c.items[index]
	if other, taken := c.placeOf[revision]; taken && other != index {
		return violationf("two writes made revision %d:\n  %s\n  %s\nas reported by\n  %s",
			revision, c.items[other].op, it.op, from)
	}
	if it.place != 0 && it.place != revision {
		return violationf("a write took effect twice, at revisions %d and %d:\n  %s\nas reported by\n  %s",
			it.place, revision, it.op, from)
	}
	c.placeOf[revision] = index
	it.place = revision
	return nil
}

func (c *checker) place(i int) {
	it := &c.items[i]
	it.placed = true
	if !it.must {
		return
	}
	c.left--
	if it.prev == noOp {
		c.first = it.next
	} else {
		c.items[it.prev].next = it.next
	}
	if it.next != noOp {
		c.items[it.next].prev = it.prev
	}
}

// unplace undoes the last place.
func (c *checker) unplace(i int) {
	it := &c.items[i]
	it.placed = false
	if !it.must {
		return
	}
	c.left++
	if it.prev == noOp {
		c.first = i
	} else {
		c.items[it.prev].next = i
	}
	if it.next != noOp {
		c.items[it.next].prev = i
	}
}

// choice is an operation that can come next, and the state after it.
type choice struct {
	index int
	state *store
}

// frame is a point of the search: a state, the set of operations placed
// before it, and what can come next.
type frame struct {
	state   *store
	set     hash128
	began   int64 // the latest call of a write so far
	choices []choice
	next    int
}

func (c *checker) search() error {
	state := emptyStore()
	if !c.explainsLocal(state, math.MinInt64) {
		return c.report()
	}
	stack := []frame{{state: state, began: math.MinInt64}}
	stack[0].choices = c.choices(&stack[0])
	for {
		top := &stack[len(stack)-1]
		if c.left == 0 && top.state.revision >= c.topLocal {
			return nil
		}
		if top.next == len(top.choices) {
			if len(stack) == 1 {
				return c.report()
			}
			stack = stack[:len(stack)-1]
			below := &stack[len(stack)-1]
			c.unplace(below.choices[below.next-1].index)
			continue
		}
		if c.steps++; c.steps > c.maxSteps {
			return errUndecided
		}
		ch := top.choices[top.next]
		top.next++
		f := frame{state: ch.state, set: top.set.xor(c.items[ch.index].hash), began: top.began}
		if ch.state != top.state {
			f.began = max(f.began, c.items[ch.index].op.Call)
			// The revision follows from the set only if every operation in
			// it is known to have changed the store, so it goes in too.
			key := f.set.xor(f.state.hash).xor(revisionHash(f.state.revision))
			if _, known := c.seen[key]; known {
				continue
			}
			c.seen[key] = struct{}{}
			if !c.explainsLocal(f.state, f.began) {
				continue
			}
		}
		c.place(ch.index)
		f.choices = c.choices(&f)
		stack = append(stack, f)
	}
}

func revisionHash(revision int64) hash128 {
	return hashBytes(binary.AppendVarint([]byte("revision"), revision))
}

// explainsLocal compares the reads that may be old with the state at the
// revision they saw, which some write that began at began has made.
func (c *checker) explainsLocal(s *store, began int64) bool {
	for _, o := range c.local[s.revision] {
		_, ok := s.apply(o, &o.Result)
		if !ok || o.Return < began {
			c.badLocal = fmt.Sprintf("  %s\n  %s", s, o)
			return false
		}
	}
	return true
}

// choices returns the operations that can come next, the likely ones first.
func (c *checker) choices(f *frame) []choice {
	// Those called before the first return among those to come.  The list is
	// in the order of the calls.
	firstReturn := int64(never)
	var window []int
	for i := c.first; i != noOp && c.items[i].op.Call <= firstReturn; i = c.items[i].next {
		window = append(window, i)
		firstReturn = min(firstReturn, c.items[i].ret)
	}

	var choices []choice
	dead := false
	for _, i := range window {
		it := &c.items[i]
		// The revision only grows, so this one will never fit.
		if it.result != nil && it.result.Revision != 0 && int64(it.result.Revision) < f.state.revision ||
			it.place != 0 && it.place <= f.state.revision {
			dead = true
			break
		}
		state, ok := f.state.apply(it.op, it.result)
		if !ok {
			continue
		}
		if state == f.state {
			if it.place != 0 || it.result == nil {
				continue // it did change the store
			}
			if it.result.Revision != 0 || it.op.readOnly() {
				return []choice{{i, state}}
			}
		} else if !c.fitsPlace(i, f.state, state) {
			continue
		}
		choices = append(choices, choice{i, state})
	}
	if dead {
		choices = nil
	} else {
		sort.SliceStable(choices, func(a, b int) bool {
			return c.items[choices[a].index].ret < c.items[choices[b].index].ret
		})
		if _, known := c.placeOf[f.state.revision+1]; !known {
			// The latest first: a write without an answer is applied soon
			// or, most often, never.
			end := sort.Search(len(c.maybes), func(i int) bool {
				return c.items[c.maybes[i]].op.Call > firstReturn
			})
			for n := end - 1; n >= 0; n-- {
				i := c.maybes[n]
				if c.items[i].placed {
					continue
				}
				// Without a change it is as good as left out.
				state, _ := f.state.apply(c.items[i].op, nil)
				if state != f.state && c.fitsPlace(i, f.state, state) {
					choices = append(choices, choice{i, state})
				}
			}
		}
	}
	if len(choices) == 0 && c.left < c.bestLeft {
		c.bestLeft, c.bestState, c.bestOps = c.left, f.state, nil
		for _, i := range window {
			c.bestOps = append(c.bestOps, c.items[i].op.String())
		}
	}
	return choices
}

// fitsPlace says whether an operation may be the one that turns a state into
// the next, by what is known of the places of writes.
func (c *checker) fitsPlace(i int, before, after *store) bool {
	if place := c.items[i].place; place != 0 && place != after.revision {
		return false
	}
	if known, taken := c.placeOf[after.revision]; taken && known != i {
		return false
	}
	for _, e := range after.entries {
		if e.mod == after.revision && c.isQuiet(e.key, after.revision) {
			return false
		}
	}
	for _, e := range before.entries {
		if _, kept := after.find(e.key); !kept && c.isQuiet(e.key, after.revision) {
			return false
		}
	}
	return true
}

// report describes the point where the search got furthest.
func (c *checker) report() error {
	var b strings.Builder
	b.WriteString("no order of the operations explains the answers")
	if c.bestState != nil {
		fmt.Fprintf(&b, "\nThe longest one found leaves out %d operations and ends at\n  %s\n"+
			"where none of these can come next:\n  %s",
			c.bestLeft, c.bestState, strings.Join(c.bestOps, "\n  "))
	}
	if c.badLocal != "" {
		fmt.Fprintf(&b, "\nThe last state that did not fit what a node showed at that revision:\n%s", c.badLocal)
	}
	return &violation{b.String()}
}
