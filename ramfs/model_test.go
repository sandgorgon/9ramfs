package ramfs

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/server"
)

// The model test drives ramfs and a deliberately simple model of its
// semantics with the same sequence of operations, and compares every
// result: which error (by identity), what a read returns, what stat
// says, and at the end the whole tree and the usage counters.
//
// The model has no locks, times, users, qids or snapshots. Where it
// and ramfs disagree, one of them is wrong; the model is small enough
// to check by eye against the 9P manual and the package doc.

// mnode is a file or directory in the model.
type mnode struct {
	name     string
	dir      bool
	kids     map[string]*mnode
	data     []byte
	perm     p9.Mode // permBits only
	parent   *mnode
	unlinked bool
	released bool
	opens    int
}

type model struct {
	root     *mnode
	bytes    int64
	files    int
	maxBytes int64
	maxFiles int
}

func newModel(maxBytes int64, maxFiles int) *model {
	return &model{
		root:     &mnode{name: "/", dir: true, kids: map[string]*mnode{}, perm: 0o755},
		maxBytes: maxBytes,
		maxFiles: maxFiles,
	}
}

func (m *model) release(n *mnode) {
	if n.unlinked && n.opens == 0 && !n.released {
		n.released = true
		m.bytes -= int64(len(n.data))
		n.data = nil
		m.files--
	}
}

func (m *model) unlink(n *mnode) {
	delete(n.parent.kids, n.name)
	n.parent = nil
	n.unlinked = true
	m.release(n)
}

// setLen changes n's length to size, zero-filling, under MaxBytes.
func (m *model) setLen(n *mnode, size int) error {
	grow := int64(size - len(n.data))
	if grow > 0 && m.maxBytes > 0 && m.bytes+grow > m.maxBytes {
		return ErrNoSpace
	}
	m.bytes += grow
	if size <= len(n.data) {
		n.data = slices.Clone(n.data[:size])
	} else {
		n.data = append(slices.Clone(n.data), make([]byte, size-len(n.data))...)
	}
	return nil
}

// mhandle is a fid in the model.
type mhandle struct {
	n    *mnode
	open bool
	mode p9.Mode
}

func (m *model) close(h *mhandle) {
	if h == nil || !h.open {
		return
	}
	h.open = false
	n := h.n
	n.opens--
	if h.mode&p9.ORCLOSE != 0 && n.parent != nil && !(n.dir && len(n.kids) > 0) {
		m.unlink(n)
	}
	m.release(n)
}

// slot pairs a ramfs fid with the model's.
type slot struct {
	f server.File
	h *mhandle
}

// harness runs one sequence of operations against both.
type harness struct {
	t     *testing.T
	fs    *FS
	m     *model
	root  server.File
	slots [4]slot
	log   []string       // the operations so far, for the failure report
	seen  map[string]int // notable outcomes, to check the test reaches them
}

func newHarness(t *testing.T, maxBytes int64, maxFiles int) *harness {
	fs := New(Options{MaxBytes: maxBytes, MaxFiles: maxFiles})
	root, err := fs.Attach(ctx, "u", "")
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, fs: fs, m: newModel(maxBytes, maxFiles), root: root, seen: map[string]int{}}
}

func (h *harness) fail(format string, args ...any) {
	h.t.Helper()
	h.t.Fatalf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(h.log, "\n  "))
}

// sameErr checks that ramfs returned the error the model expects.
func (h *harness) sameErr(got, want error) {
	h.t.Helper()
	if want == nil && got == nil || want != nil && errors.Is(got, want) {
		if want != nil {
			h.seen[want.Error()]++
		}
		return
	}
	h.fail("ramfs: %v; model: %v", got, want)
}

// The choices are weighted by repetition: mostly valid names, and the
// root as often as any other path, so that sequences build a tree
// instead of mostly walking to names that do not exist.
var (
	modelNames = []string{"a", "b", "c", "a", "b", "c", "a", "b", "", ".."}
	modelPaths = [][]string{nil, nil, nil, {"a"}, {"b"}, {"c"}, {"a", "b"}, {"a", "c"}, {"b", "a"}}
	// modelOps maps a choice to an operation (see step), weighted.
	modelOps = []int{0, 0, 0, 1, 1, 1, 1, 2, 2, 3, 3, 4, 4, 4, 5, 5, 6, 7, 8}
)

