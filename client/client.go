// Package client is a Go client for the json_commit HTTP API.
//
//	c, err := client.New("http://localhost:8080", client.WithTopic("orders"))
//	offset, err := c.Produce(ctx, client.Record{Value: []byte("hello")})
//	err = c.Tail(ctx, client.TailOptions{Group: "billing"}, func(r client.Record) error {
//		fmt.Printf("%d: %s\n", r.Offset, r.Value)
//		return nil
//	})
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to one json_commit server and works on one topic. It is safe
// for concurrent use.
type Client struct {
	base   string
	http   *http.Client
	apiKey string
	topic  string
}

type Option func(*Client)

// WithTopic makes the client work on a topic other than the default one.
func WithTopic(topic string) Option { return func(c *Client) { c.topic = topic } }

// WithAPIKey sends the key with every request.
func WithAPIKey(key string) Option { return func(c *Client) { c.apiKey = key } }

// WithHTTPClient replaces the HTTP client. Its timeout, if it has one, must
// be longer than the waits passed to ReadRange and Tail.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.http = hc } }

// New returns a client for the server at baseURL, such as
// "http://localhost:8080".
func New(baseURL string, opts ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL %q: %w", baseURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid server URL %q: it must look like http://host:port", baseURL)
	}
	c := &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{}}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Record is one entry of a topic. Offset and Timestamp are set by the
// server.
type Record struct {
	Offset    uint64            `json:"offset"`
	Timestamp time.Time         `json:"timestamp"`
	Key       string            `json:"key,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Value     []byte            `json:"value"`
}

// recordInput is the part of a record the client sends.
type recordInput struct {
	Key     string            `json:"key,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Value   []byte            `json:"value"`
}

func inputOf(r Record) recordInput {
	value := r.Value
	if value == nil {
		value = []byte{}
	}
	return recordInput{Key: r.Key, Headers: r.Headers, Value: value}
}

// Topic describes a topic.
type Topic struct {
	Name         string `json:"name"`
	LowestOffset uint64 `json:"lowest_offset"`
	// HighestOffset and the timestamps are nil while the topic is empty.
	HighestOffset  *uint64    `json:"highest_offset"`
	NextOffset     uint64     `json:"next_offset"`
	Records        uint64     `json:"records"`
	Bytes          int64      `json:"bytes"`
	Segments       int        `json:"segments"`
	FirstTimestamp *time.Time `json:"first_timestamp"`
	LastTimestamp  *time.Time `json:"last_timestamp"`
	Persistent     bool       `json:"persistent"`
}

// Error is an error answer of the server.
type Error struct {
	StatusCode int
	Message    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.StatusCode)
}

// ProduceOption changes one Produce or ProduceBatch request.
type ProduceOption func(*http.Request)

// IdempotencyKey makes the request safe to retry: the server carries out a
// key once and answers the retries with the offsets of the first time.
func IdempotencyKey(key string) ProduceOption {
	return func(r *http.Request) { r.Header.Set("Idempotency-Key", key) }
}

// Conditions restricts an append. The zero value appends unconditionally.
// The server stores the records only when every field that is set still
// matches the topic, and it checks that together with the append.
type Conditions struct {
	// Offset is the offset the new records must start at.
	Offset *uint64
	// KeyOffset is the offset of the latest record that has the same key.
	KeyOffset *uint64
	// NewKey requires that the key has no record that can still be read.
	NewKey bool
}

// Produce appends a record and returns its offset.
func (c *Client) Produce(ctx context.Context, rec Record, opts ...ProduceOption) (uint64, error) {
	return c.ProduceIf(ctx, rec, Conditions{}, opts...)
}

