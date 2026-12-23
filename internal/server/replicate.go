package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/stescobedo92/json_commit/internal/broker"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

// replica copies topics from another server. Promotion stops the copy and
// lets this process accept writes.
type replica struct {
	primary  string
	broker   *broker.Broker
	logger   *slog.Logger
	client   *http.Client
	promoted atomic.Bool
}

func newReplica(primary string, b *broker.Broker, logger *slog.Logger) *replica {
	return &replica{
		primary: primary,
		broker:  b,
		logger:  logger,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (rp *replica) run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	rp.once(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if rp.promoted.Load() {
				return
			}
			rp.once(ctx)
		}
	}
}

func (rp *replica) once(ctx context.Context) {
	names, err := rp.topics(ctx)
	if err != nil {
		rp.logger.Warn("replica could not list topics", "error", err)
		return
	}
	for _, name := range names {
		if name == "_audit" {
			continue
		}
		if err := rp.copyTopic(ctx, name); err != nil {
			rp.logger.Warn("replica could not copy a topic", "topic", name, "error", err)
		}
	}
}

func (rp *replica) topics(ctx context.Context) ([]string, error) {
	var out struct {
		Topics []struct {
			Name string `json:"name"`
		} `json:"topics"`
	}
	if err := rp.get(ctx, "/topics", &out); err != nil {
		return nil, err
	}
	names := make([]string, len(out.Topics))
	for i, t := range out.Topics {
		names[i] = t.Name
	}
	return names, nil
}

func (rp *replica) copyTopic(ctx context.Context, name string) error {
	local, err := rp.broker.TopicForWrite(name)
	if err != nil {
		return err
	}
	from := local.Log().NextOffset()
	path := "/topics/" + url.PathEscape(name) + "/records?from=" + strconv.FormatUint(from, 10) + "&limit=100"
	if name == broker.DefaultTopic {
		path = "/records?from=" + strconv.FormatUint(from, 10) + "&limit=100"
	}
	var page struct {
		Records []commitlog.Record `json:"records"`
	}
	if err := rp.get(ctx, path, &page); err != nil {
		return err
	}
	if len(page.Records) == 0 {
		return nil
	}
	if page.Records[0].Offset != from {
		rp.logger.Warn("replica is missing records the primary no longer has", "topic", name, "local", from, "primary", page.Records[0].Offset)
		return nil
	}
	recs := make([]commitlog.Record, len(page.Records))
	for i, rec := range page.Records {
		recs[i] = commitlog.Record{Timestamp: rec.Timestamp, Key: rec.Key, Headers: rec.Headers, Value: rec.Value}
	}
	_, _, err = local.Produce(recs, "", [32]byte{})
	return err
}

func (rp *replica) get(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rp.primary+path, nil)
	if err != nil {
		return err
	}
	resp, err := rp.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &httpError{status: resp.StatusCode, body: string(body)}
	}
	return json.Unmarshal(body, dest)
}

type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string { return e.body }

func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	if s.replica == nil {
		respondWithError(w, http.StatusConflict, "this server is not a replica")
		return
	}
	s.replica.promoted.Store(true)
	respondWithJSON(w, http.StatusOK, map[string]string{"status": "promoted"})
}
