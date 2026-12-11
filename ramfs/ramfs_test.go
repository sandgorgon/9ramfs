package ramfs

import (
	"context"
	"errors"
	"io"
	iofs "io/fs"
	"sync"
	"syscall"
	"testing"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/server"
)

// clock is a settable time source for Options.Now.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) set(sec int64) {
	c.mu.Lock()
	c.now = time.Unix(sec, 0)
	c.mu.Unlock()
}

var ctx = context.Background()

func attach(t *testing.T, fs *FS, user string) *file {
	t.Helper()
	f, err := fs.Attach(ctx, user, "")
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	return f.(*file)
}

func walk(t *testing.T, f *file, names ...string) *file {
	t.Helper()
	if len(names) == 0 {
		c, err := f.Clone(ctx)
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		return c.(*file)
	}
	cur := server.File(f)
	for _, name := range names {
		next, err := cur.Walk(ctx, name)
		if err != nil {
			t.Fatalf("walk %s: %v", name, err)
		}
		cur = next
	}
	return cur.(*file)
}

func create(t *testing.T, dir *file, name string, perm, mode p9.Mode) *file {
	t.Helper()
	f, err := walk(t, dir).Create(ctx, name, perm, mode)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return f.(*file)
}

func stat(t *testing.T, f *file) p9.Stat {
	t.Helper()
	st, err := f.Stat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestTimesFollowTheClock(t *testing.T) {
	clk := &clock{}
	clk.set(100)
	fs := New(Options{Now: clk.Now})
	root := attach(t, fs, "alice")

	clk.set(200)
	f := create(t, root, "a", 0o644, p9.ORDWR)
	if st := stat(t, f); st.Mtime != 200 || st.Atime != 200 {
		t.Errorf("new file mtime %d atime %d, want 200 200", st.Mtime, st.Atime)
	}
	if st := stat(t, root); st.Mtime != 200 {
		t.Errorf("root mtime %d after a create at 200, want 200", st.Mtime)
	}

	clk.set(300)
	if _, err := f.Write(ctx, 0, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if st := stat(t, f); st.Mtime != 300 {
		t.Errorf("mtime %d after a write at 300, want 300", st.Mtime)
	}

	clk.set(400)
	if _, err := f.Read(ctx, 0, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if st := stat(t, f); st.Atime != 400 || st.Mtime != 300 {
		t.Errorf("after a read at 400: atime %d mtime %d, want 400 300", st.Atime, st.Mtime)
	}

	// An explicit mtime in the same wstat as a truncate wins.
	st := nulldirStat()
	st.Length = 0
	st.Mtime = 42
	if err := walk(t, root, "a").WStat(ctx, st); err != nil {
		t.Fatal(err)
	}
	if st := stat(t, f); st.Mtime != 42 {
		t.Errorf("mtime %d after wstat length+mtime, want 42", st.Mtime)
	}
}

func nulldirStat() p9.Stat {
	return p9.Stat{
		Type: keepType, Dev: keepDev,
		Qid:  p9.Qid{Type: p9.QidType(^uint8(0)), Version: ^uint32(0), Path: ^uint64(0)},
		Mode: keepMode, Atime: keepTime, Mtime: keepTime, Length: keepLength,
	}
}

func TestIdentity(t *testing.T) {
	fs := New(Options{
		Owner: "root-owner",
		Identity: func(ctx context.Context, uname, aname string) (string, error) {
			if uname == "intruder" {
				return "", errors.New("no")
			}
			return "uid-1000", nil
		},
	})
	if _, err := fs.Attach(ctx, "intruder", ""); err == nil {
		t.Error("attach refused by Identity succeeded")
	}
	root := attach(t, fs, "9sh")
	if st := stat(t, root); st.Uid != "root-owner" || st.Gid != "root-owner" {
		t.Errorf("root owned by %s/%s, want root-owner", st.Uid, st.Gid)
	}
	f := create(t, root, "a", 0o644, p9.OWRITE)
	if st := stat(t, f); st.Uid != "uid-1000" || st.Muid != "uid-1000" {
		t.Errorf("file uid %q muid %q, want uid-1000 from Identity", st.Uid, st.Muid)
	}
}

func TestDefaultUser(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "")
	if st := stat(t, root); st.Uid != "none" {
		t.Errorf("root uid %q, want none", st.Uid)
	}
	f := create(t, root, "a", 0o644, p9.OWRITE)
	if st := stat(t, f); st.Uid != "none" {
		t.Errorf("file made by an empty uname has uid %q, want none", st.Uid)
	}
}

func TestErrorsCarryErrno(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	_, err := root.Walk(ctx, "missing")
	if !errors.Is(err, iofs.ErrNotExist) || !errors.Is(err, syscall.ENOENT) {
		t.Errorf("walk to a missing name: %v, want ENOENT / fs.ErrNotExist", err)
	}
	create(t, root, "a", 0o644, p9.OWRITE)
	_, err = walk(t, root).Create(ctx, "a", 0o644, p9.OWRITE)
	if !errors.Is(err, iofs.ErrExist) || !errors.Is(err, syscall.EEXIST) {
		t.Errorf("create over a file: %v, want EEXIST / fs.ErrExist", err)
	}
	if err.Error() != "file already exists" {
		t.Errorf("message %q, want the bare Plan 9 style message", err.Error())
	}
}

func TestUnopenedFid(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	create(t, root, "a", 0o644, p9.OWRITE)
	f := walk(t, root, "a")
	if _, err := f.Read(ctx, 0, make([]byte, 1)); !errors.Is(err, ErrNotOpen) {
		t.Errorf("read of an unopened fid: %v, want ErrNotOpen", err)
	}
	if _, err := f.Write(ctx, 0, []byte("x")); !errors.Is(err, ErrNotOpen) {
		t.Errorf("write of an unopened fid: %v, want ErrNotOpen", err)
	}
	if err := f.Close(); err != nil {
		t.Errorf("close of an unopened fid: %v", err)
	}
}

func TestCreatePermsInheritFromDirectory(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	create(t, root, "d", p9.DMDIR|0o750, p9.OREAD)
	d := walk(t, root, "d")
	f := create(t, d, "f", 0o666, p9.OWRITE)
	sub := create(t, d, "s", p9.DMDIR|0o777, p9.OREAD)
	if got := stat(t, f).Mode; got != 0o640 {
		t.Errorf("file mode %#o under a 0750 directory, want 0640", got)
	}
	if got := stat(t, sub).Mode; got != p9.DMDIR|0o750 {
		t.Errorf("directory mode %#o under a 0750 directory, want DMDIR|0750", got)
	}
}

func TestCreateRefusesSymlinkPerm(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	if _, err := root.Create(ctx, "l", p9.DMSYMLINK|0o777, p9.OREAD); err == nil {
		t.Error("Create with DMSYMLINK succeeded; symlinks must come through Symlink")
	}
}

func TestOffsetLimits(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	f := create(t, root, "a", 0o644, p9.ORDWR)
	if _, err := f.Write(ctx, maxFileSize, []byte("x")); !errors.Is(err, ErrTooBig) {
		t.Errorf("write ending past maxFileSize: %v, want ErrTooBig", err)
	}
	if _, err := f.Write(ctx, -1, []byte("x")); !errors.Is(err, ErrBadOffset) {
		t.Errorf("write at a negative offset: %v, want ErrBadOffset", err)
	}
	if _, err := f.Read(ctx, -1, make([]byte, 1)); !errors.Is(err, ErrBadOffset) {
		t.Errorf("read at a negative offset: %v, want ErrBadOffset", err)
	}
	if n, err := f.Read(ctx, 1<<40, make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf("read far past the end: %d, %v; want 0, EOF", n, err)
	}
}

func TestSetLenGivesMemoryBack(t *testing.T) {
	b := setLen(nil, 1<<20)
	b = setLen(b, 10)
	if cap(b) > 1<<10 {
		t.Errorf("cap %d after shrinking 1 MiB to 10 bytes, want it released", cap(b))
	}
	if setLen(b, 0) != nil {
		t.Error("setLen to 0 kept a buffer")
	}
}

func TestSymlinkOnUnopenedFidOnly(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	d := walk(t, root)
	if err := d.Open(ctx, p9.OREAD); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Symlink(ctx, "l", "t"); !errors.Is(err, ErrOpen) {
		t.Errorf("symlink through an open fid: %v, want ErrOpen", err)
	}
}

// TestConcurrentSmoke runs creates, writes, reads, renames, listings
// and removes from many goroutines at once; it is meant for -race. The
// full stress test with a model comes in phase 4.

// Directory reads give the filesystem's own errors: a bad offset is
// ErrDirSeek, a count too small for one entry is ErrDirBuffer, and a
// zero count reads nothing.
func TestDirReadErrors(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "u")
	for _, name := range []string{"a", "b"} {
		create(t, root, name, 0o644, p9.OREAD).Close()
	}
	d := walk(t, root)
	if err := d.Open(ctx, p9.OREAD); err != nil {
		t.Fatal(err)
	}
	if n, err := d.Read(ctx, 0, nil); n != 0 || err != nil {
		t.Errorf("zero-count read = %d, %v; want 0, nil", n, err)
	}
	if _, err := d.Read(ctx, 0, make([]byte, 10)); !errors.Is(err, ErrDirBuffer) {
		t.Errorf("10-byte read: %v, want ErrDirBuffer", err)
	}
	buf := make([]byte, 8192)
	n, err := d.Read(ctx, 0, buf)
	if err != nil {
		t.Fatal(err)
	}
	one := int64(len(stat(t, walk(t, root, "a")).Marshal()))
	for _, off := range []int64{1, one - 1, int64(n) + 1, 1 << 40} {
		if _, err := d.Read(ctx, off, buf); !errors.Is(err, ErrDirSeek) {
			t.Errorf("read at offset %d: %v, want ErrDirSeek", off, err)
		}
	}
	if m, err := d.Read(ctx, one, buf); err != nil || int64(m) != int64(n)-one {
		t.Errorf("read at the second entry = %d, %v; want %d bytes", m, err, int64(n)-one)
	}
	if _, err := d.Read(ctx, int64(n), buf); err != io.EOF {
		t.Errorf("read at the end: %v, want io.EOF", err)
	}
}
