// Command 9ramfs serves an in-memory filesystem over 9P2000: volatile
// scratch space for the 9-family, lost when the process exits.
//
// It listens on a Unix socket that only its own user can connect to
// (by default $XDG_RUNTIME_DIR/9ramfs.sock). 9sh binds it into its
// namespace, and 9ed and 9vcs then reach it through 9sh:
//
//	9sh> bind dial("unix:/run/user/1000/9ramfs.sock"), /n/ram
//
// Files are owned by the user that connected, as reported by the
// socket (SO_PEERCRED), not by the name the client attaches as.
//
// It holds at most -max-bytes of file data (1G by default) and
// -max-files files, directories and symlinks (1000000 by default).
// Past either limit, writes and creates fail with "file system full"
// or "too many files". 0 turns a limit off.
//
// Permission bits are kept and shown but not enforced unless -perm is
// given. With -perm they are checked as on Plan 9; a user's only group
// is the one with their own name.
//
// SIGINT or SIGTERM stops it and removes the socket. SIGUSR1 logs how
// many files and bytes it holds and how many clients are connected.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/sandgorgon/9p/listen"
	"github.com/sandgorgon/9p/server"
	"github.com/sandgorgon/9ramfs/ramfs"
)

// version is overridden at build time with
// -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, statsSignal(), nil); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "9ramfs:", err)
		}
		os.Exit(2)
	}
}

// run is the whole daemon: it serves until ctx is cancelled, logs
// stats whenever statsReq delivers, and calls ready (if not nil) with
// the socket path once it is listening.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, statsReq <-chan os.Signal, ready func(path string)) error {
	flags := flag.NewFlagSet("9ramfs", flag.ContinueOnError)
	flags.SetOutput(stderr)
	unixPath := flags.String("unix", defaultSocket(), "listen on the Unix socket `path`")
	seed := flags.String("seed", "", "copy the directory `dir` into the filesystem at startup")
	maxBytes := byteSize(1 << 30)
	flags.Var(&maxBytes, "max-bytes", "hold at most `size` bytes of file data, e.g. 512M or 2G; 0 for no limit")
	maxFiles := flags.Int("max-files", 1_000_000, "hold at most `n` files, directories and symlinks; 0 for no limit")
	perm := flags.Bool("perm", false, "enforce permission bits, as Plan 9 file servers do")
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: 9ramfs [flags]\n\nServe an in-memory 9P2000 filesystem.\n\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		flags.Usage()
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *showVersion {
		fmt.Fprintln(stdout, "9ramfs "+version)
		return nil
	}
	if *maxFiles < 0 {
		return fmt.Errorf("-max-files %d: must not be negative", *maxFiles)
	}
	logger := log.New(stderr, "9ramfs: ", 0)

	names := &userNames{}
	fs := ramfs.New(ramfs.Options{
		Owner: names.lookup(uint32(os.Getuid())),
		Identity: func(ctx context.Context, uname, aname string) (string, error) {
			if uid, ok := listen.PeerUID(ctx); ok {
				return names.lookup(uid), nil
			}
			return uname, nil
		},
		MaxBytes:  int64(maxBytes),
		MaxFiles:  *maxFiles,
		CheckPerm: *perm,
	})
	if *seed != "" {
		info, err := os.Stat(*seed)
		if err != nil {
			return fmt.Errorf("seed: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("seed: %s is not a directory", *seed)
		}
		skipped, err := fs.Seed(os.DirFS(*seed))
		if err != nil {
			return fmt.Errorf("seed %s: %w", *seed, err)
		}
		for _, name := range skipped {
			logger.Printf("seed: skipped %s (not a file, directory or symlink)", name)
		}
		st := fs.Stats()
		logger.Printf("seeded %d files, %d directories, %d bytes from %s", st.Files, st.Dirs-1, st.Bytes, *seed)
	}

	ul, err := listen.Unix(*unixPath)
	if err != nil {
		return err
	}
	l := &countingListener{Listener: ul}
	srv := &server.Server{FS: fs, ConnContext: connContext}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	permNote := ""
	if *perm {
		permNote = ", permissions enforced"
	}
	logger.Printf("serving on unix:%s (%s%s)", *unixPath, limits(maxBytes, *maxFiles), permNote)
	if ready != nil {
		ready(*unixPath)
	}

	for {
		select {
		case <-ctx.Done():
			l.Close() // also removes the socket
			logger.Printf("stopped")
			return nil
		case <-statsReq:
			st := fs.Stats()
			logger.Printf("%d files, %d directories, %d bytes; %d clients connected",
				st.Files, st.Dirs, st.Bytes, l.active.Load())
		case err := <-served:
			l.Close()
			return fmt.Errorf("serve: %w", err)
		}
	}
}

