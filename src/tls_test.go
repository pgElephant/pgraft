package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
)

// testCA is a certificate authority that lives for the length of a test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func newTestCA(t *testing.T, dir, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	ca := &testCA{cert: cert, key: key, file: filepath.Join(dir, name+"-ca.crt")}
	writePEM(t, ca.file, "CERTIFICATE", der)
	return ca
}

// issue writes a certificate for 127.0.0.1, usable by a listener and by a
// dialer, and its key, and returns the two paths.
func (ca *testCA) issue(t *testing.T, dir, name string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile := filepath.Join(dir, name+".crt")
	keyFile := filepath.Join(dir, name+".key")
	writePEM(t, certFile, "CERTIFICATE", der)
	writePEM(t, keyFile, "EC PRIVATE KEY", keyDER)
	return certFile, keyFile
}

func mustLoadPeerTLS(t *testing.T, s peerTLSSettings) *peerTLS {
	t.Helper()
	cfg, err := loadPeerTLS(s)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		t.Fatal("loadPeerTLS returned no configuration")
	}
	return cfg
}

// peerPair connects a dialer to an acceptor over the loopback interface and
// runs one function on each end.  It returns the address dialed and what
// each function returned.
func peerPair(t *testing.T, accept, dial func(conn net.Conn, addr string) error) (error, error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	addr := listener.Addr().String()

	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		accepted <- accept(conn, addr)
	}()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	dialErr := dial(conn, addr)
	conn.Close()
	return <-accepted, dialErr
}

// The two ends exchange one byte each way, so a handshake that only fails
// once data flows, as a refused client certificate does, is seen.
func tlsAccept(cfg *peerTLS) func(net.Conn, string) error {
	return func(conn net.Conn, _ string) error {
		secured, err := securePeerAccept(cfg, conn)
		if err != nil {
			return err
		}
		buf := make([]byte, 1)
		if _, err := io.ReadFull(secured, buf); err != nil {
			return err
		}
		_, err = secured.Write([]byte("a"))
		return err
	}
}

func tlsDial(cfg *peerTLS) func(net.Conn, string) error {
	return func(conn net.Conn, addr string) error {
		secured, err := securePeerDial(cfg, conn, addr)
		if err != nil {
			return err
		}
		if _, err := secured.Write([]byte("d")); err != nil {
			return err
		}
		buf := make([]byte, 1)
		_, err = io.ReadFull(secured, buf)
		return err
	}
}

func wantErr(t *testing.T, who string, err error, text string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error, want one containing %q", who, text)
	} else if !strings.Contains(err.Error(), text) {
		t.Errorf("%s: error %q does not contain %q", who, err, text)
	}
}

func TestLoadPeerTLSSettings(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "cluster")
	cert, key := ca.issue(t, dir, "node")
	empty := filepath.Join(dir, "empty.crt")
	if err := os.WriteFile(empty, []byte("not a certificate\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadPeerTLS(peerTLSSettings{})
	if cfg != nil || err != nil {
		t.Fatalf("no settings: got %v, %v; want no TLS and no error", cfg, err)
	}

	bad := map[string]peerTLSSettings{
		"certificate without key":   {certFile: cert},
		"key without certificate":   {keyFile: key},
		"client auth without TLS":   {clientCertAuth: true},
		"CA without TLS":            {caFile: ca.file},
		"client cert without TLS":   {clientCertFile: cert, clientKeyFile: key},
		"client auth without CA":    {certFile: cert, keyFile: key, clientCertAuth: true},
		"client cert without key":   {certFile: cert, keyFile: key, clientCertFile: cert},
		"missing certificate file":  {certFile: filepath.Join(dir, "none.crt"), keyFile: key},
		"key of another cert":       {certFile: ca.file, keyFile: key},
		"missing CA file":           {certFile: cert, keyFile: key, caFile: filepath.Join(dir, "none.crt")},
		"CA file with no cert":      {certFile: cert, keyFile: key, caFile: empty},
		"missing client cert files": {certFile: cert, keyFile: key, clientCertFile: empty, clientKeyFile: key},
	}
	for name, s := range bad {
		if cfg, err := loadPeerTLS(s); err == nil || cfg != nil {
			t.Errorf("%s: got %v, %v; want an error", name, cfg, err)
		}
	}

	cfg = mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file})
	if cfg.server.ClientAuth != tls.NoClientCert {
		t.Errorf("client certificates are requested without client_cert_auth")
	}
	cfg = mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file, clientCertAuth: true})
	if cfg.server.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("client certificates are not required with client_cert_auth")
	}
}

