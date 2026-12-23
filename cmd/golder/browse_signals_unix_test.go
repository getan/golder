//go:build unix

package main

import (
	"syscall"
	"testing"
)

func TestBrowseTerminationHandlesHangup(t *testing.T) {
	var hup, term bool
	for _, sig := range browseTerminationSignals() {
		hup = hup || sig == syscall.SIGHUP
		term = term || sig == syscall.SIGTERM
	}
	if !hup || !term {
		t.Fatal("browser pane does not handle normal termination and hangup")
	}
}
