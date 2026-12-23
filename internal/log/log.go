package log

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stescobedo92/json_commit/internal/fsutil"
)

const (
	defaultSegmentMaxBytes = 64 << 20
	defaultMaxRecordBytes  = 1 << 20
	metaFile               = "meta.json"
)

var unixEpoch = time.Unix(0, 0)

// Retention says how much of the log is kept. A zero field sets no limit.
// Records that exceed a limit are removed starting with the oldest.
type Retention struct {
	MaxRecords uint64
	// MaxBytes limits the size of the stored records. The newest record is
	// kept even when it is larger than the limit.
	MaxBytes int64
	MaxAge   time.Duration
}

type Config struct {
	// Dir is the directory that stores the log. When it is empty the log
	// lives in memory and is lost when the process ends.
	Dir string
	// InitialCapacity reserves room for this many records of a log in memory.
	InitialCapacity uint64
	// SegmentMaxBytes is the size at which a log on disk starts a new file.
	// Zero means 64 MiB.
	SegmentMaxBytes int64
	// MaxRecordBytes limits the key, the headers and the value of a record,
	// added together. Zero means 1 MiB.
	MaxRecordBytes int
	Retention      Retention
	// SyncOnAppend makes Append return only after the records are on stable
	// storage. Without it, call Sync from time to time.
	SyncOnAppend bool
	// Now is the clock of the log. Nil means time.Now.
	Now func() time.Time
	// Logger receives the warnings of the log. Nil discards them.
	Logger *slog.Logger
	// IndexStride is how many records share one in-memory index entry of a
	// sealed segment. Zero and one keep an entry per record.
	IndexStride int
	// CompressSealed gzips a segment once it will receive no more records.
	// The segment that is still appended to stays plain.
	CompressSealed bool
}

// Stats describes the records the log holds.
type Stats struct {
	LowestOffset uint64
	// NextOffset is the offset the next record will get.
	NextOffset uint64
	Records    uint64
	Bytes      int64
	Segments   int
	// FirstTimestamp and LastTimestamp are zero when the log has no records.
	FirstTimestamp time.Time
	LastTimestamp  time.Time
}

// Log is an append-only sequence of records. Every record gets an offset one
// higher than the previous one; an offset is never used twice, not even after
// its record has been removed.
//
// A Log is safe for concurrent use.
type Log struct {
	mu       sync.RWMutex
	cfg      Config
	segments []segment // by offset; the last one receives the appends
	// start is the lowest offset that can be read. The first segment may
	// still hold older records, until the whole segment is removed.
	start      uint64
	savedStart uint64        // the value of start in the meta file
	lastTS     int64         // timestamp of the newest record ever appended
	notify     chan struct{} // closed, and replaced, on every append
	closed     bool
	dirty      atomic.Bool // appends not yet synced
	// stuck and stuckBase remember the segment that could not be deleted,
	// so that the warning about it is logged once.
	stuck     bool
	stuckBase uint64
	// keys is the latest readable offset of every non-empty key. It stays
	// nil until an append asks for it, and is then filled from the records
	// the log still holds.
	keys map[string]uint64
}

