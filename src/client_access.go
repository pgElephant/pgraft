package main

// What an authenticated client may do.
//
// There are two sources.  The store has users, roles and permissions like
// etcd's, managed at run time (client_auth_store.go).  And a file gives each
// client a limit: whether it may only read, and a prefix all keys it touches
// must start with.  A client that is not listed may do everything.  Either way
// the rights are checked on the member that has the client's request, before
// anything is sent to the leader.
//
// What a client may do with a lease depends on the store: the lease belongs to
// the prefix it was granted under, and a put or a revoke must not reach keys
// outside the client's.  So the prefix goes into the raft entry of a client
// that has one, and every node decides alike when it applies the entry.  For a
// user of the store the name does, as every node has the user's roles.

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

// anyClient in the file stands for every client that has no line of its own.
const anyClient = "*"

// maxAccessFile is far more than such a file needs.
const maxAccessFile = 1 << 20

var errPermissionDenied = &apiError{code: codePermissionDenied, message: "etcdserver: permission denied"}

// clientAccess is what one client may do.  The zero value is no limit.
type clientAccess struct {
	readOnly bool
	prefix   []byte
	rights   *userRights // of a user of the store; replaces the prefix

	user     string
	stamp    int64 // see clientLogin
	revision int64 // of the users and roles this comes from

	certificate bool // a certificate is enough to be this client
}

// accessOf returns what a client may do now.
func (a *clientAuth) accessOf(user string) clientAccess {
	return a.accessIn(a.storeState(), user)
}

func (a *clientAuth) accessIn(st *authState, user string) clientAccess {
	access := a.limitIn(st, user)
	access.user, access.revision = user, st.revision
	access.certificate = a.admitsCertificate(st, user)
	return access
}

// admitsCertificate says whether a client is let in for a certificate with its
// name.  Once the users of the store are enabled the name has to be one of
// them, or have a line of its own in the access file.  A line in the password
// file is for those who know the password.
func (a *clientAuth) admitsCertificate(st *authState, name string) bool {
	if !a.certificates {
		return false
	}
	return !st.enabled || st.users[name] != nil || a.hasLine(name)
}

// hasLine says whether the access file has a line for the client itself.
func (a *clientAuth) hasLine(user string) bool {
	_, ok := a.access[user]
	return ok && user != anyClient
}

func (a *clientAuth) limitIn(st *authState, user string) clientAccess {
	if st.enabled {
		if u := st.users[user]; u != nil {
			return clientAccess{rights: u.rights, stamp: u.stamp,
				readOnly: !u.rights.all && len(u.rights.write) == 0}
		}
		if !a.inFiles(user) {
			return clientAccess{rights: noRights, readOnly: true}
		}
	}
	if access, ok := a.access[user]; ok {
		return access
	}
	return a.access[anyClient]
}

// inFiles says whether a file of this member names a client.  The line for
// everybody else names nobody.
func (a *clientAuth) inFiles(user string) bool {
	if _, ok := a.users[user]; ok {
		return true
	}
	return a.certificates && a.hasLine(user)
}

// admin says whether the client may manage users and roles.
func (a clientAccess) admin() bool {
	if a.rights != nil {
		return a.rights.all
	}
	return !a.readOnly && len(a.prefix) == 0
}

// entryAuth is what the raft entry of a client's write has about its rights:
// the revision of the users and roles they were checked with, and the name of
// a client that is limited by its roles.  See pgraft_auth_outdated().
type entryAuth struct {
	Revision int64  `json:"auth_rev,omitempty"`
	User     string `json:"auth_user,omitempty"`
}

func (a clientAccess) entryAuth() entryAuth {
	e := entryAuth{Revision: a.revision}
	if a.rights != nil && !a.rights.all {
		e.User = a.user
	}
	return e
}

