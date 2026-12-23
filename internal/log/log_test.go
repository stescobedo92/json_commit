package log

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// frame100 is the size on disk of a record that has no key, no headers and a
// 100-byte value: 8 (length + checksum) + 8 (offset) + 8 (timestamp) +
// 4 (batch counter) + 1 (key length) + 1 (header count) + 100.
const frame100 = 130

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(start time.Time) *testClock { return &testClock{now: start} }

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

func mustOpen(t *testing.T, cfg Config) *Log {
	t.Helper()
	l, err := NewLog(cfg)
	if err != nil {
		t.Fatalf("NewLog: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// eachMode runs fn against an in-memory log and against a log stored on disk.
func eachMode(t *testing.T, fn func(t *testing.T, open func(Config) *Log)) {
	t.Run("memory", func(t *testing.T) {
		fn(t, func(cfg Config) *Log {
			cfg.Dir = ""
			return mustOpen(t, cfg)
		})
	})
	t.Run("disk", func(t *testing.T) {
		dir := t.TempDir()
		fn(t, func(cfg Config) *Log {
			cfg.Dir = dir
			return mustOpen(t, cfg)
		})
	})
}

func appendValues(t *testing.T, l *Log, values ...string) {
	t.Helper()
	for _, v := range values {
		if _, err := l.Append(Record{Value: []byte(v)}); err != nil {
			t.Fatalf("Append(%q): %v", v, err)
		}
	}
}

func valuesOf(recs []Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Value)
	}
	return out
}

func value100(fill byte) []byte {
	return []byte(strings.Repeat(string(fill), 100))
}

func logFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = filepath.Base(f)
	}
	return names
}

func TestAppendAssignsConsecutiveOffsets(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		for want, v := range []string{"a", "b", "c"} {
			got, err := l.Append(Record{Value: []byte(v)})
			if err != nil {
				t.Fatal(err)
			}
			if got != uint64(want) {
				t.Errorf("Append(%q) = %d, want %d", v, got, want)
			}
		}
	})
}

func TestReadReturnsWhatWasAppended(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Now: newTestClock(t0).Now})
		_, err := l.Append(Record{
			Key:     "user-1",
			Headers: map[string]string{"trace": "abc", "kind": "created"},
			Value:   []byte("hello"),
		})
		if err != nil {
			t.Fatal(err)
		}

		rec, err := l.Read(0)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Offset != 0 || rec.Key != "user-1" || string(rec.Value) != "hello" {
			t.Errorf("Read(0) = {offset %d, key %q, value %q}, want {0, \"user-1\", \"hello\"}", rec.Offset, rec.Key, rec.Value)
		}
		if !rec.Timestamp.Equal(t0) {
			t.Errorf("timestamp = %v, want %v", rec.Timestamp, t0)
		}
		wantHeaders := map[string]string{"trace": "abc", "kind": "created"}
		if !reflect.DeepEqual(rec.Headers, wantHeaders) {
			t.Errorf("headers = %v, want %v", rec.Headers, wantHeaders)
		}
	})
}

func TestEmptyValueIsNeverNil(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		if _, err := l.Append(Record{}); err != nil {
			t.Fatal(err)
		}
		rec, err := l.Read(0)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Value == nil || len(rec.Value) != 0 {
			t.Errorf("value = %#v, want an empty, non-nil slice", rec.Value)
		}
	})
}

func TestReadUnknownOffset(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		if _, err := l.Read(0); !errors.Is(err, ErrOffsetNotFound) {
			t.Errorf("Read(0) on an empty log: err = %v, want ErrOffsetNotFound", err)
		}
		appendValues(t, l, "a")
		if _, err := l.Read(1); !errors.Is(err, ErrOffsetNotFound) {
			t.Errorf("Read(1) past the end: err = %v, want ErrOffsetNotFound", err)
		}
	})
}

func TestTruncateKeepsOffsetsStable(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a", "b", "c", "d", "e")

		if err := l.Truncate(3); err != nil {
			t.Fatal(err)
		}

		if _, err := l.Read(2); !errors.Is(err, ErrOffsetNotFound) {
			t.Errorf("Read(2) after Truncate(3): err = %v, want ErrOffsetNotFound", err)
		}
		rec, err := l.Read(3)
		if err != nil {
			t.Fatalf("Read(3) after Truncate(3): %v", err)
		}
		if string(rec.Value) != "d" || rec.Offset != 3 {
			t.Errorf("Read(3) = {offset %d, value %q}, want {offset 3, value \"d\"}", rec.Offset, rec.Value)
		}
		off, err := l.Append(Record{Value: []byte("f")})
		if err != nil {
			t.Fatal(err)
		}
		if off != 5 {
			t.Errorf("Append after Truncate(3) returned offset %d, want 5", off)
		}
		if got := l.LowestOffset(); got != 3 {
			t.Errorf("LowestOffset = %d, want 3", got)
		}
	})
}

