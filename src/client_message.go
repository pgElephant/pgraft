package main

// The messages of etcd's JSON gateway, as far as the client port knows them:
// the requests are decoded and checked here, and the answers have their JSON
// form.
//
// The gateway maps protocol buffers to JSON.  A field may be given by its
// name in the .proto file or in camel case, a 64-bit integer as a number or a
// string, an enum value by name or number, and bytes are in base64.  A field
// at its default value may be left out of a request and is left out of an
// answer.  Fields that are not known are ignored.

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

const (
	// maxAPIKeyLen is PGRAFT_KV_MAX_KEY_LEN.
	maxAPIKeyLen = 65536

	// maxTxnOps is etcd's default --max-txn-ops.
	maxTxnOps = 128

	// maxTxnDepth keeps a raft entry within what the parser on the C side
	// takes (32 levels of JSON).
	maxTxnDepth = 8
)

// invalid is an error about the content of a request.
func invalid(message string) *apiError {
	return &apiError{code: codeInvalidArgument, message: message}
}

// unsupported is for what etcd can do and this server cannot.
func unsupported(what string) *apiError {
	return &apiError{code: codeUnimplemented, message: "pgraft: " + what}
}

var (
	errEmptyKey       = invalid("etcdserver: key is not provided")
	errNoOperation    = invalid("etcdserver: key not found")
	errKeyTooLong     = invalid("pgraft: key is longer than " + strconv.Itoa(maxAPIKeyLen) + " bytes")
	errValueProvided  = invalid("etcdserver: value is provided")
	errLeaseProvided  = invalid("etcdserver: lease is provided")
	errTooManyOps     = invalid("etcdserver: too many operations in txn request")
	errDuplicateKey   = invalid("etcdserver: duplicate key given in txn request")
	errLeaseNotFound  = &apiError{code: codeNotFound, message: "etcdserver: requested lease not found"}
	errCompacted      = &apiError{code: codeOutOfRange, message: "etcdserver: mvcc: required revision has been compacted"}
	errFutureRevision = &apiError{code: codeOutOfRange, message: "etcdserver: mvcc: required revision is a future revision"}
)

// apiMessage reads the fields of one message.  The first error is kept.
type apiMessage struct {
	fields map[string]json.RawMessage
	err    *error
}

// decodeMessage reads the message in a request body.  An empty body is an
// empty message.
func decodeMessage(body []byte) (apiMessage, error) {
	m := apiMessage{err: new(error)}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&m.fields); err != nil && err != io.EOF {
		return m, invalid("the request is not valid JSON: " + err.Error())
	}
	return m, nil
}

func (m apiMessage) fail(name, want string) {
	if *m.err == nil {
		*m.err = invalid("field " + strconv.Quote(name) + " is not " + want)
	}
}

// camelCase turns range_end into rangeEnd.
func camelCase(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// field returns the value of a field, or nil if it is absent or null.
func (m apiMessage) field(name string) json.RawMessage {
	raw, ok := m.fields[name]
	if !ok {
		raw, ok = m.fields[camelCase(name)]
	}
	if !ok || string(raw) == "null" {
		return nil
	}
	return raw
}

func (m apiMessage) bytes(name string) []byte {
	raw := m.field(name)
	if raw == nil {
		return nil
	}
	var v []byte
	if raw[0] != '"' || json.Unmarshal(raw, &v) != nil {
		m.fail(name, "a base64 string")
	}
	return v
}

func (m apiMessage) string(name string) string {
	var v string
	if raw := m.field(name); raw != nil && json.Unmarshal(raw, &v) != nil {
		m.fail(name, "a string")
	}
	return v
}

func (m apiMessage) bool(name string) bool {
	var v bool
	if raw := m.field(name); raw != nil && json.Unmarshal(raw, &v) != nil {
		m.fail(name, "true or false")
	}
	return v
}

func (m apiMessage) int(name string) int64 {
	raw := m.field(name)
	if raw == nil {
		return 0
	}
	text := string(raw)
	if raw[0] == '"' && json.Unmarshal(raw, &text) != nil {
		m.fail(name, "an integer")
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		m.fail(name, "an integer")
	}
	return v
}

// enum returns the number of an enum value, whose names are given in order.
func (m apiMessage) enum(name string, values ...string) int {
	if raw := m.field(name); raw != nil {
		return m.enumValue(name, raw, values)
	}
	return 0
}

func (m apiMessage) enums(name string, values ...string) []int {
	var out []int
	for _, item := range m.items(name, maxTxnOps, invalid("field "+strconv.Quote(name)+" has too many elements")) {
		out = append(out, m.enumValue(name, item, values))
	}
	return out
}

func (m apiMessage) enumValue(name string, raw json.RawMessage, values []string) int {
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			for i, v := range values {
				if v == text {
					return i
				}
			}
		}
	} else if v, err := strconv.Atoi(string(raw)); err == nil && v >= 0 && v < len(values) {
		return v
	}
	m.fail(name, "one of "+strings.Join(values, ", "))
	return 0
}

