package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
	"github.com/stescobedo92/json_commit/internal/server"
)

type serveConfig struct {
	addr    string
	dataDir string
	fsync   fsyncMode

	segmentBytes     byteSize
	retentionRecords uint64
	retentionBytes   byteSize
	retentionAge     time.Duration

	maxRecordBytes byteSize
	maxBodyBytes   byteSize

	autoCreateTopics bool
	idempotencyTTL   time.Duration

	apiKeyList     string
	readAPIKeyList string
	rateLimit      float64
	rateBurst      int

	corsOrigin     string
	trustedProxies string
	maxAppends     int
	replicaOf      string
	tlsCert        string
	tlsKey         string
	indexStride    int
	compress       bool

	shutdownTimeout time.Duration
	logLevel        string
	logFormat       string
}

func (c *serveConfig) apiKeys() []string     { return splitList(c.apiKeyList) }
func (c *serveConfig) readAPIKeys() []string { return splitList(c.readAPIKeyList) }

func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// fsyncMode says when appends are forced to stable storage: on every append,
// at an interval, or whenever the operating system decides.
type fsyncMode struct {
	always   bool
	interval time.Duration
}

func (m *fsyncMode) Set(s string) error {
	switch s {
	case "always":
		*m = fsyncMode{always: true}
	case "never":
		*m = fsyncMode{}
	default:
		interval, err := time.ParseDuration(s)
		if err != nil || interval <= 0 {
			return errors.New(`use "always", "never" or an interval such as "1s"`)
		}
		*m = fsyncMode{interval: interval}
	}
	return nil
}

func (m *fsyncMode) String() string {
	switch {
	case m.always:
		return "always"
	case m.interval > 0:
		return m.interval.String()
	}
	return "never"
}

// byteSize is a size in bytes that is written as "64MiB" or "1GB".
type byteSize int64

var byteUnits = map[string]float64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

func parseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	digits := 0
	for digits < len(s) && (s[digits] == '.' || (s[digits] >= '0' && s[digits] <= '9')) {
		digits++
	}
	value, err := strconv.ParseFloat(s[:digits], 64)
	if err != nil {
		return 0, errors.New(`use a number of bytes, or a size such as "64MiB" or "1GB"`)
	}
	unit, ok := byteUnits[strings.ToLower(strings.TrimSpace(s[digits:]))]
	if !ok {
		return 0, errors.New("unknown unit: use B, KB, MB, GB, TB, KiB, MiB, GiB or TiB")
	}
	if value*unit >= math.MaxInt64 {
		return 0, errors.New("the size is too large")
	}
	return int64(value * unit), nil
}

func (b *byteSize) Set(s string) error {
	n, err := parseByteSize(s)
	if err != nil {
		return err
	}
	*b = byteSize(n)
	return nil
}

