# 9ramfs: plan (revised after review)

An in-memory 9P2000 file server for the 9-family (9p, 9auth, 9sh, 9mux,
9ed, 9vcs). It is volatile scratch space: everything is lost when the
process exits. 9sh binds it into its namespace, and everything else
reaches it from there.

**Scope rule:** 9ramfs is built for the family's own implementations
(9p, 9auth, 9sh, 9mux, 9ed, 9vcs) and runs entirely in userspace. There
are no kernel mounts, no FUSE, no need for root, and no compatibility
target outside the family (plan9port, Plan 9/9front, Linux v9fs). Plan 9
semantics guide protocol behaviour where the family has not defined its
own, but no requirement is added only for an outside client.

## 1. What the survey found

**The server side is already built.** `github.com/sandgorgon/9p/server`
does the wire work: framing, fids, walk batching, Tflush, the 9P2000.u
negotiation, and `Cloner`. A backend implements `server.FileSystem`
(`Attach`) and `server.File` (about ten methods), plus the optional
`SymlinkFile` and `Cloner`. So 9ramfs is mostly one well-built backend
and a small daemon around it.

**Gaps in `9p/server` that 9ramfs depends on** (found by reading
`conn.go` and `dispatch.go`):

| Gap | Effect |
|---|---|
| When a connection ends, the fid table is dropped without calling `Close` on any fid. `Tversion` also replaces the table without closing anything | A client that crashes or disconnects leaks ORCLOSE files (never removed), DMEXCL opens (never released), and unlinked-but-open files (never freed) |
| `tRead` does `make([]byte, m.Count)` without capping it at msize | One Tread with count 0xFFFFFFFF allocates 4 GiB, which defeats any memory limit |
| The server does not enforce fid state: it allows walk, open and create on an open fid, and a second open | The backend has to refuse these itself |
| `Tcreate` moves the fid to the new File and never calls `Close` on the directory File | Harmless (the directory fid was not open), but `Create` must return a File that is already open, with ORCLOSE, DMEXCL and the open count already applied |

**9P2000.u was only partly implemented in 9p** (completed in 9p
v0.12.0; see §6.2 and phase 4). Stat carries
`extension`, `n_uid`, `n_gid` and `n_muid`, and Tcreate carries
`extension`. Tattach and Tauth do not carry `n_uname`, and Rerror does
not carry `errno`. The 9p client and server agree with each other, so
nothing breaks today, but the wire format is not 9P2000.u, and errors
have no structure. 9vcs runs into this directly: `fsx.p9fs.Lock` has to
treat every Create failure as contention because "base 9P2000 has no
structured error code to fall back on".

**`9p/examples/memfs`** is a demo and test fixture. It stays one. Its
gaps for real clients:

| Gap in memfs | Who it breaks |
|---|---|
| A rename (WStat Name) onto a name that already exists fails | **9vcs**: `Put` and `WriteAtomic` create a temp file and then rename it over the target (POSIX-style replace, as dirfs does) |
| mtime/atime are never set, wstat mtime is ignored, and uid/gid/muid are hard-coded "glenda" | 9sh `ls`, the 9mux browse pane, 9ed staleness checks |
| A directory's qid.version never changes | Anything that caches listings |
| Each directory Read re-sorts the live children | Paged readdir can skip or repeat entries while the directory changes |
| No OEXCL/DMEXCL, DMAPPEND or ORCLOSE | ORCLOSE temp files, DMEXCL locks |
| No memory limits | A runaway writer can OOM the daemon |
| Removing a file while a fid has it open | Works by accident. It needs to be deliberate and tested |

**What 9vcs needs** (`9vcs/fsx/p9fs.go`):

- `Lock` is a plain `Create` that fails if the name exists. 9P create is
  always exclusive, so DMEXCL is **not** needed for 9vcs.
- `Put` creates its temp file with perm `0o444`, then writes to it
  through the fid that created it. The open mode given at create is
  checked against the directory, not the new file's permissions, so the
  write must succeed even with `-perm`.
- Rename over an existing file is the one hard blocker.

**How clients connect:**

