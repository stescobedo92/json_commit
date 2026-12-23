package log

// Compact rewrites every segment so that a key keeps only its newest record.
// Older records stay at their offsets with an empty value and HeaderSuperseded
// set, which a range read skips. Records without a key are left as they are.
// It returns how many records were reduced.
func (l *Log) Compact() (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrClosed
	}
	if err := l.ensureKeysLocked(); err != nil {
		return 0, err
	}
	reduced := 0
	for _, seg := range l.segments {
		n, err := l.compactSegmentLocked(seg)
		reduced += n
		if err != nil {
			return reduced, err
		}
	}
	return reduced, nil
}

func (l *Log) compactSegmentLocked(seg segment) (int, error) {
	x := seg.idx()
	if x.next() <= l.start || x.base >= x.next() {
		return 0, nil
	}
	from := max(x.base, l.start)
	n := int(x.next() - from)
	if n == 0 {
		return 0, nil
	}
	recs, err := seg.read(from, n)
	if err != nil {
		return 0, err
	}
	changed := 0
	for i := range recs {
		if recs[i].Key == "" || superseded(&recs[i]) {
			continue
		}
		latest, ok := l.keys[recs[i].Key]
		if !ok || latest == recs[i].Offset || latest < l.start {
			continue
		}
		recs[i] = markSuperseded(recs[i])
		changed++
	}
	if changed == 0 {
		return 0, nil
	}
	// Records below start are already trimmed from a memory segment. A file
	// segment still holds them, and rewriting has to keep those bytes: read
	// from the base when the segment starts before the readable range.
	if from > x.base {
		prefix, err := seg.read(x.base, int(from-x.base))
		if err != nil {
			return 0, err
		}
		recs = append(prefix, recs...)
	}
	if err := seg.rewrite(recs); err != nil {
		return 0, err
	}
	return changed, nil
}

func markSuperseded(rec Record) Record {
	headers := make(map[string]string, len(rec.Headers)+1)
	for k, v := range rec.Headers {
		headers[k] = v
	}
	headers[HeaderSuperseded] = "1"
	rec.Headers = headers
	rec.Value = nil
	return rec
}
