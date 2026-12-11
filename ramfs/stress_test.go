package ramfs

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/server"
)

// The stress tests run many goroutines over a small shared tree, so
// that operations collide: the same names are created, renamed over
// and removed by several goroutines at once. They check that nothing
// panics or races (run them with -race), that every error is one the
// filesystem defines, and that the tree is consistent afterwards.

var (
	stressDirs  = []string{"", "d0", "d1", "d0/e"}
	stressNames = []string{"a", "b", "c", "d", "e"}
)

// stressIters is how many operations each goroutine runs.
func stressIters() int {
	if testing.Short() {
		return 300
	}
	return 3000
}

// minHits is how many times each kind of operation must succeed in a
// stress run of steps steps: about 1 in 400 overall (each kind is
// tried about 1 in 10 times, and most fail on purpose), or just once
// for -short runs, which are too small to expect more.
func minHits(steps int) int {
	if testing.Short() {
		return 1
	}
	return steps / 400
}

// fsOps is what a stress worker needs from a connection to the
// filesystem: walking from the root, as a server.File or over 9P.
type fsOps interface {
	walk(path []string) (server.File, error)
}

// stressWorker runs random operations, keeping some fids open between
// them, and returns the first unexpected error.
type stressWorker struct {
	rng  *rand.Rand
	ops  fsOps
	open []server.File
	hits [10]int // operations that succeeded, by kind
}

func (w *stressWorker) pick(s []string) string { return s[w.rng.IntN(len(s))] }

func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// expected reports whether err is a normal outcome of colliding
// operations: nil, EOF, or one of the filesystem's own errors.
func expected(err error) bool {
	var e *Error
	return err == nil || err == io.EOF || errors.As(err, &e)
}

func (w *stressWorker) step() error {
	dir := splitPath(w.pick(stressDirs))
	name := w.pick(stressNames)
	path := append(slices.Clone(dir), name)

	op := w.rng.IntN(10)
	hit := func(err error) error {
		if err == nil {
			w.hits[op]++
		}
		return check(err)
	}
	switch op {
	case 0, 1: // create a file, sometimes ORCLOSE or exclusive, and keep it open
		d, err := w.ops.walk(dir)
		if err != nil {
			return check(err)
		}
		perm := p9.Mode(0o644)
		if w.rng.IntN(4) == 0 {
			perm |= p9.DMEXCL
		}
		mode := p9.ORDWR
		if w.rng.IntN(4) == 0 {
			mode |= p9.ORCLOSE
		}
		f, err := d.Create(ctx, name, perm, mode)
		if err != nil {
			d.Close()
			return check(err)
		}
		w.open = append(w.open, f)
		return hit(nil)
	case 2: // make a directory
		d, err := w.ops.walk(dir)
		if err != nil {
			return check(err)
		}
		f, err := d.Create(ctx, name, p9.DMDIR|0o755, p9.OREAD)
		if err != nil {
			d.Close()
			return check(err)
		}
		f.Close()
		return hit(nil)
	case 3: // open an existing file, maybe truncating, and keep it open
		f, err := w.ops.walk(path)
		if err != nil {
			return check(err)
		}
		mode := []p9.Mode{p9.OREAD, p9.ORDWR, p9.OWRITE | p9.OTRUNC}[w.rng.IntN(3)]
		if err := f.Open(ctx, mode); err != nil {
			f.Close()
			return check(err)
		}
		w.open = append(w.open, f)
		return hit(nil)
	case 4: // write or read through an open fid
		if len(w.open) == 0 {
			return nil
		}
		f := w.open[w.rng.IntN(len(w.open))]
		buf := make([]byte, w.rng.IntN(64))
		off := int64(w.rng.IntN(256))
		var err error
		if w.rng.IntN(2) == 0 {
			_, err = f.Write(ctx, off, buf)
		} else {
			_, err = f.Read(ctx, off, buf)
		}
		return hit(err)
	case 5: // rename within the directory, maybe over another entry
		f, err := w.ops.walk(path)
		if err != nil {
			return check(err)
		}
		defer f.Close()
		st := nulldirStat()
		st.Name = w.pick(stressNames)
		return hit(f.WStat(ctx, st))
	case 6: // truncate or extend with wstat
		f, err := w.ops.walk(path)
		if err != nil {
			return check(err)
		}
		defer f.Close()
		st := nulldirStat()
		st.Length = uint64(w.rng.IntN(300))
		return hit(f.WStat(ctx, st))
	case 7: // remove
		f, err := w.ops.walk(path)
		if err != nil {
			return check(err)
		}
		err = f.Remove(ctx)
		f.Close()
		return hit(err)
	case 8: // list a directory in small pages; a snapshot has no repeats
		d, err := w.ops.walk(dir)
		if err != nil {
			return check(err)
		}
		defer d.Close()
		if err := d.Open(ctx, p9.OREAD); err != nil {
			return check(err)
		}
		seen := map[string]bool{}
		var off int64
		buf := make([]byte, 80)
		for {
			n, err := d.Read(ctx, off, buf)
			if err != nil && err != io.EOF {
				return check(err)
			}
			if n == 0 {
				return hit(nil)
			}
			for b := buf[:n]; len(b) > 0; {
				if len(b) < 2 {
					return fmt.Errorf("listing %v: truncated entry", dir)
				}
				size := 2 + (int(b[0]) | int(b[1])<<8)
				if size > len(b) {
					return fmt.Errorf("listing %v: truncated entry", dir)
				}
				st, err := p9.UnmarshalStat(b[:size])
				if err != nil {
					return fmt.Errorf("listing %v: bad entry: %v", dir, err)
				}
				rest := b[size:]
				if seen[st.Name] {
					return fmt.Errorf("listing %v: %s twice in one snapshot", dir, st.Name)
				}
				seen[st.Name] = true
				b = rest
			}
			off += int64(n)
		}
	case 9: // close a kept fid, or walk to .. and stat
		if len(w.open) > 0 && w.rng.IntN(2) == 0 {
			i := w.rng.IntN(len(w.open))
			w.open[i].Close()
			w.open = slices.Delete(w.open, i, i+1)
			return hit(nil)
		}
		f, err := w.ops.walk(append(slices.Clone(dir), ".."))
		if err != nil {
			return check(err)
		}
		defer f.Close()
		_, err = f.Stat(ctx)
		return hit(err)
	}
	return nil
}

