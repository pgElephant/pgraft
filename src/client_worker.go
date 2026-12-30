package main

// The form in which the server and the background worker exchange requests
// about the store; pgraft_client_kv.c has the other side and describes it.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// Types of operations, PGRAFT_KV_PUT and so on.
const (
	storePut    = 1
	storeDelete = 2
	storeRange  = 3
	storeTxn    = 4
)

func appendInt(b []byte, v int64) []byte { return binary.BigEndian.AppendUint64(b, uint64(v)) }

func appendString(b, s []byte) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(s))), s...)
}

func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

func appendSpan(b []byte, k keySpan) []byte {
	b = appendString(b, k.key)
	switch {
	case k.fromKey():
		return appendString(appendBool(b, false), nil)
	case k.single():
		// The first string after a key is the key and a NUL.
		return appendString(appendBool(b, true), append(append([]byte(nil), k.key...), 0))
	}
	return appendString(appendBool(b, true), k.end)
}

var errShortAnswer = errors.New("the answer of the background worker is cut short")

// answerReader reads an answer.  At its end it sets err and returns zeros.
type answerReader struct {
	data []byte
	err  error
}

func (r *answerReader) take(n int) []byte {
	if n < 0 || len(r.data) < n {
		r.err, r.data = errShortAnswer, nil
		return nil
	}
	b := r.data[:n]
	r.data = r.data[n:]
	return b
}

func (r *answerReader) int() int64 {
	if b := r.take(8); b != nil {
		return int64(binary.BigEndian.Uint64(b))
	}
	return 0
}

func (r *answerReader) count() int {
	if b := r.take(4); b != nil {
		return int(binary.BigEndian.Uint32(b))
	}
	return 0
}

func (r *answerReader) byte() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *answerReader) entry() keyValue {
	kv := keyValue{Key: r.take(r.count())}
	kv.Value = r.take(r.count())
	kv.CreateRevision = r.int()
	kv.ModRevision = r.int()
	kv.Version = r.int()
	kv.Lease = r.int()
	return kv
}

// storeEntries is a range as the store returned it.
type storeEntries struct {
	kvs   []keyValue
	more  bool
	count int64
}

func (r *answerReader) entries() storeEntries {
	e := storeEntries{count: r.int(), more: r.byte() != 0}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		e.kvs = append(e.kvs, r.entry())
	}
	return e
}

// storeEvent is one change.
type storeEvent struct {
	put  bool
	kv   keyValue
	prev *keyValue
}

func (r *answerReader) event() storeEvent {
	e := storeEvent{put: r.byte() == storePut}
	hasPrev := r.byte() != 0
	e.kv = r.entry()
	if hasPrev {
		prev := r.entry()
		e.prev = &prev
	}
	return e
}

// storeOutcome is what a transaction did.  The responses are those of the
// branch taken, each nested transaction followed by its own.
type storeOutcome struct {
	revision  int64
	succeeded bool
	responses []storeResponse
}

type storeResponse struct {
	kind      byte
	deleted   int64
	succeeded bool // of a nested transaction
	nested    int  // how many of the responses that follow are its own
	entries   storeEntries
}

func parseOutcome(data []byte) (*storeOutcome, error) {
	r := answerReader{data: data}
	out := &storeOutcome{revision: r.int(), succeeded: r.byte() != 0}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		out.responses = append(out.responses, storeResponse{kind: r.byte(), deleted: r.int(),
			succeeded: r.byte() != 0, nested: r.count(), entries: r.entries()})
	}
	return out, r.err
}

