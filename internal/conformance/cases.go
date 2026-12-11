package conformance

import (
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
)

func testAttachRoot(e *env) {
	c := e.dial("alice")
	st := c.stat("")
	if !st.Qid.IsDir() || st.Mode&p9.DMDIR == 0 {
		e.t.Errorf("root qid %v mode %#o, want a directory", st.Qid, st.Mode)
	}
	e.eq(len(c.list("")), 0, "root entries")
}

func testCreateWriteRead(e *env) {
	c := e.dial("alice")
	c.put("a", "hello")
	e.eq(c.get("a"), "hello", "contents")
	st := c.stat("a")
	e.eq(st.Name, "a", "name")
	e.eq(st.Length, uint64(5), "length")
	e.eq(st.Qid.IsDir(), false, "is dir")
	e.eq(c.list(""), []string{"a"}, "root entries")
}

func testCreateExisting(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	_, err := c.c.Create("a", 0o644, p9.OWRITE)
	e.fail(err, "create over an existing file")
	c.mkdir("d")
	_, err = c.c.Create("d", p9.DMDIR|0o755, p9.OREAD)
	e.fail(err, "create over an existing directory")
	e.eq(c.get("a"), "x", "contents after the refused create")
}

func testCreateBadNames(e *env) {
	c := e.dial("alice")
	for _, name := range []string{"", ".", "..", "a/b"} {
		dir := c.walk("")
		_, _, err := dir.Create(name, 0o644, p9.OWRITE)
		e.fail(err, "create %q", name)
		dir.Clunk()
	}
	e.eq(len(c.list("")), 0, "root entries")
}

func testCreateIsOpen(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.ORDWR)
	defer f.Close()
	if _, err := f.Write([]byte("rw")); err != nil {
		e.t.Fatalf("write through the creating fid: %v", err)
	}
	e.eq(readAll(e.t, f), "rw", "read back through the creating fid")

	_, err := c.c.Create("d", p9.DMDIR|0o755, p9.OWRITE)
	e.fail(err, "create a directory open for writing")
}

func testMkdir(e *env) {
	c := e.dial("alice")
	c.mkdir("d")
	c.put("d/x", "1")
	e.eq(c.stat("d").Qid.IsDir(), true, "d is a directory")
	e.eq(c.list("d"), []string{"x"}, "d entries")
	e.eq(c.get("d/x"), "1", "d/x contents")
}

func testWalkMissingAndDotDot(e *env) {
	c := e.dial("alice")
	_, err := c.root.Walk("nope")
	e.fail(err, "walk to a missing name")
	rootPath := c.stat("").Qid.Path

	c.mkdir("d")
	up := c.walk("d/..")
	st, err := up.Stat()
	e.ok(err, "stat d/..")
	up.Clunk()
	e.eq(st.Qid.Path, rootPath, "d/.. qid path")

	top := c.walk("..")
	st, err = top.Stat()
	e.ok(err, "stat /..")
	top.Clunk()
	e.eq(st.Qid.Path, rootPath, "/.. qid path")

	c.put("f", "")
	_, err = c.root.Walk("f", "x")
	e.fail(err, "walk through a file")
}

func testFidState(e *env) {
	c := e.dial("alice")
	c.put("a", "x")

	dir := c.walk("")
	_, _, err := dir.Open(p9.OREAD)
	e.ok(err, "open the root")
	_, _, err = dir.Create("b", 0o644, p9.OWRITE)
	e.fail(err, "create through an open fid")
	dir.Clunk()

	ro := c.open("a", p9.OREAD)
	_, err = ro.Write([]byte("y"))
	e.fail(err, "write through a read-only fid")
	ro.Close()

	wo := c.open("a", p9.OWRITE)
	_, err = wo.ReadAt(make([]byte, 1), 0)
	if err == nil || err == io.EOF {
		e.t.Errorf("read through a write-only fid: %v, want an error", err)
	}
	wo.Close()

	_, err = c.c.Open("", p9.OWRITE)
	e.fail(err, "open a directory for writing")
	_, err = c.c.Open("", p9.OREAD|p9.OTRUNC)
	e.fail(err, "open a directory with OTRUNC")
}

