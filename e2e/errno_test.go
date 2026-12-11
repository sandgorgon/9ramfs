package e2e

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sandgorgon/9p/client"
	"github.com/sandgorgon/9vcs/fsx"
)

// Test9vcsLockErrnoThrough9sh: 9vcs takes its ref lock by exclusive
// create, through 9sh's namespace, on 9ramfs. The errno 9ramfs sends
// must reach 9vcs through 9sh's relay, so that a held lock (EEXIST) is
// contention and anything else is a real failure: here 9ramfs is full
// (ENOSPC), and a directory is missing (ENOENT).
func Test9vcsLockErrnoThrough9sh(t *testing.T) {
	ramSock := startRamfs(t, "-max-files", "2")
	nsSock := filepath.Join(shortDir(t), "ns.sock")
	h := home(t, `bind dial("unix:`+ramSock+`"), /n/ram`+"\n")
	sh := exec.Command(bin.sh, "-serve", "-listen-unix", nsSock)
	sh.Dir = t.TempDir()
	sh.Env = env(h)
	start(t, nsSock, sh)

	c, err := client.Dial("unix", nsSock, client.WithUnixExtensions())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Attach("9vcs", ""); err != nil {
		t.Fatal(err)
	}
	f := fsx.NewP9(c, "/n/ram")

	if err := f.Lock("a"); err != nil {
		t.Fatalf("Lock a: %v", err)
	}
	if err := f.Lock("a"); !errors.Is(err, os.ErrExist) {
		t.Errorf("Lock a while held = %v, want EEXIST (contention)", err)
	}
	if err := f.Lock("b"); err != nil {
		t.Fatalf("Lock b: %v", err)
	}
	err = f.Lock("c")
	if errors.Is(err, os.ErrExist) || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("Lock c on a full 9ramfs = %v, want ENOSPC, not contention", err)
	}
	err = f.Lock("missing/lock")
	if errors.Is(err, os.ErrExist) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lock in a missing directory = %v, want ENOENT, not contention", err)
	}
}
