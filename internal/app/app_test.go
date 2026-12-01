package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/merge"
	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/source"
)

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

func TestParseArgs(t *testing.T) {
	def := Config{Command: CmdFollow, Since: 2 * time.Minute, Color: "auto", Window: merge.DefaultWindow}
	with := func(f func(*Config)) Config { c := def; f(&c); return c }
	tests := []struct {
		args    []string
		want    Config
		wantErr string
	}{
		{args: nil, want: def},
		{args: []string{"ls"}, want: with(func(c *Config) { c.Command = CmdList })},
		{args: []string{"version"}, want: with(func(c *Config) { c.Command = CmdVersion })},
		{args: []string{"-H", "local", "--host", "user@server1,user@server2", "ls", "-s", "a,b", "-c", "web*", "-c", "api"},
			want: with(func(c *Config) {
				c.Command = CmdList
				c.Hosts = []string{"local", "user@server1,user@server2"}
				c.Stacks = []string{"a,b"}
				c.Containers = []string{"web*", "api"}
			})},
		{args: []string{"--since", "30m", "--no-follow", "--color", "never", "--raw", "--utc", "--reorder-window", "1s"},
			want: with(func(c *Config) {
				c.Since = 30 * time.Minute
				c.NoFollow, c.Raw, c.UTC = true, true, true
				c.Color = "never"
				c.Window = time.Second
			})},
		{args: []string{"--color=always"}, want: with(func(c *Config) { c.Color = "always" })},
		{args: []string{"--color", "sometimes"}, wantErr: "invalid --color"},
		{args: []string{"--since", "-1m"}, wantErr: "--since"},
		{args: []string{"--since", "abc"}, wantErr: "invalid argument"},
		{args: []string{"--bogus"}, wantErr: "unknown flag"},
		{args: []string{"frobnicate"}, wantErr: "unknown command"},
		{args: []string{"ls", "extra"}, wantErr: "unexpected argument"},
	}
	for _, tt := range tests {
		got, err := ParseArgs(tt.args, io.Discard)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ParseArgs(%q) error = %v, want %q", tt.args, err, tt.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseArgs(%q): %v", tt.args, err)
			continue
		}
		if !reflect.DeepEqual(*got, tt.want) {
			t.Errorf("ParseArgs(%q) =\n %+v\nwant\n %+v", tt.args, *got, tt.want)
		}
	}
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}} {
		var out bytes.Buffer
		cfg, err := ParseArgs(args, &out)
		if cfg != nil || err != nil {
			t.Errorf("%q: cfg=%v err=%v", args, cfg, err)
		}
		s := out.String()
		if !strings.Contains(s, "--host") || !strings.Contains(s, "bosun ls") || strings.Contains(s, "reorder-window") {
			t.Errorf("%q: usage = %q", args, s)
		}
	}
	var out, errb bytes.Buffer
	if code := Main(context.Background(), []string{"-h"}, &out, &errb, BuildInfo{}); code != 0 || out.Len() == 0 {
		t.Errorf("Main -h = %d, %q", code, out.String())
	}
}

func TestMainVersionAndUsage(t *testing.T) {
	var out, errb bytes.Buffer
	code := Main(context.Background(), []string{"version"}, &out, &errb, BuildInfo{Version: "v1.2.3", Commit: "abc", Date: "2026-01-01"})
	if code != 0 || !strings.HasPrefix(out.String(), "bosun v1.2.3 (commit abc, built 2026-01-01") {
		t.Errorf("version = %d %q", code, out.String())
	}
	for _, args := range [][]string{{"--bogus"}, {"-H", "ftp://x"}, {"-s", "["}, {"nope"}} {
		errb.Reset()
		if code := Main(context.Background(), args, io.Discard, &errb, BuildInfo{}); code != 2 {
			t.Errorf("%q: exit %d, want 2 (%s)", args, code, errb.String())
		}
		if !strings.HasPrefix(errb.String(), "bosun: ") {
			t.Errorf("%q: stderr %q", args, errb.String())
		}
	}
}

// fakeHost describes what a fake source does for one host.
type fakeHost struct {
	fail    error         // reported as HostDown (and returned with no follow)
	backlog []model.Entry // sent before BacklogDone
	live    []model.Entry // sent after BacklogDone, when following
}

type fakeSources struct {
	mu    sync.Mutex
	hosts map[string]fakeHost
	seen  []source.Options
}

