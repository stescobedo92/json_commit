package log

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/stescobedo92/json_commit/internal/fsutil"
)

const (
	logSuffix      = ".log"
	indexSuffix    = ".index"
	indexEntrySize = 16
	// maxScratchBytes caps the encoding buffer a segment keeps between
	// appends.
	maxScratchBytes = 1 << 20
)

// fileSegment stores its records in an append-only file, named after the
// offset of its first record. Once the segment is sealed, its index is saved
// next to it so that the next start does not have to read the whole file.
type fileSegment struct {
	segIndex
	path     string
	f        segmentFile
	closed   bool
	scratch  []byte
	stride   int
	compress bool
	checkOff []uint64
	posCache map[uint64]int64
}

// memFile is a sealed segment kept in memory after it was read back from gzip.
type memFile struct{ b []byte }

func (m memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.b)) {
		return 0, io.EOF
	}
	n := copy(p, m.b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (memFile) WriteAt([]byte, int64) (int, error) { return 0, errors.New("sealed segment") }
func (memFile) Sync() error                        { return nil }
func (memFile) Truncate(int64) error               { return errors.New("sealed segment") }
func (memFile) Close() error                       { return nil }

// segmentFile is what a segment needs from its file.
type segmentFile interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Truncate(size int64) error
	Close() error
}

// removeFile deletes a file. It is a variable so that a test can stand in
// for a file that another program keeps open.
var removeFile = os.Remove

func segmentName(base uint64) string { return fmt.Sprintf("%020d%s", base, logSuffix) }

func indexPathFor(logPath string) string {
	logPath = strings.TrimSuffix(logPath, ".gz")
	return strings.TrimSuffix(logPath, logSuffix) + indexSuffix
}

func createFileSegment(dir string, base uint64, stride int, compress bool) (*fileSegment, error) {
	path := filepath.Join(dir, segmentName(base))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	// Without this, a power failure could take the new file away together
	// with the records synced into it.
	if err := fsutil.SyncDir(dir); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return &fileSegment{segIndex: segIndex{base: base}, path: path, f: f, stride: stride, compress: compress}, nil
}

// openFileSegment opens an existing segment.
//
// The active segment, the last one of the log, is read from start to end: a
// crash may have left a half-written record or batch at its end, which is cut
// off. dropped is the number of bytes removed that way.
//
// Any other segment was sealed before the next one was created, so it is
// complete: its index file is used when it matches the segment, and rebuilt
// from the segment otherwise.
func openFileSegment(path string, base uint64, active bool, stride int, compress bool) (seg *fileSegment, dropped int64, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := info.Size()
	var stored segmentFile = f
	if strings.HasSuffix(path, ".gz") {
		plain, gerr := readGzip(f)
		if gerr != nil {
			return nil, 0, gerr
		}
		f.Close()
		stored = memFile{b: plain}
		size = int64(len(plain))
	}
	seg = &fileSegment{segIndex: segIndex{base: base}, path: path, f: stored, stride: stride, compress: compress}

	if !active {
		if entries, ok := loadIndex(indexPathFor(path), stored, base, size); ok {
			seg.entries, seg.end = entries, size
			seg.finishSealed()
			return seg, 0, nil
		}
	}

	entries, end, err := scanSegment(stored, base, size)
	if err != nil {
		return nil, 0, err
	}
	seg.entries, seg.end = entries, end
	if end < size {
		if !active {
			return nil, 0, fmt.Errorf("%w: invalid data at byte %d of %s", ErrCorrupt, end, path)
		}
		if err := stored.Truncate(end); err != nil {
			return nil, 0, err
		}
		if err := stored.Sync(); err != nil {
			return nil, 0, err
		}
		dropped = size - end
	}
	if !active {
		if err := writeIndex(indexPathFor(path), entries); err != nil {
			return nil, 0, err
		}
		seg.finishSealed()
	}
	return seg, dropped, nil
}

// scanSegment reads the frames of a segment file in order and stops at the
// first one that is incomplete or invalid. It returns the index of the valid
// frames and the position where they end. A batch that is not complete is
// left out as a whole.
func scanSegment(f io.ReaderAt, base uint64, size int64) ([]indexEntry, int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 1<<20)
	var (
		entries    []indexEntry
		pos        int64
		header     [frameHeaderSize]byte
		payload    []byte
		batchLeft  uint32 // records the batch being read still expects
		batchStart int    // index of the first entry of that batch
		batchPos   int64  // position of its first frame
	)
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, 0, err
		}
		payloadLen := int64(binary.BigEndian.Uint32(header[:4]))
		if payloadLen < fixedPayloadSize || payloadLen > maxPayloadBytes || pos+frameHeaderSize+payloadLen > size {
			break
		}
		if int64(cap(payload)) < payloadLen {
			payload = make([]byte, payloadLen)
		}
		payload = payload[:payloadLen]
		if _, err := io.ReadFull(r, payload); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, 0, err
		}
		if crc32.Checksum(payload, crcTable) != binary.BigEndian.Uint32(header[4:]) {
			break
		}
		if binary.BigEndian.Uint64(payload) != base+uint64(len(entries)) {
			break
		}
		left := binary.BigEndian.Uint32(payload[16:])
		if batchLeft == 0 {
			batchStart, batchPos = len(entries), pos
		} else if left != batchLeft-1 {
			break
		}
		batchLeft = left
		entries = append(entries, indexEntry{pos: pos, ts: int64(binary.BigEndian.Uint64(payload[8:]))})
		pos += frameHeaderSize + payloadLen
	}
	if batchLeft != 0 {
		entries, pos = entries[:batchStart], batchPos
	}
	return entries, pos, nil
}

