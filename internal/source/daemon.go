package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/glandais/bosun/internal/model"
)

// Daemon is a connection to the Docker daemon of one host. It is safe for
// concurrent use (the moby client is), so several log requests may run in
// parallel on one Daemon; each streaming request holds its own HTTP
// connection.
type Daemon struct {
	host model.Host
	cli  *client.Client
	fwd  *sshForward // remote host reached through a socket forward
}

// forwardArgv builds the socket forward command (replaced by tests).
var forwardArgv = ForwardCommand

// Connect builds a client for host and checks it with a ping, which also
// negotiates the API version (the moby client negotiates on the first
// request by default; daemons from API 1.49 to 1.57 must work, the client
// supports 1.40 to 1.57). timeout bounds each connection attempt and its
// ping (0 = DefaultConnectTimeout); ctx still bounds everything.
//
// Local host: client.FromEnv (DOCKER_HOST, DOCKER_API_VERSION, TLS env), so
// the default is the local unix socket. An ssh:// DOCKER_HOST is not
// supported for "local" (use --host instead).
//
// Remote host, two transports tried in order:
//  1. one ssh process forwarding the remote RemoteSocket to a private local
//     unix socket (ForwardCommand). All HTTP connections share its single
//     ssh connection.
//  2. if the forward came up but the daemon could not be reached through it
//     (other socket path, forwarding disabled, permission denied...), one
//     "ssh ... docker system dial-stdio" process per HTTP connection
//     (NewSSHDialer), whose errors carry the remote docker message.
//
// If the ssh connection itself fails (unreachable host, authentication),
// the second transport is not tried.
//
// Errors are returned with the host target in their text, e.g.
// "ssh://user@server1: permission denied while trying to connect to the
// Docker daemon socket". On error nothing is left open.
func Connect(ctx context.Context, host model.Host, timeout time.Duration) (*Daemon, error) {
	if timeout <= 0 {
		timeout = DefaultConnectTimeout
	}
	if host.Local {
		cli, err := client.New(client.FromEnv)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", host.Target, err)
		}
		if err := ping(ctx, cli, timeout, nil, host); err != nil {
			return nil, err
		}
		return &Daemon{host: host, cli: cli}, nil
	}

	fwd, err := startForward(ctx, host, timeout, forwardArgv)
	if err == nil {
		cli, cerr := client.New(
			client.WithHost("http://docker.invalid"),
			client.WithDialContext(fwd.Dial),
		)
		if cerr == nil {
			if perr := ping(ctx, cli, timeout, nil, host); perr == nil {
				return &Daemon{host: host, cli: cli, fwd: fwd}, nil
			}
		}
		_ = fwd.Close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var died errForwardDied
	if errors.As(err, &died) {
		return nil, died.err
	}

	secs := max(int(timeout/time.Second), 1)
	rec := &transportErrors{}
	cli, err := client.New(
		client.WithHost("http://docker.invalid"),
		client.WithDialContext(rec.wrap(NewSSHDialer(host, secs))),
	)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", host.Target, err)
	}
	if err := ping(ctx, cli, timeout, rec, host); err != nil {
		return nil, err
	}
	return &Daemon{host: host, cli: cli}, nil
}

// ping checks cli (and negotiates the API version). On error cli is closed.
func ping(ctx context.Context, cli *client.Client, timeout time.Duration, rec *transportErrors, host model.Host) error {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := cli.Ping(pctx, client.PingOptions{NegotiateAPIVersion: true})
	if err == nil {
		return nil
	}
	_ = cli.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The moby client replaces some transport errors with a generic
	// "Cannot connect to the Docker daemon" message; the ssh transport
	// error (ssh or remote docker stderr) is more useful.
	if rec != nil {
		if terr := rec.get(); terr != nil {
			return terr
		}
	}
	return fmt.Errorf("%s: %w", host.Target, err)
}

// transportErrors remembers the last error of a remote transport (dial or
// read failure), which already carries the host target in its text.
type transportErrors struct {
	mu   sync.Mutex
	last error
}

func (t *transportErrors) set(err error) {
	if err == nil || errors.Is(err, net.ErrClosed) || err == io.EOF || //nolint:errorlint // only a bare EOF is benign

		errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.Canceled) {
		return
	}
	t.mu.Lock()
	t.last = err
	t.mu.Unlock()
}

func (t *transportErrors) get() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// wrap records the errors of the connections made by dial.
func (t *transportErrors) wrap(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			t.set(err)
			return nil, err
		}
		return &recordingConn{Conn: c, rec: t}, nil
	}
}