func TestTruncateEverythingNeverReusesOffsets(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a", "b", "c")

		if err := l.Truncate(10); err != nil {
			t.Fatal(err)
		}

		st := l.Stats()
		if st.Records != 0 || st.LowestOffset != 3 || st.NextOffset != 3 {
			t.Errorf("stats = {records %d, lowest %d, next %d}, want {0, 3, 3}", st.Records, st.LowestOffset, st.NextOffset)
		}
		off, err := l.Append(Record{Value: []byte("d")})
		if err != nil {
			t.Fatal(err)
		}
		if off != 3 {
			t.Errorf("Append after truncating everything returned offset %d, want 3", off)
		}
	})
}

func TestAppendBatch(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a", "b")

		batch := []Record{{Value: []byte("c")}, {Value: []byte("d")}, {Value: []byte("e")}}
		first, err := l.AppendBatch(batch)
		if err != nil {
			t.Fatal(err)
		}
		if first != 2 {
			t.Errorf("AppendBatch returned first offset %d, want 2", first)
		}
		if batch[0].Offset != 2 || batch[1].Offset != 3 || batch[2].Offset != 4 {
			t.Errorf("offsets written back = %d, %d, %d; want 2, 3, 4", batch[0].Offset, batch[1].Offset, batch[2].Offset)
		}
		rec, err := l.Read(4)
		if err != nil || string(rec.Value) != "e" {
			t.Errorf("Read(4) = %q, %v; want \"e\", nil", rec.Value, err)
		}
	})
}

func TestAppendEmptyBatch(t *testing.T) {
	l := mustOpen(t, Config{})
	if _, err := l.AppendBatch(nil); !errors.Is(err, ErrEmptyBatch) {
		t.Errorf("AppendBatch(nil): err = %v, want ErrEmptyBatch", err)
	}
}

func TestReadRange(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a", "b", "c", "d", "e")

		tests := []struct {
			name       string
			from       uint64
			limit      int
			wantValues []string
			wantNext   uint64
		}{
			{"middle", 1, 3, []string{"b", "c", "d"}, 4},
			{"limit larger than what is left", 4, 10, []string{"e"}, 5},
			{"at the end", 5, 10, []string{}, 5},
			{"past the end is pulled back to the end", 99, 10, []string{}, 5},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				recs, next, err := l.ReadRange(tt.from, tt.limit, 0)
				if err != nil {
					t.Fatal(err)
				}
				if got := valuesOf(recs); !reflect.DeepEqual(got, tt.wantValues) {
					t.Errorf("values = %v, want %v", got, tt.wantValues)
				}
				if next != tt.wantNext {
					t.Errorf("next = %d, want %d", next, tt.wantNext)
				}
			})
		}

		t.Run("below the lowest offset starts at the lowest", func(t *testing.T) {
			if err := l.Truncate(2); err != nil {
				t.Fatal(err)
			}
			recs, next, err := l.ReadRange(0, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := valuesOf(recs), []string{"c", "d", "e"}; !reflect.DeepEqual(got, want) {
				t.Errorf("values = %v, want %v", got, want)
			}
			if recs[0].Offset != 2 || next != 5 {
				t.Errorf("first offset = %d, next = %d; want 2, 5", recs[0].Offset, next)
			}
		})
	})
}

func TestReadRangeByteBudget(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		for _, fill := range []byte{'a', 'b', 'c'} {
			if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
				t.Fatal(err)
			}
		}

		tests := []struct {
			name     string
			maxBytes int64
			want     int
		}{
			{"no budget returns everything", 0, 3},
			{"budget for one and a half records returns one", frame100 + frame100/2, 1},
			{"budget for exactly two records returns two", 2 * frame100, 2},
			{"a budget smaller than one record still returns one", 1, 1},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				recs, next, err := l.ReadRange(0, 10, tt.maxBytes)
				if err != nil {
					t.Fatal(err)
				}
				if len(recs) != tt.want || next != uint64(tt.want) {
					t.Errorf("got %d records and next %d, want %d and %d", len(recs), next, tt.want, tt.want)
				}
			})
		}
	})
}