// message returns a field that is itself a message, and whether it is there.
func (m apiMessage) message(name string) (apiMessage, bool) {
	raw := m.field(name)
	if raw == nil {
		return apiMessage{}, false
	}
	return m.sub(name, raw), true
}

func (m apiMessage) sub(name string, raw json.RawMessage) apiMessage {
	sub := apiMessage{err: m.err}
	if json.Unmarshal(raw, &sub.fields) != nil {
		m.fail(name, "an object")
	}
	return sub
}

// items returns the elements of an array, or fails with tooMany if there are
// more than most.  It counts as it reads: an element of two bytes takes many
// times as much here.
func (m apiMessage) items(name string, most int, tooMany *apiError) []json.RawMessage {
	raw := m.field(name)
	if raw == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		m.fail(name, "an array")
		return nil
	}
	var items []json.RawMessage
	for dec.More() {
		if len(items) == most {
			if *m.err == nil {
				*m.err = tooMany
			}
			return nil
		}
		var item json.RawMessage
		if dec.Decode(&item) != nil {
			m.fail(name, "an array")
			return nil
		}
		items = append(items, item)
	}
	return items
}

func (m apiMessage) list(name string, most int, tooMany *apiError) []apiMessage {
	items := m.items(name, most, tooMany)
	out := make([]apiMessage, len(items))
	for i, item := range items {
		out[i] = m.sub(name, item)
	}
	return out
}

// Sort orders and targets of a range, and the targets and results of a
// compare, by their numbers in etcd's protocol.
const (
	sortNone = iota
	sortAscend
	sortDescend
)

const (
	sortByKey = iota
	sortByVersion
	sortByCreate
	sortByMod
	sortByValue
)

const (
	compareVersion = iota
	compareCreate
	compareMod
	compareValue
	compareLease
)

// keySpan is what the key and range_end of a request stand for.
type keySpan struct {
	key []byte
	end []byte // empty: the key alone; one NUL: no end
}

func (k keySpan) single() bool  { return len(k.end) == 0 }
func (k keySpan) fromKey() bool { return len(k.end) == 1 && k.end[0] == 0 }

func (m apiMessage) span() keySpan {
	return keySpan{key: m.bytes("key"), end: m.bytes("range_end")}
}

type rangeRequest struct {
	keySpan
	limit, revision      int64
	sortOrder            int
	sortTarget           int
	serializable         bool
	keysOnly, countOnly  bool
	minMod, maxMod       int64
	minCreate, maxCreate int64
}

type putRequest struct {
	key, value               []byte
	lease                    int64
	prevKV                   bool
	ignoreValue, ignoreLease bool
}

type deleteRequest struct {
	keySpan
	prevKV bool
}

type compareRequest struct {
	keySpan
	target int
	result int
	number int64  // to compare with, unless target is compareValue
	value  []byte // to compare with if it is
}

type txnRequest struct {
	compare          []compareRequest
	success, failure []txnOperation
}

// txnOperation has exactly one of these, or none if the client gave none.
type txnOperation struct {
	read   *rangeRequest
	put    *putRequest
	delete *deleteRequest
	txn    *txnRequest
}

func (m apiMessage) rangeRequest() *rangeRequest {
	return &rangeRequest{
		keySpan:      m.span(),
		limit:        m.int("limit"),
		revision:     m.int("revision"),
		sortOrder:    m.enum("sort_order", "NONE", "ASCEND", "DESCEND"),
		sortTarget:   m.enum("sort_target", "KEY", "VERSION", "CREATE", "MOD", "VALUE"),
		serializable: m.bool("serializable"),
		keysOnly:     m.bool("keys_only"),
		countOnly:    m.bool("count_only"),
		minMod:       m.int("min_mod_revision"),
		maxMod:       m.int("max_mod_revision"),
		minCreate:    m.int("min_create_revision"),
		maxCreate:    m.int("max_create_revision"),
	}
}

