//go:build integration

package source

import (
	"context"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/model"
)

// TestIntegrationLocal lists the containers of the local daemon and reads a
// few log lines from each. It is read-only. Run with:
//
//	go test -tags integration -run Integration ./internal/source/
func TestIntegrationLocal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	host := model.Host{Target: "local", Local: true, Name: "local"}
	d, err := Connect(ctx, host, 0)
	if err != nil {
		t.Skipf("no local daemon: %v", err)
	}
	defer func() { _ = d.Close() }()
	t.Logf("negotiated API version %s", d.APIVersion())
	cs, err := d.Containers(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d running containers", len(cs))
	now := time.Now()
	for _, c := range cs {
		n := 0
		err := d.Logs(ctx, c, LogRequest{Since: now.Add(-10 * time.Minute), Until: now, Backlog: true}, func(e model.Entry) error {
			if e.Time.IsZero() || e.Stream == 0 {
				t.Errorf("bad entry %+v", e)
			}
			n++
			return nil
		})
		if err != nil {
			t.Logf("%s/%s: %v", c.Stack, c.Service, err)
			continue
		}
		t.Logf("%s/%s tty=%v: %d lines in the last 10 minutes", c.Stack, c.Service, c.TTY, n)
	}
}

// TestIntegrationRun runs the full per-host loop for a short while on the
// local daemon (read-only) and checks the event contract.
func TestIntegrationRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	host := model.Host{Target: "local", Local: true, Name: "local"}
	now := time.Now()
	out := make(chan model.Event, 1024)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, host, Options{Since: now.Add(-2 * time.Minute), Until: now, Follow: true}, out)
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(out)
	counts := map[model.EventKind]int{}
	for ev := range out {
		counts[ev.Kind]++
		if ev.Kind == model.EventEntry && ev.Entry.Backlog {
			if counts[model.EventBacklogDone] != 0 {
				t.Error("backlog entry after BacklogDone")
			}
		}
	}
	t.Logf("events: %v", counts)
	if counts[model.EventHostUp] != 1 || counts[model.EventBacklogDone] != 1 {
		t.Errorf("unexpected counts %v", counts)
	}
}
