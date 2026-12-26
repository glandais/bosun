package source

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/model"
)

type fakeLine struct {
	ts     time.Time
	stream byte
	text   string
}

type fakeCont struct {
	id, name string
	labels   map[string]string
	mu       sync.Mutex
	lines    []fakeLine
	live     chan fakeLine // lines pushed while a follow request is open
	stop     chan struct{} // closing it ends follow streams cleanly

	unreadable   atomic.Bool   // logs requests fail, as with a log driver without read support
	hidden       bool          // not listed (stopped while bosun was away)
	notRunning   bool          // inspect answers Running=false
	inspectDelay time.Duration // inspect answers after this delay
	follows      atomic.Int32  // number of follow requests received
	following    atomic.Int32  // number of follow requests currently open
}

type fakeDaemon struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	conts  map[string]*fakeCont
	events chan string
	dropEv chan struct{} // receiving a value ends one events stream
}

var versionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{t: t, conts: map[string]*fakeCont{}, events: make(chan string, 16), dropEv: make(chan struct{}, 4)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(f.srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	return f
}

func (f *fakeDaemon) add(id, name string, labels map[string]string, lines ...fakeLine) *fakeCont {
	c := &fakeCont{id: id, name: name, labels: labels, lines: lines, live: make(chan fakeLine, 16), stop: make(chan struct{})}
	f.mu.Lock()
	f.conts[id] = c
	f.mu.Unlock()
	return c
}

func (f *fakeDaemon) get(id string) *fakeCont {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conts[id]
}

func apiTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	sec, frac, _ := strings.Cut(s, ".")
	a, _ := strconv.ParseInt(sec, 10, 64)
	b, _ := strconv.ParseInt(frac, 10, 64)
	return time.Unix(a, b).UTC()
}

func (f *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	p := versionPrefix.ReplaceAllString(r.URL.Path, "")
	w.Header().Set("API-Version", "1.49")
	switch {
	case p == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case p == "/containers/json":
		f.mu.Lock()
		var items []map[string]any
		for _, c := range f.conts {
			if c.hidden {
				continue
			}
			items = append(items, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "State": "running", "Labels": c.labels})
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(items)
	case p == "/events":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case ev := <-f.events:
				_, _ = fmt.Fprintln(w, ev)
				w.(http.Flusher).Flush()
			case <-f.dropEv:
				return
			case <-r.Context().Done():
				return
			}
		}
	case strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
		c := f.get(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json"))
		if c == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
			return
		}
		c.mu.Lock()
		running, delay := !c.notRunning, c.inspectDelay
		c.mu.Unlock()
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": c.id, "Name": "/" + c.name,
			"Config": map[string]any{"Tty": false, "Labels": c.labels, "Image": "img"},
			"State":  map[string]any{"Running": running},
		})
	case strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/logs"):
		f.logs(w, r, f.get(strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/logs")))
	default:
		http.NotFound(w, r)
	}
}

