package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/merge"
	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/source"
	"github.com/glandais/bosun/internal/status"
)

// Seams replaced by tests.
var (
	runSource  = source.Run
	listSource = source.List
)

// removeDelay is how long a stopped container keeps counting as a member of
// its service for naming, so that names do not flap during rolling updates.
var removeDelay = 10 * time.Second

// stopWait bounds the wait for the sources to wind down after the output
// ended (ssh processes are terminated, then killed after 2 s).
const stopWait = 3 * time.Second

// errNoHost ends the follow command when no host could be reached at
// startup.
var errNoHost = errors.New("no host could be reached")

// follow runs the default command and returns the exit code.
func follow(ctx context.Context, cfg *Config, hosts []model.Host, match source.MatchFunc, popts format.Options, stdout, stderr io.Writer, rep *status.Reporter) int {
	rep.Report(status.Working, "Reading recent logs")
	t0 := time.Now()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	ch := make(chan model.Event, 1024)
	sopts := source.Options{
		Match:  match,
		Since:  t0.Add(-cfg.Since),
		Until:  t0,
		Follow: !cfg.NoFollow,
	}
	var (
		wg     sync.WaitGroup
		errsMu sync.Mutex
		failed = map[string]error{}
	)
	for _, h := range hosts {
		wg.Go(func() {
			if err := runSource(runCtx, h, sopts, ch); err != nil && runCtx.Err() == nil {
				errsMu.Lock()
				failed[h.Name] = err
				errsMu.Unlock()
			}
		})
	}
	sourcesDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
		close(sourcesDone)
	}()

	s := newSink(hosts, popts, stdout, stderr, !cfg.NoFollow, func() { cancel(errNoHost) })
	s.status = rep
	defer s.stop()
	err := merge.Run(runCtx, ch, merge.Options{Hosts: len(hosts), Window: cfg.Window}, s)
	cause := context.Cause(runCtx)
	cancel(nil)
	select {
	case <-sourcesDone:
	case <-time.After(stopWait):
	}

	switch {
	case errors.Is(cause, errNoHost):
		fmt.Fprintf(stderr, "bosun: %v\n", errNoHost)
		rep.Report(status.Error, errNoHost.Error())
		return 1
	case ctx.Err() != nil:
		// SIGINT / SIGTERM.
		return 0
	case err == nil:
	case isBrokenPipe(err):
		return 0
	default:
		fmt.Fprintf(stderr, "bosun: %v\n", err)
		rep.Report(status.Error, err.Error())
		return 1
	}
	errsMu.Lock()
	defer errsMu.Unlock()
	if len(failed) > 0 {
		// --no-follow: the failures were already printed by the sink.
		rep.Report(status.Error, fmt.Sprintf("%d of %s failed", len(failed), plural(len(hosts), "host")))
		return 1
	}
	return 0
}

// hostState tracks what the sink knows about one host.
type hostState struct {
	target      string
	up, down    bool
	everUp      bool
	backlogDone bool
}

// sink receives merge.Run's output: entries go to the Printer, notices keep
// the Namer up to date, report host problems on stderr and refresh the
// terminal status.
type sink struct {
	printer   *format.Printer
	namer     *model.Namer
	stderr    io.Writer
	follow    bool
	hosts     map[string]*hostState
	onAllDown func()
	status    *status.Reporter
	running   map[string]struct{} // Keys of the followed containers
	live      bool                // the backlog phase is over
	utc       bool
	errors    int    // live lines at level ERROR or FATAL
	lastError string // time and source of the last one

	mu      sync.Mutex
	pending map[string]*time.Timer // container Key -> delayed Namer.Remove
	stopped bool
}

func newSink(hosts []model.Host, popts format.Options, stdout, stderr io.Writer, follow bool, onAllDown func()) *sink {
	s := &sink{
		printer:   format.NewPrinter(stdout, popts),
		namer:     model.NewNamer(len(hosts) > 1),
		stderr:    stderr,
		follow:    follow,
		hosts:     map[string]*hostState{},
		onAllDown: onAllDown,
		utc:       popts.UTC,
		running:   map[string]struct{}{},
		pending:   map[string]*time.Timer{},
	}
	for _, h := range hosts {
		s.hosts[h.Name] = &hostState{target: h.Target}
	}
	return s
}

// Entry implements merge.Sink.
func (s *sink) Entry(e model.Entry) error {
	name := s.namer.Name(e.Container)
	if err := s.printer.Print(e, name); err != nil {
		return err
	}
	if s.status != nil && s.follow && !e.Backlog {
		s.countError(e, name)
	}
	return nil
}

