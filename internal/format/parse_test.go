package format

import (
	"os"
	"strings"
	"testing"
)

// parseCases covers every line of testdata/samples.txt (checked by
// TestSamplesCovered). fields are "key=value" joined by "|".
var parseCases = []struct {
	in      string
	kind    Kind
	level   Level
	message string
	fields  string
}{
	{"{\"timestamp\":\"2026-01-01T10:00:00.123456789Z\",\"sequence\":12,\"loggerName\":\"com.example.Svc\",\"level\":\"INFO\",\"message\":\"Processing file\",\"threadName\":\"executor-1\",\"mdc\":{}}", KindJSON, LevelInfo, "Processing file", "sequence=12|loggerName=com.example.Svc|threadName=executor-1|mdc={}"},
	{"{\"timestamp\":\"2026-01-01T10:00:00.123456Z\",\"level\":\"INFO\",\"fields\":{\"message\":\"route details\",\"input_points\":12,\"status\":\"ok\"}}", KindJSON, LevelInfo, "route details", "input_points=12|status=ok"},
	{"{\"time\":\"2026-01-01T10:00:00.1234Z\",\"level\":\"INFO\",\"msg\":\"http request\",\"method\":\"GET\",\"status\":404,\"latency\":186456977}", KindJSON, LevelInfo, "http request", "method=GET|status=404|latency=186456977"},
	{"{\"t\":{\"$date\":\"2026-01-01T10:00:00.486+00:00\"},\"s\":\"I\",  \"c\":\"STORAGE\",  \"id\":22430,   \"ctx\":\"Checkpointer\",\"msg\":\"WiredTiger message\",\"attr\":{\"message\":{\"ts_sec\":1}}}", KindJSON, LevelInfo, "WiredTiger message", "c=STORAGE|id=22430|ctx=Checkpointer|attr={\"message\":{\"ts_sec\":1}}"},
	{"{\"tone\":\"light\",\"tracks\":3,\"ms\":296,\"status\":\"ok\"}", KindJSON, LevelNone, "", "tone=light|tracks=3|ms=296|status=ok"},
	{"time=\"2026-01-01 10:00:00\" level=\"INFO\" msg=\"Completed in 10.3ms /path\" request_id=\"abc\" method=\"GET\" status=200", KindLogfmt, LevelInfo, "Completed in 10.3ms /path", "request_id=abc|method=GET|status=200"},
	{"time=2026-01-01T10:00:00.411Z level=INFO source=tls_config.go:395 msg=\"Listening on\" address=[::]:9187", KindLogfmt, LevelInfo, "Listening on", "source=tls_config.go:395|address=[::]:9187"},
	{"logger=watcher t=2026-01-01T10:00:00.187456001Z level=warn msg=\"poll cycle: zero manifests\"", KindLogfmt, LevelWarn, "poll cycle: zero manifests", "logger=watcher"},
	{"level=error ts=2026-01-01T10:00:00.274242915Z caller=ratestore.go:110 msg=\"error getting clients\" err=\"empty ring\"", KindLogfmt, LevelError, "error getting clients", "caller=ratestore.go:110|err=empty ring"},
	{"\x1b[90m2026-01-01T10:00:00Z\x1b[0m \x1b[33mWRN\x1b[0m \x1b[1mHealth check failed.\x1b[0m \x1b[36merror=\x1b[0m\"503\"", KindPlain, LevelWarn, "WRN Health check failed. error=\"503\"", ""},
	{"\x1b[32m[Nest] 7  - \x1b[39m01/01/2026, 1:10:00 PM \x1b[32m    LOG\x1b[39m \x1b[33m[Api:Repo]\x1b[39m \x1b[32mWebsocket Connect\x1b[39m", KindPlain, LevelInfo, "[Nest] 7  - 01/01/2026, 1:10:00 PM     LOG [Api:Repo] Websocket Connect", ""},
	{"2026-01-01 10:00:00.757 UTC [30] LOG:  checkpoint complete: wrote 17 buffers", KindPlain, LevelInfo, "[30] LOG:  checkpoint complete: wrote 17 buffers", ""},
	{"2026-01-01 10:00:00.064 UTC [15813] ERROR:  duplicate key value violates unique constraint \"x_pkey\"", KindPlain, LevelError, "[15813] ERROR:  duplicate key value violates unique constraint \"x_pkey\"", ""},
	{"2026-01-01 10:00:00.064 UTC [15813] DETAIL:  Key (id)=(1) already exists.", KindPlain, LevelNone, "[15813] DETAIL:  Key (id)=(1) already exists.", ""},
	{"2026-01-01 11:00:00.731 CET [28] LOG:  checkpoint starting: time", KindPlain, LevelInfo, "[28] LOG:  checkpoint starting: time", ""},
	{"7:M 01 Jan 2026 10:00:00.435 # Slow command off-CPU (blocked): took 81193us", KindPlain, LevelWarn, "7:M 01 Jan 2026 10:00:00.435 # Slow command off-CPU (blocked): took 81193us", ""},
	{"2026/01/01 10:00:00 [watchdog.execute] Monitored group=prod; success=true; duration=12ms", KindPlain, LevelNone, "[watchdog.execute] Monitored group=prod; success=true; duration=12ms", ""},
	{"2026-01-01 10:00:00,278:MainProcess:INFO:app.front.event:event received", KindPlain, LevelInfo, "MainProcess:INFO:app.front.event:event received", ""},
	{"203.0.113.7 - - [01/Jan/2026:10:00:00 +0000] \"GET /x HTTP/1.0\" 200 7425 \"-\" \"Mozilla/5.0\"", KindPlain, LevelNone, "203.0.113.7 - - [01/Jan/2026:10:00:00 +0000] \"GET /x HTTP/1.0\" 200 7425 \"-\" \"Mozilla/5.0\"", ""},
	{"error [2026-01-01 11:00:00.457 +01:00] Plugin failed to ServeHTTP caller=\"plugin/client_rpc.go:574\" error=EOF", KindPlain, LevelError, "error [2026-01-01 11:00:00.457 +01:00] Plugin failed to ServeHTTP caller=\"plugin/client_rpc.go:574\" error=EOF", ""},
	{"WARN  2026-01-01 10:00:00,639 [shard 0:clus] cluster - balancer.cc:393 - A licence is required", KindPlain, LevelWarn, "WARN  2026-01-01 10:00:00,639 [shard 0:clus] cluster - balancer.cc:393 - A licence is required", ""},
	{"[01-Jan-2026 10:00:00] WARNING: [pool www] child 1269134 exited on signal 9 (SIGKILL)", KindPlain, LevelWarn, "[01-Jan-2026 10:00:00] WARNING: [pool www] child 1269134 exited on signal 9 (SIGKILL)", ""},
	{"2026-01-01T10:00:00.908214+00:00 mail postfix/anvil[2268422]: statistics: max connection rate 1/60s", KindPlain, LevelNone, "mail postfix/anvil[2268422]: statistics: max connection rate 1/60s", ""},
	{"I0101 10:00:00.766905       1 manager.go:363] Starting recovery of all containers", KindPlain, LevelInfo, "I0101 10:00:00.766905       1 manager.go:363] Starting recovery of all containers", ""},
	{"Info: Child (20) said Info: max locked memory (soft): 8388608 bytes", KindPlain, LevelInfo, "Info: Child (20) said Info: max locked memory (soft): 8388608 bytes", ""},
	{"Server running at http://localhost:3000", KindPlain, LevelNone, "Server running at http://localhost:3000", ""},
	{"GET /health 200 2 - 0.166 ms", KindPlain, LevelNone, "GET /health 200 2 - 0.166 ms", ""},
	{"java.lang.IllegalStateException: boom", KindPlain, LevelNone, "java.lang.IllegalStateException: boom", ""},
	{"\tat com.example.Svc.run(Svc.java:42)", KindPlain, LevelNone, "\tat com.example.Svc.run(Svc.java:42)", ""},
	{"\tat java.base/java.lang.Thread.run(Thread.java:1583)", KindPlain, LevelNone, "\tat java.base/java.lang.Thread.run(Thread.java:1583)", ""},
}

