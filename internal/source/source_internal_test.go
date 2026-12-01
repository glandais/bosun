package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/model"
)

func frame(stream byte, payload string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

func collect(t *testing.T, in []byte, tty bool, req LogRequest) []model.Entry {
	t.Helper()
	c := model.NewContainer("h", "id1", "/c1", "img", nil, tty)
	var got []model.Entry
	err := decodeLogs(bytes.NewReader(in), c, req, func(e model.Entry) error {
		got = append(got, e)
		return nil
	})
	if err != nil {
		t.Fatalf("decodeLogs: %v", err)
	}
	return got
}

func TestDecodeMultiplexed(t *testing.T) {
	var in []byte
	in = append(in, frame(1, "2026-01-01T10:00:00.123456789Z hello\n")...)
	in = append(in, frame(2, "2026-01-01T10:00:00.5Z oops\r\n")...)
	// A line split over two frames, then a line without newline at EOF.
	in = append(in, frame(1, "2026-01-01T10:00:01Z par")...)
	in = append(in, frame(1, "tial\n2026-01-01T10:00:02Z last")...)
	got := collect(t, in, false, LogRequest{Backlog: true})
	want := []struct {
		ts     string
		stream model.Stream
		line   string
	}{
		{"2026-01-01T10:00:00.123456789Z", model.Stdout, "hello"},
		{"2026-01-01T10:00:00.5Z", model.Stderr, "oops"},
		{"2026-01-01T10:00:01Z", model.Stdout, "partial"},
		{"2026-01-01T10:00:02Z", model.Stdout, "last"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		wt, _ := model.ParseDockerTime(w.ts)
		if !got[i].Time.Equal(wt) || got[i].Stream != w.stream || got[i].Line != w.line || !got[i].Backlog {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], w)
		}
	}
}

func TestDecodeTTY(t *testing.T) {
	in := []byte("2026-01-01T10:00:00Z a\r\n2026-01-01T10:00:01Z \x1b[31mb\x1b[0m\r\n")
	got := collect(t, in, true, LogRequest{})
	if len(got) != 2 || got[0].Line != "a" || got[1].Line != "\x1b[31mb\x1b[0m" || got[1].Stream != model.Stdout {
		t.Fatalf("got %+v", got)
	}
}

func TestDecodeEdgeCases(t *testing.T) {
	since := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		in       string
		wantLine []string
		wantTS   []string
	}{
		{"empty content", "2026-01-01T10:00:00Z \n2026-01-01T10:00:00Z\n", []string{"", ""}, []string{"2026-01-01T10:00:00Z", "2026-01-01T10:00:00Z"}},
		{"bad timestamp keeps whole line with previous ts", "2026-01-01T10:00:00Z a\nnot a timestamp\n", []string{"a", "not a timestamp"}, []string{"2026-01-01T10:00:00Z", "2026-01-01T10:00:00Z"}},
		{"bad first line uses since", "garbage\n", []string{"garbage"}, []string{"2026-01-01T09:00:00Z"}},
		{"content with spaces", "2026-01-01T10:00:00Z  indented  x\n", []string{" indented  x"}, []string{"2026-01-01T10:00:00Z"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collect(t, frame(1, tc.in), false, LogRequest{Since: since})
			if len(got) != len(tc.wantLine) {
				t.Fatalf("got %+v", got)
			}
			for i := range got {
				wt, _ := model.ParseDockerTime(tc.wantTS[i])
				if got[i].Line != tc.wantLine[i] || !got[i].Time.Equal(wt) {
					t.Errorf("entry %d = %q @ %v, want %q @ %v", i, got[i].Line, got[i].Time, tc.wantLine[i], wt)
				}
			}
		})
	}
}

func TestDecodeLongLine(t *testing.T) {
	long := strings.Repeat("x", maxLine*2+10)
	in := frame(1, "2026-01-01T10:00:00Z "+long+"\n2026-01-01T10:00:01Z next\n")
	got := collect(t, in, false, LogRequest{})
	if len(got) < 3 {
		t.Fatalf("expected the long line to be split, got %d entries", len(got))
	}
	var sb strings.Builder
	for _, e := range got[:len(got)-1] {
		if len(e.Line) > maxLine+64 {
			t.Errorf("chunk of %d bytes", len(e.Line))
		}
		if !e.Time.Equal(got[0].Time) {
			t.Errorf("chunks must share the timestamp")
		}
		sb.WriteString(e.Line)
	}
	if sb.String() != long {
		t.Errorf("reassembled line differs (%d vs %d bytes)", sb.Len(), len(long))
	}
	if got[len(got)-1].Line != "next" {
		t.Errorf("last = %q", got[len(got)-1].Line)
	}
}

