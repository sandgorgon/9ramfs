package ramfs

import (
	"errors"
	"syscall"
	"testing"

	p9 "github.com/sandgorgon/9p"
)

// permFS is a filesystem with CheckPerm on and a root that alice owns,
// mode 0755.
func permFS(t *testing.T) (fs *FS, alice, bob *file) {
	t.Helper()
	fs = New(Options{Owner: "alice", CheckPerm: true})
	return fs, attach(t, fs, "alice"), attach(t, fs, "bob")
}

// mk creates name in dir as dir's user and then sets its mode to
// exactly perm, past the limits the directory's mode puts on a create.
func mk(t *testing.T, dir *file, name string, perm p9.Mode) {
	t.Helper()
	f := create(t, dir, name, perm, p9.OREAD)
	f.Close()
	st := nulldirStat()
	st.Mode = perm
	if err := f.WStat(ctx, st); err != nil {
		t.Fatalf("chmod %s: %v", name, err)
	}
}

func wantPerm(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrPerm) || !errors.Is(err, syscall.EACCES) {
		t.Errorf("%s: %v, want permission denied (EACCES)", what, err)
	}
}

func wantNotOwner(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrNotOwner) || !errors.Is(err, syscall.EPERM) {
		t.Errorf("%s: %v, want not the owner (EPERM)", what, err)
	}
}

func TestPermOffByDefault(t *testing.T) {
	fs := New(Options{Owner: "alice"})
	bob := attach(t, fs, "bob")
	f := create(t, bob, "f", 0o400, p9.OWRITE)
	f.Close()
	if err := walk(t, bob, "f").Open(ctx, p9.ORDWR); err != nil {
		t.Errorf("open a 0400 file for writing with CheckPerm off: %v", err)
	}
}

func TestPermCreateNeedsWriteInDirectory(t *testing.T) {
	_, alice, bob := permFS(t)
	_, err := walk(t, bob).Create(ctx, "f", 0o644, p9.OWRITE)
	wantPerm(t, "bob creating in alice's 0755 root", err)
	_, err = walk(t, bob).Symlink(ctx, "l", "x")
	wantPerm(t, "bob making a symlink in alice's root", err)

	mk(t, alice, "pub", p9.DMDIR|0o777)
	pub := walk(t, bob, "pub")
	f := create(t, pub, "f", 0o644, p9.OWRITE)
	f.Close()
	if st := stat(t, f); st.Uid != "bob" || st.Gid != "alice" {
		t.Errorf("bob's file in pub: uid %s gid %s, want bob and alice", st.Uid, st.Gid)
	}
}

// A file created read-only is still open for writing through the fid
// that created it (9vcs's Put does this). Any other open, a reopen of
// that fid included, is checked.
func TestPermCreatedFileIsOpenInItsMode(t *testing.T) {
	_, alice, _ := permFS(t)
	f := create(t, alice, "ro", 0o444, p9.OWRITE)
	if err := write(t, f, 0, "data"); err != nil {
		t.Errorf("writing a 0444 file through its create fid: %v", err)
	}
	wantPerm(t, "reopening the create fid of a 0444 file for writing", f.Open(ctx, p9.OWRITE|p9.OTRUNC))
	f.Close()
	wantPerm(t, "the owner opening a 0444 file for writing", walk(t, alice, "ro").Open(ctx, p9.OWRITE))
	wantPerm(t, "the owner truncating a 0444 file", walk(t, alice, "ro").Open(ctx, p9.OREAD|p9.OTRUNC))
	if err := walk(t, alice, "ro").Open(ctx, p9.OREAD); err != nil {
		t.Errorf("reading a 0444 file: %v", err)
	}

	// A plain reopen is checked.
	g := walk(t, alice, "ro")
	if err := g.Open(ctx, p9.OREAD); err != nil {
		t.Fatal(err)
	}
	wantPerm(t, "reopening a walked fid for writing", g.Open(ctx, p9.OWRITE))
}

func TestPermOpenUsesOwnerGroupAndOtherBits(t *testing.T) {
	_, alice, bob := permFS(t)
	for name, perm := range map[string]p9.Mode{"private": 0o640, "public": 0o604, "exec": 0o711} {
		create(t, alice, name, perm, p9.OREAD).Close()
	}
	wantPerm(t, "bob reading a 0640 file", walk(t, bob, "private").Open(ctx, p9.OREAD))
	if err := walk(t, bob, "public").Open(ctx, p9.OREAD); err != nil {
		t.Errorf("bob reading a 0604 file: %v", err)
	}
	wantPerm(t, "bob writing a 0604 file", walk(t, bob, "public").Open(ctx, p9.OWRITE))
	if err := walk(t, bob, "exec").Open(ctx, p9.OEXEC); err != nil {
		t.Errorf("bob executing a 0711 file: %v", err)
	}
	wantPerm(t, "bob reading a 0711 file", walk(t, bob, "exec").Open(ctx, p9.OREAD))

	// Group bits apply to the group with the user's own name.
	st := nulldirStat()
	st.Gid = "bob"
	if err := walk(t, alice, "private").WStat(ctx, st); err != nil {
		t.Fatal(err)
	}
	if err := walk(t, bob, "private").Open(ctx, p9.OREAD); err != nil {
		t.Errorf("bob reading a 0640 file of group bob: %v", err)
	}
	wantPerm(t, "bob writing a 0640 file of group bob", walk(t, bob, "private").Open(ctx, p9.ORDWR))
}

