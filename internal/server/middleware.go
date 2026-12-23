package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	"github.com/stescobedo92/json_commit/internal/metrics"
)

// ServeHTTP wraps the routes with what every request gets: a request id, the
// rate limit, authentication, recovery from panics, a log line and metrics.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rw := &responseWriter{ResponseWriter: w}
	id := requestID(r)
	rw.Header().Set("X-Request-Id", id)
	if s.cfg.CORSOrigin != "" {
		rw.Header().Set("Access-Control-Allow-Origin", s.cfg.CORSOrigin)
		rw.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-API-Key, X-Request-Id, Last-Event-ID")
		rw.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, HEAD, OPTIONS")
		rw.Header().Set("Access-Control-Expose-Headers", "X-Request-Id, Idempotent-Replayed, Retry-After")
		if r.Method == http.MethodOptions {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
	}

	_, pattern := s.mux.Handler(r)
	defer func() {
		p := recover()
		if p != nil && p != http.ErrAbortHandler {
			s.logger.Error("panic while serving a request",
				"panic", p, "request_id", id, "stack", string(debug.Stack()))
			if rw.status == 0 {
				respondWithError(rw, http.StatusInternalServerError, "internal server error")
			}
		}
		s.observe(r, pattern, rw, time.Since(start), id)
		if p == http.ErrAbortHandler {
			panic(p)
		}
	}()

	if pattern != "GET "+healthPath && pattern != "GET "+readyPath {
		if ok, retry := s.limiter.allow(clientAddress(r, s.proxies)); !ok {
			rw.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(retry.Seconds()))))
			respondWithError(rw, http.StatusTooManyRequests, "rate limit exceeded")
			return
		}
		if !s.authorize(rw, r) {
			return
		}
	}
	if pattern == "" {
		// No route matches: the router answers 404 or 405 in plain text.
		s.mux.ServeHTTP(&jsonErrorWriter{ResponseWriter: rw}, r)
		return
	}
	s.mux.ServeHTTP(rw, r)
}

// observe records the metrics and the log line of a finished request.
func (s *Server) observe(r *http.Request, pattern string, rw *responseWriter, elapsed time.Duration, id string) {
	status := rw.status
	if status == 0 {
		status = http.StatusOK
	}
	route := "unmatched"
	if _, path, ok := strings.Cut(pattern, " "); ok {
		route = path
	}
	method := metricMethod(r.Method)

	s.metrics.requests.With(method, route, strconv.Itoa(status)).Inc()
	if !strings.HasSuffix(route, streamPath) { // a stream lasts as long as the client wants
		s.metrics.duration.With(method, route).Observe(elapsed.Seconds())
	}

	level := slog.LevelInfo
	switch {
	case status >= 500:
		level = slog.LevelError
	case route == healthPath || route == readyPath || route == metricsPath:
		level = slog.LevelDebug
	}
	s.logger.LogAttrs(r.Context(), level, "request",
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("route", route),
		slog.Int("status", status),
		slog.Int64("bytes", rw.bytes),
		slog.Duration("duration", elapsed),
		slog.String("remote", clientAddress(r, s.proxies)),
		slog.String("request_id", id),
	)
}

// metricMethod keeps a client from creating a series per invented method.
func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions:
		return method
	}
	return "OTHER"
}

// responseWriter remembers the status and the size of the response.
type responseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the connection, to flush it and
// to change its deadlines.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// jsonErrorWriter turns the plain-text 404 and 405 of the router into the
// JSON errors the rest of the API returns.
type jsonErrorWriter struct {
	http.ResponseWriter
	replaced bool
}

func (w *jsonErrorWriter) WriteHeader(code int) {
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		w.replaced = true
		respondWithError(w.ResponseWriter, code, strings.ToLower(http.StatusText(code)))
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *jsonErrorWriter) Write(b []byte) (int, error) {
	if w.replaced {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

var requestIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// requestID returns the id the client sent, when it is safe to log and to
// echo, or a new one.
func requestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); requestIDRE.MatchString(id) {
		return id
	}
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func clientIP(r *http.Request) string { return remoteHost(r) }

// ---- authentication ----

type role int

const (
	roleRead role = iota + 1
	roleWrite
)

type apiKey struct {
	sum  [sha256.Size]byte
	role role
}

type authenticator struct {
	keys []apiKey
}

func newAuthenticator(write, read []string) *authenticator {
	a := &authenticator{}
	add := func(keys []string, r role) {
		for _, key := range keys {
			if key = strings.TrimSpace(key); key != "" {
				a.keys = append(a.keys, apiKey{sum: sha256.Sum256([]byte(key)), role: r})
			}
		}
	}
	add(write, roleWrite)
	add(read, roleRead)
	return a
}

// roleOf returns what the token may do. It compares hashes, and it compares
// against every key, so that the time it takes says nothing about the keys.
func (a *authenticator) roleOf(token string) (role, bool) {
	sum := sha256.Sum256([]byte(token))
	var found role
	for _, key := range a.keys {
		if subtle.ConstantTimeCompare(sum[:], key.sum[:]) == 1 && key.role > found {
			found = key.role
		}
	}
	return found, found != 0
}

func tokenFrom(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, token, ok := strings.Cut(h, " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token)
		}
		return ""
	}
	if token := r.Header.Get("X-API-Key"); token != "" {
		return token
	}
	// EventSource cannot set a header. A stream may carry the key in the
	// query string instead. Other routes ignore it, so it is not logged as
	// part of every URL.
	if strings.HasSuffix(r.URL.Path, "/records/stream") {
		return r.URL.Query().Get("access_token")
	}
	return ""
}

