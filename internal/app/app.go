// Package app wires everything together: flag parsing, the follow command
// (default), "ls" and "version".
//
// The other packages must not import it.
//
// Follow pipeline:
//
//	T0 := time.Now()
//	hosts  := model.ParseHosts(cfg.Hosts, $BOSUN_HOSTS)
//	match  := filter.Compile(cfg.Stacks, cfg.Containers)
//	events := make(chan model.Event, 1024)
//	for each host: go source.Run(ctx, host, source.Options{Match: match.Match,
//	        Since: T0.Add(-cfg.Since), Until: T0, Follow: !cfg.NoFollow}, events)
//	go func() { wait all Run; close(events) }()
//	merge.Run(ctx, events, merge.Options{Hosts: len(hosts), Window: cfg.Window}, sink)
//	cancel ctx when merge.Run returns (so the sources stop sending)
//
// The sink keeps a model.Namer up to date from the container start / stop
// notices, prints host problems and warnings to stderr, and prints entries
// with a format.Printer.
//
// When stderr is a terminal, follow and ls also report their state to it
// (package status, OSC 7501).
//
// Exit codes: 0 on success, on SIGINT/SIGTERM and when stdout is closed
// (bosun | head: cmd/bosun catches SIGPIPE so that writes return EPIPE);
// 1 on runtime errors (with --no-follow or ls: a host failed; when
// following: no host could be reached at all); 2 on usage errors.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"

	"github.com/glandais/bosun/internal/filter"
	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/status"
)

// BuildInfo is set by cmd/bosun from linker flags.
type BuildInfo struct {
	Version, Commit, Date string
}

// Seams replaced by tests.
var (
	getenv        = os.Getenv
	statusEnabled = status.Enabled
)

// Main runs bosun and returns the process exit code: 0 success (including
// EPIPE and signal-driven stop), 1 runtime error (e.g. ls could not reach a
// host), 2 usage error. ctx is cancelled on SIGINT/SIGTERM by cmd/bosun.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer, info BuildInfo) int {
	cfg, err := ParseArgs(args, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "bosun: %v\nRun 'bosun --help' for usage.\n", err)
		return 2
	}
	if cfg == nil {
		return 0
	}
	if cfg.Command == CmdVersion {
		_, err := fmt.Fprintf(stdout, "bosun %s (commit %s, built %s, %s)\n", info.Version, info.Commit, info.Date, runtime.Version())
		if err != nil && !isBrokenPipe(err) {
			return 1
		}
		return 0
	}

	hosts, err := model.ParseHosts(cfg.Hosts, getenv("BOSUN_HOSTS"))
	if err != nil {
		fmt.Fprintf(stderr, "bosun: %v\n", err)
		return 2
	}
	m, err := filter.Compile(cfg.Stacks, cfg.Containers)
	if err != nil {
		fmt.Fprintf(stderr, "bosun: %v\n", err)
		return 2
	}

	// Reports go to stderr so that they never end up in piped logs.
	var rep *status.Reporter
	if statusEnabled(stderr, getenv) {
		rep = status.New(stderr)
	}

	if cfg.Command == CmdList {
		return reportEnd(ctx, rep, list(ctx, hosts, m.Match, stdout, stderr, rep))
	}

	out, _ := stdout.(*os.File)
	color, err := format.ColorEnabled(cfg.Color, out, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "bosun: %v\n", err)
		return 2
	}
	popts := format.Options{Color: color, Raw: cfg.Raw, UTC: cfg.UTC}
	return reportEnd(ctx, rep, follow(ctx, cfg, hosts, m.Match, popts, stdout, stderr, rep))
}

// reportEnd reports the final state of a command that returned code, and
// returns code. Failures were already reported, with their message, by the
// command itself.
func reportEnd(ctx context.Context, rep *status.Reporter, code int) int {
	switch {
	case code != 0:
	case ctx.Err() != nil:
		rep.Report(status.Idle, "")
	default:
		rep.Report(status.Done, "")
	}
	return code
}

// plural returns "1 noun" or "n nouns".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// isBrokenPipe reports whether err comes from writing to a closed pipe.
func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed)
}
