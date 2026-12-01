// Package format classifies and pretty-prints log lines.
//
// Owner: B. Synthetic sample lines (one per line, real ESC bytes, a Java
// stack trace with tab-indented continuation lines and an empty line at the
// end) are in testdata/samples.txt.
//
// The package is pure: no goroutine, no global mutable state, no I/O other
// than writing to the io.Writer given to NewPrinter. It never drops content:
// whatever it cannot parse is printed as plain text.
//
// Output layout of one Entry (one output line per Entry, always):
//
//	HH:MM:SS.mmm <source> <LEVEL> <message>  key=value key=value ...
//
// Columns:
//   - time: Entry.Time (the Docker timestamp) in local time, or UTC with
//     Options.UTC; millisecond precision, no date.
//   - source: the string given to Print, padded on the right to the widest
//     source printed so far (column alignment grows, never shrinks), and
//     coloured with a stable colour derived from the container's host and
//     name (same container, same colour, in every run and across
//     re-creations that keep the name).
//   - LEVEL: fixed width (5 columns: "TRACE", "DEBUG", "INFO ", "WARN ",
//     "ERROR", "FATAL", "NOTE " ... B picks the exact labels), coloured by
//     level; blank padding when no level was detected. A line on Stderr
//     with no detected level gets a discreet stderr marker in that column
//     (B's choice, e.g. a dim "err" or "!"), never a fake ERROR level.
//   - message, then the remaining fields as key=value, dimmed. Values that
//     need it are quoted (strconv.Quote style); nested JSON objects/arrays
//     are rendered as compact JSON.
//
// With Options.Raw the line is printed untouched after time, source and the
// stderr marker (no level, no parsing), still subject to the ANSI rule below.
//
// ANSI: when colour is on, escapes already present in the line are kept
// as-is (and a reset is written at the end of the line); when colour is off
// they are stripped. Parsing and level detection always work on the
// stripped text. When colour is off the output contains no escape at all.
package format

import (
	"hash/fnv"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/glandais/bosun/internal/model"
)

// Options configures a Printer.
type Options struct {
	// Color enables ANSI colours (see ColorEnabled to compute it).
	Color bool
	// Raw prints the application line untouched (see package doc).
	Raw bool
	// UTC prints times in UTC instead of the local time zone.
	UTC bool
}

// maxSourceWidth caps the source column; longer names keep their host
// prefix, if any, and their tail (the service), around an ellipsis.
const maxSourceWidth = 40

const (
	sgrReset = "\x1b[0m"
	sgrDim   = "\x1b[2m"
)

// palette holds 256-colour codes readable on dark and light backgrounds.
var palette = [...]uint8{
	33, 37, 70, 134, 166, 172, 98, 36, 204, 106, 67, 130,
	142, 31, 133, 105, 29, 167, 68, 136, 96, 74, 100, 169,
}

// Printer renders entries to an io.Writer. It keeps a little state (source
// column width, colour assignment), so one Printer must be used for the
// whole output stream. A Printer is NOT safe for concurrent use; merge.Run
// calls its Sink from a single goroutine, which is the intended caller.
type Printer struct {
	w     io.Writer
	opts  Options
	buf   []byte
	width int
	// colors caches the SGR prefix of each container (keyed by host/name).
	colors map[string]string
}

// NewPrinter returns a Printer writing to w.
func NewPrinter(w io.Writer, opts Options) *Printer {
	return &Printer{w: w, opts: opts, colors: make(map[string]string)}
}