func TestDecodeEmitError(t *testing.T) {
	boom := errors.New("boom")
	c := model.NewContainer("h", "id", "c", "i", nil, false)
	err := decodeLogs(bytes.NewReader(frame(1, "2026-01-01T10:00:00Z a\n")), c, LogRequest{}, func(model.Entry) error { return boom })
	var ee errEmit
	if !errors.As(err, &ee) || !errors.Is(ee.err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestBackoff(t *testing.T) {
	b := Backoff{Min: 100 * time.Millisecond, Max: 800 * time.Millisecond}
	base := []time.Duration{100, 200, 400, 800, 800, 800}
	for i, w := range base {
		w *= time.Millisecond
		for range 20 {
			b.attempt = i
			d := b.Next()
			lo, hi := w-w/10, min(w+w/10, b.Max)
			if d < lo || d > hi {
				t.Fatalf("attempt %d: %v not in [%v, %v]", i, d, lo, hi)
			}
		}
	}
	b.Next()
	b.Reset()
	if d := b.Next(); d > 110*time.Millisecond {
		t.Errorf("after Reset: %v", d)
	}
	var z Backoff
	if d := z.Next(); d < DefaultMinBackoff*9/10 || d > DefaultMinBackoff*11/10 {
		t.Errorf("zero value: %v", d)
	}
}

func TestSSHCommand(t *testing.T) {
	h, err := model.ParseHost("ssh://user@server1:2222")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(SSHCommand(h, 7), " ")
	want := "ssh -o BatchMode=yes -o ConnectTimeout=7 -p 2222 -- user@server1 docker system dial-stdio"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestIsNotFoundNil(t *testing.T) {
	if IsNotFound(nil) || IsNotFound(errors.New("x")) {
		t.Error("unexpected true")
	}
}

func TestEventsEndedPrefersJobError(t *testing.T) {
	r := &runner{host: model.Host{Target: "user@server1"}}
	real := errors.New("unexpected EOF")
	sctx, cancel := context.WithCancelCause(context.Background())
	cancel(real) // a job failed the session
	if got := r.eventsEnded(sctx, cancel, context.Canceled); !errors.Is(got, real) {
		t.Errorf("got %v, want the job error", got)
	}

	sctx, cancel = context.WithCancelCause(context.Background())
	defer cancel(nil)
	got := r.eventsEnded(sctx, cancel, io.ErrUnexpectedEOF)
	if !errors.Is(got, io.ErrUnexpectedEOF) || !strings.Contains(got.Error(), "events stream") {
		t.Errorf("got %v, want the wrapped events stream error", got)
	}
}

// Docker writes each 16 KiB chunk of a long line as a frame of its own, with
// its own timestamp prefix and no newline.
func TestDecodePartialFrames(t *testing.T) {
	var in []byte
	in = append(in, frame(1, "2026-01-01T10:00:00.1Z aaa")...)
	in = append(in, frame(2, "2026-01-01T10:00:00.15Z err")...) // other stream, own state
	in = append(in, frame(1, "2026-01-01T10:00:00.2Z bbb")...)
	in = append(in, frame(1, "2026-01-01T10:00:00.3Z ccc\n")...)
	in = append(in, frame(1, "2026-01-01T10:00:01Z next\n")...)
	in = append(in, frame(2, "2026-01-01T10:00:00.4Z or\n")...)
	got := collect(t, in, false, LogRequest{})
	var lines []string
	for _, e := range got {
		lines = append(lines, e.Line)
	}
	want := []string{"aaabbbccc", "next", "error"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	if !got[0].Time.Equal(time.Date(2026, 1, 1, 10, 0, 0, 100_000_000, time.UTC)) {
		t.Errorf("long line time = %v, want the first chunk's", got[0].Time)
	}
}
