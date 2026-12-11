// Package conformance is a backend-agnostic test suite for 9P
// filesystems: it serves a server.FileSystem over net.Pipe and drives
// it through the real 9p client, checking the behaviour that the
// 9-family's clients rely on (see PLAN.md §4.2).
//
// Call Run from a test, with a function that makes a fresh, empty
// filesystem for each case.
package conformance

import (
	"bytes"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
	"github.com/sandgorgon/9p/server"
)

// NewFS makes a fresh, empty filesystem whose root directory allows
// everything a test does in it.
type NewFS func(t *testing.T) server.FileSystem

// Run runs every case against filesystems made by newFS, each in its
// own subtest with its own filesystem.
func Run(t *testing.T, newFS NewFS) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.fn(&env{t: t, fs: newFS(t)})
		})
	}
}

var cases = []struct {
	name string
	fn   func(e *env)
}{
	{"AttachRoot", testAttachRoot},
	{"CreateWriteRead", testCreateWriteRead},
	{"CreateExisting", testCreateExisting},
	{"CreateBadNames", testCreateBadNames},
	{"CreateIsOpen", testCreateIsOpen},
	{"Mkdir", testMkdir},
	{"WalkMissingAndDotDot", testWalkMissingAndDotDot},
	{"FidState", testFidState},
	{"Reopen", testReopen},
	{"CloneIndependent", testCloneIndependent},
	{"CloneOpenFid", testCloneOpenFid},
	{"OpenTrunc", testOpenTrunc},
	{"WriteGapIsZero", testWriteGapIsZero},
	{"Owners", testOwners},
	{"Times", testTimes},
	{"FileQidVersion", testFileQidVersion},
	{"DirQidVersion", testDirQidVersion},
	{"Remove", testRemove},
	{"Rename", testRename},
	{"RenameReplacesFile", testRenameReplacesFile},
	{"RenameReplacesEmptyDir", testRenameReplacesEmptyDir},
	{"RenameRefusals", testRenameRefusals},
	{"RenameOverOpenTarget", testRenameOverOpenTarget},
	{"RenameOverORCLOSETarget", testRenameOverORCLOSETarget},
	{"AtomicPublish", testAtomicPublish},
	{"WStatNoop", testWStatNoop},
	{"WStatFields", testWStatFields},
	{"WStatLengthZeroes", testWStatLengthZeroes},
	{"WStatAllOrNothing", testWStatAllOrNothing},
	{"WStatEchoedStat", testWStatEchoedStat},
	{"WStatZeroIdentityFields", testWStatZeroIdentityFields},
	{"UnlinkedWhileOpen", testUnlinkedWhileOpen},
	{"RemoveCloseOrder", testRemoveCloseOrder},
	{"ORCLOSE", testORCLOSE},
	{"ORCLOSEOnHangup", testORCLOSEOnHangup},
	{"PagedReadDirIsStable", testPagedReadDirIsStable},
	{"DirSeekWithoutSnapshot", testDirSeekWithoutSnapshot},
	{"Append", testAppend},
	{"Exclusive", testExclusive},
	{"ExclusiveReleasedOnHangup", testExclusiveReleasedOnHangup},
	{"Symlink", testSymlink},
}

// env is one case's filesystem plus helpers to reach it.
type env struct {
	t  *testing.T
	fs server.FileSystem
}

// conn is one client connection to the filesystem.
type conn struct {
	e    *env
	c    *client.Client
	root *client.Fid
	done chan struct{} // closed when the server side has finished
}

// dial connects a new client that attaches as user.
func (e *env) dial(user string, opts ...client.Option) *conn {
	e.t.Helper()
	cc, sc := net.Pipe()
	done := make(chan struct{})
	srv := &server.Server{FS: e.fs}
	go func() {
		defer close(done)
		defer sc.Close()
		srv.ServeConn(sc)
	}()
	c, err := client.NewClient(cc, opts...)
	if err != nil {
		e.t.Fatalf("NewClient: %v", err)
	}
	e.t.Cleanup(func() { c.Close() })
	root, err := c.Attach(user, "")
	if err != nil {
		e.t.Fatalf("Attach(%q): %v", user, err)
	}
	return &conn{e: e, c: c, root: root, done: done}
}