func (f *fakeSources) run(ctx context.Context, h model.Host, opts source.Options, out chan<- model.Event) error {
	f.mu.Lock()
	fh := f.hosts[h.Name]
	f.seen = append(f.seen, opts)
	f.mu.Unlock()
	send := func(ev model.Event) bool {
		ev.Host = h.Name
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	if fh.fail != nil {
		send(model.Event{Kind: model.EventHostDown, Err: fh.fail})
		send(model.Event{Kind: model.EventBacklogDone})
		if !opts.Follow {
			return fh.fail
		}
		<-ctx.Done()
		return nil
	}
	send(model.Event{Kind: model.EventHostUp})
	started := map[*model.Container]bool{}
	entry := func(e model.Entry) bool {
		if opts.Match != nil && !opts.Match(e.Container) {
			return true
		}
		if !started[e.Container] {
			started[e.Container] = true
			if !send(model.Event{Kind: model.EventContainerStart, Container: e.Container}) {
				return false
			}
		}
		return send(model.EntryEvent(e))
	}
	for _, e := range fh.backlog {
		e.Backlog = true
		if !entry(e) {
			return nil
		}
	}
	send(model.Event{Kind: model.EventBacklogDone})
	if !opts.Follow {
		return nil
	}
	for _, e := range fh.live {
		if !entry(e) {
			return nil
		}
	}
	<-ctx.Done()
	return nil
}

func useFakes(t *testing.T, hosts map[string]fakeHost, env string) *fakeSources {
	t.Helper()
	f := &fakeSources{hosts: hosts}
	oldRun, oldEnv := runSource, getenv
	runSource = f.run
	getenv = func(k string) string {
		if k == "BOSUN_HOSTS" {
			return env
		}
		return ""
	}
	t.Cleanup(func() { runSource, getenv = oldRun, oldEnv })
	return f
}

func compose(host, project, service, id string) *model.Container {
	return model.NewContainer(host, id, project+"-"+service+"-1", "img", map[string]string{
		model.LabelComposeProject: project,
		model.LabelComposeService: service,
		model.LabelComposeNumber:  "1",
	}, false)
}

func ent(c *model.Container, ms int, st model.Stream, line string) model.Entry {
	return model.Entry{Time: at(ms), Container: c, Stream: st, Line: line}
}

// TestFollowNoFollowEndToEnd feeds events through merge into a Printer.
func TestFollowNoFollowEndToEnd(t *testing.T) {
	web := compose("local", "blog", "web", "aaaaaaaaaaaa")
	db := compose("local", "blog", "db", "bbbbbbbbbbbb")
	f := useFakes(t, map[string]fakeHost{"local": {backlog: []model.Entry{
		ent(web, 30, model.Stdout, `{"level":"info","msg":"third","status":200}`),
		ent(web, 10, model.Stdout, "first (container order wins over time)"),
		ent(db, 20, model.Stderr, "2026-01-01 10:00:00.020 UTC [7] LOG:  second"),
		ent(db, 40, model.Stderr, "no level here"),
	}}}, "")
	var out, errb bytes.Buffer
	code := Main(context.Background(), []string{"--no-follow", "--utc", "--color", "never", "--since", "5m"}, &out, &errb, BuildInfo{})
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	want := strings.Join([]string{
		"10:00:00.020 blog/db  INFO  [7] LOG:  second",
		"10:00:00.030 blog/web INFO  third  status=200",
		"10:00:00.010 blog/web       first (container order wins over time)",
		"10:00:00.040 blog/db  !     no level here",
	}, "\n") + "\n"
	if out.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
	}
	if len(f.seen) != 1 {
		t.Fatalf("runs = %d", len(f.seen))
	}
	o := f.seen[0]
	if o.Follow || o.Until.Sub(o.Since) != 5*time.Minute || time.Since(o.Until) > time.Minute {
		t.Errorf("source options = %+v", o)
	}
}