// Print renders e as exactly one line (terminated by "\n") with the given
// displayed source (computed by the caller with model.Namer). The whole
// line is written with a single Write call. The error returned is the
// writer's error as-is or wrapped with %w (callers test errors.Is(err,
// syscall.EPIPE)).
func (p *Printer) Print(e model.Entry, source string) error {
	color := p.opts.Color
	b := p.buf[:0]

	// Time.
	t := e.Time
	if p.opts.UTC {
		t = t.UTC()
	} else {
		t = t.Local()
	}
	b = p.styled(b, sgrDim, color, func(b []byte) []byte { return t.AppendFormat(b, "15:04:05.000") })
	b = append(b, ' ')

	// Source.
	b = p.appendSource(b, e, source)
	b = append(b, ' ')

	hasESC := strings.IndexByte(e.Line, 0x1b) >= 0
	var parsed Parsed
	var msg []byte
	if p.opts.Raw {
		if color {
			msg = appendSafe(nil, e.Line, true)
		} else {
			msg = appendSafe(nil, StripANSI(e.Line), false)
		}
	} else {
		stripped := e.Line
		if hasESC {
			stripped = StripANSI(e.Line)
		}
		parsed = Parse(stripped)
		if color && hasESC && parsed.Kind == KindPlain {
			// Keep the application's own colours untouched.
			msg = appendSafe(nil, e.Line, true)
		} else {
			msg = appendSafe(nil, parsed.Message, false)
		}
	}

	// Level column.
	b = p.appendLevel(b, parsed.Level, e.Stream, color)
	b = append(b, ' ')

	b = append(b, msg...)
	if color && hasESC {
		b = append(b, sgrReset...)
	}

	if len(parsed.Fields) > 0 {
		if len(msg) > 0 {
			b = append(b, ' ', ' ')
		}
		if color {
			b = append(b, sgrDim...)
		}
		for i, f := range parsed.Fields {
			if i > 0 {
				b = append(b, ' ')
			}
			b = appendQuoted(b, f.Key)
			b = append(b, '=')
			b = appendQuoted(b, f.Value)
		}
		if color {
			b = append(b, sgrReset...)
		}
	}

	// Drop the padding left by an empty message.
	for len(b) > 0 && b[len(b)-1] == ' ' {
		b = b[:len(b)-1]
	}
	b = append(b, '\n')
	p.buf = b

	n, err := p.w.Write(b)
	if err != nil {
		return err
	}
	if n < len(b) {
		return io.ErrShortWrite
	}
	return nil
}

func (p *Printer) styled(b []byte, sgr string, color bool, f func([]byte) []byte) []byte {
	if !color {
		return f(b)
	}
	b = append(b, sgr...)
	b = f(b)
	return append(b, sgrReset...)
}

// Reserve widens the source column so that source fits without growing it
// later (the caller reserves the names of the containers it knows about
// before their first line is printed). The column never shrinks.
func (p *Printer) Reserve(source string) {
	_, n := fitSource(source)
	p.width = max(p.width, n)
}

// fitSource returns the displayable source, truncated to maxSourceWidth, and
// its width in runes.
func fitSource(source string) (string, int) {
	s := string(appendSafe(nil, source, false))
	n := utf8.RuneCountInString(s)
	if n > maxSourceWidth {
		r := []rune(s)
		// Keep a "host:" prefix (multi-host sources) when it leaves room for
		// a meaningful tail, then the tail (service and slot).
		head := 0
		if i := strings.IndexRune(s, ':'); i > 0 && (strings.IndexByte(s, '/') < 0 || i < strings.IndexByte(s, '/')) {
			if h := utf8.RuneCountInString(s[:i+1]); h <= maxSourceWidth/2 {
				head = h
			}
		}
		s = string(r[:head]) + "…" + string(r[n-(maxSourceWidth-head-1):])
		n = maxSourceWidth
	}
	return s, n
}

// appendSource writes the source padded to the widest source seen so far.
func (p *Printer) appendSource(b []byte, e model.Entry, source string) []byte {
	s, n := fitSource(source)
	if n > p.width {
		p.width = n
	}
	if p.opts.Color {
		b = append(b, p.sourceColor(e)...)
	}
	b = append(b, s...)
	if p.opts.Color {
		b = append(b, sgrReset...)
	}
	for i := n; i < p.width; i++ {
		b = append(b, ' ')
	}
	return b
}

