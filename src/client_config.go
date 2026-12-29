package main

// Settings of the client server: the addresses, TLS and authentication.
// They are checked when raft is initialized, before this node takes part in
// the cluster, and a combination that cannot take effect is an error.

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// clientSettings are the settings as the C side passes them.
type clientSettings struct {
	listenURLs     string
	advertiseURLs  string
	certFile       string
	keyFile        string
	caFile         string
	certAuth       bool
	passwordFile   string
	accessFile     string
	maxConnections int
	requestTimeout time.Duration
	metrics        metricsAccess
}

// clientConfig is what they come to.
type clientConfig struct {
	listen         []clientURL
	advertise      []string    // this member's client URLs, for other clients
	tls            *tls.Config // for the https:// listeners
	auth           clientAuth
	maxConnections int
	requestTimeout time.Duration
	metrics        metricsAccess
}

type clientURL struct {
	text string // as configured
	host string
	addr string // host:port
	tls  bool
}

// parseClientURLs parses a comma-separated list of URLs.
func parseClientURLs(setting, list string) ([]clientURL, error) {
	var out []clientURL
	for _, text := range strings.Split(list, ",") {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		u, err := url.Parse(text)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a URL", setting, text)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("%s: %q must start with http:// or https://", setting, text)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 || u.Hostname() == "" {
			return nil, fmt.Errorf("%s: %q must have a host and a port", setting, text)
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return nil, fmt.Errorf("%s: %q must have nothing after the port or before the host", setting, text)
		}
		out = append(out, clientURL{
			text: strings.TrimSuffix(text, "/"),
			host: u.Hostname(),
			addr: net.JoinHostPort(u.Hostname(), u.Port()),
			tls:  u.Scheme == "https",
		})
	}
	return out, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

