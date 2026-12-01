package format

import (
	"bytes"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/glandais/bosun/internal/model"
)

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 123_000_000, time.UTC)

func ctr(name string) *model.Container {
	return model.NewContainer("local", "id-"+name, name, "img", nil, false)
}

func entry(name string, st model.Stream, line string) model.Entry {
	return model.Entry{Time: t0, Container: ctr(name), Stream: st, Line: line}
}

func TestPrintGolden(t *testing.T) {
	cases := []struct {
		name string
		opts Options
		e    model.Entry
		src  string
		want string
	}{
		{"json", Options{UTC: true}, entry("a", model.Stdout,
			`{"time":"2026-01-01T10:00:00Z","level":"INFO","msg":"http request","method":"GET","path":"/a b","nested":{"k":1}}`), "s/api",
			`10:00:00.123 s/api INFO  http request  method=GET path="/a b" nested={"k":1}`},
		{"logfmt", Options{UTC: true}, entry("a", model.Stdout, `level=error ts=1 msg="boom now" err=EOF`), "s/api",
			`10:00:00.123 s/api ERROR boom now  err=EOF`},
		{"plain level", Options{UTC: true}, entry("a", model.Stdout, "2026-01-01 10:00:00 WARN disk almost full"), "s/api",
			`10:00:00.123 s/api WARN  WARN disk almost full`},
		{"plain nolevel", Options{UTC: true}, entry("a", model.Stdout, "Server running"), "s/api",
			`10:00:00.123 s/api       Server running`},
		{"stderr marker", Options{UTC: true}, entry("a", model.Stderr, "something odd"), "s/api",
			`10:00:00.123 s/api !     something odd`},
		{"stderr level wins", Options{UTC: true}, entry("a", model.Stderr, "ERROR x"), "s/api",
			`10:00:00.123 s/api ERROR ERROR x`},
		{"empty line", Options{UTC: true}, entry("a", model.Stdout, ""), "s/api",
			`10:00:00.123 s/api`},
		{"continuation", Options{UTC: true}, entry("a", model.Stdout, "\tat Foo.bar(Foo.java:1)"), "s/api",
			"10:00:00.123 s/api       \tat Foo.bar(Foo.java:1)"},
		{"fields only", Options{UTC: true}, entry("a", model.Stdout, `{"tone":"light","ms":3}`), "s/api",
			`10:00:00.123 s/api       tone=light ms=3`},
		{"raw", Options{UTC: true, Raw: true}, entry("a", model.Stdout, `{"level":"INFO","msg":"x"}`), "s/api",
			`10:00:00.123 s/api       {"level":"INFO","msg":"x"}`},
		{"raw stderr", Options{UTC: true, Raw: true}, entry("a", model.Stderr, "\x1b[31mhi\x1b[0m"), "s/api",
			`10:00:00.123 s/api !     hi`},
		{"ansi stripped", Options{UTC: true}, entry("a", model.Stdout, "\x1b[90m2026-01-01T10:00:00Z\x1b[0m \x1b[33mWRN\x1b[0m hey"), "s/api",
			`10:00:00.123 s/api WARN  WRN hey`},
		{"control chars", Options{UTC: true}, entry("a", model.Stdout, "a\x00b\rc\xffd\x1b[2Je"), "s/api",
			"10:00:00.123 s/api       a\\x00b\\rc\uFFFDde"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		if err := NewPrinter(&buf, c.opts).Print(c.e, c.src); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := buf.String(); got != c.want+"\n" {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want+"\n")
		}
	}
}

func TestPrintColor(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf, Options{Color: true, UTC: true})
	e := entry("a", model.Stdout, "\x1b[33mWRN\x1b[0m \x1b[1mhey\x1b[0m")
	if err := p.Print(e, "src"); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if !strings.Contains(got, "\x1b[33mWRN\x1b[0m \x1b[1mhey\x1b[0m\x1b[0m\n") {
		t.Errorf("application colours not kept: %q", got)
	}
	if !strings.Contains(got, "\x1b[33mWARN\x1b[0m") {
		t.Errorf("level not coloured: %q", got)
	}
	// Non-SGR escapes are neutralised even with colour on.
	buf.Reset()
	_ = p.Print(entry("a", model.Stdout, "x\x1b[2Jy\x1b]0;t\x07"), "src")
	if strings.Contains(buf.String(), "\x1b[2J") || strings.Contains(buf.String(), "\x1b]") {
		t.Errorf("dangerous escape kept: %q", buf.String())
	}
	// Same container, same colour; different containers may differ.
	buf.Reset()
	_ = p.Print(entry("a", model.Stdout, "x"), "src")
	_ = p.Print(entry("a", model.Stdout, "y"), "src")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	pre := func(l string) string { return l[strings.Index(l, "\x1b[38;5;"):][:12] }
	if pre(lines[0]) != pre(lines[1]) {
		t.Error("colour not stable")
	}
}