// testReopen checks a second open of an open fid, which 9P2000 forbids
// but 9sh's cp does: it opens the file Create just returned with
// OWRITE|OTRUNC. The reopen replaces the mode, keeps ORCLOSE, is not
// blocked by the fid's own exclusive open, and leaks no open.
func testReopen(e *env) {
	c := e.dial("alice")
	c.put("a", "old contents")

	fid := c.walk("a")
	_, _, err := fid.Open(p9.OREAD)
	e.ok(err, "first open")
	_, _, err = fid.Open(p9.OWRITE | p9.OTRUNC)
	e.ok(err, "reopen for writing with OTRUNC")
	fid.Clunk()
	e.eq(c.get("a"), "", "contents after the reopen with OTRUNC")

	dir := c.walk("")
	_, _, err = dir.Create("excl", p9.DMEXCL|0o644, p9.OWRITE)
	e.ok(err, "create an exclusive file")
	_, _, err = dir.Open(p9.OWRITE | p9.OTRUNC)
	e.ok(err, "reopen the created exclusive file through the same fid")
	dir.Clunk()
	c.open("excl", p9.OREAD).Close() // the exclusive open was released

	dir = c.walk("")
	_, _, err = dir.Create("tmp", 0o644, p9.OWRITE|p9.ORCLOSE)
	e.ok(err, "create with ORCLOSE")
	_, _, err = dir.Open(p9.OWRITE)
	e.ok(err, "reopen without ORCLOSE")
	dir.Clunk()
	e.eq(c.exists("tmp"), false, "ORCLOSE file exists after clunk")
}

func testCloneIndependent(e *env) {
	c := e.dial("alice")
	c.put("a", "data")
	fid := c.walk("a")
	clone, err := fid.Walk()
	e.ok(err, "clone")
	cf, err := clone.OpenFile(p9.ORDWR)
	e.ok(err, "open the clone")
	f, err := fid.OpenFile(p9.OREAD)
	e.ok(err, "open the original after the clone was opened")
	cf.Close()
	e.eq(readAll(e.t, f), "data", "original after the clone is closed")
	f.Close()
}

// testCloneOpenFid checks that cloning or walking from an open fid
// gives a new, unopened fid that can be opened and used on its own.
// 9P2000 forbids walking from an open fid, but family clients (9p's
// ns.FromFid) may clone a directory they have listed, and refusing
// gains nothing for these servers.
func testCloneOpenFid(e *env) {
	c := e.dial("alice")
	c.put("a", "data")
	dir := c.walk("")
	_, _, err := dir.Open(p9.OREAD)
	e.ok(err, "open the root")
	clone, err := dir.Walk()
	e.ok(err, "clone the open root")
	_, _, err = clone.Create("b", 0o644, p9.OWRITE)
	e.ok(err, "create through the clone")
	clone.Clunk()
	child, err := dir.Walk("a")
	e.ok(err, "walk from the open root")
	f, err := child.OpenFile(p9.OREAD)
	e.ok(err, "open the walked fid")
	e.eq(readAll(e.t, f), "data", "contents")
	f.Close()
	dir.Clunk()
}

func testOpenTrunc(e *env) {
	c := e.dial("alice")
	c.put("a", "hello")
	c.open("a", p9.OWRITE|p9.OTRUNC).Close()
	e.eq(c.get("a"), "", "contents after OTRUNC")
	e.eq(c.stat("a").Length, uint64(0), "length after OTRUNC")
}

func testWriteGapIsZero(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.ORDWR)
	defer f.Close()
	_, err := f.WriteAt([]byte("x"), 4)
	e.ok(err, "write past the end")
	e.eq(readAll(e.t, f), "\x00\x00\x00\x00x", "contents")
}

