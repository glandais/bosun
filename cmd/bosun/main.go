// Command bosun follows the logs of all Docker containers of one or more
// hosts, pretty-printed and merged into one stream.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/glandais/bosun/internal/app"
	"github.com/glandais/bosun/internal/source"
)

// Set by the release build: -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// shutdownGrace is how long a clean shutdown may take after a signal.
const shutdownGrace = 5 * time.Second

func main() {
	// SIGHUP (terminal closed, SSH session lost) takes the same clean path.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-ctx.Done()
		// Restore the default handling so that a second signal kills the
		// process, and give up after a grace period when the shutdown is
		// stuck (e.g. a blocked write to a stdout nobody reads).
		stop()
		time.Sleep(shutdownGrace)
		source.CleanupForwards()
		os.Exit(130)
	}()
	// Receive SIGPIPE instead of dying from it, so that writes to a closed
	// stdout return EPIPE and Main can exit cleanly.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	code := app.Main(ctx, os.Args[1:], os.Stdout, os.Stderr, app.BuildInfo{Version: version, Commit: commit, Date: date})
	stop()
	os.Exit(code)
}
