package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandgorgon/9p/client"
)

// output runs cmd and returns its trimmed standard output, failing the
// test if it fails.
func output(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(cmd.Args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// freeAddr returns a loopback address with a port nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// waitTCP waits until something accepts TCP connections on addr.
func waitTCP(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listening on %s", addr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Test9shOverTLS: 9sh on "another machine" (its own home, so its own
// 9auth identity) dials 9ramfs's -tls listener with 9ramfs's
// fingerprint, binds it and copies a file in and back out. Its files
// are owned by its short fingerprint. Demoted to read in
// authorized-peers, with no restart, it can still read but no longer
// write.
func Test9shOverTLS(t *testing.T) {
	h := home(t, "")
	shFP := output(t, withEnv(exec.Command(bin.sh, "-fingerprint"), h))

	idDir := t.TempDir()
	peers := filepath.Join(idDir, "authorized-peers")
	if err := os.WriteFile(peers, []byte(shFP+" write\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ramFP := output(t, exec.Command(bin.ramfs, "-fingerprint", "-identity", idDir))
	addr := freeAddr(t)
	sock := startRamfs(t, "-tls", addr, "-identity", idDir)
	waitTCP(t, addr)

	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("over tls\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run9sh(t, h, work, `
bind dial("`+addr+`", "`+ramFP+`"), /n/ram
cp(/local/a.txt, /n/ram/a.txt)?
cp(/n/ram/a.txt, /local/back.txt)?
`)
	if b, err := os.ReadFile(filepath.Join(work, "back.txt")); err != nil || string(b) != "over tls\n" {
		t.Errorf("copied back %q, %v", b, err)
	}

	// Seen from the Unix socket, 9sh's file is owned by its fingerprint.
	c, err := client.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root, err := c.Attach("check", "")
	if err != nil {
		t.Fatal(err)
	}
	fid, err := root.Walk("a.txt")
	if err != nil {
		t.Fatalf("a.txt not in 9ramfs: %v", err)
	}
	st, err := fid.Stat()
	fid.Clunk()
	if err != nil || st.Uid != shFP[:16] {
		t.Errorf("a.txt owner %q (%v), want %q", st.Uid, err, shFP[:16])
	}

	// Read only: reading still works, writing is refused. 9sh pinned
	// 9ramfs's fingerprint on the first dial, so the address is enough.
	if err := os.WriteFile(peers, []byte(shFP+" read\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run9sh(t, h, work, `
bind dial("`+addr+`"), /n/ram
cp(/n/ram/a.txt, /local/again.txt)?
`)
	script := filepath.Join(t.TempDir(), "write.ky")
	if err := os.WriteFile(script, []byte(`bind dial("`+addr+`"), /n/ram
cp(/local/a.txt, /n/ram/b.txt)?
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := withEnv(exec.Command(bin.sh, script), h)
	cmd.Dir = work
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not allowed with this connection's access") {
		t.Errorf("a read-only peer copying in: %v\n%s", err, out)
	}
}

// withEnv runs cmd with the environment for home h.
func withEnv(cmd *exec.Cmd, h string) *exec.Cmd {
	cmd.Env = env(h)
	return cmd
}