func isWildcard(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// loadClientConfig checks the settings and reads the files they name.  It
// returns nil if no client port is asked for.  clusterKey is a secret shared
// by the members, used to make tokens.
func loadClientConfig(s clientSettings, clusterKey []byte) (*clientConfig, error) {
	listen, err := parseClientURLs("pgraft.listen_client_urls", s.listenURLs)
	if err != nil {
		return nil, err
	}
	advertise, err := parseClientURLs("pgraft.advertise_client_urls", s.advertiseURLs)
	if err != nil {
		return nil, err
	}
	if len(listen) == 0 {
		if len(advertise) > 0 || s.certFile != "" || s.keyFile != "" || s.caFile != "" ||
			s.certAuth || s.passwordFile != "" || s.accessFile != "" {
			logWarning("settings of the client port are set, but pgraft.listen_client_urls " +
				"is empty, so no client port is opened")
		}
		return nil, nil
	}

	cfg := &clientConfig{
		listen:         listen,
		maxConnections: s.maxConnections,
		requestTimeout: s.requestTimeout,
		metrics:        s.metrics,
	}
	if cfg.tls, err = loadClientTLS(s, listen); err != nil {
		return nil, err
	}
	cfg.auth.certificates = s.certAuth
	if s.passwordFile != "" {
		if cfg.auth.users, err = loadPasswordFile(s.passwordFile, clusterKey); err != nil {
			return nil, err
		}
	}

	if s.accessFile != "" {
		if !cfg.auth.required() {
			return nil, errors.New("pgraft.client_api_access_file is set, but clients are not " +
				"authenticated; set pgraft.client_api_password_file or pgraft.client_api_cert_auth")
		}
		known := cfg.auth.users
		if s.certAuth {
			known = nil // the names in certificates cannot be known
		}
		if cfg.auth.access, err = loadAccessFile(s.accessFile, known); err != nil {
			return nil, err
		}
	}

	for _, u := range advertise {
		if isWildcard(u.host) {
			return nil, fmt.Errorf("pgraft.advertise_client_urls: clients cannot connect to %s; "+
				"use an address of this host", u.text)
		}
		cfg.advertise = append(cfg.advertise, u.text)
	}
	if len(advertise) == 0 {
		for _, u := range listen {
			if !isWildcard(u.host) {
				cfg.advertise = append(cfg.advertise, u.text)
			}
		}
		if len(cfg.advertise) == 0 {
			logWarning("pgraft.advertise_client_urls is not set and pgraft.listen_client_urls " +
				"names no address of this host, so clients cannot be told this member's address")
		}
	}

	for _, u := range listen {
		switch {
		case isLoopback(u.host):
		case !cfg.auth.required():
			logWarning("the client port at %s has no authentication: anyone who can connect "+
				"to it has full access (see pgraft.client_api_password_file and "+
				"pgraft.client_api_cert_auth)", u.text)
		case !u.tls:
			logWarning("the client port at %s does not use TLS: passwords and tokens are "+
				"sent over the network in clear text", u.text)
		}
	}
	return cfg, nil
}

// loadClientTLS builds the TLS configuration for the https:// listeners, or
// returns nil if there are none.
func loadClientTLS(s clientSettings, listen []clientURL) (*tls.Config, error) {
	secure, plain := false, ""
	for _, u := range listen {
		if u.tls {
			secure = true
		} else {
			plain = u.text
		}
	}
	configured := s.certFile != "" || s.keyFile != "" || s.caFile != "" || s.certAuth
	if !secure {
		if configured {
			return nil, errors.New("TLS is configured for the client port, but " +
				"pgraft.listen_client_urls has no https:// URL")
		}
		return nil, nil
	}
	if s.certFile == "" || s.keyFile == "" {
		return nil, errors.New("pgraft.listen_client_urls has an https:// URL, which needs both " +
			"pgraft.client_api_cert_file and pgraft.client_api_key_file")
	}
	if s.certAuth && s.caFile == "" {
		return nil, errors.New("pgraft.client_api_cert_auth is on, but " +
			"pgraft.client_api_trusted_ca_file is not set")
	}
	if !s.certAuth && s.caFile != "" {
		return nil, errors.New("pgraft.client_api_trusted_ca_file is set, but " +
			"pgraft.client_api_cert_auth is off, so no client certificate would be checked")
	}
	// Without passwords, nobody could be let in on a listener without TLS.
	if s.certAuth && plain != "" && s.passwordFile == "" {
		return nil, fmt.Errorf("pgraft.client_api_cert_auth is on, but a client of %s cannot "+
			"present a certificate; use https:// or set pgraft.client_api_password_file", plain)
	}

	cert, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
	if err != nil {
		return nil, fmt.Errorf("cannot load the certificate %s and key %s: %v", s.certFile, s.keyFile, err)
	}
	// A client that offers both protocols gets the first, with the JSON API;
	// gRPC clients offer only h2.
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1", "h2"}}
	if s.certAuth {
		if cfg.ClientCAs, err = loadCAFile(s.caFile); err != nil {
			return nil, err
		}
		// With passwords as well, a client may use either; authenticate()
		// refuses one that has neither.
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		if s.passwordFile != "" {
			cfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	return cfg, nil
}

// Authentication.
//
// Clients that do not use certificates have a user name and password, listed
// in a file.  PostgreSQL roles are not used: the worker has no database
// connection to look them up with, and a cluster manager needs the service
// before there is a primary to manage roles on.
//
// A client sends the password with every request (HTTP basic authentication),
// or logs in once and sends the token it got, as etcd's clients do.  A token
// is the user name and an expiry time with a MAC.  The key of the MAC is made
// of the cluster token and the user's password, so every member accepts a
// token any member issued, nothing has to be stored, and a changed password
// ends the tokens issued under the old one.

// clientTokenLifetime is how long a token is accepted; clients then log in
// again.
const clientTokenLifetime = time.Hour

type clientAuth struct {
	certificates bool                  // a verified certificate is accepted
	users        map[string]clientUser // nil without a password file
	access       map[string]clientAccess
}

type clientUser struct {
	password []byte // keyed digest, see passwordDigest
	tokenKey []byte
}

// passwordKey keys the digests that passwords are kept and compared as, so
// that comparing takes the same time whatever the passwords are.
var passwordKey = func() []byte {
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	return key
}()

func macOf(key []byte, parts ...string) []byte {
	mac := hmac.New(sha256.New, key)
	for _, p := range parts {
		// The length keeps ("ab", "c") apart from ("a", "bc").
		fmt.Fprintf(mac, "%d:%s", len(p), p)
	}
	return mac.Sum(nil)
}

func passwordDigest(password string) []byte {
	return macOf(passwordKey, password)
}

func (a *clientAuth) required() bool {
	return a.certificates || a.users != nil
}

// login checks a user name and password and returns a token for the user.
func (a *clientAuth) login(name, password string, now time.Time) (string, bool) {
	if !a.checkPassword(name, password) {
		return "", false
	}
	return a.issueToken(name, now.Add(clientTokenLifetime)), true
}

func (a *clientAuth) checkPassword(name, password string) bool {
	// An unknown name costs the same comparison as a known one.
	user, known := a.users[name]
	want := user.password
	if !known {
		want = make([]byte, sha256.Size)
	}
	return hmac.Equal(passwordDigest(password), want) && known
}

func (a *clientAuth) issueToken(name string, expires time.Time) string {
	deadline := strconv.FormatInt(expires.Unix(), 10)
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(name)) + "." + deadline + "." +
		enc.EncodeToString(macOf(a.users[name].tokenKey, "client", name, deadline))
}

// checkToken returns the user a valid token was issued to.
func (a *clientAuth) checkToken(token string, now time.Time) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}
	name, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	user, known := a.users[string(name)]
	if !known || !hmac.Equal(mac, macOf(user.tokenKey, "client", string(name), parts[1])) {
		return "", false
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() >= expires {
		return "", false
	}
	return string(name), true
}

// authenticate returns the name of the client that sent a request, empty if
// no authentication is asked for, and whether the client may go on.
func (a *clientAuth) authenticate(r *http.Request, now time.Time) (string, bool) {
	if !a.required() {
		return "", true
	}
	if a.certificates && r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
		return r.TLS.VerifiedChains[0][0].Subject.CommonName, true
	}
	if a.users == nil {
		return "", false
	}
	if name, password, ok := r.BasicAuth(); ok {
		return name, a.checkPassword(name, password)
	}
	// etcd's clients send the bare token.
	return a.checkToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), now)
}