func TestMultiHostWithFailure(t *testing.T) {
	a := compose("server1", "shop", "api", "aaaaaaaaaaaa")
	b := compose("server3", "shop", "api", "cccccccccccc")
	useFakes(t, map[string]fakeHost{
		"server1": {backlog: []model.Entry{ent(a, 20, model.Stdout, "a2"), ent(a, 40, model.Stdout, "a4")}},
		"server2": {fail: errors.New("ssh://user@server2: permission denied")},
		"server3": {backlog: []model.Entry{ent(b, 10, model.Stdout, "b1"), ent(b, 30, model.Stdout, "b3")}},
	}, "user@server1,user@server2,user@server3")
	var out, errb bytes.Buffer
	code := Main(context.Background(), []string{"--no-follow", "--utc", "--color=never"}, &out, &errb, BuildInfo{})
	if code != 1 {
		t.Errorf("exit %d, want 1 (a host failed)", code)
	}
	want := "10:00:00.010 server3:shop/api       b1\n" +
		"10:00:00.020 server1:shop/api       a2\n" +
		"10:00:00.030 server3:shop/api       b3\n" +
		"10:00:00.040 server1:shop/api       a4\n"
	if out.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
	}
	if errb.String() != "bosun: server2: permission denied\n" {
		t.Errorf("stderr = %q", errb.String())
	}
}

