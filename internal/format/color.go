package format

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// Colour modes accepted by --color.
const (
	ColorAuto   = "auto"
	ColorAlways = "always"
	ColorNever  = "never"
)

// ColorEnabled resolves the --color flag value:
//   - "always": true;
//   - "never": false;
//   - "auto" (or ""): true only when out is a terminal (golang.org/x/term),
//     the NO_COLOR environment variable is unset or empty
//     (https://no-color.org), and TERM is not "dumb".
//
// Any other mode returns an error. A nil getenv means os.Getenv (tests
// inject their own). A nil out counts as "not a terminal".
func ColorEnabled(mode string, out *os.File, getenv func(string) string) (bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch mode {
	case ColorAlways:
		return true, nil
	case ColorNever:
		return false, nil
	case ColorAuto, "":
		if getenv("NO_COLOR") != "" || getenv("TERM") == "dumb" || out == nil {
			return false, nil
		}
		return term.IsTerminal(int(out.Fd())), nil
	default:
		return false, fmt.Errorf("invalid --color value %q (want auto, always or never)", mode)
	}
}

// StripANSI removes ANSI escape sequences (CSI "ESC [ ... final byte", OSC
// "ESC ] ... BEL or ESC \", and two-character ESC sequences) from s. It
// returns s itself when s contains no ESC byte.
func StripANSI(s string) string {
	i := strings.IndexByte(s, 0x1b)
	if i < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	for i < len(s) {
		c := s[i]
		if c != 0x1b {
			j := strings.IndexByte(s[i:], 0x1b)
			if j < 0 {
				b.WriteString(s[i:])
				break
			}
			b.WriteString(s[i : i+j])
			i += j
			continue
		}
		i = skipEscape(s, i)
	}
	return b.String()
}

// skipEscape returns the index just after the escape sequence starting at
// s[i] (which is ESC). Malformed sequences are consumed as far as they go.
func skipEscape(s string, i int) int {
	i++ // ESC
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[': // CSI: parameters 0x30-0x3f, intermediates 0x20-0x2f, final 0x40-0x7e
		i++
		for i < len(s) {
			c := s[i]
			switch {
			case c >= 0x20 && c <= 0x3f:
				i++
			case c >= 0x40 && c <= 0x7e:
				return i + 1
			default: // aborted by a control or non-ASCII byte
				return i
			}
		}
		return i
	case ']', 'P', '_', '^', 'X': // OSC, DCS, APC, PM, SOS: ends with BEL or ESC \
		i++
		for i < len(s) {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b {
				if i+1 < len(s) && s[i+1] == '\\' {
					return i + 2
				}
				return i // a new escape starts here
			}
			i++
		}
		return i
	default: // two-character sequence, possibly with intermediates (ESC ( B)
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
			i++
		}
		return i
	}
}