// countError updates the terminal status when e is an error line. The level
// is parsed here because the Printer does not look for it with --raw.
func (s *sink) countError(e model.Entry, name string) {
	switch format.Parse(format.StripANSI(e.Line)).Level {
	case format.LevelError, format.LevelFatal:
	default:
		return
	}
	t := e.Time.Local()
	if s.utc {
		t = e.Time.UTC()
	}
	s.errors++
	s.lastError = t.Format("15:04") + " " + name
	if msg := s.statusMessage(); msg != "" {
		s.status.ReportThrottled(status.Working, msg)
	}
}

// Notice implements merge.Sink.
func (s *sink) Notice(ev model.Event) {
	st := s.hosts[ev.Host]
	if st == nil {
		st = &hostState{}
		s.hosts[ev.Host] = st
	}
	switch ev.Kind {
	case model.EventContainerStart:
		if ev.Container != nil {
			s.running[ev.Container.Key()] = struct{}{}
			s.addContainer(ev.Container)
		}
	case model.EventContainerStop:
		if ev.Container != nil {
			delete(s.running, ev.Container.Key())
			s.removeContainer(ev.Container)
		}
	case model.EventHostUp:
		if st.down {
			s.report(ev.Host, "reconnected")
		}
		st.up, st.down, st.everUp = true, false, true
	case model.EventHostDown:
		msg := s.errText(st, ev.Err)
		if s.follow {
			msg += " (retrying)"
		}
		s.report(ev.Host, msg)
		st.up, st.down = false, true
	case model.EventWarning:
		s.report(ev.Host, s.errText(st, ev.Err))
	case model.EventBacklogDone:
		st.backlogDone = true
		if s.follow && s.onAllDown != nil && s.allDown() {
			s.onAllDown()
			return
		}
	}
	s.reportStatus()
}

// Live implements merge.Sink.
func (s *sink) Live() {
	s.live = true
	s.reportStatus()
}

// reportStatus tells the terminal what is being followed, once the backlog
// is printed (until then the initial report stands).
func (s *sink) reportStatus() {
	if msg := s.statusMessage(); msg != "" {
		s.status.Report(status.Working, msg)
	}
}

// statusMessage describes what is being followed, or returns "" when there
// is nothing to report yet.
func (s *sink) statusMessage() string {
	if !s.follow || !s.live {
		return ""
	}
	var down []string
	for name, st := range s.hosts {
		if st.down {
			down = append(down, name)
		}
	}
	msg := "Following " + plural(len(s.running), "container")
	if len(s.hosts) > 1 {
		msg += " on " + plural(len(s.hosts), "host")
	}
	if s.errors > 0 {
		msg += ", " + plural(s.errors, "error") + ", last " + s.lastError
	}
	if len(down) > 0 {
		sort.Strings(down)
		msg += ", unreachable: " + strings.Join(down, ", ")
	}
	return msg
}

// allDown reports whether every host finished its startup without ever
// being reached.
func (s *sink) allDown() bool {
	for _, st := range s.hosts {
		if !st.backlogDone || st.everUp {
			return false
		}
	}
	return true
}

// errText renders err without the host target prefix the sources put in
// their errors (the host name is printed already).
func (s *sink) errText(st *hostState, err error) string {
	if err == nil {
		return "unknown error"
	}
	msg := strings.TrimSpace(err.Error())
	if st.target != "" {
		msg = strings.TrimPrefix(msg, st.target+": ")
	}
	return msg
}

func (s *sink) report(host, msg string) {
	_, _ = fmt.Fprintf(s.stderr, "bosun: %s: %s\n", host, msg)
}

func (s *sink) addContainer(c *model.Container) {
	s.mu.Lock()
	if t := s.pending[c.Key()]; t != nil {
		t.Stop()
		delete(s.pending, c.Key())
	}
	s.mu.Unlock()
	s.namer.Add(c)
	// Size the source column before the first line (the backlog of all
	// containers starts after every start notice).
	s.printer.Reserve(s.namer.Name(c))
}

// removeContainer forgets c after removeDelay, unless it starts again.
func (s *sink) removeContainer(c *model.Container) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	key := c.Key()
	if t := s.pending[key]; t != nil {
		t.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(removeDelay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending[key] == t {
			delete(s.pending, key)
			s.namer.Remove(c)
		}
	})
	s.pending[key] = t
}

// stop cancels the pending removals.
func (s *sink) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for k, t := range s.pending {
		t.Stop()
		delete(s.pending, k)
	}
}