func (m apiMessage) putRequest() *putRequest {
	return &putRequest{
		key:         m.bytes("key"),
		value:       m.bytes("value"),
		lease:       m.int("lease"),
		prevKV:      m.bool("prev_kv"),
		ignoreValue: m.bool("ignore_value"),
		ignoreLease: m.bool("ignore_lease"),
	}
}

func (m apiMessage) deleteRequest() *deleteRequest {
	return &deleteRequest{keySpan: m.span(), prevKV: m.bool("prev_kv")}
}

func (m apiMessage) compareRequest() compareRequest {
	c := compareRequest{
		keySpan: m.span(),
		target:  m.enum("target", "VERSION", "CREATE", "MOD", "VALUE", "LEASE"),
		result:  m.enum("result", "EQUAL", "GREATER", "LESS", "NOT_EQUAL"),
	}
	// All are read, so that one that is not valid is refused.  Only the one
	// that belongs to the target counts; without it the comparison is with 0
	// or an empty value.
	numbers := [...]int64{
		compareVersion: m.int("version"),
		compareCreate:  m.int("create_revision"),
		compareMod:     m.int("mod_revision"),
		compareLease:   m.int("lease"),
	}
	c.number, c.value = numbers[c.target], m.bytes("value")
	return c
}

// txnRequest reads a transaction.  maxOps is what etcd's limit leaves for it: a
// nested one counts together with those around it.
func (m apiMessage) txnRequest(depth, maxOps int) *txnRequest {
	r := &txnRequest{}
	if depth > maxTxnDepth {
		if *m.err == nil {
			*m.err = errTooManyOps
		}
		return r
	}
	compare := m.list("compare", maxOps, errTooManyOps)
	success := m.list("success", maxOps, errTooManyOps)
	failure := m.list("failure", maxOps, errTooManyOps)
	if *m.err != nil {
		return r
	}
	maxOps -= max(len(compare), len(success), len(failure))
	for _, c := range compare {
		r.compare = append(r.compare, c.compareRequest())
	}
	for _, op := range success {
		r.success = append(r.success, op.txnOperation(depth, maxOps))
	}
	for _, op := range failure {
		r.failure = append(r.failure, op.txnOperation(depth, maxOps))
	}
	return r
}

func (m apiMessage) txnOperation(depth, maxOps int) txnOperation {
	var op txnOperation
	n := 0
	if sub, ok := m.message("request_range"); ok {
		op.read = sub.rangeRequest()
		n++
	}
	if sub, ok := m.message("request_put"); ok {
		op.put = sub.putRequest()
		n++
	}
	if sub, ok := m.message("request_delete_range"); ok {
		op.delete = sub.deleteRequest()
		n++
	}
	if sub, ok := m.message("request_txn"); ok {
		op.txn = sub.txnRequest(depth+1, maxOps)
		n++
	}
	if n > 1 && *m.err == nil {
		*m.err = invalid("an operation of a transaction has more than one request")
	}
	return op
}

// check refuses what is not valid, with etcd's errors, and what this server
// cannot do.
func (k keySpan) check() error {
	if len(k.key) == 0 {
		return errEmptyKey
	}
	return nil
}

// checkLength is for requests that go through the raft log, where the length
// of a key is limited.
func (k keySpan) checkLength() error {
	if len(k.key) > maxAPIKeyLen || len(k.end) > maxAPIKeyLen {
		return errKeyTooLong
	}
	return nil
}

func (r *putRequest) check() error {
	switch {
	case len(r.key) == 0:
		return errEmptyKey
	case r.ignoreValue && len(r.value) != 0:
		return errValueProvided
	case r.ignoreLease && r.lease != 0:
		return errLeaseProvided
	case r.ignoreValue || r.ignoreLease:
		return unsupported("ignore_value and ignore_lease are not supported")
	case len(r.key) > maxAPIKeyLen:
		return errKeyTooLong
	case r.lease < 0:
		return errLeaseNotFound
	}
	return nil
}

func (r *txnRequest) check(maxOps int) error {
	n := max(len(r.compare), len(r.success), len(r.failure))
	if n > maxOps {
		return errTooManyOps
	}
	for _, c := range r.compare {
		if err := c.keySpan.check(); err != nil {
			return err
		}
		if err := c.checkLength(); err != nil {
			return err
		}
	}
	for _, ops := range [][]txnOperation{r.success, r.failure} {
		for _, op := range ops {
			if err := op.check(maxOps - n); err != nil {
				return err
			}
		}
	}
	return nil
}