type recordingConn struct {
	net.Conn
	rec *transportErrors
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.rec.set(err)
	}
	return n, err
}

func (c *recordingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.rec.set(err)
	}
	return n, err
}

// Close releases the client, its idle connections and the ssh processes
// of the host. In-flight requests are ended by cancelling their contexts.
func (d *Daemon) Close() error {
	if d == nil || d.cli == nil {
		return nil
	}
	err := d.cli.Close()
	if d.fwd != nil {
		_ = d.fwd.Close()
	}
	return err
}

// Host returns the host this daemon belongs to.
func (d *Daemon) Host() model.Host { return d.host }

// APIVersion returns the negotiated API version (valid after Connect).
func (d *Daemon) APIVersion() string {
	if d == nil || d.cli == nil {
		return ""
	}
	return d.cli.ClientVersion()
}

// Containers lists the running containers selected by match (nil = all),
// sorted by Stack, Service, Name. Each one is inspected to learn whether it
// has a TTY (Config.Tty), which decides how its log stream is decoded. A
// container that disappears between list and inspect is skipped silently.
// Container.Host is set to d.Host().Name.
func (d *Daemon) Containers(ctx context.Context, match MatchFunc) ([]*model.Container, error) {
	res, err := d.cli.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("status", "running"),
	})
	if err != nil {
		return nil, fmt.Errorf("%s: list containers: %w", d.host.Target, err)
	}
	var (
		mu      sync.Mutex
		out     []*model.Container
		wg      sync.WaitGroup
		sem     = make(chan struct{}, 8)
		firstEr error
	)
	for _, it := range res.Items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, err := d.Inspect(ctx, it.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				if match == nil || match(c) {
					out = append(out, c)
				}
			case IsNotFound(err):
				// vanished between list and inspect
			case firstEr == nil:
				firstEr = err
			}
		}()
	}
	wg.Wait()
	if firstEr != nil {
		return nil, firstEr
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Stack != b.Stack {
			return a.Stack < b.Stack
		}
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		return a.Name < b.Name
	})
	return out, nil
}

// Inspect returns the container with the given ID (running or not), built
// like Containers does. Used when an events "start" arrives.
func (d *Daemon) Inspect(ctx context.Context, id string) (*model.Container, error) {
	c, _, err := d.inspect(ctx, id)
	return c, err
}

// inspect also reports whether the container is currently running.
func (d *Daemon) inspect(ctx context.Context, id string) (*model.Container, bool, error) {
	res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, false, fmt.Errorf("%s: inspect %s: %w", d.host.Target, shortID(id), err)
	}
	ic := res.Container
	var labels map[string]string
	tty := false
	if ic.Config != nil {
		labels = ic.Config.Labels
		tty = ic.Config.Tty
	}
	image := ""
	if ic.Config != nil {
		image = ic.Config.Image
	}
	running := ic.State != nil && ic.State.Running
	return model.NewContainer(d.host.Name, ic.ID, ic.Name, image, labels, tty), running, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// IsNotFound reports whether err is a "no such container" API error.
func IsNotFound(err error) bool {
	return err != nil && cerrdefs.IsNotFound(err)
}

// isAPIError reports whether err is an error answered by the daemon itself
// (an HTTP error status), as opposed to a transport failure.
func isAPIError(err error) bool {
	return cerrdefs.IsNotFound(err) || cerrdefs.IsInvalidArgument(err) ||
		cerrdefs.IsInternal(err) || cerrdefs.IsNotImplemented(err) ||
		cerrdefs.IsConflict(err) || cerrdefs.IsPermissionDenied(err) ||
		cerrdefs.IsFailedPrecondition(err)
}

// LogRequest describes one logs API call.
type LogRequest struct {
	// Since / Until are inclusive bounds on the Docker timestamp, sent with
	// model.APITime; the zero time means "no bound".
	Since, Until time.Time
	// Follow keeps the stream open for new lines (follow=1).
	Follow bool
	// Backlog is copied into every produced Entry.Backlog.
	Backlog bool
}