func TestPermWalkNeedsSearch(t *testing.T) {
	_, alice, bob := permFS(t)
	priv := create(t, alice, "priv", p9.DMDIR|0o700, p9.OREAD)
	priv.Close()
	create(t, walk(t, alice, "priv"), "f", 0o644, p9.OWRITE).Close()
	_, err := walk(t, bob, "priv").Walk(ctx, "f")
	wantPerm(t, "bob walking into a 0700 directory", err)
	wantPerm(t, "bob listing a 0700 directory", walk(t, bob, "priv").Open(ctx, p9.OREAD))
	if _, err := walk(t, alice, "priv").Walk(ctx, "f"); err != nil {
		t.Errorf("alice walking into her 0700 directory: %v", err)
	}
}

func TestPermRemoveAndORCLOSENeedWriteInDirectory(t *testing.T) {
	_, alice, bob := permFS(t)
	mk(t, alice, "f", 0o666)
	wantPerm(t, "bob removing from alice's 0755 root", walk(t, bob, "f").Remove(ctx))
	wantPerm(t, "bob opening with ORCLOSE in alice's root", walk(t, bob, "f").Open(ctx, p9.OREAD|p9.ORCLOSE))
	if err := walk(t, bob, "f").Open(ctx, p9.ORDWR); err != nil {
		t.Errorf("bob opening a 0666 file: %v", err)
	}

	mk(t, alice, "pub", p9.DMDIR|0o777)
	mk(t, walk(t, alice, "pub"), "g", 0o600)
	if err := walk(t, bob, "pub", "g").Remove(ctx); err != nil {
		t.Errorf("bob removing alice's 0600 file from a 0777 directory: %v", err)
	}
}

func TestPermWStat(t *testing.T) {
	_, alice, bob := permFS(t)
	mk(t, alice, "pub", p9.DMDIR|0o777)
	mk(t, walk(t, alice, "pub"), "f", 0o666)
	mk(t, alice, "root-file", 0o666)

	set := func(edit func(*p9.Stat)) p9.Stat {
		st := nulldirStat()
		edit(&st)
		return st
	}
	f := func() *file { return walk(t, bob, "pub", "f") }

	wantPerm(t, "bob renaming in alice's 0755 root",
		walk(t, bob, "root-file").WStat(ctx, set(func(s *p9.Stat) { s.Name = "x" })))
	if err := f().WStat(ctx, set(func(s *p9.Stat) { s.Name = "g" })); err != nil {
		t.Errorf("bob renaming in a 0777 directory: %v", err)
	}
	f = func() *file { return walk(t, bob, "pub", "g") }
	if err := f().WStat(ctx, set(func(s *p9.Stat) { s.Length = 3 })); err != nil {
		t.Errorf("bob setting the length of a 0666 file: %v", err)
	}
	wantNotOwner(t, "bob changing the mode", f().WStat(ctx, set(func(s *p9.Stat) { s.Mode = 0o600 })))
	wantNotOwner(t, "bob setting mtime", f().WStat(ctx, set(func(s *p9.Stat) { s.Mtime = 1 })))
	wantNotOwner(t, "bob setting atime", f().WStat(ctx, set(func(s *p9.Stat) { s.Atime = 1 })))
	wantNotOwner(t, "bob changing the group", f().WStat(ctx, set(func(s *p9.Stat) { s.Gid = "bob" })))
	// A rename and a mode change together are refused as a whole.
	wantNotOwner(t, "bob renaming and changing the mode",
		f().WStat(ctx, set(func(s *p9.Stat) { s.Name = "h"; s.Mode = 0o600 })))
	if exists := stat(t, walk(t, alice, "pub", "g")); exists.Name != "g" {
		t.Errorf("the refused wstat renamed the file to %s", exists.Name)
	}

	// Writing back unchanged values, or nothing at all, is allowed.
	if err := f().WStat(ctx, nulldirStat()); err != nil {
		t.Errorf("bob's sync wstat: %v", err)
	}
	if err := f().WStat(ctx, stat(t, f())); err != nil {
		t.Errorf("bob writing back the stat he read: %v", err)
	}

	// The owner can change everything, even without write permission.
	ro := create(t, alice, "ro", 0o444, p9.OREAD)
	ro.Close()
	if err := walk(t, alice, "ro").WStat(ctx, set(func(s *p9.Stat) { s.Mode = 0o644; s.Mtime = 5; s.Gid = "bob" })); err != nil {
		t.Errorf("alice changing her own file: %v", err)
	}
	wantPerm(t, "alice setting the length of a 0444 file",
		create(t, alice, "ro2", 0o444, p9.OREAD).WStat(ctx, set(func(s *p9.Stat) { s.Length = 1 })))
}
