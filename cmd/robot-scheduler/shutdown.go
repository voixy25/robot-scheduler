package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"syscall"
	"time"
)

const (
	// exitInterrupted matches a shell's status for a process ended by SIGINT.
	exitInterrupted = 130
	// shutdownGrace bounds cleanup after SIGINT/SIGTERM, so a stuck camera or
	// sidecar call cannot keep the process alive.
	shutdownGrace = 15 * time.Second
	// httpDrainTimeout lets in-flight dashboard and metrics requests finish
	// before their connections are closed.
	httpDrainTimeout = 3 * time.Second
	// signalEcho absorbs repeats of the first signal: Ctrl-C reaches the whole
	// process group, and supervisors such as run.sh forward a SIGTERM right after.
	signalEcho = 500 * time.Millisecond
)

// watchShutdown runs beside the command. signals must receive every SIGINT and
// SIGTERM, including the first one that cancels ctx. After that first signal it
// forces exit on a later signal (outside the signalEcho window) or when cleanup
// outlasts grace. It returns as soon as finished is closed.
func watchShutdown(ctx context.Context, finished <-chan struct{}, signals <-chan os.Signal,
	grace time.Duration, logger *slog.Logger, exit func(int)) {
	select {
	case <-finished:
		return
	case <-ctx.Done():
	}
	first := time.Now()
	logger.Info("shutting down; press Ctrl-C again to force", "grace", grace)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		select {
		case <-finished:
			return
		case sig := <-signals:
			if time.Since(first) < signalEcho {
				continue
			}
			logger.Warn("second signal; exiting without cleanup", "signal", sig)
			exit(exitCode(sig))
			return
		case <-timer.C:
			logger.Error("shutdown exceeded grace period; exiting", "grace", grace)
			exit(exitInterrupted)
			return
		}
	}
}

// exitCode follows the shell convention 128 + signal number.
func exitCode(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return exitInterrupted
}

// shutdownServer stops accepting connections, waits up to timeout for active
// requests, then closes whatever is still open.
func shutdownServer(server *http.Server, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := server.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(err, server.Close())
	}
	return err
}