func TestPeerTLSMutualAuthentication(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "cluster")
	cert1, key1 := ca.issue(t, dir, "node1")
	cert2, key2 := ca.issue(t, dir, "node2")
	node1 := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert1, keyFile: key1, caFile: ca.file, clientCertAuth: true})
	node2 := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert2, keyFile: key2, caFile: ca.file, clientCertAuth: true})

	acceptErr, dialErr := peerPair(t, tlsAccept(node2), tlsDial(node1))
	if acceptErr != nil || dialErr != nil {
		t.Fatalf("mutual TLS between two members failed: accept: %v, dial: %v", acceptErr, dialErr)
	}
}

func TestPeerTLSRefusesUntrustedClientCertificate(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "cluster")
	other := newTestCA(t, dir, "other")
	cert, key := ca.issue(t, dir, "node")
	rogueCert, rogueKey := other.issue(t, dir, "rogue")
	node := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file, clientCertAuth: true})

	// The rogue trusts the cluster's CA, so it accepts the node's
	// certificate; its own is signed by a CA the node does not trust.
	rogue := mustLoadPeerTLS(t, peerTLSSettings{certFile: rogueCert, keyFile: rogueKey, caFile: ca.file})
	acceptErr, dialErr := peerPair(t, tlsAccept(node), tlsDial(rogue))
	wantErr(t, "acceptor", acceptErr, "TLS handshake failed")
	if dialErr == nil {
		t.Errorf("a dialer with an untrusted certificate exchanged data")
	}

	// A dialer that presents no certificate at all.
	rogue.client.Certificates = nil
	acceptErr, dialErr = peerPair(t, tlsAccept(node), tlsDial(rogue))
	wantErr(t, "acceptor", acceptErr, "TLS handshake failed")
	if dialErr == nil {
		t.Errorf("a dialer with no certificate exchanged data")
	}

	// Without client_cert_auth the same dialer is let in at this layer.
	open := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file})
	acceptErr, dialErr = peerPair(t, tlsAccept(open), tlsDial(rogue))
	if acceptErr != nil || dialErr != nil {
		t.Errorf("without client_cert_auth: accept: %v, dial: %v", acceptErr, dialErr)
	}
}

func TestPeerTLSChecksAcceptorCertificate(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "cluster")
	other := newTestCA(t, dir, "other")
	cert, key := ca.issue(t, dir, "node")
	rogueCert, rogueKey := other.issue(t, dir, "rogue")
	node := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file})
	rogue := mustLoadPeerTLS(t, peerTLSSettings{certFile: rogueCert, keyFile: rogueKey, caFile: other.file})

	_, dialErr := peerPair(t, tlsAccept(rogue), tlsDial(node))
	wantErr(t, "dialer", dialErr, "TLS handshake failed")

	// The certificate names 127.0.0.1 only, so it is not valid for a peer
	// that is configured under another name.
	_, dialErr = peerPair(t, tlsAccept(node), func(conn net.Conn, addr string) error {
		_, port, _ := net.SplitHostPort(addr)
		return tlsDial(node)(conn, net.JoinHostPort("node2.example", port))
	})
	wantErr(t, "dialer", dialErr, "TLS handshake failed")
}

// useNodeID makes the token handshake run as the given node.
func useNodeID(t *testing.T, id uint64) {
	oldConfig, oldKey := raftConfig, peerAuthKey
	t.Cleanup(func() { raftConfig, peerAuthKey = oldConfig, oldKey })
	raftConfig = &raft.Config{ID: id}
	peerAuthKey = derivePeerAuthKey("tls-test")
}

func TestPeerTLSMixedWithPlainText(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "cluster")
	cert, key := ca.issue(t, dir, "node")
	secure := mustLoadPeerTLS(t, peerTLSSettings{certFile: cert, keyFile: key, caFile: ca.file, clientCertAuth: true})
	useNodeID(t, 1)

	// A plain-text dialer and a TLS acceptor.
	acceptErr, dialErr := peerPair(t,
		func(conn net.Conn, _ string) error {
			_, err := securePeerAccept(secure, conn)
			return err
		},
		func(conn net.Conn, addr string) error {
			plain, err := securePeerDial(nil, conn, addr)
			if err != nil {
				return err
			}
			return dialHandshake(plain, 2)
		})
	wantErr(t, "TLS acceptor", acceptErr, "connected without TLS")
	wantErr(t, "plain-text dialer", dialErr, "requires TLS")

	// A TLS dialer and a plain-text acceptor.
	acceptErr, dialErr = peerPair(t,
		func(conn net.Conn, _ string) error {
			plain, err := securePeerAccept(nil, conn)
			if err != nil {
				return err
			}
			_, err = acceptHandshake(plain)
			return err
		},
		func(conn net.Conn, addr string) error {
			_, err := securePeerDial(secure, conn, addr)
			return err
		})
	wantErr(t, "plain-text acceptor", acceptErr, "started a TLS handshake")
	wantErr(t, "TLS dialer", dialErr, "does not use TLS")
}