| Client | Transport | Notes |
|---|---|---|
| 9sh `dial(...)` + `bind` | `unix:/path` (plain 9P, same-UID trust) or `host:port` (mutual TLS with a 9auth identity) | Attaches as `9sh` |
| 9mux browse pane | `browse unix:/path` or `browse tcp:host:port`, plain 9P, no TLS | Attaches as `9mux` |
| 9ed | 9sh's namespace socket (`$_9SH_UNIX_SOCK`) | Reaches 9ramfs through 9sh |
| 9vcs | 9sh's namespace socket with `WithUnixExtensions`, or TLS with 9auth | Reaches 9ramfs through 9sh. Needs rename-replace, exclusive create and symlinks |
| 9pc (`9p/cmd/9pc`) | `-net unix -addr PATH` or tcp | `ls`, `cat`, `get`, `put` for quick tests and scripts |

**Conclusion:** 9sh's namespace is the hub. 9ramfs serves on a Unix
socket, 9sh binds it, and 9ed and 9vcs then reach it with no code
changes. 9mux can browse it directly. TLS with 9auth is needed only for
access from other machines.

## 2. Getting files in and out (userspace only)

1. **9sh.** The namespace holds host paths alongside bound 9P servers,
   and `cp(src, dst)` copies between them:
   ```
   bind dial("unix:/run/user/1000/9ramfs.sock"), /n/ram
   cp(/home/me/report.pdf, /n/ram/report.pdf)
   ```
   `9sh SCRIPT ARGS` runs a script with no prompt, and `9sh -c` (§6.3,
   9sh v0.23.0) makes it a one-liner from bash:
   `9sh -c 'cp(/local/report.pdf, /n/ram/report.pdf)?'`.
2. **From another machine:** that machine's 9sh dials 9ramfs's `-tls`
   listener (mutual TLS with 9auth), binds it and uses `cp`.
3. **9pc:** `9pc -net unix -addr $XDG_RUNTIME_DIR/9ramfs.sock put local remote`.
   It has no TLS and gets none, because that would make 9p depend on
   9auth.
4. **9mux and 9ed** browse, read, edit and save files that are already
   there.
5. **9ramfs itself:** `-seed DIR` loads a directory at startup. A dump
   on exit is left for later (§7).

## 3. Shape

```
github.com/sandgorgon/9ramfs         (module; Go 1.26, standard library + 9p + 9auth)
├── ramfs/        package ramfs: the server.FileSystem backend (importable;
│                 Go package names can't start with a digit)
├── cmd/9ramfs/   the daemon
└── internal/conformance/  backend-agnostic 9P behaviour tests
```

The unix listener with SO_PEERCRED moves into 9p (§6.1), so 9ramfs
has no `listen/` package of its own.

### 3.1 Dependency rule

The module uses **only the Go standard library**, plus the family's own
modules that are themselves standard-library-only: `9p` and `9auth`
(neither go.mod has any requirements). No third-party module is ever
added.

- SO_PEERCRED: from `syscall`, through 9p's shared listener.
- TLS: `crypto/tls`, with configs from 9auth.
- Flags: `flag`. Tests: `testing`, `testing/fstest` where it fits, and
  Go's native fuzzing.
- User names from uids: `os/user`.

CI checks that `go.mod` lists nothing beyond `9p` and `9auth`.

## 4. `ramfs` package (the core)

### 4.1 Data model

```go
type node struct {
    name, uid, gid, muid string
    qid          p9.Qid
    perm         p9.Mode
    atime, mtime uint32
    data         []byte            // files
    target       string            // symlinks
    kids         map[string]*node  // directories; nil otherwise
    parent       *node             // nil once unlinked (or for the root)
    opens        int               // open fids: DMEXCL and the unlinked lifetime
}

type file struct {          // one per fid; implements server.Cloner
    fs    *FS
    n     *node
    uname string            // the attach identity, carried through Walk and Clone
    mu    sync.Mutex        // requests on one fid can run concurrently
    mode  p9.Mode           // not-open sentinel until Open or Create
    snap  []p9.Stat         // directory listing taken at offset 0
}
```

- **Locking:** the whole tree is guarded by one `sync.RWMutex`, as in
  memfs. Measure before going finer-grained. `file.mu` guards only
  per-fid state.
- **Fid state:** Create or Symlink through an open fid is refused, and
  Read and Write on a fid that is not open are refused. The server does
  not check any of this (§1). Two things 9P2000 forbids are allowed,
  because 9sh (v0.22.2 and v0.23.0) does them, as the e2e tests showed:
  - *Walking or cloning from an open fid.* 9sh's recursive `cp` clones
    a directory fid it has already opened, through 9p's `ns.FromFid`.
    The new fid shares no state with the open one.
  - *Opening an open fid again.* 9sh's `cp` opens the File that Create
    just returned (already open) with `OWRITE|OTRUNC`. The second open
    replaces the mode as if the fid had been closed and reopened:
    OTRUNC applies, ORCLOSE from either open is kept, the fid's own
    DMEXCL open does not block it, and the open is not counted twice.
