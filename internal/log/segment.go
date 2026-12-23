package log

import "sort"

// A segment holds a run of consecutive records. A log on disk is a list of
// segments, one file each; a log in memory has a single segment.
type segment interface {
	idx() *segIndex
	// append stores the records after the last one, and with sync it also
	// forces them to stable storage. It stores all of them or none: after an
	// error the segment is as it was.
	append(recs []Record, sync bool) error
	// read returns n records starting at offset from. They must all be in the
	// segment.
	read(from uint64, n int) ([]Record, error)
	// trim lets go of the records below start, if the segment can do it
	// without rewriting itself.
	trim(start uint64)
	sync() error
	// seal is called once, when the segment stops receiving records.
	seal() error
	close() error
	// remove closes the segment and deletes what it stored.
	remove() error
	// rewrite replaces the stored records, keeping each record's offset.
	rewrite(recs []Record) error
}

type indexEntry struct {
	pos int64 // where the frame starts inside the segment
	ts  int64 // timestamp of the record, nanoseconds since the Unix epoch
}

// segIndex locates every record of a segment. Positions are byte positions:
// the record at offset base+i occupies [entries[i].pos, entries[i+1].pos).
type segIndex struct {
	base    uint64 // offset of entries[0]
	entries []indexEntry
	end     int64 // position after the last frame
	// span is the number of records when entries is only a sample of them.
	// Zero means entries holds every record.
	span uint64
	// locate returns the file position of an offset when entries is a sample.
	locate func(uint64) int64
	// findTime returns the offset of the first record at ts or later when
	// entries is a sample.
	findTime func(int64) uint64
}

func (x *segIndex) idx() *segIndex { return x }

// next is the offset after the last record of the segment.
func (x *segIndex) next() uint64 {
	if x.span > 0 {
		return x.base + x.span
	}
	return x.base + uint64(len(x.entries))
}

// posOf is the position of the record at off, or the end of the segment when
// off is past the last record.
func (x *segIndex) posOf(off uint64) int64 {
	if x.locate != nil {
		return x.locate(off)
	}
	if off >= x.next() {
		return x.end
	}
	if off < x.base {
		off = x.base
	}
	return x.entries[off-x.base].pos
}

func (x *segIndex) add(size int, ts int64) {
	x.entries = append(x.entries, indexEntry{pos: x.end, ts: ts})
	x.end += int64(size)
}

// searchTime returns the offset of the first record whose timestamp is ts or
// later, or next() when there is none. Timestamps never decrease.
func (x *segIndex) searchTime(ts int64) uint64 {
	if x.findTime != nil {
		return x.findTime(ts)
	}
	i := sort.Search(len(x.entries), func(i int) bool { return x.entries[i].ts >= ts })
	return x.base + uint64(i)
}

// fit returns how many of the n records that start at from take up to budget
// bytes.
func (x *segIndex) fit(from uint64, n int, budget int64) int {
	start := x.posOf(from)
	return sort.Search(n, func(i int) bool {
		return x.posOf(from+uint64(i)+1)-start > budget
	})
}

// memSegment keeps its records in memory.
type memSegment struct {
	segIndex
	recs []Record
}

func newMemSegment(base uint64, capacity uint64) *memSegment {
	s := &memSegment{segIndex: segIndex{base: base}}
	if capacity > 0 {
		s.recs = make([]Record, 0, capacity)
		s.entries = make([]indexEntry, 0, capacity)
	}
	return s
}

func (s *memSegment) append(recs []Record, _ bool) error {
	for i := range recs {
		s.add(encodedSize(&recs[i]), recs[i].Timestamp.UnixNano())
	}
	s.recs = append(s.recs, recs...)
	return nil
}

func (s *memSegment) read(from uint64, n int) ([]Record, error) {
	i := int(from - s.base)
	out := make([]Record, n)
	copy(out, s.recs[i:i+n])
	return out, nil
}

func (s *memSegment) rewrite(recs []Record) error {
	s.entries = nil
	s.end = 0
	s.recs = make([]Record, len(recs))
	copy(s.recs, recs)
	for i := range s.recs {
		s.add(encodedSize(&s.recs[i]), s.recs[i].Timestamp.UnixNano())
	}
	return nil
}

func (s *memSegment) trim(start uint64) {
	if start <= s.base {
		return
	}
	k := len(s.recs)
	if start < s.next() {
		k = int(start - s.base)
	}
	clear(s.recs[:k]) // let the garbage collector take the values
	s.recs = s.recs[k:]
	s.entries = s.entries[k:]
	s.base += uint64(k)
}

func (s *memSegment) sync() error   { return nil }
func (s *memSegment) seal() error   { return nil }
func (s *memSegment) close() error  { return nil }
func (s *memSegment) remove() error { return nil }