func fieldString(fs []Field) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = f.Key + "=" + f.Value
	}
	return strings.Join(parts, "|")
}

func TestParseSamples(t *testing.T) {
	for _, c := range parseCases {
		p := Parse(StripANSI(c.in))
		if p.Kind != c.kind || p.Level != c.level || p.Message != c.message || fieldString(p.Fields) != c.fields {
			t.Errorf("Parse(%q)\n got kind=%d level=%v message=%q fields=%q\nwant kind=%d level=%v message=%q fields=%q",
				c.in, p.Kind, p.Level, p.Message, fieldString(p.Fields), c.kind, c.level, c.message, c.fields)
		}
	}
}

func TestSamplesCovered(t *testing.T) {
	data, err := os.ReadFile("testdata/samples.txt")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, c := range parseCases {
		have[c.in] = true
	}
	for _, l := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if l != "" && !have[l] {
			t.Errorf("sample not covered by parseCases: %q", l)
		}
	}
}

func TestParseEdgeCases(t *testing.T) {
	cases := []struct {
		in      string
		kind    Kind
		level   Level
		message string
		fields  string
	}{
		{"", KindPlain, LevelNone, "", ""},
		{"{}", KindJSON, LevelNone, "", ""},
		{`{"level":30,"msg":"pino"}`, KindJSON, LevelInfo, "pino", ""},
		{`{"level":"verbose?","msg":"x"}`, KindJSON, LevelNone, "x", "level=verbose?"},
		{`{"severity":"ERROR","message":"m","t":5}`, KindJSON, LevelError, "m", "t=5"},
		{`{"msg":"a","fields":{"x":1}}`, KindJSON, LevelNone, "a", `fields={"x":1}`},
		{`{"a":1,"fields":{"message":"m","a":2}}`, KindJSON, LevelNone, "m", "a=1|fields.a=2"},
		{`{"a":[1,{"b": 2}]}`, KindJSON, LevelNone, "", `a=[1,{"b":2}]`},
		{`{"a":1} trailing`, KindPlain, LevelNone, `{"a":1} trailing`, ""},
		{`{"a":`, KindPlain, LevelNone, `{"a":`, ""},
		{`{broken}`, KindPlain, LevelNone, `{broken}`, ""},
		{`a=1 b=2`, KindPlain, LevelNone, `a=1 b=2`, ""},
		{`level=warn msg="a \"q\""`, KindLogfmt, LevelWarn, `a "q"`, ""},
		{`level=warn msg="unterminated`, KindPlain, LevelNone, `level=warn msg="unterminated`, ""},
		{`level=warn msg`, KindPlain, LevelNone, `level=warn msg`, ""},
		{"2026-01-01T10:00:00Z", KindPlain, LevelNone, "2026-01-01T10:00:00Z", ""},
		{"2026-01-01 10:00:00 ERROR boom", KindPlain, LevelError, "ERROR boom", ""},
		{"2026-01-01 10:00:00.5 UTC INFO boom", KindPlain, LevelInfo, "INFO boom", ""},
		{"[2026-01-01T10:00:00+01:00] debug started", KindPlain, LevelDebug, "debug started", ""},
		{"2026-01-01T10:00:00Zfoo bar", KindPlain, LevelNone, "2026-01-01T10:00:00Zfoo bar", ""},
		{"2026/01/01 10:00:00 hello", KindPlain, LevelNone, "hello", ""},
		{"  ERROR indented", KindPlain, LevelNone, "  ERROR indented", ""},
		{"the error was found", KindPlain, LevelNone, "the error was found", ""},
		{"request failed with ERROR", KindPlain, LevelError, "request failed with ERROR", ""},
		{"level: warn disk", KindPlain, LevelWarn, "level: warn disk", ""},
		{"[error] bad", KindPlain, LevelError, "[error] bad", ""},
		{"W0101 10:00:00.1 x.go:1] hmm", KindPlain, LevelWarn, "W0101 10:00:00.1 x.go:1] hmm", ""},
	}
	for _, c := range cases {
		p := Parse(c.in)
		if p.Kind != c.kind || p.Level != c.level || p.Message != c.message || fieldString(p.Fields) != c.fields {
			t.Errorf("Parse(%q)\n got kind=%d level=%v message=%q fields=%q\nwant kind=%d level=%v message=%q fields=%q",
				c.in, p.Kind, p.Level, p.Message, fieldString(p.Fields), c.kind, c.level, c.message, c.fields)
		}
	}
}