func (b *byteSize) String() string {
	n := int64(*b)
	for _, u := range []struct {
		size int64
		name string
	}{{1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if n >= u.size && n%u.size == 0 {
			return strconv.FormatInt(n/u.size, 10) + u.name
		}
	}
	return strconv.FormatInt(n, 10)
}

func (a *App) parseServeFlags(args []string) (*serveConfig, error) {
	cfg := &serveConfig{
		fsync:          fsyncMode{always: true},
		segmentBytes:   64 << 20,
		maxRecordBytes: 1 << 20,
		maxBodyBytes:   16 << 20,
	}
	fs := a.flagSet("serve", "[serve] [flags]")
	fs.StringVar(&cfg.addr, "addr", ":8080", "address to listen on")
	fs.StringVar(&cfg.dataDir, "data-dir", "", "directory to store the topics in; without it they live in memory and are lost on exit")
	fs.Var(&cfg.fsync, "fsync", `when appends are forced to disk: "always" (before answering), an interval such as "1s", or "never" (the operating system decides)`)
	fs.Var(&cfg.segmentBytes, "segment-bytes", "size at which a topic on disk starts a new file")
	fs.Uint64Var(&cfg.retentionRecords, "retention-records", 0, "keep at most this many records per topic; 0 keeps them all")
	fs.Var(&cfg.retentionBytes, "retention-bytes", `keep at most this much per topic, such as "1GiB"; 0 sets no limit`)
	fs.DurationVar(&cfg.retentionAge, "retention-age", 0, `delete records older than this, such as "168h"; 0 keeps them forever`)
	fs.Var(&cfg.maxRecordBytes, "max-record-bytes", "largest record accepted: key, headers and value together")
	fs.Var(&cfg.maxBodyBytes, "max-body-bytes", "largest JSON request accepted")
	fs.BoolVar(&cfg.autoCreateTopics, "auto-create-topics", true, "create a topic the first time something is written to it")
	fs.DurationVar(&cfg.idempotencyTTL, "idempotency-ttl", 10*time.Minute, "how long an Idempotency-Key is remembered; 0 turns the feature off")
	fs.StringVar(&cfg.apiKeyList, "api-keys", "", "comma-separated keys that may read and write; with no keys at all the API is open")
	fs.StringVar(&cfg.readAPIKeyList, "read-api-keys", "", "comma-separated keys that may only read")
	fs.Float64Var(&cfg.rateLimit, "rate-limit", 0, "requests per second allowed to each client address; 0 sets no limit")
	fs.IntVar(&cfg.rateBurst, "rate-burst", 0, "requests a client may make at once; 0 means one second's worth")
	fs.StringVar(&cfg.corsOrigin, "cors-origin", "", `value of Access-Control-Allow-Origin; "*" allows any origin`)
	fs.StringVar(&cfg.trustedProxies, "trusted-proxies", "", "comma-separated addresses or CIDRs whose X-Forwarded-For is trusted")
	fs.IntVar(&cfg.maxAppends, "max-appends", 0, "how many appends may run at once; further ones answer 429. 0 sets no limit")
	fs.StringVar(&cfg.replicaOf, "replica-of", "", "copy records from this server URL and refuse writes until POST /cluster/promote")
	fs.StringVar(&cfg.tlsCert, "tls-cert", "", "certificate file for HTTPS")
	fs.StringVar(&cfg.tlsKey, "tls-key", "", "private key file for HTTPS")
	fs.IntVar(&cfg.indexStride, "index-stride", 1, "records per in-memory index entry of a sealed segment; 1 keeps one entry per record")
	fs.BoolVar(&cfg.compress, "compress", false, "gzip a segment once it will receive no more records")
	fs.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", 15*time.Second, "how long to wait for requests in progress when stopping")
	fs.StringVar(&cfg.logLevel, "log-level", "info", "debug, info, warn or error")
	fs.StringVar(&cfg.logFormat, "log-format", "text", "text or json")
	if err := a.parse(fs, args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, usagef("unexpected argument %q", fs.Arg(0))
	}

	switch {
	case cfg.retentionAge < 0:
		return nil, usagef("--retention-age cannot be negative")
	case cfg.idempotencyTTL < 0:
		return nil, usagef("--idempotency-ttl cannot be negative")
	case cfg.shutdownTimeout < 0:
		return nil, usagef("--shutdown-timeout cannot be negative")
	case cfg.rateLimit < 0 || cfg.rateBurst < 0 || cfg.maxAppends < 0 || cfg.indexStride < 1:
		return nil, usagef("--rate-limit, --rate-burst and --max-appends cannot be negative, and --index-stride must be at least 1")
	case (cfg.tlsCert == "") != (cfg.tlsKey == ""):
		return nil, usagef("--tls-cert and --tls-key are set together")
	case cfg.maxRecordBytes <= 0 || cfg.maxBodyBytes <= 0 || cfg.segmentBytes <= 0:
		return nil, usagef("--max-record-bytes, --max-body-bytes and --segment-bytes must be greater than 0")
	case cfg.maxRecordBytes > commitlog.MaxRecordBytesLimit:
		limit := byteSize(commitlog.MaxRecordBytesLimit)
		return nil, usagef("--max-record-bytes cannot be larger than %s", limit.String())
	}
	return cfg, nil
}

func newLogger(w io.Writer, level, format string) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, usagef("invalid --log-level %q: use debug, info, warn or error", level)
	}
	opts := &slog.HandlerOptions{Level: lvl}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return nil, usagef("invalid --log-format %q: use text or json", format)
}

