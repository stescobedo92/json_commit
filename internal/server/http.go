// Package server exposes the topics of a broker over HTTP.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	"github.com/stescobedo92/json_commit/internal/metrics"
)

const (
	defaultMaxBodyBytes   = 16 << 20
	defaultMaxRecordBytes = 1 << 20
	defaultHeartbeat      = 15 * time.Second
	defaultIOTimeout      = 30 * time.Second

	// maxWait is the longest a read waits for new records. Many proxies cut
	// connections that stay silent for longer.
	maxWait      = 60 * time.Second
	defaultLimit = 100
	maxLimit     = 1000
	// rangeBytes limits the stored size of the records one read returns.
	rangeBytes = 8 << 20

	importBatchRecords = 500
	importBatchBytes   = 4 << 20
)

type Config struct {
	Broker *broker.Broker
	// Logger receives one line per request. Nil discards them.
	Logger *slog.Logger
	// Metrics is the registry served at /metrics. Nil creates one.
	Metrics *metrics.Registry
	// APIKeys may read and write, ReadAPIKeys may only read. When both are
	// empty the API is open.
	APIKeys     []string
	ReadAPIKeys []string
	// RateLimit is the number of requests per second each client address may
	// make. Zero sets no limit. RateBurst is how many requests a client may
	// make at once; zero means one second's worth.
	RateLimit float64
	RateBurst int
	// MaxBodyBytes limits the body of a JSON request. Zero means 16 MiB.
	MaxBodyBytes int64
	// MaxRecordBytes must be the limit the logs of the broker apply. Zero
	// means 1 MiB.
	MaxRecordBytes int
	// HeartbeatInterval is how often an idle stream sends a comment to keep
	// the connection open. Zero means 15 seconds.
	HeartbeatInterval time.Duration
	// ReadTimeout and WriteTimeout limit how long a client may take to send
	// a request and to read its answer. Zero means 30 seconds. They apply to
	// the server NewHTTPServer returns.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	// Version is reported by the service.
	Version string
	// Now is the clock of the rate limiter. Nil means time.Now.
	Now func() time.Time
	// CORSOrigin is sent as Access-Control-Allow-Origin when it is not empty.
	// "*" allows any origin.
	CORSOrigin string
	// TrustedProxies are CIDRs or addresses of proxies whose
	// X-Forwarded-For header is believed. An empty list ignores the header.
	TrustedProxies []string
	// MaxInFlightAppends limits how many appends run at once. Zero sets no
	// limit. Further appends answer 429.
	MaxInFlightAppends int
	// ReplicaOf is the URL of a server this process copies. While it is set
	// and the replica has not been promoted, writes are refused.
	ReplicaOf string
	// TLSCert and TLSKey are the files of the certificate the listener
	// presents. Both empty means plain HTTP. They are read by the command
	// line; New ignores them.
	TLSCert string
	TLSKey  string
}

// Server is the HTTP API. It is an http.Handler.
type Server struct {
	cfg      Config
	broker   *broker.Broker
	logger   *slog.Logger
	mux      *http.ServeMux
	auth     *authenticator
	limiter  *rateLimiter
	registry *metrics.Registry
	metrics  serverMetrics
	spec     []byte

	// stopCtx ends when the server starts to shut down. Streams and waiting
	// reads watch it, because their connections would never become idle.
	stopCtx context.Context
	stop    context.CancelFunc

	appends chan struct{}
	replica *replica
	proxies *proxySet
}

func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.NewRegistry()
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBodyBytes
	}
	if cfg.MaxRecordBytes <= 0 {
		cfg.MaxRecordBytes = defaultMaxRecordBytes
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeat
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultIOTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultIOTimeout
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	s := &Server{
		cfg:      cfg,
		broker:   cfg.Broker,
		logger:   cfg.Logger,
		mux:      http.NewServeMux(),
		auth:     newAuthenticator(cfg.APIKeys, cfg.ReadAPIKeys),
		limiter:  newRateLimiter(cfg.RateLimit, cfg.RateBurst, cfg.Now),
		registry: cfg.Metrics,
	}
	s.stopCtx, s.stop = context.WithCancel(context.Background())
	s.metrics = newServerMetrics(cfg.Metrics, cfg.Broker, cfg.Version)
	if cfg.MaxInFlightAppends > 0 {
		s.appends = make(chan struct{}, cfg.MaxInFlightAppends)
	}
	s.proxies = parseProxies(cfg.TrustedProxies)
	if cfg.ReplicaOf != "" {
		s.replica = newReplica(cfg.ReplicaOf, cfg.Broker, cfg.Logger)
		go s.replica.run(s.stopCtx)
	}

	routes := s.routes()
	for _, rt := range routes {
		if rt.scoped {
			s.mux.HandleFunc(rt.method+" "+topicPrefix+rt.path, rt.handler)
		}
		s.mux.HandleFunc(rt.method+" "+rt.path, rt.handler)
	}
	s.spec = buildSpec(routes, cfg.Version)
	return s
}