// loadIndex reads the index file of a sealed segment. It reports false when
// the file is missing or does not describe the segment, in which case the
// index has to be rebuilt.
func loadIndex(path string, f io.ReaderAt, base uint64, size int64) ([]indexEntry, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data)%indexEntrySize != 0 {
		return nil, false
	}
	entries := make([]indexEntry, len(data)/indexEntrySize)
	prev := int64(-1)
	for i := range entries {
		chunk := data[i*indexEntrySize:]
		pos := int64(binary.BigEndian.Uint64(chunk))
		if pos <= prev {
			return nil, false
		}
		prev = pos
		entries[i] = indexEntry{pos: pos, ts: int64(binary.BigEndian.Uint64(chunk[8:]))}
	}
	if entries[0].pos != 0 {
		return nil, false
	}

	// The last frame has to end where the file ends and hold the last offset.
	last := entries[len(entries)-1].pos
	var head [frameHeaderSize + 8]byte
	if last+int64(len(head)) > size {
		return nil, false
	}
	if _, err := f.ReadAt(head[:], last); err != nil {
		return nil, false
	}
	if last+frameHeaderSize+int64(binary.BigEndian.Uint32(head[:4])) != size {
		return nil, false
	}
	if binary.BigEndian.Uint64(head[frameHeaderSize:]) != base+uint64(len(entries)-1) {
		return nil, false
	}
	return entries, true
}

func writeIndex(path string, entries []indexEntry) error {
	data := make([]byte, 0, len(entries)*indexEntrySize)
	for _, e := range entries {
		data = binary.BigEndian.AppendUint64(data, uint64(e.pos))
		data = binary.BigEndian.AppendUint64(data, uint64(e.ts))
	}
	return fsutil.WriteFileAtomic(path, data)
}

func (s *fileSegment) append(recs []Record, sync bool) error {
	buf := s.scratch[:0]
	known := len(s.entries)
	for i := range recs {
		s.entries = append(s.entries, indexEntry{pos: s.end + int64(len(buf)), ts: recs[i].Timestamp.UnixNano()})
		buf = appendFrame(buf, &recs[i], uint32(len(recs)-1-i))
	}
	if cap(buf) <= maxScratchBytes {
		s.scratch = buf
	}
	_, err := s.f.WriteAt(buf, s.end)
	if err == nil && sync {
		err = s.f.Sync()
	}
	if err != nil {
		// The caller is told that the append failed and may try again, so
		// nothing of this attempt can stay: cut off what reached the file.
		s.entries = s.entries[:known]
		if terr := s.f.Truncate(s.end); terr != nil {
			return errors.Join(err, terr)
		}
		return err
	}
	s.end += int64(len(buf))
	return nil
}

func (s *fileSegment) read(from uint64, n int) ([]Record, error) {
	start, stop := s.posOf(from), s.posOf(from+uint64(n))
	buf := make([]byte, stop-start)
	if _, err := s.f.ReadAt(buf, start); err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	out := make([]Record, 0, n)
	for len(buf) > 0 {
		rec, _, size, err := decodeFrame(buf)
		if err != nil || rec.Offset != from+uint64(len(out)) {
			return nil, fmt.Errorf("%w: record %d of %s", ErrCorrupt, from+uint64(len(out)), s.path)
		}
		out = append(out, rec)
		buf = buf[size:]
	}
	if len(out) != n {
		return nil, fmt.Errorf("%w: %s holds %d records where %d were expected", ErrCorrupt, s.path, len(out), n)
	}
	return out, nil
}

func (s *fileSegment) trim(uint64) {}

func (s *fileSegment) sync() error { return s.f.Sync() }

func (s *fileSegment) seal() error {
	if err := s.f.Sync(); err != nil {
		return err
	}
	if err := writeIndex(indexPathFor(s.path), s.entries); err != nil {
		return err
	}
	if s.compress {
		if err := s.compressPlain(); err != nil {
			return err
		}
	}
	s.finishSealed()
	return nil
}

