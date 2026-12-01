package app

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/pflag"

	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/merge"
)

// Commands.
const (
	CmdFollow  = "follow"
	CmdList    = "ls"
	CmdVersion = "version"
)

// Config is the parsed command line.
type Config struct {
	// Command is CmdFollow (default), CmdList or CmdVersion.
	Command string
	// Hosts are the raw --host values (model.ParseHosts merges BOSUN_HOSTS).
	Hosts []string
	// Stacks / Containers are the raw --stack / --container patterns.
	Stacks, Containers []string
	// Since is the startup backlog window (--since, default 2m).
	Since time.Duration
	// NoFollow prints the backlog and exits.
	NoFollow bool
	// Color is "auto", "always" or "never".
	Color string
	// Raw prints application lines untouched.
	Raw bool
	// UTC shows times in UTC.
	UTC bool
	// Window is the live reorder window (hidden flag --reorder-window,
	// default merge.DefaultWindow).
	Window time.Duration
}

const usageHead = `bosun follows the logs of all Docker containers of one or more hosts,
pretty-printed and merged into one time-ordered stream.

Usage:
  bosun [flags]          follow logs (default command)
  bosun ls [flags]       list the containers that match the filters, then exit
  bosun version          print the version

Flags:
`

const usageTail = `
Several values of the same flag are OR-ed; different flags are AND-ed.
Patterns are case-insensitive globs (path.Match); a pattern without glob
characters is a substring match.

Environment:
  BOSUN_HOSTS   comma separated hosts, used when no --host is given
  NO_COLOR      disables colours in --color auto mode
`

func usageErrorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

func newFlagSet(cfg *Config) *pflag.FlagSet {
	fs := pflag.NewFlagSet("bosun", pflag.ContinueOnError)
	fs.SortFlags = false
	fs.StringArrayVarP(&cfg.Hosts, "host", "H", nil, `Docker `+"`target`"+`: "local", "user@host" or "ssh://user@host[:port]" (repeatable; default local)`)
	fs.StringArrayVarP(&cfg.Stacks, "stack", "s", nil, "only stacks matching `pattern` (repeatable)")
	fs.StringArrayVarP(&cfg.Containers, "container", "c", nil, "only containers whose name or service matches `pattern` (repeatable)")
	fs.DurationVar(&cfg.Since, "since", 2*time.Minute, "backlog shown at startup")
	fs.BoolVar(&cfg.NoFollow, "no-follow", false, "print the backlog and exit")
	fs.StringVar(&cfg.Color, "color", format.ColorAuto, "colour `mode`: auto, always or never")
	fs.BoolVar(&cfg.Raw, "raw", false, "print the application line untouched")
	fs.BoolVar(&cfg.UTC, "utc", false, "show times in UTC instead of local time")
	fs.DurationVar(&cfg.Window, "reorder-window", merge.DefaultWindow, "live reorder window across containers (negative disables)")
	_ = fs.MarkHidden("reorder-window")
	return fs
}

// ParseArgs parses args (without the program name) with spf13/pflag.
// "-h/--help" returns a nil *Config and nil error after printing usage to
// stdout. Usage errors are returned (Main prints them and exits 2).
func ParseArgs(args []string, stdout io.Writer) (*Config, error) {
	cfg := &Config{}
	fs := newFlagSet(cfg)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			printUsage(stdout, fs)
			return nil, nil
		}
		return nil, err
	}
	rest := fs.Args()
	cfg.Command = CmdFollow
	if len(rest) > 0 {
		switch rest[0] {
		case CmdList, CmdVersion:
			cfg.Command = rest[0]
		case "help":
			if len(rest) == 1 {
				printUsage(stdout, fs)
				return nil, nil
			}
			return nil, usageErrorf("unexpected argument %q", rest[1])
		default:
			return nil, usageErrorf("unknown command %q (want ls or version)", rest[0])
		}
		if len(rest) > 1 {
			return nil, usageErrorf("unexpected argument %q", rest[1])
		}
	}
	switch cfg.Color {
	case format.ColorAuto, format.ColorAlways, format.ColorNever:
	default:
		return nil, usageErrorf("invalid --color value %q (want auto, always or never)", cfg.Color)
	}
	if cfg.Since < 0 {
		return nil, usageErrorf("--since must not be negative")
	}
	return cfg, nil
}

func printUsage(w io.Writer, fs *pflag.FlagSet) {
	_, _ = io.WriteString(w, usageHead)
	_, _ = io.WriteString(w, fs.FlagUsages())
	_, _ = io.WriteString(w, usageTail)
}