// openPrivateFile opens a file that others must not be able to read or
// change.
func openPrivateFile(setting, path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", setting, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %v", setting, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s: %s is not a regular file", setting, path)
	}
	// The rule PostgreSQL has for private keys: the group may read the file
	// only if root owns it.
	forbidden := os.FileMode(0077)
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Uid == 0 {
		forbidden = 0037
	}
	if st.Mode().Perm()&forbidden != 0 {
		f.Close()
		return nil, fmt.Errorf("%s: %s has group or world access; its permissions must be "+
			"u=rw (0600) or less, or u=rw,g=r (0640) or less if root owns it", setting, path)
	}

	return f, nil
}

// loadPasswordFile reads "name:password" lines.  Errors give the line number
// and never what is on it.
func loadPasswordFile(path string, clusterKey []byte) (map[string]clientUser, error) {
	const setting = "pgraft.client_api_password_file"

	f, err := openPrivateFile(setting, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	users := make(map[string]clientUser)
	lines := bufio.NewScanner(io.LimitReader(f, 1<<20))
	for n := 1; lines.Scan(); n++ {
		line := lines.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, password, ok := strings.Cut(line, ":")
		if !ok || name == "" || password == "" {
			return nil, fmt.Errorf("%s: line %d of %s is not of the form name:password", setting, n, path)
		}
		if _, dup := users[name]; dup {
			return nil, fmt.Errorf("%s: line %d of %s repeats a user name", setting, n, path)
		}
		users[name] = clientUser{
			password: passwordDigest(password),
			tokenKey: macOf(clusterKey, "client token", name, password),
		}
	}
	if lines.Err() != nil {
		return nil, fmt.Errorf("%s: cannot read %s: %v", setting, path, lines.Err())
	}
	if len(users) == 0 {
		return nil, fmt.Errorf("%s: %s lists no user", setting, path)
	}
	return users, nil
}
