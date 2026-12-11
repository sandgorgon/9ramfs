# Contributing

Thanks for considering a contribution to 9ramfs. One rule shapes the
rest: **9ramfs depends only on the Go standard library, 9p and 9auth.**
Those two are the family's own modules, and neither depends on
anything. Please don't send a PR that adds any other module; CI
refuses one. The `e2e` directory is a separate module so that it can
depend on 9sh, 9vcs and 9ed without 9ramfs doing so.

9ramfs is built for the family's own clients (9p, 9sh, 9mux, 9ed,
9vcs) and runs entirely in userspace. A change made only for another
9P client, or one that needs a kernel mount, FUSE or root, is out of
scope. `PLAN.md` records the design and why it is the way it is.

## Getting started

```
git clone git@github.com:sandgorgon/9ramfs.git
cd 9ramfs
go build ./...
go test ./...
```

No other setup is required. The `e2e` tests download and build 9sh,
9ed and 9pc the first time they run.

## Branching (Gitflow)

This repo follows [Gitflow](https://nvie.com/posts/a-successful-git-branching-model/).
Two branches are permanent; everything else is a short-lived branch
merged in via PR and then deleted.

- **`master`** — release history only. Every commit on it is a
  tagged release (`vX.Y.Z`). Never commit to it directly; it only
  moves via a `release/*` or `hotfix/*` merge.
- **`develop`** — the integration branch, and GitHub's default
  branch. Unreleased work accumulates here, mirrored by the
  `[Unreleased]` section of `CHANGELOG.md`. Never commit to it
  directly either — merge in via PR from a `feature/*` branch.

Short-lived branch types:

| Branch      | Cut from  | Merges into        | Naming             | Purpose                                  |
|-------------|-----------|---------------------|--------------------|-------------------------------------------|
| `feature/*` | `develop` | `develop`           | `feature/<name>`   | New work, in progress or small changes    |
| `release/*` | `develop` | `master` + `develop`| `release/<X.Y.Z>`  | Stabilize a release (version bump, final CHANGELOG edits, no new features) |
| `fix/*`     | `develop` | `develop`           | `fix/<name>`       | Bug fix that isn't urgent enough for a hotfix |
| `hotfix/*`  | `master`  | `master` + `develop`| `hotfix/<name>`    | Urgent production fix, released outside the normal release cycle |

Everyday work (the common case):

```
git checkout develop
git pull
git checkout -b feature/my-change
# ... commit work ...
```

Open the PR against `develop`, not `master`. Once merged, delete the
branch — it's disposable.

Cutting a release:

```
git checkout -b release/X.Y.Z develop
# bump any version references, move CHANGELOG's [Unreleased]
# entries under a new [X.Y.Z] - YYYY-MM-DD heading
git checkout master && git merge --no-ff release/X.Y.Z
git tag vX.Y.Z
git checkout develop && git merge --no-ff release/X.Y.Z
git push origin master develop vX.Y.Z
git branch -d release/X.Y.Z
```

A `hotfix/*` branch follows the same shape but starts from `master`
instead of `develop`, for a fix that can't wait for the next regular
release.

<!-- 9-release-policy:start (the same text is in every 9-family CONTRIBUTING; edit all of them together) -->
## When to release

This repository is one of the [9 family](README.md#the-9-family),
which releases by one policy, so a release always means something to
the people who install it:

- **Keep the development branch current; release for users.**
  Dependency bumps, test pins and documentation can land at any time.
  A release is tagged only for a change this project's users would
  notice: a feature, a fix, a breaking change, or a fix in a dependency
  that reaches them. A change that is only a dependency bump or only
  documentation waits for the next real release. (Go builds with the
  newest version of a library that anything requires, so a program
  needn't be released just to use a newer library.)
- **Batch.** Let changes collect, and release related repositories
  together, as one set, rather than one release per change.
- **Make breaking changes stand out.** A change that can break a user's
  setup or scripts goes first in its CHANGELOG entry, under
  `### Breaking`, with the one line that fixes it. Group them into as
  few releases as possible.
- **Check what users will see.** A change to how something looks is
  checked on screen, in both light and dark terminals, before its
  release, not only by tests.
- **After a release,** update the versions in 9ramfs's `e2e/go.mod` and
  run its end-to-end tests. That file is the one record of which versions
  were tested together, so don't repeat them in a README.
- **Say when a release needs a newer sibling,** in its CHANGELOG entry:
  which one, and from what version.
<!-- 9-release-policy:end -->

## Before you send a PR

Run the same checks CI runs:

```
go build ./...
go vet ./...
gofmt -l .          # should print nothing
go test -race ./...
go test -run='^$' -fuzz='^FuzzModel$' -fuzztime=30s ./ramfs
(cd e2e && go vet ./... && go test ./...)
```

## What to send

- **Bug fixes**, with a test that fails before the fix and passes
  after. If a family client misbehaves against 9ramfs, an `e2e` test
  that runs the real client is the best proof.
- **Changes to filesystem behaviour**: add a case to
  `internal/conformance` when it is a 9P rule, and teach the model in
  `ramfs/model_test.go` when it changes what an operation does, so the
  model test keeps checking it.
- **New dependencies**: won't be merged (see above).

## Documentation

Every user-visible change belongs in the docs as well as the code:

- A flag: the [Flags](README.md#flags) table, and the command's doc
  comment in `cmd/9ramfs/main.go`.
- A behaviour, or a new limit: [How it behaves](README.md#how-it-behaves)
  or [Known limitations](README.md#known-limitations).
- Something a user would do with it: a [recipe](README.md#recipes),
  checked against a real 9sh.
- The [CHANGELOG](CHANGELOG.md), under `[Unreleased]`: what changed for
  the user, and why. A release's notes are its CHANGELOG section.
- The "The 9 family" section of the README is the same in every
  9-family repository, between `9-family:start` and `9-family:end`
  markers. Change it in all of them at once.

## Code conventions

- `gofmt`-formatted, doc comments on every exported identifier, no
  comments that restate the code.
- `ramfs` holds no daemon code: no flags, listeners or logging. It is
  meant to be embedded too (a 9sh `ram()` builtin, say).
- Every error `ramfs` returns is one of the `*Error` values in
  `errors.go`, each with an errno. The wire stress test fails on any
  other error reaching a client.
- Error messages reach clients verbatim, so keep them short and free
  of local paths or internal state.

## Reporting issues

Open a GitHub issue with what you expected, what happened, and the
client and command that showed it (a 9sh script, a 9pc command or a 9P
message sequence).
