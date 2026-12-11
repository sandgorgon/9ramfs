//go:build !unix

package main

import "os"

// statsSignal never delivers: there is no SIGUSR1 here.
func statsSignal() <-chan os.Signal { return nil }
