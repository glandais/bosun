package status

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

func TestReport(t *testing.T) {
	var b bytes.Buffer
	r := New(&b)
	r.Report(Working, "Hi")
	r.Report(Working, "Hi") // unchanged: not repeated
	r.Report(Done, "")
	want := "\x1b]7501;state=working:app=bosun:msg=SGk=\x1b\\" +
		"\x1b]7501;state=done:app=bosun\x1b\\"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
	(*Reporter)(nil).Report(Done, "ignored")
}

func TestReportThrottled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b bytes.Buffer
		r := New(&b)
		expect := func(step string, want ...string) {
			t.Helper()
			synctest.Wait()
			r.mu.Lock() // the timer goroutine writes to b
			defer r.mu.Unlock()
			var all string
			for _, m := range want {
				all += encode(Working, m)
			}
			if b.String() != all {
				t.Errorf("%s: got %q, want %q", step, b.String(), all)
			}
			b.Reset()
		}
		r.ReportThrottled(Working, "1")
		r.ReportThrottled(Working, "2")
		r.ReportThrottled(Working, "3")
		expect("first is immediate", "1")
		time.Sleep(throttle)
		expect("latest of the burst follows", "3")
		r.ReportThrottled(Working, "4")
		r.Report(Working, "5")
		expect("Report is immediate", "5")
		time.Sleep(2 * throttle)
		expect("Report superseded the waiting one")
		r.ReportThrottled(Working, "6")
		expect("quiet period over", "6")
	})
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"a\nb\tc\x1b]d\x7f": "a b c ]d",
		"a\u009bb":          "a b",
		"a\xffb":            "a\uFFFDb",
		"é":                 "é",
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
	got := clean("a" + strings.Repeat("é", maxMsg))
	if len(got) != maxMsg-1 || !utf8.ValidString(got) {
		t.Errorf("truncated to %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if n := base64.StdEncoding.EncodedLen(maxMsg); n > 2732 {
		t.Errorf("encoded message may take %d bytes", n)
	}
}

func TestEnabled(t *testing.T) {
	env := func(string) string { return "" }
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if Enabled(&bytes.Buffer{}, env) || Enabled(f, env) || Enabled((*os.File)(nil), env) {
		t.Error("enabled on something that is not a terminal")
	}
}