- **Create** returns a File that is already open in the requested mode,
  with ORCLOSE, DMEXCL and `opens` applied.
- **Storage:** one `[]byte` per file. Chunked storage is a later
  optimisation for large or sparse files.

### 4.2 Semantics

- **Rename (WStat Name) replaces an existing target:** file over file,
  empty directory over empty directory, and never across types. It stays
  within one directory, as 9P2000 requires. A replaced target that is
  still open behaves like an unlinked open file.
- **WStat is all-or-nothing:** every field is validated before any is
  applied. Type, Dev and Qid may be "don't touch", their current values,
  or zero: 9sh's `mv` sends a Go zero Stat with only Mode, the times and
  Length set to "don't touch". A wstat with every field set to "don't touch" succeeds and
  does nothing (the sync convention). Mode, mtime, length and name are
  applied. gid can be changed only with `-perm` off, or by the owner.
- **Times and muid:** atime on read; mtime, muid and qid.version on
  write and truncate. A directory's mtime, muid and qid.version change
  when it is mutated (create, remove, rename).
- **Identity:** uid/gid/muid are the attach identity (§5.2), not
  hard-coded names.
- **Directory reads:** a Read at offset 0 takes a fresh snapshot of the
  entries, sorted by name. Later offsets read from that snapshot, so
  paging is consistent even while the directory changes. A read at an
  offset > 0 with no snapshot is an error.
