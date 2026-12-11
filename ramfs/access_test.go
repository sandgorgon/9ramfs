package ramfs

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	p9 "github.com/sandgorgon/9p"
)

type accessKey struct{}

// accessFS is a filesystem whose Access comes from the context, with a
// directory d holding a file f, both made with full access.
func accessFS(t *testing.T) *FS {
	t.Helper()
	fs := New(Options{Access: func(ctx context.Context) Access {
		a, _ := ctx.Value(accessKey{}).(Access)
		return a
	}})
	root := attach(t, fs, "owner")
	create(t, root, "d", p9.DMDIR|0o777, p9.OREAD).Close()
	f := create(t, walk(t, root, "d"), "f", 0o666, p9.OWRITE)
	if err := write(t, f, 0, "data"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return fs
}

// attachAs attaches with access a.
func attachAs(t *testing.T, fs *FS, a Access) *file {
	t.Helper()
	f, err := fs.Attach(context.WithValue(ctx, accessKey{}, a), "peer", "")
	if err != nil {
		t.Fatal(err)
	}
	return f.(*file)
}

func wantAccess(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrAccess) || !errors.Is(err, syscall.EACCES) {
		t.Errorf("%s: %v, want %v (EACCES)", what, err, ErrAccess)
	}
}

func wantOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v", what, err)
	}
}

func rename(name string) p9.Stat {
	st := nulldirStat()
	st.Name = name
	return st
}

func TestReadAccess(t *testing.T) {
	fs := accessFS(t)
	r := attachAs(t, fs, ReadAccess)

	f := walk(t, r, "d", "f")
	wantOK(t, "read access opening for reading", f.Open(ctx, p9.OREAD))
	buf := make([]byte, 8)
	if n, err := f.Read(ctx, 0, buf); err != nil || string(buf[:n]) != "data" {
		t.Errorf("read access reading: %q, %v", buf[:n], err)
	}
	wantOK(t, "read access listing a directory", walk(t, r, "d").Open(ctx, p9.OREAD))
	wantOK(t, "read access stat", func() error { _, err := walk(t, r, "d", "f").Stat(ctx); return err }())

	for _, mode := range []p9.Mode{p9.OWRITE, p9.ORDWR, p9.OREAD | p9.OTRUNC, p9.OREAD | p9.ORCLOSE} {
		wantAccess(t, fmt.Sprintf("read access opening in mode %#x", mode), walk(t, r, "d", "f").Open(ctx, mode))
	}
	// A reopen of an open fid is checked too.
	wantAccess(t, "read access reopening for writing", f.Open(ctx, p9.OWRITE))
	_, err := walk(t, r, "d").Create(ctx, "new", 0o666, p9.OREAD)
	wantAccess(t, "read access creating", err)
	_, err = walk(t, r, "d").Symlink(ctx, "link", "f")
	wantAccess(t, "read access making a symlink", err)
	wantAccess(t, "read access removing", walk(t, r, "d", "f").Remove(ctx))
	wantAccess(t, "read access renaming", walk(t, r, "d", "f").WStat(ctx, rename("g")))
	wantAccess(t, "read access syncing", walk(t, r, "d", "f").WStat(ctx, nulldirStat()))

	if st := stat(t, walk(t, attach(t, fs, "owner"), "d", "f")); st.Length != 4 || st.Name != "f" {
		t.Errorf("after refused changes the file is %s, %d bytes; want f, 4 bytes", st.Name, st.Length)
	}
}

func TestProposeAccess(t *testing.T) {
	fs := accessFS(t)
	p := attachAs(t, fs, ProposeAccess)

	wantOK(t, "propose access opening for writing", walk(t, p, "d", "f").Open(ctx, p9.ORDWR|p9.OTRUNC))
	g := create(t, walk(t, p, "d"), "g", 0o666, p9.OWRITE)
	wantOK(t, "propose access writing a new file", write(t, g, 0, "x"))
	_, err := walk(t, p, "d").Symlink(ctx, "link", "g")
	wantOK(t, "propose access making a symlink", err)
	// Files made by a propose attach keep its access.
	wantAccess(t, "propose access removing its own new file", walk(t, p, "d", "g").Remove(ctx))

	wantAccess(t, "propose access opening with ORCLOSE", walk(t, p, "d", "f").Open(ctx, p9.OREAD|p9.ORCLOSE))
	_, err = walk(t, p, "d").Create(ctx, "tmp", 0o666, p9.OWRITE|p9.ORCLOSE)
	wantAccess(t, "propose access creating with ORCLOSE", err)
	wantAccess(t, "propose access removing", walk(t, p, "d", "f").Remove(ctx))
	wantAccess(t, "propose access renaming", walk(t, p, "d", "f").WStat(ctx, rename("h")))
}

func TestFullAccessIsTheDefault(t *testing.T) {
	fs := accessFS(t)
	for _, root := range []*file{attachAs(t, fs, FullAccess), attach(t, New(Options{}), "anyone")} {
		create(t, root, "tmp", 0o666, p9.OWRITE|p9.ORCLOSE).Close()
		f := create(t, root, "f2", 0o666, p9.OWRITE)
		f.Close()
		wantOK(t, "full access renaming", walk(t, root, "f2").WStat(ctx, rename("f3")))
		wantOK(t, "full access removing", walk(t, root, "f3").Remove(ctx))
	}
}

// Access carries through walk, clone and create, so a clone of a
// read-only fid is still read-only.
func TestAccessCarriesThroughClone(t *testing.T) {
	fs := accessFS(t)
	c, err := walk(t, attachAs(t, fs, ReadAccess), "d").Clone(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.Walk(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	wantAccess(t, "a clone of a read-only fid opening for writing", f.Open(ctx, p9.OWRITE))
}
