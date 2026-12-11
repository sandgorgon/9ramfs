package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	auth "github.com/sandgorgon/9auth"
	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
)

// newIdentity makes a fresh 9auth identity in its own directory.
func newIdentity(t *testing.T) (dir string, id *auth.Identity) {
	t.Helper()
	dir = t.TempDir()
	id, err := auth.LoadFrom(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, id
}

// authorize writes the server's authorized-peers file.
func authorize(t *testing.T, serverDir string, peers map[*auth.Identity]string) {
	t.Helper()
	var b strings.Builder
	for id, perm := range peers {
		fmt.Fprintf(&b, "%s %s\n", id.Fingerprint(), perm)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "authorized-peers"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dialTLS connects to addr as id, requiring the server to be server.
func dialTLS(t *testing.T, addr string, id, server *auth.Identity) (*client.Client, *client.Fid, error) {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, id.ClientTLSConfig(func(fp string) bool { return fp == server.Fingerprint() }))
	if err != nil {
		return nil, nil, err
	}
	c, err := client.NewClient(conn, client.WithUnixExtensions())
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	t.Cleanup(func() { c.Close() })
	root, err := c.Attach("whoever", "")
	return c, root, err
}

func TestTLSPeers(t *testing.T) {
	serverDir, server := newIdentity(t)
	_, writer := newIdentity(t)
	_, proposer := newIdentity(t)
	_, reader := newIdentity(t)
	_, stranger := newIdentity(t)
	authorize(t, serverDir, map[*auth.Identity]string{writer: "write", proposer: "propose", reader: "read"})
	d := startDaemon(t, "-tls", "127.0.0.1:0", "-identity", serverDir)
	if !strings.Contains(d.stderr.String(), "fingerprint "+server.Fingerprint()) {
		t.Errorf("startup log does not show the fingerprint:\n%s", d.stderr)
	}

	// A writer's files are owned by its short fingerprint.
	w, wroot, err := dialTLS(t, d.where.tls, writer, server)
	if err != nil {
		t.Fatalf("writer: %v", err)
	}
	f, err := w.Create("/f", 0o666, p9.OWRITE)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if st := statPath(t, wroot, "f"); st.Uid != writer.Fingerprint()[:16] {
		t.Errorf("writer's file is owned by %q, want %q", st.Uid, writer.Fingerprint()[:16])
	}

	// A reader can read but not change anything; the error carries
	// EACCES over 9P2000.u.
	r, _, err := dialTLS(t, d.where.tls, reader, server)
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	rf, err := r.Open("/f", p9.OREAD)
	if err != nil {
		t.Fatalf("reader opening for reading: %v", err)
	}
	if b, err := io.ReadAll(rf); err != nil || string(b) != "hello" {
		t.Errorf("reader read %q, %v", b, err)
	}
	rf.Close()
	if _, err := r.Open("/f", p9.OWRITE); !errors.Is(err, syscall.EACCES) {
		t.Errorf("reader opening for writing: %v, want EACCES", err)
	}
	if _, err := r.Create("/g", 0o666, p9.OWRITE); !errors.Is(err, syscall.EACCES) {
		t.Errorf("reader creating: %v, want EACCES", err)
	}

	// A proposer can create but not remove.
	p, proot, err := dialTLS(t, d.where.tls, proposer, server)
	if err != nil {
		t.Fatalf("proposer: %v", err)
	}
	pf, err := p.Create("/p", 0o666, p9.OWRITE)
	if err != nil {
		t.Fatalf("proposer creating: %v", err)
	}
	pf.Close()
	gone, err := proot.Walk("f")
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Remove(); !errors.Is(err, syscall.EACCES) {
		t.Errorf("proposer removing: %v, want EACCES", err)
	}

	// A stranger fails the handshake, but gets in once authorized,
	// with no restart.
	if _, _, err := dialTLS(t, d.where.tls, stranger, server); err == nil {
		t.Error("an unauthorized peer attached")
	}
	authorize(t, serverDir, map[*auth.Identity]string{writer: "write", stranger: "read"})
	if _, _, err := dialTLS(t, d.where.tls, stranger, server); err != nil {
		t.Errorf("a peer added to authorized-peers while running: %v", err)
	}
	if !strings.Contains(d.stderr.String(), "peer "+writer.Fingerprint()+" connected") {
		t.Errorf("no log line for the writer's connection:\n%s", d.stderr)
	}
}

// A client must check the server's fingerprint: one that expects
// another server is refused.
func TestTLSClientChecksServer(t *testing.T) {
	serverDir, _ := newIdentity(t)
	_, writer := newIdentity(t)
	_, impostor := newIdentity(t)
	authorize(t, serverDir, map[*auth.Identity]string{writer: "write"})
	d := startDaemon(t, "-tls", "127.0.0.1:0", "-identity", serverDir)
	if _, _, err := dialTLS(t, d.where.tls, writer, impostor); err == nil {
		t.Error("connected to a server with the wrong fingerprint")
	}
}

// A client that connects and never starts a handshake is dropped.
func TestTLSHandshakeTimeout(t *testing.T) {
	// Restored after the daemon stops: cleanups run last-in, first-out.
	old := handshakeTimeout
	t.Cleanup(func() { handshakeTimeout = old })
	handshakeTimeout = 100 * time.Millisecond
	serverDir, _ := newIdentity(t)
	d := startDaemon(t, "-tls", "127.0.0.1:0", "-identity", serverDir)
	c, err := net.Dial("tcp", d.where.tls)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("idle connection: read %v, want EOF once the handshake times out", err)
	}
}

func TestFingerprint(t *testing.T) {
	dir, id := newIdentity(t)
	var out strings.Builder
	if err := run(context.Background(), []string{"-fingerprint", "-identity", dir}, &out, io.Discard, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != id.Fingerprint() {
		t.Errorf("-fingerprint printed %q, want %q", got, id.Fingerprint())
	}

	// With no -identity, the user's shared identity, made on first use.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	out.Reset()
	if err := run(context.Background(), []string{"-fingerprint"}, &out, io.Discard, nil, nil); err != nil {
		t.Fatal(err)
	}
	shared, err := auth.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != shared.Fingerprint() {
		t.Errorf("-fingerprint printed %q, want the shared identity's %q", got, shared.Fingerprint())
	}
}

func TestTCP(t *testing.T) {
	d := startDaemon(t, "-tcp", "127.0.0.1:0")
	c, err := client.Dial("tcp", d.where.tcp)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root, err := c.Attach("alice", "")
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.Create("/f", 0o644, p9.OWRITE)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// Over -tcp, the client names itself.
	if st := statPath(t, root, "f"); st.Uid != "alice" {
		t.Errorf("-tcp file owner %q, want alice", st.Uid)
	}
	// The Unix socket serves the same tree.
	_, uroot := d.dial(t)
	statPath(t, uroot, "f")
}

func TestTCPOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan listening, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-unix", "", "-tcp", "127.0.0.1:0"}, io.Discard, io.Discard, nil, func(l listening) { ready <- l })
	}()
	var l listening
	select {
	case l = <-ready:
	case err := <-done:
		cancel()
		t.Fatal(err)
	}
	if l.unix != "" || l.tcp == "" {
		t.Errorf("listening on %+v, want only tcp", l)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestListenFlagErrors(t *testing.T) {
	for _, args := range [][]string{
		{"-unix", ""},
		{"-tcp", "0.0.0.0:0"},
		{"-tcp", ":0"},
		{"-tcp", "example.com:564"},
		{"-tcp", "nonsense"},
		{"-insecure"},
	} {
		// A flag that is wrongly accepted would serve until the
		// deadline; it fails the test instead of hanging it.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := run(ctx, args, io.Discard, io.Discard, nil, nil)
		cancel()
		if err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

func TestCheckLoopback(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:564": true,
		"127.1.2.3:564": true,
		"[::1]:564":     true,
		"localhost:564": true,
		"0.0.0.0:564":   false,
		":564":          false,
		"[::]:564":      false,
		"10.0.0.1:564":  false,
	} {
		if err := checkLoopback(addr); (err == nil) != ok {
			t.Errorf("checkLoopback(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}
