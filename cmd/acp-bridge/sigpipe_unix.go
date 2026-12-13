//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// ignoreSIGPIPE turns broken-pipe writes on stdout/stderr into ordinary EPIPE
// errors so an editor crash lets Serve finish its shutdown clean-up instead
// of terminating the bridge with signal 13.
func ignoreSIGPIPE() {
	signal.Ignore(syscall.SIGPIPE)
}
