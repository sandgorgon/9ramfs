package e2e

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
	"github.com/sandgorgon/9vcs/fsx"
	"github.com/sandgorgon/9vcs/objstore/patches"
	"github.com/sandgorgon/9vcs/repo"
)

func me(t *testing.T) string {
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return strconv.Itoa(os.Getuid())
	}
	return u.Username
}

// TestFsxOverRamfs runs 9vcs's 9P storage backend (fsx.NewP9) directly
// against 9ramfs: the operations 9vcs builds repositories from.
func TestFsxOverRamfs(t *testing.T) {
	sock := startRamfs(t)
	c, err := client.Dial("unix", sock, client.WithUnixExtensions())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Attach("9vcs", ""); err != nil {
		t.Fatal(err)
	}
	f := fsx.NewP9(c, "")
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	read := func(p string) string {
		t.Helper()
		b, err := f.ReadFile(p)
		must(err, "read "+p)
		return string(b)
	}

	must(f.MkdirAll("a/b"), "MkdirAll")
	must(f.Put("a/b/obj", []byte("blob")), "Put")
	must(f.Put("a/b/obj", []byte("blob")), "Put again (same content-addressed name)")
	if got := read("a/b/obj"); got != "blob" {
		t.Errorf("a/b/obj = %q", got)
	}

	must(f.WriteAtomic("a/ref", []byte("v1")), "WriteAtomic v1")
	must(f.WriteAtomic("a/ref", []byte("v2")), "WriteAtomic v2 over v1")
	if got := read("a/ref"); got != "v2" {
		t.Errorf("a/ref = %q, want v2", got)
	}

	names, err := f.ReadDir("a")
	must(err, "ReadDir")
	slices.Sort(names)
	if !slices.Equal(names, []string{"b", "ref"}) {
		t.Errorf("ReadDir(a) = %v, want [b ref] (no temp files left behind)", names)
	}
	if info, err := f.Stat("a/ref"); err != nil || !info.Exists || info.IsDir {
		t.Errorf("Stat(a/ref) = %+v, %v", info, err)
	}
	if info, err := f.Stat("a/missing"); err != nil || info.Exists {
		t.Errorf("Stat(a/missing) = %+v, %v; want not existing", info, err)
	}

	must(f.Lock("a/lock"), "Lock")
	if err := f.Lock("a/lock"); !errors.Is(err, os.ErrExist) {
		t.Errorf("second Lock = %v, want contention (os.ErrExist)", err)
	}
	must(f.Remove("a/lock"), "unlock")
	must(f.Lock("a/lock"), "Lock after unlock")

	must(f.Remove("a/ref"), "Remove")
	if info, _ := f.Stat("a/ref"); info.Exists {
		t.Error("a/ref still exists after Remove")
	}
}

// writeTree creates files (path -> contents; a trailing slash makes an
// empty directory) under dir.
func writeTree(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readTree returns every file and directory under dir, in writeTree's
// form.
func readTree(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	got := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			got[rel+"/"] = nil
			return nil
		}
		b, err := os.ReadFile(p)
		got[rel] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Test9shCopiesTreeInAndOut has 9sh bind 9ramfs, copy a host directory
// tree into it, copy it back out, and checks the round trip is exact.
func Test9shCopiesTreeInAndOut(t *testing.T) {
	sock := startRamfs(t)
	big := make([]byte, 300_000) // spans many 9P messages
	rand.Read(big)
	tree := map[string][]byte{
		"a.txt":            []byte("hello\n"),
		"empty":            {},
		"big.bin":          big,
		"sub/b.txt":        []byte("nested\n"),
		"sub/deeper/c.txt": []byte("deeper\n"),
		"emptydir/":        nil,
	}
	work := t.TempDir()
	writeTree(t, filepath.Join(work, "src"), tree)

	run9sh(t, home(t, ""), work, `
bind dial("unix:`+sock+`"), /n/ram
cp(/local/src, /n/ram/src)?
cp(/n/ram/src, /local/back)?
`)

	got := readTree(t, filepath.Join(work, "back"))
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		if g, ok := got[name]; !ok {
			t.Errorf("%s missing after the round trip", name)
		} else if !bytes.Equal(g, tree[name]) {
			t.Errorf("%s changed in the round trip (%d bytes, want %d)", name, len(g), len(tree[name]))
		}
	}
	// The intermediate directories appear in got as well.
	if len(got) != len(tree)+2 {
		t.Errorf("round trip produced %d entries, want %d: %v", len(got), len(tree)+2, slices.Sorted(maps.Keys(got)))
	}

	// What 9sh copied in is owned by the user, not by "9sh".
	c, err := client.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root, err := c.Attach("check", "")
	if err != nil {
		t.Fatal(err)
	}
	fid, err := root.Walk("src", "sub", "b.txt")
	if err != nil {
		t.Fatalf("src/sub/b.txt not in 9ramfs: %v", err)
	}
	st, err := fid.Stat()
	fid.Clunk()
	if err != nil || st.Uid != me(t) {
		t.Errorf("src/sub/b.txt owner %q (%v), want %q", st.Uid, err, me(t))
	}
}