func (a *App) serve(ctx context.Context, args []string) error {
	cfg, err := a.parseServeFlags(args)
	if err != nil {
		return err
	}
	logger, err := newLogger(a.Stderr, cfg.logLevel, cfg.logFormat)
	if err != nil {
		return err
	}

	b, err := broker.Open(broker.Config{
		DataDir: cfg.dataDir,
		Log: commitlog.Config{
			SegmentMaxBytes: int64(cfg.segmentBytes),
			MaxRecordBytes:  int(cfg.maxRecordBytes),
			SyncOnAppend:    cfg.fsync.always,
			IndexStride:     cfg.indexStride,
			CompressSealed:  cfg.compress,
			Retention: commitlog.Retention{
				MaxRecords: cfg.retentionRecords,
				MaxBytes:   int64(cfg.retentionBytes),
				MaxAge:     cfg.retentionAge,
			},
		},
		SyncInterval:     cfg.fsync.interval,
		AutoCreateTopics: cfg.autoCreateTopics,
		IdempotencyTTL:   cfg.idempotencyTTL,
		Logger:           logger,
	})
	if err != nil {
		return fmt.Errorf("open the topics: %w", err)
	}

	srv := server.NewHTTPServer(cfg.addr, server.Config{
		Broker:             b,
		Logger:             logger,
		APIKeys:            cfg.apiKeys(),
		ReadAPIKeys:        cfg.readAPIKeys(),
		RateLimit:          cfg.rateLimit,
		RateBurst:          cfg.rateBurst,
		MaxBodyBytes:       int64(cfg.maxBodyBytes),
		MaxRecordBytes:     int(cfg.maxRecordBytes),
		Version:            Version,
		CORSOrigin:         cfg.corsOrigin,
		TrustedProxies:     splitList(cfg.trustedProxies),
		MaxInFlightAppends: cfg.maxAppends,
		ReplicaOf:          cfg.replicaOf,
	})
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		b.Close()
		return err
	}

	storage := "memory"
	if cfg.dataDir != "" {
		storage = cfg.dataDir
	}
	secured := len(cfg.apiKeys())+len(cfg.readAPIKeys()) > 0
	logger.Info("json_commit is listening",
		"addr", ln.Addr().String(), "version", Version, "storage", storage, "fsync", cfg.fsync.String(), "api_keys", secured)
	if !secured {
		logger.Warn("no API keys are set: anyone who can reach this address can read and write")
	}
	if a.onListen != nil {
		a.onListen(ln.Addr())
	}

	served := make(chan error, 1)
	go func() {
		if cfg.tlsCert != "" {
			served <- srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKey)
			return
		}
		served <- srv.Serve(ln)
	}()

	select {
	case err := <-served:
		// The server stopped on its own, which only happens on failure.
		return errors.Join(err, b.Close())
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	// Shutdown ends the streams, stops accepting connections and waits for
	// the requests in progress.
	err = srv.Shutdown(shutdownCtx)
	if err != nil {
		logger.Warn("some requests did not finish in time", "error", err)
		srv.Close()
	}
	if serr := <-served; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
		err = errors.Join(err, serr)
	}
	// The topics are closed last, when nothing writes to them anymore.
	if cerr := b.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close the topics: %w", cerr))
	}
	logger.Info("stopped")
	return err
}