// NewLog opens the log stored in config.Dir, creating it when it does not
// exist, or creates a log in memory when config.Dir is empty.
func NewLog(config Config) (*Log, error) {
	if config.SegmentMaxBytes <= 0 {
		config.SegmentMaxBytes = defaultSegmentMaxBytes
	}
	if config.MaxRecordBytes <= 0 {
		config.MaxRecordBytes = defaultMaxRecordBytes
	}
	if config.MaxRecordBytes > MaxRecordBytesLimit {
		return nil, fmt.Errorf("the record size limit of %d bytes is above the maximum of %d", config.MaxRecordBytes, MaxRecordBytesLimit)
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	l := &Log{cfg: config, notify: make(chan struct{}), lastTS: math.MinInt64}
	if config.Dir == "" {
		l.segments = []segment{newMemSegment(0, config.InitialCapacity)}
		return l, nil
	}
	if err := l.load(); err != nil {
		return nil, err
	}
	l.enforceRetentionLocked()
	return l, nil
}

func (l *Log) load() (err error) {
	dir := l.cfg.Dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := fsutil.SyncDir(filepath.Dir(dir)); err != nil {
		return err
	}
	start, err := loadMeta(dir)
	if err != nil {
		return err
	}
	bases, err := segmentBases(dir)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			for _, s := range l.segments {
				s.close()
			}
			l.segments = nil
		}
	}()

	for i, base := range bases {
		path := filepath.Join(dir, segmentName(base))
		if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
			path += ".gz"
		}
		seg, dropped, err := openFileSegment(path, base, i == len(bases)-1, l.cfg.IndexStride, l.cfg.CompressSealed)
		if err != nil {
			return fmt.Errorf("open segment %s: %w", path, err)
		}
		if n := len(l.segments); n > 0 && l.segments[n-1].idx().next() != base {
			seg.close()
			return fmt.Errorf("%w: %s does not continue the previous segment, which ends at offset %d",
				ErrCorrupt, path, l.segments[n-1].idx().next())
		}
		if dropped > 0 {
			l.cfg.Logger.Warn("removed an incomplete write from the end of the log", "file", path, "bytes", dropped)
		}
		l.segments = append(l.segments, seg)
	}
	if len(l.segments) == 0 {
		seg, err := createFileSegment(dir, start, l.cfg.IndexStride, l.cfg.CompressSealed)
		if err != nil {
			return err
		}
		l.segments = append(l.segments, seg)
	}

	l.savedStart = start
	l.start = min(max(start, l.segments[0].idx().base), l.nextLocked())
	// A saved start past the end of the log means that the newest records
	// were lost, which can happen when appends are not synced. Correct it
	// now: left as it is, it would hide the records appended from here on
	// the next time the log is opened.
	if err := l.saveMetaLocked(); err != nil {
		return err
	}
	for i := len(l.segments) - 1; i >= 0; i-- {
		if entries := l.segments[i].idx().entries; len(entries) > 0 {
			l.lastTS = entries[len(entries)-1].ts
			break
		}
	}
	return nil
}

// segmentBases lists the first offset of every segment file in dir, in
// order, and removes files left behind by an interrupted write.
func segmentBases(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var bases []uint64
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name()] = true
	}
	for name := range names {
		switch {
		case strings.HasSuffix(name, ".tmp"):
			os.Remove(filepath.Join(dir, name))
		case strings.HasSuffix(name, indexSuffix):
			plain := strings.TrimSuffix(name, indexSuffix) + logSuffix
			if !names[plain] && !names[plain+".gz"] {
				os.Remove(filepath.Join(dir, name))
			}
		case strings.HasSuffix(name, ".log.gz"):
			if names[strings.TrimSuffix(name, ".gz")] {
				os.Remove(filepath.Join(dir, name))
				break
			}
			base, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), logSuffix), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: unexpected file %s", ErrCorrupt, filepath.Join(dir, name))
			}
			bases = append(bases, base)
		case strings.HasSuffix(name, logSuffix):
			base, err := strconv.ParseUint(strings.TrimSuffix(name, logSuffix), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: unexpected file %s", ErrCorrupt, filepath.Join(dir, name))
			}
			bases = append(bases, base)
		}
	}
	sort.Slice(bases, func(i, j int) bool { return bases[i] < bases[j] })
	return bases, nil
}

type meta struct {
	StartOffset uint64 `json:"start_offset"`
}

func loadMeta(dir string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return 0, fmt.Errorf("%w: %s: %v", ErrCorrupt, filepath.Join(dir, metaFile), err)
	}
	return m.StartOffset, nil
}

// saveMetaLocked records the lowest offset on disk. Removals made by the
// retention limits are not recorded one by one, because the limits are
// applied again when the log is opened; a call to Truncate is.
func (l *Log) saveMetaLocked() error {
	if l.cfg.Dir == "" || l.start == l.savedStart {
		return nil
	}
	data, err := json.Marshal(meta{StartOffset: l.start})
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(l.cfg.Dir, metaFile), data); err != nil {
		return err
	}
	l.savedStart = l.start
	return nil
}

func (l *Log) nextLocked() uint64 {
	return l.segments[len(l.segments)-1].idx().next()
}

// segmentForLocked returns the segment that holds offset, which must be
// lower than nextLocked().
func (l *Log) segmentForLocked(offset uint64) segment {
	i := sort.Search(len(l.segments), func(i int) bool {
		return l.segments[i].idx().next() > offset
	})
	return l.segments[i]
}

// Append adds a record to the end of the log and returns its offset.
func (l *Log) Append(record Record) (uint64, error) {
	return l.AppendBatch([]Record{record})
}

// AppendBatch adds the records to the end of the log, one after another with
// no other record in between, and returns the offset of the first one. Either
// all of them are stored or none is, also when the process dies half-way.
//
// The offset and the timestamp the log assigns are written back to records.
func (l *Log) AppendBatch(records []Record) (uint64, error) {
	return l.AppendWhen(records, Condition{})
}

