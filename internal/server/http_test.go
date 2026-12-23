package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// env is a running server over a broker in memory.
type env struct {
	t      *testing.T
	url    string
	srv    *Server
	broker *broker.Broker
	clock  *testClock
}

type option func(*Config, *broker.Config)

func newEnv(t *testing.T, opts ...option) *env {
	t.Helper()
	clock := &testClock{now: t0}
	bcfg := broker.Config{
		AutoCreateTopics: true,
		IdempotencyTTL:   time.Minute,
		Log:              commitlog.Config{Now: clock.Now},
	}
	cfg := Config{Now: clock.Now}
	for _, opt := range opts {
		opt(&cfg, &bcfg)
	}
	b, err := broker.Open(bcfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Broker = b
	cfg.MaxRecordBytes = bcfg.Log.MaxRecordBytes
	srv := New(cfg)
	hs := httptest.NewServer(srv)
	t.Cleanup(func() {
		srv.BeginShutdown()
		hs.Close()
		b.Close()
	})
	return &env{t: t, url: hs.URL, srv: srv, broker: b, clock: clock}
}

type result struct {
	t      *testing.T
	status int
	header http.Header
	body   string
}

// do sends a request. headers are name, value pairs.
func (e *env) do(method, path, body string, headers ...string) *result {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("%s %s: reading the response: %v", method, path, err)
	}
	return &result{t: e.t, status: resp.StatusCode, header: resp.Header, body: string(data)}
}

func (r *result) wantStatus(code int) *result {
	r.t.Helper()
	if r.status != code {
		r.t.Fatalf("status = %d, want %d; body: %s", r.status, code, r.body)
	}
	return r
}

// wantError checks the status and the message of an error response.
func (r *result) wantError(code int, message string) {
	r.t.Helper()
	r.wantStatus(code)
	var e struct {
		Error string `json:"error"`
	}
	r.decode(&e)
	if e.Error != message {
		r.t.Errorf("error = %q, want %q", e.Error, message)
	}
}

func (r *result) decode(dst any) {
	r.t.Helper()
	if err := json.Unmarshal([]byte(r.body), dst); err != nil {
		r.t.Fatalf("response is not the expected JSON: %v; body: %s", err, r.body)
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func recordBody(value string) string {
	return fmt.Sprintf(`{"record":{"value":%q}}`, b64(value))
}

// produce appends one record per value to a topic through the API.
func (e *env) produce(path string, values ...string) {
	e.t.Helper()
	for _, v := range values {
		e.do("POST", path, recordBody(v)).wantStatus(http.StatusCreated)
	}
}

type wireRecord struct {
	Offset    uint64            `json:"offset"`
	Timestamp time.Time         `json:"timestamp"`
	Key       string            `json:"key"`
	Headers   map[string]string `json:"headers"`
	Value     []byte            `json:"value"`
}

type wireRange struct {
	Records    []wireRecord `json:"records"`
	NextOffset uint64       `json:"next_offset"`
}

func values(recs []wireRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Value)
	}
	return out
}

func (e *env) readRange(path string) wireRange {
	e.t.Helper()
	var got wireRange
	e.do("GET", path, "").wantStatus(http.StatusOK).decode(&got)
	return got
}

// ---- produce and consume ----

