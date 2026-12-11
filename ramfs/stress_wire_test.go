package ramfs

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
	"github.com/sandgorgon/9p/server"
)

// ownErrors maps the text of every error the filesystem defines to its
// errno: over the wire, an Rerror must carry one of them, with its
// errno, and nothing else (an untyped error from deeper down would
// reach clients without errno).
func ownErrors() map[string]syscall.Errno {
	m := map[string]syscall.Errno{}
	for _, e := range []*Error{
		ErrNotExist, ErrExist, ErrNotEmpty, ErrNotDir, ErrIsDir, ErrBadName,
		ErrRoot, ErrOpen, ErrNotOpen, ErrNotReader, ErrNotWriter, ErrBadMode,
		ErrSymlink, ErrLocked, ErrBadOffset, ErrTooBig, ErrDirSeek,
		ErrDirBuffer, ErrWstatField, ErrDirMode, ErrDirLength, ErrPerm, ErrAccess,
		ErrNotOwner, ErrNoSpace, ErrTooMany,
	} {
		m[e.Msg] = e.Errno
	}
	return m
}

// TestOwnErrorsIsComplete keeps ownErrors in step with errors.go: it
// counts the errors defined there.
func TestOwnErrorsIsComplete(t *testing.T) {
	src, err := os.ReadFile("errors.go")
	if err != nil {
		t.Fatal(err)
	}
	defined := strings.Count(string(src), "= &Error{")
	if got := len(ownErrors()); got != defined {
		t.Errorf("ownErrors lists %d errors; errors.go defines %d", got, defined)
	}
}

// wireConn is one client connection to a ramfs served over net.Pipe.
type wireConn struct {
	c    *client.Client
	root *client.Fid
	done chan struct{} // closed when the server has finished with it
}

func dialWire(fs *FS) (*wireConn, error) {
	cc, sc := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sc.Close()
		(&server.Server{FS: fs}).ServeConn(sc)
	}()
	c, err := client.NewClient(cc, client.WithUnixExtensions())
	if err != nil {
		return nil, err
	}
	root, err := c.Attach("u", "")
	if err != nil {
		c.Close()
		return nil, err
	}
	return &wireConn{c: c, root: root, done: done}, nil
}

// wireWorker is stressWorker's counterpart over 9P: it also hangs up
// now and then while holding open files, which the server must clean
// up (closing fids, ORCLOSE, DMEXCL, unlinked-open files).
type wireWorker struct {
	rng   *rand.Rand
	fs    *FS
	conn  *wireConn
	open  []*client.File
	conns []*wireConn // every connection made, to wait for at the end
	own   map[string]syscall.Errno
	hits  [8]int
}

func (w *wireWorker) pick(s []string) string { return s[w.rng.IntN(len(s))] }

// check accepts nil, EOF and an Rerror that carries one of the
// filesystem's own messages with that error's errno.
func (w *wireWorker) check(err error) error {
	var rerr *p9.RerrorFcall
	switch {
	case err == nil, errors.Is(err, io.EOF):
		return nil
	case errors.As(err, &rerr):
		errno, ok := w.own[rerr.Ename]
		if ok && rerr.Errno == p9.ErrnoToWire(errno) && errors.Is(err, errno) {
			return nil
		}
		if ok {
			return fmt.Errorf("%q arrived with errno %d, want %d (%v)", rerr.Ename, rerr.Errno, p9.ErrnoToWire(errno), errno)
		}
	}
	return fmt.Errorf("unexpected error %T: %v", err, err)
}

func (w *wireWorker) hit(op int, err error) error {
	if err == nil {
		w.hits[op]++
	}
	return w.check(err)
}

func (w *wireWorker) redial() error {
	conn, err := dialWire(w.fs)
	if err != nil {
		return err
	}
	w.conn = conn
	w.conns = append(w.conns, conn)
	return nil
}