// AppendWhen is AppendBatch that stores the records only when cond holds.
// When it does not, nothing is written and the error is ErrConditionNotMet.
func (l *Log) AppendWhen(records []Record, cond Condition) (uint64, error) {
	if len(records) == 0 {
		return 0, ErrEmptyBatch
	}
	var batchBytes int64
	for i := range records {
		if payloadSize(&records[i]) > l.cfg.MaxRecordBytes {
			return 0, ErrRecordTooLarge
		}
		batchBytes += int64(encodedSize(&records[i]))
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrClosed
	}

	first := l.nextLocked()
	if err := l.checkConditionLocked(first, cond); err != nil {
		return 0, err
	}
	clock := l.cfg.Now()
	now := clock.UnixNano()
	lastTS := l.lastTS
	for i := range records {
		rec := &records[i]
		ts := now
		// A timestamp from the future is not kept: every later record would
		// be held at that time, and nothing would ever look old.
		if t := rec.Timestamp; t.After(unixEpoch) && t.Before(clock) {
			ts = t.UnixNano()
		}
		if ts < lastTS {
			ts = lastTS
		}
		lastTS = ts
		rec.Offset = first + uint64(i)
		rec.Timestamp = time.Unix(0, ts).UTC()
		if rec.Value == nil {
			rec.Value = []byte{}
		}
	}

	active := l.segments[len(l.segments)-1]
	if x := active.idx(); l.cfg.Dir != "" && len(x.entries) > 0 && x.end+batchBytes > l.cfg.SegmentMaxBytes {
		if err := l.rollLocked(); err != nil {
			return 0, err
		}
		active = l.segments[len(l.segments)-1]
	}
	if err := active.append(records, l.cfg.SyncOnAppend); err != nil {
		return 0, err
	}
	for i := range records {
		l.noteKeyLocked(records[i].Key, records[i].Offset)
	}
	l.lastTS = lastTS
	if !l.cfg.SyncOnAppend {
		l.dirty.Store(true)
	}

	l.enforceRetentionLocked()
	close(l.notify)
	l.notify = make(chan struct{})
	return first, nil
}

// checkConditionLocked reports whether cond still describes this log.
func (l *Log) checkConditionLocked(next uint64, cond Condition) error {
	if cond.ExpectedOffset != nil && *cond.ExpectedOffset != next {
		return ErrConditionNotMet
	}
	if !cond.KeyChecked {
		return nil
	}
	got, ok, err := l.latestKeyLocked(cond.Key)
	if err != nil {
		return err
	}
	if cond.KeyAbsent {
		if ok {
			return ErrConditionNotMet
		}
		return nil
	}
	if !ok || got != cond.KeyOffset {
		return ErrConditionNotMet
	}
	return nil
}

// latestKeyLocked is the offset of the newest readable record with key.
func (l *Log) latestKeyLocked(key string) (uint64, bool, error) {
	if err := l.ensureKeysLocked(); err != nil {
		return 0, false, err
	}
	offset, ok := l.keys[key]
	if !ok || offset < l.start {
		return 0, false, nil
	}
	return offset, true, nil
}

// ensureKeysLocked fills keys from the records that can still be read.
// Building it reads every one of them, so it waits until a caller asks.
func (l *Log) ensureKeysLocked() error {
	if l.keys != nil {
		return nil
	}
	keys := make(map[string]uint64)
	end := l.nextLocked()
	from := l.start
	for from < end {
		seg := l.segmentForLocked(from)
		left := int(seg.idx().next() - from)
		for left > 0 {
			take := left
			if take > 512 {
				take = 512
			}
			recs, err := seg.read(from, take)
			if err != nil {
				return err
			}
			if len(recs) == 0 {
				return fmt.Errorf("%w: segment %d returned no records at offset %d", ErrCorrupt, seg.idx().base, from)
			}
			for i := range recs {
				if recs[i].Key != "" {
					keys[recs[i].Key] = recs[i].Offset
				}
			}
			from += uint64(len(recs))
			left -= len(recs)
		}
	}
	l.keys = keys
	return nil
}

// noteKeyLocked records an append. It does nothing until the index exists:
// the next lookup reads this record along with the older ones.
func (l *Log) noteKeyLocked(key string, offset uint64) {
	if l.keys == nil || key == "" {
		return
	}
	l.keys[key] = offset
}

// rollLocked seals the active segment and starts a new one after it.
func (l *Log) rollLocked() error {
	active := l.segments[len(l.segments)-1]
	if err := active.seal(); err != nil {
		return err
	}
	seg, err := createFileSegment(l.cfg.Dir, active.idx().next(), l.cfg.IndexStride, l.cfg.CompressSealed)
	if err != nil {
		return err
	}
	l.segments = append(l.segments, seg)
	return nil
}