// authorize reports whether the request may go on. When it may not, the
// response has been written.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	if len(s.auth.keys) == 0 {
		return true
	}
	role, ok := s.auth.roleOf(tokenFrom(r))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="json_commit"`)
		respondWithError(w, http.StatusUnauthorized, "missing or invalid API key")
		return false
	}
	if role == roleRead && r.Method != http.MethodGet && r.Method != http.MethodHead {
		respondWithError(w, http.StatusForbidden, "this API key is read-only")
		return false
	}
	return true
}

// ---- rate limit ----

// rateLimiter gives every client a bucket of tokens that refills at a steady
// rate. A request takes one token. A nil rateLimiter allows everything.
type rateLimiter struct {
	rate  float64 // tokens per second
	burst float64 // size of the bucket
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(rate float64, burst int, now func() time.Time) *rateLimiter {
	if rate <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = max(1, int(math.Ceil(rate)))
	}
	return &rateLimiter{rate: rate, burst: float64(burst), now: now, buckets: make(map[string]*bucket), swept: now()}
}

// allow takes a token from the bucket of key. When the bucket is empty it
// returns how long until it has one.
func (l *rateLimiter) allow(key string) (ok bool, retryAfter time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.swept) > time.Minute {
		// Forget the clients whose bucket has refilled: a new bucket starts
		// full, so nothing is lost.
		for k, b := range l.buckets {
			if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
				delete(l.buckets, k)
			}
		}
		l.swept = now
	}

	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// ---- metrics ----

type serverMetrics struct {
	requests      *metrics.CounterVec
	duration      *metrics.HistogramVec
	appended      *metrics.CounterVec
	appendedBytes *metrics.CounterVec
	read          *metrics.CounterVec
}

func newServerMetrics(reg *metrics.Registry, b *broker.Broker, version string) serverMetrics {
	m := serverMetrics{
		requests: reg.Counter("json_commit_http_requests_total",
			"HTTP requests served.", "method", "route", "code"),
		duration: reg.Histogram("json_commit_http_request_duration_seconds",
			"Time to serve an HTTP request. Streams are not included.",
			[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}, "method", "route"),
		appended: reg.Counter("json_commit_appended_records_total",
			"Records appended through the API.", "topic"),
		appendedBytes: reg.Counter("json_commit_appended_bytes_total",
			"Bytes of the keys and the values appended through the API.", "topic"),
		read: reg.Counter("json_commit_read_records_total",
			"Records returned by reads and streams. Exports are not included.", "topic"),
	}

	topicGauge := func(name, help string, value func(*broker.Topic) float64) {
		reg.GaugeFunc(name, help, []string{"topic"}, func(emit func(float64, ...string)) {
			for _, t := range b.Topics() {
				emit(value(t), t.Name())
			}
		})
	}
	topicGauge("json_commit_topic_records", "Records a topic holds.",
		func(t *broker.Topic) float64 { return float64(t.Log().Stats().Records) })
	topicGauge("json_commit_topic_bytes", "Size of the records a topic holds.",
		func(t *broker.Topic) float64 { return float64(t.Log().Stats().Bytes) })
	topicGauge("json_commit_topic_lowest_offset", "Offset of the oldest record of a topic.",
		func(t *broker.Topic) float64 { return float64(t.Log().Stats().LowestOffset) })
	topicGauge("json_commit_topic_next_offset", "Offset the next record of a topic will get.",
		func(t *broker.Topic) float64 { return float64(t.Log().Stats().NextOffset) })

	reg.GaugeFunc("json_commit_consumer_lag", "Records a consumer group has not read yet.",
		[]string{"topic", "group"}, func(emit func(float64, ...string)) {
			for _, t := range b.Topics() {
				for _, g := range t.Groups() {
					emit(float64(g.Lag), t.Name(), g.Name)
				}
			}
		})
	reg.GaugeFunc("json_commit_build_info", "Version of the running service.",
		[]string{"version"}, func(emit func(float64, ...string)) { emit(1, version) })
	return m
}
