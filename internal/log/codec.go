package log

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"sort"
	"time"
)

// A record is stored as one frame:
//
//	payload length  uint32   bytes that follow the checksum
//	checksum        uint32   CRC-32C of the payload
//	payload:
//	  offset        uint64
//	  timestamp     int64    nanoseconds since the Unix epoch
//	  batch left    uint32   records of the same batch still to come
//	  key           uvarint length + bytes
//	  headers       uvarint count, then for each one, sorted by name:
//	                uvarint length + name, uvarint length + value
//	  value         the rest of the payload
//
// All integers are big-endian.
const (
	frameHeaderSize  = 8
	fixedPayloadSize = 8 + 8 + 4
	maxPayloadBytes  = 1 << 30
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// errShortFrame reports that the buffer ends before the frame does.
var errShortFrame = errors.New("short frame")

func uvarintLen(x uint64) int {
	n := 1
	for x >= 0x80 {
		x >>= 7
		n++
	}
	return n
}

// payloadSize is the size that counts against Config.MaxRecordBytes: the
// bytes the caller chose, without framing.
func payloadSize(rec *Record) int {
	n := len(rec.Key) + len(rec.Value)
	for k, v := range rec.Headers {
		n += len(k) + len(v)
	}
	return n
}

// encodedSize is the size of the frame that appendFrame writes for rec.
func encodedSize(rec *Record) int {
	n := frameHeaderSize + fixedPayloadSize
	n += uvarintLen(uint64(len(rec.Key))) + len(rec.Key)
	n += uvarintLen(uint64(len(rec.Headers)))
	for k, v := range rec.Headers {
		n += uvarintLen(uint64(len(k))) + len(k) + uvarintLen(uint64(len(v))) + len(v)
	}
	return n + len(rec.Value)
}

func appendFrame(dst []byte, rec *Record, batchLeft uint32) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0)
	dst = binary.BigEndian.AppendUint64(dst, rec.Offset)
	dst = binary.BigEndian.AppendUint64(dst, uint64(rec.Timestamp.UnixNano()))
	dst = binary.BigEndian.AppendUint32(dst, batchLeft)
	dst = binary.AppendUvarint(dst, uint64(len(rec.Key)))
	dst = append(dst, rec.Key...)
	dst = binary.AppendUvarint(dst, uint64(len(rec.Headers)))
	if len(rec.Headers) > 0 {
		names := make([]string, 0, len(rec.Headers))
		for name := range rec.Headers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := rec.Headers[name]
			dst = binary.AppendUvarint(dst, uint64(len(name)))
			dst = append(dst, name...)
			dst = binary.AppendUvarint(dst, uint64(len(value)))
			dst = append(dst, value...)
		}
	}
	dst = append(dst, rec.Value...)

	payload := dst[start+frameHeaderSize:]
	binary.BigEndian.PutUint32(dst[start:], uint32(len(payload)))
	binary.BigEndian.PutUint32(dst[start+4:], crc32.Checksum(payload, crcTable))
	return dst
}

// decodeFrame reads the frame at the start of buf. It returns the record, the
// number of records of its batch that follow it, and the size of the frame.
// The record does not keep a reference to buf.
func decodeFrame(buf []byte) (rec Record, batchLeft uint32, size int, err error) {
	if len(buf) < frameHeaderSize {
		return Record{}, 0, 0, errShortFrame
	}
	payloadLen := int64(binary.BigEndian.Uint32(buf))
	if payloadLen < fixedPayloadSize || payloadLen > maxPayloadBytes {
		return Record{}, 0, 0, ErrCorrupt
	}
	size = frameHeaderSize + int(payloadLen)
	if len(buf) < size {
		return Record{}, 0, 0, errShortFrame
	}
	payload := buf[frameHeaderSize:size]
	if crc32.Checksum(payload, crcTable) != binary.BigEndian.Uint32(buf[4:]) {
		return Record{}, 0, 0, ErrCorrupt
	}

	rec.Offset = binary.BigEndian.Uint64(payload)
	rec.Timestamp = time.Unix(0, int64(binary.BigEndian.Uint64(payload[8:]))).UTC()
	batchLeft = binary.BigEndian.Uint32(payload[16:])
	rest := payload[fixedPayloadSize:]

	key, rest, ok := readChunk(rest)
	if !ok {
		return Record{}, 0, 0, ErrCorrupt
	}
	rec.Key = string(key)

	headers, n := binary.Uvarint(rest)
	if n <= 0 || headers > uint64(len(rest)) {
		return Record{}, 0, 0, ErrCorrupt
	}
	rest = rest[n:]
	if headers > 0 {
		rec.Headers = make(map[string]string, headers)
		for ; headers > 0; headers-- {
			var name, value []byte
			if name, rest, ok = readChunk(rest); !ok {
				return Record{}, 0, 0, ErrCorrupt
			}
			if value, rest, ok = readChunk(rest); !ok {
				return Record{}, 0, 0, ErrCorrupt
			}
			rec.Headers[string(name)] = string(value)
		}
	}

	rec.Value = append([]byte{}, rest...)
	return rec, batchLeft, size, nil
}

// readChunk reads a uvarint length followed by that many bytes.
func readChunk(buf []byte) (chunk, rest []byte, ok bool) {
	length, n := binary.Uvarint(buf)
	if n <= 0 || length > uint64(len(buf)-n) {
		return nil, nil, false
	}
	end := n + int(length)
	return buf[n:end], buf[end:], true
}
