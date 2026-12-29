package main

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"
)

const testSteps = 5_000_000

// check parses a history, one record on each line, and checks it.
func check(t *testing.T, history string) error {
	t.Helper()
	ops, err := ReadHistory(strings.NewReader(history), nil)
	if err != nil {
		t.Fatalf("cannot read the history: %v", err)
	}
	_, err = Check(ops, testSteps)
	return err
}

// The parts of a history.  call and answer take the members of the record as
// JSON, without the braces.
func call(client string, at int, members string) string {
	return fmt.Sprintf(`{"type":"call","client":%q,"node":1,"time":%d,%s}`+"\n", client, at, members)
}

func answer(client string, at int, result string) string {
	return fmt.Sprintf(`{"type":"return","client":%q,"time":%d,"outcome":"ok","result":{%s}}`+"\n", client, at, result)
}

func ends(client string, at int, outcome string) string {
	return fmt.Sprintf(`{"type":"return","client":%q,"time":%d,"outcome":%q}`+"\n", client, at, outcome)
}

func put(key, value string) string {
	return fmt.Sprintf(`"success":[{"op":"put","key":%q,"value":%q}]`, key, value)
}

func get(key string) string {
	return fmt.Sprintf(`"read":"consistent","success":[{"op":"range","key":%q}]`, key)
}

func scan(kind, prefix string) string {
	return fmt.Sprintf(`"read":%q,"success":[{"op":"range","key":%q,"prefix":true}]`, kind, prefix)
}

// kvs is the answer of a read, from "key=value" or "key=value@mod_revision".
func kvs(pairs ...string) string {
	var out []string
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		value, mod, found := strings.Cut(value, "@")
		if !found {
			mod = "0"
		}
		out = append(out, fmt.Sprintf(`{"key":%q,"value":%q,"mod_revision":%s}`, key, value, mod))
	}
	return `"responses":[{"op":"range","kvs":[` + strings.Join(out, ",") + `]}]`
}

