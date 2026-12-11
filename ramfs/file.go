package ramfs

import (
	"context"
	"io"
	"sync"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/server"
)

// file is one fid's view of a node. The node never changes for a given
// file (Tcreate moves a fid to a new file instead), so n needs no lock;
// mu guards the fid's own open state, since requests on one fid can run
// concurrently.
//
// Lock order: file.mu, then FS.mu.
type file struct {
	fs     *FS
	n      *node
	user   string // the attach identity
	access Access // what the attach may do (Options.Access)

	mu   sync.Mutex
	open bool
	mode p9.Mode
	snap []p9.Stat // directory listing taken by a read at offset 0
}

var (
	_ server.File        = (*file)(nil)
	_ server.SymlinkFile = (*file)(nil)
	_ server.Cloner      = (*file)(nil)
)

func (f *file) Qid() p9.Qid {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	return f.n.qid
}

func (f *file) Stat(ctx context.Context) (p9.Stat, error) {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	return f.n.stat(), nil
}

// Walk returns a new, unopened fid for name. 9P2000 says a client may
// not walk from an open fid; this server allows it, because the new fid
// shares no state with the open one, and refusing it would only break
// clients that clone a directory they have listed (9p's ns.FromFid can
// do that).
func (f *file) Walk(ctx context.Context, name string) (server.File, error) {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	n := f.n
	if !n.isDir() {
		return nil, ErrNotDir
	}
	if n.unlinked {
		return nil, ErrNotExist
	}
	if err := f.fs.check(n, f.user, permExec); err != nil {
		return nil, err
	}
	next := n
	if name == ".." {
		if n.parent != nil {
			next = n.parent
		}
	} else {
		kid, ok := n.kids[name]
		if !ok {
			return nil, ErrNotExist
		}
		next = kid
	}
	return &file{fs: f.fs, n: next, user: f.user, access: f.access}, nil
}

// Clone gives a zero-name walk a fid of its own, unopened even when the
// receiver is open (see Walk).
func (f *file) Clone(ctx context.Context) (server.File, error) {
	return &file{fs: f.fs, n: f.n, user: f.user, access: f.access}, nil
}

// needAccess reports whether the fid's attach has at least access a
// (FullAccess is the most).
func (f *file) needAccess(a Access) error {
	if f.access > a {
		return ErrAccess
	}
	return nil
}

// checkAccessMode reports whether the fid's attach may open in mode:
// writing and OTRUNC need ProposeAccess, ORCLOSE (a removal) needs
// FullAccess.
func (f *file) checkAccessMode(mode p9.Mode) error {
	if mode&p9.ORCLOSE != 0 {
		if err := f.needAccess(FullAccess); err != nil {
			return err
		}
	}
	if canWrite(mode) || mode&p9.OTRUNC != 0 {
		return f.needAccess(ProposeAccess)
	}
	return nil
}

func (f *file) checkNotOpen() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.open {
		return ErrOpen
	}
	return nil
}

// Open opens the fid in mode.
//
// 9P2000 says a fid can be opened only once; this server lets a second
// Open on an open fid succeed and replace its mode, as if the fid had
// been closed and opened again: OTRUNC applies, an ORCLOSE from either
// open is kept, and the fid's own exclusive (DMEXCL) open does not
// block it. 9sh's cp opens the file that Create just returned (already
// open, per 9P) for writing, and other servers allow it. With
// CheckPerm, a reopen is checked like any other open.
func (f *file) Open(ctx context.Context, mode p9.Mode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.checkAccessMode(mode); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.checkOpen(f.n, mode, f.user); err != nil {
		return err
	}
	if err := f.fs.open(f.n, mode, f.user, f.open); err != nil {
		return err
	}
	if f.open {
		mode |= f.mode & p9.ORCLOSE
		f.snap = nil
	}
	f.open, f.mode = true, mode
	return nil
}

