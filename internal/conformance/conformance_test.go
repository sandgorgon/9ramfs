package conformance_test

import (
	"os"
	"testing"

	"github.com/sandgorgon/9p/examples/memfs"
	"github.com/sandgorgon/9p/server"
	"github.com/sandgorgon/9ramfs/internal/conformance"
	"github.com/sandgorgon/9ramfs/ramfs"
)

func TestRamfs(t *testing.T) {
	conformance.Run(t, func(t *testing.T) server.FileSystem {
		return ramfs.New(ramfs.Options{Owner: "alice"})
	})
}

// TestMemfs runs the suite against 9p's memfs, to show which behaviour
// it lacks. memfs is a minimal demo, so most cases fail; the test only
// runs when CONFORMANCE_MEMFS=1.
func TestMemfs(t *testing.T) {
	if os.Getenv("CONFORMANCE_MEMFS") != "1" {
		t.Skip("set CONFORMANCE_MEMFS=1 to list memfs's gaps")
	}
	conformance.Run(t, func(t *testing.T) server.FileSystem { return memfs.New() })
}