func TestProduceReturnsConsecutiveOffsets(t *testing.T) {
	e := newEnv(t)

	first := e.do("POST", "/records", `{"record":{"value":"SGVsbG8gV29ybGQh"}}`).wantStatus(http.StatusCreated)
	second := e.do("POST", "/records", recordBody("again")).wantStatus(http.StatusCreated)

	if first.body != `{"offset":0}` || second.body != `{"offset":1}` {
		t.Errorf("bodies = %s and %s, want {\"offset\":0} and {\"offset\":1}", first.body, second.body)
	}
	if ct := first.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestConsumeReturnsTheRecord(t *testing.T) {
	e := newEnv(t)
	body := fmt.Sprintf(`{"record":{"key":"user-1","headers":{"kind":"created"},"value":%q}}`, b64("Hello World!"))
	e.do("POST", "/records", body).wantStatus(http.StatusCreated)

	var got struct {
		Record wireRecord `json:"record"`
	}
	e.do("GET", "/records/0", "").wantStatus(http.StatusOK).decode(&got)

	want := wireRecord{Offset: 0, Timestamp: t0, Key: "user-1", Headers: map[string]string{"kind": "created"}, Value: []byte("Hello World!")}
	if !reflect.DeepEqual(got.Record, want) {
		t.Errorf("record = %+v, want %+v", got.Record, want)
	}
}

func TestConsumeErrors(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a")

	e.do("GET", "/records/99", "").wantError(http.StatusNotFound, "offset not found")
	e.do("GET", "/records/abc", "").wantError(http.StatusBadRequest, "Invalid 'offset' parameter")
	e.do("GET", "/records/-1", "").wantError(http.StatusBadRequest, "Invalid 'offset' parameter")
}

func TestProduceRejectsBadPayloads(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		name string
		body string
	}{
		{"not JSON", `{"record":`},
		{"record at the top level", `{"value":"aGk="}`},
		{"no record", `{}`},
		{"value that is not Base64", `{"record":{"value":"***"}}`},
		{"two documents", `{"record":{"value":"aGk="}}{"record":{"value":"aGk="}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e.do("POST", "/records", tt.body).wantError(http.StatusBadRequest, "Invalid request payload")
		})
	}
	if got := e.readRange("/records"); len(got.Records) != 0 {
		t.Errorf("%d records were stored from invalid requests", len(got.Records))
	}
}

func TestProduceIgnoresOffsetAndTimestampFromTheClient(t *testing.T) {
	e := newEnv(t)
	body := fmt.Sprintf(`{"record":{"offset":99,"timestamp":"2000-01-01T00:00:00Z","value":%q}}`, b64("a"))

	e.do("POST", "/records", body).wantStatus(http.StatusCreated)

	got := e.readRange("/records")
	if len(got.Records) != 1 || got.Records[0].Offset != 0 || !got.Records[0].Timestamp.Equal(t0) {
		t.Errorf("records = %+v, want one record with offset 0 and the server's time %v", got.Records, t0)
	}
}

func TestProduceBatch(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a")
	body := fmt.Sprintf(`{"records":[{"value":%q},{"value":%q,"key":"k"},{"value":%q}]}`, b64("b"), b64("c"), b64("d"))

	r := e.do("POST", "/records/batch", body).wantStatus(http.StatusCreated)

	if r.body != `{"first_offset":1,"last_offset":3,"count":3}` {
		t.Errorf("body = %s", r.body)
	}
	got := e.readRange("/records")
	if !reflect.DeepEqual(values(got.Records), []string{"a", "b", "c", "d"}) || got.Records[2].Key != "k" {
		t.Errorf("records = %+v", got.Records)
	}
}

func TestProduceBatchRejectsAnEmptyBatch(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/records/batch", `{"records":[]}`).wantError(http.StatusBadRequest, "batch is empty")
	e.do("POST", "/records/batch", `{}`).wantError(http.StatusBadRequest, "batch is empty")
}

// ---- reading ranges ----

func TestReadRange(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c", "d", "e")

	tests := []struct {
		name       string
		query      string
		wantValues []string
		wantNext   uint64
	}{
		{"no parameters reads from the start", "", []string{"a", "b", "c", "d", "e"}, 5},
		{"from and limit", "?from=1&limit=2", []string{"b", "c"}, 3},
		{"from=earliest", "?from=earliest&limit=1", []string{"a"}, 1},
		{"from=latest", "?from=latest", []string{}, 5},
		{"past the end", "?from=50", []string{}, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.readRange("/records" + tt.query)
			if !reflect.DeepEqual(values(got.Records), tt.wantValues) || got.NextOffset != tt.wantNext {
				t.Errorf("values = %v, next = %d; want %v, %d", values(got.Records), got.NextOffset, tt.wantValues, tt.wantNext)
			}
		})
	}
}

func TestReadRangeWithNothingToReturnIsAnEmptyList(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/records", "").wantStatus(http.StatusOK)
	if r.body != `{"records":[],"next_offset":0}` {
		t.Errorf("body = %s, want an empty list, not null", r.body)
	}
}

func TestReadRangeRejectsBadParameters(t *testing.T) {
	e := newEnv(t)
	for _, query := range []string{"?limit=0", "?limit=1001", "?limit=x", "?from=x", "?from=-1", "?since=yesterday", "?wait=soon", "?wait=-1s"} {
		if r := e.do("GET", "/records"+query, ""); r.status != http.StatusBadRequest {
			t.Errorf("GET /records%s: status = %d, want 400; body: %s", query, r.status, r.body)
		}
	}
}

func TestReadRangeSince(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a") // 03:04:05
	e.clock.Advance(time.Minute)
	e.produce("/records", "b") // 03:05:05
	e.clock.Advance(time.Minute)
	e.produce("/records", "c") // 03:06:05

	got := e.readRange("/records?since=2026-01-02T03:05:00Z")

	if want := []string{"b", "c"}; !reflect.DeepEqual(values(got.Records), want) {
		t.Errorf("values = %v, want %v", values(got.Records), want)
	}
}

func TestReadRangeStartsAtTheOffsetOfTheGroup(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c")

	t.Run("a group without offset starts at the beginning", func(t *testing.T) {
		if got := e.readRange("/records?group=billing"); len(got.Records) != 3 {
			t.Errorf("%d records, want 3", len(got.Records))
		}
	})
	t.Run("a group with offset continues from it", func(t *testing.T) {
		e.do("PUT", "/consumers/billing/offset", `{"offset":2}`).wantStatus(http.StatusOK)
		got := e.readRange("/records?group=billing")
		if want := []string{"c"}; !reflect.DeepEqual(values(got.Records), want) {
			t.Errorf("values = %v, want %v", values(got.Records), want)
		}
	})
}

func TestLongPollReturnsWhenARecordArrives(t *testing.T) {
	e := newEnv(t)
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.broker.Topics()[0].Log().Append(commitlog.Record{Value: []byte("late")})
	}()

	start := time.Now()
	got := e.readRange("/records?from=0&wait=10s")

	if want := []string{"late"}; !reflect.DeepEqual(values(got.Records), want) {
		t.Errorf("values = %v, want %v", values(got.Records), want)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the request took %v: it must return as soon as the record arrives", elapsed)
	}
}

func TestLongPollGivesUpAfterTheWait(t *testing.T) {
	e := newEnv(t)

	start := time.Now()
	got := e.readRange("/records?wait=100ms")

	if len(got.Records) != 0 || got.NextOffset != 0 {
		t.Errorf("got %+v, want no records and next_offset 0", got)
	}
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Errorf("the request returned after %v: it must wait for records", elapsed)
	}
}

// ---- streaming ----

// stream is an open connection to a server-sent events endpoint.
type stream struct {
	t     *testing.T
	resp  *http.Response
	lines chan string
}

func (e *env) openStream(path string, headers ...string) *stream {
	e.t.Helper()
	req, err := http.NewRequest("GET", e.url+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	s := &stream{t: e.t, resp: resp, lines: make(chan string, 100)}
	go func() {
		defer close(s.lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
	}()
	e.t.Cleanup(func() { resp.Body.Close() })
	return s
}

// next returns the next line of the stream that starts with prefix.
func (s *stream) next(prefix string) string {
	s.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				s.t.Fatalf("the stream ended while waiting for a line starting with %q", prefix)
			}
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-timeout:
			s.t.Fatalf("no line starting with %q arrived", prefix)
		}
	}
}

// nextRecord returns the next record event of the stream.
func (s *stream) nextRecord() (id string, rec wireRecord) {
	s.t.Helper()
	id = strings.TrimPrefix(s.next("id: "), "id: ")
	data := strings.TrimPrefix(s.next("data: "), "data: ")
	if err := json.Unmarshal([]byte(data), &rec); err != nil {
		s.t.Fatalf("event data is not a record: %v: %s", err, data)
	}
	return id, rec
}

func TestStreamSendsOldAndNewRecords(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b")

	s := e.openStream("/records/stream?from=earliest")

	if ct := s.resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	for i, want := range []string{"a", "b"} {
		id, rec := s.nextRecord()
		if id != fmt.Sprint(i) || string(rec.Value) != want {
			t.Errorf("event %d = {id %s, value %q}, want {id %d, value %q}", i, id, rec.Value, i, want)
		}
	}

	e.produce("/records", "c")

	if id, rec := s.nextRecord(); id != "2" || string(rec.Value) != "c" {
		t.Errorf("live event = {id %s, value %q}, want {id 2, value \"c\"}", id, rec.Value)
	}
}

func TestStreamStartsAtTheEndByDefault(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "old")

	s := e.openStream("/records/stream")
	e.produce("/records", "new")

	if id, rec := s.nextRecord(); id != "1" || string(rec.Value) != "new" {
		t.Errorf("first event = {id %s, value %q}, want {id 1, value \"new\"}", id, rec.Value)
	}
}

func TestStreamResumesAfterLastEventID(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c")

	s := e.openStream("/records/stream", "Last-Event-ID", "0")

	if id, rec := s.nextRecord(); id != "1" || string(rec.Value) != "b" {
		t.Errorf("first event = {id %s, value %q}, want {id 1, value \"b\"}", id, rec.Value)
	}
}

func TestStreamSendsHeartbeats(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *broker.Config) { c.HeartbeatInterval = 20 * time.Millisecond })

	s := e.openStream("/records/stream")

	s.next(": ping")
}

// TestSlowReadsOutliveTheServerTimeouts runs the API behind the http.Server
// that production uses. Its timeouts protect it from clients that send or
// read slowly, but a read that waits for records and a stream are slow by
// design: they must not be cut off.
func TestSlowReadsOutliveTheServerTimeouts(t *testing.T) {
	b, err := broker.Open(broker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	hs := NewHTTPServer("127.0.0.1:0", Config{Broker: b, ReadTimeout: 100 * time.Millisecond, WriteTimeout: 100 * time.Millisecond})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go hs.Serve(ln)
	t.Cleanup(func() {
		hs.Close()
		b.Close()
	})
	e := &env{t: t, url: "http://" + ln.Addr().String(), broker: b}
	appendLater := func(value string) {
		time.Sleep(400 * time.Millisecond) // four times the timeouts
		b.Topics()[0].Log().Append(commitlog.Record{Value: []byte(value)})
	}

	t.Run("long poll", func(t *testing.T) {
		go appendLater("late")
		got := e.readRange("/records?wait=10s")
		if want := []string{"late"}; !reflect.DeepEqual(values(got.Records), want) {
			t.Errorf("values = %v, want %v", values(got.Records), want)
		}
	})
	t.Run("stream", func(t *testing.T) {
		s := e.openStream("/records/stream")
		go appendLater("later")
		if _, rec := s.nextRecord(); string(rec.Value) != "later" {
			t.Errorf("event value = %q, want \"later\"", rec.Value)
		}
	})
}

// A HEAD request has no body to stream. If the handler kept running, the
// connection could not serve the client's next request.
func TestHeadOnTheStreamEndsAtOnce(t *testing.T) {
	e := newEnv(t)

	e.do("HEAD", "/records/stream", "").wantStatus(http.StatusOK)

	// A request is counted when its handler returns. The count is read over
	// a connection of its own, because the first one may still be busy.
	fresh := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	want := `json_commit_http_requests_total{method="HEAD",route="/records/stream",code="200"} 1`
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := fresh.Get(e.url + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the handler of the HEAD request is still running")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStreamEndsWhenTheServerShutsDown(t *testing.T) {
	e := newEnv(t)
	s := e.openStream("/records/stream")

	e.srv.BeginShutdown()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-s.lines:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("the stream was still open after the shutdown started")
		}
	}
}

// ---- topics ----

type wireTopic struct {
	Name          string     `json:"name"`
	LowestOffset  uint64     `json:"lowest_offset"`
	HighestOffset *uint64    `json:"highest_offset"`
	NextOffset    uint64     `json:"next_offset"`
	Records       uint64     `json:"records"`
	Bytes         int64      `json:"bytes"`
	FirstTime     *time.Time `json:"first_timestamp"`
	LastTime      *time.Time `json:"last_timestamp"`
	Persistent    bool       `json:"persistent"`
}

func TestTopicLifecycle(t *testing.T) {
	e := newEnv(t)

	var created wireTopic
	e.do("POST", "/topics", `{"name":"orders"}`).wantStatus(http.StatusCreated).decode(&created)
	if created.Name != "orders" || created.Records != 0 {
		t.Errorf("created = %+v", created)
	}

	var list struct {
		Topics []wireTopic `json:"topics"`
	}
	e.do("GET", "/topics", "").wantStatus(http.StatusOK).decode(&list)
	if len(list.Topics) != 2 || list.Topics[0].Name != "default" || list.Topics[1].Name != "orders" {
		t.Errorf("topics = %+v, want default and orders", list.Topics)
	}

	e.do("POST", "/topics", `{"name":"orders"}`).wantError(http.StatusConflict, "topic already exists")
	if r := e.do("POST", "/topics", `{"name":"Not Valid"}`); r.status != http.StatusBadRequest {
		t.Errorf("invalid name: status = %d, want 400", r.status)
	}

	e.do("DELETE", "/topics/orders", "").wantStatus(http.StatusNoContent)
	e.do("GET", "/topics/orders", "").wantError(http.StatusNotFound, "topic not found")
	e.do("DELETE", "/topics/default", "").wantError(http.StatusConflict, "the default topic cannot be deleted")
}

func TestTopicsAreIndependent(t *testing.T) {
	e := newEnv(t)

	e.produce("/topics/orders/records", "order-1") // created on first write
	e.produce("/records", "default-1", "default-2")

	orders := e.readRange("/topics/orders/records")
	if want := []string{"order-1"}; !reflect.DeepEqual(values(orders.Records), want) {
		t.Errorf("orders = %v, want %v", values(orders.Records), want)
	}
	var got struct {
		Record wireRecord `json:"record"`
	}
	e.do("GET", "/topics/default/records/1", "").wantStatus(http.StatusOK).decode(&got)
	if string(got.Record.Value) != "default-2" {
		t.Errorf("/topics/default/records/1 = %q, want \"default-2\": /records is the default topic", got.Record.Value)
	}
}

func TestWritingToAnUnknownTopicWithoutAutoCreation(t *testing.T) {
	e := newEnv(t, func(_ *Config, b *broker.Config) { b.AutoCreateTopics = false })

	e.do("POST", "/topics/orders/records", recordBody("a")).wantError(http.StatusNotFound, "topic not found")
	e.do("GET", "/topics/orders/records", "").wantError(http.StatusNotFound, "topic not found")
}

func TestLogInfo(t *testing.T) {
	e := newEnv(t)

	var empty wireTopic
	e.do("GET", "/log", "").wantStatus(http.StatusOK).decode(&empty)
	if empty.Name != "default" || empty.Records != 0 || empty.HighestOffset != nil || empty.FirstTime != nil {
		t.Errorf("empty log = %+v, want no records, no highest offset and no timestamps", empty)
	}

	e.produce("/records", "a", "b", "c")
	e.do("DELETE", "/records?before=1", "").wantStatus(http.StatusOK)

	var info wireTopic
	e.do("GET", "/log", "").wantStatus(http.StatusOK).decode(&info)
	if info.LowestOffset != 1 || info.HighestOffset == nil || *info.HighestOffset != 2 || info.NextOffset != 3 || info.Records != 2 {
		t.Errorf("info = %+v, want lowest 1, highest 2, next 3, records 2", info)
	}
	if info.Bytes <= 0 || info.FirstTime == nil || !info.FirstTime.Equal(t0) || info.Persistent {
		t.Errorf("info = %+v, want a size, the time of the first record and persistent=false", info)
	}
}

func TestDeleteRecordsBefore(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c")

	var info wireTopic
	e.do("DELETE", "/records?before=2", "").wantStatus(http.StatusOK).decode(&info)

	if info.LowestOffset != 2 || info.Records != 1 {
		t.Errorf("info = %+v, want lowest 2 and 1 record", info)
	}
	e.do("GET", "/records/1", "").wantError(http.StatusNotFound, "offset not found")
	e.do("GET", "/records/2", "").wantStatus(http.StatusOK)
	e.do("DELETE", "/records", "").wantError(http.StatusBadRequest, "Invalid 'before' parameter")
	e.do("DELETE", "/records?before=x", "").wantError(http.StatusBadRequest, "Invalid 'before' parameter")
}

// ---- consumer groups ----

type wireConsumer struct {
	Group  string `json:"group"`
	Offset uint64 `json:"offset"`
	Lag    uint64 `json:"lag"`
}

func TestConsumerOffsets(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c")
	e.do("GET", "/consumers/billing/offset", "").wantError(http.StatusNotFound, "consumer group not found")

	var committed wireConsumer
	e.do("PUT", "/consumers/billing/offset", `{"offset":2}`).wantStatus(http.StatusOK).decode(&committed)
	want := wireConsumer{Group: "billing", Offset: 2, Lag: 1}
	if committed != want {
		t.Errorf("commit response = %+v, want %+v", committed, want)
	}

	var read wireConsumer
	e.do("GET", "/consumers/billing/offset", "").wantStatus(http.StatusOK).decode(&read)
	if read != want {
		t.Errorf("read = %+v, want %+v", read, want)
	}

	var list struct {
		Consumers []wireConsumer `json:"consumers"`
	}
	e.do("GET", "/consumers", "").wantStatus(http.StatusOK).decode(&list)
	if !reflect.DeepEqual(list.Consumers, []wireConsumer{want}) {
		t.Errorf("list = %+v, want [%+v]", list.Consumers, want)
	}

	e.do("DELETE", "/consumers/billing/offset", "").wantStatus(http.StatusNoContent)
	e.do("GET", "/consumers/billing/offset", "").wantError(http.StatusNotFound, "consumer group not found")
}

func TestConsumerOffsetsRejectBadCommits(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a")

	e.do("PUT", "/consumers/billing/offset", `{"offset":5}`).wantError(http.StatusBadRequest, "offset is past the end of the log")
	e.do("PUT", "/consumers/billing/offset", `{}`).wantError(http.StatusBadRequest, "missing 'offset'")
	e.do("PUT", "/consumers/billing/offset", `nope`).wantError(http.StatusBadRequest, "Invalid request payload")
	e.do("PUT", "/topics/missing/consumers/billing/offset", `{"offset":0}`).wantError(http.StatusNotFound, "topic not found")
}

func TestConsumerOffsetsBelongToATopic(t *testing.T) {
	e := newEnv(t)
	e.produce("/topics/orders/records", "a", "b")
	e.do("PUT", "/topics/orders/consumers/billing/offset", `{"offset":1}`).wantStatus(http.StatusOK)

	e.do("GET", "/consumers/billing/offset", "").wantStatus(http.StatusNotFound)
	var read wireConsumer
	e.do("GET", "/topics/orders/consumers/billing/offset", "").wantStatus(http.StatusOK).decode(&read)
	if read.Offset != 1 {
		t.Errorf("offset = %d, want 1", read.Offset)
	}
}

// ---- idempotency ----

func TestIdempotencyKeyMakesARetrySafe(t *testing.T) {
	e := newEnv(t)
	body := recordBody("pay invoice 7")

	first := e.do("POST", "/records", body, "Idempotency-Key", "invoice-7").wantStatus(http.StatusCreated)
	retry := e.do("POST", "/records", body, "Idempotency-Key", "invoice-7").wantStatus(http.StatusOK)

	if first.body != `{"offset":0}` || retry.body != `{"offset":0}` {
		t.Errorf("bodies = %s and %s, want the same offset twice", first.body, retry.body)
	}
	if retry.header.Get("Idempotent-Replayed") != "true" || first.header.Get("Idempotent-Replayed") != "" {
		t.Errorf("Idempotent-Replayed must be set on the retry only")
	}
	if got := e.readRange("/records"); len(got.Records) != 1 {
		t.Errorf("%d records stored, want 1", len(got.Records))
	}
}

func TestIdempotencyKeyCannotBeReusedForAnotherRequest(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/records", recordBody("a"), "Idempotency-Key", "k").wantStatus(http.StatusCreated)

	e.do("POST", "/records", recordBody("b"), "Idempotency-Key", "k").
		wantError(http.StatusUnprocessableEntity, "idempotency key was already used for a different request")
}

func TestIdempotencyKeyOnBatches(t *testing.T) {
	e := newEnv(t)
	body := fmt.Sprintf(`{"records":[{"value":%q},{"value":%q}]}`, b64("a"), b64("b"))

	e.do("POST", "/records/batch", body, "Idempotency-Key", "k").wantStatus(http.StatusCreated)
	retry := e.do("POST", "/records/batch", body, "Idempotency-Key", "k").wantStatus(http.StatusOK)

	if retry.body != `{"first_offset":0,"last_offset":1,"count":2}` {
		t.Errorf("retry body = %s", retry.body)
	}
	if got := e.readRange("/records"); len(got.Records) != 2 {
		t.Errorf("%d records stored, want 2", len(got.Records))
	}
}

func TestOneMemberHoldsTheGroup(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b")

	var lease struct {
		Epoch  uint64 `json:"epoch"`
		Member string `json:"member"`
		Offset uint64 `json:"offset"`
	}
	e.do("POST", "/consumers/billing/lease", `{"member":"w1","ttl":"1s"}`).wantStatus(http.StatusOK).decode(&lease)
	if lease.Epoch != 1 || lease.Member != "w1" || lease.Offset != 0 {
		t.Fatalf("lease = %+v", lease)
	}
	e.do("GET", "/records", "").wantStatus(http.StatusOK)
	e.do("POST", "/consumers/billing/lease", `{"member":"w2"}`).
		wantError(http.StatusConflict, "consumer group is held by another member")
	e.do("GET", "/records?group=billing", "").
		wantError(http.StatusConflict, "consumer group is held by another member")
	e.do("GET", "/records?group=billing&member=w1&epoch=1", "").wantStatus(http.StatusOK)
	e.do("PUT", "/consumers/billing/offset", `{"offset":1}`).
		wantError(http.StatusConflict, "consumer group is held by another member")
	e.do("PUT", "/consumers/billing/offset", `{"offset":1,"member":"w1","epoch":1}`).wantStatus(http.StatusOK)
	e.do("DELETE", "/consumers/billing/lease?member=w1&epoch=1", "").wantStatus(http.StatusNoContent)

	e.do("POST", "/consumers/billing/lease", `{"member":"w2","ttl":"1s"}`).wantStatus(http.StatusOK).decode(&lease)
	if lease.Epoch != 2 {
		t.Fatalf("epoch after the release = %d, want 2", lease.Epoch)
	}
	e.do("POST", "/consumers/billing/lease", `{"ttl":"1s"}`).wantError(http.StatusBadRequest, "missing 'member'")
	e.do("POST", "/consumers/billing/lease", `{"member":"w2","ttl":"nope"}`).
		wantError(http.StatusBadRequest, "invalid name: ttl must be a duration such as 30s")
}

func TestFilterLatestNackAndCORS(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/records", fmt.Sprintf(`{"record":{"key":"acct","headers":{"kind":"created"},"value":%q}}`, b64("one"))).wantStatus(http.StatusCreated)
	e.do("POST", "/records", fmt.Sprintf(`{"record":{"key":"other","value":%q}}`, b64("two"))).wantStatus(http.StatusCreated)

	var page struct {
		Records []wireRecord `json:"records"`
	}
	e.do("GET", "/records?key=acct", "").wantStatus(http.StatusOK).decode(&page)
	if len(page.Records) != 1 || page.Records[0].Key != "acct" {
		t.Fatalf("filter = %+v", page.Records)
	}
	e.do("GET", "/records?header=kind=created", "").wantStatus(http.StatusOK).decode(&page)
	if len(page.Records) != 1 {
		t.Fatalf("header filter returned %d records", len(page.Records))
	}
	var one struct {
		Record wireRecord `json:"record"`
	}
	e.do("GET", "/records/latest?key=acct", "").wantStatus(http.StatusOK).decode(&one)
	if one.Record.Key != "acct" {
		t.Fatalf("latest = %+v", one.Record)
	}

	var nack struct {
		Offset uint64 `json:"dlq_offset"`
	}
	e.do("POST", "/consumers/billing/nack", `{"reason":"nope"}`).wantStatus(http.StatusOK).decode(&nack)
	if nack.Offset != 0 {
		t.Fatalf("dlq offset = %d", nack.Offset)
	}

	e.srv.cfg.CORSOrigin = "*"
	opt := e.do("OPTIONS", "/records", "")
	opt.wantStatus(http.StatusNoContent)
	if got := opt.header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("CORS origin = %q", got)
	}
}

func TestTrustedProxyUsesForwardedFor(t *testing.T) {
	e := newEnv(t)
	e.srv.proxies = parseProxies([]string{"127.0.0.1"})
	e.srv.limiter = newRateLimiter(1, 1, e.clock.Now)
	e.do("GET", "/records", "", "X-Forwarded-For", "203.0.113.5").wantStatus(http.StatusOK)
	e.do("GET", "/records", "", "X-Forwarded-For", "203.0.113.5").wantStatus(http.StatusTooManyRequests)
	e.do("GET", "/records", "", "X-Forwarded-For", "203.0.113.9").wantStatus(http.StatusOK)
}

func TestAccessTokenAuthorizesTheStream(t *testing.T) {
	e := newEnv(t, func(cfg *Config, _ *broker.Config) { cfg.APIKeys = []string{"secret"} })
	e.do("HEAD", "/records/stream", "").wantStatus(http.StatusUnauthorized)
	e.do("HEAD", "/records/stream?access_token=secret", "").wantStatus(http.StatusOK)
}

func TestBackpressureRejectsAFullServer(t *testing.T) {
	e := newEnv(t)
	e.srv.appends = make(chan struct{}, 1)
	e.srv.appends <- struct{}{}
	e.do("POST", "/records", recordBody("a")).wantError(http.StatusTooManyRequests, "the server is busy writing to disk")
	<-e.srv.appends
	e.do("POST", "/records", recordBody("a")).wantStatus(http.StatusCreated)
}

func TestReplicaCopiesThenPromotes(t *testing.T) {
	primary := newEnv(t)
	primary.produce("/records", "from-primary")
	copy, err := broker.Open(broker.Config{AutoCreateTopics: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { copy.Close() })
	follower := New(Config{Broker: copy})
	t.Cleanup(follower.BeginShutdown)
	follower.replica = newReplica(primary.url, copy, follower.logger)
	follower.replica.once(context.Background())
	rec, err := copy.Topics()[0].Log().Read(0)
	if err != nil || string(rec.Value) != "from-primary" {
		t.Fatalf("copied record = %q, %v", rec.Value, err)
	}
	req, _ := http.NewRequest(http.MethodPost, followerURL(t, follower)+"/records", strings.NewReader(recordBody("no")))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("write to replica = %d, want 409", resp.StatusCode)
	}
	promote, _ := http.NewRequest(http.MethodPost, followerURL(t, follower)+"/cluster/promote", nil)
	resp, err = http.DefaultClient.Do(promote)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("promote = %d", resp.StatusCode)
	}
}

func followerURL(t *testing.T, s *Server) string {
	t.Helper()
	hs := httptest.NewServer(s)
	t.Cleanup(hs.Close)
	return hs.URL
}

func TestConditionalAppend(t *testing.T) {
	e := newEnv(t)
	body := fmt.Sprintf(`{"record":{"key":"acct","value":%q},"expected_offset":0,"expected_key_offset":null}`, b64("v1"))
	e.do("POST", "/records", body).wantStatus(http.StatusCreated)

	stale := fmt.Sprintf(`{"record":{"key":"acct","value":%q},"expected_offset":0}`, b64("v2"))
	e.do("POST", "/records", stale).wantError(http.StatusConflict, "the log changed since it was read")

	next := fmt.Sprintf(`{"record":{"key":"acct","value":%q},"expected_key_offset":0}`, b64("v2"))
	got := e.do("POST", "/records", next).wantStatus(http.StatusCreated)
	if got.body != `{"offset":1}` {
		t.Errorf("body = %s, want offset 1", got.body)
	}

	e.do("POST", "/records", fmt.Sprintf(`{"record":{"value":%q},"expected_key_offset":null}`, b64("x"))).
		wantError(http.StatusBadRequest, "expected_key_offset needs a record key")

	batch := fmt.Sprintf(`{"records":[{"key":"a","value":%q},{"key":"b","value":%q}],"expected_key_offset":0}`, b64("a"), b64("b"))
	e.do("POST", "/records/batch", batch).wantError(http.StatusBadRequest, "expected_key_offset needs every record to have the same key")
}

// ---- export and import ----

func TestExportThenImportCopiesATopic(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/records", fmt.Sprintf(`{"record":{"key":"k1","headers":{"h":"v"},"value":%q}}`, b64("a"))).wantStatus(http.StatusCreated)
	e.clock.Advance(time.Minute)
	e.produce("/records", "b", "c")

	export := e.do("GET", "/export", "").wantStatus(http.StatusOK)

	if ct := export.header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
	}
	lines := strings.Split(strings.TrimSuffix(export.body, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("export has %d lines, want 3:\n%s", len(lines), export.body)
	}

	e.clock.Advance(24 * time.Hour)
	imp := e.do("POST", "/topics/copy/import", export.body).wantStatus(http.StatusOK)

	if imp.body != `{"imported":3,"first_offset":0,"last_offset":2}` {
		t.Errorf("import response = %s", imp.body)
	}
	original, copied := e.readRange("/records"), e.readRange("/topics/copy/records")
	if !reflect.DeepEqual(original, copied) {
		t.Errorf("copy differs from the original:\n got %+v\nwant %+v", copied, original)
	}
}

func TestExportFrom(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "a", "b", "c")

	export := e.do("GET", "/export?from=2", "").wantStatus(http.StatusOK)

	var rec wireRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(export.body)), &rec); err != nil {
		t.Fatalf("want exactly one JSON line, got: %s", export.body)
	}
	if rec.Offset != 2 || string(rec.Value) != "c" {
		t.Errorf("exported %+v, want the record at offset 2", rec)
	}
}

func TestImportStopsAtTheFirstBadLine(t *testing.T) {
	e := newEnv(t)
	body := fmt.Sprintf("{\"value\":%q}\n\n{\"value\":%q}\nnot json\n{\"value\":%q}\n", b64("a"), b64("b"), b64("c"))

	r := e.do("POST", "/import", body).wantStatus(http.StatusBadRequest)

	var got struct {
		Error    string `json:"error"`
		Imported int    `json:"imported"`
	}
	r.decode(&got)
	if !strings.HasPrefix(got.Error, "line 4:") || got.Imported != 2 {
		t.Errorf("response = %+v, want an error about line 4 and 2 records imported", got)
	}
	if stored := e.readRange("/records"); !reflect.DeepEqual(values(stored.Records), []string{"a", "b"}) {
		t.Errorf("stored = %v, want the records before the bad line", values(stored.Records))
	}
}

func TestImportOfNothing(t *testing.T) {
	e := newEnv(t)
	r := e.do("POST", "/import", "").wantStatus(http.StatusOK)
	if r.body != `{"imported":0}` {
		t.Errorf("body = %s", r.body)
	}
}

// ---- limits ----

func TestBodyTooLarge(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *broker.Config) { c.MaxBodyBytes = 64 })

	e.do("POST", "/records", recordBody(strings.Repeat("x", 200))).
		wantError(http.StatusRequestEntityTooLarge, "request body too large")
}

func TestRecordTooLarge(t *testing.T) {
	e := newEnv(t, func(_ *Config, b *broker.Config) { b.Log.MaxRecordBytes = 10 })

	e.do("POST", "/records", recordBody("12345678901")).wantError(http.StatusRequestEntityTooLarge, "record too large")
	e.do("POST", "/records", recordBody("1234567890")).wantStatus(http.StatusCreated)
}

// ---- authentication ----

func withKeys(write, read string) option {
	return func(c *Config, _ *broker.Config) {
		c.APIKeys = []string{write}
		c.ReadAPIKeys = []string{read}
	}
}

func TestAuthenticationIsRequiredWhenKeysAreSet(t *testing.T) {
	e := newEnv(t, withKeys("write-secret", "read-secret"))

	missing := e.do("GET", "/records", "")
	missing.wantError(http.StatusUnauthorized, "missing or invalid API key")
	if got := missing.header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer") {
		t.Errorf("WWW-Authenticate = %q, want a Bearer challenge", got)
	}
	e.do("GET", "/records", "", "Authorization", "Bearer wrong").wantStatus(http.StatusUnauthorized)
	e.do("GET", "/records", "", "Authorization", "write-secret").wantStatus(http.StatusUnauthorized)

	e.do("POST", "/records", recordBody("a"), "Authorization", "Bearer write-secret").wantStatus(http.StatusCreated)
	e.do("GET", "/records", "", "Authorization", "Bearer write-secret").wantStatus(http.StatusOK)
	e.do("GET", "/records", "", "X-API-Key", "write-secret").wantStatus(http.StatusOK)
}

func TestReadOnlyKeysCannotWrite(t *testing.T) {
	e := newEnv(t, withKeys("write-secret", "read-secret"))

	e.do("GET", "/records", "", "Authorization", "Bearer read-secret").wantStatus(http.StatusOK)
	e.do("POST", "/records", recordBody("a"), "Authorization", "Bearer read-secret").
		wantError(http.StatusForbidden, "this API key is read-only")
	e.do("DELETE", "/records?before=0", "", "Authorization", "Bearer read-secret").wantStatus(http.StatusForbidden)
}

func TestHealthChecksNeedNoKey(t *testing.T) {
	e := newEnv(t, withKeys("write-secret", "read-secret"))

	e.do("GET", "/healthz", "").wantStatus(http.StatusOK)
	e.do("GET", "/readyz", "").wantStatus(http.StatusOK)
	e.do("GET", "/metrics", "").wantStatus(http.StatusUnauthorized)
}

// ---- rate limit ----

func TestRateLimit(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *broker.Config) {
		c.RateLimit = 1 // one request per second
		c.RateBurst = 2
	})

	e.do("GET", "/records", "").wantStatus(http.StatusOK)
	e.do("GET", "/records", "").wantStatus(http.StatusOK)
	limited := e.do("GET", "/records", "")
	limited.wantError(http.StatusTooManyRequests, "rate limit exceeded")
	if got := limited.header.Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want \"1\"", got)
	}
	e.do("GET", "/healthz", "").wantStatus(http.StatusOK)

	e.clock.Advance(time.Second)

	e.do("GET", "/records", "").wantStatus(http.StatusOK)
	e.do("GET", "/records", "").wantStatus(http.StatusTooManyRequests)
}

// ---- operations ----

func TestHealthAndReadiness(t *testing.T) {
	e := newEnv(t)

	e.do("GET", "/healthz", "").wantStatus(http.StatusOK)
	e.do("GET", "/readyz", "").wantStatus(http.StatusOK)

	e.srv.BeginShutdown()

	e.do("GET", "/healthz", "").wantStatus(http.StatusOK)
	e.do("GET", "/readyz", "").wantStatus(http.StatusServiceUnavailable)
}

func TestMetrics(t *testing.T) {
	e := newEnv(t)
	e.produce("/records", "abc")
	e.produce("/topics/orders/records", "de", "fg")
	e.readRange("/records")
	e.do("GET", "/records/99", "").wantStatus(http.StatusNotFound)
	e.do("PUT", "/topics/orders/consumers/billing/offset", `{"offset":1}`).wantStatus(http.StatusOK)

	r := e.do("GET", "/metrics", "").wantStatus(http.StatusOK)

	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	for _, want := range []string{
		`json_commit_http_requests_total{method="POST",route="/records",code="201"} 1`,
		`json_commit_http_requests_total{method="POST",route="/topics/{topic}/records",code="201"} 2`,
		`json_commit_http_requests_total{method="GET",route="/records/{offset}",code="404"} 1`,
		`json_commit_http_request_duration_seconds_count{method="POST",route="/records"} 1`,
		`json_commit_appended_records_total{topic="default"} 1`,
		`json_commit_appended_records_total{topic="orders"} 2`,
		`json_commit_appended_bytes_total{topic="orders"} 4`,
		`json_commit_read_records_total{topic="default"} 1`,
		`json_commit_topic_records{topic="orders"} 2`,
		`json_commit_topic_next_offset{topic="default"} 1`,
		`json_commit_consumer_lag{topic="orders",group="billing"} 1`,
	} {
		if !strings.Contains(r.body, want+"\n") {
			t.Errorf("metrics lack the line %s", want)
		}
	}
}

func TestUnknownRoutesAnswerInJSON(t *testing.T) {
	e := newEnv(t)

	e.do("GET", "/nope", "").wantError(http.StatusNotFound, "not found")

	wrongMethod := e.do("PATCH", "/records", "")
	wrongMethod.wantError(http.StatusMethodNotAllowed, "method not allowed")
	if allow := wrongMethod.header.Get("Allow"); !strings.Contains(allow, "POST") || !strings.Contains(allow, "GET") {
		t.Errorf("Allow = %q, want it to list GET and POST", allow)
	}
}

func TestRequestID(t *testing.T) {
	e := newEnv(t)

	given := e.do("GET", "/healthz", "", "X-Request-Id", "abc-123")
	if got := given.header.Get("X-Request-Id"); got != "abc-123" {
		t.Errorf("X-Request-Id = %q, want the one the client sent", got)
	}
	generated := e.do("GET", "/healthz", "")
	if got := generated.header.Get("X-Request-Id"); len(got) < 8 {
		t.Errorf("X-Request-Id = %q, want a generated id", got)
	}
	unsafe := e.do("GET", "/healthz", "", "X-Request-Id", "has spaces and \"quotes\"")
	if got := unsafe.header.Get("X-Request-Id"); strings.ContainsAny(got, " \"") {
		t.Errorf("X-Request-Id = %q: an id with unsafe characters must be replaced", got)
	}
}

func TestPanicsBecomeInternalErrors(t *testing.T) {
	e := newEnv(t)
	e.srv.mux.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) { panic("boom") })

	e.do("GET", "/boom", "").wantError(http.StatusInternalServerError, "internal server error")
	e.do("GET", "/healthz", "").wantStatus(http.StatusOK)
}

func TestServiceInfo(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *broker.Config) { c.Version = "1.2.3" })

	var info struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		OpenAPI string `json:"openapi"`
	}
	e.do("GET", "/", "").wantStatus(http.StatusOK).decode(&info)
	if info.Name != "json_commit" || info.Version != "1.2.3" || info.OpenAPI != "/openapi.json" {
		t.Errorf("info = %+v", info)
	}
}

// ---- OpenAPI ----

func TestOpenAPIDescribesTheAPI(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *broker.Config) { c.Version = "1.2.3" })

	var spec struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Version string `json:"version"`
		} `json:"info"`
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	r := e.do("GET", "/openapi.json", "").wantStatus(http.StatusOK)
	r.decode(&spec)

	if !strings.HasPrefix(spec.OpenAPI, "3.") || spec.Info.Version != "1.2.3" {
		t.Errorf("openapi = %q, info.version = %q", spec.OpenAPI, spec.Info.Version)
	}
	for _, want := range []struct{ path, method string }{
		{"/records", "post"},
		{"/records", "get"},
		{"/records", "delete"},
		{"/records/{offset}", "get"},
		{"/records/batch", "post"},
		{"/records/stream", "get"},
		{"/topics/{topic}/records", "post"},
		{"/topics/{topic}/records/{offset}", "get"},
		{"/topics/{topic}/consumers/{group}/offset", "put"},
		{"/topics", "post"},
		{"/topics/{topic}", "delete"},
		{"/export", "get"},
		{"/topics/{topic}/import", "post"},
		{"/log", "get"},
		{"/healthz", "get"},
		{"/metrics", "get"},
	} {
		if _, ok := spec.Paths[want.path][want.method]; !ok {
			t.Errorf("the specification lacks %s %s", strings.ToUpper(want.method), want.path)
		}
	}

	// Every reference must point at a schema that exists.
	refs := 0
	for _, part := range strings.Split(r.body, `"$ref":"#/components/schemas/`)[1:] {
		name := part[:strings.Index(part, `"`)]
		refs++
		if _, ok := spec.Components.Schemas[name]; !ok {
			t.Errorf("reference to the schema %q, which is not defined", name)
		}
	}
	if refs == 0 {
		t.Error("the specification references no schemas")
	}
}

func TestEveryRouteIsInTheSpecification(t *testing.T) {
	e := newEnv(t)
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	e.do("GET", "/openapi.json", "").wantStatus(http.StatusOK).decode(&spec)

	// Ask the router, not the table the specification is built from: a route
	// that is served must be documented, whatever registered it.
	for _, probe := range []struct{ method, path, specPath string }{
		{"GET", "/topics/t/consumers", "/topics/{topic}/consumers"},
		{"GET", "/consumers", "/consumers"},
		{"DELETE", "/topics/t/consumers/g/offset", "/topics/{topic}/consumers/{group}/offset"},
		{"GET", "/topics/t/export", "/topics/{topic}/export"},
		{"POST", "/import", "/import"},
		{"GET", "/readyz", "/readyz"},
		{"GET", "/topics/t/records/stream", "/topics/{topic}/records/stream"},
		{"POST", "/topics/t/records/batch", "/topics/{topic}/records/batch"},
	} {
		req := httptest.NewRequest(probe.method, probe.path, nil)
		if _, pattern := e.srv.mux.Handler(req); pattern == "" {
			t.Errorf("%s %s is not served", probe.method, probe.path)
			continue
		}
		if _, ok := spec.Paths[probe.specPath][strings.ToLower(probe.method)]; !ok {
			t.Errorf("%s %s is served but not in the specification", probe.method, probe.specPath)
		}
	}
}