// ProduceIf is Produce that appends rec only when cond holds.
func (c *Client) ProduceIf(ctx context.Context, rec Record, cond Conditions, opts ...ProduceOption) (uint64, error) {
	body, err := writeBody(cond)
	if err != nil {
		return 0, err
	}
	body.Record = ptrInput(inputOf(rec))
	var out struct {
		Offset uint64 `json:"offset"`
	}
	if err := c.call(ctx, http.MethodPost, c.topicPath("/records"), nil, body, &out, opts...); err != nil {
		return 0, err
	}
	return out.Offset, nil
}

// ProduceBatch appends the records together, with consecutive offsets, and
// returns the first and the last one.
func (c *Client) ProduceBatch(ctx context.Context, recs []Record, opts ...ProduceOption) (first, last uint64, err error) {
	return c.ProduceBatchIf(ctx, recs, Conditions{}, opts...)
}

// ProduceBatchIf is ProduceBatch that appends the records only when cond holds.
func (c *Client) ProduceBatchIf(ctx context.Context, recs []Record, cond Conditions, opts ...ProduceOption) (first, last uint64, err error) {
	body, err := writeBody(cond)
	if err != nil {
		return 0, 0, err
	}
	body.Records = make([]recordInput, len(recs))
	for i, r := range recs {
		body.Records[i] = inputOf(r)
	}
	var out struct {
		First uint64 `json:"first_offset"`
		Last  uint64 `json:"last_offset"`
	}
	if err := c.call(ctx, http.MethodPost, c.topicPath("/records/batch"), nil, body, &out, opts...); err != nil {
		return 0, 0, err
	}
	return out.First, out.Last, nil
}

// writeJSON is the body of an append. Empty optional fields are left out,
// and a null expected_key_offset is sent as JSON null.
type writeJSON struct {
	Record            *recordInput    `json:"record,omitempty"`
	Records           []recordInput   `json:"records,omitempty"`
	ExpectedOffset    *uint64         `json:"expected_offset,omitempty"`
	ExpectedKeyOffset json.RawMessage `json:"expected_key_offset,omitempty"`
}

func ptrInput(in recordInput) *recordInput { return &in }

func writeBody(cond Conditions) (writeJSON, error) {
	if cond.NewKey && cond.KeyOffset != nil {
		return writeJSON{}, errors.New("a new key and an expected key offset cannot both be set")
	}
	body := writeJSON{ExpectedOffset: cond.Offset}
	switch {
	case cond.NewKey:
		body.ExpectedKeyOffset = json.RawMessage("null")
	case cond.KeyOffset != nil:
		data, err := json.Marshal(*cond.KeyOffset)
		if err != nil {
			return writeJSON{}, err
		}
		body.ExpectedKeyOffset = data
	}
	return body, nil
}

// Read returns the record at offset.
func (c *Client) Read(ctx context.Context, offset uint64) (Record, error) {
	var out struct {
		Record Record `json:"record"`
	}
	err := c.call(ctx, http.MethodGet, c.topicPath("/records/"+strconv.FormatUint(offset, 10)), nil, nil, &out)
	return out.Record, err
}

// ReadOptions says which records ReadRange returns. The zero value reads
// from the oldest record.
type ReadOptions struct {
	// From is an offset, "earliest" or "latest".
	From string
	// Since starts at the first record with this timestamp or a later one.
	// It is used when From is empty.
	Since time.Time
	// Group starts at the offset the consumer group committed. It is used
	// when From and Since are empty.
	Group string
	// Member and Epoch identify the lease that holds Group. They are sent
	// when Member is not empty.
	Member string
	Epoch  uint64
	// Limit is the maximum number of records. Zero means the server's
	// default.
	Limit int
	// Key, KeyPrefix and Header keep only the records that match. Header is
	// "name=value".
	Key       string
	KeyPrefix string
	Header    string
	// Wait makes the server hold the request up to this long when there is
	// nothing to return yet.
	Wait time.Duration
}

