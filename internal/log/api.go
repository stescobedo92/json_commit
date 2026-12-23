package log

import (
	"errors"
	"time"
)

// Record is one entry of the log.
//
// Offset and Timestamp are assigned by the log when the record is appended.
// A Timestamp set by the caller is kept when it lies in the past, which is
// how an import preserves the original times. It is raised to the timestamp
// of the previous record when it is earlier than that: timestamps never go
// backwards.
type Record struct {
	Offset    uint64            `json:"offset"`
	Timestamp time.Time         `json:"timestamp"`
	Key       string            `json:"key,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Value     []byte            `json:"value"`
}

// MaxRecordBytesLimit is the highest value Config.MaxRecordBytes can take.
// It keeps every record, with its framing, within the size the log accepts
// when it reads a segment back.
const MaxRecordBytesLimit = 256 << 20

var (
	ErrOffsetNotFound = errors.New("offset not found")
	ErrRecordTooLarge = errors.New("record too large")
	ErrEmptyBatch     = errors.New("batch is empty")
	ErrClosed         = errors.New("log is closed")
	ErrCorrupt        = errors.New("log data is corrupt")
)