// hangup drops the connection without clunking anything and waits for
// the server to finish with it.
func (c *conn) hangup() {
	c.e.t.Helper()
	c.c.Close()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		c.e.t.Fatal("server did not finish with the connection after hangup")
	}
}

func split(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
}

// walk returns a new fid for path.
func (c *conn) walk(path string) *client.Fid {
	c.e.t.Helper()
	f, err := c.root.Walk(split(path)...)
	if err != nil {
		c.e.t.Fatalf("walk %s: %v", path, err)
	}
	return f
}

func (c *conn) create(path string, perm, mode p9.Mode) *client.File {
	c.e.t.Helper()
	f, err := c.c.Create(path, perm, mode)
	if err != nil {
		c.e.t.Fatalf("create %s: %v", path, err)
	}
	return f
}

func (c *conn) mkdir(path string) {
	c.e.t.Helper()
	c.create(path, p9.DMDIR|0o755, p9.OREAD).Close()
}

func (c *conn) open(path string, mode p9.Mode) *client.File {
	c.e.t.Helper()
	f, err := c.c.Open(path, mode)
	if err != nil {
		c.e.t.Fatalf("open %s: %v", path, err)
	}
	return f
}

func (c *conn) put(path string, data string) {
	c.e.t.Helper()
	f := c.create(path, 0o644, p9.OWRITE)
	defer f.Close()
	if _, err := f.Write([]byte(data)); err != nil {
		c.e.t.Fatalf("write %s: %v", path, err)
	}
}

func (c *conn) get(path string) string {
	c.e.t.Helper()
	f := c.open(path, p9.OREAD)
	defer f.Close()
	return readAll(c.e.t, f)
}

func readAll(t *testing.T, f *client.File) string {
	t.Helper()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek: %v", err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func (c *conn) stat(path string) p9.Stat {
	c.e.t.Helper()
	f := c.walk(path)
	defer f.Clunk()
	st, err := f.Stat()
	if err != nil {
		c.e.t.Fatalf("stat %s: %v", path, err)
	}
	return st
}

func (c *conn) exists(path string) bool {
	f, err := c.root.Walk(split(path)...)
	if err != nil {
		return false
	}
	f.Clunk()
	return true
}

func (c *conn) list(path string) []string {
	c.e.t.Helper()
	f := c.open(path, p9.OREAD)
	defer f.Close()
	entries, err := f.ReadDir()
	if err != nil {
		c.e.t.Fatalf("readdir %s: %v", path, err)
	}
	names := make([]string, len(entries))
	for i, st := range entries {
		names[i] = st.Name
	}
	slices.Sort(names)
	return names
}

// wstat applies st (built from nulldir) to path.
func (c *conn) wstat(path string, st p9.Stat) error {
	c.e.t.Helper()
	f := c.walk(path)
	defer f.Clunk()
	return f.WStat(st)
}

func (c *conn) rename(path, name string) error {
	c.e.t.Helper()
	st := nulldir()
	st.Name = name
	return c.wstat(path, st)
}

// nulldir returns a stat with every field set to "don't touch".
func nulldir() p9.Stat {
	return p9.Stat{
		Type:   ^uint16(0),
		Dev:    ^uint32(0),
		Qid:    p9.Qid{Type: p9.QidType(^uint8(0)), Version: ^uint32(0), Path: ^uint64(0)},
		Mode:   p9.Mode(^uint32(0)),
		Atime:  ^uint32(0),
		Mtime:  ^uint32(0),
		Length: ^uint64(0),
	}
}

func (e *env) fail(err error, format string, args ...any) {
	e.t.Helper()
	if err == nil {
		e.t.Errorf(format+": succeeded, want an error", args...)
	}
}

func (e *env) ok(err error, format string, args ...any) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf(format+": %v", append(args, err)...)
	}
}

func (e *env) eq(got, want any, what string) {
	e.t.Helper()
	if !equal(got, want) {
		e.t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func equal(a, b any) bool {
	if as, ok := a.([]string); ok {
		bs, ok := b.([]string)
		return ok && slices.Equal(as, bs)
	}
	if ab, ok := a.([]byte); ok {
		bb, ok := b.([]byte)
		return ok && bytes.Equal(ab, bb)
	}
	return a == b
}