func testOwners(e *env) {
	alice := e.dial("alice")
	bob := e.dial("bob")

	alice.mkdir("d")
	st := nulldir()
	st.Gid = "staff"
	e.ok(alice.wstat("d", st), "set d's group")

	bob.put("d/f", "b")
	fst := bob.stat("d/f")
	e.eq(fst.Uid, "bob", "d/f uid")
	e.eq(fst.Gid, "staff", "d/f gid (from its directory)")
	e.eq(fst.Muid, "bob", "d/f muid")
	e.eq(bob.stat("d").Muid, "bob", "d muid after bob created in it")

	f := alice.open("d/f", p9.OWRITE)
	_, err := f.Write([]byte("a"))
	e.ok(err, "alice writes d/f")
	f.Close()
	fst = bob.stat("d/f")
	e.eq(fst.Uid, "bob", "d/f uid after alice wrote it")
	e.eq(fst.Muid, "alice", "d/f muid after alice wrote it")
}

func testTimes(e *env) {
	c := e.dial("alice")
	before := uint32(time.Now().Unix() - 1)
	c.put("a", "x")
	after := uint32(time.Now().Unix() + 1)
	st := c.stat("a")
	if st.Mtime < before || st.Mtime > after {
		e.t.Errorf("mtime %d, want between %d and %d", st.Mtime, before, after)
	}
	if st.Atime < before || st.Atime > after {
		e.t.Errorf("atime %d, want between %d and %d", st.Atime, before, after)
	}
}

func testFileQidVersion(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	q1 := c.stat("a").Qid
	f := c.open("a", p9.OWRITE)
	_, err := f.Write([]byte("y"))
	e.ok(err, "write")
	f.Close()
	q2 := c.stat("a").Qid
	e.eq(q2.Path, q1.Path, "qid path after a write")
	if q2.Version == q1.Version {
		e.t.Errorf("qid version stayed %d after a write", q1.Version)
	}
}

func testDirQidVersion(e *env) {
	c := e.dial("alice")
	v := c.stat("").Qid.Version
	step := func(what string) {
		e.t.Helper()
		nv := c.stat("").Qid.Version
		if nv == v {
			e.t.Errorf("root qid version stayed %d after %s", v, what)
		}
		v = nv
	}
	c.put("a", "")
	step("a create")
	e.ok(c.rename("a", "b"), "rename")
	step("a rename")
	e.ok(c.walk("b").Remove(), "remove")
	step("a remove")
}

func testRemove(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	e.ok(c.walk("a").Remove(), "remove a")
	e.eq(c.exists("a"), false, "a exists after remove")

	c.mkdir("d")
	c.put("d/x", "")
	e.fail(c.walk("d").Remove(), "remove a non-empty directory")
	e.eq(c.exists("d/x"), true, "d/x exists after the refused remove")
	e.ok(c.walk("d/x").Remove(), "remove d/x")
	e.ok(c.walk("d").Remove(), "remove the emptied d")

	e.fail(c.walk("").Remove(), "remove the root")
}

func testRename(e *env) {
	c := e.dial("alice")
	c.put("a", "A")
	path := c.stat("a").Qid.Path
	e.ok(c.rename("a", "b"), "rename a to b")
	e.eq(c.list(""), []string{"b"}, "root entries")
	e.eq(c.get("b"), "A", "b contents")
	e.eq(c.stat("b").Qid.Path, path, "qid path after rename")
}

func testRenameReplacesFile(e *env) {
	c := e.dial("alice")
	c.put("a", "new")
	c.put("b", "old")
	e.ok(c.rename("a", "b"), "rename a over b")
	e.eq(c.list(""), []string{"b"}, "root entries")
	e.eq(c.get("b"), "new", "b contents")
}

func testRenameReplacesEmptyDir(e *env) {
	c := e.dial("alice")
	c.mkdir("d1")
	c.put("d1/x", "1")
	c.mkdir("d2")
	e.ok(c.rename("d1", "d2"), "rename d1 over the empty d2")
	e.eq(c.list(""), []string{"d2"}, "root entries")
	e.eq(c.list("d2"), []string{"x"}, "d2 entries")
}