func check(err error) error {
	if expected(err) {
		return nil
	}
	return fmt.Errorf("unexpected error %T: %v", err, err)
}

func (w *stressWorker) closeAll() {
	for _, f := range w.open {
		f.Close()
	}
	w.open = nil
}

// directOps walks a ramfs from an attached root, in process.
type directOps struct{ root server.File }

func (d directOps) walk(path []string) (server.File, error) {
	cur, err := d.root.(server.Cloner).Clone(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range path {
		next, err := cur.Walk(ctx, name)
		cur.Close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// runStress runs workers goroutines of stressIters steps each, seeded
// from seed, and fails the test on the first unexpected error.
func runStress(t *testing.T, seed uint64, workers int, ops func(i int) fsOps) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	ws := make([]*stressWorker, workers)
	for i := range workers {
		w := &stressWorker{rng: rand.New(rand.NewPCG(seed, uint64(i))), ops: ops(i)}
		ws[i] = w
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer w.closeAll()
			for range stressIters() {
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
	// Every kind of operation must have succeeded often, or the test
	// is not exercising what it claims to.
	var hits [10]int
	for _, w := range ws {
		for op, n := range w.hits {
			hits[op] += n
		}
	}
	for op, n := range hits {
		if n < minHits(workers*stressIters()) {
			t.Errorf("operation %d succeeded only %d times", op, n)
		}
	}
	t.Logf("successful operations by kind: %v", hits)
}

// checkTree verifies the tree's invariants once every fid is closed:
// links agree in both directions, qid paths are unique, nothing is
// open, nothing unlinked is still counted, and the usage counters
// equal what the tree holds.
func checkTree(t *testing.T, fs *FS) {
	t.Helper()
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	var bytes int64
	var files int
	paths := map[uint64]string{}
	var visit func(n *node, where string)
	visit = func(n *node, where string) {
		if prev, ok := paths[n.qid.Path]; ok {
			t.Errorf("%s and %s share qid path %d", prev, where, n.qid.Path)
		}
		paths[n.qid.Path] = where
		if n.opens != 0 {
			t.Errorf("%s: %d opens after every fid was closed", where, n.opens)
		}
		if n.unlinked {
			t.Errorf("%s: unlinked but still in its directory", where)
		}
		if n != fs.root {
			files++
		}
		bytes += int64(len(n.data))
		for name, kid := range n.kids {
			if kid.name != name || kid.parent != n {
				t.Errorf("%s/%s: name %q, parent link wrong: %v", where, name, kid.name, kid.parent != n)
			}
			visit(kid, where+"/"+name)
		}
	}
	visit(fs.root, "")
	if bytes != fs.bytes || files != fs.files {
		t.Errorf("usage counters say %d bytes, %d files; the tree holds %d, %d", fs.bytes, fs.files, bytes, files)
	}
	if fs.maxBytes > 0 && fs.bytes > fs.maxBytes || fs.maxFiles > 0 && fs.files > fs.maxFiles {
		t.Errorf("usage %d bytes, %d files is over the limits %d, %d", fs.bytes, fs.files, fs.maxBytes, fs.maxFiles)
	}
}

func TestStress(t *testing.T) {
	for _, o := range []Options{
		{},
		{MaxBytes: 2000, MaxFiles: 12},
		{CheckPerm: true, Owner: "u"},
	} {
		t.Run(fmt.Sprintf("%+v", o), func(t *testing.T) {
			seed := rand.Uint64()
			fs := New(o)
			runStress(t, seed, 8, func(int) fsOps { return directOps{attach(t, fs, "u")} })
			checkTree(t, fs)
			if t.Failed() {
				t.Logf("seed %d", seed)
			}
		})
	}
}
