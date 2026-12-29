package main

// Managing the users and roles of the store, and what goes with them for every
// request.  Nothing here knows JSON or HTTP: client_auth_etcd.go has the
// endpoints of the JSON API, and another protocol calls the same functions,
// with a context that carries the login of the client (withLogin).
//
// As in etcd, only a client that may do everything can manage users and roles:
// a user with the root role, or one that the files of this member let in
// without a limit.  While clients need not authenticate, everyone can.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// maxAuthName is PGRAFT_AUTH_NAME_MAX.
const maxAuthName = 255

func failedPrecondition(message string) *apiError {
	return &apiError{code: codeFailedPrecondition, message: message}
}

var (
	errUserEmpty       = invalid("etcdserver: user name is empty")
	errRoleEmpty       = invalid("etcdserver: role name is empty")
	errPermNotGiven    = invalid("etcdserver: permission not given")
	errAuthInvalid     = invalid("etcdserver: invalid auth management")
	errPasswordEmpty   = invalid("pgraft: the password must not be empty")
	errAuthNameInvalid = invalid("pgraft: the name of a user or role must be text of at most 255 bytes")
	errUserNotFound    = failedPrecondition("etcdserver: user name not found")
	errRoleNotFound    = failedPrecondition("etcdserver: role name not found")

	// errAuthChanged says that a write was not carried out because the users
	// or roles had changed after the client's rights were checked.
	errAuthChanged = &apiError{code: codeUnavailable, message: "pgraft: the users or roles have just changed"}
)

// authErrors are the answers for the reasons of a refusal.
var authErrors = map[int]*apiError{
	authChanged:      errAuthChanged,
	authUserExists:   failedPrecondition("etcdserver: user name already exists"),
	authNoUser:       errUserNotFound,
	authRoleExists:   failedPrecondition("etcdserver: role name already exists"),
	authNoRole:       errRoleNotFound,
	authNotGranted:   failedPrecondition("etcdserver: role is not granted to the user"),
	authNoPermission: failedPrecondition("etcdserver: permission is not granted to the role"),
	authNoRootUser:   failedPrecondition("etcdserver: root user does not exist"),
	authNoRootRole:   failedPrecondition("etcdserver: root user does not have root role"),
	authInvalid:      errAuthInvalid,
	authTooLarge:     {code: codeResourceExhausted, message: "pgraft: too many users, roles and permissions"},
}

// writeAs puts an entry through raft for a client.  encode checks that the
// client may make the write, and returns the members of the entry.  It is
// called again if the users or roles changed on the way: the entry was not
// carried out then, and this member has the change.
func (s *clientServer) writeAs(ctx context.Context, access clientAccess, encode func(clientAccess) ([]byte, error)) ([]byte, error) {
	for {
		if err := checkLogin(ctx, access); err != nil {
			return nil, err
		}
		entry, err := encode(access)
		if err != nil {
			return nil, err
		}
		data, err := s.raft.write(ctx, entry)
		if err = storeError(err); err != errAuthChanged {
			return data, err
		}
		access = s.cfg.auth.accessOf(access.user)
	}
}

// stillAllowed checks after a read that the client's rights are those it was
// made with, or that the new ones allow it as well.
func (s *clientServer) stillAllowed(ctx context.Context, access clientAccess, check func(clientAccess) error) error {
	now := s.cfg.auth.accessOf(access.user)
	if err := checkLogin(ctx, now); err != nil || now.revision == access.revision {
		return err
	}
	return check(now)
}

// needsAuthStore says whether a member has to know the users and roles of the
// store to treat an entry like the others: one that changes them, and once
// there are any, every write of a client.
func needsAuthStore(entry []byte) bool {
	if clientAuthStore.state.Load().revision > 0 {
		return true
	}
	_, rest, _ := bytes.Cut(entry, []byte(`,"term":`))
	_, rest, _ = bytes.Cut(rest, []byte(","))
	return bytes.HasPrefix(rest, []byte(`"type":"auth"`))
}