func testRenameRefusals(e *env) {
	c := e.dial("alice")
	c.put("f", "")
	c.mkdir("d")
	c.mkdir("full")
	c.put("full/x", "")

	e.fail(c.rename("f", "d"), "rename a file over a directory")
	e.fail(c.rename("d", "f"), "rename a directory over a file")
	e.fail(c.rename("d", "full"), "rename a directory over a non-empty one")
	for _, name := range []string{".", "..", "a/b"} {
		e.fail(c.rename("f", name), "rename to %q", name)
	}
	e.fail(c.rename("", "x"), "rename the root")
	e.eq(c.list(""), []string{"d", "f", "full"}, "root entries after the refused renames")
	e.eq(c.list("full"), []string{"x"}, "full entries")
}

func testRenameOverOpenTarget(e *env) {
	c := e.dial("alice")
	c.put("b", "old")
	fb := c.open("b", p9.OREAD)
	defer fb.Close()
	c.put("a", "new")
	e.ok(c.rename("a", "b"), "rename a over the open b")
	e.eq(readAll(e.t, fb), "old", "replaced file through its open fid")
	e.eq(c.get("b"), "new", "b contents")
}

// testRenameOverORCLOSETarget checks that a replaced file, once its
// ORCLOSE fid is closed, does not take the file that replaced it with
// it.
func testRenameOverORCLOSETarget(e *env) {
	c := e.dial("alice")
	c.put("b", "old")
	fb := c.open("b", p9.OREAD|p9.ORCLOSE)
	c.put("a", "new")
	e.ok(c.rename("a", "b"), "rename a over b")
	e.ok(fb.Close(), "close the replaced file's ORCLOSE fid")
	e.eq(c.list(""), []string{"b"}, "root entries")
	e.eq(c.get("b"), "new", "b contents")
}

// testAtomicPublish follows 9vcs's fsx.p9fs.Put: create a read-only
// temp file open for writing, write it through that fid, then rename it
// over the target.
func testAtomicPublish(e *env) {
	c := e.dial("alice")
	c.put("target", "v1")
	tmp := c.create(".target.1234.tmp", 0o444, p9.OWRITE)
	_, err := tmp.Write([]byte("v2"))
	e.ok(err, "write the 0444 temp file through its creating fid")
	e.ok(tmp.Rename("target"), "rename the temp file over the target")
	e.ok(tmp.Close(), "close")
	e.eq(c.list(""), []string{"target"}, "root entries")
	e.eq(c.get("target"), "v2", "target contents")
}

func testWStatNoop(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	before := c.stat("a")
	e.ok(c.wstat("a", nulldir()), "all-don't-touch wstat")
	e.eq(c.stat("a"), before, "stat after a no-op wstat")
}

func testWStatFields(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	st := nulldir()
	st.Mode = 0o600
	st.Mtime = 1_000_000
	st.Gid = "staff"
	e.ok(c.wstat("a", st), "wstat mode, mtime and gid")
	got := c.stat("a")
	e.eq(got.Mode&0o777, p9.Mode(0o600), "mode")
	e.eq(got.Mtime, uint32(1_000_000), "mtime")
	e.eq(got.Gid, "staff", "gid")
}

func testWStatLengthZeroes(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.ORDWR)
	defer f.Close()
	_, err := f.Write([]byte("hello world"))
	e.ok(err, "write")
	setLen := func(n uint64) {
		e.t.Helper()
		st := nulldir()
		st.Length = n
		e.ok(c.wstat("a", st), "wstat length %d", n)
	}
	setLen(2)
	setLen(8)
	e.eq(readAll(e.t, f), "he\x00\x00\x00\x00\x00\x00", "contents after truncate then extend")
	setLen(2)
	_, err = f.WriteAt([]byte("z"), 5)
	e.ok(err, "write past the end")
	e.eq(readAll(e.t, f), "he\x00\x00\x00z", "contents after truncate then a write past the end")
}

func testWStatAllOrNothing(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	mode := c.stat("a").Mode
	st := nulldir()
	st.Name = "b"
	st.Mode = p9.DMDIR | 0o700
	e.fail(c.wstat("a", st), "wstat a valid name with an invalid mode")
	e.eq(c.list(""), []string{"a"}, "root entries")
	e.eq(c.stat("a").Mode, mode, "mode")

	c.mkdir("d")
	st = nulldir()
	st.Name = "e"
	st.Length = 5
	e.fail(c.wstat("d", st), "wstat a directory's name and length")
	e.eq(c.list(""), []string{"a", "d"}, "root entries")
}

