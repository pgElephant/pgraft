package main

// The client users and roles of the replicated store, on the side of the
// client port.
//
// pgraft_auth.c applies the changes, which are raft entries, and passes all
// users and roles on after each.  They are kept here as a state that does not
// change any more, so a request sees one state from its authentication on,
// and the next request sees the new one.
//
// What a client may do is made up of the files (client_config.go,
// client_access.go) and of these users and roles, once they are enabled:
//
//   - a name that the store has is a user of the store: the password, or for a
//     certificate the name in it, is checked against the store, and the roles
//     say what the user may do.  A line for the same name in a file has no
//     effect;
//   - another name counts only if a file of this member names it, in the
//     password file or, for a certificate, in the access file by a line of its
//     own.  It then may do what the access file says;
//   - everybody else is refused.
//
// While they are not enabled only the files count.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// The form of a hashed password, as in pgraft_auth.h.
const (
	passwordScheme     = "pbkdf2-sha256"
	passwordIterations = 600000
	passwordSaltLen    = 16

	// authFormat is the form of the data, PGRAFT_AUTH_FORMAT.
	authFormat = 1

	// rootName is the user that has to exist, and the role that may do
	// everything.
	rootName = "root"

	// maxHashing is how many passwords are hashed at a time.  It is slow by
	// design, and whoever can connect can ask for it, so it must not take
	// the processors from raft.
	maxHashing = 2
)

// verifier is a hashed password.
type verifier struct {
	iterations int
	salt, hash []byte
}

// pbkdf2 is PBKDF2 (RFC 8018) with HMAC-SHA-256 and one block of output.
func pbkdf2(password string, salt []byte, iterations int) []byte {
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write(salt)
	mac.Write([]byte{0, 0, 0, 1})
	u := mac.Sum(nil)
	out := append([]byte(nil), u...)
	for i := 1; i < iterations; i++ {
		mac.Reset()
		mac.Write(u)
		u = mac.Sum(u[:0])
		subtle.XORBytes(out, out, u)
	}
	return out
}

func (v verifier) String() string {
	return fmt.Sprintf("%s$%d$%x$%x", passwordScheme, v.iterations, v.salt, v.hash)
}

func parseVerifier(text string) (v verifier, err error) {
	parts := strings.Split(text, "$")
	if len(parts) != 4 || parts[0] != passwordScheme {
		return v, errors.New("unknown form of a hashed password")
	}
	if v.iterations, err = strconv.Atoi(parts[1]); err == nil {
		v.salt, err = hex.DecodeString(parts[2])
	}
	if err == nil {
		v.hash, err = hex.DecodeString(parts[3])
	}
	if err == nil && (v.iterations < 1 || len(v.hash) != sha256.Size) {
		err = errors.New("malformed hashed password")
	}
	return v, err
}

// keyRange has the keys from start on that are before end, or all of them if
// end is nil.
type keyRange struct {
	start, end []byte
}

func keysOf(k keySpan) keyRange {
	if len(k.key) == 0 {
		k.key = []byte{0} // the first key there can be
	}
	switch {
	case k.fromKey():
		return keyRange{start: k.key}
	case k.single():
		// The first string after a key is the key and a NUL.
		return keyRange{k.key, append(append([]byte(nil), k.key...), 0)}
	}
	return keyRange{k.key, k.end}
}

// keyRanges are in order and have a gap between them.
type keyRanges []keyRange

