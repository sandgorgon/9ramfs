package e2e

import (
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	p9 "github.com/sandgorgon/9p"
	"github.com/sandgorgon/9p/client"
	"github.com/sandgorgon/tui/pty"
	"github.com/sandgorgon/tui/term"
)

// Test9edSavesThrough9sh opens a file on 9ramfs with 9ed, through a 9sh
// namespace that binds 9ramfs at /n/ram, then edits and saves it twice
// through 9ed's own 9P control files. 9ed needs a terminal, so it runs
// on a pty; nothing is typed into it.
//
// Each save must leave the new text in 9ramfs with a current mtime, the
// file's permissions and owner kept and no temporary file behind, and
// the second save must not be refused as a change on disk.
func Test9edSavesThrough9sh(t *testing.T) {
	ramSock := startRamfs(t)
	work := t.TempDir()
	writeTree(t, work, map[string][]byte{"notes.md": []byte("# Notes\n\nalpha\n")})
	h := home(t, `bind dial("unix:`+ramSock+`"), /n/ram`+"\n")
	run9sh(t, h, work, "cp(/local/notes.md, /n/ram/notes.md)?\n")
	if err := wstatRam(t, ramSock, "notes.md", p9.Stat{Mode: 0o640}); err != nil {
		t.Fatal(err)
	}

	nsSock := filepath.Join(shortDir(t), "ns.sock")
	sh := exec.Command(bin.sh, "-serve", "-listen-unix", nsSock)
	sh.Dir = work
	sh.Env = env(h)
	start(t, nsSock, sh)

	edSock := start9ed(t, h, nsSock, "/n/ram/notes.md")
	ed, err := client.Dial("unix", edSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ed.Close()
	if _, err := ed.Attach(me(t), ""); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, ed, "/body"); got != "# Notes\n\nalpha\n" {
		t.Fatalf("9ed read %q from 9ramfs, want the file", got)
	}

	for _, text := range []string{"first save", "second save"} {
		before := time.Now().Add(-2 * time.Second)
		put(t, ed, "/cards/0/body", "# Notes\n\n"+text+"\n")
		want := readAll(t, ed, "/body")
		if !strings.Contains(want, text) {
			t.Fatalf("9ed /body = %q after the edit, want %q in it", want, text)
		}
		if err := ctl(ed, "save"); err != nil {
			t.Fatalf("%s: save: %v", text, err)
		}

		if got := readRam(t, ramSock, "notes.md"); got != want {
			t.Errorf("%s: 9ramfs has %q, want %q", text, got, want)
		}
		st := statRam(t, ramSock, "notes.md")
		if mt := time.Unix(int64(st.Mtime), 0); mt.Before(before) || mt.After(time.Now().Add(2*time.Second)) {
			t.Errorf("%s: mtime %v, want about now", text, mt.UTC())
		}
		if st.Mode&p9.DMPerm != 0o640 {
			t.Errorf("%s: mode %o, want 0640 kept", text, st.Mode&p9.DMPerm)
		}
		if st.Uid != me(t) {
			t.Errorf("%s: owner %q, want %q", text, st.Uid, me(t))
		}
		if names := listRam(t, ramSock); len(names) != 1 || names[0] != "notes.md" {
			t.Errorf("%s: 9ramfs holds %q, want only notes.md", text, names)
		}
	}
}

// start9ed runs 9ed on file in a pty, as a job of the 9sh session at
// nsSock would, and returns the path of the 9P socket it serves its
// buffer on. It is killed when the test ends.
func start9ed(t *testing.T, home, nsSock, file string) string {
	t.Helper()
	runtime := shortDir(t)
	cmd := exec.Command(bin.ed, file)
	cmd.Dir = t.TempDir()
	cmd.Env = append(env(home), "_9SH_UNIX_SOCK="+nsSock, "XDG_RUNTIME_DIR="+runtime, "TERM=xterm-256color")
	p, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	p.Resize(term.Size{Rows: 40, Cols: 120})
	// Drain the screen so 9ed never blocks writing to it; keep the end
	// of it for failure messages.
	screen := &tailBuffer{max: 4096}
	drained := make(chan struct{})
	go func() { io.Copy(screen, p); close(drained) }()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-exited
		p.Close()
		<-drained
	})

	sock := filepath.Join(runtime, "9ed", strconv.Itoa(cmd.Process.Pid)+".sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if c, err := client.Dial("unix", sock); err == nil {
			c.Close()
			return sock
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("9ed exited at startup: %v\nscreen: %q", err, screen.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("9ed never served %s\nscreen: %q", sock, screen.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// readAll reads a whole file from an attached client.
func readAll(t *testing.T, c *client.Client, path string) string {
	t.Helper()
	f, err := c.Open(path, p9.OREAD)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// put writes data to an existing file of an attached client.
func put(t *testing.T, c *client.Client, path, data string) {
	t.Helper()
	f, err := c.Open(path, p9.OWRITE)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	if _, err := f.Write([]byte(data)); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

// ctl writes a command to 9ed's /ctl; 9ed reports its result on Close.
func ctl(c *client.Client, cmd string) error {
	f, err := c.Open("/ctl", p9.OWRITE)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(cmd + "\n")); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ram attaches to 9ramfs directly, not through 9sh.
func ram(t *testing.T, sock string) *client.Client {
	t.Helper()
	c, err := client.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := c.Attach("check", ""); err != nil {
		t.Fatal(err)
	}
	return c
}

func readRam(t *testing.T, sock, name string) string {
	t.Helper()
	return readAll(t, ram(t, sock), "/"+name)
}

func statRam(t *testing.T, sock, name string) p9.Stat {
	t.Helper()
	f, err := ram(t, sock).Open("/"+name, p9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// wstatRam sends a wstat that changes only the fields set in st.
func wstatRam(t *testing.T, sock, name string, st p9.Stat) error {
	t.Helper()
	keep := p9.Stat{
		Type: ^uint16(0), Dev: ^uint32(0),
		Qid:  p9.Qid{Type: ^p9.QidType(0), Version: ^uint32(0), Path: ^uint64(0)},
		Mode: st.Mode, Atime: ^uint32(0), Mtime: ^uint32(0), Length: ^uint64(0),
	}
	c, err := client.Dial("unix", sock)
	if err != nil {
		return err
	}
	defer c.Close()
	root, err := c.Attach("check", "")
	if err != nil {
		return err
	}
	fid, err := root.Walk(name)
	if err != nil {
		return err
	}
	defer fid.Clunk()
	return fid.WStat(keep)
}

func listRam(t *testing.T, sock string) []string {
	t.Helper()
	f, err := ram(t, sock).Open("/", p9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	entries, err := f.ReadDir()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names
}
