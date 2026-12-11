# 9ramfs

[![CI (master)](https://github.com/sandgorgon/9ramfs/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/sandgorgon/9ramfs/actions/workflows/ci.yml?query=branch%3Amaster)
[![CI (develop)](https://github.com/sandgorgon/9ramfs/actions/workflows/ci.yml/badge.svg?branch=develop)](https://github.com/sandgorgon/9ramfs/actions/workflows/ci.yml?query=branch%3Adevelop)
[![Release](https://img.shields.io/github/v/release/sandgorgon/9ramfs)](https://github.com/sandgorgon/9ramfs/releases/latest)
[![License: MIT](https://img.shields.io/github/license/sandgorgon/9ramfs)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/sandgorgon/9ramfs.svg)](https://pkg.go.dev/github.com/sandgorgon/9ramfs)

[![Go](https://img.shields.io/badge/go-blue?logo=go&logoColor=white)](https://github.com/topics/go)
[![Plan 9](https://img.shields.io/badge/plan9-lightgrey)](https://github.com/topics/plan9)
[![9P2000](https://img.shields.io/badge/9p2000-lightgrey)](https://github.com/topics/9p2000)
[![ramfs](https://img.shields.io/badge/ramfs-lightgrey)](https://github.com/topics/ramfs)

An in-memory 9P2000 file server for the 9-family ([9p](https://github.com/sandgorgon/9p),
[9auth](https://github.com/sandgorgon/9auth), [9sh](https://github.com/sandgorgon/9sh),
[9mux](https://github.com/sandgorgon/9mux), [9ed](https://github.com/sandgorgon/9ed),
[9vcs](https://github.com/sandgorgon/9vcs)). It is scratch space: fast,
private to you, and gone when the process exits.

9sh binds it into its namespace, and 9ed and 9vcs then reach it
through 9sh with no changes of their own. Everything runs in
userspace: no kernel mounts, no FUSE, no root.

```
go install github.com/sandgorgon/9ramfs/cmd/9ramfs@latest
```

or download a binary from the [releases](https://github.com/sandgorgon/9ramfs/releases/latest).

New to 9ramfs? The [Quick start](#quick-start) and [Recipes](#recipes)
cover everyday use; [Flags](#flags) and the sections after it are the
reference. Serving other machines with `-tls` uses 9auth identities,
which [9auth's guide](https://github.com/sandgorgon/9auth/blob/master/docs/GUIDE.md)
explains. Changes are in the [CHANGELOG](CHANGELOG.md); to work on
9ramfs itself, read [CONTRIBUTING.md](CONTRIBUTING.md).

## Quick start

Start it:

```
9ramfs
```

It listens on `$XDG_RUNTIME_DIR/9ramfs.sock`, a Unix socket only you
can connect to. Bind it in 9sh:

```
9sh> bind dial("unix:/run/user/1000/9ramfs.sock"), /n/ram
9sh> cp(/home/me/report.pdf, /n/ram/report.pdf)
9sh> ls /n/ram
```

To bind it in every 9sh, put the `bind` line in
`~/.config/9/ns/common.ky`.

## Recipes

**Copy from bash in one line** (9sh v0.23.0 or later):

```
9sh -c 'bind dial("unix:'$XDG_RUNTIME_DIR'/9ramfs.sock"), /n/ram; cp(/home/me/a.txt, /n/ram/a.txt)?'
```

End each step in `?` so a failed step stops the program and 9sh exits
with status 1.

**Start with files already in it:**

```
9ramfs -seed ~/scratch-template
```

**Use 9pc for scripts and quick checks** (from 9p):

```
9pc -net unix -addr $XDG_RUNTIME_DIR/9ramfs.sock ls /
9pc -net unix -addr $XDG_RUNTIME_DIR/9ramfs.sock put notes.txt /notes.txt
9pc -net unix -addr $XDG_RUNTIME_DIR/9ramfs.sock cat /notes.txt
```

**Browse it in 9mux.** Add a browse preset to `~/.config/9mux/config`
(9mux doesn't expand `$XDG_RUNTIME_DIR`, so give the full path):

```
ram = browse unix:/run/user/1000/9ramfs.sock
```

**Edit in 9ed** through a 9sh that has it bound: open `/n/ram/notes.md`
as you would any file under 9sh's namespace.

**Reach it from another machine** over mutual TLS with 9auth. On the
machine running 9ramfs:

```
9ramfs -fingerprint            # the server's fingerprint: tell the client
echo "<client fingerprint> write" >> ~/.config/9/authorized-peers
9ramfs -tls :5640
```

The client gets its own fingerprint from `9sh -fingerprint`. In its
9sh:

```
9sh> bind dial("ramhost:5640", "<server fingerprint>"), /n/ram
```

9sh remembers the server's fingerprint, so later dials need only the
address. `authorized-peers` is read again for every connection: add or
remove a peer without restarting 9ramfs (which would lose everything
in it).

## Flags

| Flag | Default | |
|---|---|---|
| `-unix PATH` | `$XDG_RUNTIME_DIR/9ramfs.sock` | Listen on a Unix socket only your user can connect to. Empty for none, if `-tls` or `-tcp` is given. |
| `-tls HOST:PORT` | off | Also listen for mutual TLS with 9auth. |
| `-identity DIR` | `~/.config/9` | Use the 9auth identity and `authorized-peers` in DIR, for an identity that belongs to the service rather than to your user. |
| `-fingerprint` | | Print the identity's fingerprint and exit. |
| `-tcp HOST:PORT` | off | Also serve plain 9P, with no authentication. Loopback addresses only. |
| `-insecure` | off | Let `-tcp` listen on any address. |
| `-max-bytes SIZE` | `1G` | Hold at most this much file data (`K`, `M`, `G` and `T` suffixes; 0 for no limit). |
| `-max-files N` | `1000000` | Hold at most this many files, directories and symlinks (0 for no limit). |
| `-perm` | off | Enforce permission bits, as Plan 9 file servers do. |
| `-seed DIR` | | Copy DIR into the filesystem at startup. |
| `-version` | | Print the version and exit. |

SIGINT and SIGTERM stop it and remove the socket. SIGUSR1 logs how many
files and bytes it holds and how many clients are connected.

## Who owns what

Files are owned by the user the transport proves, not the name a
client attaches as (9sh attaches as `9sh` whoever runs it):

| Transport | Owner |
|---|---|
| `-unix` | Your user name, from the socket's peer credentials (SO_PEERCRED). |
| `-tls` | The first 16 hex digits of the peer's 9auth fingerprint. |
| `-tcp` | Whatever name the client attaches as. |

A TLS peer's permission in `authorized-peers` also limits what it may
do, at the levels 9sh's own server uses:

| Permission | May |
|---|---|
| `read` | walk, read and stat |
| `propose` | also create files and write to them |
| `write` | also remove, rename, truncate and change modes |

With `-perm`, permission bits are checked too. A user's only group is
the one with their own name. A TLS peer is a different user from the
one running 9ramfs, so it can't write in the root (mode 0755, owned by
that user) until the owner gives it a directory it can write to.

## How it behaves

- **Rename replaces.** Renaming a file onto an existing name replaces
  it, as POSIX `rename` does: file over file, or empty directory over
  empty directory. 9vcs relies on this for its atomic writes.
- **Removed but open.** A file removed while some fid has it open
  stays readable and writable through that fid until it is closed.
- **Directory listings are stable.** A listing is taken when a client
  reads a directory from the start, so paging through it never skips
  or repeats entries while the directory changes.
- **Times and owners are real:** atime, mtime, muid and the qid
  version change as on Plan 9. Directories change too when entries are
  created, removed or renamed in them.
- **ORCLOSE, DMEXCL and DMAPPEND** work, including when a client
  disconnects without closing its files.
- **Symlinks** on 9P2000.u connections. On those connections, errors
  also carry an errno (ENOENT, EEXIST, ENOSPC, EACCES, ...), so 9vcs
  can tell a held lock from a full filesystem.
- **Limits** return "file system full" or "too many files" (ENOSPC);
  they never crash the daemon.

## Packages

| Package | What it is |
|---|---|
| `cmd/9ramfs` | The daemon. |
| `ramfs` | The filesystem, as a `server.FileSystem` from 9p. Importable on its own, for a program that wants an in-memory 9P tree without a daemon. |

## Known limitations

- **Volatile.** Nothing is ever written to disk. `-seed` loads a
  directory at startup; there is no dump on exit.
- **Family clients only.** Behaviour is checked against 9p, 9sh, 9vcs,
  9ed and 9mux. Other 9P clients (plan9port, Plan 9, Linux v9fs) are
  not a target, though nothing is done to break them.
- **No group database:** a user's only group is their own name.
- **One copy of each file in memory.** A file's data is one byte
  slice, so a large file being written can briefly need up to twice
  its size.
- No `-tls` peer names: `authorized-peers` has no name column, so
  owners are fingerprints.

## Testing

```
go build ./...
go vet ./...
go test -race ./...
go test -run='^$' -fuzz='^FuzzModel$' -fuzztime=30s ./ramfs
(cd e2e && go test ./...)
```

- `internal/conformance` drives the filesystem through the real 9p
  client over a pipe.
- `ramfs` has stress tests for `-race` (in-process and over the wire,
  with connections dropped mid-operation) and a model-based test that
  checks random operation sequences against a small independent model.
  `FuzzModel` is its fuzz target.
- `e2e` is its own module, so 9ramfs itself depends on nothing but 9p
  and 9auth. It builds 9sh, 9ed and 9pc at pinned releases and runs
  them against a real 9ramfs: 9sh copying trees in and out, 9vcs
  through 9sh's namespace, 9ed saving through 9sh, 9pc, `9sh -c`, 9sh
  over `-tls`, and errnos reaching 9vcs. All but the last two run
  again under `-perm`, so no client depends on permissions being
  ignored.

<!-- 9-family:start (the same text is in every 9-family README; edit all of them together) -->
## The 9 family

This repository is one of a set of programs and libraries that bring
Plan 9's ideas (everything is a file, a per-process namespace built
with `bind`, and the 9P protocol between programs and machines) to an
ordinary Linux or macOS terminal. Each one is useful alone.

| Repository | What it is |
|---|---|
| [9sh](https://github.com/sandgorgon/9sh) | A login shell with a per-process namespace and the kyu scripting language. The others meet in its namespace. **Start here.** |
| [9mux](https://github.com/sandgorgon/9mux) | A terminal multiplexer whose panes can also browse a 9P server: files, 9sh's jobs, its history. |
| [9ed](https://github.com/sandgorgon/9ed) | A text editor that shows a file as cards (functions, sections) and reads and writes through 9sh's namespace. |
| [9vcs](https://github.com/sandgorgon/9vcs) | Version control for a small team, built on 9P, with no hosting platform. |
| [9ramfs](https://github.com/sandgorgon/9ramfs) | An in-memory 9P file server: scratch space to bind into 9sh or share with another machine. |
| [9p](https://github.com/sandgorgon/9p) | The Go library for the 9P protocol that all of them use (client, server, namespaces), plus the small `9pc` and `9ps` tools. |
| [9auth](https://github.com/sandgorgon/9auth) | The Go library for the identity and peer trust they share for mutual TLS between machines. |
| [tui](https://github.com/sandgorgon/tui) | The Go terminal-UI library that 9sh, 9mux and 9ed are drawn with. |

**Getting started:** install 9sh first and read its
[guide](https://github.com/sandgorgon/9sh/blob/master/docs/guide.md),
then add the others as you need them.

**Versions that work together.** They talk to each other over 9P, and
not every mix of old and new releases works (9vcs v0.2, for example,
needs 9sh v0.24.0 or later to find a repository through 9sh's
namespace). This set is tested together: 9ramfs's end-to-end tests
run 9sh, 9ed, `9pc` and 9vcs's storage against 9ramfs at exactly these
versions. 9mux, which runs without the others, is tested on its own.

| 9sh | 9ed | 9mux | 9vcs | 9ramfs | 9p (`9pc`, `9ps`) | 9auth | tui |
|---|---|---|---|---|---|---|---|
| v0.26.1 | v0.19.0 | v0.6.4 | v0.2.2 | v0.1.2 | v0.12.3 | v0.2.1 | v0.20.0 |
<!-- 9-family:end -->

## License

MIT. See [LICENSE](LICENSE).