// byteSize is a -max-bytes value: a number of bytes with an optional
// K, M, G or T suffix (powers of 1024).
type byteSize int64

var sizeUnits = []struct {
	suffix string
	shift  uint
}{{"T", 40}, {"G", 30}, {"M", 20}, {"K", 10}}

func (b *byteSize) Set(s string) error {
	num, shift := strings.ToUpper(s), uint(0)
	for _, u := range sizeUnits {
		if strings.HasSuffix(num, u.suffix) {
			num, shift = strings.TrimSuffix(num, u.suffix), u.shift
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64>>shift {
		return fmt.Errorf("%q is not a size such as 1048576, 512M or 2G", s)
	}
	*b = byteSize(n << shift)
	return nil
}

func (b *byteSize) String() string {
	for _, u := range sizeUnits {
		if *b != 0 && *b%(1<<u.shift) == 0 {
			return strconv.FormatInt(int64(*b)>>u.shift, 10) + u.suffix
		}
	}
	return strconv.FormatInt(int64(*b), 10)
}

// limits describes -max-bytes and -max-files for the startup log.
func limits(maxBytes byteSize, maxFiles int) string {
	data, files := "no limit on data", "no limit on files"
	if maxBytes != 0 {
		size := maxBytes.String()
		if size[len(size)-1] >= '0' && size[len(size)-1] <= '9' {
			size += " bytes"
		}
		data = "at most " + size + " of data"
	}
	if maxFiles != 0 {
		files = "at most " + strconv.Itoa(maxFiles) + " files"
	}
	return data + ", " + files
}

// defaultSocket is $XDG_RUNTIME_DIR/9ramfs.sock, or a per-user name in
// the temporary directory when that is not set.
func defaultSocket() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "9ramfs.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("9ramfs-%d.sock", os.Getuid()))
}

// userNames turns uids into user names, remembering each one. A uid
// with no user name is shown as the number.
type userNames struct {
	mu    sync.Mutex
	names map[uint32]string
}

func (u *userNames) lookup(uid uint32) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if name, ok := u.names[uid]; ok {
		return name
	}
	name := strconv.FormatUint(uint64(uid), 10)
	if usr, err := user.LookupId(name); err == nil && usr.Username != "" {
		name = usr.Username
	}
	if u.names == nil {
		u.names = make(map[uint32]string)
	}
	u.names[uid] = name
	return name
}

// countingListener counts the connections that are currently open.
type countingListener struct {
	net.Listener
	active atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.active.Add(1)
	return &countedConn{Conn: c, l: l}, nil
}

type countedConn struct {
	net.Conn
	l    *countingListener
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.l.active.Add(-1) })
	return c.Conn.Close()
}

// connContext passes the peer uid that listen.Unix found through to
// the filesystem, looking past the connection-counting wrapper.
func connContext(ctx context.Context, c net.Conn) context.Context {
	if cc, ok := c.(*countedConn); ok {
		c = cc.Conn
	}
	return listen.ConnContext(ctx, c)
}
