package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a buffer that the command writes while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type result struct {
	code   int
	stdout string
	stderr string
}

// run executes one command to its end.
func run(env map[string]string, stdin string, args ...string) result {
	return runFor(time.Minute, env, stdin, args...)
}

// runFor is run for a command that might not end by itself: after limit it
// is interrupted, as with Ctrl-C. A test that expects an error then sees a
// success instead of hanging.
func runFor(limit time.Duration, env map[string]string, stdin string, args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var stdout, stderr syncBuffer
	app := &App{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(name string) string { return env[name] },
	}
	code := app.Run(ctx, args)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// ok runs a command that must succeed and returns what it printed.
func ok(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	r := run(nil, stdin, args...)
	if r.code != 0 {
		t.Fatalf("json_commit %s: exit code %d\nstderr: %s", strings.Join(args, " "), r.code, r.stderr)
	}
	return r.stdout
}

// startServer runs "serve" on a free port. It returns the URL of the server
// and a function that stops it and waits until it has stopped.
func startServer(t *testing.T, args ...string) (url string, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	listening := make(chan net.Addr, 1)
	var stderr syncBuffer
	app := &App{
		Stdin:    strings.NewReader(""),
		Stdout:   io.Discard,
		Stderr:   &stderr,
		Getenv:   func(string) string { return "" },
		onListen: func(addr net.Addr) { listening <- addr },
	}
	done := make(chan int, 1)
	go func() {
		done <- app.Run(ctx, append([]string{"serve", "--addr", "127.0.0.1:0", "--log-level", "debug"}, args...))
	}()

	select {
	case addr := <-listening:
		url = "http://" + addr.String()
	case code := <-done:
		cancel()
		t.Fatalf("serve ended with exit code %d before listening\nstderr: %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("serve did not start")
	}

	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case code := <-done:
				if code != 0 {
					t.Errorf("serve ended with exit code %d\nstderr: %s", code, stderr.String())
				}
			case <-time.After(20 * time.Second):
				t.Error("serve did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return url, stop
}

func TestProduceAndRead(t *testing.T) {
	url, _ := startServer(t)

	if got := ok(t, "", "produce", "--server", url, "hello", "big world"); got != "0\n1\n" {
		t.Errorf("produce printed %q, want the two offsets", got)
	}

	if got := ok(t, "", "read", "--server", url); got != "hello\nbig world\n" {
		t.Errorf("read printed %q", got)
	}
	if got := ok(t, "", "read", "--server", url, "1"); got != "big world\n" {
		t.Errorf("read 1 printed %q", got)
	}
	if got := ok(t, "", "read", "--server", url, "--from", "1"); got != "big world\n" {
		t.Errorf("read --from 1 printed %q", got)
	}
	got := ok(t, "", "read", "--server", url, "--json", "--limit", "1")
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, `"offset":0`) || !strings.Contains(got, `"value":"aGVsbG8="`) {
		t.Errorf("read --json --limit 1 printed %q, want the first record as one line of JSON", got)
	}
}

func TestProduceFromStandardInput(t *testing.T) {
	url, _ := startServer(t)

	if got := ok(t, "a\nb\n\nc\n", "produce", "--server", url); got != "0\n1\n2\n" {
		t.Errorf("produce printed %q, want three offsets: empty lines are skipped", got)
	}
	if got := ok(t, "", "read", "--server", url); got != "a\nb\nc\n" {
		t.Errorf("read printed %q", got)
	}
}

func TestProduceFromStandardInputSplitsLargeInput(t *testing.T) {
	url, _ := startServer(t)
	// 18 MB of records: far more than the server accepts in one request.
	line := strings.Repeat("x", 100<<10) + "\n"
	input := strings.Repeat(line, 180)

	out := ok(t, input, "produce", "--server", url)

	if got := strings.Count(out, "\n"); got != 180 {
		t.Errorf("%d offsets printed, want 180", got)
	}
}

func TestProduceWithKeyAndHeaders(t *testing.T) {
	url, _ := startServer(t)

	ok(t, "", "produce", "--server", url, "--key", "user-1", "--header", "kind=created", "--header", "source=web", "hello")

	got := ok(t, "", "read", "--server", url, "--json")
	for _, want := range []string{`"key":"user-1"`, `"kind":"created"`, `"source":"web"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the record lacks %s: %s", want, got)
		}
	}
	if r := run(nil, "", "produce", "--server", url, "--header", "no-equals-sign", "x"); r.code != 2 {
		t.Errorf("a header without '=': exit code %d, want 2", r.code)
	}
}

func TestProduceWithIdempotencyKey(t *testing.T) {
	url, _ := startServer(t)

	first := ok(t, "", "produce", "--server", url, "--idempotency-key", "job-1", "hello")
	again := ok(t, "", "produce", "--server", url, "--idempotency-key", "job-1", "hello")

	if first != "0\n" || again != "0\n" {
		t.Errorf("offsets = %q and %q, want 0 both times", first, again)
	}
	if got := ok(t, "", "read", "--server", url); got != "hello\n" {
		t.Errorf("read printed %q, want the record once", got)
	}
}

func TestTailMemberNeedsAGroup(t *testing.T) {
	if r := run(nil, "", "tail", "--member", "w1"); r.code != 2 {
		t.Fatalf("exit code %d, want 2; stderr: %s", r.code, r.stderr)
	}
}

func TestProduceExpectedOffset(t *testing.T) {
	url, _ := startServer(t)

	ok(t, "", "produce", "--server", url, "--key", "acct", "--expected-offset", "0", "--expect-new-key", "v1")
	out := ok(t, "", "produce", "--server", url, "--key", "acct", "--expected-key-offset", "0", "v2")
	if out != "1\n" {
		t.Fatalf("offset = %q, want 1", out)
	}
	if r := run(nil, "", "produce", "--server", url, "--key", "acct", "--expected-key-offset", "0", "v3"); r.code != 1 {
		t.Fatalf("stale key: exit code %d, want 1; stderr: %s", r.code, r.stderr)
	}
	if r := run(nil, "", "produce", "--server", url, "--expected-key-offset", "0", "--expect-new-key", "v"); r.code != 2 {
		t.Fatalf("both key conditions: exit code %d, want 2", r.code)
	}
}

func TestTailFollowsTheTopic(t *testing.T) {
	url, _ := startServer(t)
	ok(t, "", "produce", "--server", url, "old")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	app := &App{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr, Getenv: func(string) string { return "" }}
	done := make(chan int, 1)
	go func() { done <- app.Run(ctx, []string{"tail", "--server", url, "--from", "earliest"}) }()

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for stdout.String() != want {
			if time.Now().After(deadline) {
				t.Fatalf("tail printed %q, want %q\nstderr: %s", stdout.String(), want, stderr.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor("old\n")
	ok(t, "", "produce", "--server", url, "new")
	waitFor("old\nnew\n")

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("tail ended with exit code %d after being interrupted, want 0\nstderr: %s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tail did not stop")
	}
}

func TestInfoAndTopics(t *testing.T) {
	url, _ := startServer(t)
	ok(t, "", "produce", "--server", url, "hello")

	info := ok(t, "", "info", "--server", url)
	for _, want := range []string{`"name": "default"`, `"records": 1`} {
		if !strings.Contains(info, want) {
			t.Errorf("info lacks %s:\n%s", want, info)
		}
	}

	if got := ok(t, "", "topics", "--server", url); got != "default\n" {
		t.Errorf("topics printed %q", got)
	}
	ok(t, "", "topics", "--server", url, "create", "orders")
	if got := ok(t, "", "topics", "--server", url); got != "default\norders\n" {
		t.Errorf("topics after create printed %q", got)
	}
	ok(t, "", "topics", "--server", url, "delete", "orders")
	if got := ok(t, "", "topics", "--server", url); got != "default\n" {
		t.Errorf("topics after delete printed %q", got)
	}
}

func TestExportAndImport(t *testing.T) {
	url, _ := startServer(t)
	ok(t, "", "produce", "--server", url, "a", "b")

	dump := ok(t, "", "export", "--server", url)
	if strings.Count(dump, "\n") != 2 {
		t.Fatalf("export printed %q, want two lines", dump)
	}
	if got := ok(t, dump, "import", "--server", url, "--topic", "copy"); got != "imported 2 records\n" {
		t.Errorf("import printed %q", got)
	}

	if got := ok(t, "", "read", "--server", url, "--topic", "copy"); got != "a\nb\n" {
		t.Errorf("the copy holds %q", got)
	}
}

func TestHealth(t *testing.T) {
	url, stop := startServer(t)
	if got := ok(t, "", "health", "--server", url); got != "ok\n" {
		t.Errorf("health printed %q", got)
	}

	stop()

	if r := run(nil, "", "health", "--server", url); r.code != 1 {
		t.Errorf("health of a stopped server: exit code %d, want 1", r.code)
	}
}

func TestRecordsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	url, stop := startServer(t, "--data-dir", dir)
	ok(t, "", "produce", "--server", url, "kept")
	stop()

	url, _ = startServer(t, "--data-dir", dir)

	if got := ok(t, "", "read", "--server", url); got != "kept\n" {
		t.Errorf("read after the restart printed %q", got)
	}
	if info := ok(t, "", "info", "--server", url); !strings.Contains(info, `"persistent": true`) {
		t.Errorf("info does not say the topic is persistent:\n%s", info)
	}
}

func TestClientSettingsFromTheEnvironment(t *testing.T) {
	url, _ := startServer(t, "--api-keys", "secret")

	noKey := run(nil, "", "produce", "--server", url, "hello")
	if noKey.code != 1 || !strings.Contains(noKey.stderr, "missing or invalid API key") {
		t.Errorf("without key: exit code %d, stderr %q; want 1 and the server's message", noKey.code, noKey.stderr)
	}

	env := map[string]string{"JSON_COMMIT_SERVER": url, "JSON_COMMIT_API_KEY": "secret", "JSON_COMMIT_TOPIC": "orders"}
	if r := run(env, "", "produce", "hello"); r.code != 0 {
		t.Fatalf("with the settings in the environment: exit code %d, stderr %q", r.code, r.stderr)
	}
	if r := run(env, "", "info"); !strings.Contains(r.stdout, `"name": "orders"`) {
		t.Errorf("JSON_COMMIT_TOPIC was not used: %s", r.stdout)
	}
	env["JSON_COMMIT_TOPIC"] = "ignored"
	if r := run(env, "", "info", "--topic", "orders"); !strings.Contains(r.stdout, `"name": "orders"`) {
		t.Errorf("a flag must win over the environment: %s%s", r.stdout, r.stderr)
	}
}

func TestServerFlagsAreApplied(t *testing.T) {
	t.Run("retention", func(t *testing.T) {
		url, _ := startServer(t, "--retention-records", "2")
		ok(t, "", "produce", "--server", url, "a", "b", "c")
		if got := ok(t, "", "read", "--server", url); got != "b\nc\n" {
			t.Errorf("read printed %q, want the two newest records", got)
		}
	})
	t.Run("record size", func(t *testing.T) {
		url, _ := startServer(t, "--max-record-bytes", "4")
		r := run(nil, "", "produce", "--server", url, "12345")
		if r.code != 1 || !strings.Contains(r.stderr, "record too large") {
			t.Errorf("exit code %d, stderr %q; want 1 and \"record too large\"", r.code, r.stderr)
		}
	})
	t.Run("rate limit", func(t *testing.T) {
		url, _ := startServer(t, "--rate-limit", "0.001", "--rate-burst", "1")
		ok(t, "", "read", "--server", url)
		r := run(nil, "", "read", "--server", url)
		if r.code != 1 || !strings.Contains(r.stderr, "rate limit exceeded") {
			t.Errorf("exit code %d, stderr %q; want 1 and \"rate limit exceeded\"", r.code, r.stderr)
		}
	})
	t.Run("topics on demand", func(t *testing.T) {
		url, _ := startServer(t, "--auto-create-topics=false")
		r := run(nil, "", "produce", "--server", url, "--topic", "orders", "x")
		if r.code != 1 || !strings.Contains(r.stderr, "topic not found") {
			t.Errorf("exit code %d, stderr %q; want 1 and \"topic not found\"", r.code, r.stderr)
		}
	})
}

func TestUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string // must appear in what is printed to standard error
	}{
		{"unknown command", []string{"frobnicate"}, "unknown command"},
		{"unknown flag", []string{"serve", "--no-such-flag"}, "no-such-flag"},
		{"bad fsync", []string{"serve", "--fsync", "sometimes"}, "fsync"},
		{"bad size", []string{"serve", "--segment-bytes", "big"}, "segment-bytes"},
		{"record limit too large", []string{"serve", "--max-record-bytes", "1GiB"}, "max-record-bytes"},
		{"bad log level", []string{"serve", "--log-level", "loud"}, "log-level"},
		{"bad offset", []string{"read", "abc"}, "offset"},
		{"bad server URL", []string{"read", "--server", "localhost:8080"}, "http://"},
		{"topics with a bad action", []string{"topics", "rename", "a"}, "create"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A server that accepts a bad flag would start and keep running.
			r := runFor(3*time.Second, map[string]string{"JSON_COMMIT_ADDR": "127.0.0.1:0"}, "", tt.args...)
			if r.code != 2 || !strings.Contains(r.stderr, tt.want) {
				t.Errorf("exit code %d, stderr %q; want 2 and a mention of %q", r.code, r.stderr, tt.want)
			}
		})
	}
}

func TestHelpAndVersion(t *testing.T) {
	if r := run(nil, "", "help"); r.code != 0 || !strings.Contains(r.stdout, "produce") {
		t.Errorf("help: exit code %d, stdout %q", r.code, r.stdout)
	}
	if r := run(nil, "", "serve", "-h"); r.code != 0 || !strings.Contains(r.stderr, "data-dir") {
		t.Errorf("serve -h: exit code %d, stderr %q; want 0 and the flags", r.code, r.stderr)
	}
	old := Version
	Version = "1.2.3"
	defer func() { Version = old }()
	if r := run(nil, "", "version"); r.stdout != "json_commit 1.2.3\n" {
		t.Errorf("version printed %q", r.stdout)
	}
}

func TestParseByteSize(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"1024", 1024},
		{"2KiB", 2048},
		{"64MiB", 64 << 20},
		{"1GiB", 1 << 30},
		{"1KB", 1000},
		{"1GB", 1000000000},
		{"1.5MiB", 1572864},
		{"10 mib", 10 << 20},
		{"512b", 512},
	}
	for _, tt := range valid {
		got, err := parseByteSize(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
		}
	}
	for _, in := range []string{"", "abc", "-1", "5XB", "MiB", "1e30GiB"} {
		if got, err := parseByteSize(in); err == nil {
			t.Errorf("parseByteSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestParseServeFlags(t *testing.T) {
	parse := func(env map[string]string, args ...string) (*serveConfig, error) {
		app := &App{Stderr: io.Discard, Getenv: func(name string) string { return env[name] }}
		return app.parseServeFlags(args)
	}

	t.Run("the environment sets what no flag sets", func(t *testing.T) {
		cfg, err := parse(map[string]string{"JSON_COMMIT_RETENTION_RECORDS": "5", "JSON_COMMIT_DATA_DIR": "/data"}, "--data-dir", "/flag")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.retentionRecords != 5 || cfg.dataDir != "/flag" {
			t.Errorf("retention = %d, data dir = %q; want 5 from the environment and /flag from the flag", cfg.retentionRecords, cfg.dataDir)
		}
	})
	t.Run("a bad value in the environment names the variable", func(t *testing.T) {
		_, err := parse(map[string]string{"JSON_COMMIT_RETENTION_AGE": "forever"})
		if err == nil || !strings.Contains(err.Error(), "JSON_COMMIT_RETENTION_AGE") {
			t.Errorf("err = %v, want it to name JSON_COMMIT_RETENTION_AGE", err)
		}
	})
	t.Run("fsync", func(t *testing.T) {
		tests := []struct {
			value        string
			wantAlways   bool
			wantInterval time.Duration
		}{
			{"always", true, 0},
			{"never", false, 0},
			{"250ms", false, 250 * time.Millisecond},
		}
		for _, tt := range tests {
			cfg, err := parse(nil, "--fsync", tt.value)
			if err != nil || cfg.fsync.always != tt.wantAlways || cfg.fsync.interval != tt.wantInterval {
				t.Errorf("--fsync %s = %+v, %v; want always=%v interval=%v", tt.value, cfg.fsync, err, tt.wantAlways, tt.wantInterval)
			}
		}
		for _, bad := range []string{"sometimes", "0s", "-1s"} {
			if _, err := parse(nil, "--fsync", bad); err == nil {
				t.Errorf("--fsync %s was accepted", bad)
			}
		}
	})
	t.Run("lists of keys", func(t *testing.T) {
		cfg, err := parse(nil, "--api-keys", "one, two,,three ", "--read-api-keys", "")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.apiKeys(), "|"); got != "one|two|three" {
			t.Errorf("api keys = %q, want one|two|three", got)
		}
		if len(cfg.readAPIKeys()) != 0 {
			t.Errorf("read keys = %v, want none", cfg.readAPIKeys())
		}
	})
	t.Run("negative limits are rejected", func(t *testing.T) {
		for _, args := range [][]string{{"--retention-age", "-1h"}, {"--rate-limit", "-1"}, {"--shutdown-timeout", "-1s"}} {
			if _, err := parse(nil, args...); err == nil {
				t.Errorf("%v was accepted", args)
			}
		}
	})
}