// Logs performs one logs request on c and calls emit for every line, in
// stream order, from the calling goroutine. It blocks until the stream
// ends (container stopped, or end of the requested window when not
// following), ctx is done, or emit returns an error.
//
// Decoding:
//   - timestamps=1, stdout=1, stderr=1 always.
//   - c.TTY=false: the body is the multiplexed stdcopy format (8-byte frame
//     headers, stream 1 = stdout, 2 = stderr); demultiplex it (with
//     stdcopy.StdCopy into two line splitters, or an equivalent demuxer)
//     keeping each line's stream. c.TTY=true: raw stream, all lines are
//     Stdout.
//   - each line is "<RFC3339Nano timestamp> <content>\n"; parse the
//     timestamp with model.ParseDockerTime, strip one trailing "\n" and an
//     optional "\r" before it. Lines longer than 1 MiB are cut into several
//     entries carrying the same timestamp rather than failing. A line whose
//     timestamp cannot be parsed is kept with the timestamp of the previous
//     line of the same request (or Since, or time.Now().UTC()) and the whole
//     raw text as Line: content is never dropped.
//
// emit receives Entry values with Container=c and Backlog=req.Backlog; the
// caller applies the Cursor. Return value: nil on normal end of stream,
// ctx.Err() when ctx is done, emit's error as-is, otherwise the API or read
// error (callers use IsNotFound / errors from the client to decide whether
// to retry).
func (d *Daemon) Logs(ctx context.Context, c *model.Container, req LogRequest, emit func(model.Entry) error) error {
	rc, err := d.cli.ContainerLogs(ctx, c.ID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		Follow:     req.Follow,
		Since:      model.APITime(req.Since),
		Until:      model.APITime(req.Until),
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: logs of %s: %w", d.host.Target, c.Name, err)
	}
	defer func() { _ = rc.Close() }()
	err = decodeLogs(rc, c, req, emit)
	var ee errEmit
	switch {
	case errors.As(err, &ee):
		return ee.err
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	}
	return err
}

// maxLine is the longest line content delivered as one Entry; longer lines
// are cut into several entries carrying the same timestamp.
const maxLine = 1 << 20

// errEmit wraps an error returned by the emit callback so that it can be
// told apart from read errors and returned as-is.
type errEmit struct{ err error }

func (e errEmit) Error() string { return e.err.Error() }
func (e errEmit) Unwrap() error { return e.err }

// logDecoder turns the timestamped byte stream of one request into entries.
type logDecoder struct {
	c       *model.Container
	backlog bool
	emit    func(model.Entry) error
	last    time.Time // timestamp of the previous line
}

// decodeLogs reads r (multiplexed unless c.TTY) and emits one Entry per line.
func decodeLogs(r io.Reader, c *model.Container, req LogRequest, emit func(model.Entry) error) error {
	dec := &logDecoder{c: c, backlog: req.Backlog, emit: emit, last: req.Since}
	if c.TTY {
		sp := &lineSplitter{dec: dec, stream: model.Stdout}
		_, err := io.Copy(sp, r)
		if err == nil {
			err = sp.flush()
		}
		return err
	}
	so := &lineSplitter{dec: dec, stream: model.Stdout, framed: true}
	se := &lineSplitter{dec: dec, stream: model.Stderr, framed: true}
	_, err := stdcopy.StdCopy(so, se, r)
	if err == nil {
		if err = so.flush(); err == nil {
			err = se.flush()
		}
	}
	return err
}

// lineSplitter is an io.Writer that cuts its input into lines.
type lineSplitter struct {
	dec    *logDecoder
	stream model.Stream
	buf    []byte
	cont   bool      // buf continues a line that was already cut
	ts     time.Time // timestamp of the cut line, when cont

	// framed is set for multiplexed streams, where every Write is one
	// stdcopy frame. Docker stores lines longer than 16 KiB as partial
	// messages and, with timestamps on, writes each chunk as its own frame
	// with its own "<RFC3339Nano> " prefix and no newline. partial records
	// that the previous frame ended without a newline, so the next frame
	// starts with such a prefix, which is dropped.
	framed  bool
	partial bool
}

func (s *lineSplitter) Write(p []byte) (int, error) {
	n := len(p)
	if s.framed && n > 0 {
		endsLine := p[n-1] == '\n'
		if s.partial {
			p = stripTimestamp(p)
		}
		s.partial = !endsLine
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.buf = append(s.buf, p...)
			p = nil
			// Cut over-long lines (the timestamp prefix is small).
			for len(s.buf) >= maxLine+64 {
				if err := s.cut(maxLine); err != nil {
					return 0, err
				}
			}
			break
		}
		s.buf = append(s.buf, p[:i]...)
		p = p[i+1:]
		for len(s.buf) >= maxLine+64 {
			if err := s.cut(maxLine); err != nil {
				return 0, err
			}
		}
		if err := s.line(s.buf); err != nil {
			return 0, err
		}
		s.buf = s.buf[:0]
		s.cont = false
	}
	return n, nil
}