func TestRetentionMaxRecords(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Retention: Retention{MaxRecords: 3}})
		appendValues(t, l, "0", "1", "2", "3", "4", "5", "6", "7", "8", "9")

		st := l.Stats()
		if st.LowestOffset != 7 || st.Records != 3 {
			t.Errorf("stats = {lowest %d, records %d}, want {7, 3}", st.LowestOffset, st.Records)
		}
		if _, err := l.Read(6); !errors.Is(err, ErrOffsetNotFound) {
			t.Errorf("Read(6): err = %v, want ErrOffsetNotFound", err)
		}
		rec, err := l.Read(7)
		if err != nil || string(rec.Value) != "7" {
			t.Errorf("Read(7) = %q, %v; want \"7\", nil", rec.Value, err)
		}
	})
}

func TestRetentionMaxBytes(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		// 300 bytes hold two 130-byte records but not three.
		l := open(Config{Retention: Retention{MaxBytes: 300}})
		for _, fill := range []byte{'a', 'b', 'c', 'd', 'e'} {
			if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
				t.Fatal(err)
			}
		}

		st := l.Stats()
		if st.LowestOffset != 3 || st.Records != 2 || st.Bytes != 2*frame100 {
			t.Errorf("stats = {lowest %d, records %d, bytes %d}, want {3, 2, %d}", st.LowestOffset, st.Records, st.Bytes, 2*frame100)
		}
	})
}

func TestRetentionMaxBytesKeepsTheNewestRecord(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Retention: Retention{MaxBytes: 50}})
		if _, err := l.Append(Record{Value: value100('a')}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(Record{Value: value100('b')}); err != nil {
			t.Fatal(err)
		}

		rec, err := l.Read(1)
		if err != nil || rec.Value[0] != 'b' {
			t.Errorf("the newest record must survive a size limit smaller than itself: %v", err)
		}
		if got := l.Stats().Records; got != 1 {
			t.Errorf("records = %d, want 1", got)
		}
	})
}

func TestRetentionMaxAge(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		clock := newTestClock(t0)
		l := open(Config{Now: clock.Now, Retention: Retention{MaxAge: time.Hour}})

		appendValues(t, l, "a")
		clock.Advance(30 * time.Minute)
		appendValues(t, l, "b")
		clock.Advance(40 * time.Minute) // "a" is 70 minutes old, "b" is 40
		l.EnforceRetention()

		if st := l.Stats(); st.LowestOffset != 1 || st.Records != 1 {
			t.Errorf("after 70 minutes: {lowest %d, records %d}, want {1, 1}", st.LowestOffset, st.Records)
		}

		clock.Advance(2 * time.Hour)
		l.EnforceRetention()

		if st := l.Stats(); st.Records != 0 {
			t.Errorf("after everything expired: records = %d, want 0", st.Records)
		}
		off, err := l.Append(Record{Value: []byte("c")})
		if err != nil || off != 2 {
			t.Errorf("Append after everything expired = %d, %v; want 2, nil", off, err)
		}
	})
}

func TestOffsetForTime(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		clock := newTestClock(t0)
		l := open(Config{Now: clock.Now})
		appendValues(t, l, "a") // t0
		clock.Advance(time.Minute)
		appendValues(t, l, "b") // t0 + 1m
		clock.Advance(time.Minute)
		appendValues(t, l, "c") // t0 + 2m

		tests := []struct {
			name string
			at   time.Time
			want uint64
		}{
			{"before the first record", t0.Add(-time.Hour), 0},
			{"exactly the first record", t0, 0},
			{"between the first and the second", t0.Add(30 * time.Second), 1},
			{"exactly the last record", t0.Add(2 * time.Minute), 2},
			{"after the last record", t0.Add(3 * time.Minute), 3},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := l.OffsetForTime(tt.at); got != tt.want {
					t.Errorf("OffsetForTime = %d, want %d", got, tt.want)
				}
			})
		}
	})
}

func TestOffsetForTimeFarFromAnyRecord(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Now: newTestClock(t0).Now})
		appendValues(t, l, "a", "b", "c")

		// Both dates are outside the range a nanosecond timestamp can hold.
		if got := l.OffsetForTime(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)); got != 3 {
			t.Errorf("OffsetForTime(year 3000) = %d, want 3: no record is that new", got)
		}
		if got := l.OffsetForTime(time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)); got != 0 {
			t.Errorf("OffsetForTime(year 1000) = %d, want 0: every record is newer", got)
		}
	})
}

func TestTimestampsNeverGoBackwards(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		clock := newTestClock(t0)
		l := open(Config{Now: clock.Now})
		appendValues(t, l, "a")
		clock.Advance(-time.Hour) // the system clock was set back
		appendValues(t, l, "b")

		rec, err := l.Read(1)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Timestamp.Equal(t0) {
			t.Errorf("timestamp of the second record = %v, want %v (never before the previous record)", rec.Timestamp, t0)
		}
	})
}

