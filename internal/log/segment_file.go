package log

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	path    string
	f       segmentFile
	closed  bool
	scratch []byte
}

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
	return strings.TrimSuffix(logPath, logSuffix) + indexSuffix
}

func createFileSegment(dir string, base uint64) (*fileSegment, error) {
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
	return &fileSegment{segIndex: segIndex{base: base}, path: path, f: f}, nil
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
func openFileSegment(path string, base uint64, active bool) (seg *fileSegment, dropped int64, err error) {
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
	seg = &fileSegment{segIndex: segIndex{base: base}, path: path, f: f}

	if !active {
		if entries, ok := loadIndex(indexPathFor(path), f, base, size); ok {
			seg.entries, seg.end = entries, size
			return seg, 0, nil
		}
	}

	entries, end, err := scanSegment(f, base, size)
	if err != nil {
		return nil, 0, err
	}
	seg.entries, seg.end = entries, end
	if end < size {
		if !active {
			return nil, 0, fmt.Errorf("%w: invalid data at byte %d of %s", ErrCorrupt, end, path)
		}
		if err := f.Truncate(end); err != nil {
			return nil, 0, err
		}
		if err := f.Sync(); err != nil {
			return nil, 0, err
		}
		dropped = size - end
	}
	if !active {
		if err := writeIndex(indexPathFor(path), entries); err != nil {
			return nil, 0, err
		}
	}
	return seg, dropped, nil
}

// scanSegment reads the frames of a segment file in order and stops at the
// first one that is incomplete or invalid. It returns the index of the valid
// frames and the position where they end. A batch that is not complete is
// left out as a whole.
func scanSegment(f *os.File, base uint64, size int64) ([]indexEntry, int64, error) {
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
func loadIndex(path string, f *os.File, base uint64, size int64) ([]indexEntry, bool) {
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
	return writeIndex(indexPathFor(s.path), s.entries)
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
