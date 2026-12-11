package ramfs

import (
	"fmt"
	iofs "io/fs"
	"path"

	p9 "github.com/sandgorgon/9p"
)

// Seed copies the tree in src into the filesystem's root: directories,
// regular files and symlinks, keeping their permission bits and
// modification times. The copies are owned by the root's owner. Other
// kinds of file (devices, sockets, pipes) are skipped and reported in
// the returned list. A name that already exists in the filesystem is an
// error, and so is going over the limits in Options.
//
// Symlinks are copied as links (with fs.ReadLink), never followed, so
// src should implement fs.ReadLinkFS, as os.DirFS does; otherwise each
// symlink is skipped.
//
// Seed is meant for startup, before the filesystem is served, but it is
// safe to call at any time.
func (fs *FS) Seed(src iofs.FS) (skipped []string, err error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	owner := fs.root.uid
	dirs := map[string]*node{".": fs.root}

	err = iofs.WalkDir(src, ".", func(name string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		parent := dirs[path.Dir(name)]
		base := path.Base(name)
		if _, ok := parent.kids[base]; ok {
			return fmt.Errorf("ramfs: seed %s: %w", name, ErrExist)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if t := info.Mode().Type(); t == iofs.ModeDir || t == 0 || t == iofs.ModeSymlink {
			if err := fs.checkNewNode(); err != nil {
				return fmt.Errorf("ramfs: seed %s: %w", name, err)
			}
		}
		perm := p9.Mode(info.Mode().Perm())
		var n *node
		switch info.Mode().Type() {
		case iofs.ModeDir:
			n = fs.newNode(base, p9.DMDIR|perm, owner, parent.gid, parent)
			dirs[name] = n
		case 0:
			data, err := iofs.ReadFile(src, name)
			if err != nil {
				return err
			}
			if fs.maxBytes > 0 && fs.bytes+int64(len(data)) > fs.maxBytes {
				return fmt.Errorf("ramfs: seed %s: %w", name, ErrNoSpace)
			}
			n = fs.newNode(base, perm, owner, parent.gid, parent)
			fs.setData(n, data)
		case iofs.ModeSymlink:
			if _, ok := src.(iofs.ReadLinkFS); !ok {
				skipped = append(skipped, name)
				return nil
			}
			target, err := iofs.ReadLink(src, name)
			if err != nil {
				return err
			}
			n = fs.newNode(base, 0o777, owner, parent.gid, parent)
			n.symlink, n.target = true, target
			n.setQidType()
		default:
			skipped = append(skipped, name)
			return nil
		}
		mtime := uint32(info.ModTime().Unix())
		n.mtime = mtime
		n.atime.Store(mtime)
		return nil
	})
	return skipped, err
}

// Stats describes what the tree holds.
type Stats struct {
	Files int   // regular files and symlinks
	Dirs  int   // directories, including the root
	Bytes int64 // file data
}

// Stats counts what is reachable from the root. Files that were
// removed while still open are not counted.
func (fs *FS) Stats() Stats {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	var s Stats
	var count func(n *node)
	count = func(n *node) {
		if !n.isDir() {
			s.Files++
			s.Bytes += int64(len(n.data))
			return
		}
		s.Dirs++
		for _, kid := range n.kids {
			count(kid)
		}
	}
	count(fs.root)
	return s
}