// NewHTTPServer returns an http.Server that serves the API on addr.
func NewHTTPServer(addr string, cfg Config) *http.Server {
	s := New(cfg)
	srv := &http.Server{
		Addr:    addr,
		Handler: s,
		// These limits protect against clients that send or read very
		// slowly. Handlers that are slow by design, such as streams, lift
		// them for their own connection.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
	srv.RegisterOnShutdown(s.BeginShutdown)
	return srv
}

// BeginShutdown makes /readyz fail and ends the streams and the reads that
// are waiting for records, so that the HTTP server can drain. It can be
// called more than once.
func (s *Server) BeginShutdown() { s.stop() }

// ---- requests and responses ----

type ProduceRequest struct {
	Record *recordInput `json:"record"`
	writeCondition
}

// writeCondition is the optional guard on an append. expected_key_offset
// null means the key must not have a record yet.
type writeCondition struct {
	ExpectedOffset    *uint64  `json:"expected_offset"`
	ExpectedKeyOffset jsonUint `json:"expected_key_offset"`
}

// jsonUint is a JSON integer that may be left out, null, or a number.
type jsonUint struct {
	Set   bool
	Null  bool
	Value uint64
}

func (n *jsonUint) UnmarshalJSON(data []byte) error {
	n.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		n.Null = true
		return nil
	}
	n.Null = false
	return json.Unmarshal(data, &n.Value)
}

type ProduceResponse struct {
	Offset uint64 `json:"offset"`
}

type BatchRequest struct {
	Records []recordInput `json:"records"`
	writeCondition
}

type BatchResponse struct {
	FirstOffset uint64 `json:"first_offset"`
	LastOffset  uint64 `json:"last_offset"`
	Count       int    `json:"count"`
}

type ConsumeResponse struct {
	Record record `json:"record"`
}

type RangeResponse struct {
	Records    []record `json:"records"`
	NextOffset uint64   `json:"next_offset"`
}

type TopicInfo struct {
	Name         string `json:"name"`
	LowestOffset uint64 `json:"lowest_offset"`
	// HighestOffset and the timestamps are null while the topic is empty.
	HighestOffset  *uint64    `json:"highest_offset"`
	NextOffset     uint64     `json:"next_offset"`
	Records        uint64     `json:"records"`
	Bytes          int64      `json:"bytes"`
	Segments       int        `json:"segments"`
	FirstTimestamp *time.Time `json:"first_timestamp"`
	LastTimestamp  *time.Time `json:"last_timestamp"`
	Persistent     bool       `json:"persistent"`
	Partitions     int        `json:"partitions,omitempty"`
}

type TopicsResponse struct {
	Topics []TopicInfo `json:"topics"`
}

type CreateTopicRequest struct {
	Name       string            `json:"name"`
	Partitions int               `json:"partitions,omitempty"`
	Compact    bool              `json:"compact,omitempty"`
	Retention  *RetentionRequest `json:"retention,omitempty"`
}

type RetentionRequest struct {
	MaxRecords uint64 `json:"max_records,omitempty"`
	MaxBytes   int64  `json:"max_bytes,omitempty"`
	MaxAge     string `json:"max_age,omitempty"`
}

type ConsumerInfo struct {
	Group        string     `json:"group"`
	Offset       uint64     `json:"offset"`
	Lag          uint64     `json:"lag"`
	Member       string     `json:"member,omitempty"`
	Epoch        uint64     `json:"epoch,omitempty"`
	LeaseExpires *time.Time `json:"lease_expires,omitempty"`
}

type ConsumersResponse struct {
	Consumers []ConsumerInfo `json:"consumers"`
}

type CommitRequest struct {
	Offset *uint64 `json:"offset"`
	Member string  `json:"member,omitempty"`
	Epoch  *uint64 `json:"epoch,omitempty"`
}

type LeaseRequest struct {
	Member string `json:"member"`
	TTL    string `json:"ttl,omitempty"`
}

type LeaseInfo struct {
	Group   string    `json:"group"`
	Member  string    `json:"member"`
	Epoch   uint64    `json:"epoch"`
	Offset  uint64    `json:"offset"`
	Lag     uint64    `json:"lag"`
	Expires time.Time `json:"expires"`
}

type ImportResponse struct {
	Imported    int     `json:"imported"`
	FirstOffset *uint64 `json:"first_offset,omitempty"`
	LastOffset  *uint64 `json:"last_offset,omitempty"`
	Error       string  `json:"error,omitempty"`
}

func respondWithError(w http.ResponseWriter, code int, message string) {
	respondWithJSON(w, code, map[string]string{"error": message})
}

func respondWithJSON(w http.ResponseWriter, code int, payload any) {
	response, err := json.Marshal(payload)
	if err != nil {
		code, response = http.StatusInternalServerError, []byte(`{"error":"internal server error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	w.Write(response)
}
