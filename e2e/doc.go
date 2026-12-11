// Package e2e tests 9ramfs with the 9-family's own clients: 9sh binding
// it and copying files in and out, 9vcs keeping a repository on it
// through 9sh's namespace, 9ed saving a file there (run on a pty and
// driven through its 9P control files), and 9p's 9pc.
//
// It is a separate module so that it can depend on 9sh and 9vcs while
// 9ramfs itself depends only on 9p and 9auth. Run it from this
// directory with go test ./...; the tests build 9sh, 9ramfs, 9ed and 9pc
// (listed as tools in go.mod) into a temporary directory first.
package e2e