// testWStatEchoedStat checks that a client may send back a stat it read
// with only some fields edited.
func testWStatEchoedStat(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	st := c.stat("a")
	st.Name = "b"
	st.Mode = st.Mode&^0o777 | 0o600
	e.ok(c.wstat("a", st), "wstat an echoed stat")
	got := c.stat("b")
	e.eq(got.Mode&0o777, p9.Mode(0o600), "mode")
	e.eq(c.get("b"), "x", "contents")
}

// testWStatZeroIdentityFields checks the stat 9sh's mv sends for a
// rename: a Go zero Stat with Mode, Atime, Mtime and Length set to
// "don't touch" and Type, Dev and Qid left at zero.
func testWStatZeroIdentityFields(e *env) {
	c := e.dial("alice")
	c.put("a", "x")
	st := p9.Stat{
		Mode:   p9.Mode(^uint32(0)),
		Atime:  ^uint32(0),
		Mtime:  ^uint32(0),
		Length: ^uint64(0),
		Name:   "b",
	}
	e.ok(c.wstat("a", st), "rename with zero type, dev and qid")
	e.eq(c.list(""), []string{"b"}, "root entries")
	e.eq(c.get("b"), "x", "contents")

	st.Name = ""
	st.Qid.Path = 12345678
	e.fail(c.wstat("b", st), "wstat with a different, nonzero qid path")
}

func testUnlinkedWhileOpen(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.ORDWR)
	defer f.Close()
	_, err := f.Write([]byte("data"))
	e.ok(err, "write")
	e.ok(c.walk("a").Remove(), "remove a while it is open")
	e.eq(c.exists("a"), false, "a exists after remove")
	e.eq(len(c.list("")), 0, "root entries")

	e.eq(readAll(e.t, f), "data", "removed file through its open fid")
	_, err = f.WriteAt([]byte("X"), 0)
	e.ok(err, "write to the removed file")
	e.eq(readAll(e.t, f), "Xata", "removed file after a write")

	c.put("a", "fresh")
	e.eq(readAll(e.t, f), "Xata", "removed file after a new a was created")
	e.eq(c.get("a"), "fresh", "new a contents")
}

func testRemoveCloseOrder(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.ORDWR)
	e.ok(f.Remove(), "remove through an open fid")
	e.eq(c.exists("a"), false, "a exists")
}

func testORCLOSE(e *env) {
	c := e.dial("alice")
	f := c.create("a", 0o644, p9.OWRITE|p9.ORCLOSE)
	_, err := f.Write([]byte("tmp"))
	e.ok(err, "write")
	e.eq(c.exists("a"), true, "a exists while open")
	e.ok(f.Close(), "close")
	e.eq(c.exists("a"), false, "a exists after close")

	c.put("b", "x")
	c.open("b", p9.OREAD|p9.ORCLOSE).Close()
	e.eq(c.exists("b"), false, "b exists after an ORCLOSE open was closed")
}

func testORCLOSEOnHangup(e *env) {
	c1 := e.dial("alice")
	c2 := e.dial("alice")
	c1.create("a", 0o644, p9.OWRITE|p9.ORCLOSE)
	e.eq(c2.exists("a"), true, "a exists while c1 holds it")
	c1.hangup()
	e.eq(c2.exists("a"), false, "a exists after c1 hung up")
}

// testPagedReadDirIsStable reads a directory a few entries at a time
// and changes it between reads: the listing must be exactly the
// directory as it was at the first read.
func testPagedReadDirIsStable(e *env) {
	c := e.dial("alice")
	var want []string
	for i := range 40 {
		name := fmt.Sprintf("file-%02d-%s", i, strings.Repeat("x", 20))
		c.put(name, "")
		want = append(want, name)
	}

	d := c.open("", p9.OREAD)
	defer d.Close()
	buf := make([]byte, 400) // a few entries per read
	var got []string
	for reads := 0; ; reads++ {
		n, err := d.Read(buf)
		if err == io.EOF {
			break
		}
		e.ok(err, "directory read %d", reads)
		got = append(got, entryNames(e, buf[:n])...)
		if reads == 0 {
			e.ok(c.walk(want[0]).Remove(), "remove during listing")
			e.ok(c.walk(want[39]).Remove(), "remove during listing")
			e.ok(c.rename(want[20], "aaa"), "rename during listing")
			c.put("zzz", "")
			c.put("000", "")
		}
	}
	slices.Sort(got)
	e.eq(got, want, "names listed")
}