// finishSealed samples the index of a segment that will not be appended to.
func (s *fileSegment) finishSealed() {
	if s.stride <= 1 || len(s.entries) <= 2 {
		return
	}
	span := uint64(len(s.entries))
	checks := make([]indexEntry, 0, span/uint64(s.stride)+2)
	offs := make([]uint64, 0, cap(checks))
	for i := 0; i < len(s.entries); i += s.stride {
		checks = append(checks, s.entries[i])
		offs = append(offs, s.base+uint64(i))
	}
	last := len(s.entries) - 1
	if offs[len(offs)-1] != s.base+uint64(last) {
		checks = append(checks, s.entries[last])
		offs = append(offs, s.base+uint64(last))
	}
	s.entries = checks
	s.checkOff = offs
	s.span = span
	s.posCache = map[uint64]int64{}
	s.locate = s.locatePos
	s.findTime = s.locateTime
}

func (s *fileSegment) locatePos(off uint64) int64 {
	if off >= s.next() {
		return s.end
	}
	if off < s.base {
		off = s.base
	}
	if p, ok := s.posCache[off]; ok {
		return p
	}
	i := sort.Search(len(s.checkOff), func(i int) bool { return s.checkOff[i] > off }) - 1
	if i < 0 {
		i = 0
	}
	if s.checkOff[i] == off {
		return s.entries[i].pos
	}
	pos := s.scanTo(s.entries[i].pos, s.checkOff[i], off)
	s.posCache[off] = pos
	return pos
}

func (s *fileSegment) locateTime(ts int64) uint64 {
	i := 0
	for i+1 < len(s.entries) && s.entries[i+1].ts < ts {
		i++
	}
	pos := s.entries[i].pos
	cur := s.checkOff[i]
	for cur < s.next() {
		rec, _, size, err := readFrameAt(s.f, pos)
		if err != nil {
			return s.next()
		}
		if rec.Timestamp.UnixNano() >= ts {
			return cur
		}
		pos += int64(size)
		cur++
	}
	return s.next()
}

// scanTo walks frames from pos, whose record offset is cur, until off.
func (s *fileSegment) scanTo(pos int64, cur, off uint64) int64 {
	for cur < off && cur < s.next() {
		_, _, size, err := readFrameAt(s.f, pos)
		if err != nil || size == 0 {
			return s.end
		}
		pos += int64(size)
		cur++
	}
	return pos
}

func readFrameAt(f io.ReaderAt, pos int64) (Record, uint32, int, error) {
	var head [frameHeaderSize]byte
	if _, err := f.ReadAt(head[:], pos); err != nil {
		return Record{}, 0, 0, err
	}
	payloadLen := binary.BigEndian.Uint32(head[:4])
	buf := make([]byte, frameHeaderSize+payloadLen)
	if _, err := f.ReadAt(buf, pos); err != nil {
		return Record{}, 0, 0, err
	}
	return decodeFrame(buf)
}

func (s *fileSegment) compressPlain() error {
	raw := make([]byte, s.end)
	if _, err := s.f.ReadAt(raw, 0); err != nil {
		return err
	}
	gzPath := s.path + ".gz"
	out, err := os.OpenFile(gzPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, err = zw.Write(raw)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(gzPath)
		return err
	}
	if err := s.f.Close(); err != nil {
		return err
	}
	if err := os.Remove(s.path); err != nil {
		return err
	}
	s.path = gzPath
	s.f = memFile{b: raw}
	return fsutil.SyncDir(filepath.Dir(s.path))
}

func readGzip(r io.Reader) ([]byte, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

func (s *fileSegment) close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return s.f.Close()
}

// remove deletes the files of the segment. It can be called again when it
// fails: the segment stays whole on disk until its records are gone.
// rewrite stores recs in place of the segment. Offsets are kept. The segment
// must not be appended to while this runs; the log holds its lock.
func (s *fileSegment) rewrite(recs []Record) error {
	plain := strings.TrimSuffix(s.path, ".gz")
	tmp := plain + ".rewrite"
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	var buf []byte
	entries := make([]indexEntry, 0, len(recs))
	var end int64
	for i := range recs {
		entries = append(entries, indexEntry{pos: end, ts: recs[i].Timestamp.UnixNano()})
		buf = appendFrame(buf, &recs[i], 0)
		end = int64(len(buf))
	}
	_, err = f.Write(buf)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := s.f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	// Windows refuses to rename onto a file that still exists.
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.Remove(tmp)
		return err
	}
	if plain != s.path {
		os.Remove(plain)
	}
	if err := os.Rename(tmp, plain); err != nil {
		return err
	}
	nf, err := os.OpenFile(plain, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	s.f = nf
	s.path = plain
	s.entries = entries
	s.end = end
	s.span = 0
	s.locate = nil
	s.findTime = nil
	s.checkOff = nil
	s.closed = false
	if err := writeIndex(indexPathFor(s.path), entries); err != nil {
		return err
	}
	if s.compress {
		if err := s.compressPlain(); err != nil {
			return err
		}
	}
	s.finishSealed()
	return fsutil.SyncDir(filepath.Dir(plain))
}

func (s *fileSegment) remove() error {
	s.close()
	if err := removeFile(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(indexPathFor(s.path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
