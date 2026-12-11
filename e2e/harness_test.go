package e2e

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bin holds the paths of the binaries TestMain builds.
var bin struct {
	ramfs, sh, pc, ed string
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "9ramfs-e2e-bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bin.ramfs = filepath.Join(dir, "9ramfs")
	bin.sh = filepath.Join(dir, "9sh")
	bin.pc = filepath.Join(dir, "9pc")
	bin.ed = filepath.Join(dir, "9ed")
	for out, pkg := range map[string]string{
		bin.ramfs: "github.com/sandgorgon/9ramfs/cmd/9ramfs",
		bin.sh:    "github.com/sandgorgon/9sh/cmd/9sh",
		bin.pc:    "github.com/sandgorgon/9p/cmd/9pc",
		bin.ed:    "github.com/sandgorgon/9ed/cmd/9ed",
	} {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "building %s: %v\n", pkg, err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// shortDir returns a fresh directory with a path short enough for Unix
// sockets (t.TempDir can be too long).
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "e2e")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// home returns an empty home directory, so 9sh reads no real user's
// config or dotfiles. If commonKy is not empty it is installed as the
// dotfile 9sh runs at startup (~/.config/9/ns/common.ky).
func home(t *testing.T, commonKy string) string {
	t.Helper()
	h := t.TempDir()
	if commonKy != "" {
		ns := filepath.Join(h, ".config", "9", "ns")
		if err := os.MkdirAll(ns, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ns, "common.ky"), []byte(commonKy), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// env is the environment for a child process with the given home. It
// drops XDG_CONFIG_HOME, so config (9auth identities included) comes
// from that home, never the real user's.
func env(home string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "_9SH_UNIX_SOCK=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+home)
}

// proc is a background process started by start.
type proc struct {
	cmd    *exec.Cmd
	stderr *bytes.Buffer
}

// start runs a long-lived process and waits until it is accepting
// connections on sock. It is stopped with SIGTERM when the test ends.
func start(t *testing.T, sock string, cmd *exec.Cmd) *proc {
	t.Helper()
	p := &proc{cmd: cmd, stderr: &bytes.Buffer{}}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", cmd.Path, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			t.Errorf("%s did not stop on SIGTERM", filepath.Base(cmd.Path))
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return p
		}
		select {
		case err := <-exited:
			t.Fatalf("%s exited at startup: %v\n%s", filepath.Base(cmd.Path), err, p.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never listened on %s\n%s", filepath.Base(cmd.Path), sock, p.stderr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ramfsArgs are extra flags for every 9ramfs that startRamfs runs;
// TestUnderPerm sets -perm.
var ramfsArgs []string

// startRamfs runs the 9ramfs daemon and returns its socket path.
func startRamfs(t *testing.T, args ...string) string {
	t.Helper()
	sock := filepath.Join(shortDir(t), "ram.sock")
	args = append(append([]string{"-unix", sock}, ramfsArgs...), args...)
	start(t, sock, exec.Command(bin.ramfs, args...))
	return sock
}

// run9sh runs a kyu script with 9sh in dir (which 9sh binds at /local)
// and returns its combined output, failing the test if 9sh fails.
func run9sh(t *testing.T, home, dir, script string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "script.ky")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin.sh, file)
	cmd.Dir = dir
	cmd.Env = env(home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("9sh script failed: %v\nscript:\n%s\noutput:\n%s", err, script, out)
	}
	return string(out)
}
