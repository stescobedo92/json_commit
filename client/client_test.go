package client_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stescobedo92/json_commit/client"
	"github.com/stescobedo92/json_commit/internal/broker"
	"github.com/stescobedo92/json_commit/internal/server"
)

// startServer runs the real API over a broker in memory and returns its URL.
func startServer(t *testing.T, apiKeys ...string) string {
	t.Helper()
	b, err := broker.Open(broker.Config{AutoCreateTopics: true, IdempotencyTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{Broker: b, APIKeys: apiKeys})
	hs := httptest.NewServer(srv)
	t.Cleanup(func() {
		srv.BeginShutdown()
		hs.Close()
		b.Close()
	})
	return hs.URL
}

func newClient(t *testing.T, url string, opts ...client.Option) *client.Client {
	t.Helper()
	c, err := client.New(url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func produceValues(t *testing.T, c *client.Client, values ...string) {
	t.Helper()
	for _, v := range values {
		if _, err := c.Produce(context.Background(), client.Record{Value: []byte(v)}); err != nil {
			t.Fatalf("Produce(%q): %v", v, err)
		}
	}
}

func valuesOf(recs []client.Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Value)
	}
	return out
}

func TestProduceAndRead(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()
	produceValues(t, c, "first")

	offset, err := c.Produce(ctx, client.Record{Key: "user-1", Headers: map[string]string{"kind": "created"}, Value: []byte("second")})
	if err != nil || offset != 1 {
		t.Fatalf("Produce = %d, %v; want 1, nil", offset, err)
	}

	rec, err := c.Read(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Offset != 1 || rec.Key != "user-1" || rec.Headers["kind"] != "created" || string(rec.Value) != "second" || rec.Timestamp.IsZero() {
		t.Errorf("Read(1) = %+v", rec)
	}
}

func TestProduceBatch(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "a")

	first, last, err := c.ProduceBatch(context.Background(), []client.Record{{Value: []byte("b")}, {Value: []byte("c")}})

	if err != nil || first != 1 || last != 2 {
		t.Errorf("ProduceBatch = %d, %d, %v; want 1, 2, nil", first, last, err)
	}
}

func TestReadRange(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "a", "b", "c", "d")

	recs, next, err := c.ReadRange(context.Background(), client.ReadOptions{From: "1", Limit: 2})

	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"b", "c"}; !reflect.DeepEqual(got, want) || next != 3 {
		t.Errorf("ReadRange = %v, next %d; want %v, next 3", got, next, want)
	}
}

func TestReadRangeWaitsForRecords(t *testing.T) {
	c := newClient(t, startServer(t))
	go func() {
		time.Sleep(50 * time.Millisecond)
		c.Produce(context.Background(), client.Record{Value: []byte("late")})
	}()

	recs, _, err := c.ReadRange(context.Background(), client.ReadOptions{Wait: 10 * time.Second})

	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"late"}; !reflect.DeepEqual(got, want) {
		t.Errorf("records = %v, want %v", got, want)
	}
}

func TestAPIErrorsCarryStatusAndMessage(t *testing.T) {
	c := newClient(t, startServer(t))

	_, err := c.Read(context.Background(), 99)

	var apiErr *client.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v (%T), want a *client.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusNotFound || apiErr.Message != "offset not found" {
		t.Errorf("error = %+v, want 404 and \"offset not found\"", apiErr)
	}
}

// A proxy that redirects, for example from http to https, makes an HTTP
// client repeat a POST as a GET. The record would not be stored, and the
// answer of the GET would be taken for the answer of the POST.
func TestRedirectedWritesAreErrors(t *testing.T) {
	target := startServer(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer proxy.Close()
	c := newClient(t, proxy.URL)
	ctx := context.Background()

	if _, err := c.Produce(ctx, client.Record{Value: []byte("a")}); err == nil {
		t.Error("Produce through a redirect reported success, but nothing was stored")
	} else if !strings.Contains(err.Error(), target) {
		t.Errorf("the error should name where the server redirects to (%s): %v", target, err)
	}
	if err := c.Commit(ctx, "billing", 0); err == nil {
		t.Error("Commit through a redirect reported success, but nothing was committed")
	}
	if info, err := newClient(t, target).Info(ctx); err != nil || info.Records != 0 {
		t.Errorf("the topic holds %d records (%v), want 0", info.Records, err)
	}

	// Reads are safe to redirect.
	if _, _, err := c.ReadRange(ctx, client.ReadOptions{}); err != nil {
		t.Errorf("ReadRange through a redirect: %v", err)
	}
}

func TestWithTopic(t *testing.T) {
	url := startServer(t)
	orders := newClient(t, url, client.WithTopic("orders"))
	def := newClient(t, url)

	produceValues(t, orders, "order-1")

	if info, err := orders.Info(context.Background()); err != nil || info.Name != "orders" || info.Records != 1 {
		t.Errorf("orders info = %+v, %v; want 1 record in \"orders\"", info, err)
	}
	if info, err := def.Info(context.Background()); err != nil || info.Name != "default" || info.Records != 0 {
		t.Errorf("default info = %+v, %v; want no records in \"default\"", info, err)
	}
}

func TestWithAPIKey(t *testing.T) {
	url := startServer(t, "secret")

	_, err := newClient(t, url).Produce(context.Background(), client.Record{Value: []byte("a")})
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("without key: err = %v, want a 401", err)
	}

	if _, err := newClient(t, url, client.WithAPIKey("secret")).Produce(context.Background(), client.Record{Value: []byte("a")}); err != nil {
		t.Errorf("with key: %v", err)
	}
}

