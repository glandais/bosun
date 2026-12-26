package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/format"
	"github.com/glandais/bosun/internal/model"
	"github.com/glandais/bosun/internal/source"
	"github.com/glandais/bosun/internal/status"
)

var statusRE = regexp.MustCompile("\x1b\\]7501;state=([a-z]+):app=bosun(?::msg=([A-Za-z0-9+/=]*))?\x1b\\\\")

// reports decodes the status reports found in s as "state message".
func reports(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	for _, m := range statusRE.FindAllStringSubmatch(s, -1) {
		msg, err := base64.StdEncoding.DecodeString(m[2])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSpace(m[1]+" "+string(msg)))
	}
	return out
}

func forceStatus(t *testing.T) {
	t.Helper()
	old := statusEnabled
	statusEnabled = func(io.Writer, func(string) string) bool { return true }
	t.Cleanup(func() { statusEnabled = old })
}

func TestStatusOneShot(t *testing.T) {
	forceStatus(t)
	useFakes(t, map[string]fakeHost{
		"local": {backlog: []model.Entry{ent(compose("local", "blog", "web", "aaaaaaaaaaaa"), 0, model.Stdout, "hi")}},
		"bad":   {fail: errors.New("refused")},
	}, "")
	oldList := listSource
	t.Cleanup(func() { listSource = oldList })
	listSource = func(_ context.Context, h model.Host, _ source.MatchFunc, _ time.Duration) ([]*model.Container, error) {
		if h.Name == "bad" {
			return nil, errors.New("refused")
		}
		return nil, nil
	}
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"--no-follow"}, []string{"working Reading recent logs", "done"}},
		{[]string{"--no-follow", "-H", "local", "-H", "u@bad"}, []string{"working Reading recent logs", "error 1 of 2 hosts failed"}},
		{[]string{"-H", "u@bad"}, []string{"working Reading recent logs", "error no host could be reached"}},
		{[]string{"ls"}, []string{"working Listing containers", "done"}},
		{[]string{"ls", "-H", "u@bad"}, []string{"working Listing containers", "error 1 of 1 host failed"}},
		{[]string{"version"}, nil},
		{[]string{"--bogus"}, nil},
	}
	for _, tt := range tests {
		var out, errb bytes.Buffer
		Main(context.Background(), tt.args, &out, &errb, BuildInfo{})
		if got := reports(t, errb.String()); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%q: reports %q, want %q", tt.args, got, tt.want)
		}
		if strings.Contains(out.String(), "\x1b]") {
			t.Errorf("%q: report on stdout: %q", tt.args, out.String())
		}
	}
}

func TestStatusFollow(t *testing.T) {
	forceStatus(t)
	useFakes(t, map[string]fakeHost{
		"local": {backlog: []model.Entry{ent(compose("local", "blog", "web", "aaaaaaaaaaaa"), 0, model.Stdout, "hi")}},
		"bad":   {fail: errors.New("refused")},
	}, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errb syncBuffer
	code := make(chan int, 1)
	go func() {
		code <- Main(ctx, []string{"-H", "local", "-H", "u@bad"}, &out, &errb, BuildInfo{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(reports(t, errb.String())) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("no following report: %q", errb.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if c := <-code; c != 0 {
		t.Errorf("exit %d", c)
	}
	want := []string{
		"working Reading recent logs",
		"working Following 1 container on 2 hosts, unreachable: bad",
		"idle",
	}
	if got := reports(t, errb.String()); !reflect.DeepEqual(got, want) {
		t.Errorf("reports %q, want %q", got, want)
	}
}

func TestStatusCountsErrors(t *testing.T) {
	for _, raw := range []bool{false, true} {
		forceStatus(t)
		web := compose("local", "blog", "web", "aaaaaaaaaaaa")
		useFakes(t, map[string]fakeHost{"local": {
			backlog: []model.Entry{ent(web, 0, model.Stdout, `{"level":"error","msg":"old"}`)},
			live: []model.Entry{
				ent(web, 1, model.Stdout, `{"level":"error","msg":"secret"}`),
				ent(web, 2, model.Stdout, `{"level":"warn","msg":"no"}`),
				ent(web, 3, model.Stderr, "no level"),
				ent(web, 60000, model.Stdout, `{"level":"fatal","msg":"secret"}`),
			},
		}}, "")
		args := []string{"--utc"}
		if raw {
			args = append(args, "--raw")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var out, errb syncBuffer
		code := make(chan int, 1)
		go func() { code <- Main(ctx, args, &out, &errb, BuildInfo{}) }()
		want := "working Following 1 container, 2 errors, last 10:01 blog/web"
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := reports(t, errb.String())
			if len(got) > 0 && got[len(got)-1] == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("raw=%v: reports %q, want last %q", raw, got, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-code
		if got := reports(t, errb.String()); got[len(got)-1] != "idle" {
			t.Errorf("raw=%v: last report %q, want idle", raw, got)
		}
	}
}

// The status must not wait for a host that is still reading its backlog once
// merge.Run has switched to live mode.
func TestStatusLiveBeforeBacklogDone(t *testing.T) {
	web := compose("fast", "blog", "web", "aaaaaaaaaaaa")
	var errb syncBuffer
	s := newSink([]model.Host{{Name: "fast"}, {Name: "slow"}}, format.Options{UTC: true}, io.Discard, io.Discard, true, nil)
	defer s.stop()
	s.status = status.New(&errb)
	s.Notice(model.Event{Kind: model.EventHostUp, Host: "fast"})
	s.Notice(model.Event{Kind: model.EventContainerStart, Host: "fast", Container: web})
	s.Notice(model.Event{Kind: model.EventBacklogDone, Host: "fast"})
	if got := reports(t, errb.String()); got != nil {
		t.Errorf("reports before Live: %q", got)
	}
	s.Live()
	want := []string{"working Following 1 container on 2 hosts"}
	if got := reports(t, errb.String()); !reflect.DeepEqual(got, want) {
		t.Errorf("reports %q, want %q", got, want)
	}
	if err := s.Entry(ent(web, 0, model.Stdout, `{"level":"error","msg":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if got := s.statusMessage(); !strings.Contains(got, ", 1 error, ") {
		t.Errorf("live error not counted: %q", got)
	}
}
