package main

// The endpoints of etcd's JSON gateway for users and roles.  What they do is
// in client_auth.go.

import (
	"context"
	"net/http"
)

func (s *clientServer) authRoutes() []clientRoute {
	var routes []clientRoute
	for _, prefix := range apiPrefixes {
		post := func(path string, handle clientHandler) {
			routes = append(routes, clientRoute{method: http.MethodPost, path: prefix + "/auth/" + path,
				handle: handle, usesStore: true})
		}
		post("enable", s.authHandler(func(ctx context.Context, user string, _ apiMessage) error {
			return s.authEnable(ctx, user)
		}))
		post("disable", s.authHandler(func(ctx context.Context, user string, _ apiMessage) error {
			return s.authDisable(ctx, user)
		}))
		post("user/add", s.authHandler(s.serveUserAdd))
		post("user/get", s.serveUserGet)
		post("user/list", s.serveUserList)
		post("user/delete", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			name := m.string("name")
			return firstError(m, func() error { return s.authUserDelete(ctx, user, name) })
		}))
		post("user/changepw", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			name, password := m.string("name"), m.string("password")
			return firstError(m, func() error { return s.authUserChangePassword(ctx, user, name, password) })
		}))
		post("user/grant", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			name, role := m.string("user"), m.string("role")
			return firstError(m, func() error { return s.authUserGrantRole(ctx, user, name, role) })
		}))
		post("user/revoke", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			name, role := m.string("name"), m.string("role")
			return firstError(m, func() error { return s.authUserRevokeRole(ctx, user, name, role) })
		}))
		post("role/add", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			name := m.string("name")
			return firstError(m, func() error { return s.authRoleAdd(ctx, user, name) })
		}))
		post("role/get", s.serveRoleGet)
		post("role/list", s.serveRoleList)
		post("role/delete", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			role := m.string("role")
			return firstError(m, func() error { return s.authRoleDelete(ctx, user, role) })
		}))
		post("role/grant", s.authHandler(s.serveRoleGrant))
		post("role/revoke", s.authHandler(func(ctx context.Context, user string, m apiMessage) error {
			role, span := m.string("role"), m.span()
			return firstError(m, func() error { return s.authRoleRevokePermission(ctx, user, role, span) })
		}))
	}
	return routes
}

// firstError returns the error of reading a message, or that of acting on it.
func firstError(m apiMessage, act func() error) error {
	if *m.err != nil {
		return *m.err
	}
	return act()
}

// authHandler makes a handler of a change, whose answer is only a header.
func (s *clientServer) authHandler(change func(ctx context.Context, user string, m apiMessage) error) clientHandler {
	return func(ctx context.Context, req *clientRequest) (any, error) {
		m, err := decodeMessage(req.body)
		if err != nil {
			return nil, err
		}
		if err := change(ctx, req.user, m); err != nil {
			return nil, err
		}
		return struct {
			Header *responseHeader `json:"header"`
		}{s.currentHeader()}, nil
	}
}

func (s *clientServer) serveUserAdd(ctx context.Context, user string, m apiMessage) error {
	name, password, noPassword := m.string("name"), m.string("password"), false
	if options, ok := m.message("options"); ok {
		noPassword = options.bool("no_password")
	}
	return firstError(m, func() error { return s.authUserAdd(ctx, user, name, password, noPassword) })
}

func (s *clientServer) serveRoleGrant(ctx context.Context, user string, m apiMessage) error {
	role := m.string("name")
	perm, ok := m.message("perm")
	if !ok {
		return errPermNotGiven
	}
	p := authPermission{kind: perm.enum("permType", "READ", "WRITE", "READWRITE"), keySpan: perm.span()}
	return firstError(m, func() error { return s.authRoleGrantPermission(ctx, user, role, p) })
}

func (s *clientServer) serveUserGet(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	name := m.string("name")
	if *m.err != nil {
		return nil, *m.err
	}
	roles, err := s.authUserGet(ctx, req.user, name)
	if err != nil {
		return nil, err
	}
	return struct {
		Header *responseHeader `json:"header"`
		Roles  []string        `json:"roles,omitempty"`
	}{s.currentHeader(), roles}, nil
}

func (s *clientServer) serveUserList(ctx context.Context, req *clientRequest) (any, error) {
	users, err := s.authUserList(ctx, req.user)
	if err != nil {
		return nil, err
	}
	return struct {
		Header *responseHeader `json:"header"`
		Users  []string        `json:"users,omitempty"`
	}{s.currentHeader(), users}, nil
}

func (s *clientServer) serveRoleGet(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	role := m.string("role")
	if *m.err != nil {
		return nil, *m.err
	}
	perms, err := s.authRoleGet(ctx, req.user, role)
	if err != nil {
		return nil, err
	}
	type permission struct {
		Kind string `json:"permType,omitempty"` // READ is the default
		Key  []byte `json:"key,omitempty"`
		End  []byte `json:"range_end,omitempty"`
	}
	resp := struct {
		Header *responseHeader `json:"header"`
		Perms  []permission    `json:"perm,omitempty"`
	}{Header: s.currentHeader()}
	for _, p := range perms {
		resp.Perms = append(resp.Perms, permission{[...]string{"", "WRITE", "READWRITE"}[p.kind], p.key, p.end})
	}
	return resp, nil
}

func (s *clientServer) serveRoleList(ctx context.Context, req *clientRequest) (any, error) {
	roles, err := s.authRoleList(ctx, req.user)
	if err != nil {
		return nil, err
	}
	return struct {
		Header *responseHeader `json:"header"`
		Roles  []string        `json:"roles,omitempty"`
	}{s.currentHeader(), roles}, nil
}
