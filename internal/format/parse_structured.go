package format

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Well known keys, in priority order.
var (
	timeKeys  = []string{"timestamp", "time", "ts", "t", "@timestamp"}
	levelKeys = []string{"level", "lvl", "severity", "s"}
	msgKeys   = []string{"message", "msg"}
)

// kv is one raw key/value pair of a structured line. raw is the JSON text of
// the value for JSON lines, the unquoted text for logfmt lines (quoted is
// then irrelevant).
type kv struct {
	key string
	raw string
	// str is true when raw is already a decoded string value.
	str bool
}

// parseJSON parses a JSON object line. ok is false when s is not a valid
// JSON object (the caller then falls back to other shapes).
func parseJSON(s string) (Parsed, bool) {
	pairs, ok := decodeObject(s)
	if !ok {
		return Parsed{}, false
	}
	return assemble(KindJSON, pairs, true), true
}

// decodeObject decodes a JSON object into ordered pairs, keeping the raw
// text of every value.
func decodeObject(s string) ([]kv, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var pairs []kv
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, isStr := kt.(string)
		if !isStr {
			return nil, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		pairs = append(pairs, kv{key: key, raw: string(raw)})
	}
	if tok, err = dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	if dec.InputOffset() != int64(len(s)) {
		return nil, false // trailing data after the object
	}
	return pairs, true
}

// jsonString decodes a raw JSON value as a string.
func jsonString(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	if strings.IndexByte(raw, '\\') < 0 && utf8.ValidString(raw) {
		return raw[1 : len(raw)-1], true
	}
	var v string
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return "", false
	}
	return v, true
}

// displayValue renders a raw JSON value for key=value display.
func displayValue(raw string) string {
	if raw == "" {
		return raw
	}
	switch raw[0] {
	case '"':
		if v, ok := jsonString(raw); ok {
			return v
		}
	case '{', '[':
		var b bytes.Buffer
		if json.Compact(&b, []byte(raw)) == nil {
			return b.String()
		}
	}
	return raw
}

// isTimeValue tells whether a value of a time-ish key looks like an
// application timestamp worth dropping.
func isTimeValue(p kv) bool {
	if p.str {
		return true
	}
	if p.raw == "" {
		return false
	}
	switch p.raw[0] {
	case '"':
		return true
	case '{':
		return strings.Contains(p.raw, `"$date"`)
	case '[', 't', 'f', 'n':
		return false
	}
	return len(p.raw) >= 9 // epoch seconds / millis / nanos
}

// findKey returns the index of the first pair with the given key, or -1.
func findKey(pairs []kv, key string) int {
	for i := range pairs {
		if pairs[i].key == key {
			return i
		}
	}
	return -1
}

// assemble extracts time, level and message from pairs; everything else
// becomes a field in source order.
func assemble(kind Kind, pairs []kv, isJSON bool) Parsed {
	used := make([]bool, len(pairs))
	res := Parsed{Kind: kind}

	for _, k := range timeKeys {
		if i := findKey(pairs, k); i >= 0 && isTimeValue(pairs[i]) {
			used[i] = true
			break
		}
	}
	for _, k := range levelKeys {
		i := findKey(pairs, k)
		if i < 0 {
			continue
		}
		if lv := pairLevel(pairs[i], k, isJSON); lv != LevelNone {
			res.Level = lv
			used[i] = true
			break
		}
	}
	msgFound := false
	for _, k := range msgKeys {
		i := findKey(pairs, k)
		if i < 0 {
			continue
		}
		if v, ok := pairString(pairs[i]); ok {
			res.Message = v
			used[i] = true
			msgFound = true
			break
		}
	}

	// fields.message (JSON only): flatten the "fields" object.
	flatIdx := -1
	var flat []kv
	if isJSON && !msgFound {
		if i := findKey(pairs, "fields"); i >= 0 && strings.HasPrefix(pairs[i].raw, "{") {
			if sub, ok := decodeObject(pairs[i].raw); ok {
				if j := findKey(sub, "message"); j >= 0 {
					if v, ok := jsonString(sub[j].raw); ok {
						res.Message = v
						flatIdx = i
						used[i] = true
						flat = append(sub[:j:j], sub[j+1:]...)
					}
				}
			}
		}
	}

	for i, p := range pairs {
		if i == flatIdx {
			for _, f := range flat {
				name := f.key
				if findKey(pairs, name) >= 0 || hasField(res.Fields, name) {
					name = "fields." + name
				}
				res.Fields = append(res.Fields, Field{Key: name, Value: displayValue(f.raw)})
			}
			continue
		}
		if used[i] {
			continue
		}
		v := p.raw
		if isJSON {
			v = displayValue(p.raw)
		}
		res.Fields = append(res.Fields, Field{Key: p.key, Value: v})
	}
	return res
}

func hasField(fs []Field, key string) bool {
	for _, f := range fs {
		if f.Key == key {
			return true
		}
	}
	return false
}

func pairString(p kv) (string, bool) {
	if p.str {
		return p.raw, true
	}
	return jsonString(p.raw)
}

// pairLevel interprets a level value. Numbers are pino-style levels and only
// accepted for the "level" key of JSON lines.
func pairLevel(p kv, key string, isJSON bool) Level {
	if v, ok := pairString(p); ok {
		return levelWord(v, len(v) == 1 && isJSON, false)
	}
	if isJSON && key == "level" {
		if n, err := strconv.Atoi(p.raw); err == nil {
			switch {
			case n >= 60:
				return LevelFatal
			case n >= 50:
				return LevelError
			case n >= 40:
				return LevelWarn
			case n >= 30:
				return LevelInfo
			case n >= 20:
				return LevelDebug
			case n >= 10:
				return LevelTrace
			}
		}
	}
	return LevelNone
}

// parseLogfmt parses a line made only of key=value pairs. It needs at least
// two pairs and one well known key.
func parseLogfmt(s string) (Parsed, bool) {
	if len(s) < 5 || strings.IndexByte(s, '=') < 0 {
		return Parsed{}, false
	}
	var pairs []kv
	known := false
	i := 0
	for i < len(s) {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		if i >= len(s) {
			break
		}
		ks := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '"' {
			i++
		}
		if i >= len(s) || s[i] != '=' || i == ks {
			return Parsed{}, false
		}
		key := s[ks:i]
		i++ // '='
		var val string
		if i < len(s) && s[i] == '"' {
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				return Parsed{}, false
			}
			q := s[i : j+1]
			if u, err := strconv.Unquote(q); err == nil {
				val = u
			} else {
				val = q[1 : len(q)-1]
			}
			i = j + 1
			if i < len(s) && s[i] != ' ' {
				return Parsed{}, false
			}
		} else {
			vs := i
			for i < len(s) && s[i] != ' ' {
				i++
			}
			val = s[vs:i]
		}
		if isKnownKey(key) {
			known = true
		}
		pairs = append(pairs, kv{key: key, raw: val, str: true})
	}
	if len(pairs) < 2 || !known {
		return Parsed{}, false
	}
	return assemble(KindLogfmt, pairs, false), true
}

func isKnownKey(k string) bool {
	switch k {
	case "time", "ts", "t", "level", "lvl", "msg", "message":
		return true
	}
	return false
}