func (w *wireWorker) step() error {
	dir := w.pick(stressDirs)
	path := "/" + strings.TrimPrefix(dir+"/"+w.pick(stressNames), "/")
	c := w.conn.c

	switch op := w.rng.IntN(8); op {
	case 0: // create a file and keep it open
		perm := p9.Mode(0o644)
		if w.rng.IntN(4) == 0 {
			perm |= p9.DMEXCL
		}
		mode := p9.ORDWR
		if w.rng.IntN(4) == 0 {
			mode |= p9.ORCLOSE
		}
		f, err := c.Create(path, perm, mode)
		if err == nil {
			w.open = append(w.open, f)
		}
		return w.hit(op, err)
	case 1: // make a directory, or open an existing file and keep it
		if w.rng.IntN(2) == 0 {
			f, err := c.Create(path, p9.DMDIR|0o755, p9.OREAD)
			if err == nil {
				f.Close()
			}
			return w.hit(op, err)
		}
		f, err := c.Open(path, []p9.Mode{p9.OREAD, p9.ORDWR, p9.OWRITE | p9.OTRUNC}[w.rng.IntN(3)])
		if err == nil {
			w.open = append(w.open, f)
		}
		return w.hit(op, err)
	case 2: // write or read a kept file
		if len(w.open) == 0 {
			return nil
		}
		f := w.open[w.rng.IntN(len(w.open))]
		buf := make([]byte, 1+w.rng.IntN(64))
		off := int64(w.rng.IntN(256))
		var err error
		if w.rng.IntN(2) == 0 {
			_, err = f.WriteAt(buf, off)
		} else {
			_, err = f.ReadAt(buf, off)
		}
		return w.hit(op, err)
	case 3: // rename or resize
		fid, err := w.conn.root.Walk(splitPath(strings.TrimPrefix(path, "/"))...)
		if err != nil {
			return w.check(err)
		}
		defer fid.Clunk()
		st := nulldirStat()
		if w.rng.IntN(2) == 0 {
			st.Name = w.pick(stressNames)
		} else {
			st.Length = uint64(w.rng.IntN(300))
		}
		return w.hit(op, fid.WStat(st))
	case 4: // remove
		fid, err := w.conn.root.Walk(splitPath(strings.TrimPrefix(path, "/"))...)
		if err != nil {
			return w.check(err)
		}
		return w.hit(op, fid.Remove())
	case 5: // list a directory; no name twice
		f, err := c.Open("/"+dir, p9.OREAD)
		if err != nil {
			return w.check(err)
		}
		defer f.Close()
		entries, err := f.ReadDir()
		names := map[string]bool{}
		for _, e := range entries {
			if names[e.Name] {
				return fmt.Errorf("listing /%s: %s twice", dir, e.Name)
			}
			names[e.Name] = true
		}
		return w.hit(op, err)
	case 6: // close a kept file
		if len(w.open) == 0 {
			return nil
		}
		i := w.rng.IntN(len(w.open))
		w.open[i].Close()
		w.open = slices.Delete(w.open, i, i+1)
		return w.hit(op, nil)
	case 7: // now and then, hang up holding whatever is open
		if w.rng.IntN(10) != 0 {
			return nil
		}
		w.conn.c.Close()
		w.open = nil
		w.hits[op]++
		return w.redial()
	}
	return nil
}

func TestStressOverTheWire(t *testing.T) {
	for _, o := range []Options{{}, {MaxBytes: 2000, MaxFiles: 12}} {
		t.Run(fmt.Sprintf("MaxBytes=%d,MaxFiles=%d", o.MaxBytes, o.MaxFiles), func(t *testing.T) {
			seed := rand.Uint64()
			fs := New(o)
			own := ownErrors()
			const workers = 6
			ws := make([]*wireWorker, workers)
			for i := range ws {
				ws[i] = &wireWorker{rng: rand.New(rand.NewPCG(seed, uint64(i))), fs: fs, own: own}
				if err := ws[i].redial(); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			errs := make(chan error, workers)
			iters := stressIters() / 3
			for i, w := range ws {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range iters {
						if err := w.step(); err != nil {
							errs <- fmt.Errorf("worker %d (seed %d): %w", i, seed, err)
							return
						}
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}

			// Hang up every connection, with whatever it holds, and
			// wait for the server to finish each one.
			var hits [8]int
			for _, w := range ws {
				w.conn.c.Close()
				for _, conn := range w.conns {
					select {
					case <-conn.done:
					case <-time.After(10 * time.Second):
						t.Fatal("server did not finish with a connection")
					}
				}
				for op, n := range w.hits {
					hits[op] += n
				}
			}
			for op, n := range hits {
				if n < minHits(workers*iters) {
					t.Errorf("operation %d succeeded only %d times", op, n)
				}
			}
			t.Logf("successful operations by kind: %v", hits)
			checkTree(t, fs)
			if t.Failed() {
				t.Logf("seed %d", seed)
			}
		})
	}
}