func TestHistories(t *testing.T) {
	// Two clients put x=1 and then x=2, one after the other.
	twoWrites := call("a", 10, put("x", "1")) + answer("a", 20, "") +
		call("a", 30, put("x", "2")) + answer("a", 40, "")
	// One key of each prefix pair is written by one transaction.
	pair := func(client string, at int, value string) string {
		return call(client, at, fmt.Sprintf(
			`"success":[{"op":"put","key":"p/x","value":%q},{"op":"put","key":"p/y","value":%q}]`, value, value))
	}

	tests := []struct {
		name    string
		history string
		message string // of the violation; empty if there is none
	}{
		{"an empty history", "", ""},
		{"reads after writes",
			twoWrites + call("b", 50, get("x")) + answer("b", 60, kvs("x=2")), ""},
		{"a read during a write sees the old value",
			twoWrites + call("b", 25, get("x")) + answer("b", 35, kvs("x=1")), ""},
		{"a read during a write sees the new value",
			twoWrites + call("b", 25, get("x")) + answer("b", 35, kvs("x=2")), ""},

		{"a stale read",
			twoWrites + call("b", 50, get("x")) + answer("b", 60, kvs("x=1")), "no order"},
		{"a stale read of a missing key",
			twoWrites + call("b", 50, get("x")) + answer("b", 60, kvs()), "no order"},
		{"a stale read that reports the revision",
			twoWrites + call("b", 50, scan("consistent", "")) +
				answer("b", 60, `"revision":2,`+kvs("x=1@2")), "no order"},
		{"a second read that goes back",
			call("a", 10, put("x", "1")) + answer("a", 20, "") +
				call("a", 30, put("x", "2")) + answer("a", 90, "") +
				call("b", 40, get("x")) + answer("b", 50, kvs("x=2")) +
				call("c", 60, get("x")) + answer("c", 70, kvs("x=1")), "no order"},

		{"a lost write",
			call("a", 10, put("x", "1")) + answer("a", 20, `"revision":2`) +
				call("a", 30, put("y", "2")) + answer("a", 40, `"revision":3`) +
				call("b", 50, scan("consistent", "")) + answer("b", 60, `"revision":2,`+kvs("y=2@2")),
			"two writes made revision 2"},
		{"a write at two revisions",
			call("a", 10, put("x", "1")) + answer("a", 20, `"revision":2`) +
				call("b", 50, get("x")) + answer("b", 60, kvs("x=1@3")), "took effect twice"},
		{"a lost write that no revision gives away",
			call("a", 10, put("x", "1")) + answer("a", 20, "") +
				call("a", 30, put("y", "2")) + answer("a", 40, "") +
				call("b", 50, scan("consistent", "")) + answer("b", 60, kvs("y=2")), "no order"},
		{"two writes at one revision",
			call("a", 10, put("x", "1")) + answer("a", 20, `"revision":2`) +
				call("b", 10, put("y", "2")) + answer("b", 20, `"revision":2`), "two writes made revision 2"},
		{"a lost update: two conditional writes on one revision succeed",
			call("a", 10, put("x", "1")) + answer("a", 20, `"revision":2`) +
				call("a", 30, `"compare":[{"key":"x","target":"mod_revision","cmp":"=","value":2}],`+put("x", "2")) +
				answer("a", 60, `"succeeded":true`) +
				call("b", 30, `"compare":[{"key":"x","target":"mod_revision","cmp":"=","value":2}],`+put("x", "3")) +
				answer("b", 60, `"succeeded":true`), "no order"},

		{"an unknown write that is never seen",
			call("a", 10, put("x", "1")) + ends("a", 20, "unknown") +
				call("b", 30, get("x")) + answer("b", 40, kvs()), ""},
		{"an unknown write that takes effect long after",
			call("a", 10, put("x", "1")) + ends("a", 20, "unknown") +
				call("a", 30, put("x", "2")) + answer("a", 40, "") +
				call("b", 50, get("x")) + answer("b", 60, kvs("x=2")) +
				call("b", 70, get("x")) + answer("b", 80, kvs("x=1")), ""},
		{"a write without a return is unknown",
			call("a", 10, put("x", "1")) +
				call("b", 30, get("x")) + answer("b", 40, kvs()) +
				call("b", 70, get("x")) + answer("b", 80, kvs("x=1")), ""},
		{"an unknown write that only the revisions show",
			call("a", 10, put("x", "1")) + ends("a", 20, "unknown") +
				call("b", 30, put("y", "2")) + answer("b", 40, `"revision":3`), ""},
		{"a revision that no write explains",
			call("b", 30, put("y", "2")) + answer("b", 40, `"revision":3`), "no order"},
		{"an unknown write that takes effect and then goes away",
			call("a", 10, put("x", "1")) + ends("a", 20, "unknown") +
				call("b", 30, get("x")) + answer("b", 40, kvs("x=1")) +
				call("b", 50, get("x")) + answer("b", 60, kvs()), "no order"},
		{"an unknown write that takes effect twice",
			call("a", 10, put("x", "1")) + ends("a", 20, "unknown") +
				call("b", 30, put("x", "2")) + answer("b", 40, "") +
				call("b", 50, get("x")) + answer("b", 60, kvs("x=1")) +
				call("b", 70, put("x", "3")) + answer("b", 80, "") +
				call("b", 90, get("x")) + answer("b", 95, kvs("x=1")), "no order"},
		{"an unknown conditional write whose condition no longer holds",
			call("a", 10, `"compare":[{"key":"x","target":"create_revision","cmp":"=","value":0}],`+put("x", "1")) +
				ends("a", 20, "unknown") +
				call("b", 30, put("x", "2")) + answer("b", 40, "") +
				call("b", 50, get("x")) + answer("b", 60, kvs("x=1")), "no order"},
		{"a failed write that is seen",
			call("a", 10, put("x", "1")) + ends("a", 20, "failed") +
				call("b", 30, get("x")) + answer("b", 40, kvs("x=1")), "reported as failed took effect"},
		{"a value from nowhere",
			call("b", 30, get("x")) + answer("b", 40, kvs("x=1")), "nobody wrote"},
		{"a value from the future",
			call("b", 10, get("x")) + answer("b", 20, kvs("x=1")) +
				call("a", 30, put("x", "1")) + answer("a", 40, ""), "before it was written"},

		{"a delete without a count that may or may not find the key",
			call("a", 10, put("x", "1")) + answer("a", 50, "") +
				call("b", 10, `"success":[{"op":"delete","key":"x"}]`) + answer("b", 50, "") +
				call("b", 60, get("x")) + answer("b", 70, kvs()), ""},
		{"a delete of a prefix that misses a key",
			call("a", 10, put("p/x", "1")) + answer("a", 20, "") +
				call("a", 30, `"success":[{"op":"delete","key":"p/","prefix":true}]`) +
				answer("a", 40, `"responses":[{"op":"delete","deleted":0}]`), "no order"},

		// Each key by itself is fine in these: only one order of all
		// operations shows what is wrong.
		{"a transaction of which a prefix read sees half",
			pair("a", 10, "1") + answer("a", 20, "") +
				pair("a", 30, "2") + answer("a", 60, "") +
				call("b", 40, scan("consistent", "p/")) + answer("b", 50, kvs("p/x=2", "p/y=1")), "no order"},
		{"the same with the whole transaction",
			pair("a", 10, "1") + answer("a", 20, "") +
				pair("a", 30, "2") + answer("a", 60, "") +
				call("b", 40, scan("consistent", "p/")) + answer("b", 50, kvs("p/x=2", "p/y=2")), ""},
		{"two readers that see two writes in different orders",
			call("a", 10, put("p/x", "1")) + answer("a", 90, "") +
				call("b", 10, put("p/y", "1")) + answer("b", 90, "") +
				call("c", 20, scan("consistent", "p/")) + answer("c", 80, kvs("p/x=1")) +
				call("d", 20, scan("consistent", "p/")) + answer("d", 80, kvs("p/y=1")), "no order"},

		{"a local read of an old state",
			twoWrites + call("b", 50, scan("local", "")) + answer("b", 60, `"revision":2,`+kvs("x=1@2")), ""},
		{"a local read of the empty store",
			twoWrites + call("b", 50, scan("local", "")) + answer("b", 60, `"revision":1,`+kvs()), ""},
		{"a local read of a state that never was",
			twoWrites + call("b", 50, scan("local", "")) + answer("b", 60, `"revision":2,`+kvs()), "no order"},
		{"a local read that is ahead of its time",
			call("b", 5, scan("local", "y")) + answer("b", 25, `"revision":3,`+kvs()) + twoWrites, "no order"},
		{"a session that goes back",
			twoWrites +
				call("b", 50, scan("local", "")+`,"session":"s"`) + answer("b", 60, `"revision":3,`+kvs("x=2@3")) +
				call("b", 70, scan("local", "")+`,"session":"s"`) + answer("b", 80, `"revision":2,`+kvs("x=1@2")), "within a session"},
		{"a local read that alone shows an unknown delete",
			call("a", 10, put("x", "1")) + answer("a", 20, "") +
				call("a", 30, `"success":[{"op":"delete","key":"x"}]`) + ends("a", 40, "unknown") +
				call("b", 50, scan("local", "")) + answer("b", 60, `"revision":3,`+kvs()), ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := check(t, test.history)
			var bad *violation
			switch {
			case test.message == "" && err != nil:
				t.Errorf("not accepted: %v", err)
			case test.message != "" && !errors.As(err, &bad):
				t.Errorf("not found, got %v", err)
			case test.message != "" && !strings.Contains(err.Error(), test.message):
				t.Errorf("the message does not say %q: %v", test.message, err)
			}
		})
	}
}

