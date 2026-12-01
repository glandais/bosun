package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/merge"
	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/source"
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
func follow(ctx context.Context, cfg *Config, hosts []model.Host, match source.MatchFunc, popts format.Options, stdout, stderr io.Writer) int {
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
		return 1
	case ctx.Err() != nil:
		// SIGINT / SIGTERM.
		return 0
	case err == nil:
	case isBrokenPipe(err):
		return 0
	default:
		fmt.Fprintf(stderr, "bosun: %v\n", err)
		return 1
	}
	errsMu.Lock()
	defer errsMu.Unlock()
	if len(failed) > 0 {
		// --no-follow: the failures were already reported by the sink.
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
// the Namer up to date and report host problems on stderr.
type sink struct {
	printer   *format.Printer
	namer     *model.Namer
	stderr    io.Writer
	follow    bool
	hosts     map[string]*hostState
	onAllDown func()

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
		pending:   map[string]*time.Timer{},
	}
	for _, h := range hosts {
		s.hosts[h.Name] = &hostState{target: h.Target}
	}
	return s
}

// Entry implements merge.Sink.
func (s *sink) Entry(e model.Entry) error {
	return s.printer.Print(e, s.namer.Name(e.Container))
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
			s.addContainer(ev.Container)
		}
	case model.EventContainerStop:
		if ev.Container != nil {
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
		}
	}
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
