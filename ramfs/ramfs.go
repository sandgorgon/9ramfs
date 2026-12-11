// Package ramfs is an in-memory 9P2000 filesystem: a server.FileSystem
// backend whose whole tree lives in the process's memory and is lost
// when it exits.
//
// It is built for the clients of the 9-family (9sh, 9mux, 9ed, 9vcs)
// and follows Plan 9 semantics where they have not defined their own:
//
//   - Renaming a file (a wstat of the name) onto an existing name
//     replaces it, POSIX-style: a file over a file, or a directory over
//     an empty directory.
//   - Files carry real owners and times: uid is the user that created
//     the file, gid comes from the parent directory, muid is the last
//     user to change it, and mtime/atime are kept. A directory's mtime,
//     muid and qid version change whenever an entry is added, removed
//     or renamed in it.
//   - Each open directory fid lists a snapshot taken when it is read at
//     offset 0, so paging through a directory that is changing never
//     skips or repeats an entry.
//   - A file removed while open stays readable and writable through the
//     fids that have it open, until the last one is closed.
//   - ORCLOSE removes a file when its fid is closed, DMAPPEND makes
//     every write append, and DMEXCL allows one open at a time.
//   - Symlinks can be created over 9P2000.u (server.SymlinkFile).
//   - Options can limit the total bytes of file data and the number of
//     files; going over either is an error with errno ENOSPC, and a
//     file removed while open counts until its last fid closes it.
//   - Permission bits are kept, and with Options.CheckPerm enforced as
//     on Plan 9. There is no group database: a user's only group is
//     the one with their own name.
//   - A fid cannot be used to create once it is open. 9P2000 also
//     forbids opening a fid twice and walking from an open fid; this
//     server allows both, because 9-family clients do them (see
//     file.Open and file.Walk).
//
// Errors are *Error values that carry an errno.
package ramfs

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/server"
)

// Options configures a filesystem made by New. The zero value is
// usable.
type Options struct {
	// Owner owns the root directory and is its group. Empty means
	// "none".
	Owner string

	// Identity chooses the user name an attach acts as: that user owns
	// the files it creates and is recorded as muid when it changes
	// them. Nil means the uname the client sent. A daemon sets this to
	// use an identity it trusts, such as the peer uid of a Unix socket,
	// instead of whatever name the client chose. An error fails the
	// attach.
	Identity func(ctx context.Context, uname, aname string) (string, error)

	// Access chooses what an attach may do, whatever the permission
	// bits say: a daemon sets it from what the transport proved, such
	// as a TLS peer's entry in an authorized-peers file. It is asked
	// once per attach, after Identity. Nil means FullAccess for every
	// attach.
	Access func(ctx context.Context) Access

	// Now returns the current time. Nil means time.Now. Tests set it
	// to control timestamps.
	Now func() time.Time

	// MaxBytes limits the total length of all file data, counting
	// files that were removed but are still open. A write, truncation
	// or seed that would go over it fails with ErrNoSpace. 0 means no
	// limit.
	//
	// The limit counts file lengths. The memory used can be higher:
	// a growing file may hold up to twice its length while it grows,
	// and every entry has a small fixed cost (see MaxFiles).
	MaxBytes int64

	// MaxFiles limits the number of files, directories and symlinks,
	// not counting the root but counting files that were removed but
	// are still open. A create or seed that would go over it fails
	// with ErrTooMany. 0 means no limit.
	MaxFiles int

	// CheckPerm enforces permission bits the way Plan 9 file servers
	// do (see FS.allowed). Off, every user may do anything; owners,
	// groups and modes are still kept and shown.
	CheckPerm bool
}

// Access is what an attach may do, on top of what the permission bits
// allow. The levels match 9auth's read, propose and write permissions,
// as 9sh applies them to its own served namespace.
type Access int

const (
	// FullAccess allows everything the permission bits allow.
	FullAccess Access = iota
	// ProposeAccess allows reading, creating and writing, but not
	// removing anything: no remove, no ORCLOSE and no wstat (so no
	// rename either).
	ProposeAccess
	// ReadAccess allows only walking, reading and stat: no open for
	// writing, OTRUNC or ORCLOSE, no create and no symlink.
	ReadAccess
)

// FS is an in-memory filesystem. Make one with New; it is safe for
// concurrent use by any number of connections.
type FS struct {
	identity func(ctx context.Context, uname, aname string) (string, error)
	access   func(ctx context.Context) Access
	now      func() time.Time
	maxBytes int64
	maxFiles int
	perm     bool

	// mu guards the whole tree (every node field except atime),
	// nextPath and the usage counters.
	mu       sync.RWMutex
	root     *node
	nextPath uint64
	bytes    int64 // file data held, including removed files still open
	files    int   // nodes held, not counting the root
}