// checkOpen checks user's permission to open n in mode. The caller
// holds mu.
func (fs *FS) checkOpen(n *node, mode p9.Mode, user string) error {
	if n.unlinked || n.symlink {
		return nil // open reports these
	}
	var need p9.Mode
	switch mode & 3 {
	case p9.OREAD:
		need = permRead
	case p9.OWRITE:
		need = permWrite
	case p9.ORDWR:
		need = permRead | permWrite
	case p9.OEXEC:
		need = permExec
	}
	if mode&p9.OTRUNC != 0 {
		need |= permWrite
	}
	if err := fs.check(n, user, need); err != nil {
		return err
	}
	if mode&p9.ORCLOSE != 0 && n.parent != nil {
		return fs.check(n.parent, user, permWrite)
	}
	return nil
}

// open checks that n can be opened in mode, applies OTRUNC, and counts
// the open; reopen means the fid already has n open, so it is not
// counted again. The caller holds mu for writing.
func (fs *FS) open(n *node, mode p9.Mode, user string, reopen bool) error {
	others := n.opens
	if reopen {
		others--
	}
	switch {
	case n.unlinked:
		return ErrNotExist
	case n.symlink:
		return ErrSymlink
	case n.isDir() && (canWrite(mode) || mode&p9.OTRUNC != 0):
		return ErrIsDir
	case n.perm&p9.DMEXCL != 0 && others > 0:
		return ErrLocked
	}
	if mode&p9.OTRUNC != 0 {
		fs.setData(n, nil)
		fs.modified(n, user)
	}
	if !reopen {
		n.opens++
	}
	return nil
}

func canRead(mode p9.Mode) bool {
	acc := mode & 3
	return acc == p9.OREAD || acc == p9.ORDWR || acc == p9.OEXEC
}

func canWrite(mode p9.Mode) bool {
	acc := mode & 3
	return acc == p9.OWRITE || acc == p9.ORDWR
}

// Create makes name in the directory and returns it open in mode, as
// 9P requires (the server moves the fid to it). Like Plan 9, the new
// file's permissions are limited by the directory's, and its group is
// the directory's group. With CheckPerm, the user needs write
// permission in the directory; the new file is open in mode whatever
// its own permissions, so a file can be created read-only and written
// through the fid that created it.
func (f *file) Create(ctx context.Context, name string, perm p9.Mode, mode p9.Mode) (server.File, error) {
	if perm&p9.DMSYMLINK != 0 {
		return nil, ErrBadMode // symlinks come through Symlink
	}
	if perm&p9.DMDIR != 0 && (canWrite(mode) || mode&p9.OTRUNC != 0) {
		return nil, ErrIsDir
	}
	if err := f.needAccess(ProposeAccess); err != nil {
		return nil, err
	}
	if err := f.checkAccessMode(mode); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.open {
		return nil, ErrOpen
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	dir := f.n
	if err := checkNewEntry(dir, name); err != nil {
		return nil, err
	}
	if err := f.fs.check(dir, f.user, permWrite); err != nil {
		return nil, err
	}
	if err := f.fs.checkNewNode(); err != nil {
		return nil, err
	}
	if perm&p9.DMDIR != 0 {
		perm &= ^p9.Mode(0o777) | dir.perm&0o777
	} else {
		perm &= ^p9.Mode(0o666) | dir.perm&0o666
	}
	n := f.fs.newNode(name, perm, f.user, dir.gid, dir)
	f.fs.modified(dir, f.user)
	n.opens++
	return &file{fs: f.fs, n: n, user: f.user, access: f.access, open: true, mode: mode &^ p9.OTRUNC}, nil
}

// Symlink implements server.SymlinkFile. The target is stored as
// given; nothing in this package follows it.
func (f *file) Symlink(ctx context.Context, name, target string) (server.File, error) {
	if err := f.needAccess(ProposeAccess); err != nil {
		return nil, err
	}
	if err := f.checkNotOpen(); err != nil {
		return nil, err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	dir := f.n
	if err := checkNewEntry(dir, name); err != nil {
		return nil, err
	}
	if err := f.fs.check(dir, f.user, permWrite); err != nil {
		return nil, err
	}
	if err := f.fs.checkNewNode(); err != nil {
		return nil, err
	}
	n := f.fs.newNode(name, 0o777, f.user, dir.gid, dir)
	n.symlink, n.target = true, target
	n.setQidType()
	f.fs.modified(dir, f.user)
	return &file{fs: f.fs, n: n, user: f.user, access: f.access}, nil
}

// checkNewEntry reports whether name can be added to dir. The caller
// holds mu.
func checkNewEntry(dir *node, name string) error {
	switch {
	case !dir.isDir():
		return ErrNotDir
	case dir.unlinked:
		return ErrNotExist
	case !validName(name):
		return ErrBadName
	}
	if _, ok := dir.kids[name]; ok {
		return ErrExist
	}
	return nil
}

func (f *file) Read(ctx context.Context, offset int64, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !f.open:
		return 0, ErrNotOpen
	case !canRead(f.mode):
		return 0, ErrNotReader
	case offset < 0:
		return 0, ErrBadOffset
	}
	n := f.n
	if n.isDir() {
		if offset == 0 {
			f.fs.mu.RLock()
			f.snap = n.list()
			f.fs.mu.RUnlock()
		} else if f.snap == nil {
			return 0, ErrDirSeek
		}
		n.atime.Store(f.fs.nowSecs())
		return readDir(f.snap, offset, p, server.UnixFromContext(ctx))
	}

	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	n.atime.Store(f.fs.nowSecs())
	if offset >= int64(len(n.data)) {
		return 0, io.EOF
	}
	return copy(p, n.data[offset:]), nil
}

// readDir fills p with whole directory entries from snap, starting at
// offset, which must be 0 or fall on the boundary between two entries
// (as the end of an earlier read does). At the end it returns io.EOF.
func readDir(snap []p9.Stat, offset int64, p []byte, unix bool) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var pos int64
	i := 0
	for ; i < len(snap) && pos < offset; i++ {
		pos += int64(len(snap[i].MarshalVersion(unix)))
	}
	switch {
	case pos != offset:
		return 0, ErrDirSeek
	case i == len(snap):
		return 0, io.EOF
	}
	n := 0
	for _, st := range snap[i:] {
		b := st.MarshalVersion(unix)
		if n+len(b) > len(p) {
			break
		}
		n += copy(p[n:], b)
	}
	if n == 0 {
		return 0, ErrDirBuffer
	}
	return n, nil
}

