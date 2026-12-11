package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"path/filepath"
	"time"

	auth "github.com/sandgorgon/9auth"
	"github.com/sandgorgon/9ramfs/ramfs"
)

// peerNameLen is how many hex digits of a TLS peer's fingerprint name
// it as a user: 64 bits, enough that two peers never share a name.
const peerNameLen = 16

// peer is a TLS client that completed the handshake.
type peer struct {
	fingerprint string
	perm        auth.Permission
}

// name is the user name the peer's files are owned by.
func (p peer) name() string { return p.fingerprint[:peerNameLen] }

// access turns the peer's authorized-peers permission into what ramfs
// lets it do. The levels mean what they mean for 9sh -serve.
func (p peer) access() ramfs.Access {
	switch p.perm {
	case auth.PermWrite:
		return ramfs.FullAccess
	case auth.PermPropose:
		return ramfs.ProposeAccess
	default:
		return ramfs.ReadAccess
	}
}

type peerKey struct{}

// peerFrom returns the TLS peer of the connection ctx belongs to, and
// whether the connection came through -tls at all. A -tls connection
// whose handshake failed has a nil peer.
func peerFrom(ctx context.Context) (p *peer, isTLS bool) {
	p, isTLS = ctx.Value(peerKey{}).(*peer)
	return p, isTLS
}

// identity is the 9auth identity -tls serves with and the file that
// lists the peers it lets in.
type identity struct {
	id         *auth.Identity
	authorized string // path of the authorized-peers file
}

// loadIdentity loads (creating on first use) the 9auth identity in dir,
// or this user's shared one in ~/.config/9 when dir is empty. The
// authorized-peers file sits next to it.
func loadIdentity(dir string) (*identity, error) {
	var (
		id  *auth.Identity
		err error
	)
	if dir == "" {
		if dir, err = auth.ConfigDir(); err != nil {
			return nil, fmt.Errorf("identity: %w", err)
		}
		id, err = auth.Load()
	} else {
		id, err = auth.LoadFrom(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	return &identity{id: id, authorized: filepath.Join(dir, "authorized-peers")}, nil
}

// peers reads the authorized-peers file. It is read again for every
// connection, so a peer can be added or removed without a restart,
// which would lose everything 9ramfs holds.
func (i *identity) peers() (auth.AuthorizedPeers, error) {
	return auth.LoadAuthorizedPeers(i.authorized)
}

// listenTLS listens for mutual TLS on addr. Only a client whose
// fingerprint is in the authorized-peers file completes the handshake.
func (i *identity) listenTLS(addr string, logger *log.Logger) (net.Listener, error) {
	cfg := i.id.ServerTLSConfig(func(fp string) bool {
		peers, err := i.peers()
		if err != nil {
			logger.Printf("refusing %s: %v", fp, err)
			return false
		}
		_, ok := peers[fp]
		return ok
	})
	l, err := tls.Listen("tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("-tls: %w", err)
	}
	return l, nil
}

// handshakeTimeout bounds a TLS handshake, so a client that connects
// and never completes one does not hold its connection forever.
var handshakeTimeout = 30 * time.Second

// tlsContext completes c's handshake before any 9P message is read
// (tls.Listener's Accept returns before it, and the peer check runs as
// part of it) and records the peer in ctx. A connection that fails
// the handshake gets a nil peer, which Attach refuses; the server's
// first read on it fails anyway.
func (i *identity) tlsContext(ctx context.Context, c *tls.Conn, logger *log.Logger) context.Context {
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := c.HandshakeContext(hctx)
	cancel()
	if err != nil {
		logger.Printf("refused connection from %s: %v", c.RemoteAddr(), err)
		return context.WithValue(ctx, peerKey{}, (*peer)(nil))
	}
	var p *peer
	if certs := c.ConnectionState().PeerCertificates; len(certs) > 0 {
		if fp, err := auth.FingerprintOf(certs[0]); err == nil {
			if peers, err := i.peers(); err == nil {
				if perm, ok := peers[fp]; ok {
					p = &peer{fingerprint: fp, perm: perm}
				}
			}
		}
	}
	if p == nil {
		logger.Printf("refused connection from %s: peer is no longer authorized", c.RemoteAddr())
	} else {
		logger.Printf("peer %s connected from %s (%s)", p.fingerprint, c.RemoteAddr(), p.perm)
	}
	return context.WithValue(ctx, peerKey{}, p)
}

// checkLoopback refuses a -tcp address that is not on the loopback
// interface: plain 9P has no authentication or encryption, and the
// client names its own user.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-tcp %s: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("-tcp %s: not a loopback address; plain 9P has no authentication, so use 127.0.0.1, ::1 or localhost, or -tls for other machines (-insecure overrides this)", addr)
}