// authChange is the raft entry of a change, which pgraft_json.c reads.
type authChange struct {
	Type     string  `json:"type"`
	Op       string  `json:"op"`
	User     string  `json:"user,omitempty"`
	Role     string  `json:"role,omitempty"`
	Verifier string  `json:"verifier,omitempty"`
	Perm     *int    `json:"perm,omitempty"`
	Key      *string `json:"key,omitempty"` // hexadecimal, as the end
	End      *string `json:"end,omitempty"`
	entryAuth
}

func (s *clientServer) changeAuth(ctx context.Context, user string, e authChange) error {
	e.Type = "auth"
	_, err := s.writeAs(ctx, s.cfg.auth.accessOf(user), func(access clientAccess) ([]byte, error) {
		if !access.admin() {
			return nil, errPermissionDenied
		}
		e.entryAuth = access.entryAuth()
		return json.Marshal(e)
	})
	return err
}

// readAuth returns the users and roles as they are after every change that was
// confirmed before.  allowed says whether the client may see what it asks for;
// one that may do everything can see all of it.
func (s *clientServer) readAuth(ctx context.Context, user string, allowed func(st *authState) bool) (*authState, error) {
	after, err := s.readPoint(ctx, false)
	if err != nil {
		return nil, err
	}
	// The worker has passed on the users and roles when it answers.
	if _, err := s.queue.do(ctx, workerReqHealth, nil, after); err != nil {
		return nil, storeError(err)
	}
	st := s.cfg.auth.storeState()
	access := s.cfg.auth.accessIn(st, user)
	if err := checkLogin(ctx, access); err != nil {
		return nil, err
	}
	if !access.admin() && !allowed(st) {
		return nil, errPermissionDenied
	}
	return st, nil
}

func nobodyElse(*authState) bool { return false }

func checkAuthName(name string, empty *apiError) error {
	switch {
	case name == "":
		return empty
	case len(name) > maxAuthName || !utf8.ValidString(name) || strings.IndexByte(name, 0) >= 0:
		return errAuthNameInvalid
	}
	return nil
}

// authenticateUser exchanges a name and password for a token.
func (s *clientServer) authenticateUser(ctx context.Context, name, password string) (string, error) {
	if !s.cfg.auth.passwords() {
		return "", errAuthNotEnabled
	}
	token, err := s.cfg.auth.login(ctx, name, password, time.Now())
	if err == errAuthFailed {
		s.noise.log("refused a client login: the user name or password is wrong")
	}
	return token, err
}

func (s *clientServer) authEnable(ctx context.Context, user string) error {
	return s.changeAuth(ctx, user, authChange{Op: "enable"})
}

func (s *clientServer) authDisable(ctx context.Context, user string) error {
	return s.changeAuth(ctx, user, authChange{Op: "disable"})
}

// hashFor hashes a password for a client that may set one.  Others are turned
// away first, as hashing takes long.
func (s *clientServer) hashFor(ctx context.Context, user, password string) (string, error) {
	if !s.cfg.auth.accessOf(user).admin() {
		return "", errPermissionDenied
	}
	if password == "" {
		return "", errPasswordEmpty
	}
	return clientAuthStore.newVerifier(ctx, password)
}

// authUserAdd adds a user.  One without a password can only use a certificate.
func (s *clientServer) authUserAdd(ctx context.Context, user, name, password string, noPassword bool) error {
	if err := checkAuthName(name, errUserEmpty); err != nil {
		return err
	}
	e := authChange{Op: "user_add", User: name}
	if !noPassword {
		var err error
		if e.Verifier, err = s.hashFor(ctx, user, password); err != nil {
			return err
		}
	}
	return s.changeAuth(ctx, user, e)
}

func (s *clientServer) authUserChangePassword(ctx context.Context, user, name, password string) error {
	if err := checkAuthName(name, errUserEmpty); err != nil {
		return err
	}
	hashed, err := s.hashFor(ctx, user, password)
	if err != nil {
		return err
	}
	return s.changeAuth(ctx, user, authChange{Op: "user_password", User: name, Verifier: hashed})
}

