package main

// Tests for the version of the peer protocol: nodes of releases 2.x and of
// this one refuse each other, and both sides say why.

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

// helloSize is the size of the hello, the same in every version.
const helloSize = len(peerMagic) + 1 + 8 + peerNonceSize

// peerHello returns the first message of a dialer that speaks a version.
func peerHello(version byte, id uint64) []byte {
	hello := append([]byte(peerMagic), version)
	hello = binary.BigEndian.AppendUint64(hello, id)
	return append(hello, make([]byte, peerNonceSize)...)
}

func TestHandshakeRefusesOtherVersions(t *testing.T) {
	useNodeID(t, 1)

	for _, c := range []struct {
		name  string
		hello []byte
		want  string
	}{
		{"2.x", peerHello(peerProtoVer2x, 2), "node 2, runs pgraft 2.x: it cannot be in one cluster"},
		{"a later release", peerHello(peerProtoVer+1, 2), "node 2, speaks version 3 of the peer protocol"},
		{"a stranger", append([]byte("GET "), make([]byte, helloSize)...), "not a pgraft peer"},
	} {
		acceptErr, dialErr := peerPair(t,
			func(conn net.Conn, _ string) error {
				_, err := acceptHandshake(conn)
				return err
			},
			func(conn net.Conn, _ string) error {
				if _, err := conn.Write(c.hello); err != nil {
					return err
				}
				if n, _ := conn.Read(make([]byte, 1)); n != 0 {
					t.Errorf("%s: the acceptor answered", c.name)
				}
				return nil
			})
		wantErr(t, c.name, acceptErr, c.want)
		if dialErr != nil {
			t.Errorf("%s: cannot send the hello: %v", c.name, dialErr)
		}
	}
}

// A node of 2.x reads the whole hello, sees another version and closes the
// connection.
func TestHandshakeWithOldAcceptor(t *testing.T) {
	useNodeID(t, 1)

	acceptErr, dialErr := peerPair(t,
		func(conn net.Conn, _ string) error {
			hello := make([]byte, helloSize)
			if _, err := io.ReadFull(conn, hello); err != nil {
				return err
			}
			if hello[len(peerMagic)] == peerProtoVer2x {
				t.Error("the hello has the version of 2.x")
			}
			return nil
		},
		func(conn net.Conn, _ string) error { return dialHandshake(conn, 2) })
	if acceptErr != nil {
		t.Fatal(acceptErr)
	}
	wantErr(t, "dialer", dialErr, "If it runs pgraft 2.x, it cannot be in one cluster")
}

func TestHandshakeWithSameVersion(t *testing.T) {
	useNodeID(t, 1)

	// Both ends run in this process, so they have the same ID, and the
	// acceptor refuses that only after it has accepted the version.
	acceptErr, _ := peerPair(t,
		func(conn net.Conn, _ string) error {
			_, err := acceptHandshake(conn)
			return err
		},
		func(conn net.Conn, _ string) error { return dialHandshake(conn, 1) })
	wantErr(t, "acceptor", acceptErr, "invalid node ID 1")
}
