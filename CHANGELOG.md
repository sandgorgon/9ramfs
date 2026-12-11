# Changelog

All notable changes to this project are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project intends to follow [Semantic Versioning](https://semver.org/)
once a first tagged release is cut.

## [Unreleased]

## [0.1.2] - 2026-12-11

### Changed

- The end-to-end tests run against 9sh v0.26.1, 9ed v0.19.0 and
  tui v0.20.0. Nothing in 9ramfs itself changes.

## [0.1.1] - 2026-12-11

### Changed

- `9ramfs -version` reports the module version for a `go install`
  build instead of `dev`.
- Requires 9p v0.12.3 and 9auth v0.2.1, documentation releases:
  nothing in 9ramfs changes.
- The end-to-end tests run against 9sh v0.25.0, 9ed v0.18.3 and
  9vcs v0.2.2.
- Release notes come from this CHANGELOG.
- The README points new users at the quick start and 9auth's guide, and
  describes the rest of the 9 family.

## [0.1.0] - 2026-12-11

The first release.

### Added

- `ramfs`: an in-memory `server.FileSystem` for 9p. Rename replaces an
  existing target; files removed while open stay usable through their
  fids; directory reads page from a snapshot; atime, mtime, muid and
  qid versions follow Plan 9; ORCLOSE, DMEXCL and DMAPPEND; symlinks
  on 9P2000.u; typed errors that carry an errno.
- `ramfs.Options`: `Identity` (who an attach acts as), `Access` (what
  it may do), `MaxBytes` and `MaxFiles` limits (ENOSPC), and
  `CheckPerm` for Plan 9 permission checks. `FS.Seed` copies an
  `fs.FS` in; `FS.Stats` and `FS.Usage` report what it holds.
- `cmd/9ramfs`: the daemon. Serves a Unix socket only its own user can
  connect to (`-unix`), with files owned by the peer's user. Also:
  `-seed`, `-max-bytes`, `-max-files`, `-perm` and `-version`; SIGUSR1
  logs stats.
- `-tls`: mutual TLS with 9auth for other machines, with `-identity`
  and `-fingerprint`. A peer's files are owned by the first 16 hex
  digits of its fingerprint, and its `read`, `propose` or `write`
  permission in `authorized-peers` limits what it may do. The file is
  read again for every connection.
- `-tcp`: plain 9P on a loopback address (any address with
  `-insecure`), for 9mux's browse pane and local tools.
- Tests: a conformance suite over the real 9p client, `-race` stress
  tests (in-process and over the wire), a model-based test with the
  `FuzzModel` fuzz target, and an `e2e` module that runs 9sh, 9vcs, 9ed
  and 9pc against a real 9ramfs, with and without `-perm`.
- README, CONTRIBUTING, an MIT LICENSE, CI (build, vet, gofmt, the
  dependency check, `go test -race`, a fuzz smoke run and the e2e
  tests) and a release workflow that publishes binaries for Linux and
  macOS.

[Unreleased]: https://github.com/sandgorgon/9ramfs/compare/v0.1.2...develop
[0.1.2]: https://github.com/sandgorgon/9ramfs/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/sandgorgon/9ramfs/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/sandgorgon/9ramfs/releases/tag/v0.1.0