// opReader turns fuzz input (or random bytes) into choices.
type opReader struct{ b []byte }

func (r *opReader) more() bool { return len(r.b) > 0 }

func (r *opReader) n(k int) int {
	if len(r.b) == 0 {
		return 0
	}
	v := int(r.b[0])
	r.b = r.b[1:]
	return v % k
}

func (h *harness) clunk(i int) {
	s := &h.slots[i]
	if s.f != nil {
		s.f.Close()
		orclose := s.h.open && s.h.mode&p9.ORCLOSE != 0 && s.h.n.parent != nil
		h.m.close(s.h)
		if orclose && s.h.n.unlinked {
			h.seen["ORCLOSE removed a file"]++
		}
	}
	*s = slot{}
}

// step runs one operation, chosen by r, on both.
func (h *harness) step(r *opReader) {
	h.t.Helper()
	i := r.n(len(h.slots))
	s := &h.slots[i]
	if s.f == nil {
		// An empty slot starts at the root.
		f, err := h.walkReal(nil)
		h.sameErr(err, nil)
		*s = slot{f: f, h: &mhandle{n: h.m.root}}
	}
	switch op := modelOps[r.n(len(modelOps))]; op {
	case 0: // walk the slot from the root
		path := modelPaths[r.n(len(modelPaths))]
		h.log = append(h.log, fmt.Sprintf("%d = walk %v", i, path))
		f, err := h.walkReal(path)
		n, merr := h.walkModel(path)
		h.sameErr(err, merr)
		if err == nil {
			// Like a walk to a new fid: the slot keeps its old fid
			// if the walk fails.
			h.clunk(i)
			h.slots[i] = slot{f: f, h: &mhandle{n: n}}
		}
	case 1: // create in the slot's directory
		name := modelNames[r.n(len(modelNames))]
		perm := []p9.Mode{0o644, 0o600, p9.DMDIR | 0o755, p9.DMDIR | 0o700, 0o644 | p9.DMEXCL, 0o644 | p9.DMAPPEND}[r.n(6)]
		mode := h.mode(r)
		h.log = append(h.log, fmt.Sprintf("%d = create %q perm %v mode %#o", i, name, perm, mode))
		if s.f == nil {
			return
		}
		f, err := s.f.Create(ctx, name, perm, mode)
		h.sameErr(err, h.createModel(s.h, name, perm, mode))
		if err == nil {
			h.seen["create"]++
			// Tcreate moves the fid to the new file, already open.
			s.f = f
			n := s.h.n.kids[name]
			s.h = &mhandle{n: n, open: true, mode: mode &^ p9.OTRUNC}
		}
	case 2: // open
		mode := h.mode(r)
		h.log = append(h.log, fmt.Sprintf("%d open %#o", i, mode))
		if s.f == nil {
			return
		}
		err := s.f.Open(ctx, mode)
		h.sameErr(err, h.openModel(s.h, mode))
		if err == nil {
			h.seen["open"]++
		}
	case 3: // read
		off, count := int64(r.n(40)), 1+r.n(40)
		h.log = append(h.log, fmt.Sprintf("%d read %d @%d", i, count, off))
		if s.f == nil {
			return
		}
		h.read(s, off, count)
	case 4: // write
		off, data := int64(r.n(40)), make([]byte, r.n(30))
		for j := range data {
			data[j] = byte('A' + r.n(26))
		}
		h.log = append(h.log, fmt.Sprintf("%d write %q @%d", i, data, off))
		if s.f == nil {
			return
		}
		n, err := s.f.Write(ctx, off, data)
		merr := h.writeModel(s.h, off, data)
		h.sameErr(err, merr)
		if err == nil && n != len(data) {
			h.fail("write returned %d, want %d", n, len(data))
		}
		if err == nil && len(data) > 0 {
			h.seen["write"]++
			if s.h.n.unlinked {
				h.seen["write to a removed open file"]++
			}
			if s.h.n.perm&p9.DMAPPEND != 0 {
				h.seen["append"]++
			}
		}
	case 5: // wstat: rename, length or mode
		st := nulldirStat()
		switch r.n(3) {
		case 0:
			st.Name = modelNames[r.n(len(modelNames))]
			if st.Name == "" {
				st.Name = "."
			}
		case 1:
			st.Length = uint64(r.n(50))
		case 2:
			st.Mode = []p9.Mode{0o600, 0o644, 0o644 | p9.DMAPPEND, 0o644 | p9.DMEXCL, p9.DMDIR | 0o700, p9.DMDIR | 0o755}[r.n(6)]
		}
		h.log = append(h.log, fmt.Sprintf("%d wstat name %q length %d mode %v", i, st.Name, int64(st.Length), st.Mode))
		if s.f == nil {
			return
		}
		over := st.Name != "" && st.Name != s.h.n.name && s.h.n.parent != nil && s.h.n.parent.kids[st.Name] != nil
		err := s.f.WStat(ctx, st)
		h.sameErr(err, h.wstatModel(s.h, st))
		if err == nil && st.Name != "" {
			h.seen["rename"]++
			if over {
				h.seen["rename over an entry"]++
			}
		}
	case 6: // remove; the fid is clunked whatever happens
		h.log = append(h.log, fmt.Sprintf("%d remove", i))
		if s.f == nil {
			return
		}
		err := s.f.Remove(ctx)
		h.sameErr(err, h.removeModel(s.h))
		if err == nil {
			h.seen["remove"]++
		}
		h.clunk(i)
	case 7: // clunk
		h.log = append(h.log, fmt.Sprintf("%d clunk", i))
		h.clunk(i)
	case 8: // stat
		h.log = append(h.log, fmt.Sprintf("%d stat", i))
		if s.f == nil {
			return
		}
		st, err := s.f.Stat(ctx)
		h.sameErr(err, nil)
		n := s.h.n
		want := n.perm
		var length uint64
		if n.dir {
			want |= p9.DMDIR
		} else {
			length = uint64(len(n.data))
		}
		if st.Name != n.name || st.Mode != want || st.Length != length {
			h.fail("stat = %s %v %d; model %s %v %d", st.Name, st.Mode, st.Length, n.name, want, length)
		}
	}
	h.checkUsage()
}

