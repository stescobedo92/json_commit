package client

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// Latest returns the newest record with key.
func (c *Client) Latest(ctx context.Context, key string) (Record, error) {
	q := url.Values{"key": {key}}
	var out struct {
		Record Record `json:"record"`
	}
	err := c.call(ctx, http.MethodGet, c.topicPath("/records/latest"), q, nil, &out)
	return out.Record, err
}

// Nack copies the next record of group into the dead-letter topic and
// returns the offset of the copy. member and epoch are required when the
// group is held by a lease.
func (c *Client) Nack(ctx context.Context, group, member string, epoch uint64, reason string) (uint64, error) {
	body := struct {
		Member string  `json:"member,omitempty"`
		Epoch  *uint64 `json:"epoch,omitempty"`
		Reason string  `json:"reason,omitempty"`
	}{Member: member, Reason: reason}
	if member != "" {
		body.Epoch = &epoch
	}
	var out struct {
		Offset uint64 `json:"dlq_offset"`
	}
	err := c.call(ctx, http.MethodPost, c.topicPath("/consumers/"+url.PathEscape(group)+"/nack"), nil, body, &out)
	return out.Offset, err
}

// Consumers lists the consumer groups of the topic.
func (c *Client) Consumers(ctx context.Context) ([]Group, error) {
	var out struct {
		Consumers []Group `json:"consumers"`
	}
	err := c.call(ctx, http.MethodGet, c.topicPath("/consumers"), nil, nil, &out)
	return out.Consumers, err
}

// Group is a consumer group's position.
type Group struct {
	Name   string `json:"group"`
	Offset uint64 `json:"offset"`
	Lag    uint64 `json:"lag"`
	Member string `json:"member,omitempty"`
	Epoch  uint64 `json:"epoch,omitempty"`
}

// ResetGroup forgets a consumer group.
func (c *Client) ResetGroup(ctx context.Context, group string) error {
	return c.call(ctx, http.MethodDelete, c.topicPath("/consumers/"+url.PathEscape(group)+"/offset"), nil, nil, nil)
}

// Snapshot copies a consistent tar of the topic into w.
func (c *Client) Snapshot(ctx context.Context, w io.Writer) error {
	resp, err := c.send(ctx, http.MethodGet, c.topicPath("/snapshot"), nil, nil, "")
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

// Subscribe registers a webhook and returns its id.
func (c *Client) Subscribe(ctx context.Context, target string) (string, error) {
	body := struct {
		URL string `json:"url"`
	}{target}
	var out struct {
		ID string `json:"id"`
	}
	err := c.call(ctx, http.MethodPost, c.topicPath("/subscriptions"), nil, body, &out)
	return out.ID, err
}

// CreatePartitionedTopic creates a topic with n partitions. n less than 2
// creates an ordinary topic.
func (c *Client) CreatePartitionedTopic(ctx context.Context, name string, n int, compact bool) error {
	body := struct {
		Name       string `json:"name"`
		Partitions int    `json:"partitions,omitempty"`
		Compact    bool   `json:"compact,omitempty"`
	}{name, n, compact}
	return c.call(ctx, http.MethodPost, "/topics", nil, body, nil)
}

// ReadPartition is ReadRange limited to one partition.
func (c *Client) ReadPartition(ctx context.Context, partition int, opts ReadOptions) ([]Record, uint64, error) {
	// Reuse ReadRange by adding the query through a dedicated call.
	q := url.Values{}
	if opts.From != "" {
		q.Set("from", opts.From)
	}
	if opts.Group != "" {
		q.Set("group", opts.Group)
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
	q.Set("partition", strconv.Itoa(partition))
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	var out struct {
		Records []Record `json:"records"`
		Next    uint64   `json:"next_offset"`
	}
	err := c.call(ctx, http.MethodGet, c.topicPath("/records"), q, nil, &out)
	return out.Records, out.Next, err
}
