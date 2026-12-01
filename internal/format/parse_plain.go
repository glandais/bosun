package format

import "strings"

// parsePlain handles unstructured text: it strips a well known leading
// application timestamp and detects a level without rewriting the line.
func parsePlain(line string) Parsed {
	res := Parsed{Kind: KindPlain, Message: line}
	if n := leadingTimestamp(line); n > 0 {
		rest := strings.TrimLeft(line[n:], " :")
		if rest != "" {
			res.Message = rest
		}
	}
	res.Level = detectLevel(res.Message)
	return res
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func digits(s string, at, n int) bool {
	if at+n > len(s) {
		return false
	}
	for i := at; i < at+n; i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

// leadingTimestamp returns the length of a well known timestamp at the start
// of s (optionally wrapped in brackets), or 0. The timestamp must be followed
// by a space, a colon or the end of the string.
//
// Shapes: ISO-8601/RFC3339 ("2006-01-02T15:04:05[.frac][Z|+hh:mm]"),
// "2006-01-02 15:04:05[.000|,000][ TZ]" and "2006/01/02 15:04:05[.frac]".
func leadingTimestamp(s string) int {
	i := 0
	bracket := false
	if len(s) > 0 && s[0] == '[' {
		bracket = true
		i = 1
	}
	if !digits(s, i, 4) || i+10 > len(s) {
		return 0
	}
	sep := s[i+4]
	if (sep != '-' && sep != '/') || !digits(s, i+5, 2) || s[i+7] != sep || !digits(s, i+8, 2) {
		return 0
	}
	i += 10
	if i >= len(s) || (s[i] != 'T' && s[i] != ' ') {
		return 0
	}
	i++
	if !digits(s, i, 2) || i+8 > len(s) || s[i+2] != ':' || !digits(s, i+3, 2) || s[i+5] != ':' || !digits(s, i+6, 2) {
		return 0
	}
	i += 8
	if i < len(s) && (s[i] == '.' || s[i] == ',') && i+1 < len(s) && isDigit(s[i+1]) {
		i++
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	// Zone attached to the time.
	if i < len(s) && s[i] == 'Z' {
		i++
	} else if n := offsetLen(s, i); n > 0 {
		i += n
	} else if i+1 < len(s) && s[i] == ' ' {
		// Zone separated by a space: "UTC", "CET", "+01:00".
		if n := offsetLen(s, i+1); n > 0 {
			i += 1 + n
		} else if n := zoneNameLen(s[i+1:]); n > 0 {
			i += 1 + n
		}
	}
	if bracket {
		if i >= len(s) || s[i] != ']' {
			return 0
		}
		i++
	}
	if i < len(s) && s[i] != ' ' && s[i] != ':' {
		return 0
	}
	return i
}

// offsetLen matches +hh:mm, +hhmm or +hh at s[i:] and returns its length.
func offsetLen(s string, i int) int {
	if i >= len(s) || (s[i] != '+' && s[i] != '-') || !digits(s, i+1, 2) {
		return 0
	}
	if i+3 < len(s) && s[i+3] == ':' && digits(s, i+4, 2) {
		return 6
	}
	if digits(s, i+3, 2) {
		return 5
	}
	return 3
}

// zoneNameLen matches an abbreviated zone name such as UTC, GMT, CET, CEST,
// IST at the start of s (followed by a space, ':' or the end) and returns its
// length. Level words never match.
func zoneNameLen(s string) int {
	n := 0
	for n < len(s) && s[n] >= 'A' && s[n] <= 'Z' {
		n++
	}
	if n < 3 || n > 4 || (n < len(s) && s[n] != ' ' && s[n] != ':' && s[n] != ']') {
		return 0
	}
	z := s[:n]
	if z == "UTC" || z == "GMT" || z[n-1] == 'T' {
		return n
	}
	return 0
}

// levelWord maps a level word to a Level. Single-letter words are only
// accepted when letters is true (structured lines such as {"s":"I"}); LOG
// (PostgreSQL) only when plain is true.
func levelWord(w string, letters, plain bool) Level {
	if len(w) == 0 || len(w) > 11 {
		return LevelNone
	}
	var buf [11]byte
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	switch string(buf[:len(w)]) {
	case "trace", "trc", "verbose", "silly":
		return LevelTrace
	case "debug", "dbg", "debu":
		return LevelDebug
	case "info", "inf", "information", "informational":
		return LevelInfo
	case "notice":
		return LevelNotice
	case "warn", "warning", "wrn":
		return LevelWarn
	case "error", "err", "erro", "severe":
		return LevelError
	case "fatal", "critical", "crit", "panic", "emerg", "emergency", "alert":
		return LevelFatal
	case "log":
		if plain {
			return LevelInfo
		}
	case "t":
		if letters {
			return LevelTrace
		}
	case "d":
		if letters {
			return LevelDebug
		}
	case "i":
		if letters {
			return LevelInfo
		}
	case "n":
		if letters {
			return LevelNotice
		}
	case "w":
		if letters {
			return LevelWarn
		}
	case "e":
		if letters {
			return LevelError
		}
	case "f":
		if letters {
			return LevelFatal
		}
	}
	return LevelNone
}

func isUpperWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return s != ""
}

// detectLevel looks for a level in the first few tokens of a plain line.
// Indented lines (continuations) never get a level.
func detectLevel(s string) Level {
	if s == "" || s[0] == ' ' || s[0] == '\t' {
		return LevelNone
	}
	if lv := glogLevel(s); lv != LevelNone {
		return lv
	}
	if lv := redisLevel(s); lv != LevelNone {
		return lv
	}
	window := 5
	if strings.HasPrefix(s, "[Nest]") {
		window = 10
	}
	expect := false
	idx := 0
	for pos := 0; pos < len(s) && idx < window; {
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
			pos++
		}
		start := pos
		for pos < len(s) && s[pos] != ' ' && s[pos] != '\t' {
			pos++
		}
		if start == pos {
			break
		}
		tok := s[start:pos]
		core := strings.Trim(tok, "[]()<>:,-|;")
		if core == "" {
			idx++
			continue
		}
		bracketed := tok[0] == '[' || tok[0] == '(' || tok[0] == '<'
		if expect {
			if lv := levelWord(core, false, true); lv != LevelNone {
				return lv
			}
			expect = false
		}
		switch core {
		case "level", "severity", "lvl":
			if tok[len(tok)-1] == ':' || tok[len(tok)-1] == '=' {
				expect = true
			}
		}
		if strings.IndexByte(core, ':') >= 0 {
			// Python style "Proc:INFO:logger:msg": all-caps parts only.
			for _, part := range strings.Split(core, ":") {
				if isUpperWord(part) {
					if lv := levelWord(part, false, true); lv != LevelNone {
						return lv
					}
				}
			}
		} else if lv := levelWord(core, false, true); lv != LevelNone {
			if bracketed || isUpperWord(core) || idx == 0 ||
				(idx <= 2 && tok[len(tok)-1] == ':') {
				return lv
			}
		}
		idx++
	}
	return LevelNone
}

// glogLevel detects the klog/glog prefix "I0101 10:00:00.000000".
func glogLevel(s string) Level {
	if len(s) < 6 || !digits(s, 1, 4) || s[5] != ' ' {
		return LevelNone
	}
	switch s[0] {
	case 'I':
		return LevelInfo
	case 'W':
		return LevelWarn
	case 'E':
		return LevelError
	case 'F':
		return LevelFatal
	}
	return LevelNone
}

// redisLevel detects "7:M 01 Jan 2026 10:00:00.435 # message".
func redisLevel(s string) Level {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	if i == 0 || i+2 >= len(s) || s[i] != ':' || s[i+1] < 'A' || s[i+1] > 'Z' || s[i+2] != ' ' {
		return LevelNone
	}
	toks := strings.SplitN(s[i+3:], " ", 6)
	if len(toks) < 5 || len(toks[3]) < 8 || toks[3][2] != ':' {
		return LevelNone
	}
	switch toks[4] {
	case ".":
		return LevelDebug
	case "-":
		return LevelInfo
	case "*":
		return LevelNotice
	case "#":
		return LevelWarn
	}
	return LevelNone
}