func TestTailHoldsTheGroupUntilItStops(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()
	if _, err := c.Produce(ctx, client.Record{Value: []byte("a")}); err != nil {
		t.Fatal(err)
	}

	tailCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.Tail(tailCtx, client.TailOptions{
			Group: "billing", Member: "w1", From: "earliest", Wait: time.Second,
		}, func(client.Record) error {
			select {
			case <-got:
			default:
				close(got)
			}
			<-tailCtx.Done()
			return nil
		})
	}()
	select {
	case <-got:
	case err := <-errCh:
		t.Fatalf("tail: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("tail did not read the record")
	}

	_, err := c.AcquireLease(ctx, "billing", "w2", time.Second)
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("second member: err = %v, want HTTP 409", err)
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("tail ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tail did not stop")
	}

	lease, err := c.AcquireLease(ctx, "billing", "w2", time.Second)
	if err != nil || lease.Epoch != 2 {
		t.Fatalf("after release: lease = %+v, err = %v; want epoch 2", lease, err)
	}
}

func TestProduceIfRejectsAStaleOffset(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()
	rec := client.Record{Key: "acct", Value: []byte("v1")}
	zero := uint64(0)

	offset, err := c.ProduceIf(ctx, rec, client.Conditions{Offset: &zero, NewKey: true})
	if err != nil || offset != 0 {
		t.Fatalf("ProduceIf = %d, %v; want 0", offset, err)
	}
	if _, err := c.ProduceIf(ctx, client.Record{Key: "acct", Value: []byte("v2")}, client.Conditions{KeyOffset: &zero}); err != nil {
		t.Fatal(err)
	}
	_, err = c.ProduceIf(ctx, client.Record{Key: "acct", Value: []byte("v3")}, client.Conditions{KeyOffset: &zero})
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("stale key: err = %v, want HTTP 409", err)
	}
}

func TestIdempotencyKey(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()
	rec := client.Record{Value: []byte("pay")}

	first, err := c.Produce(ctx, rec, client.IdempotencyKey("invoice-7"))
	if err != nil {
		t.Fatal(err)
	}
	retry, err := c.Produce(ctx, rec, client.IdempotencyKey("invoice-7"))
	if err != nil {
		t.Fatal(err)
	}

	if first != 0 || retry != 0 {
		t.Errorf("offsets = %d and %d, want 0 twice", first, retry)
	}
	if info, _ := c.Info(ctx); info.Records != 1 {
		t.Errorf("records = %d, want 1", info.Records)
	}
}

func TestCommitAndCommitted(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()
	produceValues(t, c, "a", "b")

	if _, ok, err := c.Committed(ctx, "billing"); err != nil || ok {
		t.Errorf("Committed before any commit = ok %v, %v; want false, nil", ok, err)
	}
	if err := c.Commit(ctx, "billing", 2); err != nil {
		t.Fatal(err)
	}
	if offset, ok, err := c.Committed(ctx, "billing"); err != nil || !ok || offset != 2 {
		t.Errorf("Committed = %d, %v, %v; want 2, true, nil", offset, ok, err)
	}
}

func TestTopics(t *testing.T) {
	c := newClient(t, startServer(t))
	ctx := context.Background()

	created, err := c.CreateTopic(ctx, "orders")
	if err != nil || created.Name != "orders" {
		t.Fatalf("CreateTopic = %+v, %v", created, err)
	}
	topics, err := c.Topics(ctx)
	if err != nil || len(topics) != 2 || topics[0].Name != "default" || topics[1].Name != "orders" {
		t.Errorf("Topics = %+v, %v; want default and orders", topics, err)
	}
	if err := c.DeleteTopic(ctx, "orders"); err != nil {
		t.Fatal(err)
	}
	if topics, _ := c.Topics(ctx); len(topics) != 1 {
		t.Errorf("%d topics after the delete, want 1", len(topics))
	}
}

func TestInfoOfAnEmptyTopic(t *testing.T) {
	c := newClient(t, startServer(t))

	info, err := c.Info(context.Background())

	if err != nil || info.HighestOffset != nil || info.NextOffset != 0 {
		t.Errorf("Info = %+v, %v; want no highest offset and next offset 0", info, err)
	}
}