// Read returns the record at offset.
//
// The record shares memory with the log: treat it as read-only.
func (l *Log) Read(offset uint64) (Record, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		return Record{}, ErrClosed
	}
	if offset < l.start || offset >= l.nextLocked() {
		return Record{}, ErrOffsetNotFound
	}
	recs, err := l.segmentForLocked(offset).read(offset, 1)
	if err != nil {
		return Record{}, err
	}
	return recs[0], nil
}

// ReadRange returns up to limit records, starting at offset from, and the
// offset to continue from. maxBytes, when positive, limits the stored size of
// the records returned, but at least one record is returned if there is one.
//
// A from below the lowest offset starts at the lowest offset, and a from past
// the end is pulled back to the end, so next can be lower than from.
//
// The records share memory with the log: treat them as read-only.
func (l *Log) ReadRange(from uint64, limit int, maxBytes int64) (records []Record, next uint64, err error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		return nil, 0, ErrClosed
	}
	end := l.nextLocked()
	from = min(max(from, l.start), end)

	records = []Record{}
	var used int64
	for from < end && len(records) < limit {
		seg := l.segmentForLocked(from)
		x := seg.idx()
		n := min(limit-len(records), int(x.next()-from))
		if maxBytes > 0 {
			n = x.fit(from, n, maxBytes-used)
			if n == 0 {
				if len(records) > 0 {
					break
				}
				n = 1
			}
		}
		recs, err := seg.read(from, n)
		if err != nil {
			return nil, 0, err
		}
		for i := range recs {
			if superseded(&recs[i]) {
				continue
			}
			records = append(records, recs[i])
			if len(records) == limit {
				from = recs[i].Offset + 1
				return records, from, nil
			}
		}
		used += x.posOf(from+uint64(n)) - x.posOf(from)
		from += uint64(n)
		if maxBytes > 0 && used >= maxBytes {
			break
		}
	}
	return records, from, nil
}

// LowestOffset is the offset of the oldest record that can be read. When the
// log has no records, it is the offset the next record will get.
func (l *Log) LowestOffset() uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.start
}

// NextOffset is the offset the next record will get.
func (l *Log) NextOffset() uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.nextLocked()
}

func (l *Log) Stats() Stats {
	l.mu.RLock()
	defer l.mu.RUnlock()
	next := l.nextLocked()
	st := Stats{
		LowestOffset: l.start,
		NextOffset:   next,
		Records:      next - l.start,
		Segments:     len(l.segments),
	}
	for _, s := range l.segments {
		x := s.idx()
		st.Bytes += x.end - x.posOf(max(l.start, x.base))
	}
	if st.Records > 0 {
		x := l.segmentForLocked(l.start).idx()
		st.FirstTimestamp = time.Unix(0, x.entries[l.start-x.base].ts).UTC()
		st.LastTimestamp = time.Unix(0, l.lastTS).UTC()
	}
	return st
}

// OffsetForTime returns the offset of the first record whose timestamp is t
// or later. When there is none it returns NextOffset.
func (l *Log) OffsetForTime(t time.Time) uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return max(l.start, l.offsetForTimeLocked(unixNano(t)))
}

var (
	minTime = time.Unix(0, math.MinInt64)
	maxTime = time.Unix(0, math.MaxInt64)
)

// unixNano is t.UnixNano() for any time: one outside the years a count of
// nanoseconds can hold, roughly 1678 to 2262, is brought to the nearest end.
func unixNano(t time.Time) int64 {
	switch {
	case t.Before(minTime):
		return math.MinInt64
	case t.After(maxTime):
		return math.MaxInt64
	}
	return t.UnixNano()
}

func (l *Log) offsetForTimeLocked(ts int64) uint64 {
	for _, s := range l.segments {
		x := s.idx()
		if n := len(x.entries); n > 0 && x.entries[n-1].ts >= ts {
			return x.searchTime(ts)
		}
	}
	return l.nextLocked()
}

// offsetForBytesLocked returns the lowest offset from which the records up to
// the end of the log take no more than limit bytes.
func (l *Log) offsetForBytesLocked(limit int64) uint64 {
	next := l.nextLocked()
	if next == l.start {
		return l.start
	}
	remaining := limit
	for i := len(l.segments) - 1; i >= 0; i-- {
		x := l.segments[i].idx()
		lowest := max(x.base, l.start)
		size := x.end - x.posOf(lowest)
		if size <= remaining {
			if lowest == l.start {
				return l.start
			}
			remaining -= size
			continue
		}
		k := sort.Search(len(x.entries), func(j int) bool { return x.end-x.entries[j].pos <= remaining })
		// Never give up the newest record, however large it is.
		return min(x.base+uint64(k), next-1)
	}
	return l.start
}