func TestSourceWidth(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf, Options{UTC: true})
	_ = p.Print(entry("a", model.Stdout, "x"), "ab")
	_ = p.Print(entry("a", model.Stdout, "x"), "abcdef")
	_ = p.Print(entry("a", model.Stdout, "x"), "abc")
	_ = p.Print(entry("a", model.Stdout, "x"), strings.Repeat("z", 60))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if lines[0] != "10:00:00.123 ab       x" || lines[2] != "10:00:00.123 abc          x" {
		t.Errorf("padding: %q", lines)
	}
	if !strings.HasPrefix(lines[3], "10:00:00.123 …"+strings.Repeat("z", 39)+" ") {
		t.Errorf("truncation: %q", lines[3])
	}
}

func TestSourceTruncationKeepsHost(t *testing.T) {
	got, n := fitSource("server1:office-suite/office-suite-mastercontainer")
	want := "server1:…te/office-suite-mastercontainer"
	if got != want || n != maxSourceWidth || utf8.RuneCountInString(got) != maxSourceWidth {
		t.Errorf("got %q (%d), want %q", got, n, want)
	}
	// No host prefix, or a "host" too long to keep: plain tail.
	got, _ = fitSource(strings.Repeat("h", 30) + ":stack/" + strings.Repeat("s", 20))
	if !strings.HasPrefix(got, "…") {
		t.Errorf("long host kept: %q", got)
	}
}

func TestReserve(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf, Options{UTC: true})
	p.Reserve("abcdef")
	p.Reserve("ab")
	p.Reserve(strings.Repeat("z", 60))
	_ = p.Print(entry("a", model.Stdout, "x"), "ab")
	want := "10:00:00.123 ab" + strings.Repeat(" ", maxSourceWidth-2+7) + "x\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestLocalTime(t *testing.T) {
	var buf bytes.Buffer
	e := entry("a", model.Stdout, "x")
	_ = NewPrinter(&buf, Options{}).Print(e, "s")
	want := e.Time.Local().Format("15:04:05.000")
	if !strings.HasPrefix(buf.String(), want+" s ") {
		t.Errorf("got %q want prefix %q", buf.String(), want)
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestPrintWriteError(t *testing.T) {
	err := NewPrinter(failWriter{syscall.EPIPE}, Options{}).Print(entry("a", model.Stdout, "x"), "s")
	if !errors.Is(err, syscall.EPIPE) {
		t.Errorf("err = %v", err)
	}
}

func TestOutputInvariants(t *testing.T) {
	inputs := []string{
		"", "\x1b", "\x1b[", "\x1b[31", `{"a":"\u001b[31m"}`, `{"msg":"a\nb","k":"x\ty"}`,
		"\xff\xfe", `{"a":`, `a="b`, "k=\"\x1b[1m\" level=info", "\r\n", "\u2028", "\x9b31m",
	}
	for _, color := range []bool{false, true} {
		for _, raw := range []bool{false, true} {
			var buf bytes.Buffer
			p := NewPrinter(&buf, Options{Color: color, Raw: raw})
			for _, in := range inputs {
				buf.Reset()
				if err := p.Print(entry("a", model.Stderr, in), "src"); err != nil {
					t.Fatal(err)
				}
				out := buf.String()
				if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
					t.Errorf("color=%v raw=%v %q: not exactly one line: %q", color, raw, in, out)
				}
				if !color && strings.Contains(out, "\x1b") {
					t.Errorf("escape with colour off: %q", out)
				}
				if !utf8.ValidString(out) {
					t.Errorf("invalid UTF-8: %q", out)
				}
			}
		}
	}
}

func FuzzPrint(f *testing.F) {
	for _, c := range parseCases {
		f.Add(c.in)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var buf bytes.Buffer
		if err := NewPrinter(&buf, Options{}).Print(entry("a", model.Stdout, s), "src"); err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		if strings.Count(out, "\n") != 1 || strings.Contains(out, "\x1b") || !utf8.ValidString(out) {
			t.Errorf("bad output %q for %q", out, s)
		}
	})
}

func BenchmarkPrint(b *testing.B) {
	lines := []string{
		`{"timestamp":"2026-01-01T10:00:00.123456789Z","sequence":12,"loggerName":"com.example.Svc","level":"INFO","message":"Processing file","threadName":"executor-1","mdc":{}}`,
		`level=error ts=2026-01-01T10:00:00.274242915Z caller=ratestore.go:110 msg="error getting clients" err="empty ring"`,
		`2026-01-01 10:00:00.757 UTC [30] LOG:  checkpoint complete: wrote 17 buffers`,
		`GET /health 200 2 - 0.166 ms`,
	}
	p := NewPrinter(discard{}, Options{Color: true})
	es := make([]model.Entry, len(lines))
	for i, l := range lines {
		es[i] = entry("a", model.Stdout, l)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = p.Print(es[i%len(es)], "stack/service.1")
	}
}

func BenchmarkParse(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Parse(parseCases[i%len(parseCases)].in)
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
