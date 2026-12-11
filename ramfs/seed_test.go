package ramfs

import (
	"errors"
	iofs "io/fs"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	p9 "github.com/sandgorgon/9p"
)

// plainFS hides fstest.MapFS's ReadLink, to test a source without
// symlink support.
type plainFS struct{ m fstest.MapFS }

func (p plainFS) Open(name string) (iofs.File, error) { return p.m.Open(name) }

func seedSource() fstest.MapFS {
	mt := time.Unix(1_600_000_000, 0)
	return fstest.MapFS{
		"a":      {Data: []byte("abc"), Mode: 0o640, ModTime: mt},
		"d":      {Mode: iofs.ModeDir | 0o750, ModTime: mt},
		"d/b":    {Data: []byte("bb"), Mode: 0o600, ModTime: mt},
		"link":   {Data: []byte("a"), Mode: iofs.ModeSymlink | 0o777, ModTime: mt},
		"device": {Mode: iofs.ModeDevice | 0o600, ModTime: mt},
	}
}

func TestSeed(t *testing.T) {
	fs := New(Options{Owner: "owner"})
	skipped, err := fs.Seed(seedSource())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(skipped, []string{"device"}) {
		t.Errorf("skipped %v, want [device]", skipped)
	}
	root := attach(t, fs, "someone")
	a := stat(t, walk(t, root, "a"))
	if a.Mode != 0o640 || a.Length != 3 || a.Mtime != 1_600_000_000 || a.Uid != "owner" || a.Gid != "owner" {
		t.Errorf("a = %+v", a)
	}
	if d := stat(t, walk(t, root, "d")); d.Mode != p9.DMDIR|0o750 {
		t.Errorf("d mode %#o", d.Mode)
	}
	if b := stat(t, walk(t, root, "d", "b")); b.Length != 2 || b.Mode != 0o600 {
		t.Errorf("d/b = %+v", b)
	}
	if l := stat(t, walk(t, root, "link")); l.Mode&p9.DMSYMLINK == 0 || l.Extension != "a" {
		t.Errorf("link = %+v", l)
	}
	if s := fs.Stats(); s != (Stats{Files: 3, Dirs: 2, Bytes: 5}) {
		t.Errorf("Stats = %+v, want 3 files, 2 dirs, 5 bytes", s)
	}
}

func TestSeedWithoutReadLink(t *testing.T) {
	fs := New(Options{})
	skipped, err := fs.Seed(plainFS{seedSource()})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(skipped)
	if !slices.Equal(skipped, []string{"device", "link"}) {
		t.Errorf("skipped %v, want [device link]", skipped)
	}
}

func TestSeedNameClash(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	create(t, root, "a", 0o644, p9.OWRITE)
	if _, err := fs.Seed(seedSource()); !errors.Is(err, ErrExist) {
		t.Errorf("seed over an existing name: %v, want ErrExist", err)
	}
}

func TestStatsSkipsUnlinkedOpenFiles(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "alice")
	f := create(t, root, "a", 0o644, p9.ORDWR)
	f.Write(ctx, 0, []byte("1234"))
	if s := fs.Stats(); s.Bytes != 4 || s.Files != 1 {
		t.Errorf("before remove: %+v", s)
	}
	if err := walk(t, root, "a").Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if s := fs.Stats(); s.Bytes != 0 || s.Files != 0 {
		t.Errorf("after removing the open file: %+v, want it not counted", s)
	}
}
