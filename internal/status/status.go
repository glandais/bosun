// Package status reports what bosun is doing to the terminal with the
// Program Status Protocol (OSC 7501), revision 0.4:
// https://www.superlogical.com/rex/docs/build/program-status
//
// A report is "ESC ] 7501 ; key=value:key=value... ESC \". Terminals that do
// not know the sequence ignore it, so support is not queried. Each report
// replaces the previous one entirely; there is no heartbeat.
package status

import (
	"encoding/base64"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

// State is a program state of the protocol.
type State string

// States used by bosun ("blocked" and "clear" also exist).
const (
	// Working is dropped by the terminal when the process exits.
	Working State = "working"
	// Idle is reported when the user interrupts bosun.
	Idle State = "idle"
	// Done and Error outlive the process.
	Done  State = "done"
	Error State = "error"
)

const (
	appID = "bosun"
	// maxMsg is the protocol limit on the decoded message, in bytes.
	maxMsg = 2048
	// throttle is the minimum delay before a ReportThrottled is written.
	throttle = time.Second
)

// Enabled reports whether reports may be written to w: it must be a
// terminal, and TERM must not be "dumb".
func Enabled(w io.Writer, getenv func(string) string) bool {
	f, ok := w.(*os.File)
	return ok && f != nil && getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd()))
}

// Reporter writes status reports. A nil *Reporter discards them. It is safe
// for concurrent use; throttled reports are written from another goroutine.
type Reporter struct {
	mu      sync.Mutex
	w       io.Writer
	last    string
	lastAt  time.Time
	pending string      // latest throttled report, "" if none
	timer   *time.Timer // set while pending is
}

// New returns a Reporter writing to w.
func New(w io.Writer) *Reporter {
	return &Reporter{w: w}
}

// Report sends the state and a one-line message (may be empty). A report
// identical to the previous one is not sent again. Write errors are ignored:
// the status is only informative. A throttled report still waiting is
// superseded.
func (r *Reporter) Report(s State, msg string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.pending = ""
	r.write(encode(s, msg))
}

// ReportThrottled is Report for frequent updates: when the previous report
// is less than a second old, this one waits, and only the latest waiting
// report is written.
func (r *Reporter) ReportThrottled(s State, msg string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seq := encode(s, msg)
	if r.timer != nil {
		r.pending = seq
		return
	}
	wait := throttle - time.Since(r.lastAt)
	if wait <= 0 {
		r.write(seq)
		return
	}
	r.pending = seq
	r.timer = time.AfterFunc(wait, r.flush)
}

// flush writes the waiting report, unless Report superseded it.
func (r *Reporter) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == "" {
		return
	}
	r.write(r.pending)
	r.pending, r.timer = "", nil
}

// write sends seq unless it repeats the last report. r.mu is held.
func (r *Reporter) write(seq string) {
	if seq == r.last {
		return
	}
	r.last, r.lastAt = seq, time.Now()
	_, _ = io.WriteString(r.w, seq)
}

func encode(s State, msg string) string {
	seq := "\x1b]7501;state=" + string(s) + ":app=" + appID
	if msg = clean(msg); msg != "" {
		seq += ":msg=" + base64.StdEncoding.EncodeToString([]byte(msg))
	}
	return seq + "\x1b\\"
}

// clean makes msg acceptable: terminals refuse a whole report whose message
// is too long, is not UTF-8 or holds control characters.
func clean(msg string) string {
	msg = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(msg, "\uFFFD"))
	msg = strings.TrimSpace(msg)
	if len(msg) > maxMsg {
		n := maxMsg
		for !utf8.RuneStart(msg[n]) {
			n--
		}
		msg = msg[:n]
	}
	return msg
}