// cut emits the first n bytes of the buffer as a partial line.
func (s *lineSplitter) cut(n int) error {
	err := s.line(s.buf[:n])
	s.buf = append(s.buf[:0], s.buf[n:]...)
	s.cont = true
	return err
}

// flush emits a trailing line that has no newline.
func (s *lineSplitter) flush() error {
	if len(s.buf) == 0 {
		return nil
	}
	err := s.line(s.buf)
	s.buf = s.buf[:0]
	s.cont = false
	return err
}

// line emits one line (raw includes the timestamp prefix unless s.cont).
func (s *lineSplitter) line(raw []byte) error {
	d := s.dec
	if s.cont && len(raw) == 0 {
		return nil
	}
	var ts time.Time
	var text string
	switch {
	case s.cont:
		ts, text = s.ts, string(raw)
	default:
		ts, text = d.parse(raw)
		s.ts = ts
	}
	if s.cont || len(text) <= maxLine {
		return s.send(ts, text)
	}
	// Whole line available but too long: cut it.
	for len(text) > maxLine {
		if err := s.send(ts, text[:maxLine]); err != nil {
			return err
		}
		text = text[maxLine:]
	}
	return s.send(ts, text)
}

func (s *lineSplitter) send(ts time.Time, text string) error {
	d := s.dec
	text = strings.TrimSuffix(text, "\r")
	d.last = ts
	if err := d.emit(model.Entry{Time: ts, Container: d.c, Stream: s.stream, Line: text, Backlog: d.backlog}); err != nil {
		return errEmit{err}
	}
	return nil
}

// stripTimestamp drops a leading "<RFC3339Nano> " prefix, when there is one.
func stripTimestamp(p []byte) []byte {
	if i := bytes.IndexByte(p, ' '); i > 0 {
		if _, err := model.ParseDockerTime(string(p[:i])); err == nil {
			return p[i+1:]
		}
	}
	return p
}

// parse splits "<RFC3339Nano> <content>". When the prefix is not a valid
// timestamp the whole raw line is kept with the previous timestamp.
func (d *logDecoder) parse(raw []byte) (time.Time, string) {
	if i := bytes.IndexByte(raw, ' '); i > 0 {
		if t, err := model.ParseDockerTime(string(raw[:i])); err == nil {
			return t, string(raw[i+1:])
		}
	} else if i < 0 && len(raw) > 0 {
		// A timestamp with no content: "<ts>" alone.
		if t, err := model.ParseDockerTime(string(raw)); err == nil {
			return t, ""
		}
	}
	ts := d.last
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return ts, string(raw)
}

// ContainerEvent is the subset of a Docker events message that bosun uses.
type ContainerEvent struct {
	// Action is the event action: "start", "die", "destroy", ...
	Action events.Action
	// ID is the container ID.
	ID string
	// Time is the daemon time of the event (from TimeNano), in UTC.
	Time time.Time
}

// Events subscribes to container start/die/destroy events from since (zero
// = now). The returned channels are owned and closed by Events' goroutine:
// msgs is closed when the subscription ends; errs then receives at most one
// error (ctx.Err() on cancellation, io.EOF or the API error otherwise) and
// is closed. The caller must keep draining msgs until it is closed or cancel
// ctx.
func (d *Daemon) Events(ctx context.Context, since time.Time) (<-chan ContainerEvent, <-chan error) {
	msgs := make(chan ContainerEvent)
	errs := make(chan error, 1)
	ectx, cancel := context.WithCancel(ctx)
	res := d.cli.Events(ectx, client.EventsListOptions{
		Since: model.APITime(since),
		Filters: client.Filters{}.
			Add("type", string(events.ContainerEventType)).
			Add("event", string(events.ActionStart), string(events.ActionDie), string(events.ActionDestroy)),
	})
	go func() {
		defer close(errs)
		defer cancel()
		var final error
	loop:
		for {
			select {
			case m := <-res.Messages:
				if m.Type != events.ContainerEventType {
					continue
				}
				ev := ContainerEvent{Action: m.Action, ID: m.Actor.ID, Time: time.Unix(0, m.TimeNano).UTC()}
				if m.TimeNano == 0 {
					ev.Time = time.Unix(m.Time, 0).UTC()
				}
				select {
				case msgs <- ev:
				case <-ctx.Done():
					final = ctx.Err()
					break loop
				}
			case err, ok := <-res.Err:
				if !ok || err == nil {
					err = io.EOF
				}
				final = err
				break loop
			case <-ctx.Done():
				final = ctx.Err()
				break loop
			}
		}
		close(msgs)
		errs <- final
	}()
	return msgs, errs
}