func entryNames(e *env, b []byte) []string {
	e.t.Helper()
	var names []string
	for len(b) > 0 {
		if len(b) < 2 {
			e.t.Fatalf("truncated directory entry")
		}
		size := 2 + int(binary.LittleEndian.Uint16(b))
		st, err := p9.UnmarshalStat(b[:size])
		e.ok(err, "decode directory entry")
		names = append(names, st.Name)
		b = b[size:]
	}
	return names
}

// testDirSeekWithoutSnapshot checks that a directory read at a nonzero
// offset that no earlier read on the fid returned is refused.
func testDirSeekWithoutSnapshot(e *env) {
	c := e.dial("alice")
	c.put("a", "")
	c.put("b", "")
	d1 := c.open("", p9.OREAD)
	buf := make([]byte, 8192)
	n, err := d1.Read(buf)
	e.ok(err, "first read")
	d1.Close()
	first := 2 + int(binary.LittleEndian.Uint16(buf[:n]))

	d2 := c.open("", p9.OREAD)
	defer d2.Close()
	_, err = d2.Seek(int64(first), io.SeekStart)
	e.ok(err, "seek")
	_, err = d2.Read(buf)
	if err == nil || err == io.EOF {
		e.t.Errorf("directory read at offset %d on a fresh fid: %v, want an error", first, err)
	}
}

func testAppend(e *env) {
	c := e.dial("alice")
	c.put("a", "ab")
	st := nulldir()
	st.Mode = p9.DMAPPEND | 0o644
	e.ok(c.wstat("a", st), "set DMAPPEND")
	e.eq(c.stat("a").Qid.Type&p9.QTAPPEND != 0, true, "qid has QTAPPEND")
	f := c.open("a", p9.OWRITE)
	_, err := f.WriteAt([]byte("c"), 0)
	e.ok(err, "write at offset 0")
	f.Close()
	e.eq(c.get("a"), "abc", "contents")
}

func testExclusive(e *env) {
	c := e.dial("alice")
	f := c.create("a", p9.DMEXCL|0o644, p9.OWRITE)
	e.eq(c.stat("a").Qid.Type&p9.QTEXCL != 0, true, "qid has QTEXCL")
	_, err := c.c.Open("a", p9.OREAD)
	e.fail(err, "second open of an exclusive file")
	f.Close()
	c.open("a", p9.OREAD).Close()
}

func testExclusiveReleasedOnHangup(e *env) {
	c1 := e.dial("alice")
	c2 := e.dial("alice")
	c1.create("a", p9.DMEXCL|0o644, p9.OWRITE)
	_, err := c2.c.Open("a", p9.OREAD)
	e.fail(err, "open while another connection holds it")
	c1.hangup()
	c2.open("a", p9.OREAD).Close()
}

func testSymlink(e *env) {
	c := e.dial("alice", client.WithUnixExtensions())
	_, err := c.c.Symlink("l", "some/target")
	e.ok(err, "symlink")
	st := c.stat("l")
	e.eq(st.Mode&p9.DMSYMLINK != 0, true, "mode has DMSYMLINK")
	e.eq(st.Qid.IsSymlink(), true, "qid is a symlink")
	e.eq(st.Extension, "some/target", "target")
	_, err = c.c.Open("l", p9.OREAD)
	e.fail(err, "open a symlink")

	d := c.open("", p9.OREAD)
	entries, err := d.ReadDir()
	d.Close()
	e.ok(err, "readdir")
	if len(entries) != 1 || entries[0].Extension != "some/target" {
		e.t.Errorf("listing %v, want one entry with target some/target", entries)
	}

	plain := e.dial("alice")
	e.eq(plain.list(""), []string{"l"}, "listing on a plain 9P2000 connection")
}
