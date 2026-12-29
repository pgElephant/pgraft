package main

// The recorded history: what clients asked, when, and what they were told.
//
// A history is a set of files with one JSON object on each line.  A client
// writes a "call" just before it sends an operation and a "return" once it
// knows the outcome; it has one operation under way at a time.  A call without
// a return is an operation whose outcome is not known.
//
//	{"type": "call", "client": "c1", "session": "c1/2", "node": 2,
//	 "time": 1000, "read": "consistent",
//	 "compare": [{"key": "k", "target": "mod_revision", "cmp": "=", "value": 7}],
//	 "success": [{"op": "put", "key": "k", "value": "v"}],
//	 "failure": [{"op": "range", "key": "p/", "prefix": true}]}
//	{"type": "return", "client": "c1", "time": 1200, "outcome": "ok",
//	 "result": {"succeeded": true, "revision": 8, "responses": [{"op": "put"}]}}
//
// Every operation has the form of a transaction of pgraft.kv_txn(), and every
// result that of its answer; a plain put is a transaction without compares.
// What an interface does not report is left out of the result and is not
// checked.  Times are of one monotonic clock, in any unit.
//
// "read" is set for operations that only read outside of raft: "consistent"
// for those that must see the latest state, and "local" for those that show
// what a node has applied, which may be old.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Number is an integer that may be written as a string, as etcd does.
type Number int64

// UnmarshalJSON implements json.Unmarshaler.
func (n *Number) UnmarshalJSON(data []byte) error {
	v, err := strconv.ParseInt(strings.Trim(string(data), `"`), 10, 64)
	if err != nil {
		return fmt.Errorf("%s is not a whole number", data)
	}
	*n = Number(v)
	return nil
}

// Compare is a condition of a transaction.
type Compare struct {
	Key    string          `json:"key"`
	Target string          `json:"target"`
	Cmp    string          `json:"cmp"`
	Value  json.RawMessage `json:"value"`

	text   string // Value for the target "value"
	number int64  // Value for the others
}

// Action is one operation of a branch.
type Action struct {
	Op     string `json:"op"` // put, delete or range
	Key    string `json:"key"`
	Value  string `json:"value"`
	Prefix bool   `json:"prefix"`
}

func (a *Action) covers(key string) bool {
	if a.Prefix {
		return strings.HasPrefix(key, a.Key)
	}
	return key == a.Key
}

// KV is a key as a read reports it.  Revisions and the version are never 0 in
// the store, so 0 stands for one that was not reported.
type KV struct {
	Key            string `json:"key"`
	Value          string `json:"value"`
	CreateRevision Number `json:"create_revision"`
	ModRevision    Number `json:"mod_revision"`
	Version        Number `json:"version"`
}

// Response is what one Action reported.
type Response struct {
	Op      string  `json:"op"`
	Deleted *Number `json:"deleted"`
	KVs     []KV    `json:"kvs"`
}

// Result is what an operation reported.
type Result struct {
	Succeeded *bool      `json:"succeeded"`
	Revision  Number     `json:"revision"`
	Responses []Response `json:"responses"`
}

// The outcomes of an operation.
const (
	outcomeOK      = "ok"
	outcomeFailed  = "failed"  // certainly had no effect
	outcomeUnknown = "unknown" // may have an effect, now or later
)

// The values of Op.Read.
const (
	readConsistent = "consistent"
	readLocal      = "local"
)

// never is the return time of an operation without a known end.
const never = math.MaxInt64

// Op is an operation with its outcome.
type Op struct {
	Client  string    `json:"client"`
	Session string    `json:"session"`
	Node    int       `json:"node"`
	Read    string    `json:"read"`
	Compare []Compare `json:"compare"`
	Success []Action  `json:"success"`
	Failure []Action  `json:"failure"`

	Call    int64
	Return  int64
	Outcome string
	Result  Result
}

// record is a line of a history file.
type record struct {
	Type    string `json:"type"`
	Time    int64  `json:"time"`
	Outcome string `json:"outcome"`
	Result  Result `json:"result"`
	Op
}

// ReadHistory adds the operations in r to ops.
func ReadHistory(r io.Reader, ops []*Op) ([]*Op, error) {
	open := make(map[string]*Op)
	in := bufio.NewReader(r)
	for line := 1; ; line++ {
		data, err := in.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(bytes.TrimSpace(data)) == 0 {
			if err != nil {
				return ops, nil
			}
			continue
		}
		var rec record
		if jsonErr := json.Unmarshal(data, &rec); jsonErr != nil {
			return nil, fmt.Errorf("line %d: %w", line, jsonErr)
		}
		op, addErr := rec.apply(open)
		if addErr != nil {
			return nil, fmt.Errorf("line %d: %w", line, addErr)
		}
		if op != nil {
			ops = append(ops, op)
		}
		if err != nil {
			return ops, nil
		}
	}
}