// New returns a filesystem holding an empty root directory.
func New(o Options) *FS {
	fs := &FS{identity: o.Identity, access: o.Access, now: o.Now, maxBytes: o.MaxBytes, maxFiles: o.MaxFiles, perm: o.CheckPerm}
	if fs.now == nil {
		fs.now = time.Now
	}
	owner := o.Owner
	if owner == "" {
		owner = "none"
	}
	fs.root = fs.newNode("/", p9.DMDIR|0o755, owner, owner, nil)
	fs.files = 0 // the root is not counted
	return fs
}

// Usage reports what counts against the limits in Options: the bytes
// of file data and the number of files, directories and symlinks (not
// the root), both including files removed but still open.
func (fs *FS) Usage() (bytes int64, files int) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return fs.bytes, fs.files
}

// Permission bits, as in the "other" triple of a mode.
const (
	permRead  = 4
	permWrite = 2
	permExec  = 1
)

// allowed reports whether user may access n as need (a set of
// permRead, permWrite and permExec), when CheckPerm is on. As in Plan
// 9, the "other" bits apply to everyone, the owner bits to the owner
// and the group bits to members of the group. There is no group
// database, so a user is a member only of the group with their own
// name. The caller holds mu.
func (fs *FS) allowed(n *node, user string, need p9.Mode) bool {
	if !fs.perm {
		return true
	}
	have := n.perm & 7
	if user == n.uid {
		have |= n.perm >> 6 & 7
	}
	if user == n.gid {
		have |= n.perm >> 3 & 7
	}
	return have&need == need
}

// check is allowed as an error. The caller holds mu.
func (fs *FS) check(n *node, user string, need p9.Mode) error {
	if !fs.allowed(n, user, need) {
		return ErrPerm
	}
	return nil
}

// checkOwner reports whether user may change n's mode, times or group:
// only its owner can, when CheckPerm is on. The caller holds mu.
func (fs *FS) checkOwner(n *node, user string) error {
	if fs.perm && user != n.uid {
		return ErrNotOwner
	}
	return nil
}

// checkNewNode reports whether one more node fits under MaxFiles. The
// caller holds mu.
func (fs *FS) checkNewNode() error {
	if fs.maxFiles > 0 && fs.files >= fs.maxFiles {
		return ErrTooMany
	}
	return nil
}

// checkLen reports whether n's data can become size bytes long under
// MaxBytes. The caller holds mu.
func (fs *FS) checkLen(n *node, size int64) error {
	grow := size - int64(len(n.data))
	if grow > 0 && fs.maxBytes > 0 && fs.bytes+grow > fs.maxBytes {
		return ErrNoSpace
	}
	return nil
}

// setData replaces n's data with b and updates the byte count. Callers
// check growth with checkLen first. The caller holds mu.
func (fs *FS) setData(n *node, b []byte) {
	fs.bytes += int64(len(b)) - int64(len(n.data))
	n.data = b
}

// release frees an unlinked node once no fid has it open: its data no
// longer counts against MaxBytes, nor the node against MaxFiles.
// Unopened fids that still hold it can only stat it. The caller holds
// mu.
func (fs *FS) release(n *node) {
	if !n.unlinked || n.opens > 0 || n.released {
		return
	}
	n.released = true
	fs.setData(n, nil)
	fs.files--
}

// Attach returns the root directory, acting as the user that Identity
// chooses (by default the uname given), with the Access that
// Options.Access chooses. The aname is ignored.
func (fs *FS) Attach(ctx context.Context, uname, aname string) (server.File, error) {
	user := uname
	if fs.identity != nil {
		var err error
		if user, err = fs.identity(ctx, uname, aname); err != nil {
			return nil, err
		}
	}
	if user == "" {
		user = "none"
	}
	access := FullAccess
	if fs.access != nil {
		access = fs.access(ctx)
	}
	return &file{fs: fs, n: fs.root, user: user, access: access}, nil
}

// maxFileSize bounds a file's length so that offset arithmetic cannot
// overflow. Memory limits proper are a separate, much lower bound.
const maxFileSize = 1 << 50

// permBits are the mode bits a node stores; DMDIR and DMSYMLINK are
// implied by its kind instead.
const permBits = p9.DMPerm | p9.DMAPPEND | p9.DMEXCL | p9.DMTMP