func TestProvidedTimestamp(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Now: newTestClock(t0).Now})
		old := t0.Add(-24 * time.Hour)
		older := t0.Add(-48 * time.Hour)

		if _, err := l.Append(Record{Timestamp: old, Value: []byte("a")}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(Record{Timestamp: older, Value: []byte("b")}); err != nil {
			t.Fatal(err)
		}

		first, _ := l.Read(0)
		if !first.Timestamp.Equal(old) {
			t.Errorf("a timestamp given by the caller must be kept: got %v, want %v", first.Timestamp, old)
		}
		second, _ := l.Read(1)
		if !second.Timestamp.Equal(old) {
			t.Errorf("a timestamp before the previous record must be raised to it: got %v, want %v", second.Timestamp, old)
		}
	})
}

// A timestamp ahead of the clock would hold every later record at that time,
// because timestamps never go backwards: nothing would ever look old.
func TestTimestampFromTheFutureIsBroughtBackToNow(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{Now: newTestClock(t0).Now})

		if _, err := l.Append(Record{Timestamp: t0.Add(24 * time.Hour), Value: []byte("a")}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(Record{Timestamp: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), Value: []byte("b")}); err != nil {
			t.Fatal(err)
		}

		for offset := uint64(0); offset < 2; offset++ {
			rec, err := l.Read(offset)
			if err != nil {
				t.Fatal(err)
			}
			if !rec.Timestamp.Equal(t0) {
				t.Errorf("timestamp of record %d = %v, want the current time %v", offset, rec.Timestamp, t0)
			}
		}
	})
}

func TestWaitReturnsAtOnceWhenTheRecordExists(t *testing.T) {
	l := mustOpen(t, Config{})
	appendValues(t, l, "a")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.Wait(ctx, 0); err != nil {
		t.Errorf("Wait(0) with one record: %v", err)
	}
}

func TestWaitBlocksUntilAppend(t *testing.T) {
	l := mustOpen(t, Config{})
	done := make(chan error, 1)
	go func() { done <- l.Wait(context.Background(), 0) }()

	select {
	case err := <-done:
		t.Fatalf("Wait returned before any append: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	appendValues(t, l, "a")

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Wait after append: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after the append")
	}
}

func TestWaitStopsWhenTheContextEnds(t *testing.T) {
	l := mustOpen(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	if err := l.Wait(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Wait: err = %v, want context.DeadlineExceeded", err)
	}
}

func TestCloseWakesWaiters(t *testing.T) {
	l := mustOpen(t, Config{})
	done := make(chan error, 1)
	go func() { done <- l.Wait(context.Background(), 0) }()
	time.Sleep(20 * time.Millisecond)

	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("Wait after Close: err = %v, want ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after Close")
	}
}

func TestRecordTooLarge(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{MaxRecordBytes: 10})

		if _, err := l.Append(Record{Value: []byte("12345678901")}); !errors.Is(err, ErrRecordTooLarge) {
			t.Errorf("11-byte value with a 10-byte limit: err = %v, want ErrRecordTooLarge", err)
		}
		if _, err := l.Append(Record{Key: "123456", Value: []byte("12345")}); !errors.Is(err, ErrRecordTooLarge) {
			t.Errorf("6-byte key plus 5-byte value with a 10-byte limit: err = %v, want ErrRecordTooLarge", err)
		}
		if _, err := l.Append(Record{Value: []byte("1234567890")}); err != nil {
			t.Errorf("10-byte value with a 10-byte limit: %v", err)
		}
		if got := l.Stats().Records; got != 1 {
			t.Errorf("records = %d, want 1 (rejected records must not be stored)", got)
		}
	})
}

func TestConcurrentAppends(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		const writers, perWriter = 8, 50
		l := open(Config{})

		var wg sync.WaitGroup
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < perWriter; i++ {
					if _, err := l.Append(Record{Value: []byte(fmt.Sprintf("w%d-%d", w, i))}); err != nil {
						t.Error(err)
						return
					}
					if _, _, err := l.ReadRange(0, 10, 0); err != nil {
						t.Error(err)
						return
					}
				}
			}(w)
		}
		wg.Wait()

		recs, next, err := l.ReadRange(0, writers*perWriter+1, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != writers*perWriter || next != writers*perWriter {
			t.Fatalf("got %d records and next %d, want %d", len(recs), next, writers*perWriter)
		}
		seen := make(map[string]bool)
		for i, r := range recs {
			if r.Offset != uint64(i) {
				t.Fatalf("record %d has offset %d", i, r.Offset)
			}
			seen[string(r.Value)] = true
		}
		if len(seen) != writers*perWriter {
			t.Errorf("%d distinct values, want %d (a record was lost or duplicated)", len(seen), writers*perWriter)
		}
	})
}

