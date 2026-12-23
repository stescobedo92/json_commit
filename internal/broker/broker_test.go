package broker

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func mustOpen(t *testing.T, cfg Config) *Broker {
	t.Helper()
	b, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func topicNames(b *Broker) []string {
	var names []string
	for _, t := range b.Topics() {
		names = append(names, t.Name())
	}
	return names
}

func rec(value string) []commitlog.Record {
	return []commitlog.Record{{Value: []byte(value)}}
}

func produce(t *testing.T, topic *Topic, values ...string) {
	t.Helper()
	for _, v := range values {
		if _, _, err := topic.Produce(rec(v), "", [32]byte{}); err != nil {
			t.Fatalf("Produce(%q): %v", v, err)
		}
	}
}

func mustTopic(t *testing.T, b *Broker, name string) *Topic {
	t.Helper()
	topic, err := b.Topic(name)
	if err != nil {
		t.Fatalf("Topic(%q): %v", name, err)
	}
	return topic
}

func TestDefaultTopicAlwaysExists(t *testing.T) {
	b := mustOpen(t, Config{})

	if got, want := topicNames(b), []string{"default"}; !reflect.DeepEqual(got, want) {
		t.Errorf("topics = %v, want %v", got, want)
	}
	if mustTopic(t, b, "") != mustTopic(t, b, "default") {
		t.Error("an empty topic name must mean the default topic")
	}
}

func TestCreateTopic(t *testing.T) {
	b := mustOpen(t, Config{})

	if _, err := b.CreateTopic("orders"); err != nil {
		t.Fatal(err)
	}

	if got, want := topicNames(b), []string{"default", "orders"}; !reflect.DeepEqual(got, want) {
		t.Errorf("topics = %v, want %v", got, want)
	}
	if _, err := b.CreateTopic("orders"); !errors.Is(err, ErrTopicExists) {
		t.Errorf("creating a topic twice: err = %v, want ErrTopicExists", err)
	}
}

func TestTopicNames(t *testing.T) {
	valid := []string{"a", "orders", "orders.v2", "user_events-2026", "con", strings.Repeat("x", 100)}
	invalid := []string{"", "Orders", "a/b", "..", ".hidden", "trailing.", "with space", "ñandú", strings.Repeat("x", 101)}

	b := mustOpen(t, Config{MaxTopics: 100})
	for _, name := range valid {
		if _, err := b.CreateTopic(name); err != nil {
			t.Errorf("CreateTopic(%q): %v, want it accepted", name, err)
		}
	}
	for _, name := range invalid {
		if _, err := b.CreateTopic(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("CreateTopic(%q): err = %v, want ErrInvalidName", name, err)
		}
	}
}

func TestUnknownTopic(t *testing.T) {
	b := mustOpen(t, Config{})
	if _, err := b.Topic("missing"); !errors.Is(err, ErrTopicNotFound) {
		t.Errorf("Topic(\"missing\"): err = %v, want ErrTopicNotFound", err)
	}
}

func TestTopicForWrite(t *testing.T) {
	t.Run("creates the topic when auto-creation is on", func(t *testing.T) {
		b := mustOpen(t, Config{AutoCreateTopics: true})
		topic, err := b.TopicForWrite("orders")
		if err != nil {
			t.Fatal(err)
		}
		if topic != mustTopic(t, b, "orders") {
			t.Error("TopicForWrite must return the topic it created")
		}
	})
	t.Run("fails when auto-creation is off", func(t *testing.T) {
		b := mustOpen(t, Config{AutoCreateTopics: false})
		if _, err := b.TopicForWrite("orders"); !errors.Is(err, ErrTopicNotFound) {
			t.Errorf("err = %v, want ErrTopicNotFound", err)
		}
		if _, err := b.TopicForWrite(""); err != nil {
			t.Errorf("the default topic must always be writable: %v", err)
		}
	})
}

func TestMaxTopics(t *testing.T) {
	b := mustOpen(t, Config{MaxTopics: 2}) // the default topic counts
	if _, err := b.CreateTopic("one"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateTopic("two"); !errors.Is(err, ErrTooManyTopics) {
		t.Errorf("third topic with a limit of 2: err = %v, want ErrTooManyTopics", err)
	}
}

func TestDeleteTopic(t *testing.T) {
	dir := t.TempDir()
	b := mustOpen(t, Config{DataDir: dir})
	topic, err := b.CreateTopic("orders")
	if err != nil {
		t.Fatal(err)
	}
	produce(t, topic, "a")
	topicDir := filepath.Join(dir, "topics", "topic-orders")
	if _, err := os.Stat(topicDir); err != nil {
		t.Fatalf("the topic directory should exist: %v", err)
	}

	if err := b.DeleteTopic("orders"); err != nil {
		t.Fatal(err)
	}

	if _, err := b.Topic("orders"); !errors.Is(err, ErrTopicNotFound) {
		t.Errorf("Topic after delete: err = %v, want ErrTopicNotFound", err)
	}
	if _, err := os.Stat(topicDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the topic directory should be gone: %v", err)
	}
	if _, _, err := topic.Produce(rec("b"), "", [32]byte{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Produce on a deleted topic: err = %v, want ErrClosed", err)
	}
	if err := b.DeleteTopic("orders"); !errors.Is(err, ErrTopicNotFound) {
		t.Errorf("deleting twice: err = %v, want ErrTopicNotFound", err)
	}
	if err := b.DeleteTopic("default"); !errors.Is(err, ErrDefaultTopic) {
		t.Errorf("deleting the default topic: err = %v, want ErrDefaultTopic", err)
	}
}

func TestTopicsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	b := mustOpen(t, Config{DataDir: dir})
	orders, err := b.CreateTopic("orders")
	if err != nil {
		t.Fatal(err)
	}
	produce(t, orders, "a", "b")
	if err := orders.Commit("billing", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = mustOpen(t, Config{DataDir: dir})

	if got, want := topicNames(b), []string{"default", "orders"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("topics after restart = %v, want %v", got, want)
	}
	orders = mustTopic(t, b, "orders")
	r, err := orders.Log().Read(1)
	if err != nil || string(r.Value) != "b" {
		t.Errorf("Read(1) after restart = %q, %v; want \"b\", nil", r.Value, err)
	}
	if off, ok := orders.Committed("billing"); !ok || off != 1 {
		t.Errorf("committed offset after restart = %d, %v; want 1, true", off, ok)
	}
}

// Two servers writing to the same files would overwrite each other's
// records.
func TestDataDirIsUsedByOneBrokerAtATime(t *testing.T) {
	dir := t.TempDir()
	first := mustOpen(t, Config{DataDir: dir})

	second, err := Open(Config{DataDir: dir})
	if err == nil {
		second.Close()
	}
	if !errors.Is(err, ErrDataDirInUse) {
		t.Fatalf("opening a data directory that is in use: err = %v, want ErrDataDirInUse", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = Open(Config{DataDir: dir})
	if err != nil {
		t.Fatalf("opening the data directory after the first broker closed: %v", err)
	}
	second.Close()
}

// The log can lose its newest records when the machine loses power and the
// appends were not synced. A group must not skip the records that take
// their offsets afterwards.
func TestCommittedOffsetPastTheEndIsPulledBack(t *testing.T) {
	dir := t.TempDir()
	b := mustOpen(t, Config{DataDir: dir})
	produce(t, mustTopic(t, b, ""), "a", "b")
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(dir, "topics", "topic-default", "consumers.json")
	if err := os.WriteFile(saved, []byte(`{"groups":{"billing":50}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	b = mustOpen(t, Config{DataDir: dir})

	if off, ok := mustTopic(t, b, "").Committed("billing"); !ok || off != 2 {
		t.Errorf("committed offset = %d, %v; want 2, true: the end of the log", off, ok)
	}
}

func TestLeftoversOfADeletedTopicAreRemovedOnOpen(t *testing.T) {
	dir := t.TempDir()
	leftover := filepath.Join(dir, "topics", "deleted-orders-123")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}

	b := mustOpen(t, Config{DataDir: dir})

	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover directory should be gone: %v", err)
	}
	if got, want := topicNames(b), []string{"default"}; !reflect.DeepEqual(got, want) {
		t.Errorf("topics = %v, want %v", got, want)
	}
}

func TestIdempotentProduce(t *testing.T) {
	b := mustOpen(t, Config{IdempotencyTTL: time.Minute})
	topic := mustTopic(t, b, "")
	sumA, sumB := [32]byte{1}, [32]byte{2}

	first, replayed, err := topic.Produce(rec("a"), "key-1", sumA)
	if err != nil || first != 0 || replayed {
		t.Fatalf("first request = %d, %v, %v; want 0, false, nil", first, replayed, err)
	}

	first, replayed, err = topic.Produce(rec("a"), "key-1", sumA)
	if err != nil || first != 0 || !replayed {
		t.Errorf("retry of the same request = %d, %v, %v; want 0, true, nil", first, replayed, err)
	}
	if got := topic.Log().Stats().Records; got != 1 {
		t.Errorf("records after the retry = %d, want 1", got)
	}

	if _, _, err := topic.Produce(rec("b"), "key-1", sumB); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Errorf("same key with another request: err = %v, want ErrIdempotencyMismatch", err)
	}

	first, replayed, err = topic.Produce(rec("b"), "key-2", sumB)
	if err != nil || first != 1 || replayed {
		t.Errorf("another key = %d, %v, %v; want 1, false, nil", first, replayed, err)
	}
}

func TestIdempotentRetrySkipsTheCondition(t *testing.T) {
	b := mustOpen(t, Config{IdempotencyTTL: time.Minute})
	topic := mustTopic(t, b, "")
	sum := [32]byte{1}
	cond := commitlog.Condition{ExpectedOffset: new(uint64)}

	if _, _, err := topic.Produce(rec("a"), "key-1", sum, cond); err != nil {
		t.Fatal(err)
	}
	// The offset has moved. The same request is still the first one.
	first, replayed, err := topic.Produce(rec("a"), "key-1", sum, cond)
	if err != nil || first != 0 || !replayed {
		t.Fatalf("retry = %d, %v, %v; want 0, true, nil", first, replayed, err)
	}
	if got := topic.Log().Stats().Records; got != 1 {
		t.Errorf("records = %d, want 1", got)
	}
}

func TestIdempotencyKeySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{now: t0}
	open := func() *Broker {
		return mustOpen(t, Config{DataDir: dir, IdempotencyTTL: time.Minute, Log: commitlog.Config{Now: clock.Now}})
	}
	b := open()
	sum := [32]byte{7}
	if _, _, err := mustTopic(t, b, "").Produce(rec("a"), "invoice-7", sum); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b = open()
	topic := mustTopic(t, b, "")
	first, replayed, err := topic.Produce(rec("a"), "invoice-7", sum)
	if err != nil || first != 0 || !replayed {
		t.Fatalf("after restart = %d, %v, %v; want 0, true, nil", first, replayed, err)
	}
	if _, _, err := topic.Produce(rec("b"), "invoice-7", [32]byte{8}); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("different body after restart: err = %v, want ErrIdempotencyMismatch", err)
	}
	if got := topic.Log().Stats().Records; got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}

	clock.Advance(2 * time.Minute)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = open()
	first, replayed, err = mustTopic(t, b, "").Produce(rec("a"), "invoice-7", sum)
	if err != nil || first != 1 || replayed {
		t.Fatalf("expired key after restart = %d, %v, %v; want 1, false, nil", first, replayed, err)
	}
}

func TestLeaseIsExclusiveAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{now: t0}
	open := func() *Broker {
		return mustOpen(t, Config{DataDir: dir, Log: commitlog.Config{Now: clock.Now}})
	}
	b := open()
	topic := mustTopic(t, b, "")
	produce(t, topic, "a", "b")

	lease, renewed, err := topic.AcquireLease("billing", "w1", time.Second)
	if err != nil || renewed || lease.Epoch != 1 || lease.Offset != 0 || lease.Lag != 2 {
		t.Fatalf("acquire = %+v, renewed %v, err %v; want epoch 1 at offset 0", lease, renewed, err)
	}
	if _, renewed, err = topic.AcquireLease("billing", "w1", time.Second); err != nil || !renewed {
		t.Fatalf("renew = renewed %v, err %v; want a renewal", renewed, err)
	}
	if got, _, _ := topic.AcquireLease("billing", "w1", time.Second); got.Epoch != 1 {
		t.Fatalf("renewed epoch = %d, want 1", got.Epoch)
	}
	if _, _, err := topic.AcquireLease("billing", "w2", time.Second); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("second member: err = %v, want ErrLeaseHeld", err)
	}
	if err := topic.Commit("billing", 1); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("commit without the lease: err = %v, want ErrLeaseHeld", err)
	}
	if err := topic.CommitAs("billing", 1, "w1", 0); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("stale epoch: err = %v, want ErrStaleLease", err)
	}
	if err := topic.CommitAs("billing", 1, "w1", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := topic.AcquireLease("billing", "", time.Second); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("empty member: err = %v, want ErrInvalidName", err)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = open()
	topic = mustTopic(t, b, "")
	if _, _, err := topic.AcquireLease("billing", "w2", time.Second); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("after restart: err = %v, want ErrLeaseHeld", err)
	}
	clock.Advance(2 * time.Second)
	lease, _, err = topic.AcquireLease("billing", "w2", time.Second)
	if err != nil || lease.Epoch != 2 || lease.Offset != 1 {
		t.Fatalf("takeover = %+v, err %v; want epoch 2 at the committed offset", lease, err)
	}
	if err := topic.ReleaseLease("billing", "w1", 2); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("release by the previous member: err = %v, want ErrLeaseHeld", err)
	}
	if err := topic.ReleaseLease("billing", "w2", 2); err != nil {
		t.Fatal(err)
	}
	lease, _, err = topic.AcquireLease("billing", "w1", time.Second)
	if err != nil || lease.Epoch != 3 {
		t.Fatalf("after release = %+v, err %v; want epoch 3", lease, err)
	}
}

func TestNackMovesTheRecordToTheDeadLetterTopic(t *testing.T) {
	b := mustOpen(t, Config{AutoCreateTopics: true})
	if _, err := b.CreateTopic("orders"); err != nil {
		t.Fatal(err)
	}
	topic := mustTopic(t, b, "orders")
	produce(t, topic, "good", "bad", "next")
	if err := topic.Commit("billing", 1); err != nil {
		t.Fatal(err)
	}
	off, err := b.Nack("orders", "billing", "", 0, "unreadable")
	if err != nil || off != 0 {
		t.Fatalf("Nack = %d, %v", off, err)
	}
	dlq := mustTopic(t, b, "orders.dlq")
	rec, err := dlq.Log().Read(0)
	if err != nil || string(rec.Value) != "bad" || rec.Headers["json_commit.dlq.reason"] != "unreadable" {
		t.Fatalf("dead letter = %+v, %v", rec, err)
	}
	committed, ok := topic.Committed("billing")
	if !ok || committed != 2 {
		t.Fatalf("group offset = %d, %v; want 2", committed, ok)
	}
	if _, err := b.Nack("orders.dlq", "billing", "", 0, ""); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("nack of a dead-letter topic: %v", err)
	}
}

func TestTopicRetentionOverridesTheBroker(t *testing.T) {
	b := mustOpen(t, Config{})
	topic, err := b.CreateTopicWith("orders", TopicOptions{Retention: commitlog.Retention{MaxRecords: 1}})
	if err != nil {
		t.Fatal(err)
	}
	produce(t, topic, "a", "b")
	if got := topic.Log().Stats().Records; got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}
	if _, err := topic.Log().Read(0); !errors.Is(err, commitlog.ErrOffsetNotFound) {
		t.Fatalf("the record over the limit is still readable: %v", err)
	}
}

func TestPartitionsKeepAKeyTogether(t *testing.T) {
	b := mustOpen(t, Config{})
	topic, err := b.CreateTopicWith("orders", TopicOptions{Partitions: 2})
	if err != nil {
		t.Fatal(err)
	}
	if topic.Partitions() != 2 {
		t.Fatalf("partitions = %d, want 2", topic.Partitions())
	}
	if _, _, err := topic.Produce([]commitlog.Record{{Key: "acct", Value: []byte("a")}}, "", [32]byte{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := topic.Produce([]commitlog.Record{{Key: "acct", Value: []byte("b")}}, "", [32]byte{}); err != nil {
		t.Fatal(err)
	}
	p := int(hashKey("acct") % 2)
	log, err := topic.Partition(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := log.Stats().Records; got != 2 {
		t.Fatalf("partition %d has %d records, want 2", p, got)
	}
	other, _ := topic.Partition(1 - p)
	if got := other.Stats().Records; got != 0 {
		t.Fatalf("the other partition has %d records, want 0", got)
	}
}

func TestSnapshotRestoresOffsetsAndGroups(t *testing.T) {
	dir := t.TempDir()
	b := mustOpen(t, Config{DataDir: dir})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a", "b")
	if err := topic.Commit("billing", 1); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := topic.WriteSnapshot(&buf); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b = mustOpen(t, Config{DataDir: dir})
	if err := b.RestoreSnapshot("default", bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	topic = mustTopic(t, b, "")
	if got := topic.Log().Stats().Records; got != 2 {
		t.Fatalf("records after restore = %d, want 2", got)
	}
	off, ok := topic.Committed("billing")
	if !ok || off != 1 {
		t.Fatalf("group after restore = %d, %v; want 1", off, ok)
	}
}

func TestWebhookDeliversARecord(t *testing.T) {
	b := mustOpen(t, Config{AutoCreateTopics: true})
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.Store(string(body))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	if _, err := b.CreateTopic("orders"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe("orders", srv.URL); err != nil {
		t.Fatal(err)
	}
	produce(t, mustTopic(t, b, "orders"), "hello")
	if err := b.DeliverSubscriptions(srv.Client()); err != nil {
		t.Fatal(err)
	}
	body, _ := got.Load().(string)
	if !strings.Contains(body, "aGVsbG8=") {
		t.Fatalf("delivery = %s", body)
	}
}

func TestIdempotencyKeyExpires(t *testing.T) {
	clock := &testClock{now: t0}
	b := mustOpen(t, Config{IdempotencyTTL: time.Minute, Log: commitlog.Config{Now: clock.Now}})
	topic := mustTopic(t, b, "")
	sum := [32]byte{1}
	if _, _, err := topic.Produce(rec("a"), "key-1", sum); err != nil {
		t.Fatal(err)
	}

	clock.Advance(2 * time.Minute)

	first, replayed, err := topic.Produce(rec("a"), "key-1", sum)
	if err != nil || first != 1 || replayed {
		t.Errorf("same key after it expired = %d, %v, %v; want 1, false, nil", first, replayed, err)
	}
}

func TestIdempotencyKeyLimit(t *testing.T) {
	b := mustOpen(t, Config{IdempotencyTTL: time.Hour, IdempotencyKeys: 2})
	topic := mustTopic(t, b, "")
	sum := [32]byte{1}
	for _, key := range []string{"key-1", "key-2", "key-3"} {
		if _, _, err := topic.Produce(rec("x"), key, sum); err != nil {
			t.Fatal(err)
		}
	}

	if _, replayed, _ := topic.Produce(rec("x"), "key-3", sum); !replayed {
		t.Error("the newest key must still be remembered")
	}
	if _, replayed, _ := topic.Produce(rec("x"), "key-1", sum); replayed {
		t.Error("the oldest key must have been forgotten to make room")
	}
}

func TestIdempotencyDisabled(t *testing.T) {
	b := mustOpen(t, Config{IdempotencyTTL: 0})
	topic := mustTopic(t, b, "")
	sum := [32]byte{1}
	for i := 0; i < 2; i++ {
		if _, replayed, err := topic.Produce(rec("a"), "key-1", sum); err != nil || replayed {
			t.Fatalf("request %d = replayed %v, %v; want false, nil", i, replayed, err)
		}
	}
	if got := topic.Log().Stats().Records; got != 2 {
		t.Errorf("records = %d, want 2", got)
	}
}

func TestConcurrentRetriesStoreOneCopy(t *testing.T) {
	b := mustOpen(t, Config{IdempotencyTTL: time.Minute})
	topic := mustTopic(t, b, "")
	sum := [32]byte{1}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := topic.Produce(rec("a"), "key-1", sum); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if got := topic.Log().Stats().Records; got != 1 {
		t.Errorf("records = %d, want 1", got)
	}
}

func TestCommitOffset(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a", "b", "c")

	if _, ok := topic.Committed("billing"); ok {
		t.Error("a group that never committed must have no offset")
	}
	if err := topic.Commit("billing", 2); err != nil {
		t.Fatal(err)
	}

	if off, ok := topic.Committed("billing"); !ok || off != 2 {
		t.Errorf("Committed = %d, %v; want 2, true", off, ok)
	}
	want := []Group{{Name: "billing", Offset: 2, Lag: 1}}
	if got := topic.Groups(); !reflect.DeepEqual(got, want) {
		t.Errorf("Groups = %+v, want %+v", got, want)
	}
}

func TestCommitBeyondTheEnd(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a", "b", "c")

	if err := topic.Commit("billing", 3); err != nil {
		t.Errorf("committing the offset after the last record: %v", err)
	}
	if err := topic.Commit("billing", 4); !errors.Is(err, ErrOffsetOutOfRange) {
		t.Errorf("committing past the end: err = %v, want ErrOffsetOutOfRange", err)
	}
	if off, _ := topic.Committed("billing"); off != 3 {
		t.Errorf("a rejected commit must not change the offset: got %d, want 3", off)
	}
}

func TestGroupNames(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	for _, name := range []string{"", "a b", "a/b", strings.Repeat("x", 101)} {
		if err := topic.Commit(name, 0); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Commit(%q): err = %v, want ErrInvalidName", name, err)
		}
	}
	if err := topic.Commit("Billing_v2.eu-west", 0); err != nil {
		t.Errorf("a name with letters, digits, '.', '_' and '-' must be accepted: %v", err)
	}
}

func TestMaxGroupsPerTopic(t *testing.T) {
	b := mustOpen(t, Config{MaxGroupsPerTopic: 2})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a")
	for _, group := range []string{"one", "two"} {
		if err := topic.Commit(group, 0); err != nil {
			t.Fatal(err)
		}
	}

	if err := topic.Commit("three", 0); !errors.Is(err, ErrTooManyGroups) {
		t.Errorf("third group with a limit of 2: err = %v, want ErrTooManyGroups", err)
	}
	if err := topic.Commit("one", 1); err != nil {
		t.Errorf("a group that exists must still be able to commit: %v", err)
	}
}

func TestDeleteGroup(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	if err := topic.Commit("billing", 0); err != nil {
		t.Fatal(err)
	}

	if err := topic.DeleteGroup("billing"); err != nil {
		t.Fatal(err)
	}

	if _, ok := topic.Committed("billing"); ok {
		t.Error("the group still has an offset after being deleted")
	}
	if err := topic.DeleteGroup("billing"); !errors.Is(err, ErrGroupNotFound) {
		t.Errorf("deleting twice: err = %v, want ErrGroupNotFound", err)
	}
}

func TestLagCountsOnlyRecordsThatCanStillBeRead(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a", "b", "c", "d", "e")
	if err := topic.Commit("billing", 1); err != nil {
		t.Fatal(err)
	}

	if err := topic.Log().Truncate(3); err != nil {
		t.Fatal(err)
	}

	// Offsets 3 and 4 are left; 1 and 2 are gone and can no longer be read.
	if got := topic.Groups()[0].Lag; got != 2 {
		t.Errorf("lag = %d, want 2", got)
	}
}

func TestOldRecordsAreRemovedWithoutNewAppends(t *testing.T) {
	clock := &testClock{now: t0}
	b := mustOpen(t, Config{
		RetentionInterval: 5 * time.Millisecond,
		Log:               commitlog.Config{Now: clock.Now, Retention: commitlog.Retention{MaxAge: time.Hour}},
	})
	topic := mustTopic(t, b, "")
	produce(t, topic, "a")

	clock.Advance(2 * time.Hour)

	deadline := time.Now().Add(2 * time.Second)
	for topic.Log().Stats().Records != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the expired record was not removed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClosedBroker(t *testing.T) {
	b := mustOpen(t, Config{})
	topic := mustTopic(t, b, "")
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := topic.Produce(rec("a"), "", [32]byte{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Produce after Close: err = %v, want ErrClosed", err)
	}
	if err := topic.Commit("billing", 0); !errors.Is(err, ErrClosed) {
		t.Errorf("Commit after Close: err = %v, want ErrClosed", err)
	}
	if _, err := b.CreateTopic("orders"); !errors.Is(err, ErrClosed) {
		t.Errorf("CreateTopic after Close: err = %v, want ErrClosed", err)
	}
	if err := b.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}