// Test9shRenameAndRemove checks 9sh's mv (an in-place rename, over an
// existing file too) and rm against 9ramfs.
func Test9shRenameAndRemove(t *testing.T) {
	sock := startRamfs(t)
	work := t.TempDir()
	writeTree(t, work, map[string][]byte{"one": []byte("1"), "two": []byte("2")})

	run9sh(t, home(t, ""), work, `
bind dial("unix:`+sock+`"), /n/ram
cp(/local/one, /n/ram/one)?
cp(/local/two, /n/ram/two)?
mv(/n/ram/one, /n/ram/moved)?
cp(/n/ram/moved, /n/ram/two)?
rm(/n/ram/moved)?
cp(/n/ram/two, /local/out)?
`)
	out, err := os.ReadFile(filepath.Join(work, "out"))
	if err != nil || string(out) != "1" {
		t.Errorf("out = %q, %v; want 1", out, err)
	}
	c, err := client.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root, err := c.Attach("check", "")
	if err != nil {
		t.Fatal(err)
	}
	f, err := root.OpenFile(p9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.ReadDir()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"two"}) {
		t.Errorf("9ramfs holds %v, want [two]", names)
	}
}

// Test9vcsThrough9sh keeps a 9vcs repository on 9ramfs, reached the
// way 9vcs reaches anything: through 9sh's namespace socket, with 9sh
// binding 9ramfs from a dotfile. Ten writers race to move one ref with
// compare-and-swap; exactly one may win. This exercises rename-replace
// (WriteAtomic), exclusive create (the ref lock) and the namespace
// relay (9p's ns.FromFid) in front of 9ramfs.
func Test9vcsThrough9sh(t *testing.T) {
	ramSock := startRamfs(t)
	nsSock := filepath.Join(shortDir(t), "ns.sock")
	h := home(t, `bind dial("unix:`+ramSock+`"), /n/ram`+"\n")
	sh := exec.Command(bin.sh, "-serve", "-listen-unix", nsSock)
	sh.Dir = t.TempDir()
	sh.Env = env(h)
	start(t, nsSock, sh)
	t.Setenv("_9SH_UNIX_SOCK", nsSock)

	// Make an empty repository on 9ramfs, through the namespace.
	nc, err := client.Dial("unix", nsSock, client.WithUnixExtensions())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if _, err := nc.Attach("9vcs", ""); err != nil {
		t.Fatal(err)
	}
	if err := fsx.NewP9(nc, "/n/ram").MkdirAll("myrepo/" + repo.DotDir + "/refs"); err != nil {
		t.Fatalf("creating the repository through 9sh: %v", err)
	}

	r, err := repo.FindAt("/n/ram/myrepo")
	if err != nil {
		t.Fatalf("FindAt through 9sh: %v", err)
	}
	if r.FS.IsLocal() {
		t.Fatal("FindAt resolved to the local OS, not through 9sh's namespace")
	}
	if err := r.SetHeadBranch(repo.DefaultBranch); err != nil {
		t.Fatal(err)
	}
	base, err := r.Store.Put(&patches.Patch{Message: "base"})
	if err != nil {
		t.Fatalf("Store.Put: %v", err)
	}
	if err := r.SetLocalRefCAS("contended", patches.Hash{}, base); err != nil {
		t.Fatal(err)
	}

	const n = 10
	candidates := make([]patches.Hash, n)
	for i := range n {
		if candidates[i], err = r.Store.Put(&patches.Patch{Dependencies: []patches.Hash{base}, Message: "candidate " + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	results := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			// Each writer resolves its own repository and connection,
			// standing in for a separate 9vcs process.
			ri, err := repo.FindAt("/n/ram/myrepo")
			if err != nil {
				results[i] = err
				return
			}
			results[i] = ri.SetLocalRefCAS("contended", base, candidates[i])
		})
	}
	wg.Wait()

	wins := 0
	var winner patches.Hash
	for i, err := range results {
		switch {
		case err == nil:
			wins++
			winner = candidates[i]
		case !errors.Is(err, repo.ErrRefConflict):
			t.Errorf("writer %d failed with %v, want success or ErrRefConflict", i, err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d of %d writers won, want exactly 1", wins, n)
	}
	if got, ok, err := r.RefHash("contended"); err != nil || !ok || got != winner {
		t.Errorf("ref = %v (%v, %v), want the winner %v", got, ok, err, winner)
	}
}

// Test9pc copies a file in and out with 9p's bare client.
func Test9pc(t *testing.T) {
	sock := startRamfs(t)
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	if err := os.WriteFile(in, []byte("from 9pc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pc := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(bin.pc, append([]string{"-net", "unix", "-addr", sock}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("9pc %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	pc("put", in, "/f")
	pc("put", in, "/f") // overwrite
	if got := pc("cat", "/f"); got != "from 9pc\n" {
		t.Errorf("cat = %q", got)
	}
	out := filepath.Join(dir, "out")
	pc("get", "/f", out)
	if b, err := os.ReadFile(out); err != nil || string(b) != "from 9pc\n" {
		t.Errorf("get = %q, %v", b, err)
	}
	if ls := pc("ls", "/"); !strings.Contains(ls, "f") {
		t.Errorf("ls / = %q", ls)
	}
}

// Test9shDashC checks the one-line copy from bash that PLAN.md §2
// describes: a dotfile binds 9ramfs, and 9sh -c copies a file in and
// out. A failed copy exits 1 with the error on stderr, whether the call
// ends in ? or is simply the program's final value.
func Test9shDashC(t *testing.T) {
	sock := startRamfs(t)
	h := home(t, `bind dial("unix:`+sock+`"), /n/ram`+"\n")
	work := t.TempDir()
	writeTree(t, work, map[string][]byte{"report.txt": []byte("report body\n")})

	dashC := func(program string) (stdout, stderr string, status int) {
		t.Helper()
		cmd := exec.Command(bin.sh, "-c", program)
		cmd.Dir = work
		cmd.Env = env(h)
		var o, e strings.Builder
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			status = ee.ExitCode()
		case err != nil:
			t.Fatalf("9sh -c %q: %v", program, err)
		}
		return o.String(), e.String(), status
	}

	for _, program := range []string{
		`cp(/local/report.txt, /n/ram/report.txt)?`,
		`cp(/n/ram/report.txt, /local/back.txt)?`,
	} {
		if out, errOut, status := dashC(program); status != 0 {
			t.Fatalf("9sh -c %q: exit %d\nstdout: %s\nstderr: %s", program, status, out, errOut)
		}
	}
	if b, err := os.ReadFile(filepath.Join(work, "back.txt")); err != nil || string(b) != "report body\n" {
		t.Errorf("back.txt = %q, %v; want the report", b, err)
	}

	for _, program := range []string{
		`cp(/n/ram/nothere, /local/x)?`,
		`cp(/n/ram/nothere, /local/x)`,
	} {
		out, errOut, status := dashC(program)
		if status != 1 || out != "" || !strings.Contains(errOut, "does not exist") {
			t.Errorf("9sh -c %q: exit %d, stdout %q, stderr %q; want exit 1, no output and the error on stderr", program, status, out, errOut)
		}
	}
}