// ReadRange returns records in offset order and the offset to continue
// from.
func (c *Client) ReadRange(ctx context.Context, opts ReadOptions) (records []Record, next uint64, err error) {
	q := url.Values{}
	if opts.From != "" {
		q.Set("from", opts.From)
	}
	if !opts.Since.IsZero() {
		q.Set("since", opts.Since.UTC().Format(time.RFC3339Nano))
	}
	if opts.Group != "" {
		q.Set("group", opts.Group)
	}
	if opts.Member != "" {
		q.Set("member", opts.Member)
		q.Set("epoch", strconv.FormatUint(opts.Epoch, 10))
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Key != "" {
		q.Set("key", opts.Key)
	}
	if opts.KeyPrefix != "" {
		q.Set("key_prefix", opts.KeyPrefix)
	}
	if opts.Header != "" {
		q.Set("header", opts.Header)
	}
	if opts.Wait > 0 {
		q.Set("wait", opts.Wait.String())
	}
	var out struct {
		Records []Record `json:"records"`
		Next    uint64   `json:"next_offset"`
	}
	if err := c.call(ctx, http.MethodGet, c.topicPath("/records"), q, nil, &out); err != nil {
		return nil, 0, err
	}
	return out.Records, out.Next, nil
}

// TailOptions says where Tail starts and how it reads.
type TailOptions struct {
	// From is an offset, "earliest" or "latest". When it is empty, Tail
	// starts where Group left off, or at the end of the topic if there is no
	// group.
	From string
	// Group is a consumer group. Tail commits its offset after each batch of
	// records the callback has processed, so that the next Tail with the
	// same group continues from there.
	Group string
	// Member holds Group exclusively. Tail renews the lease until it
	// returns, then releases it. Two tails with the same group and
	// different members do not read at the same time: the second waits
	// until the first stops or its lease expires.
	Member string
	// LeaseTTL is how long the lease lasts without a renewal. Zero means
	// 30 seconds. Tail renews it sooner.
	LeaseTTL time.Duration
	// Wait is how long each request waits for new records. Zero means 30
	// seconds.
	Wait time.Duration
	// Limit is the maximum number of records per request. Zero means the
	// server's default.
	Limit int
	// Key, KeyPrefix and Header keep only the records that match.
	Key       string
	KeyPrefix string
	Header    string
}

// Tail calls fn for every record, in order, and keeps waiting for new ones
// until the context ends, fn returns an error or a request fails. It always
// returns a non-nil error; when the context ends, the context's.
//
// With a group, a record is committed only after fn returned for it. If the
// program stops half-way, the records that were not committed are delivered
// again next time: fn may see a record more than once, never less.
func (c *Client) Tail(ctx context.Context, opts TailOptions, fn func(Record) error) error {
	if opts.Member != "" && opts.Group == "" {
		return errors.New("a member needs a consumer group")
	}
	readCtx := ctx
	var epoch atomic.Uint64
	if opts.Member != "" {
		ttl := opts.LeaseTTL
		if ttl <= 0 {
			ttl = 30 * time.Second
		}
		lease, err := c.waitLease(ctx, opts.Group, opts.Member, ttl)
		if err != nil {
			return err
		}
		epoch.Store(lease.Epoch)
		var stopRenew context.CancelFunc
		readCtx, stopRenew = c.keepLease(ctx, opts.Group, opts.Member, ttl, &epoch)
		defer stopRenew()
	}

	read := ReadOptions{From: opts.From, Group: opts.Group, Member: opts.Member, Limit: opts.Limit, Wait: opts.Wait, Key: opts.Key, KeyPrefix: opts.KeyPrefix, Header: opts.Header}
	if read.Wait <= 0 {
		read.Wait = 30 * time.Second
	}
	if read.From == "" && read.Group == "" {
		read.From = "latest"
	}
	for {
		read.Epoch = epoch.Load()
		records, next, err := c.ReadRange(readCtx, read)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if opts.Member != "" && errors.Is(err, context.Canceled) {
				return errors.New("lost the consumer lease")
			}
			return err
		}
		for _, r := range records {
			if err := fn(r); err != nil {
				return err
			}
		}
		if opts.Group != "" && len(records) > 0 {
			// The records are processed: commit them even if the context
			// ended meanwhile, so that they are not delivered again.
			commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			err := c.commit(commitCtx, opts.Group, next, opts.Member, epoch.Load())
			cancel()
			if err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		read.From = strconv.FormatUint(next, 10)
	}
}

// keepLease renews the lease until the returned function is called, which
// also releases it. The read context ends when a renewal fails, so Tail
// stops instead of reading without the lease.
func (c *Client) keepLease(ctx context.Context, group, member string, ttl time.Duration, epoch *atomic.Uint64) (context.Context, context.CancelFunc) {
	interval := ttl / 3
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	hbCtx, cancelHB := context.WithCancel(ctx)
	readCtx, cancelRead := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				got, err := c.AcquireLease(hbCtx, group, member, ttl)
				if err != nil {
					if hbCtx.Err() == nil {
						cancelRead()
					}
					return
				}
				epoch.Store(got.Epoch)
			}
		}
	}()
	var once atomic.Bool
	stop := func() {
		if !once.CompareAndSwap(false, true) {
			return
		}
		cancelHB()
		<-done
		cancelRead()
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = c.ReleaseLease(relCtx, group, member, epoch.Load())
		cancel()
	}
	return readCtx, stop
}

