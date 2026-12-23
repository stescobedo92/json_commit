package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

type recordFilter struct {
	key         string
	prefix      string
	headerName  string
	headerValue string
	hasHeader   bool
}

func parseFilter(q map[string][]string) (recordFilter, string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	f := recordFilter{key: get("key"), prefix: get("key_prefix")}
	if h := get("header"); h != "" {
		name, value, ok := strings.Cut(h, "=")
		if !ok || name == "" {
			return f, "Invalid 'header' parameter: use name=value"
		}
		f.headerName, f.headerValue, f.hasHeader = name, value, true
	}
	return f, ""
}

func (f recordFilter) active() bool {
	return f.key != "" || f.prefix != "" || f.hasHeader
}

func (f recordFilter) match(rec record) bool {
	if f.key != "" && rec.Key != f.key {
		return false
	}
	if f.prefix != "" && !strings.HasPrefix(rec.Key, f.prefix) {
		return false
	}
	if f.hasHeader && (rec.Headers == nil || rec.Headers[f.headerName] != f.headerValue) {
		return false
	}
	return true
}

func readFiltered(l *commitlog.Log, from uint64, limit int, f recordFilter) ([]record, uint64, error) {
	if !f.active() {
		return l.ReadRange(from, limit, rangeBytes)
	}
	var out []record
	end := l.NextOffset()
	next := from
	for len(out) < limit && next < end {
		recs, n, err := l.ReadRange(next, limit, rangeBytes)
		if err != nil {
			return nil, 0, err
		}
		if len(recs) == 0 {
			return out, n, nil
		}
		for _, rec := range recs {
			if f.match(rec) {
				out = append(out, rec)
				if len(out) == limit {
					return out, rec.Offset + 1, nil
				}
			}
		}
		if n <= next {
			break
		}
		next = n
	}
	return out, next, nil
}

func (s *Server) handleLatest(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	key := r.URL.Query().Get("key")
	if key == "" {
		respondWithError(w, http.StatusBadRequest, "missing 'key'")
		return
	}
	rec, found, err := topic.Log().Latest(key)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		s.fail(w, r, commitlog.ErrOffsetNotFound)
		return
	}
	s.metrics.read.With(topic.Name()).Inc()
	respondWithJSON(w, http.StatusOK, ConsumeResponse{Record: rec})
}

func (s *Server) handleNack(w http.ResponseWriter, r *http.Request) {
	if s.refuseReplica(w) {
		return
	}
	var req struct {
		Member string  `json:"member"`
		Epoch  *uint64 `json:"epoch"`
		Reason string  `json:"reason"`
	}
	if _, ok := s.readJSON(w, r, &req); !ok {
		return
	}
	var epoch uint64
	if req.Member != "" {
		if req.Epoch == nil {
			respondWithError(w, http.StatusBadRequest, "missing 'epoch'")
			return
		}
		epoch = *req.Epoch
	}
	offset, err := s.broker.Nack(topicName(r), r.PathValue("group"), req.Member, epoch, req.Reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	respondWithJSON(w, http.StatusOK, map[string]any{"dlq_offset": offset})
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	if s.refuseReplica(w) {
		return
	}
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	n, err := topic.Log().Compact()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for i := 1; i < topic.Partitions(); i++ {
		l, err := topic.Partition(i)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		m, err := l.Compact()
		n += m
		if err != nil {
			s.fail(w, r, err)
			return
		}
	}
	respondWithJSON(w, http.StatusOK, map[string]int{"compacted": n})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	topic, ok := s.topic(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+topic.Name()+".tar\"")
	if err := topic.WriteSnapshot(w); err != nil {
		if !errors.Is(err, broker.ErrInvalidName) {
			s.logger.Error("snapshot failed", "topic", topic.Name(), "error", err)
		}
	}
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	if s.refuseReplica(w) {
		return
	}
	name := topicName(r)
	if err := s.broker.RestoreSnapshot(name, r.Body); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.refuseReplica(w) {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if _, ok := s.readJSON(w, r, &req); !ok {
		return
	}
	sub, err := s.broker.Subscribe(topicName(r), req.URL)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	respondWithJSON(w, http.StatusCreated, sub)
}

func (s *Server) handleSubscriptions(w http.ResponseWriter, r *http.Request) {
	subs, err := s.broker.Subscriptions(topicName(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if subs == nil {
		subs = []broker.Subscription{}
	}
	respondWithJSON(w, http.StatusOK, map[string]any{"subscriptions": subs})
}

func (s *Server) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if s.refuseReplica(w) {
		return
	}
	if err := s.broker.Unsubscribe(topicName(r), r.PathValue("id")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func topicName(r *http.Request) string {
	if name := r.PathValue("topic"); name != "" {
		return name
	}
	return broker.DefaultTopic
}

func (s *Server) audit(r *http.Request, topic string, offset uint64, count int) {
	if len(s.cfg.APIKeys) == 0 && len(s.cfg.ReadAPIKeys) == 0 {
		return
	}
	if topic == "_audit" {
		return
	}
	body, err := json.Marshal(map[string]any{
		"topic":      topic,
		"offset":     offset,
		"count":      count,
		"request_id": r.Header.Get("X-Request-Id"),
		"key":        keyFingerprint(tokenFrom(r)),
		"at":         s.cfg.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return
	}
	dest, err := s.broker.TopicForWrite("_audit")
	if err != nil {
		s.logger.Error("could not open the audit topic", "error", err)
		return
	}
	if _, _, err := dest.Produce([]record{{Value: body}}, "", [32]byte{}); err != nil {
		s.logger.Error("could not append an audit record", "error", err)
	}
}

func keyFingerprint(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:4])
}

// partitionOf reads ?partition=. An empty value is partition 0.
func partitionOf(r *http.Request) (int, error) {
	v := r.URL.Query().Get("partition")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, errors.New("Invalid 'partition' parameter: use an integer from 0")
	}
	return n, nil
}

func (s *Server) logPart(w http.ResponseWriter, r *http.Request, topic *broker.Topic) (*commitlog.Log, bool) {
	n, err := partitionOf(r)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	l, err := topic.Partition(n)
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	return l, true
}

// acquireAppend reports whether an append may proceed. When the server is
// limiting how many appends run at once and they are all busy, it answers 429.
func (s *Server) acquireAppend(w http.ResponseWriter) bool {
	if s.appends == nil {
		return true
	}
	select {
	case s.appends <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "1")
		respondWithError(w, http.StatusTooManyRequests, "the server is busy writing to disk")
		return false
	}
}

func (s *Server) releaseAppend() {
	if s.appends == nil {
		return
	}
	select {
	case <-s.appends:
	default:
	}
}

// refuseReplica answers 409 when this process is copying another server and
// has not been promoted. It reports whether the request must stop.
func (s *Server) refuseReplica(w http.ResponseWriter) bool {
	if s.replica == nil || s.replica.promoted.Load() {
		return false
	}
	respondWithError(w, http.StatusConflict, "this server is a replica and does not accept writes")
	return true
}
