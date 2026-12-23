package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

type (
	record = commitlog.Record
	// recordInput is a record as a client sends it. The offset and the
	// timestamp, if present, are ignored: the server assigns them.
	recordInput = commitlog.Record
)

// ---- shared helpers ----

// fail answers with the status that matches err.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	code, message := s.describe(r, err)
	respondWithError(w, code, message)
}

// describe returns the status and the message to answer err with. An error
// the client did not cause is logged and answered without its details, which
// may name files of the server.
func (s *Server) describe(r *http.Request, err error) (code int, message string) {
	code = statusOf(err)
	if code == http.StatusInternalServerError {
		s.logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		return code, "internal server error"
	}
	return code, err.Error()
}

func statusOf(err error) int {
	switch {
	case errors.Is(err, commitlog.ErrOffsetNotFound),
		errors.Is(err, broker.ErrTopicNotFound),
		errors.Is(err, broker.ErrGroupNotFound):
		return http.StatusNotFound
	case errors.Is(err, broker.ErrInvalidName),
		errors.Is(err, broker.ErrOffsetOutOfRange),
		errors.Is(err, commitlog.ErrEmptyBatch):
		return http.StatusBadRequest
	case errors.Is(err, broker.ErrTopicExists),
		errors.Is(err, broker.ErrDefaultTopic),
		errors.Is(err, broker.ErrTooManyTopics),
		errors.Is(err, broker.ErrTooManyGroups),
		errors.Is(err, commitlog.ErrConditionNotMet),
		errors.Is(err, broker.ErrLeaseHeld),
		errors.Is(err, broker.ErrStaleLease),
		errors.Is(err, broker.ErrNothingToNack):
		return http.StatusConflict
	case errors.Is(err, commitlog.ErrRecordTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, broker.ErrIdempotencyMismatch):
		return http.StatusUnprocessableEntity
	case errors.Is(err, commitlog.ErrClosed):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// topic returns the topic the request names, which must exist. When it
// returns false the response has been written.
func (s *Server) topic(w http.ResponseWriter, r *http.Request) (*broker.Topic, bool) {
	t, err := s.broker.Topic(r.PathValue("topic"))
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	return t, true
}

// topicForWrite is topic for requests that add records: the topic is created
// when the broker is set up to do so.
func (s *Server) topicForWrite(w http.ResponseWriter, r *http.Request) (*broker.Topic, bool) {
	t, err := s.broker.TopicForWrite(r.PathValue("topic"))
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	return t, true
}

// readJSON reads the body of the request into dst and returns the raw body.
// When it returns false the response has been written.
func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, dst any) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			respondWithError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			respondWithError(w, http.StatusBadRequest, "Invalid request payload")
		}
		return nil, false
	}
	if err := decodeStrict(body, dst); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid request payload")
		return nil, false
	}
	return body, true
}

// decodeStrict decodes exactly one JSON document with no unknown fields. A
// request with the wrong shape is rejected instead of being read as empty.
func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON document")
	}
	return nil
}

// startOffset works out where a read starts from the from, since and group
// parameters, in that order of preference. fallback is the value of from
// when none of them is given. problem is not empty when a parameter is
// invalid.
func startOffset(r *http.Request, topic *broker.Topic, fallback string) (offset uint64, problem string) {
	q := r.URL.Query()
	l := topic.Log()
	from := q.Get("from")
	if from == "" {
		if since := q.Get("since"); since != "" {
			t, err := time.Parse(time.RFC3339, since)
			if err != nil {
				return 0, "Invalid 'since' parameter: use a time such as 2026-01-02T15:04:05Z"
			}
			return l.OffsetForTime(t), ""
		}
		if group := q.Get("group"); group != "" {
			if committed, ok := topic.Committed(group); ok {
				return committed, ""
			}
			return l.LowestOffset(), ""
		}
		from = fallback
	}
	switch from {
	case "earliest":
		return l.LowestOffset(), ""
	case "latest":
		return l.NextOffset(), ""
	}
	offset, err := strconv.ParseUint(from, 10, 64)
	if err != nil {
		return 0, `Invalid 'from' parameter: use an offset, "earliest" or "latest"`
	}
	return offset, ""
}