- **Unlinked while open:** Remove detaches the node (`parent = nil`,
  deleted from its directory's map), but fids that hold it can still
  read and write. Its bytes count against `MaxBytes` until the last
  open fid is closed.
- **ORCLOSE:** the file is removed when its fid is closed, which
  includes the connection ending (needs §6.1).
- **DMEXCL:** at most one open at a time. **DMAPPEND:** writes ignore
  the offset and append.
- **Symlinks** through `SymlinkFile` on 9P2000.u connections. The
  target appears in the listing only when `server.UnixFromContext` says
  the connection is 9P2000.u.
- **Limits:** `MaxBytes` (total data) and `MaxFiles`. Hitting one
  returns an Rerror (with errno ENOSPC on 9P2000.u), never a crash.
- **Errors:** they are typed so that 9P2000.u connections get a
  meaningful errno: ENOENT, EEXIST, ENOTEMPTY, ENOTDIR, EISDIR, EPERM,
  ENOSPC, EBADF (fid in the wrong state).

### 4.3 Conformance tests

`internal/conformance` drives any `server.FileSystem` through the real
`9p/client` over `net.Pipe`. It runs against `ramfs` and also against
memfs: the tests memfs fails show exactly what is missing upstream.
Cases cover every rule in §4.2, plus a connection dropped while it
holds ORCLOSE, DMEXCL and unlinked-open fids.

## 5. Daemon (`cmd/9ramfs`)

```
9ramfs [-unix PATH] [-tls host:port] [-tcp host:port] [-insecure]
       [-identity DIR] [-perm] [-max-bytes 1G] [-max-files N] [-seed DIR]
       [-fingerprint] [-version]
```

### 5.1 Transports

- **Default:** `-unix $XDG_RUNTIME_DIR/9ramfs.sock`, from 9p's shared
  unix listener (§6.1): chmod 0600, same-UID check through SO_PEERCRED,
  stale-socket recovery, and the 107-byte path check.
- **`-tls`:** mutual TLS using `9auth.Load()` (or `auth.LoadFrom` with
  `-identity DIR`), `ServerTLSConfig` and the `authorized-peers` file
  next to the identity (`~/.config/9/authorized-peers` by default, the
  one `9sh -serve` uses). The file is read again for every connection,
  so peers can be added or removed without a restart, which would lose
  everything 9ramfs holds. This is what `9sh dial("host:port",
  fingerprint)` expects. `-fingerprint` prints the fingerprint for
  out-of-band exchange and exits.
- **`-tcp`:** plain 9P for `9mux browse tcp:`. Refused on non-loopback
  addresses unless `-insecure` is given.
- The listeners are additive and share one server: `-unix` stays on
  (at its default path) unless set to empty, which is allowed only
  with `-tls` or `-tcp`.
- **Signals:** SIGINT/SIGTERM shut down cleanly and remove the socket.
  SIGUSR1 logs stats (bytes, files, connections) to stderr.

### 5.2 Identity and permissions

The attach identity comes from the transport, not from the client's
self-chosen uname (every client currently sends a tool name such as
`9sh` or `9mux`):

| Transport | Identity |
|---|---|
| unix | the peer uid from SO_PEERCRED, turned into a name with `os/user` (the uid as a string if the lookup fails) |
| tls | the first 16 hex digits (64 bits) of the peer's 9auth fingerprint. `authorized-peers` has no names (each line is `<fingerprint> <permission>`, and 9auth rejects any other shape, so a name column would break older 9sh and 9vcs reading a shared file) |
| tcp | the attach uname, which the client chooses (it is loopback-only) |

The listener puts the identity in the context through
`server.Server.ConnContext`, and `Attach` reads it from there. With
this, `ls` shows real owners now, and `-perm` (off by default in v1)
can become the default later without changing any client. Over the
unix socket every client is the daemon's own user, so `-perm` only
enforces owner bits there (a 0444 file is read-only).

A TLS peer's permission in `authorized-peers` also limits what it may
do, through `ramfs.Options.Access`, with the levels 9sh's `authFS`
uses: `read` only walks, reads and stats; `propose` also creates and
writes (and opens with OTRUNC); `write` may also remove, open with
ORCLOSE and wstat (rename, chmod, truncate). It is enforced inside
ramfs rather than by wrapping its files, so `Cloner` and
`SymlinkFile` keep working, and the refusal is a typed `ErrAccess`
(EACCES). With `-perm`, a TLS peer is someone other than the daemon's
user, so it needs a directory its owner has made writable to it: the
root is 0755 and owned by the daemon's user.

## 6. Work in other repos

### 6.1 9p PR: server fixes and shared listener (phase 0, blocks 9ramfs)

- **Close every fid when the connection ends and on `Tversion`.** Close
  errors at teardown are dropped, since there is no client to tell.
- **Clamp the Tread count** to `msize - IOHDRSZ` before allocating.
- **Move the unix listener into 9p** as a `listen` package: 0600,
  SO_PEERCRED same-UID check, stale-socket recovery, the 107-byte path
  check, and a ConnContext hook that carries the peer uid. It uses only
  the standard library. 9sh switches to it in a later PR, so the code
  exists once.
- Tests for each part, including a dropped connection with open fids.

### 6.2 9p PR: complete 9P2000.u (phase 0b, does not block phase 1)

**Recommendation: do it.** It is worth doing for our own stack, not for
outside compatibility:

- **`errno` in Rerror** gives the family structured errors. 9vcs's
  `Lock` can then tell real contention (EEXIST) from a broken connection
  instead of treating every failure as contention, and other clients can
  use `errors.Is(err, fs.ErrExist)`-style checks instead of matching
  strings.
- **`n_uname` in Tattach/Tauth** makes the wire format really be
  9P2000.u, so the version string means what it says.

Scope:

- Encode and decode `n_uname` and `errno` on 9P2000.u connections only.
- In the client, turn errno into an error that unwraps to the matching
  `syscall.Errno` / `fs.Err*`.
- In the server, take the errno from a backend error that carries one
  (an interface or `errors.As` on `syscall.Errno`), otherwise send 0.

This changes the 9P2000.u wire format, so 9p, 9sh and 9vcs must move to
it together in one coordinated release (9p minor version bump, then
dependency bumps). 9sh's namespace relay must pass errno through, or
9vcs never sees it. The follow-up 9vcs PR changes `Lock` to use
EEXIST.

### 6.3 9sh PR: `-c EXPR`

`9sh -c 'expr'` evaluates one kyu expression or statement list with no
prompt, then exits, with the script's exit status, so one-line copies
work from bash:

```
9sh -c 'bind dial("unix:$XDG_RUNTIME_DIR/9ramfs.sock"), /n/ram; cp(/home/me/a.txt, /n/ram/a.txt)'
```

It shares its startup path with `SCRIPT` mode (dotfiles, `ns/` binds),
so anything that a dotfile binds is available. Extra arguments become
`args`, as they do for scripts.

**Done:** sandgorgon/9sh#28, released in 9sh v0.23.0. The same release
(sandgorgon/9sh#29) makes a script or `-c` program whose final value is
an error exit 1 and print the error to stderr; before, it printed the
error to stdout and exited 0. Errors from earlier statements are still
values, so a multi-step program should end each step in `?`. The e2e
test `Test9shDashC` covers both.

## 7. Phases

0. **9p PR §6.1:** fid cleanup on hangup and `Tversion`, Tread clamp,
   shared unix listener. **Done:** sandgorgon/9p#10, released in 9p
   v0.11.0, which 9ramfs requires.
1. **`ramfs` core and conformance tests:** everything in §4.2 except
   limits and `-perm`. (DMEXCL and DMAPPEND turned out to be a few
   lines each, so they moved here from phase 4.) **Done.**
2. **Unix daemon:** `cmd/9ramfs -unix`, identity from the peer uid,
   `-seed`, signals. **Done:** `-unix`, `-seed` and `-version` exist;
   the other flags in §5 arrive with their phases. Owners come from the
   peer uid through `ramfs.Options.Identity`. `ramfs.FS.Seed` copies an
   `fs.FS` (symlinks through `fs.ReadLinkFS`) and `ramfs.FS.Stats`
   feeds the SIGUSR1 line; Stats walks the tree, and phase 4 replaces
   it with running counters for the limits.
3. **Proof with the family's own clients**, as automated end-to-end
   tests where the tools allow. These live in `e2e/`, a separate module
   so it can depend on 9sh, 9vcs and 9ed (pinned to their releases)
   while 9ramfs itself does not; the tests build 9sh, 9ramfs, 9ed and
   9pc as Go tools and run them as real processes. **Automated parts
   done;** they found three 9sh behaviours 9ramfs now accepts (§4.1,
   §4.2) and a 9ed save bug, fixed in 9ed.
   - A 9sh script binds 9ramfs, copies a host tree in and out with
     `cp`, and compares it byte for byte.
   - 9vcs `fsx` round-trip through 9sh's namespace: Put, WriteAtomic,
     Lock contention, the CAS ref test.
   - `9pc put`/`get` over the unix socket.
   - 9ed opens and saves a file under the bind: automated in
     `Test9edSavesThrough9sh` (9ed on a pty, edited and saved through
     its 9P `/ctl`). It found that 9ed's save set the file's times to
     1970, fixed in 9ed v0.18.1 (sandgorgon/9ed#110).
   - Checked by hand: a 9mux browse preset.
   - The 9sh `-c` PR (§6.3) lands here. **Done** (9sh v0.23.0, which
     the e2e module requires).
4. **Hardening:**
   - Limits: **done.** `ramfs.Options.MaxBytes`/`MaxFiles` with running
     counters (a file removed while open counts until its last close),
     ENOSPC errors, and `-max-bytes` (default 1G, with K/M/G/T
     suffixes) and `-max-files` (default 1000000); 0 turns either off.
   - `-perm`: **done.** `ramfs.Options.CheckPerm`, Plan 9's rules:
     "other" bits for everyone, owner bits for the owner, group bits
     for members, where a user's only group is their own name (there
     is no group database). Walk needs search (exec) on the directory;
     open needs the access asked for (OTRUNC needs write, ORCLOSE needs
     write in the directory); create, symlink, remove and rename need
     write in the directory; wstat length needs write on the file; only
     the owner changes mode, times or group. A created file is open in
     the mode asked for whatever its permissions (9vcs's `Put` writes a
     0444 temp file this way); a reopen is checked like any open. Off
     by default; the e2e tests run every family client under `-perm`
     too.
   - `-race` stress: **done.** `ramfs/stress_test.go` runs 8 seeded
     goroutines of mixed operations (create with ORCLOSE/DMEXCL,
     mkdir, open/OTRUNC, read/write, rename over, wstat length, remove,
     paged readdir, `..`) on a tiny shared tree, with and without
     limits and `-perm`; `stress_wire_test.go` does the same over 9P
     with connections dropped while holding open files. Afterwards a
     checker walks the tree: links, unique qid paths, no opens left,
     counters equal to the tree. Every Rerror over the wire must be
     one of ramfs's own errors. It found that a directory read at a
     bad offset or with a too-small count returned an untyped server
     error; ramfs now encodes directory reads itself and returns
     `ErrDirSeek`/`ErrDirBuffer`.
   - Model test: **done.** `ramfs/model_test.go` applies the same op
     sequence (walk, create, open with OTRUNC/ORCLOSE, read, write,
     wstat name/length/mode, remove, clunk, stat on four fid slots) to
     ramfs and to a small independent model, comparing every error by
     identity, read results and stat, then the whole tree, the usage
     counters and `checkTree`. Limits vary per sequence. `FuzzModel` is
     the fuzz target; `TestModel` runs 3000 random sequences on every
     `go test` and requires each notable outcome (ORCLOSE removal,
     rename over an entry, write to a removed open file, DMAPPEND,
     ErrLocked, ErrNoSpace, ErrTooMany, ...) to occur. Ten seeded
     mutations of ramfs were all caught; a minute of `-fuzz` found
     nothing.
   - 9P2000.u completion (§6.2): **done.** Released as 9p v0.12.0
     (errno in Rerror, `n_uname`) and v0.12.1 (relayed directory
     listings are encoded for the reader's version; a short walk's
     error matches ENOENT), 9sh v0.24.0 (dials remotes with 9P2000.u so
     errnos pass through the namespace; `/jobs` and namespace-root
     listings follow the connection's version) and 9vcs v0.2.0 (`Lock`
     treats only EEXIST as contention when the error has an errno;
     `serve` listings follow the connection's version). 9ramfs moved
     to all three. The wire stress test now requires every Rerror to
     carry its error's errno, and `e2e/errno_test.go` checks that a
     held lock is EEXIST while a full 9ramfs (ENOSPC) and a missing
     directory (ENOENT) reach 9vcs through 9sh as real failures; with
     9sh v0.23.0 the ENOSPC arrived as contention.
5. **Remote:** **done.** `-tls`, `-identity`, `-fingerprint`, `-tcp`
   (loopback unless `-insecure`) and `-unix ""` (§5.1, §5.2). A TLS
   peer is named by its short fingerprint (§5.2), and its
   authorized-peers permission maps to `ramfs.Access`. Tests: ramfs
   `access_test.go`; the daemon's `remote_test.go` (read, propose and
   write peers, a stranger refused and then let in with no restart, a
   client pinning the wrong server, `-tcp` names, flag errors);
   `e2e/remote_test.go`, where 9sh with its own identity dials `-tls`
   with 9ramfs's fingerprint, copies in and out, and is refused writes
   once demoted to read. Each check was confirmed by breaking the code
   it covers.
6. **Polish:** README in the family style (badges, packages table,
   limitations, recipes for binding with 9sh, `9sh -c` copying, 9pc
   usage and a 9mux preset), CHANGELOG, CONTRIBUTING, CI with the
   go.mod check, develop/master flow, v0.1.0. **Files done:** README,
   CHANGELOG (everything under `[Unreleased]` until v0.1.0),
   CONTRIBUTING (Gitflow, as in 9p), an MIT LICENSE, CI (the dependency
   check, build, vet, gofmt, `go test -race`, a 30-second `FuzzModel`
   run, and the e2e module as its own job) and a release workflow
   (binaries for linux and darwin on amd64 and arm64, as 9ed and 9sh
   publish). **Released as v0.1.0** (2026-12-11), with `master` made
   from `release/0.1.0`.

## 8. Decisions

- **Name:** 9ramfs (module `github.com/sandgorgon/9ramfs`, folder
  `projects/9ramfs`).
- **Dependencies:** the standard library plus 9p and 9auth only.
- **Scope:** family clients, userspace only (see the scope rule at the
  top).
- **Embedded vs daemon:** daemon first. `ramfs` stays free of daemon
  code, so a later 9sh PR can add an in-process `ram()` builtin
  (`bind ram(), /tmp`) that needs no daemon.
- **Upstream:** memfs stays a minimal demo. The server fixes and the
  shared unix listener go into 9p (§6.1).
- **9P2000.u:** complete it in 9p (§6.2), mainly for errno.
- **Persistence:** strictly volatile in v1. An `archive/tar` `-dump
  FILE` (written on exit, loaded on start) can be added later without
  changing anything else.
- **Permissions:** identity comes from the transport (§5.2). `-perm` is
  off by default in v1 and may become the default once identities are
  real everywhere.
- **Stats:** no synthetic files in the tree (`ls -r`, 9vcs walks and
  9mux would all see them). SIGUSR1 logs stats instead. An `aname=ctl`
  attach can be added later if a client needs stats programmatically.
- **9sh `-c`:** added (§6.3).
