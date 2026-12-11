module github.com/sandgorgon/9ramfs

go 1.26

require github.com/sandgorgon/9p v0.10.0

// Temporary, until 9p v0.11.0 (sandgorgon/9p#10) is released: build
// against the local checkout that has the server teardown fix.
replace github.com/sandgorgon/9p => ../9p