// Latest returns the newest readable record with key.
func (l *Log) Latest(key string) (Record, bool, error) {
	if key == "" {
		return Record{}, false, nil
	}
	l.mu.Lock()
	offset, ok, err := l.latestKeyLocked(key)
	l.mu.Unlock()
	if err != nil || !ok {
		return Record{}, false, err
	}
	rec, err := l.Read(offset)
	if err != nil {
		return Record{}, false, err
	}
	return rec, true, nil
}

// SetRetention replaces the retention limits and applies them at once.
func (l *Log) SetRetention(r Retention) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.Retention = r
	if !l.closed {
		l.enforceRetentionLocked()
	}
}

func superseded(rec *Record) bool {
	return rec.Headers != nil && rec.Headers[HeaderSuperseded] == "1"
}

// EnforceRetention removes the records that exceed the retention limits. The
// limits are applied on every append; calling this from time to time removes
// records that became too old in a log that receives no appends.
func (l *Log) EnforceRetention() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.enforceRetentionLocked()
	}
}

func (l *Log) enforceRetentionLocked() {
	r := l.cfg.Retention
	next := l.nextLocked()
	start := l.start
	if r.MaxRecords > 0 && next-start > r.MaxRecords {
		start = next - r.MaxRecords
	}
	if r.MaxBytes > 0 {
		start = max(start, l.offsetForBytesLocked(r.MaxBytes))
	}
	if r.MaxAge > 0 {
		start = max(start, l.offsetForTimeLocked(l.cfg.Now().Add(-r.MaxAge).UnixNano()))
	}
	l.advanceStartLocked(start)
}

// advanceStartLocked makes start the lowest readable offset and frees the
// storage that only held older records.
func (l *Log) advanceStartLocked(start uint64) {
	if start = min(start, l.nextLocked()); start > l.start {
		l.start = start
	}
	l.reclaimLocked()
}

// reclaimLocked frees the storage that only holds records below start. It
// also runs when start has not moved, to finish what an earlier run or an
// earlier process could not.
func (l *Log) reclaimLocked() {
	for len(l.segments) > 1 && l.segments[0].idx().next() <= l.start {
		seg := l.segments[0]
		if err := seg.remove(); err != nil {
			// Leave it, and the segments after it, for the next time.
			// Deleting a later segment first would leave a hole on disk,
			// which the log refuses to load.
			if base := seg.idx().base; !l.stuck || l.stuckBase != base {
				l.stuck, l.stuckBase = true, base
				l.cfg.Logger.Warn("could not delete a segment of the log; it will be tried again", "error", err)
			}
			break
		}
		l.stuck = false
		l.segments[0] = nil
		l.segments = l.segments[1:]
	}
	l.segments[0].trim(l.start)
}

// Truncate removes every record with an offset lower than lowest.
func (l *Log) Truncate(lowest uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	l.advanceStartLocked(lowest)
	return l.saveMetaLocked()
}

// Wait blocks until the log holds a record at offset, the context ends or the
// log is closed.
func (l *Log) Wait(ctx context.Context, offset uint64) error {
	for {
		l.mu.RLock()
		closed, next, appended := l.closed, l.nextLocked(), l.notify
		l.mu.RUnlock()
		if closed {
			return ErrClosed
		}
		if next > offset {
			return nil
		}
		select {
		case <-appended:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Freeze calls fn while no append can run, after the segments have been
// synced. fn may read the files of a log that is stored on disk.
func (l *Log) Freeze(fn func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	for _, seg := range l.segments {
		if err := seg.sync(); err != nil {
			return err
		}
	}
	return fn()
}

// Sync writes the appends that are still in the buffers of the operating
// system to stable storage. It does nothing for a log in memory.
func (l *Log) Sync() error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed || !l.dirty.Swap(false) {
		return nil
	}
	return l.segments[len(l.segments)-1].sync()
}

// Persistent reports whether the log is stored on disk.
func (l *Log) Persistent() bool { return l.cfg.Dir != "" }

// Close syncs the log and releases its files. A closed log rejects every
// operation with ErrClosed.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	close(l.notify)

	errs := []error{l.segments[len(l.segments)-1].sync(), l.saveMetaLocked()}
	for _, s := range l.segments {
		errs = append(errs, s.close())
	}
	return errors.Join(errs...)
}