// marshalEntry encodes the members of a raft entry.  json.Marshal writes each
// <, > and & as an escape of six bytes, for JSON inside HTML, so that a value
// made of them would reach the limit on the size of an entry far too early.
func marshalEntry(e any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// The raft entry of a transaction, which pgraft_json.c reads.  What is not
// valid text goes in base64 in a member of its own.

type entryTxn struct {
	Type    string         `json:"type,omitempty"` // empty in a nested one
	Op      string         `json:"op,omitempty"`   // empty in the outer one
	Compare []entryCompare `json:"compare"`
	Success []any          `json:"success"`
	Failure []any          `json:"failure"`

	// The limit of the client, only in the outermost transaction.
	KeyPrefix    *string `json:"key_prefix,omitempty"`
	KeyPrefixB64 []byte  `json:"key_prefix_b64,omitempty"`
	*entryAuth
}

type entrySpan struct {
	Key         *string `json:"key,omitempty"`
	KeyB64      []byte  `json:"key_b64,omitempty"`
	RangeEnd    *string `json:"range_end,omitempty"`
	RangeEndB64 []byte  `json:"range_end_b64,omitempty"`
	FromKey     bool    `json:"from_key,omitempty"`
}

type entryCompare struct {
	entrySpan
	Target   string `json:"target"`
	Cmp      string `json:"cmp"`
	Value    any    `json:"value,omitempty"`
	ValueB64 []byte `json:"value_b64,omitempty"`
}

type entryOp struct {
	Op string `json:"op"`
	entrySpan
	Value     *string `json:"value,omitempty"`
	ValueB64  []byte  `json:"value_b64,omitempty"`
	Lease     int64   `json:"lease,omitempty"`
	PrevKV    bool    `json:"prev_kv,omitempty"`
	Limit     int64   `json:"limit,omitempty"`
	KeysOnly  bool    `json:"keys_only,omitempty"`
	CountOnly bool    `json:"count_only,omitempty"`
}

// textOrBytes returns data in the one of the two forms it can have.
func textOrBytes(data []byte) (*string, []byte) {
	text := string(data)
	if !utf8.Valid(data) {
		return nil, data
	}
	for _, c := range data {
		if c == 0 {
			return nil, data
		}
	}
	return &text, nil
}

func newEntrySpan(k keySpan) entrySpan {
	var e entrySpan
	e.Key, e.KeyB64 = textOrBytes(k.key)
	switch {
	case k.single():
	case k.fromKey():
		e.FromKey = true
	default:
		e.RangeEnd, e.RangeEndB64 = textOrBytes(k.end)
	}
	return e
}

func newEntryTxn(r *txnRequest) *entryTxn {
	e := &entryTxn{Compare: []entryCompare{}, Success: newEntryOps(r.success), Failure: newEntryOps(r.failure)}
	for _, c := range r.compare {
		ec := entryCompare{
			entrySpan: newEntrySpan(c.keySpan),
			Target:    [...]string{"version", "create_revision", "mod_revision", "value", "lease"}[c.target],
			Cmp:       [...]string{"=", ">", "<", "!="}[c.result],
		}
		if c.target != compareValue {
			ec.Value = c.number
		} else if text, raw := textOrBytes(c.value); text != nil {
			ec.Value = *text
		} else {
			ec.ValueB64 = raw
		}
		e.Compare = append(e.Compare, ec)
	}
	return e
}

func newEntryOps(ops []txnOperation) []any {
	out := make([]any, 0, len(ops))
	for _, op := range ops {
		switch {
		case op.read != nil:
			e := entryOp{Op: "range", entrySpan: newEntrySpan(op.read.keySpan), CountOnly: op.read.countOnly}
			e.Limit, e.KeysOnly = op.read.storeLimits()
			out = append(out, e)
		case op.put != nil:
			e := entryOp{Op: "put", entrySpan: newEntrySpan(keySpan{key: op.put.key}), Lease: op.put.lease, PrevKV: op.put.prevKV}
			e.Value, e.ValueB64 = textOrBytes(op.put.value)
			out = append(out, e)
		case op.delete != nil:
			out = append(out, entryOp{Op: "delete", entrySpan: newEntrySpan(op.delete.keySpan), PrevKV: op.delete.prevKV})
		case op.txn != nil:
			nested := newEntryTxn(op.txn)
			nested.Op = "txn"
			out = append(out, nested)
		}
	}
	return out
}

// encodeTxn returns the members of the raft entry for a transaction.
// access is the limit of the client it is for.
func encodeTxn(r *txnRequest, access clientAccess) ([]byte, error) {
	e := newEntryTxn(r)
	e.Type = "kv_txn"
	e.KeyPrefix, e.KeyPrefixB64 = access.entryPrefix()
	auth := access.entryAuth()
	e.entryAuth = &auth
	return marshalEntry(e)
}