func TestFollowLiveAndSignal(t *testing.T) {
	c := compose("local", "blog", "web", "aaaaaaaaaaaa")
	useFakes(t, map[string]fakeHost{"local": {
		backlog: []model.Entry{ent(c, 10, model.Stdout, "old")},
		live:    []model.Entry{ent(c, 1000, model.Stdout, "new")},
	}}, "")
	ctx, cancel := context.WithCancel(context.Background())
	out := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, []string{"--utc", "--color", "never", "--reorder-window", "10ms"}, out, io.Discard, BuildInfo{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "new") {
		if time.Now().After(deadline) {
			t.Fatalf("live line not printed: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel() // SIGINT
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d after signal, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Main did not return after cancel")
	}
	if got := out.String(); got != "10:00:00.010 blog/web       old\n10:00:01.000 blog/web       new\n" {
		t.Errorf("output %q", got)
	}
}

func TestFollowNoHostReachable(t *testing.T) {
	useFakes(t, map[string]fakeHost{
		"server1": {fail: errors.New("unreachable")},
		"server2": {fail: errors.New("permission denied")},
	}, "")
	var errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Main(context.Background(), []string{"-H", "user@server1", "-H", "user@server2"}, io.Discard, &errb, BuildInfo{})
	}()
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit %d, want 1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Main kept running with no reachable host")
	}
	s := errb.String()
	for _, want := range []string{"bosun: server1: unreachable (retrying)", "bosun: server2: permission denied (retrying)", "bosun: no host could be reached"} {
		if !strings.Contains(s, want) {
			t.Errorf("stderr %q lacks %q", s, want)
		}
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

func TestBrokenPipe(t *testing.T) {
	c := compose("local", "blog", "web", "aaaaaaaaaaaa")
	useFakes(t, map[string]fakeHost{"local": {backlog: []model.Entry{ent(c, 10, model.Stdout, "x")}}}, "")
	var errb bytes.Buffer
	pipe := errWriter{&wrapErr{syscall.EPIPE}}
	if code := Main(context.Background(), []string{"--color", "never"}, pipe, &errb, BuildInfo{}); code != 0 || errb.Len() != 0 {
		t.Errorf("EPIPE: exit %d, stderr %q", code, errb.String())
	}
	if code := Main(context.Background(), []string{"--no-follow"}, errWriter{errors.New("disk full")}, &errb, BuildInfo{}); code != 1 || !strings.Contains(errb.String(), "disk full") {
		t.Errorf("write error: exit %d, stderr %q", code, errb.String())
	}
}

type wrapErr struct{ err error }

func (w *wrapErr) Error() string { return "write /dev/stdout: " + w.err.Error() }
func (w *wrapErr) Unwrap() error { return w.err }

func TestFilterReachesSource(t *testing.T) {
	web := compose("local", "blog", "web", "aaaaaaaaaaaa")
	db := compose("local", "shop", "db", "bbbbbbbbbbbb")
	useFakes(t, map[string]fakeHost{"local": {backlog: []model.Entry{
		ent(web, 10, model.Stdout, "w"), ent(db, 20, model.Stdout, "d"),
	}}}, "")
	var out bytes.Buffer
	if code := Main(context.Background(), []string{"--no-follow", "--utc", "--color", "never", "-s", "SHOP"}, &out, io.Discard, BuildInfo{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out.String() != "10:00:00.020 shop/db       d\n" {
		t.Errorf("output %q", out.String())
	}
}

func TestSinkNamesAndNotices(t *testing.T) {
	old := removeDelay
	removeDelay = 20 * time.Millisecond
	t.Cleanup(func() { removeDelay = old })

	hosts := []model.Host{{Target: "local", Local: true, Name: "local"}}
	var out, errb bytes.Buffer
	s := newSink(hosts, format.Options{UTC: true}, &out, &errb, true, nil)
	defer s.stop()
	a := compose("local", "blog", "web", "aaaaaaaaaaaa")
	b := model.NewContainer("local", "bbbbbbbbbbbb", "blog-web-2", "img", map[string]string{
		model.LabelComposeProject: "blog", model.LabelComposeService: "web", model.LabelComposeNumber: "2",
	}, false)
	s.Notice(model.Event{Kind: model.EventContainerStart, Host: "local", Container: a})
	s.Notice(model.Event{Kind: model.EventContainerStart, Host: "local", Container: b})
	if got := s.namer.Name(a); got != "blog/web.1" {
		t.Errorf("two replicas: %q", got)
	}
	// A stop followed by a quick restart keeps the name stable.
	s.Notice(model.Event{Kind: model.EventContainerStop, Host: "local", Container: b})
	if got := s.namer.Name(a); got != "blog/web.1" {
		t.Errorf("right after stop: %q", got)
	}
	s.Notice(model.Event{Kind: model.EventContainerStart, Host: "local", Container: b})
	time.Sleep(60 * time.Millisecond)
	if got := s.namer.Name(a); got != "blog/web.1" {
		t.Errorf("after restart: %q", got)
	}
	// A real stop eventually drops the replica.
	s.Notice(model.Event{Kind: model.EventContainerStop, Host: "local", Container: b})
	deadline := time.Now().Add(2 * time.Second)
	for s.namer.Name(a) != "blog/web" {
		if time.Now().After(deadline) {
			t.Fatalf("replica never removed: %q", s.namer.Name(a))
		}
		time.Sleep(5 * time.Millisecond)
	}

	s.Notice(model.Event{Kind: model.EventHostDown, Host: "local", Err: errors.New("local: socket gone")})
	s.Notice(model.Event{Kind: model.EventHostUp, Host: "local"})
	s.Notice(model.Event{Kind: model.EventWarning, Host: "local", Err: errors.New("cannot read logs of x")})
	want := "bosun: local: socket gone (retrying)\nbosun: local: reconnected\nbosun: local: cannot read logs of x\n"
	if errb.String() != want {
		t.Errorf("stderr %q, want %q", errb.String(), want)
	}
}

func TestList(t *testing.T) {
	old, oldEnv := listSource, getenv
	t.Cleanup(func() { listSource, getenv = old, oldEnv })
	getenv = func(string) string { return "" }
	listSource = func(_ context.Context, h model.Host, match source.MatchFunc, _ time.Duration) ([]*model.Container, error) {
		if h.Name == "server2" {
			return nil, fmt.Errorf("%s: permission denied", h.Target)
		}
		all := []*model.Container{
			model.NewContainer(h.Name, "1111111111111111", "solo", "busybox", nil, false),
			model.NewContainer(h.Name, "2222222222222222", "shop_api.1.xyz", "api:1", map[string]string{
				model.LabelStackNamespace: "shop", model.LabelSwarmService: "shop_api", model.LabelSwarmTaskName: "shop_api.1.xyz",
			}, false),
			compose(h.Name, "blog", "web", "3333333333333333"),
		}
		var out []*model.Container
		for _, c := range all {
			if match(c) {
				out = append(out, c)
			}
		}
		return out, nil
	}
	var out, errb bytes.Buffer
	code := Main(context.Background(), []string{"ls", "-H", "user@server1", "-H", "user@server2"}, &out, &errb, BuildInfo{})
	if code != 1 || errb.String() != "bosun: server2: permission denied\n" {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	want := "HOST     STACK  SERVICE  CONTAINER       ID            IMAGE\n" +
		"server1  blog   web      blog-web-1      333333333333  img\n" +
		"server1  shop   api      shop_api.1.xyz  222222222222  api:1\n" +
		"server1  -      solo     solo            111111111111  busybox\n"
	if out.String() != want {
		t.Errorf("ls output:\n%s\nwant:\n%s", out.String(), want)
	}

	out.Reset()
	errb.Reset()
	if code := Main(context.Background(), []string{"ls", "-H", "user@server1", "-c", "nothing"}, &out, &errb, BuildInfo{}); code != 0 || out.Len() != 0 || !strings.Contains(errb.String(), "no matching") {
		t.Errorf("empty ls: %d %q %q", code, out.String(), errb.String())
	}
}

// syncBuffer is a bytes.Buffer safe for a writer and a reader goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