// sourceColor returns the stable SGR prefix of the container's colour.
func (p *Printer) sourceColor(e model.Entry) string {
	key := ""
	if e.Container != nil {
		key = e.Container.Host + "/" + e.Container.Name
	}
	if c, ok := p.colors[key]; ok {
		return c
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	c := "\x1b[38;5;" + strconv.Itoa(int(palette[h.Sum32()%uint32(len(palette))])) + "m"
	p.colors[key] = c
	return c
}

// appendLevel writes the fixed-width (5 columns) level column.
func (p *Printer) appendLevel(b []byte, lv Level, st model.Stream, color bool) []byte {
	label, sgr := "", ""
	switch lv {
	case LevelTrace:
		label, sgr = "TRACE", "90"
	case LevelDebug:
		label, sgr = "DEBUG", "36"
	case LevelInfo:
		label, sgr = "INFO", "32"
	case LevelNotice:
		label, sgr = "NOTE", "34"
	case LevelWarn:
		label, sgr = "WARN", "33"
	case LevelError:
		label, sgr = "ERROR", "31"
	case LevelFatal:
		label, sgr = "FATAL", "1;97;41"
	default:
		if st == model.Stderr {
			label, sgr = "!", "2"
		}
	}
	if label == "" {
		return append(b, "     "...)
	}
	if color {
		b = append(b, "\x1b["...)
		b = append(b, sgr...)
		b = append(b, 'm')
	}
	b = append(b, label...)
	if color {
		b = append(b, sgrReset...)
	}
	for i := len(label); i < 5; i++ {
		b = append(b, ' ')
	}
	return b
}

// appendQuoted writes s, quoted when it is empty or holds spaces, quotes,
// equal signs or non-printable characters.
func appendQuoted(b []byte, s string) []byte {
	if needsQuote(s) {
		return strconv.AppendQuote(b, s)
	}
	return append(b, s...)
}

func needsQuote(s string) bool {
	if s == "" {
		return true
	}
	if s[0] == '{' || s[0] == '[' {
		// Compact JSON (or a bracketed value): only unsafe bytes force quotes.
		for i := 0; i < len(s); i++ {
			if s[i] < ' ' || s[i] == 0x7f {
				return true
			}
		}
		return !utf8.ValidString(s) || hasNonPrintable(s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c == '"' || c == '=' || c == 0x7f || c >= 0x80 {
			if c >= 0x80 {
				return !utf8.ValidString(s) || hasNonPrintable(s)
			}
			return true
		}
	}
	return false
}

func hasNonPrintable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}

// appendSafe appends s with everything that could corrupt a terminal made
// harmless: control characters other than tab become \xNN (\n, \r),
// invalid UTF-8 becomes U+FFFD. With keepSGR, well-formed SGR colour
// sequences (ESC [ ... m) are copied as-is; every other escape is neutralised.
func appendSafe(b []byte, s string, keepSGR bool) []byte {
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c < 0x7f || c == '\t' {
			b = append(b, c)
			i++
			continue
		}
		if c == 0x1b && keepSGR {
			if n := sgrLen(s[i:]); n > 0 {
				b = append(b, s[i:i+n]...)
				i += n
				continue
			}
		}
		if c < 0x80 {
			switch c {
			case '\n':
				b = append(b, `\n`...)
			case '\r':
				b = append(b, `\r`...)
			default:
				b = append(b, `\x`...)
				b = append(b, hexDigits[c>>4], hexDigits[c&15])
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b = utf8.AppendRune(b, utf8.RuneError)
		case r >= 0x80 && r < 0xa0, r == 0x2028, r == 0x2029:
			b = append(b, `\u`...)
			b = append(b, hexDigits[r>>12&15], hexDigits[r>>8&15], hexDigits[r>>4&15], hexDigits[r&15])
		default:
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return b
}

const hexDigits = "0123456789abcdef"

// sgrLen returns the length of an SGR sequence "ESC [ (digits|;|:)* m" at
// the start of s, or 0.
func sgrLen(s string) int {
	if len(s) < 3 || s[0] != 0x1b || s[1] != '[' {
		return 0
	}
	for i := 2; i < len(s); i++ {
		switch c := s[i]; {
		case c == 'm':
			return i + 1
		case isDigit(c) || c == ';' || c == ':':
		default:
			return 0
		}
	}
	return 0
}
