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
	where  listening // set once it is listening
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
		d.done <- run(ctx, append([]string{"-unix", path}, args...), io.Discard, d.stderr, d.stats, func(l listening) { d.where = l; close(ready) })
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

func TestByteSize(t *testing.T) {
	for in, want := range map[string]int64{
		"0": 0, "10": 10, "1k": 1 << 10, "512M": 512 << 20, "2G": 2 << 30, "1T": 1 << 40,
	} {
		var b byteSize
		if err := b.Set(in); err != nil || int64(b) != want {
			t.Errorf("Set(%q) = %d, %v; want %d", in, b, err, want)
		}
	}
	for _, in := range []string{"", "G", "-1", "1.5G", "1P", "9999999999T"} {
		var b byteSize
		if err := b.Set(in); err == nil {
			t.Errorf("Set(%q) = %d, want an error", in, b)
		}
	}
	for b, want := range map[byteSize]string{0: "0", 1000: "1000", 1 << 30: "1G", 1536 << 20: "1536M"} {
		if got := b.String(); got != want {
			t.Errorf("byteSize(%d).String() = %q, want %q", int64(b), got, want)
		}
	}
}

// TestLimits checks that the limit flags reach the filesystem: over
// the wire, a write past -max-bytes and a create past -max-files fail
// with the errors a client can show.
func TestLimits(t *testing.T) {
	d := startDaemon(t, "-max-bytes", "10", "-max-files", "2")
	if log := d.stderr.String(); !strings.Contains(log, "at most 10 bytes of data, at most 2 files") {
		t.Errorf("startup log lacks the limits:\n%s", log)
	}
	c, _ := d.dial(t)
	f, err := c.Create("/a", 0o644, p9.OWRITE)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("0123456789x")); err == nil || !strings.Contains(err.Error(), "file system full") {
		t.Errorf("writing 11 bytes under -max-bytes 10: %v, want file system full", err)
	}
	f.Close()
	if f, err := c.Create("/b", 0o644, p9.OWRITE); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	if _, err := c.Create("/c", 0o644, p9.OWRITE); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("a third file under -max-files 2: %v, want too many files", err)
	}

	d2 := startDaemon(t, "-max-bytes", "0", "-max-files", "0")
	if log := d2.stderr.String(); !strings.Contains(log, "no limit on data, no limit on files") {
		t.Errorf("startup log with no limits:\n%s", log)
	}
}

func TestLimitErrors(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	seed := t.TempDir()
	os.WriteFile(filepath.Join(seed, "big"), make([]byte, 100), 0o600)
	for _, args := range [][]string{
		{"-max-bytes", "lots"},
		{"-max-files", "-1"},
		{"-max-bytes", "99", "-seed", seed},
	} {
		err := run(context.Background(), append([]string{"-unix", path}, args...), io.Discard, io.Discard, nil, nil)
		if err == nil {
			t.Errorf("%q: started, want an error", args)
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Error("a failed start left a socket behind")
	}
}

// TestPerm checks that -perm reaches the filesystem: over the wire, a
// read-only file cannot be opened for writing, even by its owner.
func TestPerm(t *testing.T) {
	for _, perm := range []bool{false, true} {
		args := []string{}
		if perm {
			args = append(args, "-perm")
		}
		d := startDaemon(t, args...)
		if got := strings.Contains(d.stderr.String(), "permissions enforced"); got != perm {
			t.Errorf("-perm=%v: startup log says permissions enforced: %v\n%s", perm, got, d.stderr.String())
		}
		c, _ := d.dial(t)
		f, err := c.Create("/ro", 0o444, p9.OWRITE)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("x")); err != nil {
			t.Errorf("-perm=%v: writing a new 0444 file through its create fid: %v", perm, err)
		}
		f.Close()
		_, err = c.Open("/ro", p9.OWRITE)
		if perm && (err == nil || !strings.Contains(err.Error(), "permission denied")) {
			t.Errorf("-perm: opening a 0444 file for writing: %v, want permission denied", err)
		}
		if !perm && err != nil {
			t.Errorf("no -perm: opening a 0444 file for writing: %v", err)
		}
	}
}