func TestModel(t *testing.T) {
	s := emptyStore()
	step := func(op string, result string) {
		t.Helper()
		ops, err := ReadHistory(strings.NewReader(call("a", 1, op)+answer("a", 2, result)), nil)
		if err != nil {
			t.Fatal(err)
		}
		next, ok := s.apply(ops[0], &ops[0].Result)
		if !ok {
			t.Fatalf("%s does not fit %s", ops[0], s)
		}
		s = next
	}
	step(put("p/a", "1"), `"revision":2`)
	step(put("p/a", "2"), `"revision":"3"`)
	step(`"success":[{"op":"put","key":"p/b","value":"3"},{"op":"range","key":"p/","prefix":true}]`,
		`"revision":4,"responses":[{"op":"put"},{"op":"range","kvs":[`+
			`{"key":"p/a","value":"2","create_revision":2,"mod_revision":3,"version":2},`+
			`{"key":"p/b","value":"3","create_revision":"4","mod_revision":"4","version":"1"}]}]`)
	for _, c := range []struct {
		compare string
		holds   bool
	}{
		{`"key":"p/a","target":"value","cmp":"=","value":"2"`, true},
		{`"key":"p/a","target":"value","cmp":"<","value":"1"`, false},
		{`"key":"p/a","target":"version","cmp":">","value":1`, true},
		{`"key":"p/a","target":"create_revision","cmp":"!=","value":3`, true},
		{`"key":"none","target":"mod_revision","cmp":"=","value":0`, true},
		{`"key":"none","target":"value","cmp":"!=","value":"2"`, false},
	} {
		step(`"compare":[{`+c.compare+`}]`, fmt.Sprintf(`"succeeded":%t,"revision":4`, c.holds))
	}
	step(`"success":[{"op":"delete","key":"p/","prefix":true}]`,
		`"revision":5,"responses":[{"op":"delete","deleted":2}]`)
	step(`"success":[{"op":"delete","key":"p/","prefix":true}]`,
		`"revision":5,"responses":[{"op":"delete","deleted":0}]`)
	if len(s.entries) != 0 || s.hash != (hash128{}) {
		t.Errorf("the store is not empty: %s", s)
	}
}