func parseLimit(value string) (int, bool) {
	if value == "" {
		return defaultLimit, true
	}
	limit, err := strconv.Atoi(value)
	return limit, err == nil && limit >= 1 && limit <= maxLimit
}

// parseWait reads a duration such as "30s", or a number of seconds.
func parseWait(value string) (time.Duration, bool) {
	if value == "" {
		return 0, true
	}
	wait, err := time.ParseDuration(value)
	if err != nil {
		seconds, serr := strconv.ParseFloat(value, 64)
		if serr != nil {
			return 0, false
		}
		wait = time.Duration(seconds * float64(time.Second))
	}
	if wait < 0 {
		return 0, false
	}
	return min(wait, maxWait), true
}

// ---- producing ----

func (s *Server) handleProduce(w http.ResponseWriter, r *http.Request) {
	var req ProduceRequest
	body, ok := s.readJSON(w, r, &req)
	if !ok {
		return
	}
	if req.Record == nil {
		respondWithError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	s.produce(w, r, body, []record{*req.Record}, req.writeCondition, func(first uint64) any {
		return ProduceResponse{Offset: first}
	})
}

func (s *Server) handleProduceBatch(w http.ResponseWriter, r *http.Request) {
	var req BatchRequest
	body, ok := s.readJSON(w, r, &req)
	if !ok {
		return
	}
	if len(req.Records) == 0 {
		s.fail(w, r, commitlog.ErrEmptyBatch)
		return
	}
	count := len(req.Records)
	s.produce(w, r, body, req.Records, req.writeCondition, func(first uint64) any {
		return BatchResponse{FirstOffset: first, LastOffset: first + uint64(count) - 1, Count: count}
	})
}

// produce appends the records as one batch and answers with what response
// builds from the offset of the first one.
func (s *Server) produce(w http.ResponseWriter, r *http.Request, body []byte, records []record, guard writeCondition, response func(first uint64) any) {
	if s.refuseReplica(w) {
		return
	}
	if !s.acquireAppend(w) {
		return
	}
	defer s.releaseAppend()
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 255 {
		respondWithError(w, http.StatusBadRequest, "Invalid 'Idempotency-Key' header: it has more than 255 characters")
		return
	}
	topic, ok := s.topicForWrite(w, r)
	if !ok {
		return
	}

	var size uint64
	for i := range records {
		records[i].Offset = 0
		records[i].Timestamp = time.Time{}
		size += uint64(len(records[i].Key) + len(records[i].Value))
	}
	cond, problem := conditionOf(records, guard)
	if problem != "" {
		respondWithError(w, http.StatusBadRequest, problem)
		return
	}
	var fingerprint [sha256.Size]byte
	if key != "" {
		fingerprint = sha256.Sum256(body)
	}
	first, replayed, err := topic.Produce(records, key, fingerprint, cond)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		respondWithJSON(w, http.StatusOK, response(first))
		return
	}
	s.metrics.appended.With(topic.Name()).Add(uint64(len(records)))
	s.metrics.appendedBytes.With(topic.Name()).Add(size)
	s.audit(r, topic.Name(), first, len(records))
	respondWithJSON(w, http.StatusCreated, response(first))
}

// conditionOf turns the guard on a request into the check the log applies.
// problem is not empty when the guard cannot be applied to these records.
func conditionOf(records []record, guard writeCondition) (commitlog.Condition, string) {
	cond := commitlog.Condition{ExpectedOffset: guard.ExpectedOffset}
	if !guard.ExpectedKeyOffset.Set {
		return cond, ""
	}
	if len(records) == 0 || records[0].Key == "" {
		return cond, "expected_key_offset needs a record key"
	}
	key := records[0].Key
	for i := range records {
		if records[i].Key != key {
			return cond, "expected_key_offset needs every record to have the same key"
		}
	}
	cond.KeyChecked = true
	cond.Key = key
	cond.KeyAbsent = guard.ExpectedKeyOffset.Null
	cond.KeyOffset = guard.ExpectedKeyOffset.Value
	return cond, ""
}