func TestClosedLogRejectsOperations(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a")
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}

		if _, err := l.Append(Record{Value: []byte("b")}); !errors.Is(err, ErrClosed) {
			t.Errorf("Append after Close: err = %v, want ErrClosed", err)
		}
		if _, err := l.Read(0); !errors.Is(err, ErrClosed) {
			t.Errorf("Read after Close: err = %v, want ErrClosed", err)
		}
		if err := l.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}
	})
}

func TestStats(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		clock := newTestClock(t0)
		l := open(Config{Now: clock.Now})
		if _, err := l.Append(Record{Value: value100('a')}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Minute)
		if _, err := l.Append(Record{Value: value100('b')}); err != nil {
			t.Fatal(err)
		}

		st := l.Stats()
		if st.LowestOffset != 0 || st.NextOffset != 2 || st.Records != 2 || st.Bytes != 2*frame100 {
			t.Errorf("stats = {lowest %d, next %d, records %d, bytes %d}, want {0, 2, 2, %d}",
				st.LowestOffset, st.NextOffset, st.Records, st.Bytes, 2*frame100)
		}
		if !st.FirstTimestamp.Equal(t0) || !st.LastTimestamp.Equal(t0.Add(time.Minute)) {
			t.Errorf("timestamps = %v .. %v, want %v .. %v", st.FirstTimestamp, st.LastTimestamp, t0, t0.Add(time.Minute))
		}
	})
}

// ---- disk only ----

func TestReopenKeepsRecords(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir, Now: newTestClock(t0).Now})
	if _, err := l.Append(Record{Key: "k", Headers: map[string]string{"h": "v"}, Value: []byte("a")}); err != nil {
		t.Fatal(err)
	}
	appendValues(t, l, "b")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})

	rec, err := l.Read(0)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Key != "k" || rec.Headers["h"] != "v" || string(rec.Value) != "a" || !rec.Timestamp.Equal(t0) {
		t.Errorf("record 0 after reopening = %+v", rec)
	}
	off, err := l.Append(Record{Value: []byte("c")})
	if err != nil || off != 2 {
		t.Errorf("Append after reopening = %d, %v; want 2, nil", off, err)
	}
}

func TestSegmentsRollAndSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	// 300 bytes hold two 130-byte records, so seven records need four segments.
	cfg := Config{Dir: dir, SegmentMaxBytes: 300}
	l := mustOpen(t, cfg)
	for _, fill := range []byte("abcdefg") {
		if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
			t.Fatal(err)
		}
	}

	wantFiles := []string{
		"00000000000000000000.log",
		"00000000000000000002.log",
		"00000000000000000004.log",
		"00000000000000000006.log",
	}
	if got := logFiles(t, dir); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("segment files = %v, want %v", got, wantFiles)
	}

	check := func(l *Log) {
		t.Helper()
		recs, next, err := l.ReadRange(0, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != 7 || next != 7 {
			t.Fatalf("got %d records and next %d, want 7 and 7", len(recs), next)
		}
		for i, r := range recs {
			if r.Offset != uint64(i) || r.Value[0] != "abcdefg"[i] {
				t.Errorf("record %d = {offset %d, value %c...}", i, r.Offset, r.Value[0])
			}
		}
	}
	check(l)

	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, cfg)
	check(l)
	off, err := l.Append(Record{Value: value100('h')})
	if err != nil || off != 7 {
		t.Errorf("Append after reopening = %d, %v; want 7, nil", off, err)
	}
}

func TestSealedSegmentIndexIsRebuilt(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Dir: dir, SegmentMaxBytes: 300}
	l := mustOpen(t, cfg)
	for _, fill := range []byte("abcde") {
		if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	indexes, _ := filepath.Glob(filepath.Join(dir, "*.index"))
	if len(indexes) != 2 {
		t.Fatalf("%d index files, want 2 (one per sealed segment)", len(indexes))
	}
	for _, f := range indexes {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}

	l = mustOpen(t, cfg)

	for i, fill := range []byte("abcde") {
		rec, err := l.Read(uint64(i))
		if err != nil || rec.Value[0] != fill {
			t.Errorf("Read(%d) after losing the index files: %v", i, err)
		}
	}
	indexes, _ = filepath.Glob(filepath.Join(dir, "*.index"))
	if len(indexes) != 2 {
		t.Errorf("%d index files after reopening, want 2", len(indexes))
	}
}

