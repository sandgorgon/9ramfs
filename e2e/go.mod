module github.com/sandgorgon/9ramfs/e2e

go 1.26.5

require (
	github.com/sandgorgon/9p v0.12.1
	github.com/sandgorgon/9vcs v0.2.0
	github.com/sandgorgon/tui v0.19.0
)

require (
	github.com/sandgorgon/9auth v0.1.0 // indirect
	github.com/sandgorgon/9ed v0.18.1 // indirect
	github.com/sandgorgon/9ramfs v0.0.0 // indirect
	github.com/sandgorgon/9sh v0.24.0 // indirect
)

tool (
	github.com/sandgorgon/9ed/cmd/9ed
	github.com/sandgorgon/9p/cmd/9pc
	github.com/sandgorgon/9ramfs/cmd/9ramfs
	github.com/sandgorgon/9sh/cmd/9sh
)

// The e2e tests always test this checkout of 9ramfs.
replace github.com/sandgorgon/9ramfs => ../
