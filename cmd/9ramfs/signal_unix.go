//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// statsSignal delivers SIGUSR1, which asks the daemon to log stats.
func statsSignal() <-chan os.Signal {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR1)
	return c
}