func (h *harness) mode(r *opReader) p9.Mode {
	mode := []p9.Mode{p9.OREAD, p9.OWRITE, p9.ORDWR, p9.OEXEC}[r.n(4)]
	if r.n(4) == 0 {
		mode |= p9.OTRUNC
	}
	if r.n(4) == 0 {
		mode |= p9.ORCLOSE
	}
	return mode
}

func (h *harness) checkUsage() {
	h.t.Helper()
	b, f := h.fs.Usage()
	if b != h.m.bytes || f != h.m.files {
		h.fail("usage: ramfs %d bytes, %d files; model %d, %d", b, f, h.m.bytes, h.m.files)
	}
}

func (h *harness) walkReal(path []string) (server.File, error) {
	cur, err := h.root.(server.Cloner).Clone(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range path {
		next, err := cur.Walk(ctx, name)
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func (h *harness) walkModel(path []string) (*mnode, error) {
	n := h.m.root
	for _, name := range path {
		switch {
		case !n.dir:
			return nil, ErrNotDir
		case n.kids[name] == nil:
			return nil, ErrNotExist
		}
		n = n.kids[name]
	}
	return n, nil
}

func (h *harness) createModel(hd *mhandle, name string, perm, mode p9.Mode) error {
	dir := hd.n
	switch {
	case perm&p9.DMDIR != 0 && (canWrite(mode) || mode&p9.OTRUNC != 0):
		return ErrIsDir
	case hd.open:
		return ErrOpen
	case !dir.dir:
		return ErrNotDir
	case dir.unlinked:
		return ErrNotExist
	case !validName(name):
		return ErrBadName
	case dir.kids[name] != nil:
		return ErrExist
	case h.m.maxFiles > 0 && h.m.files >= h.m.maxFiles:
		return ErrTooMany
	}
	if perm&p9.DMDIR != 0 {
		perm &= ^p9.Mode(0o777) | dir.perm&0o777
	} else {
		perm &= ^p9.Mode(0o666) | dir.perm&0o666
	}
	n := &mnode{name: name, dir: perm&p9.DMDIR != 0, perm: perm & permBits, parent: dir, opens: 1}
	if n.dir {
		n.kids = map[string]*mnode{}
	}
	dir.kids[name] = n
	h.m.files++
	return nil
}

func (h *harness) openModel(hd *mhandle, mode p9.Mode) error {
	n := hd.n
	others := n.opens
	if hd.open {
		others--
	}
	switch {
	case n.unlinked:
		return ErrNotExist
	case n.dir && (canWrite(mode) || mode&p9.OTRUNC != 0):
		return ErrIsDir
	case n.perm&p9.DMEXCL != 0 && others > 0:
		return ErrLocked
	}
	if mode&p9.OTRUNC != 0 {
		h.m.setLen(n, 0)
	}
	if hd.open {
		mode |= hd.mode & p9.ORCLOSE
	} else {
		n.opens++
	}
	hd.open, hd.mode = true, mode
	return nil
}

func (h *harness) writeModel(hd *mhandle, off int64, data []byte) error {
	switch {
	case !hd.open:
		return ErrNotOpen
	case !canWrite(hd.mode):
		return ErrNotWriter
	}
	n := hd.n
	if n.perm&p9.DMAPPEND != 0 {
		off = int64(len(n.data))
	}
	end := max(int(off)+len(data), len(n.data))
	if err := h.m.setLen(n, end); err != nil {
		return err
	}
	copy(n.data[off:], data)
	return nil
}

func (h *harness) read(s *slot, off int64, count int) {
	h.t.Helper()
	hd := s.h
	var want error
	switch {
	case !hd.open:
		want = ErrNotOpen
	case !canRead(hd.mode):
		want = ErrNotReader
	}
	if hd.n.dir && want == nil {
		// List the whole directory from offset 0 and compare names.
		buf := make([]byte, 8192)
		n, err := s.f.Read(ctx, 0, buf)
		if err != nil && err != io.EOF {
			h.fail("listing: %v", err)
		}
		var got []string
		for b := buf[:n]; len(b) > 0; {
			size := 2 + (int(b[0]) | int(b[1])<<8)
			st, err := p9.UnmarshalStat(b[:size])
			if err != nil {
				h.fail("listing: %v", err)
			}
			got = append(got, st.Name)
			b = b[size:]
		}
		if wantNames := slices.Sorted(maps.Keys(hd.n.kids)); !slices.Equal(got, wantNames) {
			h.fail("listing = %v; model %v", got, wantNames)
		}
		return
	}
	buf := make([]byte, count)
	n, err := s.f.Read(ctx, off, buf)
	if want != nil {
		h.sameErr(err, want)
		return
	}
	data := hd.n.data
	if off >= int64(len(data)) {
		if err != io.EOF || n != 0 {
			h.fail("read past the end = %d, %v; want 0, EOF", n, err)
		}
		return
	}
	wantData := data[off:min(int(off)+count, len(data))]
	if err != nil || string(buf[:n]) != string(wantData) {
		h.fail("read = %q, %v; model %q", buf[:n], err, wantData)
	}
	h.seen["read data"]++
}

func (h *harness) wstatModel(hd *mhandle, st p9.Stat) error {
	n := hd.n
	if n.unlinked {
		return ErrNotExist
	}
	if st.Mode != keepMode && (st.Mode&p9.DMDIR != 0) != n.dir {
		return ErrDirMode
	}
	if st.Length != keepLength {
		if n.dir && st.Length != 0 {
			return ErrDirLength
		}
		if !n.dir {
			grow := int64(st.Length) - int64(len(n.data))
			if grow > 0 && h.m.maxBytes > 0 && h.m.bytes+grow > h.m.maxBytes {
				return ErrNoSpace
			}
		}
	}
	rename := st.Name != "" && st.Name != n.name
	var replaced *mnode
	if rename {
		switch {
		case n == h.m.root:
			return ErrRoot
		case !validName(st.Name):
			return ErrBadName
		}
		if old := n.parent.kids[st.Name]; old != nil {
			switch {
			case old.dir && n.dir && len(old.kids) > 0:
				return ErrNotEmpty
			case old.dir && !n.dir:
				return ErrIsDir
			case !old.dir && n.dir:
				return ErrNotDir
			}
			replaced = old
		}
	}
	if rename {
		dir := n.parent
		if replaced != nil {
			h.m.unlink(replaced)
		}
		delete(dir.kids, n.name)
		n.name = st.Name
		dir.kids[n.name] = n
	}
	if st.Mode != keepMode {
		n.perm = st.Mode & permBits
	}
	if st.Length != keepLength && !n.dir {
		h.m.setLen(n, int(st.Length))
	}
	return nil
}

func (h *harness) removeModel(hd *mhandle) error {
	n := hd.n
	switch {
	case n == h.m.root:
		return ErrRoot
	case n.unlinked:
		return ErrNotExist
	case n.dir && len(n.kids) > 0:
		return ErrNotEmpty
	}
	h.m.unlink(n)
	return nil
}

// finish clunks every slot and compares the whole tree.
func (h *harness) finish() {
	h.t.Helper()
	for i := range h.slots {
		h.clunk(i)
	}
	h.log = append(h.log, "clunk all")
	h.checkUsage()
	h.fs.mu.RLock()
	defer h.fs.mu.RUnlock()
	var cmp func(real *node, m *mnode, where string)
	cmp = func(real *node, m *mnode, where string) {
		if real.isDir() != m.dir || string(real.data) != string(m.data) || real.perm != m.perm {
			h.fail("%s: ramfs dir=%v perm=%v %q; model dir=%v perm=%v %q",
				where, real.isDir(), real.perm, real.data, m.dir, m.perm, m.data)
		}
		got, want := slices.Sorted(maps.Keys(real.kids)), slices.Sorted(maps.Keys(m.kids))
		if !slices.Equal(got, want) {
			h.fail("%s: ramfs has %v; model %v", where, got, want)
		}
		for _, name := range got {
			cmp(real.kids[name], m.kids[name], where+"/"+name)
		}
	}
	cmp(h.fs.root, h.m.root, "")
}

// runModel runs the operations encoded in input; the first byte picks
// the limits.
func runModel(t *testing.T, input []byte) map[string]int {
	r := &opReader{b: input}
	limits := r.n(4)
	h := newHarness(t, []int64{0, 0, 60, 200}[limits], []int{0, 3, 0, 5}[limits])
	for steps := 0; r.more() && steps < 1000; steps++ {
		h.step(r)
	}
	h.finish()
	checkTree(t, h.fs)
	return h.seen
}

func FuzzModel(f *testing.F) {
	f.Add([]byte{0})
	f.Add([]byte{2, 0, 1, 1, 0, 1, 0, 1, 4, 0, 5, 5, 7, 1, 4, 9})
	f.Fuzz(func(t *testing.T, input []byte) { runModel(t, input) })
}

// TestModel runs many random sequences through the model test, so that
// a plain go test explores it without -fuzz. A failure names the seed.
func TestModel(t *testing.T) {
	runs := 3000
	if testing.Short() {
		runs = 300
	}
	seed := rand.Uint64()
	rng := rand.New(rand.NewPCG(seed, 0))
	seen := map[string]int{}
	steps := 0
	for i := range runs {
		input := make([]byte, 50+rng.IntN(1500))
		for j := range input {
			input[j] = byte(rng.Uint32())
		}
		ok := t.Run(fmt.Sprint(i), func(t *testing.T) {
			for k, v := range runModel(t, input) {
				seen[k] += v
			}
		})
		if !ok {
			t.Fatalf("seed %d, run %d; input %x", seed, i, input)
		}
		steps += len(input)
	}
	// The sequences must reach the cases that matter, or the test is
	// checking less than it seems to.
	for _, k := range []string{
		"create", "open", "write", "read data", "rename", "remove",
		"write to a removed open file", "append", "ORCLOSE removed a file",
		"rename over an entry",
		ErrLocked.Msg, ErrNoSpace.Msg, ErrTooMany.Msg, ErrNotEmpty.Msg,
		ErrExist.Msg, ErrIsDir.Msg, ErrNotDir.Msg,
	} {
		if seen[k] == 0 {
			t.Errorf("no sequence reached %q", k)
		}
	}
	t.Logf("%d runs, %d input bytes; outcomes: %v", runs, steps, seen)
}