func (f *file) Write(ctx context.Context, offset int64, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !f.open:
		return 0, ErrNotOpen
	case !canWrite(f.mode):
		return 0, ErrNotWriter
	case offset < 0:
		return 0, ErrBadOffset
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	n := f.n
	if n.perm&p9.DMAPPEND != 0 {
		offset = int64(len(n.data))
	}
	if offset > maxFileSize-int64(len(p)) {
		return 0, ErrTooBig
	}
	if err := f.fs.checkLen(n, max(offset+int64(len(p)), int64(len(n.data)))); err != nil {
		return 0, err
	}
	f.fs.setData(n, writeAt(n.data, offset, p))
	f.fs.modified(n, f.user)
	return len(p), nil
}

// Remove unlinks the node. The server calls Close afterwards, which
// releases the fid's open, if any.
func (f *file) Remove(ctx context.Context) error {
	if err := f.needAccess(FullAccess); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	n := f.n
	switch {
	case n == f.fs.root:
		return ErrRoot
	case n.unlinked:
		return ErrNotExist
	case n.isDir() && len(n.kids) > 0:
		return ErrNotEmpty
	}
	if err := f.fs.check(n.parent, f.user, permWrite); err != nil {
		return err
	}
	f.fs.unlink(n, f.user)
	return nil
}

// Close releases the fid's open, if any, and carries out ORCLOSE. It
// is called for a Tclunk, after a Tremove, and for every fid left when
// a connection ends.
func (f *file) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open {
		return nil
	}
	f.open, f.snap = false, nil
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	n := f.n
	n.opens--
	if f.mode&p9.ORCLOSE != 0 && n.parent != nil && !(n.isDir() && len(n.kids) > 0) {
		f.fs.unlink(n, f.user)
	}
	f.fs.release(n)
	return nil
}