func writeFrame(w http.ResponseWriter, l fakeLine) {
	body := l.ts.Format(time.RFC3339Nano) + " " + l.text + "\n"
	h := []byte{l.stream, 0, 0, 0, byte(len(body) >> 24), byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	_, _ = w.Write(append(h, body...))
}

func (f *fakeDaemon) logs(w http.ResponseWriter, r *http.Request, c *fakeCont) {
	if c == nil {
		http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
		return
	}
	if c.unreadable.Load() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"message":"configured logging driver does not support reading"}`))
		return
	}
	q := r.URL.Query()
	since, until := apiTime(q.Get("since")), apiTime(q.Get("until"))
	w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	w.WriteHeader(http.StatusOK)
	c.mu.Lock()
	lines := append([]fakeLine(nil), c.lines...)
	c.mu.Unlock()
	for _, l := range lines {
		if !since.IsZero() && l.ts.Before(since) {
			continue
		}
		if !until.IsZero() && l.ts.After(until) {
			break
		}
		writeFrame(w, l)
	}
	w.(http.Flusher).Flush()
	if q.Get("follow") != "1" && q.Get("follow") != "true" {
		return
	}
	c.following.Add(1)
	defer c.following.Add(-1)
	c.follows.Add(1)
	for {
		select {
		case l := <-c.live:
			writeFrame(w, l)
			w.(http.Flusher).Flush()
		case <-c.stop:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func startEvent(id string, t time.Time) string {
	return fmt.Sprintf(`{"Type":"container","Action":"start","Actor":{"ID":%q},"timeNano":%d}`, id, t.UnixNano())
}

func ts(sec int, nsec int) time.Time {
	return time.Date(2026, 1, 1, 10, 0, sec, nsec, time.UTC)
}

func localHost() model.Host { return model.Host{Target: "local", Local: true, Name: "local"} }

func TestRunNoFollow(t *testing.T) {
	f := newFakeDaemon(t)
	f.add("aaaa1111", "web1", map[string]string{model.LabelComposeProject: "shop", model.LabelComposeService: "web"},
		fakeLine{ts(1, 0), 1, "one"}, fakeLine{ts(2, 0), 2, "two"}, fakeLine{ts(9, 0), 1, "too late"})
	f.add("bbbb2222", "db1", nil, fakeLine{ts(0, 5), 1, "early"}, fakeLine{ts(3, 0), 1, "three"})

	out := make(chan model.Event, 100)
	err := Run(context.Background(), localHost(), Options{Since: ts(1, 0), Until: ts(5, 0)}, out)
	if err != nil {
		t.Fatal(err)
	}
	close(out)
	var kinds []model.EventKind
	lines := map[string][]string{}
	for ev := range out {
		if ev.Host != "local" {
			t.Errorf("host = %q", ev.Host)
		}
		kinds = append(kinds, ev.Kind)
		if ev.Kind == model.EventEntry {
			if !ev.Entry.Backlog {
				t.Errorf("entry not tagged backlog")
			}
			lines[ev.Container.Name] = append(lines[ev.Container.Name], fmt.Sprintf("%d:%s", ev.Entry.Stream, ev.Entry.Line))
		}
	}
	if got := strings.Join(lines["web1"], ","); got != "1:one,2:two" {
		t.Errorf("web1 lines = %q", got)
	}
	if got := strings.Join(lines["db1"], ","); got != "1:three" {
		t.Errorf("db1 lines = %q", got)
	}
	count := map[model.EventKind]int{}
	for _, k := range kinds {
		count[k]++
	}
	if count[model.EventHostUp] != 1 || count[model.EventBacklogDone] != 1 || count[model.EventContainerStart] != 2 || count[model.EventEntry] != 3 {
		t.Errorf("event counts = %v", count)
	}
	if kinds[0] != model.EventHostUp || kinds[len(kinds)-1] != model.EventBacklogDone {
		t.Errorf("unexpected order: %v", kinds)
	}
}

func TestRunMatch(t *testing.T) {
	f := newFakeDaemon(t)
	f.add("aaaa1111", "keep", nil, fakeLine{ts(1, 0), 1, "k"})
	f.add("bbbb2222", "drop", nil, fakeLine{ts(1, 0), 1, "d"})
	out := make(chan model.Event, 100)
	opts := Options{Since: ts(0, 0), Until: ts(5, 0), Match: func(c *model.Container) bool { return c.Name == "keep" }}
	if err := Run(context.Background(), localHost(), opts, out); err != nil {
		t.Fatal(err)
	}
	close(out)
	for ev := range out {
		if ev.Kind == model.EventEntry && ev.Container.Name != "keep" {
			t.Errorf("unexpected entry from %s", ev.Container.Name)
		}
	}
}

func TestRunUnreachableNoFollow(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	out := make(chan model.Event, 10)
	err := Run(context.Background(), localHost(), Options{ConnectTimeout: 2 * time.Second}, out)
	if err == nil || !strings.Contains(err.Error(), "local") {
		t.Fatalf("err = %v", err)
	}
	close(out)
	var kinds []model.EventKind
	for ev := range out {
		kinds = append(kinds, ev.Kind)
	}
	if len(kinds) != 2 || kinds[0] != model.EventHostDown || kinds[1] != model.EventBacklogDone {
		t.Errorf("kinds = %v", kinds)
	}
}

func TestRunFollow(t *testing.T) {
	f := newFakeDaemon(t)
	a := f.add("aaaa1111", "web1", nil, fakeLine{ts(1, 0), 1, "b1"}, fakeLine{ts(2, 0), 1, "dup"}, fakeLine{ts(2, 0), 1, "dup"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan model.Event, 100)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, localHost(), Options{Since: ts(0, 0), Until: ts(2, 500), Follow: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}, out)
	}()

	next := func() model.Event {
		t.Helper()
		select {
		case ev := <-out:
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for an event")
			return model.Event{}
		}
	}
	expect := func(kind model.EventKind, line string) model.Event {
		t.Helper()
		ev := next()
		if ev.Kind != kind || (kind == model.EventEntry && ev.Entry.Line != line) {
			t.Fatalf("got %v %q, want %v %q", ev.Kind, ev.Entry.Line, kind, line)
		}
		return ev
	}
	expect(model.EventHostUp, "")
	expect(model.EventContainerStart, "")
	expect(model.EventEntry, "b1")
	expect(model.EventEntry, "dup")
	expect(model.EventEntry, "dup")
	expect(model.EventBacklogDone, "")

	// The follow request resumes at the last backlog timestamp: the two
	// "dup" lines at the boundary must not be repeated.
	a.live <- fakeLine{ts(3, 0), 2, "live1"}
	if ev := expect(model.EventEntry, "live1"); ev.Entry.Backlog || ev.Entry.Stream != model.Stderr {
		t.Errorf("bad live entry %+v", ev.Entry)
	}

	// A container started later is picked up from the events stream.
	b := f.add("bbbb2222", "late", nil)
	b.live <- fakeLine{ts(4, 0), 1, "hello late"}
	f.events <- startEvent("bbbb2222", ts(3, 500))
	if ev := expect(model.EventContainerStart, ""); ev.Container.Name != "late" {
		t.Errorf("start for %s", ev.Container.Name)
	}
	expect(model.EventEntry, "hello late")

	// Stream end = container stopped.
	close(b.stop)
	if ev := expect(model.EventContainerStop, ""); ev.Container.Name != "late" {
		t.Errorf("stop for %s", ev.Container.Name)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// waitFor polls cond until it holds, and fails the test after 5 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for: %s", what)
		}
	}
}

// An unreadable container is reported as stopped, and as started again when
// its next start event makes it readable.
func TestRunUnreadable(t *testing.T) {
	f := newFakeDaemon(t)
	a := f.add("aaaa1111", "web1", nil)
	a.unreadable.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan model.Event, 100)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, localHost(), Options{Since: ts(0, 0), Until: ts(2, 0), Follow: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}, out)
	}()
	expect := func(kinds ...model.EventKind) {
		t.Helper()
		for _, want := range kinds {
			select {
			case ev := <-out:
				if ev.Kind != want {
					t.Fatalf("got %v, want %v", ev.Kind, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timeout waiting for %v", want)
			}
		}
	}
	expect(model.EventHostUp, model.EventContainerStart, model.EventWarning, model.EventContainerStop, model.EventBacklogDone)

	a.unreadable.Store(false)
	// The job may still be winding down: a start event is only taken into
	// account once it has ended.
	time.Sleep(50 * time.Millisecond)
	a.live <- fakeLine{ts(4, 0), 1, "readable"}
	f.events <- startEvent("aaaa1111", ts(3, 0))
	expect(model.EventContainerStart, model.EventEntry)

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestRunReconnect(t *testing.T) {
	f := newFakeDaemon(t)
	a := f.add("aaaa1111", "web1", nil, fakeLine{ts(1, 0), 1, "b1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan model.Event, 100)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, localHost(), Options{Since: ts(0, 0), Until: ts(2, 0), Follow: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}, out)
	}()
	var kinds []string
	deadline := time.After(10 * time.Second)
	dropped, fed := false, false
	for !fed || len(kinds) < 8 {
		select {
		case ev := <-out:
			desc := ev.Kind.String()
			if ev.Kind == model.EventEntry {
				desc += ":" + ev.Entry.Line
			}
			kinds = append(kinds, desc)
			if ev.Kind == model.EventBacklogDone && !dropped {
				dropped = true
				waitFor(t, "first follow request", func() bool { return a.follows.Load() == 1 })
				f.dropEv <- struct{}{}
			}
			if ev.Kind == model.EventHostUp && dropped && !fed && len(kinds) > 3 {
				fed = true
				// The handler of the first connection notices the disconnection
				// asynchronously: until it has returned it could take the line
				// and write it to the dead connection.
				waitFor(t, "only the second follow request open", func() bool {
					return a.follows.Load() == 2 && a.following.Load() == 1
				})
				a.live <- fakeLine{ts(3, 0), 1, "after"}
			}
		case <-deadline:
			t.Fatalf("timeout, events so far: %v", kinds)
		}
		if fed && kinds[len(kinds)-1] == "entry:after" {
			break
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	got := strings.Join(kinds, " ")
	want := "host-up container-start entry:b1 backlog-done host-down host-up entry:after"
	if !strings.Contains(got, "backlog-done host-down host-up") || strings.Count(got, "entry:b1") != 1 || !strings.HasSuffix(got, "entry:after") || strings.Count(got, "container-start") != 1 {
		t.Errorf("events = %s\nwant like %s", got, want)
	}
}

// A start event that arrives while the job inspects the container after its
// follow stream ended must not be lost.
func TestRunRestartDuringInspect(t *testing.T) {
	f := newFakeDaemon(t)
	a := f.add("aaaa1111", "web1", nil, fakeLine{ts(1, 0), 1, "b1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan model.Event, 100)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, localHost(), Options{Since: ts(0, 0), Until: ts(2, 0), Follow: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}, out)
	}()
	waitFor := func(kind model.EventKind) {
		t.Helper()
		for {
			select {
			case ev := <-out:
				if ev.Kind == kind {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timeout waiting for %v", kind)
			}
		}
	}
	waitFor(model.EventBacklogDone)
	for a.follows.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	a.mu.Lock()
	a.notRunning, a.inspectDelay = true, 200*time.Millisecond
	a.mu.Unlock()
	close(a.stop) // the follow ends; the job now inspects (slowly)
	waitFor(model.EventContainerStop)
	time.Sleep(50 * time.Millisecond)
	f.events <- startEvent("aaaa1111", ts(5, 0))
	deadline := time.Now().Add(5 * time.Second)
	for a.follows.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("restarted container was never followed again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

// Lines written by a container that stopped during an outage are still
// delivered after the reconnection, before its stop is reported.
func TestRunReconnectStoppedContainer(t *testing.T) {
	f := newFakeDaemon(t)
	a := f.add("aaaa1111", "web1", nil, fakeLine{ts(1, 0), 1, "b1"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan model.Event, 100)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, localHost(), Options{Since: ts(0, 0), Until: ts(2, 0), Follow: true, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}, out)
	}()
	var got []string
	timeout := time.After(10 * time.Second)
	for len(got) == 0 || got[len(got)-1] != "container-stop" {
		select {
		case ev := <-out:
			desc := ev.Kind.String()
			if ev.Kind == model.EventEntry {
				desc += ":" + ev.Entry.Line
			}
			got = append(got, desc)
			if ev.Kind == model.EventBacklogDone {
				for a.follows.Load() < 1 {
					time.Sleep(5 * time.Millisecond)
				}
				// The container writes, exits and disappears from the
				// running list while the events stream is down.
				a.mu.Lock()
				a.lines = append(a.lines, fakeLine{ts(3, 0), 1, "last words"})
				a.hidden = true
				a.mu.Unlock()
				f.dropEv <- struct{}{}
			}
		case <-timeout:
			t.Fatalf("timeout, events so far: %v", got)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	s := strings.Join(got, " ")
	if !strings.Contains(s, "entry:last words container-stop") || strings.Count(s, "entry:b1") != 1 {
		t.Errorf("events = %s", s)
	}
}