// ---- reading ----

func (s *Server) handleConsume(w http.ResponseWriter, r *http.Request) {
	offset, err := strconv.ParseUint(r.PathValue("offset"), 10, 64)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid 'offset' parameter")
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	rec, err := topic.Log().Read(offset)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.metrics.read.With(topic.Name()).Inc()
	respondWithJSON(w, http.StatusOK, ConsumeResponse{Record: rec})
}

func (s *Server) handleReadRange(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := parseLimit(q.Get("limit"))
	if !ok {
		respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Invalid 'limit' parameter: use a number from 1 to %d", maxLimit))
		return
	}
	wait, ok := parseWait(q.Get("wait"))
	if !ok {
		respondWithError(w, http.StatusBadRequest, `Invalid 'wait' parameter: use a duration such as "30s" or a number of seconds`)
		return
	}
	from, problem := startOffset(r, topic, "earliest")
	if problem != "" {
		respondWithError(w, http.StatusBadRequest, problem)
		return
	}
	filter, problem := parseFilter(q)
	if problem != "" {
		respondWithError(w, http.StatusBadRequest, problem)
		return
	}
	if !s.guardGroup(w, r, topic) {
		return
	}

	l, ok := s.logPart(w, r, topic)
	if !ok {
		return
	}
	records, next, err := readFiltered(l, from, limit, filter)
	if err == nil && len(records) == 0 && wait > 0 {
		// Nothing yet: hold the request until a record arrives.
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 30*time.Second))
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		stop := context.AfterFunc(s.stopCtx, cancel)
		werr := l.Wait(ctx, next)
		stop()
		cancel()
		switch {
		case werr == nil:
			records, next, err = readFiltered(l, next, limit, filter)
		case errors.Is(werr, commitlog.ErrClosed):
			err = werr
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The lease can be lost while the request waits.
	if !s.guardGroup(w, r, topic) {
		return
	}
	s.metrics.read.With(topic.Name()).Add(uint64(len(records)))
	respondWithJSON(w, http.StatusOK, RangeResponse{Records: records, NextOffset: next})
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	if !s.guardGroup(w, r, topic) {
		return
	}
	filter, problem := parseFilter(r.URL.Query())
	if problem != "" {
		respondWithError(w, http.StatusBadRequest, problem)
		return
	}
	var from uint64
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		id, err := strconv.ParseUint(last, 10, 64)
		if err != nil {
			respondWithError(w, http.StatusBadRequest, "Invalid 'Last-Event-ID' header")
			return
		}
		from = id + 1
	} else {
		var problem string
		if from, problem = startOffset(r, topic, "latest"); problem != "" {
			respondWithError(w, http.StatusBadRequest, problem)
			return
		}
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // ask nginx not to hold events back
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		// A HEAD request gets the headers and nothing else. Its connection
		// has to be free for the next request of the client.
		return
	}
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{}) // a stream has no end
	if err := rc.Flush(); err != nil {
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.stopCtx, cancel)()

	l, ok := s.logPart(w, r, topic)
	if !ok {
		return
	}
	var buf bytes.Buffer
	for {
		if err := groupLease(r, topic); err != nil {
			return
		}
		records, next, err := l.ReadRange(from, defaultLimit, rangeBytes)
		if err != nil {
			return
		}
		from = next
		if len(records) > 0 {
			buf.Reset()
			for i := range records {
				if filter.active() && !filter.match(records[i]) {
					continue
				}
				data, err := json.Marshal(&records[i])
				if err != nil {
					return
				}
				fmt.Fprintf(&buf, "id: %d\nevent: record\ndata: %s\n\n", records[i].Offset, data)
			}
			if _, err := w.Write(buf.Bytes()); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
			s.metrics.read.With(topic.Name()).Add(uint64(len(records)))
			continue
		}

		waitCtx, cancelWait := context.WithTimeout(ctx, s.cfg.HeartbeatInterval)
		err = l.Wait(waitCtx, from)
		cancelWait()
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return // the client left or the server is stopping
		case errors.Is(err, context.DeadlineExceeded):
			// A comment keeps proxies from closing a quiet connection.
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		default:
			return // the topic was closed or deleted
		}
	}
}