// waitLease acquires the lease, retrying while another member holds it.
func (c *Client) waitLease(ctx context.Context, group, member string, ttl time.Duration) (Lease, error) {
	for {
		lease, err := c.AcquireLease(ctx, group, member, ttl)
		if err == nil {
			return lease, nil
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			return Lease{}, err
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Lease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// Lease is one member's exclusive hold on a consumer group.
type Lease struct {
	Group   string    `json:"group"`
	Member  string    `json:"member"`
	Epoch   uint64    `json:"epoch"`
	Offset  uint64    `json:"offset"`
	Lag     uint64    `json:"lag"`
	Expires time.Time `json:"expires"`
}

// AcquireLease holds the group as member for ttl. The same member can call
// it again to renew. ttl zero asks the server for its default.
func (c *Client) AcquireLease(ctx context.Context, group, member string, ttl time.Duration) (Lease, error) {
	body := struct {
		Member string `json:"member"`
		TTL    string `json:"ttl,omitempty"`
	}{Member: member}
	if ttl > 0 {
		body.TTL = ttl.String()
	}
	var out Lease
	err := c.call(ctx, http.MethodPost, c.topicPath("/consumers/"+url.PathEscape(group)+"/lease"), nil, body, &out)
	return out, err
}

// ReleaseLease gives the group up.
func (c *Client) ReleaseLease(ctx context.Context, group, member string, epoch uint64) error {
	q := url.Values{}
	q.Set("member", member)
	q.Set("epoch", strconv.FormatUint(epoch, 10))
	return c.call(ctx, http.MethodDelete, c.topicPath("/consumers/"+url.PathEscape(group)+"/lease"), q, nil, nil)
}

// Commit stores the next offset the consumer group will read: one more than
// the last record it processed.
func (c *Client) Commit(ctx context.Context, group string, offset uint64) error {
	return c.commit(ctx, group, offset, "", 0)
}

func (c *Client) commit(ctx context.Context, group string, offset uint64, member string, epoch uint64) error {
	body := struct {
		Offset uint64  `json:"offset"`
		Member string  `json:"member,omitempty"`
		Epoch  *uint64 `json:"epoch,omitempty"`
	}{Offset: offset, Member: member}
	if member != "" {
		body.Epoch = &epoch
	}
	return c.call(ctx, http.MethodPut, c.topicPath("/consumers/"+url.PathEscape(group)+"/offset"), nil, body, nil)
}

// Committed returns the offset the consumer group committed. ok is false
// when it has not committed any.
func (c *Client) Committed(ctx context.Context, group string) (offset uint64, ok bool, err error) {
	var out struct {
		Offset uint64 `json:"offset"`
	}
	err = c.call(ctx, http.MethodGet, c.topicPath("/consumers/"+url.PathEscape(group)+"/offset"), nil, nil, &out)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Message == "consumer group not found" {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return out.Offset, true, nil
}

// Info describes the topic of the client.
func (c *Client) Info(ctx context.Context) (Topic, error) {
	path := "/log"
	if c.topic != "" {
		path = "/topics/" + url.PathEscape(c.topic)
	}
	var out Topic
	err := c.call(ctx, http.MethodGet, path, nil, nil, &out)
	return out, err
}

// Topics lists the topics of the server.
func (c *Client) Topics(ctx context.Context) ([]Topic, error) {
	var out struct {
		Topics []Topic `json:"topics"`
	}
	err := c.call(ctx, http.MethodGet, "/topics", nil, nil, &out)
	return out.Topics, err
}

func (c *Client) CreateTopic(ctx context.Context, name string) (Topic, error) {
	body := struct {
		Name string `json:"name"`
	}{name}
	var out Topic
	err := c.call(ctx, http.MethodPost, "/topics", nil, body, &out)
	return out, err
}

// DeleteTopic deletes a topic and its records.
func (c *Client) DeleteTopic(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/topics/"+url.PathEscape(name), nil, nil, nil)
}

// Export writes the records of the topic to w, one JSON document per line.
func (c *Client) Export(ctx context.Context, w io.Writer) error {
	resp, err := c.send(ctx, http.MethodGet, c.topicPath("/export"), nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errorFrom(resp)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// Import appends the records read from r, in the format Export writes, and
// returns how many were appended. The server stops at the first invalid
// line: the count then covers the lines before it, and err says which line
// it was.
func (c *Client) Import(ctx context.Context, r io.Reader) (imported int, err error) {
	resp, err := c.send(ctx, http.MethodPost, c.topicPath("/import"), nil, r, "application/x-ndjson")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Imported int    `json:"imported"`
		Error    string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("unexpected answer to the import (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		return out.Imported, &Error{StatusCode: resp.StatusCode, Message: out.Error}
	}
	return out.Imported, nil
}

// Health returns nil when the server is running.
func (c *Client) Health(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/healthz", nil, nil, nil)
}

// topicPath puts the topic of the client in front of a path that works on a
// topic.
func (c *Client) topicPath(path string) string {
	if c.topic == "" {
		return path
	}
	return "/topics/" + url.PathEscape(c.topic) + path
}

func (c *Client) send(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string, opts ...ProduceOption) (*http.Response, error) {
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	for _, opt := range opts {
		opt(req)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	// After some redirects an HTTP client repeats a POST, a PUT or a DELETE
	// as a GET without body. The change was not made, and the answer of that
	// GET must not be taken for the answer to the request.
	if final := resp.Request; final != nil && final.Method != method {
		resp.Body.Close()
		return nil, fmt.Errorf("the server redirected the request to %s, which turns a %s into a %s and loses the change: use that address as the server URL",
			final.URL, method, final.Method)
	}
	return resp, nil
}

// call sends a JSON request and decodes the JSON answer into out, when out
// is not nil.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body, out any, opts ...ProduceOption) error {
	var (
		reader      io.Reader
		contentType string
	)
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader, contentType = bytes.NewReader(data), "application/json"
	}
	resp, err := c.send(ctx, method, path, query, reader, contentType, opts...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errorFrom(resp)
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("unexpected answer from the server: %w", err)
	}
	return nil
}

func errorFrom(resp *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(data, &body) != nil || body.Error == "" {
		body.Error = strings.ToLower(http.StatusText(resp.StatusCode))
	}
	return &Error{StatusCode: resp.StatusCode, Message: body.Error}
}