func (s *clientServer) authUserDelete(ctx context.Context, user, name string) error {
	if err := checkAuthName(name, errUserEmpty); err != nil {
		return err
	}
	return s.changeAuth(ctx, user, authChange{Op: "user_delete", User: name})
}

// authUserGet returns the roles of a user.  Every user may ask about itself.
func (s *clientServer) authUserGet(ctx context.Context, user, name string) ([]string, error) {
	st, err := s.readAuth(ctx, user, func(st *authState) bool { return st.enabled && user == name && st.users[user] != nil })
	if err != nil {
		return nil, err
	}
	u := st.users[name]
	if u == nil {
		return nil, errUserNotFound
	}
	return u.roles, nil
}

func (s *clientServer) authUserList(ctx context.Context, user string) ([]string, error) {
	st, err := s.readAuth(ctx, user, nobodyElse)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(st.users))
	for name := range st.users {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func (s *clientServer) authUserGrantRole(ctx context.Context, user, name, role string) error {
	return s.changeUserRole(ctx, user, authChange{Op: "user_grant", User: name, Role: role})
}

func (s *clientServer) authUserRevokeRole(ctx context.Context, user, name, role string) error {
	return s.changeUserRole(ctx, user, authChange{Op: "user_revoke", User: name, Role: role})
}

func (s *clientServer) changeUserRole(ctx context.Context, user string, e authChange) error {
	if err := checkAuthName(e.User, errUserEmpty); err != nil {
		return err
	}
	if err := checkAuthName(e.Role, errRoleEmpty); err != nil {
		return err
	}
	return s.changeAuth(ctx, user, e)
}

func (s *clientServer) authRoleAdd(ctx context.Context, user, role string) error {
	if err := checkAuthName(role, errRoleEmpty); err != nil {
		return err
	}
	return s.changeAuth(ctx, user, authChange{Op: "role_add", Role: role})
}

func (s *clientServer) authRoleDelete(ctx context.Context, user, role string) error {
	if err := checkAuthName(role, errRoleEmpty); err != nil {
		return err
	}
	return s.changeAuth(ctx, user, authChange{Op: "role_delete", Role: role})
}

// authRoleGet returns the permissions of a role.  A user may ask about the
// roles it has.
func (s *clientServer) authRoleGet(ctx context.Context, user, role string) ([]authPermission, error) {
	st, err := s.readAuth(ctx, user, func(st *authState) bool {
		u := st.users[user]
		return st.enabled && u != nil && slices.Contains(u.roles, role)
	})
	if err != nil {
		return nil, err
	}
	perms, ok := st.roles[role]
	if !ok {
		return nil, errRoleNotFound
	}
	return perms, nil
}

func (s *clientServer) authRoleList(ctx context.Context, user string) ([]string, error) {
	st, err := s.readAuth(ctx, user, nobodyElse)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(st.roles))
	for name := range st.roles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// authRoleGrantPermission gives a role a permission, in place of the one it may
// have for exactly the same span.
func (s *clientServer) authRoleGrantPermission(ctx context.Context, user, role string, p authPermission) error {
	return s.changePermission(ctx, user, authChange{Op: "role_grant", Role: role, Perm: &p.kind}, p.keySpan)
}

func (s *clientServer) authRoleRevokePermission(ctx context.Context, user, role string, k keySpan) error {
	return s.changePermission(ctx, user, authChange{Op: "role_revoke", Role: role}, k)
}

func (s *clientServer) changePermission(ctx context.Context, user string, e authChange, k keySpan) error {
	if err := checkAuthName(e.Role, errRoleEmpty); err != nil {
		return err
	}
	if len(k.key) == 0 && k.single() {
		return errEmptyKey
	}
	if !k.single() && !k.fromKey() && bytes.Compare(k.key, k.end) >= 0 {
		return errAuthInvalid
	}
	if e.Perm != nil && (*e.Perm < permRead || *e.Perm > permReadWrite) {
		return errPermNotGiven
	}
	key, end := hex.EncodeToString(k.key), hex.EncodeToString(k.end)
	e.Key, e.End = &key, &end
	return s.changeAuth(ctx, user, e)
}
