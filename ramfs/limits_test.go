package ramfs

import (
	"errors"
	"syscall"
	"testing"
	"testing/fstest"

	p9 "github.com/sandgorgon/9p"
)

func checkUsage(t *testing.T, fs *FS, bytes int64, files int) {
	t.Helper()
	if b, f := fs.Usage(); b != bytes || f != files {
		t.Errorf("Usage = %d bytes, %d files; want %d, %d", b, f, bytes, files)
	}
}

func write(t *testing.T, f *file, off int64, s string) error {
	t.Helper()
	_, err := f.Write(ctx, off, []byte(s))
	return err
}

func isNoSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) }

func TestMaxBytes(t *testing.T) {
	fs := New(Options{MaxBytes: 10})
	root := attach(t, fs, "u")
	a := create(t, root, "a", 0o644, p9.ORDWR)
	if err := write(t, a, 0, "123456"); err != nil {
		t.Fatal(err)
	}
	if err := write(t, a, 6, "78901"); !errors.Is(err, ErrNoSpace) || !isNoSpace(err) {
		t.Fatalf("write past the limit: %v, want ErrNoSpace (ENOSPC)", err)
	}
	if got := stat(t, a).Length; got != 6 {
		t.Errorf("length after a refused write = %d, want 6", got)
	}
	// Overwriting in place, and a gap that ends at the limit, fit.
	if err := write(t, a, 0, "abcdef"); err != nil {
		t.Errorf("overwrite in place: %v", err)
	}
	b := create(t, root, "b", 0o644, p9.ORDWR)
	if err := write(t, b, 3, "x"); err != nil {
		t.Errorf("write to exactly the limit: %v", err)
	}
	checkUsage(t, fs, 10, 2)
	if err := write(t, b, 4, "y"); !isNoSpace(err) {
		t.Errorf("one byte past the limit: %v, want ENOSPC", err)
	}
	// Truncating gives space back.
	if err := walk(t, root, "a").Open(ctx, p9.OWRITE|p9.OTRUNC); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 4, 2)
	if err := write(t, b, 4, "yyyyyy"); err != nil {
		t.Errorf("write after a truncate freed space: %v", err)
	}
}

func TestMaxBytesWStatLength(t *testing.T) {
	fs := New(Options{MaxBytes: 10})
	root := attach(t, fs, "u")
	a := create(t, root, "a", 0o644, p9.ORDWR)
	st := nulldirStat()
	st.Length, st.Name = 11, "renamed"
	if err := a.WStat(ctx, st); !isNoSpace(err) {
		t.Fatalf("wstat length past the limit: %v, want ENOSPC", err)
	}
	if got := stat(t, a); got.Name != "a" || got.Length != 0 {
		t.Errorf("refused wstat changed the file: %s, %d bytes", got.Name, got.Length)
	}
	st.Length = 10
	if err := a.WStat(ctx, st); err != nil {
		t.Fatalf("wstat length to the limit: %v", err)
	}
	checkUsage(t, fs, 10, 1)
	st = nulldirStat()
	st.Length = 2
	if err := a.WStat(ctx, st); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 2, 1)
}

// A file removed while open keeps its bytes and its place under the
// limits until the last fid that has it open is closed.
func TestRemovedOpenFileCountsUntilClosed(t *testing.T) {
	fs := New(Options{MaxBytes: 10, MaxFiles: 1})
	root := attach(t, fs, "u")
	a := create(t, root, "a", 0o644, p9.ORDWR)
	if err := write(t, a, 0, "12345678"); err != nil {
		t.Fatal(err)
	}
	reader := walk(t, root, "a")
	if err := reader.Open(ctx, p9.OREAD); err != nil {
		t.Fatal(err)
	}
	if err := walk(t, root, "a").Remove(ctx); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 8, 1)
	if _, err := walk(t, root).Create(ctx, "b", 0o644, p9.OWRITE); !errors.Is(err, ErrTooMany) {
		t.Errorf("create while the removed file is open: %v, want ErrTooMany", err)
	}
	if err := write(t, a, 8, "xyz"); !isNoSpace(err) {
		t.Errorf("growing the removed file past the limit: %v, want ENOSPC", err)
	}
	a.Close()
	checkUsage(t, fs, 8, 1)
	reader.Close()
	checkUsage(t, fs, 0, 0)
	if b := create(t, root, "b", 0o644, p9.OWRITE); write(t, b, 0, "0123456789") != nil {
		t.Error("the space of the removed file was not given back")
	}
}

func TestReleaseOnRemoveRenameAndORCLOSE(t *testing.T) {
	fs := New(Options{})
	root := attach(t, fs, "u")
	for _, name := range []string{"a", "b", "c"} {
		f := create(t, root, name, 0o644, p9.OWRITE)
		if err := write(t, f, 0, "1234"); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	checkUsage(t, fs, 12, 3)

	if err := walk(t, root, "a").Remove(ctx); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 8, 2)

	st := nulldirStat()
	st.Name = "c"
	if err := walk(t, root, "b").WStat(ctx, st); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 4, 1)

	tmp := create(t, root, "tmp", 0o644, p9.OWRITE|p9.ORCLOSE)
	if err := write(t, tmp, 0, "12"); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 6, 2)
	tmp.Close()
	checkUsage(t, fs, 4, 1)

	d := create(t, root, "d", p9.DMDIR|0o755, p9.OREAD)
	d.Close()
	checkUsage(t, fs, 4, 2)
	if err := walk(t, root, "d").Remove(ctx); err != nil {
		t.Fatal(err)
	}
	checkUsage(t, fs, 4, 1)
}

func TestMaxFiles(t *testing.T) {
	fs := New(Options{MaxFiles: 2})
	root := attach(t, fs, "u")
	create(t, root, "d", p9.DMDIR|0o755, p9.OREAD).Close()
	if _, err := walk(t, root).Symlink(ctx, "l", "d"); err != nil {
		t.Fatal(err)
	}
	if _, err := walk(t, root).Create(ctx, "f", 0o644, p9.OWRITE); !errors.Is(err, ErrTooMany) || !isNoSpace(err) {
		t.Errorf("create past the limit: %v, want ErrTooMany (ENOSPC)", err)
	}
	if _, err := walk(t, root).Symlink(ctx, "l2", "d"); !errors.Is(err, ErrTooMany) {
		t.Errorf("symlink past the limit: %v, want ErrTooMany", err)
	}
	if err := walk(t, root, "l").Remove(ctx); err != nil {
		t.Fatal(err)
	}
	create(t, root, "f", 0o644, p9.OWRITE).Close()
	checkUsage(t, fs, 0, 2)
}

func TestSeedLimits(t *testing.T) {
	src := fstest.MapFS{
		"a": {Data: []byte("12345")},
		"b": {Data: []byte("12345")},
	}
	if _, err := New(Options{MaxBytes: 9}).Seed(src); !errors.Is(err, ErrNoSpace) {
		t.Errorf("seeding 10 bytes under a 9-byte limit: %v, want ErrNoSpace", err)
	}
	if _, err := New(Options{MaxFiles: 1}).Seed(src); !errors.Is(err, ErrTooMany) {
		t.Errorf("seeding 2 files under a 1-file limit: %v, want ErrTooMany", err)
	}
	fs := New(Options{MaxBytes: 10, MaxFiles: 2})
	if _, err := fs.Seed(src); err != nil {
		t.Fatalf("seeding exactly to the limits: %v", err)
	}
	checkUsage(t, fs, 10, 2)
}