func TestTailDeliversOldAndNewRecords(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "old")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := make(chan string, 10)
	done := make(chan error, 1)
	go func() {
		done <- c.Tail(ctx, client.TailOptions{From: "earliest", Wait: time.Second}, func(r client.Record) error {
			got <- string(r.Value)
			return nil
		})
	}()

	expect := func(want string) {
		t.Helper()
		select {
		case v := <-got:
			if v != want {
				t.Fatalf("got %q, want %q", v, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q did not arrive", want)
		}
	}
	expect("old")
	produceValues(t, c, "new")
	expect("new")

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Tail returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Tail did not stop when the context was canceled")
	}
}

func TestTailStartsAtTheEndByDefault(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "old")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := make(chan string, 100)
	go c.Tail(ctx, client.TailOptions{Wait: time.Second}, func(r client.Record) error {
		got <- string(r.Value)
		return nil
	})

	// Keep producing until the tail, which starts at some point after this
	// goroutine does, delivers something. It must never be the old record.
	deadline := time.After(5 * time.Second)
	for {
		produceValues(t, c, "new")
		select {
		case v := <-got:
			if v != "new" {
				t.Errorf("first record = %q, want \"new\"", v)
			}
			return
		case <-deadline:
			t.Fatal("no record arrived")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestTailStopsWhenTheCallbackFails(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "a", "b")
	boom := errors.New("boom")
	calls := 0

	err := c.Tail(context.Background(), client.TailOptions{From: "earliest"}, func(client.Record) error {
		calls++
		return boom
	})

	if !errors.Is(err, boom) || calls != 1 {
		t.Errorf("Tail = %v after %d calls, want the callback's error after 1 call", err, calls)
	}
}

func TestTailWithAGroupCommitsWhatItProcessed(t *testing.T) {
	c := newClient(t, startServer(t))
	produceValues(t, c, "a", "b", "c")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	seen := 0
	err := c.Tail(ctx, client.TailOptions{Group: "billing", Wait: 50 * time.Millisecond}, func(client.Record) error {
		if seen++; seen == 3 {
			cancel() // stop after the batch that holds the three records
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Tail = %v, want context.Canceled", err)
	}

	offset, ok, err := c.Committed(context.Background(), "billing")
	if err != nil || !ok || offset != 3 {
		t.Errorf("committed offset = %d, %v, %v; want 3, true, nil", offset, ok, err)
	}

	// A second run of the same group has nothing left to read.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	again := 0
	c.Tail(ctx2, client.TailOptions{Group: "billing", Wait: 50 * time.Millisecond}, func(client.Record) error {
		again++
		return nil
	})
	if again != 0 {
		t.Errorf("the second run received %d records, want 0", again)
	}
}

func TestExportAndImport(t *testing.T) {
	url := startServer(t)
	source := newClient(t, url)
	target := newClient(t, url, client.WithTopic("copy"))
	ctx := context.Background()
	produceValues(t, source, "a", "b", "c")

	var dump bytes.Buffer
	if err := source.Export(ctx, &dump); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(dump.String(), "\n"); lines != 3 {
		t.Fatalf("export has %d lines, want 3", lines)
	}
	imported, err := target.Import(ctx, &dump)

	if err != nil || imported != 3 {
		t.Fatalf("Import = %d, %v; want 3, nil", imported, err)
	}
	recs, _, err := target.ReadRange(ctx, client.ReadOptions{})
	if err != nil || !reflect.DeepEqual(valuesOf(recs), []string{"a", "b", "c"}) {
		t.Errorf("copy = %v, %v", valuesOf(recs), err)
	}
}

func TestImportReportsABadLine(t *testing.T) {
	c := newClient(t, startServer(t))

	imported, err := c.Import(context.Background(), strings.NewReader("{\"value\":\"YQ==\"}\nnot json\n"))

	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || !strings.HasPrefix(apiErr.Message, "line 2:") {
		t.Errorf("err = %v, want a 400 about line 2", err)
	}
	if imported != 1 {
		t.Errorf("imported = %d, want 1 (the line before the bad one)", imported)
	}
}

func TestHealth(t *testing.T) {
	url := startServer(t)
	if err := newClient(t, url).Health(context.Background()); err != nil {
		t.Errorf("Health of a running server: %v", err)
	}

	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	if err := newClient(t, stopped.URL).Health(context.Background()); err == nil {
		t.Error("Health of a stopped server returned no error")
	}
}

func TestNewRejectsBadURLs(t *testing.T) {
	for _, url := range []string{"", "localhost:8080", "ftp://example.com", "http://"} {
		if _, err := client.New(url); err == nil {
			t.Errorf("New(%q) returned no error", url)
		}
	}
	if _, err := client.New("http://localhost:8080/"); err != nil {
		t.Errorf("New with a trailing slash: %v", err)
	}
}
