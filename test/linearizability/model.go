package main

// The model: what a store on a single machine, working on one operation at a
// time, would answer.  It follows the revisions as well as the values, because
// clients are told them and make conditional writes with them.

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"sort"
	"strings"
)

// firstRevision is the revision of an empty store.
const firstRevision = 1

// hash128 is two independent hashes.  States and sets of operations are told
// apart by them.
type hash128 [2]uint64

func (h hash128) xor(o hash128) hash128 { return hash128{h[0] ^ o[0], h[1] ^ o[1]} }

var seeds = [2]maphash.Seed{maphash.MakeSeed(), maphash.MakeSeed()}

func hashBytes(data []byte) hash128 {
	return hash128{maphash.Bytes(seeds[0], data), maphash.Bytes(seeds[1], data)}
}

type entry struct {
	key, value           string
	create, mod, version int64
	hash                 hash128
}

func (e *entry) rehash() {
	data := make([]byte, 0, 64)
	data = binary.AppendUvarint(data, uint64(len(e.key)))
	data = append(data, e.key...)
	data = binary.AppendVarint(data, e.create)
	data = binary.AppendVarint(data, e.mod)
	data = binary.AppendVarint(data, e.version)
	data = append(data, e.value...)
	e.hash = hashBytes(data)
}

// store is a state of the whole store.  It is not changed once it is made.
type store struct {
	revision int64
	entries  []entry // in the order of the keys
	hash     hash128 // of the entries; the revision goes in with the set
}

func emptyStore() *store { return &store{revision: firstRevision} }

func (s *store) find(key string) (int, bool) {
	i := sort.Search(len(s.entries), func(i int) bool { return s.entries[i].key >= key })
	return i, i < len(s.entries) && s.entries[i].key == key
}

func (s *store) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "revision %d {", s.revision)
	for i, e := range s.entries {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s=%s@%d", e.key, e.value, e.mod)
	}
	b.WriteString("}")
	return b.String()
}

func (s *store) holds(c *Compare) bool {
	var e entry // a missing key compares as 0
	i, found := s.find(c.Key)
	if found {
		e = s.entries[i]
	}
	var order int
	switch c.Target {
	case "value":
		if !found {
			return false
		}
		order = strings.Compare(e.value, c.text)
	case "mod_revision":
		order = compareInt(e.mod, c.number)
	case "create_revision":
		order = compareInt(e.create, c.number)
	case "version":
		order = compareInt(e.version, c.number)
	}
	switch c.Cmp {
	case "=":
		return order == 0
	case "!=":
		return order != 0
	case "<":
		return order < 0
	}
	return order > 0
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// apply carries out an operation on s.  It returns the state afterwards, which
// is s itself if nothing changed, and whether the operation could have
// reported what it did.  A result that is nil allows anything.
func (s *store) apply(o *Op, result *Result) (*store, bool) {
	succeeded := true
	for i := range o.Compare {
		if !s.holds(&o.Compare[i]) {
			succeeded = false
			break
		}
	}
	if result != nil && result.Succeeded != nil && *result.Succeeded != succeeded {
		return nil, false
	}
	branch := o.Success
	if !succeeded {
		branch = o.Failure
	}
	var responses []Response
	if result != nil {
		responses = result.Responses
		if responses != nil && len(responses) != len(branch) {
			return nil, false
		}
	}

	now := s
	for i := range branch {
		a := &branch[i]
		var response *Response
		if responses != nil {
			response = &responses[i]
			if response.Op != a.Op {
				return nil, false
			}
		}
		switch a.Op {
		case "range":
			if response != nil && !now.explains(a, response.KVs) {
				return nil, false
			}
		case "put":
			now = now.writable(s)
			now.put(a.Key, a.Value)
		case "delete":
			var deleted int64
			for j := range now.entries {
				if a.covers(now.entries[j].key) {
					deleted++
				}
			}
			if response != nil && response.Deleted != nil && int64(*response.Deleted) != deleted {
				return nil, false
			}
			if deleted > 0 {
				now = now.writable(s)
				now.remove(a)
			}
		}
	}
	if result != nil && result.Revision != 0 && int64(result.Revision) != now.revision {
		return nil, false
	}
	return now, true
}

// writable returns a copy of s at the next revision, or s if it is one
// already, that is, if it is not the state the operation began with.
func (s *store) writable(began *store) *store {
	if s != began {
		return s
	}
	entries := make([]entry, len(s.entries), len(s.entries)+1)
	copy(entries, s.entries)
	return &store{revision: s.revision + 1, entries: entries, hash: s.hash}
}

func (s *store) put(key, value string) {
	i, found := s.find(key)
	if found {
		s.hash = s.hash.xor(s.entries[i].hash)
	} else {
		s.entries = append(s.entries, entry{})
		copy(s.entries[i+1:], s.entries[i:])
		s.entries[i] = entry{key: key, create: s.revision}
	}
	e := &s.entries[i]
	e.value, e.mod, e.version = value, s.revision, e.version+1
	e.rehash()
	s.hash = s.hash.xor(e.hash)
}

func (s *store) remove(a *Action) {
	kept := s.entries[:0]
	for _, e := range s.entries {
		if a.covers(e.key) {
			s.hash = s.hash.xor(e.hash)
		} else {
			kept = append(kept, e)
		}
	}
	s.entries = kept
}

// explains says whether a read could have returned kvs in state s.
func (s *store) explains(a *Action, kvs []KV) bool {
	n := 0
	for i := range s.entries {
		e := &s.entries[i]
		if !a.covers(e.key) {
			continue
		}
		if n >= len(kvs) || !kvs[n].is(e) {
			return false
		}
		n++
	}
	return n == len(kvs)
}

func (kv *KV) is(e *entry) bool {
	return kv.Key == e.key && kv.Value == e.value &&
		(kv.CreateRevision == 0 || int64(kv.CreateRevision) == e.create) &&
		(kv.ModRevision == 0 || int64(kv.ModRevision) == e.mod) &&
		(kv.Version == 0 || int64(kv.Version) == e.version)
}