// loadAccessFile reads "name:access[:prefix]" lines, where access is "read" or
// "full".  A name that is not among the known ones is an error, as a client
// with a misspelt name would have no limit; known is nil if they cannot be
// told.
func loadAccessFile(path string, known map[string]clientUser) (map[string]clientAccess, error) {
	const setting = "pgraft.client_api_access_file"

	f, err := openPrivateFile(setting, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Without its end the file would leave clients without their limits.
	content, err := io.ReadAll(io.LimitReader(f, maxAccessFile+1))
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read %s: %v", setting, path, err)
	}
	if len(content) > maxAccessFile {
		return nil, fmt.Errorf("%s: %s is larger than %d bytes", setting, path, maxAccessFile)
	}

	limits := make(map[string]clientAccess)
	lines := bufio.NewScanner(bytes.NewReader(content))
	lines.Buffer(nil, maxAccessFile+1) // a line may hold the longest prefix
	for n := 1; lines.Scan(); n++ {
		line := lines.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, rest, _ := strings.Cut(line, ":")
		kind, prefix, hasPrefix := strings.Cut(rest, ":")
		if name == "" || (kind != "read" && kind != "full") || (hasPrefix && prefix == "") {
			return nil, fmt.Errorf("%s: line %d of %s is not of the form name:read or name:full, "+
				"with or without :prefix after it", setting, n, path)
		}
		if len(prefix) > maxAPIKeyLen {
			return nil, fmt.Errorf("%s: the prefix in line %d of %s is longer than a key can be", setting, n, path)
		}
		if _, dup := limits[name]; dup {
			return nil, fmt.Errorf("%s: line %d of %s repeats a name", setting, n, path)
		}
		if _, ok := known[name]; known != nil && !ok && name != anyClient {
			return nil, fmt.Errorf("%s: line %d of %s names a client that is not in "+
				"pgraft.client_api_password_file", setting, n, path)
		}
		limits[name] = clientAccess{readOnly: kind == "read", prefix: []byte(prefix)}
	}
	if lines.Err() != nil {
		return nil, fmt.Errorf("%s: cannot read %s: %v", setting, path, lines.Err())
	}
	return limits, nil
}

// covers says whether every key of a span starts with the prefix.
func (a clientAccess) covers(k keySpan) bool {
	if len(a.prefix) == 0 {
		return true
	}
	if !bytes.HasPrefix(k.key, a.prefix) {
		return false
	}
	if k.single() {
		return true
	}
	end := prefixEnd(a.prefix)
	if end == nil {
		return true // no key after the prefix is without it
	}
	return !k.fromKey() && bytes.Compare(k.end, end) <= 0
}

// prefixEnd returns the first key after all that start with a prefix, or nil
// if there is none.
func prefixEnd(prefix []byte) []byte {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != 0xff {
			end := append([]byte(nil), prefix[:i+1]...)
			end[i]++
			return end
		}
	}
	return nil
}

// mayUse says whether the client may use a lease: one that was granted under
// its own prefix or a longer one.  Without a prefix it may use any.  A user of
// the store may use one if it may write every key the lease has or was granted
// for, as pgraft_auth_may_use_lease() decides where an entry is applied.
func (a clientAccess) mayUse(l *storedLease) bool {
	if a.rights != nil {
		for _, key := range l.keys {
			if !a.rights.mayWrite(keySpan{key: key}) {
				return false
			}
		}
		if len(l.prefix) == 0 {
			return true
		}
		end := prefixEnd(l.prefix)
		if end == nil {
			end = []byte{0}
		}
		return a.rights.mayWrite(keySpan{key: l.prefix, end: end})
	}
	return len(a.prefix) == 0 || (len(l.prefix) > 0 && bytes.HasPrefix(l.prefix, a.prefix))
}

// entryPrefix returns the members key_prefix and key_prefix_b64 of a raft
// entry, of which one is set if the client has a prefix.
func (a clientAccess) entryPrefix() (*string, []byte) {
	if len(a.prefix) == 0 {
		return nil, nil
	}
	return textOrBytes(a.prefix)
}

func (a clientAccess) checkRead(k keySpan) error {
	if a.rights != nil {
		if !a.rights.mayRead(k) {
			return errPermissionDenied
		}
		return nil
	}
	if !a.covers(k) {
		return errPermissionDenied
	}
	return nil
}

func (a clientAccess) checkWrite(k keySpan) error {
	if a.rights != nil {
		if !a.rights.mayWrite(k) {
			return errPermissionDenied
		}
		return nil
	}
	if a.readOnly || !a.covers(k) {
		return errPermissionDenied
	}
	return nil
}

// checkPut and checkDelete check a write.  One that returns what was there
// before, with prev_kv, reads as well.
func (a clientAccess) checkPut(r *putRequest) error {
	return a.checkReplace(keySpan{key: r.key}, r.prevKV)
}

func (a clientAccess) checkDelete(r *deleteRequest) error {
	return a.checkReplace(r.keySpan, r.prevKV)
}

func (a clientAccess) checkReplace(k keySpan, prevKV bool) error {
	if err := a.checkWrite(k); err != nil || !prevKV {
		return err
	}
	return a.checkRead(k)
}

// checkTxn checks a transaction whole: a compare reads, also in a nested
// transaction, and it does not matter which branch will be taken.
func (a clientAccess) checkTxn(r *txnRequest) error {
	for _, c := range r.compare {
		if err := a.checkRead(c.keySpan); err != nil {
			return err
		}
	}
	for _, ops := range [][]txnOperation{r.success, r.failure} {
		for _, op := range ops {
			var err error
			switch {
			case op.read != nil:
				err = a.checkRead(op.read.keySpan)
			case op.put != nil:
				err = a.checkPut(op.put)
			case op.delete != nil:
				err = a.checkDelete(op.delete)
			case op.txn != nil:
				err = a.checkTxn(op.txn)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
