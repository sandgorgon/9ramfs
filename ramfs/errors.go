package ramfs

import "syscall"

// Error is an error from the filesystem. Its message is what a client
// sees in the Rerror; Errno classifies it, so errors.Is(err,
// fs.ErrNotExist) and errors.Is(err, syscall.ENOENT) both work, and a
// server that speaks 9P2000.u can send the errno along with the
// message.
type Error struct {
	Msg   string
	Errno syscall.Errno
}

func (e *Error) Error() string { return e.Msg }

// Unwrap returns the errno, so errors.Is sees through to it.
func (e *Error) Unwrap() error { return e.Errno }

// The errors the filesystem returns. Messages follow Plan 9's terse
// style.
var (
	ErrNotExist   = &Error{"file does not exist", syscall.ENOENT}
	ErrExist      = &Error{"file already exists", syscall.EEXIST}
	ErrNotEmpty   = &Error{"directory not empty", syscall.ENOTEMPTY}
	ErrNotDir     = &Error{"not a directory", syscall.ENOTDIR}
	ErrIsDir      = &Error{"is a directory", syscall.EISDIR}
	ErrBadName    = &Error{"bad file name", syscall.EINVAL}
	ErrRoot       = &Error{"cannot remove or rename the root", syscall.EPERM}
	ErrOpen       = &Error{"fid is open", syscall.EBADF}
	ErrNotOpen    = &Error{"fid not open", syscall.EBADF}
	ErrNotReader  = &Error{"fid not open for reading", syscall.EBADF}
	ErrNotWriter  = &Error{"fid not open for writing", syscall.EBADF}
	ErrBadMode    = &Error{"bad open mode", syscall.EINVAL}
	ErrSymlink    = &Error{"cannot open a symlink", syscall.EINVAL}
	ErrLocked     = &Error{"exclusive file already open", syscall.EBUSY}
	ErrBadOffset  = &Error{"bad offset", syscall.EINVAL}
	ErrTooBig     = &Error{"file too large", syscall.EFBIG}
	ErrDirSeek    = &Error{"bad offset in directory read", syscall.EINVAL}
	ErrDirBuffer  = &Error{"read count too small for a directory entry", syscall.EINVAL}
	ErrWstatField = &Error{"wstat cannot change this field", syscall.EPERM}
	ErrDirMode    = &Error{"cannot change a file into a directory or back", syscall.EINVAL}
	ErrDirLength  = &Error{"cannot set the length of a directory", syscall.EISDIR}
	ErrPerm       = &Error{"permission denied", syscall.EACCES}
	ErrAccess     = &Error{"not allowed with this connection's access", syscall.EACCES}
	ErrNotOwner   = &Error{"not the owner", syscall.EPERM}
	ErrNoSpace    = &Error{"file system full", syscall.ENOSPC}
	ErrTooMany    = &Error{"too many files", syscall.ENOSPC}
)
