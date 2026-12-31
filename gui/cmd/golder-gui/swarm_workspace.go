package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/getan/golder/internal/cli/workspacecmd"
	workspacehost "github.com/getan/golder/internal/workspace"
)

// The GUI executable is also the worker workspace bootstrap executable.
func runSwarmWorkspace(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	backend := &workspacehost.Backend{Version: version, Input: os.Stdin, Output: os.Stdout}
	defer backend.Close()
	if code := workspacecmd.Run(ctx, args, os.Stdout, os.Stderr, backend); code != workspacecmd.ExitOK {
		return code
	}
	if err := backend.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return workspacecmd.ExitInterrupted
		}
		fmt.Fprintln(os.Stderr, "golder-gui workspace:", err)
		return workspacecmd.ExitFailure
	}
	return workspacecmd.ExitOK
}