func TestTornTailIsDropped(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	appendValues(t, l, "a", "b", "c")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "00000000000000000000.log")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-5); err != nil { // the last record is half written
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})

	recs, _, err := l.ReadRange(0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("records after a torn write = %v, want %v", got, want)
	}
	off, err := l.Append(Record{Value: []byte("d")})
	if err != nil || off != 2 {
		t.Fatalf("Append after a torn write = %d, %v; want 2, nil", off, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, Config{Dir: dir})
	rec, err := l.Read(2)
	if err != nil || string(rec.Value) != "d" {
		t.Errorf("Read(2) after recovering and reopening = %q, %v; want \"d\", nil", rec.Value, err)
	}
}

func TestGarbageTailIsDropped(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	appendValues(t, l, "a", "b")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "00000000000000000000.log")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("this is not a record, just noise at the end of the file")); err != nil {
		t.Fatal(err)
	}
	f.Close()

	l = mustOpen(t, Config{Dir: dir})

	recs, next, err := l.ReadRange(0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"a", "b"}; !reflect.DeepEqual(got, want) || next != 2 {
		t.Errorf("records = %v (next %d), want %v (next 2)", got, next, want)
	}
}

func TestIncompleteBatchIsDropped(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	if _, err := l.Append(Record{Value: value100('a')}); err != nil {
		t.Fatal(err)
	}
	batch := []Record{{Value: value100('b')}, {Value: value100('c')}, {Value: value100('d')}}
	if _, err := l.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	// Cut the file after the second record of the batch: the crash happened
	// while the batch was being written.
	path := filepath.Join(dir, "00000000000000000000.log")
	if err := os.Truncate(path, 3*frame100); err != nil {
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})

	st := l.Stats()
	if st.Records != 1 || st.NextOffset != 1 {
		t.Errorf("stats = {records %d, next %d}, want {1, 1}: a batch must be stored whole or not at all", st.Records, st.NextOffset)
	}
}

func TestRetentionDeletesSegmentFiles(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir, SegmentMaxBytes: 300, Retention: Retention{MaxRecords: 3}})
	for _, fill := range []byte("abcdefg") {
		if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
			t.Fatal(err)
		}
	}

	// Records 4, 5 and 6 are kept: segments 0 and 2 hold nothing that is left.
	want := []string{"00000000000000000004.log", "00000000000000000006.log"}
	if got := logFiles(t, dir); !reflect.DeepEqual(got, want) {
		t.Errorf("segment files = %v, want %v", got, want)
	}
	if indexes, _ := filepath.Glob(filepath.Join(dir, "*.index")); len(indexes) != 1 {
		t.Errorf("%d index files, want 1", len(indexes))
	}
}

func TestTruncateSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	appendValues(t, l, "a", "b", "c", "d", "e")
	if err := l.Truncate(3); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})

	if got := l.LowestOffset(); got != 3 {
		t.Errorf("LowestOffset after reopening = %d, want 3", got)
	}
	if _, err := l.Read(2); !errors.Is(err, ErrOffsetNotFound) {
		t.Errorf("Read(2) after reopening: err = %v, want ErrOffsetNotFound", err)
	}
}