func mergeRanges(ranges []keyRange) keyRanges {
	ranges = slices.Clone(ranges)
	sort.Slice(ranges, func(i, j int) bool { return bytes.Compare(ranges[i].start, ranges[j].start) < 0 })
	var out keyRanges
	for _, r := range ranges {
		if n := len(out); n > 0 && (out[n-1].end == nil || bytes.Compare(r.start, out[n-1].end) <= 0) {
			if out[n-1].end != nil && (r.end == nil || bytes.Compare(r.end, out[n-1].end) > 0) {
				out[n-1].end = r.end
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func (rs keyRanges) cover(want keyRange) bool {
	i := sort.Search(len(rs), func(i int) bool { return bytes.Compare(rs[i].start, want.start) > 0 })
	if i == 0 {
		return false
	}
	have := rs[i-1]
	if have.end == nil {
		return true
	}
	return want.end != nil && bytes.Compare(want.end, have.end) <= 0 && bytes.Compare(want.start, have.end) < 0
}

// userRights is what the roles of a user add up to.
type userRights struct {
	all         bool // has the root role
	read, write keyRanges
}

// noRights are those of a client that is not known (any more).
var noRights = &userRights{}

func (r *userRights) mayRead(k keySpan) bool  { return r.all || r.read.cover(keysOf(k)) }
func (r *userRights) mayWrite(k keySpan) bool { return r.all || r.write.cover(keysOf(k)) }

// Types of a permission, by their numbers in etcd's protocol.
const (
	permRead = iota
	permWrite
	permReadWrite
)

// authPermission is what a role may do with a span of keys.
type authPermission struct {
	kind int
	keySpan
}

type storeUser struct {
	password *verifier // nil for a user without one
	stamp    int64     // revision of the state that set the password
	roles    []string
	rights   *userRights
}

// authState is every user and role at one revision.  It does not change.
type authState struct {
	revision int64 // 0 if the store never had any
	enabled  bool
	users    map[string]*storeUser
	roles    map[string][]authPermission
}

// parseAuthState reads the data that pgraft_auth.c describes.
func parseAuthState(data []byte) (*authState, error) {
	st := &authState{users: map[string]*storeUser{}, roles: map[string][]authPermission{}}
	if len(data) == 0 {
		return st, nil
	}
	r := answerReader{data: data}
	if r.count() != authFormat {
		return nil, errors.New("unknown form of the users and roles")
	}
	st.revision, st.enabled = r.int(), r.byte() != 0
	for n := r.count(); n > 0 && r.err == nil; n-- {
		name := string(r.take(r.count()))
		perms := []authPermission{}
		for m := r.count(); m > 0 && r.err == nil; m-- {
			perms = append(perms, authPermission{kind: int(r.byte()),
				keySpan: keySpan{key: r.take(r.count()), end: r.take(r.count())}})
		}
		st.roles[name] = perms
	}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		name, password := string(r.take(r.count())), string(r.take(r.count()))
		u := &storeUser{stamp: r.int()}
		if password != "" {
			v, err := parseVerifier(password)
			if err != nil {
				return nil, err
			}
			u.password = &v
		}
		for m := r.count(); m > 0 && r.err == nil; m-- {
			u.roles = append(u.roles, string(r.take(r.count())))
		}
		u.rights = st.rightsOf(u.roles)
		st.users[name] = u
	}
	return st, r.err
}

func (st *authState) rightsOf(roles []string) *userRights {
	rights := &userRights{}
	var read, write []keyRange
	for _, role := range roles {
		rights.all = rights.all || role == rootName
		for _, p := range st.roles[role] {
			if p.kind != permWrite {
				read = append(read, keysOf(p.keySpan))
			}
			if p.kind != permRead {
				write = append(write, keysOf(p.keySpan))
			}
		}
	}
	rights.read, rights.write = mergeRanges(read), mergeRanges(write)
	return rights
}

// authStore holds the current state.
type authStore struct {
	state atomic.Pointer[authState]

	mu      sync.Mutex
	changed chan struct{} // closed when the state changes
	proven  map[string]provenPassword

	hashing chan struct{} // has room for maxHashing
	nobody  verifier      // checked in place of a user that does not exist
}

// provenPassword is a password that was right.  Clients that use HTTP basic
// authentication send it with each request, and it is not hashed each time.
type provenPassword struct {
	stamp  int64
	digest []byte // see passwordDigest
}

func newAuthStore() *authStore {
	a := &authStore{changed: make(chan struct{}), proven: make(map[string]provenPassword),
		hashing: make(chan struct{}, maxHashing),
		nobody:  verifier{passwordIterations, make([]byte, passwordSaltLen), make([]byte, sha256.Size)}}
	a.state.Store(&authState{})
	return a
}

// clientAuthStore is what this member's worker has loaded.
var clientAuthStore = newAuthStore()

// load takes over all users and roles.  What the store has was checked before;
// if it cannot be read all the same, nobody is let in on the strength of it.
func (a *authStore) load(data []byte) {
	st, err := parseAuthState(data)
	if err != nil {
		logError("cannot read the client users and roles, so clients are refused: %v", err)
		st = &authState{enabled: true}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.Store(st)
	for name, p := range a.proven {
		if u := st.users[name]; u == nil || u.stamp != p.stamp {
			delete(a.proven, name)
		}
	}
	close(a.changed)
	a.changed = make(chan struct{})
}

// watch returns a channel that is closed at the next change.
func (a *authStore) watch() <-chan struct{} {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.changed
}

// hash runs PBKDF2 when it is its turn, and not at all once ctx has ended.
func (a *authStore) hash(ctx context.Context, password string, salt []byte, iterations int) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, contextError(ctx)
	}
	select {
	case a.hashing <- struct{}{}:
	case <-ctx.Done():
		return nil, contextError(ctx)
	}
	defer func() { <-a.hashing }()
	return pbkdf2(password, salt, iterations), nil
}

// newVerifier hashes a password for the store.
func (a *authStore) newVerifier(ctx context.Context, password string) (string, error) {
	v := verifier{iterations: passwordIterations, salt: make([]byte, passwordSaltLen)}
	if _, err := rand.Read(v.salt); err != nil {
		return "", err
	}
	var err error
	if v.hash, err = a.hash(ctx, password, v.salt, v.iterations); err != nil {
		return "", err
	}
	return v.String(), nil
}

// verify checks the password of a user of the state.  Every password that is
// not right costs the same, whether or not there is such a user.
func (a *authStore) verify(ctx context.Context, st *authState, name, password string) (bool, error) {
	want, stamp, known := a.nobody, int64(0), false
	if u := st.users[name]; u != nil && u.password != nil {
		want, stamp, known = *u.password, u.stamp, true
	}

	digest := passwordDigest(password)
	a.mu.Lock()
	p := a.proven[name]
	a.mu.Unlock()
	if known && p.stamp == stamp && hmac.Equal(p.digest, digest) {
		return true, nil
	}

	got, err := a.hash(ctx, password, want.salt, want.iterations)
	if err != nil {
		return false, err
	}
	if !hmac.Equal(got, want.hash) || !known {
		return false, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := a.state.Load().users[name]; u != nil && u.stamp == stamp {
		a.proven[name] = provenPassword{stamp: stamp, digest: digest}
	}
	return true, nil
}

// clientLogin is a client that has authenticated.
type clientLogin struct {
	user        string
	stamp       int64 // of a user of the store, else 0
	certificate bool  // it has shown a certificate, not a password or token
}

type loginKey struct{}

// withLogin has the context of a request say who made it, so that nothing is
// done for a login that has ended meanwhile; see checkLogin.
func withLogin(ctx context.Context, login clientLogin) context.Context {
	return context.WithValue(ctx, loginKey{}, login)
}

// checkLogin returns an error if the login a request was made with is not the
// user's any more: the password has been changed, or the user deleted, perhaps
// to be added again, or a certificate does not count since the users of the
// store were enabled.
func checkLogin(ctx context.Context, access clientAccess) error {
	login, ok := ctx.Value(loginKey{}).(clientLogin)
	if ok && (login.stamp != access.stamp || login.certificate && !access.certificate) {
		return errBadToken
	}
	return nil
}
