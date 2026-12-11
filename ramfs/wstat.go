package ramfs

import (
	"context"

	p9 "github.com/sandgorgon/9p"
)

// The 9P2000 "don't touch" values for wstat's numeric fields. String
// fields use the empty string.
const (
	keepType   = ^uint16(0)
	keepDev    = ^uint32(0)
	keepMode   = p9.Mode(^uint32(0))
	keepTime   = ^uint32(0)
	keepLength = ^uint64(0)
)

// WStat changes the fields of st that are not "don't touch" values.
// Either every change is made or, if any is invalid, none is.
//
//   - Name renames within the directory. An existing entry of that name
//     is replaced: a file over a file, or a directory over an empty
//     directory. A replaced file that is open stays readable through
//     its fids.
//   - Mode changes the permission bits and DMAPPEND/DMEXCL/DMTMP. It
//     cannot turn a file into a directory or back; the DMSYMLINK bit is
//     ignored.
//   - Length truncates or extends a file (new bytes are zero). A
//     directory only accepts 0, which changes nothing.
//   - Mtime and Atime set those times. Setting atime is an extension:
//     Plan 9 forbids it, but it costs nothing and lets a copy keep its
//     times.
//   - Gid changes the group.
//
// A wstat needs FullAccess, even one that changes nothing. With
// CheckPerm, renaming needs write permission in the directory,
// changing the length needs write permission on the file, and only the
// owner can change the mode, the times or the group.
//
// Type, Dev, Qid, Uid and Muid cannot be changed, but a value equal to
// the current one is accepted as no change, so a client can send back
// a stat it read with only some fields edited. Zero values for Type,
// Dev and Qid are also taken as no change: 9sh's mv sends a Go zero
// Stat with only the "don't touch" fields it knows about set, and other
// servers accept that.
//
// A wstat with every field "don't touch" succeeds and changes nothing:
// it is the 9P2000 way to ask for a sync.
func (f *file) WStat(ctx context.Context, st p9.Stat) error {
	if err := f.needAccess(FullAccess); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	n := f.n
	if n.unlinked {
		return ErrNotExist
	}

	// Validate everything first.
	allOnes := p9.Qid{Type: p9.QidType(^uint8(0)), Version: ^uint32(0), Path: ^uint64(0)}
	qidKept := st.Qid == allOnes || st.Qid == p9.Qid{} || st.Qid.Path == n.qid.Path
	switch {
	case st.Type != keepType && st.Type != 0,
		st.Dev != keepDev && st.Dev != 0,
		!qidKept,
		st.Uid != "" && st.Uid != n.uid,
		st.Muid != "" && st.Muid != n.muid:
		return ErrWstatField
	}
	if st.Mode != keepMode && (st.Mode&p9.DMDIR != 0) != n.isDir() {
		return ErrDirMode
	}
	if st.Length != keepLength {
		switch {
		case n.isDir() && st.Length != 0:
			return ErrDirLength
		case n.symlink && st.Length != uint64(len(n.target)):
			return ErrWstatField
		case st.Length > maxFileSize:
			return ErrTooBig
		}
		if !n.isDir() && !n.symlink {
			if err := f.fs.checkLen(n, int64(st.Length)); err != nil {
				return err
			}
		}
	}
	rename := st.Name != "" && st.Name != n.name
	var replaced *node
	if rename {
		var err error
		if replaced, err = checkRename(f.fs, n, st.Name); err != nil {
			return err
		}
		if err := f.fs.check(n.parent, f.user, permWrite); err != nil {
			return err
		}
	}
	if st.Length != keepLength && st.Length != uint64(n.length()) {
		if err := f.fs.check(n, f.user, permWrite); err != nil {
			return err
		}
	}
	if st.Mode != keepMode && st.Mode&permBits != n.perm ||
		st.Mtime != keepTime && st.Mtime != n.mtime ||
		st.Atime != keepTime && st.Atime != n.atime.Load() ||
		st.Gid != "" && st.Gid != n.gid {
		if err := f.fs.checkOwner(n, f.user); err != nil {
			return err
		}
	}

	// Apply.
	if rename {
		dir := n.parent
		if replaced != nil {
			f.fs.unlink(replaced, f.user)
		}
		delete(dir.kids, n.name)
		n.name = st.Name
		dir.kids[n.name] = n
		f.fs.modified(dir, f.user)
	}
	if st.Mode != keepMode {
		n.perm = st.Mode & permBits
		n.setQidType()
	}
	if st.Length != keepLength && !n.isDir() && !n.symlink && st.Length != uint64(len(n.data)) {
		f.fs.setData(n, setLen(n.data, int(st.Length)))
		f.fs.modified(n, f.user)
	}
	if st.Mtime != keepTime {
		n.mtime = st.Mtime
	}
	if st.Atime != keepTime {
		n.atime.Store(st.Atime)
	}
	if st.Gid != "" {
		n.gid = st.Gid
	}
	return nil
}

// checkRename reports whether n can be renamed to name in its
// directory, and returns the entry the rename would replace, if any.
// The caller holds mu.
func checkRename(fs *FS, n *node, name string) (*node, error) {
	if n == fs.root {
		return nil, ErrRoot
	}
	if !validName(name) {
		return nil, ErrBadName
	}
	old, ok := n.parent.kids[name]
	if !ok {
		return nil, nil
	}
	switch {
	case old.isDir() && n.isDir():
		if len(old.kids) > 0 {
			return nil, ErrNotEmpty
		}
	case old.isDir():
		return nil, ErrIsDir
	case n.isDir():
		return nil, ErrNotDir
	}
	return old, nil
}