func (s *Server) handleTruncate(w http.ResponseWriter, r *http.Request) {
	before, err := strconv.ParseUint(r.URL.Query().Get("before"), 10, 64)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid 'before' parameter")
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	if err := topic.Log().Truncate(before); err != nil {
		s.fail(w, r, err)
		return
	}
	respondWithJSON(w, http.StatusOK, topicInfo(topic))
}

// ---- export and import ----

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	from, problem := startOffset(r, topic, "earliest")
	if problem != "" {
		respondWithError(w, http.StatusBadRequest, problem)
		return
	}
	l := topic.Log()
	// Records appended while the export runs are left out, so that an export
	// of a busy topic ends.
	end := l.NextOffset()
	page := func() ([]record, error) {
		if from >= end {
			return nil, nil
		}
		records, next, err := l.ReadRange(from, int(min(end-from, maxLimit)), rangeBytes)
		from = next
		return records, err
	}

	// The first page is read before the status is sent, so that a failure
	// can still be reported as one.
	records, err := page()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="`+topic.Name()+`.jsonl"`)
	bw := bufio.NewWriterSize(w, 64<<10)
	enc := json.NewEncoder(bw)
	for len(records) > 0 {
		for i := range records {
			if err := enc.Encode(&records[i]); err != nil {
				return // the client left
			}
		}
		if records, err = page(); err != nil {
			// The status is already sent. Cutting the connection tells the
			// client that the file is incomplete.
			s.logger.Error("export failed", "topic", topic.Name(), "error", err)
			panic(http.ErrAbortHandler)
		}
	}
	bw.Flush()
}

var errLineTooLong = errors.New("line too long")

// readLine reads up to the next line break. It fails with errLineTooLong
// instead of holding more than limit bytes in memory.
func readLine(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, errLineTooLong
		}
		switch {
		case err == nil:
			return line, nil
		case err == bufio.ErrBufferFull:
		case err == io.EOF && len(line) > 0:
			return line, nil
		default:
			return nil, err
		}
	}
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topicForWrite(w, r)
	if !ok {
		return
	}
	// An import may be large and slow: it has no size limit and no deadline.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})

	var (
		resp       ImportResponse
		batch      []record
		batchBytes int // everything the batch holds in memory
		valueBytes int // keys and values, for the metrics
	)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		first, err := topic.Log().AppendBatch(batch)
		if err != nil {
			return err
		}
		last := first + uint64(len(batch)) - 1
		if resp.FirstOffset == nil {
			resp.FirstOffset = &first
		}
		resp.LastOffset = &last
		resp.Imported += len(batch)
		s.metrics.appended.With(topic.Name()).Add(uint64(len(batch)))
		s.metrics.appendedBytes.With(topic.Name()).Add(uint64(valueBytes))
		batch, batchBytes, valueBytes = batch[:0], 0, 0
		return nil
	}
	// failed answers that the records could not be stored.
	failed := func(err error) {
		code, message := s.describe(r, err)
		resp.Error = message
		respondWithJSON(w, code, resp)
	}
	// stop ends the import because of a line that cannot be imported: the
	// lines before it are kept.
	stop := func(code int, message string) {
		if err := flush(); err != nil {
			failed(err)
			return
		}
		resp.Error = message
		respondWithJSON(w, code, resp)
	}

	br := bufio.NewReaderSize(r.Body, 64<<10)
	// A value takes 4/3 of its size in Base64; a key or a header can take up
	// to six times its size when every byte is escaped.
	maxLine := 6*s.cfg.MaxRecordBytes + 4096
	for lineNo := 1; ; lineNo++ {
		line, err := readLine(br, maxLine)
		if err == io.EOF {
			break
		}
		if err == errLineTooLong {
			stop(http.StatusRequestEntityTooLarge, fmt.Sprintf("line %d: record too large", lineNo))
			return
		}
		if err != nil {
			stop(http.StatusBadRequest, fmt.Sprintf("line %d: could not read the request body", lineNo))
			return
		}
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		var rec record
		if err := decodeStrict(line, &rec); err != nil {
			stop(http.StatusBadRequest, fmt.Sprintf("line %d: not a valid record", lineNo))
			return
		}
		size := len(rec.Key) + len(rec.Value)
		for name, value := range rec.Headers {
			size += len(name) + len(value)
		}
		if size > s.cfg.MaxRecordBytes {
			stop(http.StatusRequestEntityTooLarge, fmt.Sprintf("line %d: record too large", lineNo))
			return
		}
		rec.Offset = 0
		batch = append(batch, rec)
		// Headers count too: records can be nothing but headers.
		batchBytes += size
		valueBytes += len(rec.Key) + len(rec.Value)
		if len(batch) >= importBatchRecords || batchBytes >= importBatchBytes {
			if err := flush(); err != nil {
				failed(err)
				return
			}
		}
	}
	if err := flush(); err != nil {
		failed(err)
		return
	}
	respondWithJSON(w, http.StatusOK, resp)
}

// ---- topics ----

func topicInfo(t *broker.Topic) TopicInfo {
	st := t.Log().Stats()
	info := TopicInfo{
		Name:         t.Name(),
		LowestOffset: st.LowestOffset,
		NextOffset:   st.NextOffset,
		Records:      st.Records,
		Bytes:        st.Bytes,
		Segments:     st.Segments,
		Persistent:   t.Log().Persistent(),
	}
	if n := t.Partitions(); n > 1 {
		info.Partitions = n
	}
	if st.Records > 0 {
		highest := st.NextOffset - 1
		info.HighestOffset = &highest
		info.FirstTimestamp = &st.FirstTimestamp
		info.LastTimestamp = &st.LastTimestamp
	}
	return info
}

func (s *Server) handleTopicInfo(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	respondWithJSON(w, http.StatusOK, topicInfo(topic))
}

func (s *Server) handleListTopics(w http.ResponseWriter, _ *http.Request) {
	topics := s.broker.Topics()
	resp := TopicsResponse{Topics: make([]TopicInfo, len(topics))}
	for i, t := range topics {
		resp.Topics[i] = topicInfo(t)
	}
	respondWithJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateTopic(w http.ResponseWriter, r *http.Request) {
	var req CreateTopicRequest
	if _, ok := s.readJSON(w, r, &req); !ok {
		return
	}
	opt := broker.TopicOptions{Partitions: req.Partitions, Compact: req.Compact}
	if req.Retention != nil {
		age, err := time.ParseDuration(req.Retention.MaxAge)
		if req.Retention.MaxAge != "" && err != nil {
			respondWithError(w, http.StatusBadRequest, `Invalid 'retention.max_age': use a duration such as "24h"`)
			return
		}
		opt.Retention = commitlog.Retention{MaxRecords: req.Retention.MaxRecords, MaxBytes: req.Retention.MaxBytes, MaxAge: age}
	}
	topic, err := s.broker.CreateTopicWith(req.Name, opt)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	respondWithJSON(w, http.StatusCreated, topicInfo(topic))
}

func (s *Server) handleDeleteTopic(w http.ResponseWriter, r *http.Request) {
	if err := s.broker.DeleteTopic(r.PathValue("topic")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- consumer groups ----

func consumerInfo(g broker.Group) ConsumerInfo {
	info := ConsumerInfo{Group: g.Name, Offset: g.Offset, Lag: g.Lag, Member: g.Member, Epoch: g.Epoch}
	if !g.LeaseExpires.IsZero() {
		expires := g.LeaseExpires
		info.LeaseExpires = &expires
	}
	return info
}

func (s *Server) handleListConsumers(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	groups := topic.Groups()
	resp := ConsumersResponse{Consumers: make([]ConsumerInfo, len(groups))}
	for i, g := range groups {
		resp.Consumers[i] = consumerInfo(g)
	}
	respondWithJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetOffset(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	group, ok := topic.Group(r.PathValue("group"))
	if !ok {
		s.fail(w, r, broker.ErrGroupNotFound)
		return
	}
	respondWithJSON(w, http.StatusOK, consumerInfo(group))
}

func (s *Server) handleCommitOffset(w http.ResponseWriter, r *http.Request) {
	var req CommitRequest
	if _, ok := s.readJSON(w, r, &req); !ok {
		return
	}
	if req.Offset == nil {
		respondWithError(w, http.StatusBadRequest, "missing 'offset'")
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	name := r.PathValue("group")
	member := req.Member
	var epoch uint64
	if member != "" {
		if req.Epoch == nil {
			respondWithError(w, http.StatusBadRequest, "missing 'epoch'")
			return
		}
		epoch = *req.Epoch
	}
	if err := topic.CommitAs(name, *req.Offset, member, epoch); err != nil {
		s.fail(w, r, err)
		return
	}
	group, _ := topic.Group(name)
	respondWithJSON(w, http.StatusOK, consumerInfo(group))
}

func (s *Server) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	var req LeaseRequest
	if _, ok := s.readJSON(w, r, &req); !ok {
		return
	}
	if req.Member == "" {
		respondWithError(w, http.StatusBadRequest, "missing 'member'")
		return
	}
	ttl, err := parseLeaseTTL(req.TTL)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	lease, _, err := topic.AcquireLease(r.PathValue("group"), req.Member, ttl)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	respondWithJSON(w, http.StatusOK, leaseJSON(lease))
}

func (s *Server) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	member := q.Get("member")
	if member == "" {
		respondWithError(w, http.StatusBadRequest, "missing 'member'")
		return
	}
	if q.Get("epoch") == "" {
		respondWithError(w, http.StatusBadRequest, "missing 'epoch'")
		return
	}
	epoch, err := parseEpoch(q.Get("epoch"))
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid 'epoch' parameter: use an integer")
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	if err := topic.ReleaseLease(r.PathValue("group"), member, epoch); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// guardGroup writes the response and reports false when the caller may not
// read as the group it named. A group with no lease stays open.
func (s *Server) guardGroup(w http.ResponseWriter, r *http.Request, topic *broker.Topic) bool {
	if err := groupLease(r, topic); err != nil {
		if errors.Is(err, errBadEpoch) {
			respondWithError(w, http.StatusBadRequest, "Invalid 'epoch' parameter: use an integer")
			return false
		}
		s.fail(w, r, err)
		return false
	}
	return true
}

var errBadEpoch = errors.New("invalid epoch")

func groupLease(r *http.Request, topic *broker.Topic) error {
	group := r.URL.Query().Get("group")
	if group == "" {
		return nil
	}
	epoch, err := parseEpoch(r.URL.Query().Get("epoch"))
	if err != nil {
		return errBadEpoch
	}
	return topic.CheckLease(group, r.URL.Query().Get("member"), epoch)
}

func parseEpoch(value string) (uint64, error) {
	if value == "" {
		return 0, nil
	}
	return strconv.ParseUint(value, 10, 64)
}

func parseLeaseTTL(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%w: ttl must be a duration such as 30s", broker.ErrInvalidName)
	}
	return ttl, nil
}

func leaseJSON(l broker.Lease) LeaseInfo {
	return LeaseInfo{
		Group: l.Group, Member: l.Member, Epoch: l.Epoch,
		Offset: l.Offset, Lag: l.Lag, Expires: l.Expires,
	}
}

func (s *Server) handleDeleteOffset(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	if err := topic.DeleteGroup(r.PathValue("group")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- operations ----

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	respondWithJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	if s.stopCtx.Err() != nil {
		respondWithJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting down"})
		return
	}
	respondWithJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleServiceInfo(w http.ResponseWriter, _ *http.Request) {
	respondWithJSON(w, http.StatusOK, struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		OpenAPI string `json:"openapi"`
	}{"json_commit", s.cfg.Version, specPath})
}