func TestStripANSI(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{"\x1b[31mred\x1b[0m", "red"},
		{"\x1b[1;38;5;12mx\x1b[m", "x"},
		{"a\x1b]0;title\x07b", "ab"},
		{"a\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\", "alink"},
		{"a\x1b(Bb", "ab"},
		{"a\x1bMb", "ab"},
		{"trailing\x1b", "trailing"},
		{"broken\x1b[31", "broken"},
		{"aborted\x1b[3\nx", "aborted\nx"},
		{"\x1b", ""},
	}
	for _, c := range cases {
		if got := StripANSI(c.in); got != c.want {
			t.Errorf("StripANSI(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLevelString(t *testing.T) {
	if LevelWarn.String() != "WARN" || LevelNone.String() != "" {
		t.Error("unexpected Level.String")
	}
}

// FuzzParse checks that Parse never panics and never returns nothing for a
// non-empty line.
func FuzzParse(f *testing.F) {
	data, _ := os.ReadFile("testdata/samples.txt")
	for _, l := range strings.Split(string(data), "\n") {
		f.Add(l)
	}
	f.Add(`{"a":`)
	f.Add("a=\"b")
	f.Add("\x1b[")
	f.Fuzz(func(t *testing.T, s string) {
		p := Parse(StripANSI(s))
		if strings.TrimSpace(StripANSI(s)) != "" && p.Message == "" && len(p.Fields) == 0 && p.Kind == KindPlain {
			t.Errorf("content lost for %q", s)
		}
	})
}