// node is one file, directory or symlink in the tree.
type node struct {
	name           string
	uid, gid, muid string
	qid            p9.Qid
	perm           p9.Mode // permBits only
	mtime          uint32
	atime          atomic.Uint32 // updated by reads, which hold mu only for reading

	data    []byte           // files
	symlink bool             // symlinks; target is the link text
	target  string           //
	kids    map[string]*node // directories (non-nil, possibly empty); nil otherwise

	parent   *node // nil for the root and for unlinked nodes
	unlinked bool  // removed or replaced; still reachable from open fids
	released bool  // unlinked and closed by every fid: no longer counted
	opens    int   // fids that have the node open
}

func (n *node) isDir() bool { return n.kids != nil }

// length is n's length as stat reports it.
func (n *node) length() int {
	switch {
	case n.isDir():
		return 0
	case n.symlink:
		return len(n.target)
	}
	return len(n.data)
}

// newNode makes a node under parent (nil for the root) and links it
// in. Callers check MaxFiles with checkNewNode first. The caller holds
// mu for writing, except in New.
func (fs *FS) newNode(name string, perm p9.Mode, uid, gid string, parent *node) *node {
	fs.nextPath++
	fs.files++
	now := fs.nowSecs()
	n := &node{
		name: name,
		uid:  uid, gid: gid, muid: uid,
		perm:   perm & permBits,
		mtime:  now,
		parent: parent,
	}
	n.atime.Store(now)
	if perm&p9.DMDIR != 0 {
		n.kids = make(map[string]*node)
	}
	n.qid = p9.Qid{Path: fs.nextPath}
	n.setQidType()
	if parent != nil {
		parent.kids[name] = n
	}
	return n
}

func (fs *FS) nowSecs() uint32 { return uint32(fs.now().Unix()) }

// setQidType derives the qid type from the node's kind and mode.
func (n *node) setQidType() {
	t := p9.QTFILE
	if n.isDir() {
		t |= p9.QTDIR
	}
	if n.symlink {
		t |= p9.QTSYMLINK
	}
	if n.perm&p9.DMAPPEND != 0 {
		t |= p9.QTAPPEND
	}
	if n.perm&p9.DMEXCL != 0 {
		t |= p9.QTEXCL
	}
	if n.perm&p9.DMTMP != 0 {
		t |= p9.QTTMP
	}
	n.qid.Type = t
}

// modified records a change to n's contents by user: a directory's
// entries or a file's data.
func (fs *FS) modified(n *node, user string) {
	now := fs.nowSecs()
	n.mtime = now
	n.atime.Store(now)
	n.muid = user
	n.qid.Version++
}

// unlink takes n out of its directory. Fids that have it open keep
// working; once none do, it is released.
func (fs *FS) unlink(n *node, user string) {
	p := n.parent
	delete(p.kids, n.name)
	fs.modified(p, user)
	n.parent = nil
	n.unlinked = true
	fs.release(n)
}

// stat returns n's directory entry. The caller holds mu.
func (n *node) stat() p9.Stat {
	mode := n.perm
	var length uint64
	switch {
	case n.isDir():
		mode |= p9.DMDIR
	case n.symlink:
		mode |= p9.DMSYMLINK
		length = uint64(len(n.target))
	default:
		length = uint64(len(n.data))
	}
	return p9.Stat{
		Qid:       n.qid,
		Mode:      mode,
		Atime:     n.atime.Load(),
		Mtime:     n.mtime,
		Length:    length,
		Name:      n.name,
		Uid:       n.uid,
		Gid:       n.gid,
		Muid:      n.muid,
		Extension: n.target,
	}
}

// list returns the entries of directory n sorted by name. The caller
// holds mu.
func (n *node) list() []p9.Stat {
	names := make([]string, 0, len(n.kids))
	for name := range n.kids {
		names = append(names, name)
	}
	slices.Sort(names)
	entries := make([]p9.Stat, len(names))
	for i, name := range names {
		entries[i] = n.kids[name].stat()
	}
	return entries
}

// validName reports whether name can name a directory entry.
func validName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\x00")
}

// writeAt returns b with p written at off, growing it (and zeroing any
// gap) as needed.
func writeAt(b []byte, off int64, p []byte) []byte {
	end := int(off) + len(p)
	b = setLen(b, max(end, len(b)))
	copy(b[off:], p)
	return b
}

// setLen returns b resized to n bytes. New bytes are zero, also when
// they reuse capacity left over from an earlier truncation; a large
// shrink gives memory back.
func setLen(b []byte, n int) []byte {
	switch {
	case n == 0:
		return nil
	case n <= len(b):
		if n < cap(b)/4 {
			return slices.Clone(b[:n])
		}
		return b[:n]
	case n <= cap(b):
		old := len(b)
		b = b[:n]
		clear(b[old:])
		return b
	default:
		nb := make([]byte, n, max(n, 2*cap(b)))
		copy(nb, b)
		return nb
	}
}