func TestBadHistories(t *testing.T) {
	for name, history := range map[string]string{
		"two calls":         call("a", 1, put("x", "1")) + call("a", 2, put("x", "2")),
		"a lone return":     ends("a", 1, "ok"),
		"a cut line":        call("a", 1, put("x", "1"))[:30],
		"an outcome":        call("a", 1, put("x", "1")) + ends("a", 2, "maybe"),
		"a writing read":    call("a", 1, `"read":"local",`+put("x", "1")),
		"time running back": call("a", 5, put("x", "1")) + ends("a", 2, "ok"),
	} {
		if _, err := ReadHistory(strings.NewReader(history), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// silent is the share of writes, one in so many, that report nothing but their
// success, as pgraft.kv_put() does.
const silent = 8

// simulate makes the history of clients on a store that is linearizable.  One
// write in lost gets no answer, and half of these take effect, at once or
// later.
func simulate(rng *rand.Rand, clients, count, lost int) []*Op {
	type pending struct {
		op *Op
		at int64
	}
	keys := []string{"p/a", "p/b", "p/c", "q/a", "q/b"}
	key := func() string { return keys[rng.Intn(len(keys))] }
	free := make([]int64, clients)
	states := []*simStore{{revision: firstRevision}}
	var ops []*Op
	var queue []pending // in the order in which they take effect
	insert := func(p pending) {
		i := len(queue)
		for i > 0 && queue[i-1].at > p.at {
			i--
		}
		queue = append(queue, pending{})
		copy(queue[i+1:], queue[i:])
		queue[i] = p
	}
	run := func(until int64) {
		for len(queue) > 0 && queue[0].at <= until {
			o := queue[0].op
			queue = queue[1:]
			s := states[len(states)-1]
			if o.Read == readLocal {
				s = states[max(0, len(states)-1-rng.Intn(3))]
			}
			next, result := s.execute(o)
			if o.Outcome == outcomeOK {
				o.Result = result
				if o.Read == "" && rng.Intn(silent) == 0 {
					o.Result = Result{}
				}
			}
			if next != s {
				states = append(states, next)
			}
		}
	}

	for n := 0; n < count; n++ {
		client := rng.Intn(clients)
		for i := range free {
			if free[i] < free[client] {
				client = i
			}
		}
		run(free[client]) // everything still to come begins later
		o := &Op{Client: fmt.Sprintf("c%d", client), Node: 1, Outcome: outcomeOK}
		o.Call = free[client] + 1 + int64(rng.Intn(20))
		o.Return = o.Call + 1 + int64(rng.Intn(100))
		value := func() string { return fmt.Sprintf("v%d", n) }
		switch rng.Intn(10) {
		case 0, 1:
			o.Read, o.Success = readConsistent, []Action{{Op: "range", Key: key()}}
		case 2:
			o.Read, o.Success = readConsistent, []Action{{Op: "range", Key: "p/", Prefix: true}}
		case 3:
			o.Read, o.Success = readLocal, []Action{{Op: "range", Key: "", Prefix: true}}
		case 4:
			o.Success = []Action{{Op: "delete", Key: key()}}
		case 5:
			o.Success = []Action{{Op: "delete", Key: "q/", Prefix: true}}
		case 6:
			o.Compare = []Compare{{Key: key(), Target: "version", Cmp: "<", number: 3}}
			o.Success = []Action{{Op: "put", Key: "p/a", Value: value()}, {Op: "put", Key: "q/a", Value: value()}}
			o.Failure = []Action{{Op: "delete", Key: "p/b"}, {Op: "range", Key: "", Prefix: true}}
		default:
			o.Success = []Action{{Op: "put", Key: key(), Value: value()}}
		}
		at := o.Call + rng.Int63n(o.Return-o.Call+1)
		applied := true
		free[client] = o.Return
		if o.Read == "" && lost > 0 && rng.Intn(lost) == 0 {
			o.Outcome, o.Return = outcomeUnknown, never
			applied = rng.Intn(2) == 0
			at += rng.Int63n(2000)
		}
		ops = append(ops, o)
		if applied {
			insert(pending{o, at})
		}
	}
	run(never)

	last := &Op{Client: "last", Node: 1, Read: readConsistent, Outcome: outcomeOK,
		Success: []Action{{Op: "range", Key: "", Prefix: true}}, Return: never - 1}
	for _, at := range free {
		last.Call = max(last.Call, at+3000)
	}
	_, last.Result = states[len(states)-1].execute(last)
	return append(ops, last)
}

// simStore is a store written without regard to that of the checker, so that a
// mistake in one of them shows.
type simStore struct {
	revision Number
	keys     map[string]KV
}

// execute carries out an operation and makes the answer to it.  It returns s
// itself if nothing changed.
func (s *simStore) execute(o *Op) (*simStore, Result) {
	succeeded := true
	for _, c := range o.Compare {
		succeeded = succeeded && int64(s.keys[c.Key].Version) < c.number
	}
	branch := o.Success
	if !succeeded {
		branch = o.Failure
	}

	now := &simStore{s.revision, make(map[string]KV)}
	for key, kv := range s.keys {
		now.keys[key] = kv
	}
	result := Result{Succeeded: &succeeded, Revision: s.revision}
	for _, a := range branch {
		var found []KV
		for key, kv := range now.keys {
			if key == a.Key || a.Prefix && strings.HasPrefix(key, a.Key) {
				found = append(found, kv)
			}
		}
		sort.Slice(found, func(i, j int) bool { return found[i].Key < found[j].Key })
		response := Response{Op: a.Op}
		switch a.Op {
		case "range":
			response.KVs = found
		case "delete":
			deleted := Number(len(found))
			response.Deleted = &deleted
			for _, kv := range found {
				delete(now.keys, kv.Key)
				now.revision = s.revision + 1
			}
		case "put":
			now.revision = s.revision + 1
			kv, exists := now.keys[a.Key]
			if !exists {
				kv = KV{Key: a.Key, CreateRevision: now.revision}
			}
			kv.Value, kv.ModRevision = a.Value, now.revision
			kv.Version++
			now.keys[a.Key] = kv
		}
		result.Responses = append(result.Responses, response)
	}
	result.Revision = now.revision
	if now.revision == s.revision {
		return s, result
	}
	return now, result
}

func TestRandomHistories(t *testing.T) {
	for seed := int64(1); seed <= 200; seed++ {
		ops := simulate(rand.New(rand.NewSource(seed)), 6, 300, 20)
		if _, err := Check(ops, testSteps); err != nil {
			t.Fatalf("seed %d: a linearizable history is not accepted: %v", seed, err)
		}
	}
}

// One answer in a long history is made wrong.
func TestPlantedFaults(t *testing.T) {
	stale, lost := 0, 0
	for seed := int64(1); seed <= 100; seed++ {
		// A read returns what an earlier one of the same keys did, although
		// the store has changed and all writes until then have ended.
		rng := rand.New(rand.NewSource(seed))
		ops := simulate(rng, 6, 300, 20)
		var before *Op
		for _, o := range ops {
			if o.Read != readConsistent || !o.Success[0].Prefix || o.Client == "last" {
				continue
			}
			if before != nil && before.Return < o.Call && before.Result.Revision+20 < o.Result.Revision {
				o.Result = before.Result
				stale++
				if !isViolation(Check(ops, testSteps)) {
					t.Fatalf("seed %d: a stale read is not found: %s", seed, o)
				}
				break
			}
			if before == nil {
				before = o
			}
		}

		// The store forgets a write that it has acknowledged, and the
		// revision with it.
		rng = rand.New(rand.NewSource(seed))
		ops = simulate(rng, 6, 300, 0)
		last := ops[len(ops)-1]
		kvs := last.Result.Responses[0].KVs
		if len(kvs) == 0 {
			continue
		}
		n := rng.Intn(len(kvs))
		last.Result.Responses[0].KVs = append(append([]KV(nil), kvs[:n]...), kvs[n+1:]...)
		lost++
		if !isViolation(Check(ops, testSteps)) {
			t.Fatalf("seed %d: a lost write is not found: %s", seed, last)
		}
	}
	if stale < 50 || lost < 50 {
		t.Errorf("only %d stale reads and %d lost writes were planted", stale, lost)
	}
}

func isViolation(_ int, err error) bool {
	var bad *violation
	return errors.As(err, &bad)
}

func TestGivesUp(t *testing.T) {
	ops := simulate(rand.New(rand.NewSource(1)), 6, 300, 20)
	if _, err := Check(ops, 10); !errors.Is(err, errUndecided) {
		t.Errorf("got %v after 10 steps", err)
	}
}

// A history as long as that of a long run, with many unknown outcomes.
func TestLongHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("a long history")
	}
	ops := simulate(rand.New(rand.NewSource(1)), 8, 30_000, 100)
	start := time.Now()
	steps, err := Check(ops, testSteps)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d operations in %d steps and %v", len(ops), steps, time.Since(start))
}
