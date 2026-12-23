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

// HeaderSuperseded marks a record that compaction replaced with a newer one
// for the same key. Its offset stays, so a reader can still address it, and
// a range read skips it.
const HeaderSuperseded = "json_commit.superseded"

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
	// ErrConditionNotMet means an append asked for a state the log no longer
	// has: the next offset moved, or the latest record of a key did.
	ErrConditionNotMet = errors.New("the log changed since it was read")
)

// Condition restricts an append. The zero value appends unconditionally.
//
// The check and the append happen together, so two callers that expect the
// same state cannot both succeed.
type Condition struct {
	// ExpectedOffset, when set, requires the appended records to start at
	// this offset.
	ExpectedOffset *uint64
	// KeyChecked compares the latest readable record of Key with KeyOffset.
	// KeyAbsent requires that Key has no readable record.
	KeyChecked bool
	Key        string
	KeyAbsent  bool
	KeyOffset  uint64
}
