package main

// Keys longer than 255 bytes in a cluster with older members.
//
// A member that takes only shorter keys would refuse an entry with a longer
// one and end up with another store than the rest.  The leader looks at every
// entry before it proposes it (pgraft_long_keys.c).  The member that has the
// client's request looks at it too: the leader may be the older one, and would
// propose what it is sent.

// shortKeyLen is PGRAFT_KV_SHORT_KEY_LEN, the longest key every build takes.
const shortKeyLen = 255

var errLongKeyLack = &apiError{code: codeUnavailable,
	message: "pgraft: a key is longer than 255 bytes, and not every member is known to support that"}

// refusedLongKeys logs writes refused because of such members.
var refusedLongKeys logLimiter

func refuseLongKey(ids []uint64) error {
	refusedLongKeys.log("refused a write with a key longer than 255 bytes: nodes %v have not announced "+
		"that they support it; start them, upgrade them, or remove them from the cluster", ids)
	return errLongKeyLack
}

// checkLongKeys refuses a write whose longest key has a given length while a
// member lacks support for it.  The prefix the client is limited to is part
// of the entry and counts as a key.
func checkLongKeys(longest int, access clientAccess, lacking func(feature int) []uint64) error {
	if max(longest, len(access.prefix)) <= shortKeyLen {
		return nil
	}
	if ids := lacking(featureLongKeys); len(ids) > 0 {
		return refuseLongKey(ids)
	}
	return nil
}

func (k keySpan) longestKey() int { return max(len(k.key), len(k.end)) }

// longestKey returns the length of the longest key or end of a range in a
// transaction, in either branch and in nested ones.
func (r *txnRequest) longestKey() int {
	n := 0
	for _, c := range r.compare {
		n = max(n, c.longestKey())
	}
	for _, ops := range [][]txnOperation{r.success, r.failure} {
		for _, op := range ops {
			switch {
			case op.read != nil:
				n = max(n, op.read.longestKey())
			case op.put != nil:
				n = max(n, len(op.put.key))
			case op.delete != nil:
				n = max(n, op.delete.longestKey())
			case op.txn != nil:
				n = max(n, op.txn.longestKey())
			}
		}
	}
	return n
}