// apply returns the operation a call begins, and nil for a return.
func (rec *record) apply(open map[string]*Op) (*Op, error) {
	op := open[rec.Client]
	switch rec.Type {
	case "call":
		if op != nil {
			return nil, fmt.Errorf("client %s has an operation under way", rec.Client)
		}
		op = &rec.Op
		op.Call, op.Return, op.Outcome = rec.Time, never, outcomeUnknown
		if err := op.prepare(); err != nil {
			return nil, err
		}
		open[rec.Client] = op
		return op, nil
	case "return":
		if op == nil {
			return nil, fmt.Errorf("client %s has no operation under way", rec.Client)
		}
		delete(open, rec.Client)
		switch rec.Outcome {
		case outcomeOK, outcomeFailed:
			op.Return = rec.Time
		case outcomeUnknown:
			// It may take effect at any later time.
		default:
			return nil, fmt.Errorf("unknown outcome %q", rec.Outcome)
		}
		if op.Return < op.Call {
			return nil, errors.New("an operation ends before it begins")
		}
		op.Outcome, op.Result = rec.Outcome, rec.Result
		return nil, nil
	}
	return nil, fmt.Errorf("unknown record type %q", rec.Type)
}

// prepare checks an operation and decodes the values of its compares.
func (o *Op) prepare() error {
	for i := range o.Compare {
		c := &o.Compare[i]
		switch c.Target {
		case "value":
			if err := json.Unmarshal(c.Value, &c.text); err != nil {
				return fmt.Errorf("compare of a value: %w", err)
			}
		case "mod_revision", "create_revision", "version":
			var n Number
			if err := json.Unmarshal(c.Value, &n); err != nil {
				return fmt.Errorf("compare of %s: %w", c.Target, err)
			}
			c.number = int64(n)
		default:
			return fmt.Errorf("unknown compare target %q", c.Target)
		}
		switch c.Cmp {
		case "=", "!=", "<", ">":
		default:
			return fmt.Errorf("unknown comparison %q", c.Cmp)
		}
	}
	for _, branch := range [][]Action{o.Success, o.Failure} {
		for _, a := range branch {
			switch a.Op {
			case "range":
			case "put", "delete":
				if o.Read != "" {
					return fmt.Errorf("a read cannot %s", a.Op)
				}
			default:
				return fmt.Errorf("unknown operation %q", a.Op)
			}
		}
	}
	switch o.Read {
	case "":
	case readConsistent, readLocal:
		if len(o.Compare) > 0 {
			return errors.New("a read cannot have compares")
		}
	default:
		return fmt.Errorf("unknown kind of read %q", o.Read)
	}
	return nil
}

// readOnly says whether an operation changes nothing in any case.
func (o *Op) readOnly() bool {
	for _, branch := range [][]Action{o.Success, o.Failure} {
		for _, a := range branch {
			if a.Op != "range" {
				return false
			}
		}
	}
	return true
}

// String describes an operation in one line.
func (o *Op) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s on node%d [%d, ", o.Client, o.Node, o.Call)
	if o.Return == never {
		b.WriteString("?")
	} else {
		fmt.Fprintf(&b, "%d", o.Return)
	}
	b.WriteString("] ")
	if o.Read != "" {
		b.WriteString(o.Read + " ")
	}
	for i, c := range o.Compare {
		if i == 0 {
			b.WriteString("if ")
		} else {
			b.WriteString(" and ")
		}
		fmt.Fprintf(&b, "%s(%s) %s %s", c.Target, c.Key, c.Cmp, c.Value)
	}
	if len(o.Compare) > 0 {
		b.WriteString(" then ")
	}
	writeActions(&b, o.Success)
	if len(o.Failure) > 0 {
		b.WriteString(" else ")
		writeActions(&b, o.Failure)
	}
	b.WriteString(" -> " + o.Outcome)
	if o.Outcome != outcomeOK {
		return b.String()
	}
	if r := o.Result; r.Succeeded != nil && len(o.Compare) > 0 {
		fmt.Fprintf(&b, ", succeeded %t", *r.Succeeded)
	}
	if o.Result.Revision != 0 {
		fmt.Fprintf(&b, ", revision %d", o.Result.Revision)
	}
	for _, r := range o.Result.Responses {
		switch r.Op {
		case "delete":
			if r.Deleted != nil {
				fmt.Fprintf(&b, ", deleted %d", *r.Deleted)
			}
		case "range":
			b.WriteString(", read {")
			for i, kv := range r.KVs {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(&b, "%s=%s", kv.Key, kv.Value)
				if kv.ModRevision != 0 {
					fmt.Fprintf(&b, "@%d", kv.ModRevision)
				}
			}
			b.WriteString("}")
		}
	}
	return b.String()
}

func writeActions(b *strings.Builder, actions []Action) {
	if len(actions) == 0 {
		b.WriteString("nothing")
	}
	for i, a := range actions {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(a.Op + " " + a.Key)
		if a.Prefix {
			b.WriteString("*")
		}
		if a.Op == "put" {
			b.WriteString("=" + a.Value)
		}
	}
}

func sortByCall(ops []*Op) {
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].Call < ops[j].Call })
}
