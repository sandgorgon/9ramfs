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
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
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
	logger.Printf("serving on unix:%s", *unixPath)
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
