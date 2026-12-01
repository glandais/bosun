package format

import "strings"

// Level is a normalised log level. The zero value means "no level detected".
type Level uint8

// Levels, in increasing severity.
const (
	LevelNone Level = iota
	LevelTrace
	LevelDebug
	LevelInfo
	LevelNotice
	LevelWarn
	LevelError
	LevelFatal
)

// String returns the upper-case label ("" for LevelNone).
func (l Level) String() string {
	switch l {
	case LevelTrace:
		return "TRACE"
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelNotice:
		return "NOTICE"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	case LevelFatal:
		return "FATAL"
	default:
		return ""
	}
}

// Kind is the detected shape of a line.
type Kind uint8

// Line kinds.
const (
	KindPlain Kind = iota
	KindJSON
	KindLogfmt
)

// Field is one extra key/value pair kept for display, in source order.
type Field struct {
	Key string
	// Value is the display form: strings unquoted, numbers/bools/null as
	// written, nested objects and arrays as compact JSON.
	Value string
}

// Parsed is the result of Parse.
type Parsed struct {
	Kind  Kind
	Level Level
	// Message is the human message: the message/msg value for JSON and
	// logfmt, the (possibly timestamp-stripped) text for plain lines. It can
	// be empty (e.g. JSON with no message key, rendered as fields only).
	Message string
	// Fields are the remaining key/values (JSON, logfmt), in source order,
	// excluding the keys consumed as time, level and message. Empty for
	// plain text.
	Fields []Field
}

// Parse classifies one log line (ANSI escapes already stripped by the
// caller, see StripANSI) and extracts level, message and fields. It never
// fails and never loses content: whatever it does not understand stays in
// Message (plain) or Fields.
//
// Rules (the contract, see the tests for the synthetic samples):
//
// JSON: a line that is a JSON object (after trimming spaces). Keys looked up
// case-sensitively, first match wins:
//   - time: timestamp, time, ts, t, @timestamp (value may be nested, e.g.
//     {"t":{"$date":"..."}}). The application time is dropped from the
//     output (the Docker time is shown instead).
//   - level: level, lvl, severity, s. Single letters map: I=info, W=warn,
//     E=error, F=fatal, D=debug (case-insensitive). Unknown strings keep no
//     level but stay visible as a field.
//   - message: message, msg, then fields.message (the "fields" object then
//     contributes its other keys as fields, flattened as "key" if not
//     clashing, else "fields.key").
//   - everything else becomes Fields in source order. JSON without level
//     nor message renders as key=value pairs only.
//
// logfmt: a line made of key=value pairs (values may be quoted) where at
// least two pairs parse and one of the keys is a known time, level or
// message key. Keys: time, ts, t / level, lvl / msg, message. Same output
// as JSON.
//
// Plain text: the line is not rewritten, except that a leading application
// timestamp is stripped when it is one of the well known shapes (ISO-8601 /
// RFC3339 with optional fraction and zone, "2006-01-02 15:04:05[.000]
// [TZ]", "2006/01/02 15:04:05") and the remainder is not empty. A level is
// detected from a token such as INFO, WARN, WARNING, WRN, ERROR, ERR,
// DEBUG, DBG, FATAL, CRITICAL, NOTICE, TRACE, LOG: (postgres, = info),
// "[error]"-style bracketed words, "level:" prefixes, single-letter glog
// prefixes (I0101/W0101/E0101/F0101) and similar. Detection is
// conservative: it looks at the first few tokens only, so a word like
// "error" deep inside a message does not make the line an ERROR.
func Parse(line string) Parsed {
	t := strings.TrimSpace(line)
	if len(t) >= 2 && t[0] == '{' && t[len(t)-1] == '}' {
		if r, ok := parseJSON(t); ok {
			return r
		}
	}
	if r, ok := parseLogfmt(t); ok {
		return r
	}
	return parsePlain(line)
}
