package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
)

// syncBuffer is a bytes.Buffer safe for the daemon's logger and the
// test to use at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// daemon is a 9ramfs started in-process by startDaemon.
type daemon struct {
	path   string
	stderr *syncBuffer
	stats  chan os.Signal
	stop   context.CancelFunc
	done   chan error
}

// shortDir returns a fresh directory with a path short enough for a
// Unix socket (t.TempDir can be too long).
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "9ramfs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startDaemon(t *testing.T, args ...string) *daemon {
	t.Helper()
	return startDaemonAt(t, filepath.Join(shortDir(t), "s"), args...)
}

func startDaemonAt(t *testing.T, path string, args ...string) *daemon {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{
		path:   path,
		stderr: &syncBuffer{},
		stats:  make(chan os.Signal, 1),
		stop:   cancel,
		done:   make(chan error, 1),
	}
	ready := make(chan struct{})
	go func() {
		d.done <- run(ctx, append([]string{"-unix", path}, args...), io.Discard, d.stderr, d.stats, func(string) { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-d.done:
		cancel()
		t.Fatalf("daemon exited at startup: %v\n%s", err, d.stderr)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("daemon did not start")
	}
	t.Cleanup(func() { d.shutdown(t) })
	return d
}

func (d *daemon) shutdown(t *testing.T) {
	t.Helper()
	d.stop()
	select {
	case err := <-d.done:
		if err != nil {
			t.Errorf("daemon returned %v", err)
		}
		d.done <- err // let a second shutdown see it too
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func (d *daemon) dial(t *testing.T, opts ...client.Option) (*client.Client, *client.Fid) {
	t.Helper()
	c, err := client.Dial("unix", d.path, opts...)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	root, err := c.Attach("9sh", "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	return c, root
}

func me(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return strconv.Itoa(os.Getuid())
	}
	return u.Username
}

func statPath(t *testing.T, root *client.Fid, path string) p9.Stat {
	t.Helper()
	f, err := root.Walk(strings.FieldsFunc(path, func(r rune) bool { return r == '/' })...)
	if err != nil {
		t.Fatalf("walk %s: %v", path, err)
	}
	defer f.Clunk()
	st, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st
}

func TestOwnerComesFromPeerUID(t *testing.T) {
	d := startDaemon(t)
	c, root := d.dial(t)

	if st := statPath(t, root, ""); st.Uid != me(t) {
		t.Errorf("root owner %q, want %q", st.Uid, me(t))
	}
	f, err := c.Create("new", 0o644, p9.OWRITE)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The client attached as "9sh", but the socket says who it is.
	if st := statPath(t, root, "new"); st.Uid != me(t) || st.Muid != me(t) {
		t.Errorf("created file uid %q muid %q, want %q from the peer uid", st.Uid, st.Muid, me(t))
	}
}

func TestSeed(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o640))
	must(os.Mkdir(filepath.Join(src, "sub"), 0o750))
	must(os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("bee"), 0o600))
	must(os.Symlink("a.txt", filepath.Join(src, "link")))
	mtime := time.Unix(1_700_000_000, 0)
	must(os.Chtimes(filepath.Join(src, "a.txt"), mtime, mtime))

	d := startDaemon(t, "-seed", src)
	c, root := d.dial(t, client.WithUnixExtensions())

	st := statPath(t, root, "a.txt")
	if st.Mode != 0o640 || st.Length != 5 || st.Mtime != uint32(mtime.Unix()) || st.Uid != me(t) {
		t.Errorf("a.txt: mode %#o length %d mtime %d uid %q; want 0640 5 %d %q",
			st.Mode, st.Length, st.Mtime, st.Uid, mtime.Unix(), me(t))
	}
	if st := statPath(t, root, "sub"); st.Mode != p9.DMDIR|0o750 {
		t.Errorf("sub mode %#o, want DMDIR|0750", st.Mode)
	}
	if st := statPath(t, root, "link"); st.Mode&p9.DMSYMLINK == 0 || st.Extension != "a.txt" {
		t.Errorf("link mode %#o target %q, want a symlink to a.txt", st.Mode, st.Extension)
	}
	f, err := c.Open("sub/b.txt", p9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(data) != "bee" {
		t.Errorf("sub/b.txt = %q, %v; want bee", data, err)
	}
	if log := d.stderr.String(); !strings.Contains(log, "seeded 3 files, 1 directories, 8 bytes") {
		t.Errorf("startup log lacks the seed summary:\n%s", log)
	}
}

func TestSeedErrors(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, nil, 0o600)
	for _, seed := range []string{filepath.Join(t.TempDir(), "missing"), file} {
		err := run(context.Background(), []string{"-unix", path, "-seed", seed}, io.Discard, io.Discard, nil, nil)
		if err == nil {
			t.Errorf("-seed %s: started, want an error", seed)
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Error("a failed start left a socket behind")
	}
}

func TestStatsAndConnectionCount(t *testing.T) {
	d := startDaemon(t)
	c, _ := d.dial(t)
	f, err := c.Create("x", 0o644, p9.OWRITE)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("12345"))
	f.Close()

	d.stats <- os.Interrupt // any value: run only waits for a delivery
	want := "1 files, 1 directories, 5 bytes; 1 clients connected"
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(d.stderr.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("stats line %q never logged:\n%s", want, d.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}

	c.Close()
	want = "0 clients connected"
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(d.stderr.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("after the client left, %q never logged:\n%s", want, d.stderr)
		}
		d.stats <- os.Interrupt
		time.Sleep(20 * time.Millisecond)
	}
}

func TestShutdownRemovesSocket(t *testing.T) {
	d := startDaemon(t)
	d.shutdown(t)
	if _, err := os.Lstat(d.path); !os.IsNotExist(err) {
		t.Errorf("socket still present after shutdown (err %v)", err)
	}
	if !strings.Contains(d.stderr.String(), "stopped") {
		t.Errorf("no stop message:\n%s", d.stderr)
	}
}

func TestStartOverStaleSocket(t *testing.T) {
	// A daemon that crashed leaves its socket file behind.
	path := filepath.Join(shortDir(t), "s")
	ul, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ul.SetUnlinkOnClose(false)
	ul.Close()

	d := startDaemonAt(t, path)
	d.dial(t)
}

func TestRefusesLiveSocket(t *testing.T) {
	d := startDaemon(t)
	err := run(context.Background(), []string{"-unix", d.path}, io.Discard, io.Discard, nil, nil)
	if err == nil {
		t.Fatal("a second daemon on a live socket started, want an error")
	}
	d.dial(t) // the first one is unharmed
}

func TestDefaultSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/42")
	if got := defaultSocket(); got != "/run/user/42/9ramfs.sock" {
		t.Errorf("with XDG_RUNTIME_DIR: %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	want := filepath.Join(os.TempDir(), "9ramfs-"+strconv.Itoa(os.Getuid())+".sock")
	if got := defaultSocket(); got != want {
		t.Errorf("without XDG_RUNTIME_DIR: %q, want %q", got, want)
	}
}

func TestVersionAndBadArgs(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-version"}, &out, io.Discard, nil, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "9ramfs dev\n" {
		t.Errorf("-version printed %q", out.String())
	}
	if err := run(context.Background(), []string{"extra"}, io.Discard, io.Discard, nil, nil); err == nil {
		t.Error("a stray argument was accepted")
	}
	if err := run(context.Background(), []string{"-nope"}, io.Discard, io.Discard, nil, nil); err == nil {
		t.Error("an unknown flag was accepted")
	}
}