func (op *txnOperation) check(maxOps int) error {
	var span keySpan
	switch {
	case op.read != nil:
		if op.read.revision > 0 {
			return unsupported("a range at a revision is not supported in a transaction")
		}
		span = op.read.keySpan
	case op.put != nil:
		return op.put.check()
	case op.delete != nil:
		span = op.delete.keySpan
	case op.txn != nil:
		return op.txn.check(maxOps)
	default:
		return errNoOperation
	}
	if err := span.check(); err != nil {
		return err
	}
	return span.checkLength()
}

func (k keySpan) contains(key string) bool {
	switch {
	case k.single():
		return key == string(k.key)
	case k.fromKey():
		return key >= string(k.key)
	}
	return key >= string(k.key) && key < string(k.end)
}

// checkDuplicates refuses a branch that puts a key twice, or puts one that it
// deletes as well; the two branches of a nested transaction exclude each
// other.  It returns what the branch puts and deletes.
func checkDuplicates(ops []txnOperation) (map[string]bool, []keySpan, error) {
	puts := make(map[string]bool)
	var deletes []keySpan
	for _, op := range ops {
		if op.delete != nil {
			deletes = append(deletes, op.delete.keySpan)
		}
	}
	deleted := func(key string) bool {
		for _, d := range deletes {
			if d.contains(key) {
				return true
			}
		}
		return false
	}
	for _, op := range ops {
		if op.txn == nil {
			continue
		}
		thenPuts, thenDeletes, err := checkDuplicates(op.txn.success)
		if err != nil {
			return nil, nil, err
		}
		elsePuts, elseDeletes, err := checkDuplicates(op.txn.failure)
		if err != nil {
			return nil, nil, err
		}
		for _, nested := range []map[string]bool{thenPuts, elsePuts} {
			for key := range nested {
				if puts[key] || deleted(key) {
					return nil, nil, errDuplicateKey
				}
			}
		}
		for _, nested := range []map[string]bool{thenPuts, elsePuts} {
			for key := range nested {
				puts[key] = true
			}
		}
		deletes = append(append(deletes, thenDeletes...), elseDeletes...)
	}
	for _, op := range ops {
		if op.put == nil {
			continue
		}
		key := string(op.put.key)
		if puts[key] || deleted(key) {
			return nil, nil, errDuplicateKey
		}
		puts[key] = true
	}
	return puts, deletes, nil
}

// The answers.  The fields are in the order of etcd's messages.

type responseHeader struct {
	ClusterID uint64 `json:"cluster_id,string,omitempty"`
	MemberID  uint64 `json:"member_id,string,omitempty"`
	Revision  *int64 `json:"revision,string,omitempty"` // nil where etcd has none
	RaftTerm  uint64 `json:"raft_term,string,omitempty"`
}

type keyValue struct {
	Key            []byte `json:"key,omitempty"`
	CreateRevision int64  `json:"create_revision,string,omitempty"`
	ModRevision    int64  `json:"mod_revision,string,omitempty"`
	Version        int64  `json:"version,string,omitempty"`
	Value          []byte `json:"value,omitempty"`
	Lease          int64  `json:"lease,string,omitempty"`
}

type rangeResponse struct {
	Header *responseHeader `json:"header,omitempty"`
	KVs    []keyValue      `json:"kvs,omitempty"`
	More   bool            `json:"more,omitempty"`
	Count  int64           `json:"count,string,omitempty"`
}

type putResponse struct {
	Header *responseHeader `json:"header,omitempty"`
	PrevKV *keyValue       `json:"prev_kv,omitempty"`
}

type deleteResponse struct {
	Header  *responseHeader `json:"header,omitempty"`
	Deleted int64           `json:"deleted,string,omitempty"`
	PrevKVs []keyValue      `json:"prev_kvs,omitempty"`
}

type txnResponse struct {
	Header    *responseHeader `json:"header,omitempty"`
	Succeeded bool            `json:"succeeded,omitempty"`
	Responses []opResponse    `json:"responses,omitempty"`
}

type opResponse struct {
	Range  *rangeResponse  `json:"response_range,omitempty"`
	Put    *putResponse    `json:"response_put,omitempty"`
	Delete *deleteResponse `json:"response_delete_range,omitempty"`
	Txn    *txnResponse    `json:"response_txn,omitempty"`
}