// The log can lose its newest records when the machine loses power and the
// appends were not synced. A saved start offset that pointed past them must
// not hide the records appended afterwards.
func TestStartOffsetPastTheEndIsCorrectedOnDisk(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	appendValues(t, l, "a", "b", "c")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"start_offset":10}`), 0o644); err != nil {
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})
	appendValues(t, l, "d", "e") // offsets 3 and 4

	// The process dies here, without closing the log, and a new one opens it.
	reopened := mustOpen(t, Config{Dir: dir})
	recs, _, err := reopened.ReadRange(0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"d", "e"}; !reflect.DeepEqual(got, want) {
		t.Errorf("records after the second start = %v, want %v", got, want)
	}
}

// On Windows a file cannot be deleted while another program, such as a virus
// scanner, has it open.
func TestSegmentThatCannotBeDeletedDoesNotBreakTheLog(t *testing.T) {
	dir := t.TempDir()
	// Two records per segment; only the newest record is kept.
	cfg := Config{Dir: dir, SegmentMaxBytes: 300, Retention: Retention{MaxRecords: 1}}
	stuck := filepath.Join(dir, "00000000000000000000.log")
	removeFile = func(path string) error {
		if path == stuck {
			return errors.New("the file is in use")
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { removeFile = os.Remove })

	l := mustOpen(t, cfg)
	for _, fill := range []byte("abcdefg") {
		if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close after a segment could not be deleted: %v", err)
	}

	removeFile = os.Remove
	l, err := NewLog(cfg)
	if err != nil {
		t.Fatalf("the log cannot be opened after a segment could not be deleted: %v", err)
	}
	t.Cleanup(func() { l.Close() })

	if rec, err := l.Read(6); err != nil || rec.Value[0] != 'g' {
		t.Errorf("Read(6) after reopening: %v", err)
	}
	// Now that deleting works, what was left behind goes away.
	if got, want := logFiles(t, dir), []string{"00000000000000000006.log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("segment files = %v, want %v", got, want)
	}
}

type failingSync struct{ segmentFile }

func (failingSync) Sync() error { return errors.New("the disk failed") }

func TestAppendThatCannotBeSyncedLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir, SyncOnAppend: true})
	appendValues(t, l, "a")
	seg := l.segments[0].(*fileSegment)
	working := seg.f
	seg.f = failingSync{working}

	if _, err := l.Append(Record{Value: []byte("b")}); err == nil {
		t.Fatal("Append reported success for a record that could not be made durable")
	}

	seg.f = working
	if got := l.Stats().Records; got != 1 {
		t.Errorf("records = %d, want 1: the caller was told the append failed, so it will try again", got)
	}
	if off, err := l.Append(Record{Value: []byte("c")}); err != nil || off != 1 {
		t.Errorf("Append after the failure = %d, %v; want 1, nil", off, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, Config{Dir: dir})
	recs, _, err := l.ReadRange(0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := valuesOf(recs), []string{"a", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("records on disk = %v, want %v", got, want)
	}
}

func TestMaxRecordBytesHasAnUpperLimit(t *testing.T) {
	if l, err := NewLog(Config{MaxRecordBytes: MaxRecordBytesLimit + 1}); err == nil {
		l.Close()
		t.Error("a record limit above MaxRecordBytesLimit was accepted: such a record could be written but not read back when the log is opened again")
	}
	l, err := NewLog(Config{MaxRecordBytes: MaxRecordBytesLimit})
	if err != nil {
		t.Fatalf("a record limit of exactly MaxRecordBytesLimit: %v", err)
	}
	l.Close()
}

// corruptSealedSegment writes a log with a sealed first segment and flips one
// byte inside the value of record 0.
func corruptSealedSegment(t *testing.T) (dir string, cfg Config) {
	t.Helper()
	dir = t.TempDir()
	cfg = Config{Dir: dir, SegmentMaxBytes: 300}
	l := mustOpen(t, cfg)
	for _, fill := range []byte("abc") {
		if _, err := l.Append(Record{Value: value100(fill)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "00000000000000000000.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[60] ^= 0xFF
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, cfg
}

func TestReadDetectsCorruption(t *testing.T) {
	_, cfg := corruptSealedSegment(t)
	l := mustOpen(t, cfg)

	if _, err := l.Read(0); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Read of a damaged record: err = %v, want ErrCorrupt", err)
	}
	if rec, err := l.Read(1); err != nil || rec.Value[0] != 'b' {
		t.Errorf("Read of an intact record next to a damaged one: %v", err)
	}
}

func TestOpenRefusesCorruptSealedSegment(t *testing.T) {
	dir, cfg := corruptSealedSegment(t)
	if err := os.Remove(filepath.Join(dir, "00000000000000000000.index")); err != nil {
		t.Fatal(err)
	}

	l, err := NewLog(cfg)
	if err == nil {
		l.Close()
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("NewLog over a damaged sealed segment without index: err = %v, want ErrCorrupt", err)
	}
}

func uint64p(n uint64) *uint64 { return &n }

func TestSparseIndexAndGzipSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock(t0)
	cfg := Config{Dir: dir, SegmentMaxBytes: 200, IndexStride: 4, CompressSealed: true, Now: clock.Now}
	l := mustOpen(t, cfg)
	for i := 0; i < 20; i++ {
		if _, err := l.Append(Record{Key: "k", Value: []byte(strings.Repeat("x", 40))}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, cfg)
	recs, _, err := l.ReadRange(0, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 20 || recs[19].Offset != 19 {
		t.Fatalf("reopened %d records, last offset %d", len(recs), recs[len(recs)-1].Offset)
	}
	since := l.OffsetForTime(t0.Add(7 * time.Second))
	if since != 7 {
		t.Errorf("OffsetForTime = %d, want 7", since)
	}
	gz, err := filepath.Glob(filepath.Join(dir, "*.log.gz"))
	if err != nil || len(gz) == 0 {
		t.Fatalf("sealed segments = %v, %v; want a gzip file", gz, err)
	}
}

func TestLatestAndCompact(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		for _, value := range []string{"v1", "v2"} {
			if _, err := l.Append(Record{Key: "acct", Value: []byte(value)}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := l.Append(Record{Value: []byte("no-key")}); err != nil {
			t.Fatal(err)
		}
		got, ok, err := l.Latest("acct")
		if err != nil || !ok || string(got.Value) != "v2" || got.Offset != 1 {
			t.Fatalf("Latest = %+v, %v, %v; want offset 1 v2", got, ok, err)
		}
		n, err := l.Compact()
		if err != nil || n != 1 {
			t.Fatalf("Compact = %d, %v; want 1", n, err)
		}
		recs, _, err := l.ReadRange(0, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := valuesOf(recs), []string{"v2", "no-key"}; !reflect.DeepEqual(got, want) {
			t.Errorf("after compact = %v, want %v", got, want)
		}
		old, err := l.Read(0)
		if err != nil || old.Headers[HeaderSuperseded] != "1" || len(old.Value) != 0 {
			t.Fatalf("superseded record = %+v, %v", old, err)
		}
	})
}

func TestAppendWhenOffsetMatches(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		appendValues(t, l, "a")

		offset, err := l.AppendWhen([]Record{{Value: []byte("b")}}, Condition{ExpectedOffset: uint64p(1)})
		if err != nil || offset != 1 {
			t.Fatalf("AppendWhen = %d, %v; want offset 1", offset, err)
		}
		if _, err := l.AppendWhen([]Record{{Value: []byte("c")}}, Condition{ExpectedOffset: uint64p(1)}); !errors.Is(err, ErrConditionNotMet) {
			t.Fatalf("stale offset: err = %v, want ErrConditionNotMet", err)
		}
		if got := l.Stats().Records; got != 2 {
			t.Errorf("records = %d, want 2: the rejected append must store nothing", got)
		}
	})
}

func TestAppendWhenKeyMatches(t *testing.T) {
	eachMode(t, func(t *testing.T, open func(Config) *Log) {
		l := open(Config{})
		if _, err := l.Append(Record{Key: "acct", Value: []byte("v1")}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(Record{Key: "other", Value: []byte("x")}); err != nil {
			t.Fatal(err)
		}

		fresh := Condition{KeyChecked: true, Key: "acct", KeyAbsent: true}
		if _, err := l.AppendWhen([]Record{{Key: "acct", Value: []byte("v2")}}, fresh); !errors.Is(err, ErrConditionNotMet) {
			t.Fatalf("key that already exists: err = %v, want ErrConditionNotMet", err)
		}

		next := Condition{KeyChecked: true, Key: "acct", KeyOffset: 0}
		offset, err := l.AppendWhen([]Record{{Key: "acct", Value: []byte("v2")}}, next)
		if err != nil || offset != 2 {
			t.Fatalf("AppendWhen = %d, %v; want offset 2", offset, err)
		}
		if _, err := l.AppendWhen([]Record{{Key: "acct", Value: []byte("v3")}}, next); !errors.Is(err, ErrConditionNotMet) {
			t.Fatalf("stale key offset: err = %v, want ErrConditionNotMet", err)
		}

		missing := Condition{KeyChecked: true, Key: "new", KeyAbsent: true}
		if _, err := l.AppendWhen([]Record{{Key: "new", Value: []byte("a")}}, missing); err != nil {
			t.Fatalf("absent key: %v", err)
		}
	})
}

func TestAppendWhenKeySurvivesReopenAndRemoval(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, Config{Dir: dir})
	if _, err := l.Append(Record{Key: "acct", Value: []byte("v1")}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l = mustOpen(t, Config{Dir: dir})
	offset, err := l.AppendWhen([]Record{{Key: "acct", Value: []byte("v2")}}, Condition{KeyChecked: true, Key: "acct", KeyOffset: 0})
	if err != nil || offset != 1 {
		t.Fatalf("after reopen = %d, %v; want offset 1", offset, err)
	}
	if err := l.Truncate(2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendWhen([]Record{{Key: "acct", Value: []byte("v3")}}, Condition{KeyChecked: true, Key: "acct", KeyAbsent: true}); err != nil {
		t.Fatalf("key whose records were removed: %v", err)
	}
}

func TestAppendWhenOnlyOneCallerWinsTheOffset(t *testing.T) {
	l := mustOpen(t, Config{})
	expect := uint64p(0)
	var wg sync.WaitGroup
	won := 0
	var mu sync.Mutex
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.AppendWhen([]Record{{Value: []byte("a")}}, Condition{ExpectedOffset: expect})
			if err == nil {
				mu.Lock()
				won++
				mu.Unlock()
				return
			}
			if !errors.Is(err, ErrConditionNotMet) {
				t.Errorf("err = %v, want nil or ErrConditionNotMet", err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || l.Stats().Records != 1 {
		t.Errorf("won = %d, records = %d; want 1 and 1", won, l.Stats().Records)
	}
}
